package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type fakeHost struct {
	catalog       []catalogModel
	triageJSON    string
	fail429Model  string
	executedCalls []pluginapi.HostModelExecutionRequest
	emittedChunks [][]byte
}

func (f *fakeHost) Catalog() ([]catalogModel, error) {
	return f.catalog, nil
}

func (f *fakeHost) Log(_, _ string, _ map[string]any) {}

func (f *fakeHost) Execute(req pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
	if req.Model == "qwen3.8-flash" {
		body, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": f.triageJSON}},
			},
		})
		return pluginapi.HostModelExecutionResponse{StatusCode: 200, Body: body}, nil
	}
	f.executedCalls = append(f.executedCalls, req)
	if f.fail429Model != "" && req.Model == f.fail429Model {
		return pluginapi.HostModelExecutionResponse{StatusCode: 429, Body: []byte(`{"error":"rate limit"}`)}, nil
	}
	body, _ := json.Marshal(map[string]any{
		"model":   req.Model,
		"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": "ok from " + req.Model}}},
	})
	return pluginapi.HostModelExecutionResponse{StatusCode: 200, Body: body}, nil
}

func (f *fakeHost) StartStream(req pluginapi.HostModelExecutionRequest) (pluginapi.HostModelStreamResponse, error) {
	f.executedCalls = append(f.executedCalls, req)
	if f.fail429Model != "" && req.Model == f.fail429Model {
		return pluginapi.HostModelStreamResponse{StatusCode: 429}, nil
	}
	return pluginapi.HostModelStreamResponse{StatusCode: 200, StreamID: "up-stream-1"}, nil
}

func (f *fakeHost) ReadStream(_ string) (pluginapi.HostModelStreamReadResponse, error) {
	if len(f.emittedChunks) == 0 {
		return pluginapi.HostModelStreamReadResponse{
			Payload: []byte(`{"choices":[{"delta":{"content":"hi"}}]}`),
			Done:    false,
		}, nil
	}
	return pluginapi.HostModelStreamReadResponse{
		Payload: []byte(`[DONE]`),
		Done:    true,
	}, nil
}

func (f *fakeHost) CloseStream(_ string) error { return nil }
func (f *fakeHost) Emit(_ string, payload []byte) error {
	f.emittedChunks = append(f.emittedChunks, append([]byte(nil), payload...))
	return nil
}
func (f *fakeHost) ClosePluginStream(_, _ string) {}

func newTestPluginAndHost(t *testing.T) (*smartAutoRouterPlugin, *fakeHost) {
	t.Helper()
	// Zero hardcoded models in config — tests 100% live-catalog auto-discovery!
	p, _, err := newSmartAutoRouterPlugin([]byte("enabled: true\nlog_path: \"\"\n"), nil)
	if err != nil {
		t.Fatalf("newSmartAutoRouterPlugin: %v", err)
	}
	h := &fakeHost{
		catalog: []catalogModel{
			{Provider: "claude", Model: "claude-opus-5-5-low", Family: "claude"},
			{Provider: "claude", Model: "claude-opus-5-5-medium", Family: "claude"},
			{Provider: "claude", Model: "claude-opus-5-5-high", Family: "claude"},
			{Provider: "antigravity", Model: "gemini-4-neon-low", Family: "gemini"},
			{Provider: "antigravity", Model: "gemini-4-neon-medium", Family: "gemini"},
			{Provider: "antigravity", Model: "gemini-4-neon-high", Family: "gemini"},
			{Provider: "antigravity", Model: "gemini-4-neon-xhigh", Family: "gemini"},
			{Provider: "codex", Model: "gpt-6.3-astra", Family: "codex"},
			{Provider: "codex", Model: "codex-auto-review", Family: "codex"},
			{Provider: "qwen", Model: "qwen3.8-flash", Family: "qwen"},
		},
	}
	return p, h
}

func TestAutoDiscoverAndRoutingEndToEnd(t *testing.T) {
	p, h := newTestPluginAndHost(t)

	// 1. Simple QA -> auto-discovered claude-opus-5-5-low
	h.triageJSON = `{"task_type":"quick_qa","complexity":1,"risk_flags":[],"is_continuation":false,"user_stuck":false,"needs_cross_review":false,"confidence":0.95}`
	body1, _ := json.Marshal(map[string]any{
		"model":    "smart-auto",
		"messages": []map[string]any{{"role": "user", "content": "What does defer do in Go?"}},
	})
	resp1, err := p.executeWithHost(pluginapi.ExecutorRequest{
		Model:           "smart-auto",
		SourceFormat:    "openai",
		OriginalRequest: body1,
		Headers:         http.Header{"X-Session-Id": {"s1"}},
	}, h)
	if err != nil {
		t.Fatalf("step 1 failed: %v", err)
	}
	if got := resp1.Headers.Get("X-Router-Model"); got != "claude-opus-5-5-low" {
		t.Fatalf("expected claude-opus-5-5-low, got %s", got)
	}

	// 2. Architecture + auth risk -> claude-opus-5-5-high
	h.triageJSON = `{"task_type":"architecture","complexity":5,"risk_flags":["auth_security"],"is_continuation":false,"user_stuck":false,"needs_cross_review":false,"confidence":0.92}`
	body2, _ := json.Marshal(map[string]any{
		"model":    "smart-auto",
		"messages": []map[string]any{{"role": "user", "content": "Design OAuth PKCE flow"}},
	})
	resp2, err := p.executeWithHost(pluginapi.ExecutorRequest{
		Model:           "smart-auto",
		SourceFormat:    "openai",
		OriginalRequest: body2,
		Headers:         http.Header{"X-Session-Id": {"s2"}},
	}, h)
	if err != nil {
		t.Fatalf("step 2 failed: %v", err)
	}
	if got := resp2.Headers.Get("X-Router-Model"); got != "claude-opus-5-5-high" {
		t.Fatalf("expected claude-opus-5-5-high, got %s", got)
	}

	// 3. Tool-call loop stays locked on claude-opus-5-5-high
	h.triageJSON = `{"task_type":"review","complexity":5,"risk_flags":[],"is_continuation":false,"user_stuck":true,"needs_cross_review":true,"confidence":0.99}`
	body3, _ := json.Marshal(map[string]any{
		"model": "smart-auto",
		"messages": []map[string]any{
			{"role": "user", "content": "Design OAuth PKCE flow"},
			{"role": "assistant", "content": nil, "tool_calls": []map[string]any{{"id": "t1"}}},
			{"role": "tool", "tool_call_id": "t1", "content": "file contents"},
		},
	})
	resp3, err := p.executeWithHost(pluginapi.ExecutorRequest{
		Model:           "smart-auto",
		SourceFormat:    "openai",
		OriginalRequest: body3,
		Headers:         http.Header{"X-Session-Id": {"s2"}},
	}, h)
	if err != nil {
		t.Fatalf("step 3 failed: %v", err)
	}
	if got := resp3.Headers.Get("X-Router-Model"); got != "claude-opus-5-5-high" {
		t.Fatalf("expected tool_loop_lock on claude-opus-5-5-high, got %s", got)
	}

	// 4. Cross-family review switches Claude -> Gemini 4 Neon & strips thinking fields
	h.triageJSON = `{"task_type":"review","complexity":4,"risk_flags":["auth_security"],"is_continuation":false,"user_stuck":false,"needs_cross_review":true,"confidence":0.94}`
	body4, _ := json.Marshal(map[string]any{
		"model": "smart-auto",
		"messages": []map[string]any{
			{"role": "user", "content": "Design OAuth PKCE flow"},
			{
				"role":              "assistant",
				"reasoning_content": "private claude reasoning",
				"signature":         "sig_abc",
				"content": []map[string]any{
					{"type": "thinking", "thinking": "hidden"},
					{"type": "text", "text": "Here is the OAuth design"},
				},
			},
			{"role": "user", "content": "Review this plan and find edge cases"},
		},
	})
	resp4, err := p.executeWithHost(pluginapi.ExecutorRequest{
		Model:           "smart-auto",
		SourceFormat:    "openai",
		OriginalRequest: body4,
		Headers:         http.Header{"X-Session-Id": {"s2"}},
	}, h)
	if err != nil {
		t.Fatalf("step 4 failed: %v", err)
	}
	if got := resp4.Headers.Get("X-Router-Model"); got != "gemini-4-neon-high" {
		t.Fatalf("expected gemini-4-neon-high, got %s", got)
	}
	lastReq := h.executedCalls[len(h.executedCalls)-1]
	if strings.Contains(string(lastReq.Body), "private claude reasoning") || strings.Contains(string(lastReq.Body), "sig_abc") {
		t.Fatalf("expected thinking/signature stripped on family switch, got: %s", string(lastReq.Body))
	}

	// 5. Manual override @neon @xhigh strips tags
	body5, _ := json.Marshal(map[string]any{
		"model":    "smart-auto",
		"messages": []map[string]any{{"role": "user", "content": "@neon @xhigh solve hard graph bug"}},
	})
	resp5, err := p.executeWithHost(pluginapi.ExecutorRequest{
		Model:           "smart-auto",
		SourceFormat:    "openai",
		OriginalRequest: body5,
		Headers:         http.Header{"X-Session-Id": {"s5"}},
	}, h)
	if err != nil {
		t.Fatalf("step 5 failed: %v", err)
	}
	if got := resp5.Headers.Get("X-Router-Model"); got != "gemini-4-neon-xhigh" {
		t.Fatalf("expected gemini-4-neon-xhigh, got %s", got)
	}
	lastReq5 := h.executedCalls[len(h.executedCalls)-1]
	if strings.Contains(string(lastReq5.Body), "@neon") {
		t.Fatalf("expected leading @neon tag stripped, got: %s", string(lastReq5.Body))
	}

	// 6. Stream + automatic cross-family 429 fallback Claude -> Gemini
	h.fail429Model = "claude-opus-5-5-high"
	h.triageJSON = `{"task_type":"architecture","complexity":5,"risk_flags":["db_schema"],"is_continuation":false,"user_stuck":false,"needs_cross_review":false,"confidence":0.95}`
	body6, _ := json.Marshal(map[string]any{
		"model":    "smart-auto",
		"stream":   true,
		"messages": []map[string]any{{"role": "user", "content": "Zero downtime schema migration"}},
	})
	firstCalled := false
	err = p.executeStreamWithHost(context.Background(), pluginapi.ExecutorRequest{
		Model:           "smart-auto",
		SourceFormat:    "openai",
		OriginalRequest: body6,
		Headers:         http.Header{"X-Session-Id": {"s6"}},
	}, "client-stream-1", h, func() { firstCalled = true })
	if err != nil {
		t.Fatalf("step 6 stream fallback failed: %v", err)
	}
	if !firstCalled || len(h.emittedChunks) != 2 {
		t.Fatalf("expected 2 streamed chunks after fallback, got %d", len(h.emittedChunks))
	}
	lastStreamReq := h.executedCalls[len(h.executedCalls)-1]
	if lastStreamReq.Model != "gemini-4-neon-high" {
		t.Fatalf("expected 429 stream fallback to gemini-4-neon-high, got %s", lastStreamReq.Model)
	}

	// 7. Management endpoints (/catalog, /effective-config, /config HTML)
	catResp := handleManagementRequest(p, h, pluginapi.ManagementRequest{Method: http.MethodGet, Path: mgmtBasePath + "/catalog"})
	if catResp.StatusCode != http.StatusOK || !strings.Contains(string(catResp.Body), "qwen3.8-flash") {
		t.Fatalf("unexpected catalog response: %d", catResp.StatusCode)
	}
	effResp := handleManagementRequest(p, h, pluginapi.ManagementRequest{Method: http.MethodGet, Path: mgmtBasePath + "/effective-config"})
	if effResp.StatusCode != http.StatusOK || !strings.Contains(string(effResp.Body), "claude-opus-5-5-high") {
		t.Fatalf("unexpected effective-config response: %d", effResp.StatusCode)
	}
	htmlResp := handleManagementRequest(p, h, pluginapi.ManagementRequest{Method: http.MethodGet, Path: mgmtDashboardPath})
	if htmlResp.StatusCode != http.StatusOK || !strings.Contains(string(htmlResp.Body), "Smart Auto Router") {
		t.Fatalf("unexpected dashboard HTML response: %d", htmlResp.StatusCode)
	}
}
