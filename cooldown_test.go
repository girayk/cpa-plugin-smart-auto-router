package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestCooldownTrackerStateTransitions(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	ct := newCooldownTracker(180, 2)
	ct.now = func() time.Time { return now }

	// 1st 5xx failure is below threshold (2) -> not cooling down.
	tripped, _ := ct.RecordFailure("m-a", http.StatusBadGateway, "bad gateway", nil)
	if tripped || ct.IsCoolingDown("m-a") {
		t.Fatalf("expected m-a not to trip on first 502 with threshold 2")
	}

	// 2nd consecutive 5xx failure -> trips for 180s.
	tripped, exp := ct.RecordFailure("m-a", http.StatusServiceUnavailable, "unavailable", nil)
	if !tripped || !ct.IsCoolingDown("m-a") {
		t.Fatalf("expected m-a to trip on second 5xx")
	}
	if !exp.Equal(now.Add(180 * time.Second)) {
		t.Fatalf("expected expiry +180s, got %v", exp.Sub(now))
	}

	// Skips cooled-down m-a while active.
	ordered, skipped, allCooled := ct.FilterCandidates([]string{"m-a", "m-b"})
	if allCooled || len(ordered) != 1 || ordered[0] != "m-b" || len(skipped) != 1 || skipped[0] != "m-a" {
		t.Fatalf("unexpected filter result: ordered=%v skipped=%v allCooled=%v", ordered, skipped, allCooled)
	}

	// HTTP 429 trips immediately on 1st failure.
	tripped, _ = ct.RecordFailure("m-429", http.StatusTooManyRequests, "rate limit", nil)
	if !tripped || !ct.IsCoolingDown("m-429") {
		t.Fatalf("expected HTTP 429 to trip immediately")
	}

	// Non-transient failures are ignored by isTransientFailure.
	for _, code := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
		if isTransientFailure(code, nil) {
			t.Fatalf("expected HTTP %d not to be transient", code)
		}
	}
	if isTransientFailure(0, context.Canceled) {
		t.Fatalf("expected context.Canceled not to be transient")
	}
	if !isTransientFailure(0, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded to be transient")
	}

	// Expires after 180s.
	now = now.Add(181 * time.Second)
	if ct.IsCoolingDown("m-a") {
		t.Fatalf("expected m-a cooldown to expire after 181s")
	}
	if len(ct.ActiveCooldowns()) != 0 {
		t.Fatalf("expected 0 active cooldowns after expiry")
	}

	// Success resets failure count and clears active cooldown.
	ct.RecordFailure("m-ok", http.StatusInternalServerError, "err", nil)
	ct.RecordSuccess("m-ok")
	tripped, _ = ct.RecordFailure("m-ok", http.StatusInternalServerError, "err", nil)
	if tripped {
		t.Fatalf("expected RecordSuccess to reset consecutive failure counter")
	}
	ct.RecordFailure("m-ok", http.StatusTooManyRequests, "429", nil)
	if !ct.IsCoolingDown("m-ok") {
		t.Fatalf("expected m-ok in cooldown after 429")
	}
	ct.RecordSuccess("m-ok")
	if ct.IsCoolingDown("m-ok") {
		t.Fatalf("expected RecordSuccess to clear active cooldown")
	}
}

func TestCooldownDeadlockGuard(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	ct := newCooldownTracker(180, 1)
	ct.now = func() time.Time { return now }

	ct.RecordFailure("m-late", http.StatusTooManyRequests, "429", http.Header{"Retry-After": {"300"}})
	ct.RecordFailure("m-early", http.StatusTooManyRequests, "429", nil)
	ct.RecordFailure("m-mid", http.StatusTooManyRequests, "429", http.Header{"Retry-After": {"240"}})

	ordered, skipped, allCooled := ct.FilterCandidates([]string{"m-late", "m-mid", "m-early"})
	if !allCooled || len(skipped) != 0 {
		t.Fatalf("expected allCooled=true, skipped=nil; got allCooled=%v skipped=%v", allCooled, skipped)
	}
	if len(ordered) != 1 || ordered[0] != "m-early" {
		t.Fatalf("expected earliest expiry m-early, got %v", ordered)
	}
}

func TestCooldownBackoffCapRetryAfterAndDisabled(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	ct := newCooldownTracker(180, 1)
	ct.now = func() time.Time { return now }

	// Repeated trips: 180 -> 360 -> 720 -> 900 (capped).
	wantSecs := []int{180, 360, 720, 900, 900}
	for i, want := range wantSecs {
		_, exp := ct.RecordFailure("m-exp", http.StatusBadGateway, "502", nil)
		got := int(exp.Sub(now).Seconds())
		if got != want {
			t.Fatalf("trip %d: expected %ds, got %ds", i+1, want, got)
		}
		now = exp.Add(time.Second)
	}

	// Retry-After in seconds (larger than base, capped at 900).
	_, exp := ct.RecordFailure("m-ra", http.StatusTooManyRequests, "429", http.Header{"Retry-After": {"400"}})
	if got := int(exp.Sub(now).Seconds()); got != 400 {
		t.Fatalf("expected Retry-After 400s, got %ds", got)
	}
	_, exp = ct.RecordFailure("m-ra-cap", http.StatusTooManyRequests, "429", http.Header{"Retry-After": {"99999"}})
	if got := int(exp.Sub(now).Seconds()); got != maxCooldownSeconds {
		t.Fatalf("expected Retry-After capped at %ds, got %ds", maxCooldownSeconds, got)
	}

	// Retry-After as HTTP-date.
	future := now.Add(500 * time.Second).UTC().Format(http.TimeFormat)
	_, exp = ct.RecordFailure("m-ra-date", http.StatusTooManyRequests, "429", http.Header{"Retry-After": {future}})
	if got := int(exp.Sub(now).Seconds()); got != 500 {
		t.Fatalf("expected HTTP-date Retry-After 500s, got %ds", got)
	}

	// Manual reset (single and all).
	if cleared := ct.Reset("m-ra"); cleared != 1 {
		t.Fatalf("expected cleared=1 for m-ra, got %d", cleared)
	}
	if ct.IsCoolingDown("m-ra") {
		t.Fatalf("expected m-ra cleared")
	}
	if cleared := ct.Reset(""); cleared != 3 { // m-exp (expired state entry), m-ra-cap, m-ra-date
		t.Fatalf("expected cleared=3 remaining tracked entries, got %d", cleared)
	}

	// Disabled when cooldown_seconds == 0.
	disabled := newCooldownTracker(0, 1)
	if tripped, _ := disabled.RecordFailure("m-x", http.StatusTooManyRequests, "429", nil); tripped {
		t.Fatalf("expected disabled cooldown tracker not to trip")
	}
	if disabled.IsCoolingDown("m-x") || len(disabled.ActiveCooldowns()) != 0 {
		t.Fatalf("expected disabled tracker never to report cooldown")
	}
}

func TestConfigCooldownDefaultsAndReconfigure(t *testing.T) {
	// Omitted fields in YAML default to 180 / 2.
	cfg, err := decodeRouterConfig([]byte("enabled: true\n"))
	if err != nil {
		t.Fatalf("decodeRouterConfig YAML: %v", err)
	}
	if cfg.CooldownSeconds != defaultCooldownSeconds || cfg.CooldownThreshold != defaultCooldownThreshold {
		t.Fatalf("expected defaults 180/2, got %d/%d", cfg.CooldownSeconds, cfg.CooldownThreshold)
	}

	// Omitted fields in JSON default to 180 / 2.
	cfgJSON, err := decodeRouterConfig([]byte(`{"enabled":true}`))
	if err != nil {
		t.Fatalf("decodeRouterConfig JSON: %v", err)
	}
	if cfgJSON.CooldownSeconds != defaultCooldownSeconds || cfgJSON.CooldownThreshold != defaultCooldownThreshold {
		t.Fatalf("expected JSON defaults 180/2, got %d/%d", cfgJSON.CooldownSeconds, cfgJSON.CooldownThreshold)
	}

	// Explicit cooldown_seconds: 0 disables cooldown.
	cfgZero, err := decodeRouterConfig([]byte(`{"enabled":true,"cooldown_seconds":0,"cooldown_threshold":4}`))
	if err != nil {
		t.Fatalf("decodeRouterConfig zero: %v", err)
	}
	if cfgZero.CooldownSeconds != 0 || cfgZero.CooldownThreshold != 4 {
		t.Fatalf("expected 0/4, got %d/%d", cfgZero.CooldownSeconds, cfgZero.CooldownThreshold)
	}

	// Negative cooldown clamped to 0; zero threshold defaults to 2.
	cfgNeg, err := decodeRouterConfig([]byte("cooldown_seconds: -10\ncooldown_threshold: 0\n"))
	if err != nil {
		t.Fatalf("decodeRouterConfig neg: %v", err)
	}
	if cfgNeg.CooldownSeconds != 0 || cfgNeg.CooldownThreshold != defaultCooldownThreshold {
		t.Fatalf("expected 0/2, got %d/%d", cfgNeg.CooldownSeconds, cfgNeg.CooldownThreshold)
	}

	// Reconfigure preserves active cooldowns and metrics while applying new settings.
	p1, _, err := newSmartAutoRouterPlugin([]byte("enabled: true\ncooldown_seconds: 180\n"), nil)
	if err != nil {
		t.Fatalf("p1: %v", err)
	}
	p1.cooldowns.RecordFailure("claude-x", http.StatusTooManyRequests, "429", nil)
	p1.metrics.RecordRequest("gemini-x", false, false, false, false)

	p2, _, err := newSmartAutoRouterPlugin([]byte("enabled: true\ncooldown_seconds: 60\ncooldown_threshold: 3\n"), p1)
	if err != nil {
		t.Fatalf("p2: %v", err)
	}
	if !p2.cooldowns.IsCoolingDown("claude-x") {
		t.Fatalf("expected reconfigure to preserve active cooldown")
	}
	if snap := p2.metrics.Snapshot(0, p2.cooldowns); snap.TotalRequests != 1 {
		t.Fatalf("expected reconfigure to preserve metrics, got %d", snap.TotalRequests)
	}
	if p2.config.CooldownSeconds != 60 || p2.config.CooldownThreshold != 3 {
		t.Fatalf("expected updated config 60/3, got %d/%d", p2.config.CooldownSeconds, p2.config.CooldownThreshold)
	}
}

func TestMetricsCollectorSnapshotResetAndConcurrency(t *testing.T) {
	base := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	now := base
	mc := newMetricsCollector()
	mc.now = func() time.Time { return now }
	mc.startedAt = base
	mc.resetAt = base

	mc.RecordRequest("claude-high", false, false, true, false)
	mc.RecordRequest("claude-high", false, false, false, false)
	mc.RecordRequest("gemini-high", true, true, false, true)
	mc.RecordTriage(100)
	mc.RecordTriage(200)
	mc.RecordCooldownSkips(2)
	mc.RecordUpstreamError(http.StatusTooManyRequests)
	mc.RecordUpstreamError(http.StatusBadGateway)
	mc.RecordUpstreamError(0)

	snap := mc.Snapshot(5, nil)
	if snap.TotalRequests != 3 || snap.TriageCalls != 2 || snap.AvgTriageMs != 150 {
		t.Fatalf("unexpected totals/triage: %+v", snap)
	}
	if snap.Fallbacks != 1 || snap.FamilySwitches != 1 || snap.CacheHits != 1 || snap.Escalations != 1 || snap.CooldownSkips != 2 {
		t.Fatalf("unexpected counters: %+v", snap)
	}
	if snap.CacheHitRate != 33.3 {
		t.Fatalf("expected cache_hit_rate 33.3, got %v", snap.CacheHitRate)
	}
	if snap.Errors != 3 || snap.Errors429 != 1 || snap.Errors5xx != 1 || snap.ErrorsOther != 1 {
		t.Fatalf("unexpected error breakdown: %+v", snap)
	}
	if snap.ActiveSessions != 5 {
		t.Fatalf("expected active_sessions 5, got %d", snap.ActiveSessions)
	}
	if len(snap.Models) != 2 || snap.Models[0].Model != "claude-high" || snap.Models[0].Count != 2 || snap.Models[0].Share != 66.7 {
		t.Fatalf("unexpected model breakdown: %+v", snap.Models)
	}

	now = base.Add(10 * time.Minute)
	resetAt := mc.Reset()
	if resetAt != now.UnixMilli() {
		t.Fatalf("expected resetAt %d, got %d", now.UnixMilli(), resetAt)
	}
	after := mc.Snapshot(0, nil)
	if after.StartedAt != base.UnixMilli() || after.ResetAt != now.UnixMilli() {
		t.Fatalf("expected started_at preserved and reset_at updated: %+v", after)
	}
	if after.TotalRequests != 0 || after.Errors != 0 || len(after.Models) != 0 {
		t.Fatalf("expected zeroed metrics after reset: %+v", after)
	}

	// Concurrent writes + snapshots under -race.
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				mc.RecordRequest("m1", j%2 == 0, false, j%3 == 0, false)
				mc.RecordTriage(10)
				mc.RecordCooldownSkips(1)
				mc.RecordUpstreamError(http.StatusTooManyRequests)
				_ = mc.Snapshot(1, nil)
			}
		}()
	}
	wg.Wait()
	if got := mc.Snapshot(0, nil).TotalRequests; got != 400 {
		t.Fatalf("expected 400 concurrent requests, got %d", got)
	}
}

func TestRoutingCooldownIntegrationAndManagementAPI(t *testing.T) {
	p, h := newTestPluginAndHost(t)
	h.fail429Model = "claude-opus-5-5-high"
	h.triageJSON = `{"task_type":"architecture","complexity":5,"risk_flags":["auth_security"],"is_continuation":false,"user_stuck":false,"needs_cross_review":false,"confidence":0.95}`

	makeReq := func(session, prompt string) pluginapi.ExecutorRequest {
		body, _ := json.Marshal(map[string]any{
			"model":    "smart-auto",
			"messages": []map[string]any{{"role": "user", "content": prompt}},
		})
		return pluginapi.ExecutorRequest{
			Model:           "smart-auto",
			SourceFormat:    "openai",
			OriginalRequest: body,
			Headers:         http.Header{"X-Session-Id": {session}},
		}
	}

	// 1st request: calls claude-opus-5-5-high -> 429 -> falls back to gemini-4-neon-high & trips cooldown.
	resp1, err := p.executeWithHost(makeReq("c1", "Design OAuth system"), h)
	if err != nil {
		t.Fatalf("req 1 failed: %v", err)
	}
	if got := resp1.Headers.Get("X-Router-Model"); got != "gemini-4-neon-high" {
		t.Fatalf("expected fallback to gemini-4-neon-high, got %s", got)
	}
	if len(h.executedCalls) != 2 {
		t.Fatalf("expected 2 upstream calls (primary + fallback), got %d", len(h.executedCalls))
	}

	// 2nd request: claude-opus-5-5-high is in cooldown -> skipped directly without calling it.
	h.executedCalls = nil
	h.fail429Model = ""
	resp2, err := p.executeWithHost(makeReq("c2", "Design RBAC schema"), h)
	if err != nil {
		t.Fatalf("req 2 failed: %v", err)
	}
	if got := resp2.Headers.Get("X-Router-Model"); got != "gemini-4-neon-high" {
		t.Fatalf("expected gemini-4-neon-high on cooldown skip, got %s", got)
	}
	if len(h.executedCalls) != 1 || h.executedCalls[0].Model != "gemini-4-neon-high" {
		t.Fatalf("expected claude-opus-5-5-high skipped directly, calls=%+v", h.executedCalls)
	}
	if !strings.Contains(resp2.Headers.Get("X-Router-Reason"), "cooldown_skip(gemini-4-neon-high)") {
		t.Fatalf("expected cooldown_skip reason annotation, got %s", resp2.Headers.Get("X-Router-Reason"))
	}

	// Management GET /metrics reports 2 requests, 1 fallback, 1 cooldown_skip, 1 error_429, 1 active cooldown.
	mResp := handleManagementRequest(p, h, pluginapi.ManagementRequest{Method: http.MethodGet, Path: mgmtBasePath + "/metrics"})
	if mResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /metrics status %d", mResp.StatusCode)
	}
	var snap metricsSnapshot
	if err := json.Unmarshal(mResp.Body, &snap); err != nil {
		t.Fatalf("unmarshal metrics: %v", err)
	}
	if snap.TotalRequests != 2 || snap.Fallbacks != 1 || snap.CooldownSkips != 1 || snap.Errors429 != 1 || len(snap.ActiveCooldowns) != 1 {
		t.Fatalf("unexpected metrics snapshot: %+v", snap)
	}
	if snap.TriageCalls != 2 {
		t.Fatalf("expected 2 triage calls, got %d", snap.TriageCalls)
	}

	// Method checks.
	if r := handleManagementRequest(p, h, pluginapi.ManagementRequest{Method: http.MethodPost, Path: mgmtBasePath + "/metrics"}); r.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for POST /metrics, got %d", r.StatusCode)
	}
	if r := handleManagementRequest(p, h, pluginapi.ManagementRequest{Method: http.MethodGet, Path: mgmtBasePath + "/metrics/reset"}); r.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for GET /metrics/reset, got %d", r.StatusCode)
	}
	if r := handleManagementRequest(p, h, pluginapi.ManagementRequest{Method: http.MethodGet, Path: mgmtBasePath + "/cooldowns/reset"}); r.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for GET /cooldowns/reset, got %d", r.StatusCode)
	}

	// GET /cooldowns lists claude-opus-5-5-high.
	cResp := handleManagementRequest(p, h, pluginapi.ManagementRequest{Method: http.MethodGet, Path: mgmtBasePath + "/cooldowns"})
	if cResp.StatusCode != http.StatusOK || !strings.Contains(string(cResp.Body), "claude-opus-5-5-high") {
		t.Fatalf("unexpected GET /cooldowns: %d %s", cResp.StatusCode, string(cResp.Body))
	}

	// POST /cooldowns/reset for a single model via JSON body.
	p.cooldowns.RecordFailure("gpt-6.3-astra", http.StatusTooManyRequests, "429", nil)
	rSingle := handleManagementRequest(p, h, pluginapi.ManagementRequest{
		Method: http.MethodPost,
		Path:   mgmtBasePath + "/cooldowns/reset",
		Body:   []byte(`{"model":"claude-opus-5-5-high"}`),
	})
	if rSingle.StatusCode != http.StatusOK {
		t.Fatalf("POST /cooldowns/reset single status %d", rSingle.StatusCode)
	}
	if p.cooldowns.IsCoolingDown("claude-opus-5-5-high") || !p.cooldowns.IsCoolingDown("gpt-6.3-astra") {
		t.Fatalf("expected only claude-opus-5-5-high cleared")
	}

	// POST /cooldowns/reset via query param.
	rQuery := handleManagementRequest(p, h, pluginapi.ManagementRequest{
		Method: http.MethodPost,
		Path:   mgmtBasePath + "/cooldowns/reset",
		Query:  url.Values{"model": {"gpt-6.3-astra"}},
	})
	if rQuery.StatusCode != http.StatusOK || len(p.cooldowns.ActiveCooldowns()) != 0 {
		t.Fatalf("expected query reset to clear gpt-6.3-astra: %d", rQuery.StatusCode)
	}

	// POST /cooldowns/reset clears all when empty.
	p.cooldowns.RecordFailure("claude-opus-5-5-high", http.StatusTooManyRequests, "429", nil)
	p.cooldowns.RecordFailure("gemini-4-neon-high", http.StatusTooManyRequests, "429", nil)
	rAll := handleManagementRequest(p, h, pluginapi.ManagementRequest{Method: http.MethodPost, Path: mgmtBasePath + "/cooldowns/reset"})
	if rAll.StatusCode != http.StatusOK || len(p.cooldowns.ActiveCooldowns()) != 0 {
		t.Fatalf("expected reset all to clear cooldowns: %d", rAll.StatusCode)
	}

	// POST /metrics/reset zeroes counters.
	mrResp := handleManagementRequest(p, h, pluginapi.ManagementRequest{Method: http.MethodPost, Path: mgmtBasePath + "/metrics/reset"})
	if mrResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /metrics/reset status %d", mrResp.StatusCode)
	}
	if p.metrics.Snapshot(0, p.cooldowns).TotalRequests != 0 {
		t.Fatalf("expected 0 requests after metrics reset")
	}

	// Registration includes all 4 new routes.
	reg := smartRouterManagementRegistration()
	wantPaths := map[string]bool{
		"GET:/plugins/" + pluginID + "/metrics":          false,
		"POST:/plugins/" + pluginID + "/metrics/reset":   false,
		"GET:/plugins/" + pluginID + "/cooldowns":        false,
		"POST:/plugins/" + pluginID + "/cooldowns/reset": false,
	}
	for _, rt := range reg.Routes {
		key := rt.Method + ":" + rt.Path
		if _, ok := wantPaths[key]; ok {
			wantPaths[key] = true
		}
	}
	for k, seen := range wantPaths {
		if !seen {
			t.Fatalf("missing registered route %s", k)
		}
	}

	// Dashboard preserves theme sync, 196px toolbar clearance, Bearer auth, and new controls.
	html := string(routerDashboardHTML)
	for _, needle := range []string{
		`data-host-theme`,
		`padding-right: 196px`,
		`Authorization`,
		`tabBtnMetrics`,
		`cfgCooldownSeconds`,
		`cfgCooldownThreshold`,
		`Clear Cooldowns`,
		`Reset Metrics`,
	} {
		if !strings.Contains(html, needle) {
			t.Fatalf("dashboard.html missing expected marker %q", needle)
		}
	}
}

func TestWarmCacheAndTriageSkipCooledModels(t *testing.T) {
	// Warm-cache hysteresis skips cooled-down sticky family model.
	p, _ := newTestPluginAndHost(t)
	cfg := buildEffectiveConfig(p.config, []catalogModel{
		{Provider: "claude", Model: "claude-opus-5-5-medium", Family: "claude"},
		{Provider: "gemini", Model: "gemini-4-neon-medium", Family: "gemini"},
	})
	vm := cfg.VirtualModels[0]
	feat := taskFeatures{TaskType: "coding", Complexity: 3, IsContinuation: true, Confidence: 0.9}
	sess := sessionState{ActiveModel: "gemini-4-neon-medium", ActiveFamily: "gemini", TurnCount: 3}

	mHealthy, _, _, reasonHealthy := chooseModelFromFeatures(vm, feat, overrideResult{}, sess, 25000, cfg, p.cooldowns)
	if mHealthy != "gemini-4-neon-medium" || !strings.HasPrefix(reasonHealthy, "sticky_continuation") {
		t.Fatalf("expected sticky gemini when healthy, got %s (%s)", mHealthy, reasonHealthy)
	}

	p.cooldowns.RecordFailure("gemini-4-neon-medium", http.StatusTooManyRequests, "429", nil)
	mCooled, _, _, reasonCooled := chooseModelFromFeatures(vm, feat, overrideResult{}, sess, 25000, cfg, p.cooldowns)
	if mCooled != "claude-opus-5-5-medium" || strings.HasPrefix(reasonCooled, "sticky_continuation") {
		t.Fatalf("expected cooled sticky gemini to be skipped in favor of claude, got %s (%s)", mCooled, reasonCooled)
	}

	// Triage skips cooled-down triage model and picks the next healthy one.
	p.cooldowns.Reset("")
	p.cooldowns.RecordFailure("fast-1", http.StatusTooManyRequests, "429", nil)
	triageHost := &scriptedHost{
		catalog: []catalogModel{
			{Provider: "qwen", Model: "fast-1", Family: "qwen"},
			{Provider: "gemini", Model: "fast-2", Family: "gemini"},
		},
		onExecute: func(req pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
			if req.Model == "fast-1" {
				return pluginapi.HostModelExecutionResponse{}, errors.New("should not call cooled triage model")
			}
			body, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{{
					"message": map[string]any{"content": `{"task_type":"quick_qa","complexity":1,"confidence":0.95}`},
				}},
			})
			return pluginapi.HostModelExecutionResponse{StatusCode: 200, Body: body}, nil
		},
	}
	triageCfg := defaultRouterConfig()
	triageCfg.Triage.Models = []string{"fast-1", "fast-2"}
	gotFeat := runInternalTriage(triageHost, triageCfg, map[string]bool{"fast-1": true, "fast-2": true}, "hi", sessionState{}, 100, p.cooldowns, p.metrics)
	if gotFeat == nil || gotFeat.Source != "llm:fast-2" {
		t.Fatalf("expected triage to use fast-2, got %+v", gotFeat)
	}
	if p.metrics.Snapshot(0, p.cooldowns).CooldownSkips != 1 {
		t.Fatalf("expected 1 cooldown skip recorded for triage")
	}
}

func TestRoutingDeadlockGuardEndToEnd(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	p, h := newTestPluginAndHost(t)
	p.cooldowns.now = func() time.Time { return now }
	h.catalog = []catalogModel{
		{Provider: "claude", Model: "claude-opus-5-5-high", Family: "claude"},
		{Provider: "gemini", Model: "gemini-4-neon-high", Family: "gemini"},
	}
	p.cooldowns.RecordFailure("claude-opus-5-5-high", http.StatusTooManyRequests, "429", http.Header{"Retry-After": {"600"}})
	p.cooldowns.RecordFailure("gemini-4-neon-high", http.StatusTooManyRequests, "429", http.Header{"Retry-After": {"200"}})

	body, _ := json.Marshal(map[string]any{
		"model":    "smart-auto",
		"messages": []map[string]any{{"role": "user", "content": "Design OAuth system"}},
	})
	resp, err := p.executeWithHost(pluginapi.ExecutorRequest{
		Model:           "smart-auto",
		SourceFormat:    "openai",
		OriginalRequest: body,
		Headers:         http.Header{"X-Session-Id": {"dl1"}},
	}, h)
	if err != nil {
		t.Fatalf("deadlock guard request failed: %v", err)
	}
	if got := resp.Headers.Get("X-Router-Model"); got != "gemini-4-neon-high" {
		t.Fatalf("expected earliest-expiry gemini-4-neon-high, got %s", got)
	}
	if !strings.Contains(resp.Headers.Get("X-Router-Reason"), "cooldown_deadlock(gemini-4-neon-high)") {
		t.Fatalf("expected cooldown_deadlock annotation, got %s", resp.Headers.Get("X-Router-Reason"))
	}
	// Successful response on gemini-4-neon-high clears its cooldown.
	if p.cooldowns.IsCoolingDown("gemini-4-neon-high") {
		t.Fatalf("expected successful response to clear cooldown")
	}
}

type scriptedHost struct {
	catalog   []catalogModel
	onExecute func(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error)
}

func (s *scriptedHost) Catalog() ([]catalogModel, error) { return s.catalog, nil }
func (s *scriptedHost) Log(_, _ string, _ map[string]any) {
}
func (s *scriptedHost) Execute(req pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
	return s.onExecute(req)
}
func (s *scriptedHost) StartStream(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelStreamResponse, error) {
	return pluginapi.HostModelStreamResponse{}, errors.New("not implemented")
}
func (s *scriptedHost) ReadStream(string) (pluginapi.HostModelStreamReadResponse, error) {
	return pluginapi.HostModelStreamReadResponse{}, errors.New("not implemented")
}
func (s *scriptedHost) CloseStream(string) error      { return nil }
func (s *scriptedHost) Emit(string, []byte) error     { return nil }
func (s *scriptedHost) ClosePluginStream(_, _ string) {}
