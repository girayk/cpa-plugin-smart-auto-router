package main

/*
#include <stdint.h>
#include <stdlib.h>

typedef struct {
	void* ptr;
	size_t len;
} cliproxy_buffer;

typedef int (*cliproxy_host_call_fn)(void*, const char*, const uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_host_free_fn)(void*, size_t);

typedef struct {
	uint32_t abi_version;
	void* host_ctx;
	cliproxy_host_call_fn call;
	cliproxy_host_free_fn free_buffer;
} cliproxy_host_api;

typedef int (*cliproxy_plugin_call_fn)(char*, uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_plugin_free_fn)(void*, size_t);
typedef void (*cliproxy_plugin_shutdown_fn)(void);

typedef struct {
	uint32_t abi_version;
	cliproxy_plugin_call_fn call;
	cliproxy_plugin_free_fn free_buffer;
	cliproxy_plugin_shutdown_fn shutdown;
} cliproxy_plugin_api;

extern int SmartAutoRouterCall(char*, uint8_t*, size_t, cliproxy_buffer*);
extern void SmartAutoRouterFree(void*, size_t);
extern void SmartAutoRouterShutdown(void);

static const cliproxy_host_api* smart_router_host;

static void smart_router_store_host(const cliproxy_host_api* host) {
	smart_router_host = host;
}

static int smart_router_call_host(const char* method, const uint8_t* request, size_t request_len, cliproxy_buffer* response) {
	if (smart_router_host == NULL || smart_router_host->call == NULL) {
		return 1;
	}
	return smart_router_host->call(smart_router_host->host_ctx, method, request, request_len, response);
}

static void smart_router_free_host_buffer(void* ptr, size_t len) {
	if (smart_router_host != NULL && smart_router_host->free_buffer != NULL && ptr != NULL) {
		smart_router_host->free_buffer(ptr, len);
	}
}
*/
import "C"

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"unsafe"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type abiEnvelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *abiError       `json:"error,omitempty"`
}

type abiError struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	HTTPStatus int    `json:"http_status,omitempty"`
}

type lifecycleRequest struct {
	ConfigYAML    []byte `json:"config_yaml"`
	SchemaVersion uint32 `json:"schema_version"`
}

type executorRPCRequest struct {
	pluginapi.ExecutorRequest
	StreamID       string `json:"stream_id,omitempty"`
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type modelRouteRPCRequest struct {
	pluginapi.ModelRouteRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type managementRPCRequest struct {
	pluginapi.ManagementRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type hostModelExecutionRPC struct {
	pluginapi.HostModelExecutionRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type streamEmitRPC struct {
	StreamID string `json:"stream_id"`
	Payload  []byte `json:"payload,omitempty"`
}

type streamCloseRPC struct {
	StreamID string `json:"stream_id"`
	Error    string `json:"error,omitempty"`
}

type hostLogRPC struct {
	Level          string         `json:"level"`
	Message        string         `json:"message"`
	Fields         map[string]any `json:"fields,omitempty"`
	HostCallbackID string         `json:"host_callback_id,omitempty"`
}

type abiRegistration struct {
	SchemaVersion uint32             `json:"schema_version"`
	Metadata      pluginapi.Metadata `json:"metadata"`
	Capabilities  abiCapabilities    `json:"capabilities"`
}

type abiCapabilities struct {
	ModelRegistrar        bool                         `json:"model_registrar"`
	ModelRouter           bool                         `json:"model_router"`
	Executor              bool                         `json:"executor"`
	ManagementAPI         bool                         `json:"management_api"`
	ExecutorModelScope    pluginapi.ExecutorModelScope `json:"executor_model_scope"`
	ExecutorInputFormats  []string                     `json:"executor_input_formats"`
	ExecutorOutputFormats []string                     `json:"executor_output_formats"`
}

var abiState = struct {
	sync.Mutex
	plugin       *smartAutoRouterPlugin
	metadata     pluginapi.Metadata
	shuttingDown bool
	inFlight     sync.WaitGroup
	cancels      map[string]context.CancelFunc
	hostAttached bool
}{
	cancels: make(map[string]context.CancelFunc),
}

const maxCGoRequestLen = C.size_t(1<<31 - 1)

//export cliproxy_plugin_init
func cliproxy_plugin_init(host *C.cliproxy_host_api, plugin *C.cliproxy_plugin_api) C.int {
	if host == nil || plugin == nil {
		return 1
	}
	C.smart_router_store_host(host)
	abiState.Lock()
	abiState.shuttingDown = false
	abiState.hostAttached = true
	if abiState.cancels == nil {
		abiState.cancels = make(map[string]context.CancelFunc)
	}
	abiState.Unlock()

	plugin.abi_version = C.uint32_t(pluginabi.ABIVersion)
	plugin.call = C.cliproxy_plugin_call_fn(C.SmartAutoRouterCall)
	plugin.free_buffer = C.cliproxy_plugin_free_fn(C.SmartAutoRouterFree)
	plugin.shutdown = C.cliproxy_plugin_shutdown_fn(C.SmartAutoRouterShutdown)
	return 0
}

//export SmartAutoRouterCall
func SmartAutoRouterCall(method *C.char, request *C.uint8_t, requestLen C.size_t, response *C.cliproxy_buffer) C.int {
	if response != nil {
		response.ptr = nil
		response.len = 0
	}
	if method == nil {
		writeABIResponse(response, errorEnvelope("invalid_method", "method is required", 0))
		return 0
	}
	if requestLen > maxCGoRequestLen {
		writeABIResponse(response, errorEnvelope("request_too_large", "request payload is too large", 0))
		return 0
	}
	var reqBytes []byte
	if request != nil && requestLen > 0 {
		reqBytes = C.GoBytes(unsafe.Pointer(request), C.int(requestLen))
	}
	raw, err := handleABIMethod(C.GoString(method), reqBytes)
	if err != nil {
		raw = errorFromErr(err, "plugin_error")
	}
	writeABIResponse(response, raw)
	return 0
}

//export SmartAutoRouterFree
func SmartAutoRouterFree(pointer unsafe.Pointer, _ C.size_t) {
	if pointer != nil {
		C.free(pointer)
	}
}

//export SmartAutoRouterShutdown
func SmartAutoRouterShutdown() {
	abiState.Lock()
	if abiState.shuttingDown {
		abiState.Unlock()
		return
	}
	abiState.shuttingDown = true
	abiState.plugin = nil
	cancels := make([]context.CancelFunc, 0, len(abiState.cancels))
	for _, fn := range abiState.cancels {
		cancels = append(cancels, fn)
	}
	abiState.Unlock()

	for _, fn := range cancels {
		fn()
	}
	abiState.inFlight.Wait()

	abiState.Lock()
	abiState.hostAttached = false
	C.smart_router_store_host(nil)
	abiState.Unlock()
}

func writeABIResponse(response *C.cliproxy_buffer, payload []byte) {
	if response == nil || len(payload) == 0 {
		return
	}
	ptr := C.malloc(C.size_t(len(payload)))
	if ptr == nil {
		return
	}
	dst := unsafe.Slice((*byte)(ptr), len(payload))
	copy(dst, payload)
	response.ptr = ptr
	response.len = C.size_t(len(payload))
}

func okEnvelope(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return json.Marshal(abiEnvelope{OK: true, Result: raw})
}

func errorEnvelope(code, msg string, httpStatus int) []byte {
	b, _ := json.Marshal(abiEnvelope{
		OK:    false,
		Error: &abiError{Code: code, Message: msg, HTTPStatus: httpStatus},
	})
	return b
}

func errorFromErr(err error, defaultCode string) []byte {
	var se statusError
	if errors.As(err, &se) {
		return errorEnvelope(defaultCode, se.message, se.status)
	}
	return errorEnvelope(defaultCode, err.Error(), http.StatusBadGateway)
}

func callHost(method string, req any) (json.RawMessage, error) {
	abiState.Lock()
	attached := abiState.hostAttached
	abiState.Unlock()
	if !attached {
		return nil, errors.New("host callback is not attached")
	}
	reqBytes, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	cMethod := C.CString(method)
	defer C.free(unsafe.Pointer(cMethod))

	var reqPtr *C.uint8_t
	if len(reqBytes) > 0 {
		reqPtr = (*C.uint8_t)(unsafe.Pointer(&reqBytes[0]))
	}
	var respBuf C.cliproxy_buffer
	rc := C.smart_router_call_host(cMethod, reqPtr, C.size_t(len(reqBytes)), &respBuf)
	if respBuf.ptr != nil {
		defer C.smart_router_free_host_buffer(respBuf.ptr, respBuf.len)
	}
	if rc != 0 {
		return nil, fmt.Errorf("host call %s failed with code %d", method, int(rc))
	}
	if respBuf.ptr == nil || respBuf.len == 0 {
		return nil, nil
	}
	raw := C.GoBytes(respBuf.ptr, C.int(respBuf.len))
	var env abiEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("decode host response for %s: %w", method, err)
	}
	if !env.OK {
		if env.Error != nil {
			if env.Error.HTTPStatus > 0 {
				return nil, statusError{status: env.Error.HTTPStatus, message: env.Error.Message}
			}
			return nil, errors.New(env.Error.Message)
		}
		return nil, fmt.Errorf("host call %s returned error", method)
	}
	return env.Result, nil
}

type nativeModelHost struct {
	hostCallbackID string
}

func (h nativeModelHost) Execute(req pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
	raw, err := callHost(pluginabi.MethodHostModelExecute, hostModelExecutionRPC{
		HostModelExecutionRequest: req,
		HostCallbackID:            h.hostCallbackID,
	})
	if err != nil {
		return pluginapi.HostModelExecutionResponse{}, err
	}
	var resp pluginapi.HostModelExecutionResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return pluginapi.HostModelExecutionResponse{}, err
	}
	return resp, nil
}

func (h nativeModelHost) StartStream(req pluginapi.HostModelExecutionRequest) (pluginapi.HostModelStreamResponse, error) {
	raw, err := callHost(pluginabi.MethodHostModelExecuteStream, hostModelExecutionRPC{
		HostModelExecutionRequest: req,
		HostCallbackID:            h.hostCallbackID,
	})
	if err != nil {
		return pluginapi.HostModelStreamResponse{}, err
	}
	var resp pluginapi.HostModelStreamResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return pluginapi.HostModelStreamResponse{}, err
	}
	return resp, nil
}

func (nativeModelHost) ReadStream(streamID string) (pluginapi.HostModelStreamReadResponse, error) {
	raw, err := callHost(pluginabi.MethodHostModelStreamRead, pluginapi.HostModelStreamReadRequest{StreamID: streamID})
	if err != nil {
		return pluginapi.HostModelStreamReadResponse{}, err
	}
	var resp pluginapi.HostModelStreamReadResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return pluginapi.HostModelStreamReadResponse{}, err
	}
	return resp, nil
}

func (nativeModelHost) CloseStream(streamID string) error {
	if strings.TrimSpace(streamID) == "" {
		return nil
	}
	_, err := callHost(pluginabi.MethodHostModelStreamClose, pluginapi.HostModelStreamCloseRequest{StreamID: streamID})
	return err
}

func (nativeModelHost) Emit(streamID string, payload []byte) error {
	_, err := callHost(pluginabi.MethodHostStreamEmit, streamEmitRPC{StreamID: streamID, Payload: payload})
	return err
}

func (nativeModelHost) ClosePluginStream(streamID, errMsg string) {
	_, _ = callHost(pluginabi.MethodHostStreamClose, streamCloseRPC{StreamID: streamID, Error: strings.TrimSpace(errMsg)})
}

func (nativeModelHost) Catalog() ([]catalogModel, error) {
	raw, err := callHost(pluginabi.MethodHostAuthModels, pluginapi.HostAuthModelsRequest{})
	if err != nil {
		return nil, err
	}
	var inv pluginapi.HostAuthModelsResponse
	if err := json.Unmarshal(raw, &inv); err != nil {
		return nil, err
	}
	return registeredCatalogModels(inv), nil
}

func (h nativeModelHost) Log(level, message string, fields map[string]any) {
	_, _ = callHost(pluginabi.MethodHostLog, hostLogRPC{
		Level:          level,
		Message:        message,
		Fields:         fields,
		HostCallbackID: h.hostCallbackID,
	})
}

func registerPlugin(raw []byte) ([]byte, error) {
	var req lifecycleRequest
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, fmt.Errorf("decode lifecycle request: %w", err)
		}
	}

	abiState.Lock()
	if abiState.shuttingDown {
		abiState.Unlock()
		return nil, errors.New("plugin is shutting down")
	}
	prev := abiState.plugin
	abiState.Unlock()

	p, meta, err := newSmartAutoRouterPlugin(req.ConfigYAML, prev)
	if err != nil {
		return nil, err
	}

	abiState.Lock()
	abiState.plugin = p
	abiState.metadata = meta
	abiState.Unlock()

	formats := []string{"openai", "openai-response", "claude", "gemini", "codex", "antigravity", "interactions"}
	schemaVer := uint32(2)
	if req.SchemaVersion >= pluginabi.SchemaVersionRawManagementResponse {
		schemaVer = pluginabi.SchemaVersionRawManagementResponse
	} else if req.SchemaVersion >= 3 {
		schemaVer = 3
	}

	return okEnvelope(abiRegistration{
		SchemaVersion: schemaVer,
		Metadata:      meta,
		Capabilities: abiCapabilities{
			ModelRegistrar:        true,
			ModelRouter:           true,
			Executor:              true,
			ManagementAPI:         true,
			ExecutorModelScope:    pluginapi.ExecutorModelScopeStatic,
			ExecutorInputFormats:  formats,
			ExecutorOutputFormats: formats,
		},
	})
}

func handleABIMethod(method string, raw []byte) ([]byte, error) {
	if method == pluginabi.MethodPluginRegister || method == pluginabi.MethodPluginReconfigure {
		return registerPlugin(raw)
	}
	if method == pluginabi.MethodPluginQuiesce || method == pluginabi.MethodPluginShutdown {
		return okEnvelope(map[string]any{})
	}
	if method == pluginabi.MethodManagementRegister {
		return okEnvelope(smartRouterManagementRegistration())
	}

	abiState.Lock()
	if abiState.shuttingDown || abiState.plugin == nil {
		abiState.Unlock()
		return nil, errors.New("smart-auto-router is not initialized")
	}
	p := abiState.plugin
	abiState.inFlight.Add(1)
	abiState.Unlock()
	defer abiState.inFlight.Done()

	switch method {
	case pluginabi.MethodManagementHandle:
		var rpcReq managementRPCRequest
		if err := json.Unmarshal(raw, &rpcReq); err != nil {
			return nil, err
		}
		resp := handleManagementRequest(p, nativeModelHost{hostCallbackID: rpcReq.HostCallbackID}, rpcReq.ManagementRequest)
		return okEnvelope(resp)

	case pluginabi.MethodModelRegister:
		return okEnvelope(p.RegisterModels())

	case pluginabi.MethodModelRoute:
		var rpcReq modelRouteRPCRequest
		if err := json.Unmarshal(raw, &rpcReq); err != nil {
			return nil, err
		}
		return okEnvelope(p.RouteModel(rpcReq.ModelRouteRequest))

	case pluginabi.MethodExecutorIdentifier:
		return okEnvelope(map[string]string{"identifier": pluginID})

	case pluginabi.MethodExecutorExecute:
		var rpcReq executorRPCRequest
		if err := json.Unmarshal(raw, &rpcReq); err != nil {
			return nil, err
		}
		resp, err := p.executeWithHost(rpcReq.ExecutorRequest, nativeModelHost{hostCallbackID: rpcReq.HostCallbackID})
		if err != nil {
			return errorFromErr(err, "executor_error"), nil
		}
		return okEnvelope(resp)

	case pluginabi.MethodExecutorExecuteStream:
		var rpcReq executorRPCRequest
		if err := json.Unmarshal(raw, &rpcReq); err != nil {
			return nil, err
		}
		return startNativeStream(p, rpcReq, nativeModelHost{hostCallbackID: rpcReq.HostCallbackID})

	case pluginabi.MethodExecutorCountTokens:
		return errorEnvelope("unsupported", "count_tokens is not supported for smart-auto-router aliases", http.StatusNotImplemented), nil

	case pluginabi.MethodExecutorHTTPRequest:
		return errorEnvelope("unsupported", "executor.http_request is not supported", http.StatusNotImplemented), nil

	default:
		return errorEnvelope("unknown_method", "unknown method: "+method, 0), nil
	}
}

func startNativeStream(p *smartAutoRouterPlugin, rpcReq executorRPCRequest, host modelHost) ([]byte, error) {
	streamID := strings.TrimSpace(rpcReq.StreamID)
	if streamID == "" {
		return errorEnvelope("executor_error", "stream_id is required", http.StatusBadRequest), nil
	}
	ctx, cancel := context.WithCancel(context.Background())

	abiState.Lock()
	if abiState.shuttingDown {
		abiState.Unlock()
		cancel()
		return errorEnvelope("shutting_down", "plugin is shutting down", http.StatusServiceUnavailable), nil
	}
	abiState.inFlight.Add(1)
	abiState.cancels[streamID] = cancel
	abiState.Unlock()

	startup := make(chan error, 1)
	go func() {
		defer func() {
			cancel()
			abiState.Lock()
			delete(abiState.cancels, streamID)
			abiState.Unlock()
			abiState.inFlight.Done()
		}()
		var closeOnce sync.Once
		closeClient := func(msg string) {
			closeOnce.Do(func() {
				host.ClosePluginStream(streamID, msg)
			})
		}
		started := false
		notifyStartup := func(err error) {
			if !started {
				started = true
				startup <- err
			}
		}
		var streamErr error
		defer func() {
			if r := recover(); r != nil {
				streamErr = fmt.Errorf("stream panic: %v", r)
			}
			notifyStartup(streamErr)
			msg := ""
			if streamErr != nil {
				msg = streamErr.Error()
			}
			closeClient(msg)
		}()
		streamErr = p.executeStreamWithHost(ctx, rpcReq.ExecutorRequest, streamID, host, func() {
			notifyStartup(nil)
		})
	}()

	if err := <-startup; err != nil {
		return errorFromErr(err, "executor_error"), nil
	}
	return okEnvelope(map[string]any{
		"headers": http.Header{"Content-Type": []string{"text/event-stream"}},
	})
}

func main() {}
