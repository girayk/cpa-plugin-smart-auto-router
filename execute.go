package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	maxRecentDecisions = 200
	sessionTTL         = 4 * time.Hour
)

var retryableStatuses = map[int]bool{
	http.StatusTooManyRequests:     true,
	http.StatusInternalServerError: true,
	http.StatusBadGateway:          true,
	http.StatusServiceUnavailable:  true,
	529:                            true,
}

type decisionRecord struct {
	Timestamp       int64         `json:"ts"`
	SessionKey      string        `json:"session_key"`
	VirtualModel    string        `json:"virtual_model"`
	SelectedModel   string        `json:"selected_model"`
	FinalModel      string        `json:"final_model"`
	SelectedFamily  string        `json:"selected_family"`
	PreviousFamily  string        `json:"previous_family,omitempty"`
	FamilySwitched  bool          `json:"family_switched"`
	FallbackUsed    bool          `json:"fallback_used"`
	CooldownSkipped int           `json:"cooldown_skipped,omitempty"`
	Reason          string        `json:"reason"`
	EstimatedTokens int           `json:"estimated_tokens"`
	TriageMs        int64         `json:"triage_ms"`
	Features        *taskFeatures `json:"features,omitempty"`
	Status          int           `json:"status"`
	Stream          bool          `json:"stream"`
	Protocol        string        `json:"protocol"`
	PromptPreview   string        `json:"prompt_preview"`
}

type modelHost interface {
	Execute(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error)
	StartStream(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelStreamResponse, error)
	ReadStream(string) (pluginapi.HostModelStreamReadResponse, error)
	CloseStream(string) error
	Emit(string, []byte) error
	ClosePluginStream(string, string)
	Catalog() ([]catalogModel, error)
	Log(level, message string, fields map[string]any)
}

type smartAutoRouterPlugin struct {
	mu        sync.Mutex
	config    routerConfig
	sessions  map[string]sessionState
	decisions []decisionRecord
	cooldowns *cooldownTracker
	metrics   *metricsCollector
}

func newSmartAutoRouterPlugin(configYAML []byte, prev *smartAutoRouterPlugin) (*smartAutoRouterPlugin, pluginapi.Metadata, error) {
	cfg, err := decodeRouterConfig(configYAML)
	if err != nil {
		return nil, pluginapi.Metadata{}, err
	}
	p := &smartAutoRouterPlugin{
		config:    cfg,
		sessions:  make(map[string]sessionState),
		decisions: make([]decisionRecord, 0, 64),
		cooldowns: newCooldownTracker(cfg.CooldownSeconds, cfg.CooldownThreshold),
		metrics:   newMetricsCollector(),
	}
	if prev != nil {
		prev.mu.Lock()
		for k, v := range prev.sessions {
			p.sessions[k] = v
		}
		p.decisions = append(p.decisions, prev.decisions...)
		prevCooldowns := prev.cooldowns
		prevMetrics := prev.metrics
		prev.mu.Unlock()
		if prevCooldowns != nil {
			prevCooldowns.UpdateConfig(cfg.CooldownSeconds, cfg.CooldownThreshold)
			p.cooldowns = prevCooldowns
		}
		if prevMetrics != nil {
			p.metrics = prevMetrics
		}
	}

	meta := pluginapi.Metadata{
		Name:             pluginName,
		Version:          pluginVersion,
		Author:           "girayk",
		GitHubRepository: pluginRepo,
		Logo:             mgmtLogoPath,
		ConfigFields: []pluginapi.ConfigField{
			{Name: "enabled", Type: pluginapi.ConfigFieldTypeBoolean, Description: "Enable Smart Auto Router."},
			{Name: "log_path", Type: pluginapi.ConfigFieldTypeString, Description: "JSONL path for routing decision logs."},
			{Name: "cooldown_seconds", Type: pluginapi.ConfigFieldTypeInteger, Description: "Base circuit-breaker cooldown duration in seconds after transient failures (0 disables cooldown)."},
			{Name: "cooldown_threshold", Type: pluginapi.ConfigFieldTypeInteger, Description: "Consecutive transient failures required to trip a cooldown (HTTP 429 trips immediately)."},
			{Name: "triage", Type: pluginapi.ConfigFieldTypeObject, Description: "Internal fast LLM feature extractor configuration."},
			{Name: "thresholds", Type: pluginapi.ConfigFieldTypeObject, Description: "Warm cache and mega-context token thresholds."},
			{Name: "families", Type: pluginapi.ConfigFieldTypeObject, Description: "Per-family tier models (low/medium/high/xhigh). Leave empty for automatic live-catalog discovery."},
			{Name: "roles", Type: pluginapi.ConfigFieldTypeObject, Description: "Role assignments for default family, mega-context, cross-family review, and stuck escalation."},
			{Name: "fallbacks", Type: pluginapi.ConfigFieldTypeObject, Description: "Ordered fallback model chains on 429/5xx."},
		},
	}
	return p, meta, nil
}

func (p *smartAutoRouterPlugin) RegisterModels() pluginapi.ModelRegistrationResponse {
	p.mu.Lock()
	cfg := p.config
	p.mu.Unlock()

	resp := pluginapi.ModelRegistrationResponse{Provider: pluginID}
	if !cfg.Enabled {
		return resp
	}
	resp.Models = make([]pluginapi.ModelInfo, 0, len(cfg.VirtualModels))
	for _, vm := range cfg.VirtualModels {
		id := strings.TrimSpace(vm.ID)
		if id == "" {
			continue
		}
		ctxLen := vm.ContextLength
		if ctxLen <= 0 {
			ctxLen = 400000
		}
		maxOut := vm.MaxCompletionTokens
		if maxOut <= 0 {
			maxOut = 65536
		}
		resp.Models = append(resp.Models, pluginapi.ModelInfo{
			ID:                  id,
			Object:              "model",
			OwnedBy:             pluginID,
			DisplayName:         id,
			Name:                id,
			Description:         vm.Description,
			ContextLength:       ctxLen,
			InputTokenLimit:     ctxLen,
			MaxCompletionTokens: maxOut,
			OutputTokenLimit:    maxOut,
			UserDefined:         true,
		})
	}
	return resp
}

func (p *smartAutoRouterPlugin) RouteModel(req pluginapi.ModelRouteRequest) pluginapi.ModelRouteResponse {
	p.mu.Lock()
	cfg := p.config
	p.mu.Unlock()

	if !cfg.Enabled {
		return pluginapi.ModelRouteResponse{Handled: false}
	}
	if _, ok := cfg.matchVirtualModel(req.RequestedModel); !ok {
		return pluginapi.ModelRouteResponse{Handled: false}
	}
	return pluginapi.ModelRouteResponse{
		Handled:    true,
		TargetKind: pluginapi.ModelRouteTargetSelf,
		Reason:     pluginID + ":matched",
	}
}

type executionBody struct {
	body             []byte
	entryProtocol    string
	responseProtocol string
}

func extractExecutionBody(req pluginapi.ExecutorRequest) executionBody {
	source := normalizeProtocol(req.SourceFormat)
	format := normalizeProtocol(req.Format)
	if len(req.OriginalRequest) > 0 {
		entry := firstNonEmpty(source, inferProtocol(req.OriginalRequest), format, "openai")
		return executionBody{
			body:             bytes.Clone(req.OriginalRequest),
			entryProtocol:    entry,
			responseProtocol: firstNonEmpty(source, entry),
		}
	}
	if len(req.Payload) > 0 {
		entry := firstNonEmpty(format, inferProtocol(req.Payload), source, "openai")
		return executionBody{
			body:             bytes.Clone(req.Payload),
			entryProtocol:    entry,
			responseProtocol: firstNonEmpty(source, entry),
		}
	}
	entry := firstNonEmpty(source, format, "openai")
	return executionBody{entryProtocol: entry, responseProtocol: firstNonEmpty(source, entry)}
}

func (p *smartAutoRouterPlugin) decide(req pluginapi.ExecutorRequest, bodyInfo executionBody, host modelHost) (routingDecision, routerConfig, error) {
	p.mu.Lock()
	baseCfg := p.config
	now := time.Now()
	for k, s := range p.sessions {
		if now.Sub(s.UpdatedAt) > sessionTTL {
			delete(p.sessions, k)
		}
	}
	p.mu.Unlock()

	var liveModels []catalogModel
	if host != nil {
		if cat, err := host.Catalog(); err == nil {
			liveModels = cat
		}
	}
	cfg := buildEffectiveConfig(baseCfg, liveModels)

	vm, ok := cfg.matchVirtualModel(req.Model)
	if !ok {
		return routingDecision{}, cfg, fmt.Errorf("unknown virtual model %q", req.Model)
	}

	analysis := analyzePayload(bodyInfo.entryProtocol, bodyInfo.body)
	sessionKey := deriveSessionKey(req.Headers, bodyInfo.body, analysis.FirstUserText)

	p.mu.Lock()
	sess := p.sessions[sessionKey]
	p.mu.Unlock()

	availableSet := make(map[string]bool, len(liveModels))
	for _, item := range liveModels {
		availableSet[item.Model] = true
	}

	if analysis.IsToolLoop && sess.ActiveModel != "" {
		candidates := resolveLiveCandidates(sess.ActiveModel, cfg, liveModels)
		if len(candidates) == 0 || candidates[0] == "" {
			return routingDecision{}, cfg, fmt.Errorf("no eligible models found in CLIProxyAPI catalog")
		}
		firstBefore := candidates[0]
		candidates, skipped, allCooled := p.cooldowns.FilterCandidates(candidates)
		if len(skipped) > 0 {
			p.metrics.RecordCooldownSkips(len(skipped))
		}
		reason := "tool_loop_lock"
		if len(skipped) > 0 && candidates[0] != firstBefore {
			reason += fmt.Sprintf("->cooldown_skip(%s)", candidates[0])
		} else if allCooled {
			reason += fmt.Sprintf("->cooldown_deadlock(%s)", candidates[0])
		}
		selFam := detectFamily(candidates[0])
		return routingDecision{
			SessionKey:      sessionKey,
			Session:         sess,
			Analysis:        analysis,
			SelectedModel:   candidates[0],
			SelectedFamily:  selFam,
			PreviousFamily:  sess.ActiveFamily,
			FamilySwitched:  sess.ActiveFamily != "" && sess.ActiveFamily != selFam,
			CooldownSkipped: len(skipped),
			Reason:          reason,
			Candidates:      candidates,
		}, cfg, nil
	}

	overrides := parseOverrides(analysis.LastUserText, cfg)
	skipTriage := overrides.ExactModel != "" || (overrides.Family != "" && overrides.Tier != "") || vm.ForceReview

	var feat *taskFeatures
	var triageMs int64
	if !skipTriage {
		if llmFeat := runInternalTriage(host, cfg, availableSet, analysis.LastUserText, sess, analysis.EstimatedTokens, p.cooldowns, p.metrics); llmFeat != nil {
			feat = llmFeat
			triageMs = llmFeat.TriageMs
		}
	}
	if feat == nil {
		h := heuristicFeatures(analysis.LastUserText, sess)
		feat = &h
	}

	model, _, tier, reason := chooseModelFromFeatures(vm, *feat, overrides, sess, analysis.EstimatedTokens, cfg, p.cooldowns)
	cacheHit := strings.HasPrefix(reason, "sticky_continuation")
	escalated := strings.HasPrefix(reason, "stuck_escalation")
	candidates := resolveLiveCandidates(model, cfg, liveModels)
	if len(candidates) == 0 || candidates[0] == "" {
		return routingDecision{}, cfg, fmt.Errorf("no eligible models found in CLIProxyAPI catalog")
	}
	liveFirst := candidates[0]
	if liveFirst != model && model != "" {
		reason = reason + fmt.Sprintf("->live(%s)", liveFirst)
	}
	candidates, skipped, allCooled := p.cooldowns.FilterCandidates(candidates)
	if len(skipped) > 0 {
		p.metrics.RecordCooldownSkips(len(skipped))
	}
	primary := candidates[0]
	primaryFam := detectFamily(primary)
	if len(skipped) > 0 && primary != liveFirst {
		reason = reason + fmt.Sprintf("->cooldown_skip(%s)", primary)
	} else if allCooled {
		reason = reason + fmt.Sprintf("->cooldown_deadlock(%s)", primary)
	}

	return routingDecision{
		SessionKey:      sessionKey,
		Session:         sess,
		Analysis:        analysis,
		SelectedModel:   primary,
		SelectedFamily:  primaryFam,
		SelectedTier:    tier,
		PreviousFamily:  sess.ActiveFamily,
		FamilySwitched:  sess.ActiveFamily != "" && sess.ActiveFamily != primaryFam,
		CooldownSkipped: len(skipped),
		CacheHit:        cacheHit,
		Escalated:       escalated,
		Reason:          reason,
		Features:        feat,
		TriageMs:        triageMs,
		Overrides:       overrides,
		Candidates:      candidates,
	}, cfg, nil
}

func (p *smartAutoRouterPlugin) commitOutcome(cfg routerConfig, dec routingDecision, virtualModel, finalModel, protocol string, stream bool, status int, fallbackUsed bool, host modelHost) {
	finalFam := detectFamily(finalModel)
	switched := dec.PreviousFamily != "" && dec.PreviousFamily != finalFam

	p.mu.Lock()
	if status >= 200 && status < 400 {
		turns := dec.Session.TurnCount
		if !dec.Analysis.IsToolLoop {
			turns++
		}
		lastTask := dec.Session.LastTaskType
		if dec.Features != nil && dec.Features.TaskType != "" {
			lastTask = dec.Features.TaskType
		}
		p.sessions[dec.SessionKey] = sessionState{
			ActiveModel:  finalModel,
			ActiveFamily: finalFam,
			LastTaskType: lastTask,
			TurnCount:    turns,
			UpdatedAt:    time.Now(),
		}
	}

	preview := dec.Analysis.LastUserText
	if len(preview) > 140 {
		preview = preview[:140]
	}
	rec := decisionRecord{
		Timestamp:       time.Now().UnixMilli(),
		SessionKey:      dec.SessionKey,
		VirtualModel:    virtualModel,
		SelectedModel:   dec.SelectedModel,
		FinalModel:      finalModel,
		SelectedFamily:  finalFam,
		PreviousFamily:  dec.PreviousFamily,
		FamilySwitched:  switched,
		FallbackUsed:    fallbackUsed,
		CooldownSkipped: dec.CooldownSkipped,
		Reason:          dec.Reason,
		EstimatedTokens: dec.Analysis.EstimatedTokens,
		TriageMs:        dec.TriageMs,
		Features:        dec.Features,
		Status:          status,
		Stream:          stream,
		Protocol:        protocol,
		PromptPreview:   preview,
	}
	p.decisions = append(p.decisions, rec)
	if len(p.decisions) > maxRecentDecisions {
		p.decisions = p.decisions[len(p.decisions)-maxRecentDecisions:]
	}
	p.mu.Unlock()

	p.metrics.RecordRequest(finalModel, fallbackUsed, switched, dec.CacheHit, dec.Escalated)

	if cfg.LogPath != "" {
		go appendDecisionJSONL(cfg.LogPath, rec)
	}
	if host != nil {
		fields := map[string]any{
			"virtual":  virtualModel,
			"model":    finalModel,
			"switched": switched,
			"fallback": fallbackUsed,
			"reason":   dec.Reason,
			"tokens":   dec.Analysis.EstimatedTokens,
			"triageMs": dec.TriageMs,
			"status":   status,
		}
		if dec.CooldownSkipped > 0 {
			fields["cooldownSkipped"] = dec.CooldownSkipped
		}
		host.Log("info", "smart-auto-router decision", fields)
	}
}

func appendDecisionJSONL(logPath string, rec decisionRecord) {
	line, err := json.Marshal(rec)
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(logPath), 0o755)
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(line, '\n'))
}

func cloneValues(v url.Values) url.Values {
	if v == nil {
		return nil
	}
	out := make(url.Values, len(v))
	for k, vals := range v {
		out[k] = append([]string(nil), vals...)
	}
	return out
}

func hasHealthyCandidate(cooldowns *cooldownTracker, candidates []string) bool {
	for _, c := range candidates {
		if !cooldowns.IsCoolingDown(c) {
			return true
		}
	}
	return false
}

func (p *smartAutoRouterPlugin) executeWithHost(req pluginapi.ExecutorRequest, host modelHost) (pluginapi.ExecutorResponse, error) {
	if host == nil {
		return pluginapi.ExecutorResponse{}, statusError{status: http.StatusBadGateway, message: "host callback unavailable"}
	}
	bodyInfo := extractExecutionBody(req)
	dec, cfg, err := p.decide(req, bodyInfo, host)
	if err != nil {
		return pluginapi.ExecutorResponse{}, statusError{status: http.StatusBadRequest, message: err.Error()}
	}

	var lastErr error
	for idx, candidate := range dec.Candidates {
		if idx > 0 && p.cooldowns.IsCoolingDown(candidate) && hasHealthyCandidate(p.cooldowns, dec.Candidates[idx+1:]) {
			p.metrics.RecordCooldownSkips(1)
			dec.CooldownSkipped++
			continue
		}
		candFam := detectFamily(candidate)
		stripThinking := dec.PreviousFamily != "" && dec.PreviousFamily != candFam
		targetBody := prepareTargetRequestBody(bodyInfo.entryProtocol, bodyInfo.body, candidate, stripThinking, dec.Overrides.MatchedTags)

		resp, execErr := host.Execute(pluginapi.HostModelExecutionRequest{
			EntryProtocol: bodyInfo.entryProtocol,
			ExitProtocol:  bodyInfo.responseProtocol,
			Model:         candidate,
			Stream:        false,
			Body:          targetBody,
			Headers:       sanitizeNestedHeaders(req.Headers),
			Query:         cloneValues(req.Query),
			Alt:           req.Alt,
		})
		if execErr == nil && (resp.StatusCode == 0 || (resp.StatusCode >= 200 && resp.StatusCode < 300)) {
			status := resp.StatusCode
			if status == 0 {
				status = http.StatusOK
			}
			p.cooldowns.RecordSuccess(candidate)
			p.commitOutcome(cfg, dec, req.Model, candidate, bodyInfo.entryProtocol, false, status, idx > 0, host)
			hdrs := cloneHeader(resp.Headers)
			if hdrs == nil {
				hdrs = make(http.Header)
			}
			hdrs.Set("X-Router-Model", candidate)
			hdrs.Set("X-Router-Reason", dec.Reason)
			return pluginapi.ExecutorResponse{
				Payload: resp.Body,
				Headers: hdrs,
				Metadata: map[string]any{
					"virtual_model":  req.Model,
					"selected_model": candidate,
					"reason":         dec.Reason,
				},
			}, nil
		}

		status := extractErrorStatus(resp.StatusCode, execErr)
		if execErr != nil {
			lastErr = execErr
		} else {
			lastErr = statusError{status: status, message: fmt.Sprintf("model %s returned HTTP %d: %s", candidate, status, strings.TrimSpace(string(resp.Body)))}
		}
		if !errors.Is(execErr, context.Canceled) {
			p.metrics.RecordUpstreamError(status)
			if isTransientFailure(status, execErr) {
				p.cooldowns.RecordFailure(candidate, status, failureReason(status, execErr, resp.Body), resp.Headers)
			}
		}
		if idx == len(dec.Candidates)-1 || (status != 0 && !isTransientFailure(status, execErr)) {
			p.commitOutcome(cfg, dec, req.Model, candidate, bodyInfo.entryProtocol, false, status, idx > 0, host)
			return pluginapi.ExecutorResponse{}, lastErr
		}
	}
	return pluginapi.ExecutorResponse{}, lastErr
}

func (p *smartAutoRouterPlugin) executeStreamWithHost(ctx context.Context, req pluginapi.ExecutorRequest, pluginStreamID string, host modelHost, onFirstPayload func()) error {
	if host == nil {
		return statusError{status: http.StatusBadGateway, message: "host callback unavailable"}
	}
	bodyInfo := extractExecutionBody(req)
	dec, cfg, err := p.decide(req, bodyInfo, host)
	if err != nil {
		return statusError{status: http.StatusBadRequest, message: err.Error()}
	}

	var lastErr error
	for idx, candidate := range dec.Candidates {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if idx > 0 && p.cooldowns.IsCoolingDown(candidate) && hasHealthyCandidate(p.cooldowns, dec.Candidates[idx+1:]) {
			p.metrics.RecordCooldownSkips(1)
			dec.CooldownSkipped++
			continue
		}
		candFam := detectFamily(candidate)
		stripThinking := dec.PreviousFamily != "" && dec.PreviousFamily != candFam
		targetBody := prepareTargetRequestBody(bodyInfo.entryProtocol, bodyInfo.body, candidate, stripThinking, dec.Overrides.MatchedTags)

		startResp, startErr := host.StartStream(pluginapi.HostModelExecutionRequest{
			EntryProtocol: bodyInfo.entryProtocol,
			ExitProtocol:  bodyInfo.responseProtocol,
			Model:         candidate,
			Stream:        true,
			Body:          targetBody,
			Headers:       sanitizeNestedHeaders(req.Headers),
			Query:         cloneValues(req.Query),
			Alt:           req.Alt,
		})

		if startErr != nil || startResp.StatusCode >= 400 || strings.TrimSpace(startResp.StreamID) == "" {
			if startResp.StreamID != "" {
				_ = host.CloseStream(startResp.StreamID)
			}
			status := extractErrorStatus(startResp.StatusCode, startErr)
			if startErr != nil {
				lastErr = startErr
			} else {
				lastErr = statusError{status: status, message: fmt.Sprintf("stream model %s failed with HTTP %d", candidate, status)}
			}
			emptyStream := startErr == nil && status == 0 && strings.TrimSpace(startResp.StreamID) == ""
			if !errors.Is(startErr, context.Canceled) {
				p.metrics.RecordUpstreamError(status)
				if isTransientFailure(status, startErr) || emptyStream {
					p.cooldowns.RecordFailure(candidate, status, failureReason(status, lastErr, nil), startResp.Headers)
				}
			}
			if idx == len(dec.Candidates)-1 || (status != 0 && !isTransientFailure(status, startErr)) {
				p.commitOutcome(cfg, dec, req.Model, candidate, bodyInfo.entryProtocol, true, status, idx > 0, host)
				return lastErr
			}
			continue
		}

		receivedPayload := false
		emitFailed := false
		var streamErr error
		closeUpstream := sync.OnceFunc(func() {
			_ = host.CloseStream(startResp.StreamID)
		})
		stopCancel := context.AfterFunc(ctx, closeUpstream)

		for {
			if ctx.Err() != nil {
				streamErr = ctx.Err()
				break
			}
			chunk, readErr := host.ReadStream(startResp.StreamID)
			if readErr != nil {
				streamErr = readErr
				break
			}
			if strings.TrimSpace(chunk.Error) != "" {
				streamErr = statusError{status: http.StatusBadGateway, message: chunk.Error}
				break
			}
			if len(chunk.Payload) > 0 {
				if !receivedPayload && onFirstPayload != nil {
					onFirstPayload()
				}
				receivedPayload = true
				if emitErr := host.Emit(pluginStreamID, chunk.Payload); emitErr != nil {
					emitFailed = true
					streamErr = emitErr
					break
				}
			}
			if chunk.Done {
				break
			}
		}
		stopCancel()
		closeUpstream()

		if streamErr == nil {
			p.cooldowns.RecordSuccess(candidate)
			p.commitOutcome(cfg, dec, req.Model, candidate, bodyInfo.entryProtocol, true, http.StatusOK, idx > 0, host)
			return nil
		}
		lastErr = streamErr
		if !errors.Is(streamErr, context.Canceled) && !emitFailed {
			status := extractErrorStatus(0, streamErr)
			p.metrics.RecordUpstreamError(status)
			if isTransientFailure(status, streamErr) {
				p.cooldowns.RecordFailure(candidate, status, failureReason(status, streamErr, nil), startResp.Headers)
			}
		}
		if receivedPayload || idx == len(dec.Candidates)-1 {
			p.commitOutcome(cfg, dec, req.Model, candidate, bodyInfo.entryProtocol, true, http.StatusBadGateway, idx > 0, host)
			return streamErr
		}
	}
	return lastErr
}

type statusError struct {
	status  int
	message string
}

func (e statusError) Error() string { return e.message }

func registeredCatalogModels(inventory pluginapi.HostAuthModelsResponse) []catalogModel {
	models := make([]catalogModel, 0)
	seen := make(map[string]bool)
	for _, cred := range inventory.Credentials {
		prov := strings.ToLower(strings.TrimSpace(cred.Provider))
		if prov == "" || prov == pluginID {
			continue
		}
		for _, m := range cred.Models {
			m = strings.TrimSpace(m)
			if m == "" || seen[m] {
				continue
			}
			seen[m] = true
			models = append(models, catalogModel{
				Provider: prov,
				Model:    m,
				Family:   detectFamily(m),
			})
		}
	}
	slices.SortFunc(models, func(a, b catalogModel) int {
		if c := strings.Compare(a.Family, b.Family); c != 0 {
			return c
		}
		return strings.Compare(a.Model, b.Model)
	})
	return models
}
