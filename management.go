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

const (
	mgmtBasePath      = "/v0/management/plugins/" + pluginID
	mgmtDashboardPath = "/v0/resource/plugins/" + pluginID + "/config"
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
	Menu        string `json:"Menu"`
	Description string `json:"Description"`
}

func smartRouterManagementRegistration() managementRegistrationResponse {
	return managementRegistrationResponse{
		Routes: []managementRoute{
			{Method: http.MethodGet, Path: "/plugins/" + pluginID + "/catalog", Description: "List live chat models registered in CLIProxyAPI."},
			{Method: http.MethodGet, Path: "/plugins/" + pluginID + "/effective-config", Description: "Read saved config alongside auto-discovered effective model assignments."},
			{Method: http.MethodGet, Path: "/plugins/" + pluginID + "/decisions", Description: "List recent Smart Auto Router decisions and active session counts."},
		},
		Resources: []resourceRoute{
			{
				Path:        "/config",
				Menu:        "Smart Auto Router",
				Description: "Configure auto-router model tiers, roles, triage models, and inspect live routing decisions.",
			},
		},
	}
}

func handleManagementRequest(p *smartAutoRouterPlugin, host modelHost, req pluginapi.ManagementRequest) pluginapi.ManagementResponse {
	path := strings.TrimRight(strings.TrimSpace(req.Path), "/")

	if path == mgmtDashboardPath {
		return pluginapi.ManagementResponse{
			StatusCode: http.StatusOK,
			Headers:    http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
			Body:       routerDashboardHTML,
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
