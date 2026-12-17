package main

import (
	_ "embed"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

//go:embed dashboard.html
var routerDashboardHTML []byte

//go:embed logo.png
var routerLogoPNG []byte

const (
	mgmtBasePath      = "/v0/management/plugins/" + pluginID
	mgmtDashboardPath = "/v0/resource/plugins/" + pluginID + "/config"
	mgmtLogoPath      = "/v0/resource/plugins/" + pluginID + "/logo.png"
)

type managementRegistrationResponse struct {
	Routes    []managementRoute `json:"routes,omitempty"`
	Resources []resourceRoute   `json:"resources,omitempty"`
}

type managementRoute struct {
	Method      string `json:"Method"`
	Path        string `json:"Path"`
	Description string `json:"Description,omitempty"`
}

type resourceRoute struct {
	Path        string `json:"Path"`
	Menu        string `json:"Menu,omitempty"`
	Description string `json:"Description,omitempty"`
}

func smartRouterManagementRegistration() managementRegistrationResponse {
	return managementRegistrationResponse{
		Routes: []managementRoute{
			{Method: http.MethodGet, Path: "/plugins/" + pluginID + "/catalog", Description: "List live chat models registered in CLIProxyAPI."},
			{Method: http.MethodGet, Path: "/plugins/" + pluginID + "/effective-config", Description: "Read saved config alongside auto-discovered effective model assignments."},
			{Method: http.MethodGet, Path: "/plugins/" + pluginID + "/decisions", Description: "List recent Smart Auto Router decisions and active session counts."},
			{Method: http.MethodGet, Path: "/plugins/" + pluginID + "/metrics", Description: "Read in-memory routing metrics, per-model distribution, and active cooldowns."},
			{Method: http.MethodPost, Path: "/plugins/" + pluginID + "/metrics/reset", Description: "Reset in-memory routing metrics counters."},
			{Method: http.MethodGet, Path: "/plugins/" + pluginID + "/cooldowns", Description: "List currently active model circuit-breaker cooldowns."},
			{Method: http.MethodPost, Path: "/plugins/" + pluginID + "/cooldowns/reset", Description: "Clear all active cooldowns, or a single model passed via JSON body or query."},
		},
		Resources: []resourceRoute{
			{
				Path:        "/config",
				Menu:        "Smart Auto Router",
				Description: "Configure auto-router model tiers, roles, triage models, and inspect live routing decisions.",
			},
			{
				Path: "/logo.png",
			},
		},
	}
}

func handleManagementRequest(p *smartAutoRouterPlugin, host modelHost, req pluginapi.ManagementRequest) pluginapi.ManagementResponse {
	path := strings.TrimRight(strings.TrimSpace(req.Path), "/")
	method := strings.ToUpper(strings.TrimSpace(req.Method))

	if path == mgmtDashboardPath {
		return pluginapi.ManagementResponse{
			StatusCode: http.StatusOK,
			Headers:    http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
			Body:       routerDashboardHTML,
		}
	}

	if path == mgmtLogoPath {
		return pluginapi.ManagementResponse{
			StatusCode: http.StatusOK,
			Headers: http.Header{
				"Content-Type":  []string{"image/png"},
				"Cache-Control": []string{"public, max-age=86400"},
			},
			Body: routerLogoPNG,
		}
	}

	if path == mgmtBasePath+"/catalog" {
		var models []catalogModel
		if host != nil {
			if m, err := host.Catalog(); err == nil {
				models = m
			}
		}
		chatModels := make([]catalogModel, 0, len(models))
		for _, item := range models {
			if !isNonChatSpecialtyModel(item.Model) {
				chatModels = append(chatModels, item)
			}
		}
		autoEff := buildEffectiveConfig(defaultRouterConfig(), models)
		return jsonMgmtResponse(http.StatusOK, map[string]any{
			"count":           len(chatModels),
			"models":          chatModels,
			"auto_discovered": autoEff,
		})
	}

	if path == mgmtBasePath+"/effective-config" {
		baseCfg := defaultRouterConfig()
		if p != nil {
			p.mu.Lock()
			baseCfg = p.config
			p.mu.Unlock()
		}
		var models []catalogModel
		if host != nil {
			if m, err := host.Catalog(); err == nil {
				models = m
			}
		}
		effCfg := buildEffectiveConfig(baseCfg, models)
		return jsonMgmtResponse(http.StatusOK, map[string]any{
			"config":    baseCfg,
			"effective": effCfg,
		})
	}

	if path == mgmtBasePath+"/decisions" {
		if p == nil {
			return jsonMgmtResponse(http.StatusOK, map[string]any{"active_sessions": 0, "decisions": []any{}})
		}
		p.mu.Lock()
		activeSessions := len(p.sessions)
		list := append([]decisionRecord(nil), p.decisions...)
		p.mu.Unlock()
		return jsonMgmtResponse(http.StatusOK, map[string]any{
			"active_sessions": activeSessions,
			"decisions":       list,
		})
	}

	if path == mgmtBasePath+"/metrics" {
		if method != "" && method != http.MethodGet {
			return jsonMgmtResponse(http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		}
		if p == nil {
			return jsonMgmtResponse(http.StatusOK, newMetricsCollector().Snapshot(0, nil))
		}
		p.mu.Lock()
		activeSessions := len(p.sessions)
		p.mu.Unlock()
		return jsonMgmtResponse(http.StatusOK, p.metrics.Snapshot(activeSessions, p.cooldowns))
	}

	if path == mgmtBasePath+"/metrics/reset" {
		if method != http.MethodPost {
			return jsonMgmtResponse(http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		}
		if p == nil {
			return jsonMgmtResponse(http.StatusOK, map[string]any{"ok": true, "reset_at": 0})
		}
		resetAt := p.metrics.Reset()
		return jsonMgmtResponse(http.StatusOK, map[string]any{"ok": true, "reset_at": resetAt})
	}

	if path == mgmtBasePath+"/cooldowns" {
		if method != "" && method != http.MethodGet {
			return jsonMgmtResponse(http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		}
		if p == nil {
			def := defaultRouterConfig()
			return jsonMgmtResponse(http.StatusOK, map[string]any{
				"count":              0,
				"cooldowns":          []cooldownInfo{},
				"cooldown_seconds":   def.CooldownSeconds,
				"cooldown_threshold": def.CooldownThreshold,
			})
		}
		p.mu.Lock()
		cfg := p.config
		p.mu.Unlock()
		list := p.cooldowns.ActiveCooldowns()
		return jsonMgmtResponse(http.StatusOK, map[string]any{
			"count":              len(list),
			"cooldowns":          list,
			"cooldown_seconds":   cfg.CooldownSeconds,
			"cooldown_threshold": cfg.CooldownThreshold,
		})
	}

	if path == mgmtBasePath+"/cooldowns/reset" {
		if method != http.MethodPost {
			return jsonMgmtResponse(http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		}
		if p == nil {
			return jsonMgmtResponse(http.StatusOK, map[string]any{"ok": true, "cleared": 0, "cooldowns": []cooldownInfo{}})
		}
		var model string
		if len(req.Body) > 0 {
			var body struct {
				Model string `json:"model"`
			}
			if err := json.Unmarshal(req.Body, &body); err != nil {
				return jsonMgmtResponse(http.StatusBadRequest, map[string]any{"error": "invalid JSON body"})
			}
			model = strings.TrimSpace(body.Model)
		}
		if model == "" && req.Query != nil {
			model = strings.TrimSpace(req.Query.Get("model"))
		}
		cleared := p.cooldowns.Reset(model)
		return jsonMgmtResponse(http.StatusOK, map[string]any{
			"ok":        true,
			"cleared":   cleared,
			"model":     model,
			"cooldowns": p.cooldowns.ActiveCooldowns(),
		})
	}

	return jsonMgmtResponse(http.StatusNotFound, map[string]any{"error": "not found: " + path})
}

func jsonMgmtResponse(status int, payload any) pluginapi.ManagementResponse {
	b, _ := json.Marshal(payload)
	return pluginapi.ManagementResponse{
		StatusCode: status,
		Headers:    http.Header{"Content-Type": []string{"application/json"}},
		Body:       b,
	}
}
