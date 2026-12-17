package main

import (
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

type modelMetric struct {
	Model string  `json:"model"`
	Count int64   `json:"count"`
	Share float64 `json:"share"`
}

type metricsSnapshot struct {
	StartedAt       int64          `json:"started_at"`
	ResetAt         int64          `json:"reset_at"`
	TotalRequests   int64          `json:"total_requests"`
	TriageCalls     int64          `json:"triage_calls"`
	AvgTriageMs     float64        `json:"avg_triage_ms"`
	Fallbacks       int64          `json:"fallbacks"`
	CooldownSkips   int64          `json:"cooldown_skips"`
	CacheHits       int64          `json:"cache_hits"`
	CacheHitRate    float64        `json:"cache_hit_rate"`
	Escalations     int64          `json:"escalations"`
	Errors          int64          `json:"errors"`
	Errors429       int64          `json:"errors_429"`
	Errors5xx       int64          `json:"errors_5xx"`
	ErrorsOther     int64          `json:"errors_other"`
	FamilySwitches  int64          `json:"family_switches"`
	ActiveSessions  int            `json:"active_sessions"`
	Models          []modelMetric  `json:"models"`
	ActiveCooldowns []cooldownInfo `json:"active_cooldowns"`
}

type metricsCollector struct {
	mu             sync.Mutex
	now            func() time.Time
	startedAt      time.Time
	resetAt        time.Time
	totalRequests  int64
	triageCalls    int64
	triageTotalMs  int64
	fallbacks      int64
	cooldownSkips  int64
	cacheHits      int64
	escalations    int64
	errors         int64
	errors429      int64
	errors5xx      int64
	errorsOther    int64
	familySwitches int64
	modelCounts    map[string]int64
}

func newMetricsCollector() *metricsCollector {
	now := time.Now()
	return &metricsCollector{
		now:         time.Now,
		startedAt:   now,
		resetAt:     now,
		modelCounts: make(map[string]int64),
	}
}

func (m *metricsCollector) currentTime() time.Time {
	if m != nil && m.now != nil {
		return m.now()
	}
	return time.Now()
}

func (m *metricsCollector) RecordRequest(finalModel string, fallbackUsed, familySwitched, cacheHit, escalated bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.totalRequests++
	if model := strings.TrimSpace(finalModel); model != "" {
		m.modelCounts[model]++
	}
	if fallbackUsed {
		m.fallbacks++
	}
	if familySwitched {
		m.familySwitches++
	}
	if cacheHit {
		m.cacheHits++
	}
	if escalated {
		m.escalations++
	}
	m.mu.Unlock()
}

func (m *metricsCollector) RecordTriage(durationMs int64) {
	if m == nil {
		return
	}
	if durationMs < 0 {
		durationMs = 0
	}
	m.mu.Lock()
	m.triageCalls++
	m.triageTotalMs += durationMs
	m.mu.Unlock()
}

func (m *metricsCollector) RecordCooldownSkips(count int) {
	if m == nil || count <= 0 {
		return
	}
	m.mu.Lock()
	m.cooldownSkips += int64(count)
	m.mu.Unlock()
}

func (m *metricsCollector) RecordUpstreamError(status int) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.errors++
	switch {
	case status == http.StatusTooManyRequests:
		m.errors429++
	case status >= 500 && status < 600:
		m.errors5xx++
	default:
		m.errorsOther++
	}
	m.mu.Unlock()
}

func (m *metricsCollector) Snapshot(activeSessions int, cooldowns *cooldownTracker) metricsSnapshot {
	if m == nil {
		return metricsSnapshot{
			Models:          []modelMetric{},
			ActiveCooldowns: []cooldownInfo{},
		}
	}
	m.mu.Lock()
	snap := metricsSnapshot{
		StartedAt:      m.startedAt.UnixMilli(),
		ResetAt:        m.resetAt.UnixMilli(),
		TotalRequests:  m.totalRequests,
		TriageCalls:    m.triageCalls,
		Fallbacks:      m.fallbacks,
		CooldownSkips:  m.cooldownSkips,
		CacheHits:      m.cacheHits,
		Escalations:    m.escalations,
		Errors:         m.errors,
		Errors429:      m.errors429,
		Errors5xx:      m.errors5xx,
		ErrorsOther:    m.errorsOther,
		FamilySwitches: m.familySwitches,
		ActiveSessions: activeSessions,
		Models:         make([]modelMetric, 0, len(m.modelCounts)),
	}
	if m.triageCalls > 0 {
		snap.AvgTriageMs = round1(float64(m.triageTotalMs) / float64(m.triageCalls))
	}
	if m.totalRequests > 0 {
		snap.CacheHitRate = round1(float64(m.cacheHits) * 100 / float64(m.totalRequests))
	}
	for model, count := range m.modelCounts {
		share := 0.0
		if m.totalRequests > 0 {
			share = round1(float64(count) * 100 / float64(m.totalRequests))
		}
		snap.Models = append(snap.Models, modelMetric{
			Model: model,
			Count: count,
			Share: share,
		})
	}
	m.mu.Unlock()

	slices.SortFunc(snap.Models, func(a, b modelMetric) int {
		if a.Count != b.Count {
			if a.Count > b.Count {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Model, b.Model)
	})
	if cooldowns != nil {
		snap.ActiveCooldowns = cooldowns.ActiveCooldowns()
	} else {
		snap.ActiveCooldowns = []cooldownInfo{}
	}
	return snap
}

func (m *metricsCollector) Reset() int64 {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.currentTime()
	m.resetAt = now
	m.totalRequests = 0
	m.triageCalls = 0
	m.triageTotalMs = 0
	m.fallbacks = 0
	m.cooldownSkips = 0
	m.cacheHits = 0
	m.escalations = 0
	m.errors = 0
	m.errors429 = 0
	m.errors5xx = 0
	m.errorsOther = 0
	m.familySwitches = 0
	clear(m.modelCounts)
	return now.UnixMilli()
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}
