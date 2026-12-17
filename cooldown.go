package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type cooldownState struct {
	failures    int
	trips       int
	lastStatus  int
	lastReason  string
	lastFailure time.Time
	expiresAt   time.Time
}

type cooldownInfo struct {
	Model            string `json:"model"`
	Failures         int    `json:"failures"`
	Trips            int    `json:"trips"`
	LastStatus       int    `json:"last_status"`
	LastReason       string `json:"last_reason,omitempty"`
	RemainingSeconds int    `json:"remaining_seconds"`
	ExpiresAt        int64  `json:"expires_at"`
}

// cooldownTracker implements a thread-safe, in-memory per-model circuit breaker.
// HTTP 429 trips cooldown immediately; other transient failures (5xx, 529, and
// upstream/timeout errors) trip once consecutive failures reach threshold.
// Repeated trips before a successful response apply capped exponential backoff
// up to maxBackoffSec (default 900s), respecting Retry-After headers when larger.
type cooldownTracker struct {
	mu              sync.Mutex
	now             func() time.Time
	cooldownSeconds int
	threshold       int
	maxBackoffSec   int
	models          map[string]*cooldownState
}

func newCooldownTracker(cooldownSeconds, threshold int) *cooldownTracker {
	if cooldownSeconds < 0 {
		cooldownSeconds = 0
	}
	if threshold <= 0 {
		threshold = defaultCooldownThreshold
	}
	return &cooldownTracker{
		now:             time.Now,
		cooldownSeconds: cooldownSeconds,
		threshold:       threshold,
		maxBackoffSec:   maxCooldownSeconds,
		models:          make(map[string]*cooldownState),
	}
}

func (t *cooldownTracker) UpdateConfig(cooldownSeconds, threshold int) {
	if t == nil {
		return
	}
	if cooldownSeconds < 0 {
		cooldownSeconds = 0
	}
	if threshold <= 0 {
		threshold = defaultCooldownThreshold
	}
	t.mu.Lock()
	t.cooldownSeconds = cooldownSeconds
	t.threshold = threshold
	t.mu.Unlock()
}

func (t *cooldownTracker) currentTime() time.Time {
	if t != nil && t.now != nil {
		return t.now()
	}
	return time.Now()
}

func (t *cooldownTracker) IsCoolingDown(model string) bool {
	if t == nil {
		return false
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cooldownSeconds <= 0 {
		return false
	}
	st, ok := t.models[model]
	if !ok {
		return false
	}
	return st.expiresAt.After(t.currentTime())
}

func (t *cooldownTracker) RecordSuccess(model string) {
	if t == nil {
		return
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return
	}
	t.mu.Lock()
	delete(t.models, model)
	t.mu.Unlock()
}

func (t *cooldownTracker) RecordFailure(model string, status int, reason string, headers http.Header) (tripped bool, expiresAt time.Time) {
	if t == nil {
		return false, time.Time{}
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return false, time.Time{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cooldownSeconds <= 0 {
		return false, time.Time{}
	}

	now := t.currentTime()
	st, ok := t.models[model]
	if !ok {
		st = &cooldownState{}
		t.models[model] = st
	}
	st.failures++
	st.lastStatus = status
	st.lastReason = sanitizeFailureReason(reason)
	st.lastFailure = now

	immediate := status == http.StatusTooManyRequests
	alreadyTripped := st.trips > 0 && st.expiresAt.After(now)
	if !immediate && !alreadyTripped && st.failures < t.threshold {
		return false, time.Time{}
	}

	st.trips++
	dur := t.backoffDuration(st.trips, headers, now)
	st.expiresAt = now.Add(dur)
	return true, st.expiresAt
}

func (t *cooldownTracker) backoffDuration(trips int, headers http.Header, now time.Time) time.Duration {
	baseSec := t.cooldownSeconds
	capSec := t.maxBackoffSec
	if capSec < baseSec {
		capSec = baseSec
	}
	sec := baseSec
	for i := 1; i < trips && sec < capSec; i++ {
		if sec > capSec/2 {
			sec = capSec
			break
		}
		sec *= 2
	}
	dur := time.Duration(sec) * time.Second
	if ra := parseRetryAfter(headers, now); ra > dur {
		maxDur := time.Duration(capSec) * time.Second
		if ra > maxDur {
			dur = maxDur
		} else {
			dur = ra
		}
	}
	return dur
}

// FilterCandidates removes models currently in cooldown while preserving order.
// Deadlock guard: if every eligible candidate is in cooldown, returns a single-element
// slice containing the candidate whose cooldown expires earliest, with allCooled=true.
func (t *cooldownTracker) FilterCandidates(candidates []string) (ordered []string, skipped []string, allCooled bool) {
	if t == nil || len(candidates) == 0 {
		return candidates, nil, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cooldownSeconds <= 0 {
		return candidates, nil, false
	}

	now := t.currentTime()
	healthy := make([]string, 0, len(candidates))
	type cooledItem struct {
		model     string
		expiresAt time.Time
		index     int
	}
	cooled := make([]cooledItem, 0)

	for i, m := range candidates {
		if st, ok := t.models[m]; ok && st.expiresAt.After(now) {
			cooled = append(cooled, cooledItem{model: m, expiresAt: st.expiresAt, index: i})
		} else {
			healthy = append(healthy, m)
		}
	}

	if len(cooled) == 0 {
		return candidates, nil, false
	}
	if len(healthy) > 0 {
		skipped = make([]string, len(cooled))
		for i, item := range cooled {
			skipped[i] = item.model
		}
		return healthy, skipped, false
	}

	// All candidates are in cooldown: pick the one expiring earliest.
	slices.SortFunc(cooled, func(a, b cooledItem) int {
		if a.expiresAt.Before(b.expiresAt) {
			return -1
		}
		if a.expiresAt.After(b.expiresAt) {
			return 1
		}
		return a.index - b.index
	})
	return []string{cooled[0].model}, nil, true
}

func (t *cooldownTracker) ActiveCooldowns() []cooldownInfo {
	out := make([]cooldownInfo, 0)
	if t == nil {
		return out
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cooldownSeconds <= 0 {
		return out
	}

	now := t.currentTime()
	for model, st := range t.models {
		if !st.expiresAt.After(now) {
			continue
		}
		rem := int(math.Ceil(st.expiresAt.Sub(now).Seconds()))
		if rem < 1 {
			rem = 1
		}
		out = append(out, cooldownInfo{
			Model:            model,
			Failures:         st.failures,
			Trips:            st.trips,
			LastStatus:       st.lastStatus,
			LastReason:       st.lastReason,
			RemainingSeconds: rem,
			ExpiresAt:        st.expiresAt.UnixMilli(),
		})
	}
	slices.SortFunc(out, func(a, b cooldownInfo) int {
		if a.ExpiresAt != b.ExpiresAt {
			if a.ExpiresAt < b.ExpiresAt {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Model, b.Model)
	})
	return out
}

func (t *cooldownTracker) Reset(model string) int {
	if t == nil {
		return 0
	}
	model = strings.TrimSpace(model)
	t.mu.Lock()
	defer t.mu.Unlock()
	if model == "" {
		n := len(t.models)
		clear(t.models)
		return n
	}
	if _, ok := t.models[model]; ok {
		delete(t.models, model)
		return 1
	}
	return 0
}

func extractErrorStatus(status int, err error) int {
	if status > 0 {
		return status
	}
	var se statusError
	if errors.As(err, &se) && se.status > 0 {
		return se.status
	}
	return 0
}

func isTransientFailure(status int, err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	if retryableStatuses[status] || (status >= 500 && status < 600) {
		return true
	}
	if status == 0 && err != nil {
		return true
	}
	return errors.Is(err, context.DeadlineExceeded)
}

func parseRetryAfter(headers http.Header, now time.Time) time.Duration {
	if headers == nil {
		return 0
	}
	raw := strings.TrimSpace(headers.Get("Retry-After"))
	if raw == "" {
		return 0
	}
	if secs, err := strconv.Atoi(raw); err == nil {
		if secs > 0 {
			return time.Duration(secs) * time.Second
		}
		return 0
	}
	if ts, err := http.ParseTime(raw); err == nil && ts.After(now) {
		return ts.Sub(now)
	}
	return 0
}

func failureReason(status int, err error, body []byte) string {
	if err != nil {
		return sanitizeFailureReason(err.Error())
	}
	snippet := sanitizeFailureReason(string(body))
	if snippet != "" {
		return fmt.Sprintf("HTTP %d: %s", status, snippet)
	}
	if status > 0 {
		return fmt.Sprintf("HTTP %d", status)
	}
	return "upstream error"
}

func sanitizeFailureReason(raw string) string {
	s := strings.Join(strings.Fields(strings.TrimSpace(raw)), " ")
	const maxLen = 160
	if len(s) > maxLen {
		s = s[:maxLen] + "..."
	}
	return s
}
