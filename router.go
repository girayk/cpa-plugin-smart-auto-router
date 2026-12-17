package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

var tierOrder = []string{"low", "medium", "high", "xhigh"}

type sessionState struct {
	ActiveModel  string
	ActiveFamily string
	LastTaskType string
	TurnCount    int
	UpdatedAt    time.Time
}

type payloadAnalysis struct {
	IsToolLoop      bool
	LastUserText    string
	FirstUserText   string
	EstimatedTokens int
	MessageCount    int
}

type overrideResult struct {
	Family      string
	Tier        string
	ForceReview bool
	ExactModel  string
	MatchedTags []string
}

type taskFeatures struct {
	TaskType         string   `json:"task_type"`
	Complexity       int      `json:"complexity"`
	RiskFlags        []string `json:"risk_flags"`
	IsContinuation   bool     `json:"is_continuation"`
	UserStuck        bool     `json:"user_stuck"`
	NeedsCrossReview bool     `json:"needs_cross_review"`
	Confidence       float64  `json:"confidence"`
	Source           string   `json:"source,omitempty"`
	TriageMs         int64    `json:"triage_ms,omitempty"`
}

type routingDecision struct {
	SessionKey      string
	Session         sessionState
	Analysis        payloadAnalysis
	SelectedModel   string
	SelectedFamily  string
	SelectedTier    string
	PreviousFamily  string
	FamilySwitched  bool
	CooldownSkipped int
	CacheHit        bool
	Escalated       bool
	Reason          string
	Features        *taskFeatures
	TriageMs        int64
	Overrides       overrideResult
	Candidates      []string
}

type catalogModel struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Family   string `json:"family"`
}

func detectFamily(modelID string) string {
	m := strings.ToLower(strings.TrimSpace(modelID))
	switch {
	case strings.Contains(m, "claude") || strings.Contains(m, "opus") || strings.Contains(m, "sonnet") || strings.Contains(m, "haiku"):
		return "claude"
	case strings.Contains(m, "gemini"):
		return "gemini"
	case strings.Contains(m, "codex") || strings.HasPrefix(m, "gpt-") || strings.HasPrefix(m, "o1") || strings.HasPrefix(m, "o3") || strings.HasPrefix(m, "o4"):
		return "codex"
	case strings.Contains(m, "qwen"):
		return "qwen"
	case strings.Contains(m, "deepseek"):
		return "deepseek"
	case strings.Contains(m, "grok"):
		return "xai"
	case strings.Contains(m, "glm"):
		return "glm"
	case strings.Contains(m, "llama"):
		return "meta"
	default:
		return "other"
	}
}

func isNonChatSpecialtyModel(modelID string) bool {
	m := strings.ToLower(strings.TrimSpace(modelID))
	if m == "" || m == "auto" || strings.HasPrefix(m, "smart-auto") || strings.HasPrefix(m, "auto-") || strings.HasPrefix(m, "council") {
		return true
	}
	for _, kw := range []string{
		"image", "audio", "tts", "asr", "whisper", "realtime", "embed",
		"moderation", "banana", "tab_", "rerank",
	} {
		if strings.Contains(m, kw) {
			return true
		}
	}
	return false
}

func tierScoreForModel(modelID, tier string) int {
	m := strings.ToLower(modelID)
	score := 50
	if strings.Contains(m, "auto-review") {
		if tier == "review" {
			return 200
		}
		return -100
	}
	// Base flagship ranking
	if strings.Contains(m, "opus") || strings.Contains(m, "neon") || strings.Contains(m, "astra") || strings.Contains(m, "pro") || strings.Contains(m, "max") {
		score += 30
	} else if strings.Contains(m, "sonnet") || strings.Contains(m, "hydrogen") || strings.Contains(m, "sol") || strings.Contains(m, "plus") {
		score += 18
	} else if strings.Contains(m, "carbon") || strings.Contains(m, "terra") || strings.Contains(m, "luna") {
		score += 10
	}

	switch tier {
	case "low":
		if strings.HasSuffix(m, "-low") {
			score += 25
		} else if strings.Contains(m, "haiku") || strings.Contains(m, "flash") || strings.Contains(m, "mini") || strings.Contains(m, "lite") {
			score += 15
		} else if strings.HasSuffix(m, "-high") || strings.HasSuffix(m, "-xhigh") {
			score -= 20
		}
	case "medium":
		if strings.HasSuffix(m, "-medium") {
			score += 25
		} else if !strings.HasSuffix(m, "-low") && !strings.HasSuffix(m, "-xhigh") && !strings.Contains(m, "flash") && !strings.Contains(m, "mini") && !strings.Contains(m, "haiku") {
			score += 12
		}
	case "high":
		if strings.HasSuffix(m, "-high") {
			score += 25
		} else if strings.HasSuffix(m, "-xhigh") {
			score += 14
		} else if strings.Contains(m, "flash") || strings.Contains(m, "mini") || strings.Contains(m, "lite") || strings.Contains(m, "haiku") || strings.HasSuffix(m, "-low") {
			score -= 30
		}
	case "xhigh":
		if strings.HasSuffix(m, "-xhigh") {
			score += 35
		} else if strings.HasSuffix(m, "-high") {
			score += 22
		} else if strings.Contains(m, "flash") || strings.Contains(m, "mini") || strings.Contains(m, "lite") || strings.Contains(m, "haiku") || strings.HasSuffix(m, "-low") {
			score -= 30
		}
	}
	return score
}

func triageScoreForModel(modelID string) int {
	m := strings.ToLower(modelID)
	if isNonChatSpecialtyModel(m) || strings.Contains(m, "auto-review") || strings.Contains(m, "thinking") || strings.HasSuffix(m, "-high") || strings.HasSuffix(m, "-xhigh") {
		return -100
	}
	score := 0
	if strings.Contains(m, "flash") {
		score += 45
	}
	if strings.Contains(m, "lite") || strings.Contains(m, "mini") || strings.Contains(m, "haiku") {
		score += 35
	}
	if strings.Contains(m, "qwen") && strings.Contains(m, "flash") {
		score += 20
	}
	if strings.Contains(m, "gemini") && strings.Contains(m, "flash") {
		score += 15
	}
	if strings.Contains(m, "deepseek") && strings.Contains(m, "flash") {
		score += 10
	}
	if strings.HasSuffix(m, "-low") {
		score += 10
	}
	return score
}

func pickBestForTier(models []string, tier string) string {
	best := ""
	bestScore := -9999
	for _, m := range models {
		sc := tierScoreForModel(m, tier)
		if sc > bestScore || (sc == bestScore && m > best) {
			best = m
			bestScore = sc
		}
	}
	return best
}

// buildEffectiveConfig fills in any unset triage models, family tiers, role targets, and fallbacks
// using the user's live CLIProxyAPI catalog so the plugin works out-of-the-box for any provider mix.
func buildEffectiveConfig(base routerConfig, liveModels []catalogModel) routerConfig {
	eff := base
	eff.Families = make(map[string]familyModels, len(base.Families)+4)
	for k, v := range base.Families {
		eff.Families[k] = v
	}
	eff.Fallbacks = make(map[string][]string, len(base.Fallbacks)+8)
	for k, v := range base.Fallbacks {
		eff.Fallbacks[k] = append([]string(nil), v...)
	}

	if len(liveModels) == 0 {
		if eff.Roles.DefaultFamily == "" {
			eff.Roles.DefaultFamily = "claude"
		}
		return eff
	}

	// Group live chat models by family
	byFamily := make(map[string][]string)
	allChat := make([]string, 0, len(liveModels))
	for _, item := range liveModels {
		if isNonChatSpecialtyModel(item.Model) {
			continue
		}
		fam := item.Family
		if fam == "" {
			fam = detectFamily(item.Model)
		}
		byFamily[fam] = append(byFamily[fam], item.Model)
		allChat = append(allChat, item.Model)
	}

	// Auto-populate missing family tiers
	for fam, list := range byFamily {
		cur := eff.Families[fam]
		if cur.Low == "" {
			cur.Low = pickBestForTier(list, "low")
		}
		if cur.Medium == "" {
			cur.Medium = pickBestForTier(list, "medium")
		}
		if cur.High == "" {
			cur.High = pickBestForTier(list, "high")
		}
		if cur.XHigh == "" {
			cur.XHigh = pickBestForTier(list, "xhigh")
		}
		if fam == "codex" && cur.Review == "" {
			for _, m := range list {
				if strings.Contains(strings.ToLower(m), "auto-review") {
					cur.Review = m
					break
				}
			}
		}
		eff.Families[fam] = cur
	}

	// Auto-discover triage models if none configured
	if len(eff.Triage.Models) == 0 {
		type scored struct {
			m  string
			sc int
		}
		var cand []scored
		for _, m := range allChat {
			if sc := triageScoreForModel(m); sc > 0 {
				cand = append(cand, scored{m: m, sc: sc})
			}
		}
		slices.SortFunc(cand, func(a, b scored) int {
			if a.sc != b.sc {
				return b.sc - a.sc
			}
			return strings.Compare(b.m, a.m)
		})
		limit := 4
		if len(cand) < limit {
			limit = len(cand)
		}
		eff.Triage.Models = make([]string, 0, limit)
		for i := 0; i < limit; i++ {
			eff.Triage.Models = append(eff.Triage.Models, cand[i].m)
		}
	}

	// Pick default family if unset
	if eff.Roles.DefaultFamily == "" {
		for _, preferred := range []string{"claude", "gemini", "codex", "deepseek", "qwen", "xai", "glm", "other"} {
			if fm, ok := eff.Families[preferred]; ok && (fm.High != "" || fm.Medium != "" || fm.Low != "") {
				eff.Roles.DefaultFamily = preferred
				break
			}
		}
		if eff.Roles.DefaultFamily == "" {
			eff.Roles.DefaultFamily = "claude"
		}
	}

	// Find secondary strong family for cross-review & stuck escalation
	otherFamilyFor := func(fam string) string {
		order := []string{"gemini", "claude", "codex", "deepseek", "qwen", "xai", "glm", "other"}
		for _, f := range order {
			if f == fam {
				continue
			}
			if fm, ok := eff.Families[f]; ok && (fm.High != "" || fm.Medium != "") {
				return f
			}
		}
		return fam
	}

	// Fill unset role targets from live families
	if eff.Roles.MegaContextModel == "" {
		if fm, ok := eff.Families["gemini"]; ok && fm.High != "" {
			eff.Roles.MegaContextModel = fm.High
		} else {
			eff.Roles.MegaContextModel = eff.familyModel(eff.Roles.DefaultFamily, "high")
		}
	}
	if eff.Roles.MegaContextMaxModel == "" {
		if fm, ok := eff.Families["gemini"]; ok && fm.XHigh != "" {
			eff.Roles.MegaContextMaxModel = fm.XHigh
		} else {
			eff.Roles.MegaContextMaxModel = eff.Roles.MegaContextModel
		}
	}
	if eff.Roles.StuckEscalationFromClaude == "" {
		alt := otherFamilyFor("claude")
		eff.Roles.StuckEscalationFromClaude = eff.familyModel(alt, "xhigh")
	}
	if eff.Roles.StuckEscalationFromGemini == "" {
		alt := otherFamilyFor("gemini")
		eff.Roles.StuckEscalationFromGemini = eff.familyModel(alt, "xhigh")
	}
	if eff.Roles.ReviewWhenLastClaude == "" {
		alt := otherFamilyFor("claude")
		eff.Roles.ReviewWhenLastClaude = eff.familyModel(alt, "high")
	}
	if eff.Roles.ReviewWhenLastGemini == "" {
		alt := otherFamilyFor("gemini")
		eff.Roles.ReviewWhenLastGemini = eff.familyModel(alt, "high")
	}
	if eff.Roles.ReviewWhenLastCodex == "" {
		alt := otherFamilyFor("codex")
		eff.Roles.ReviewWhenLastCodex = eff.familyModel(alt, "high")
	}
	if eff.Roles.CodexReviewModel == "" {
		if fm, ok := eff.Families["codex"]; ok && fm.Review != "" {
			eff.Roles.CodexReviewModel = fm.Review
		} else if fm, ok := eff.Families["codex"]; ok && fm.High != "" {
			eff.Roles.CodexReviewModel = fm.High
		}
	}

	return eff
}

func maxTier(a, b string) string {
	ia := slices.Index(tierOrder, a)
	ib := slices.Index(tierOrder, b)
	if ia == -1 {
		if b != "" {
			return b
		}
		return "medium"
	}
	if ib == -1 {
		if a != "" {
			return a
		}
		return "medium"
	}
	if ia >= ib {
		return tierOrder[ia]
	}
	return tierOrder[ib]
}

func extractTextFromAny(val any) string {
	switch v := val.(type) {
	case string:
		return v
	case []any:
		parts := make([]string, 0, len(v))
		for _, item := range v {
			switch p := item.(type) {
			case string:
				if p != "" {
					parts = append(parts, p)
				}
			case map[string]any:
				typ, _ := p["type"].(string)
				if typ == "text" || typ == "input_text" || typ == "output_text" || typ == "" {
					if t, ok := p["text"].(string); ok && t != "" {
						parts = append(parts, t)
					} else if c, ok := p["content"].(string); ok && c != "" {
						parts = append(parts, c)
					}
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

func allToolResults(content any) bool {
	arr, ok := content.([]any)
	if !ok || len(arr) == 0 {
		return false
	}
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			return false
		}
		if typ, _ := m["type"].(string); typ != "tool_result" {
			return false
		}
	}
	return true
}

func analyzePayload(protocol string, rawBody []byte) payloadAnalysis {
	estTokens := int(float64(len(rawBody))/3.8) + 1
	var body map[string]any
	if err := json.Unmarshal(rawBody, &body); err != nil || body == nil {
		return payloadAnalysis{EstimatedTokens: estTokens}
	}

	if protocol == "openai-response" {
		if inp, ok := body["input"].(string); ok {
			t := strings.TrimSpace(inp)
			return payloadAnalysis{LastUserText: t, FirstUserText: t, EstimatedTokens: estTokens, MessageCount: 1}
		}
		items, _ := body["input"].([]any)
		isToolLoop := false
		if len(items) > 0 {
			if last, ok := items[len(items)-1].(map[string]any); ok {
				if typ, _ := last["type"].(string); typ == "function_call_output" {
					isToolLoop = true
				}
			}
		}
		var firstUser, lastUser string
		for _, it := range items {
			m, ok := it.(map[string]any)
			if !ok {
				continue
			}
			if role, _ := m["role"].(string); role == "user" {
				txt := strings.TrimSpace(extractTextFromAny(m["content"]))
				if txt != "" {
					if firstUser == "" {
						firstUser = txt
					}
					lastUser = txt
				}
			}
		}
		return payloadAnalysis{IsToolLoop: isToolLoop, LastUserText: lastUser, FirstUserText: firstUser, EstimatedTokens: estTokens, MessageCount: len(items)}
	}

	if protocol == "gemini" {
		contents, _ := body["contents"].([]any)
		isToolLoop := false
		if len(contents) > 0 {
			if last, ok := contents[len(contents)-1].(map[string]any); ok {
				if parts, ok := last["parts"].([]any); ok && len(parts) > 0 {
					allFn := true
					for _, p := range parts {
						pm, ok := p.(map[string]any)
						if !ok || pm["functionResponse"] == nil {
							allFn = false
							break
						}
					}
					isToolLoop = allFn
				}
			}
		}
		var firstUser, lastUser string
		for _, item := range contents {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if role, _ := m["role"].(string); role == "user" || role == "" {
				txt := strings.TrimSpace(extractTextFromAny(m["parts"]))
				if txt != "" {
					if firstUser == "" {
						firstUser = txt
					}
					lastUser = txt
				}
			}
		}
		return payloadAnalysis{IsToolLoop: isToolLoop, LastUserText: lastUser, FirstUserText: firstUser, EstimatedTokens: estTokens, MessageCount: len(contents)}
	}

	msgs, _ := body["messages"].([]any)
	isToolLoop := false
	if len(msgs) > 0 {
		if last, ok := msgs[len(msgs)-1].(map[string]any); ok {
			role, _ := last["role"].(string)
			if role == "tool" || role == "function" || (role == "user" && allToolResults(last["content"])) {
				isToolLoop = true
			}
		}
	}
	var firstUser, lastUser string
	for _, it := range msgs {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		if role, _ := m["role"].(string); role == "user" {
			txt := strings.TrimSpace(extractTextFromAny(m["content"]))
			if txt != "" {
				if firstUser == "" {
					firstUser = txt
				}
				lastUser = txt
			}
		}
	}
	return payloadAnalysis{IsToolLoop: isToolLoop, LastUserText: lastUser, FirstUserText: firstUser, EstimatedTokens: estTokens, MessageCount: len(msgs)}
}

func deriveSessionKey(headers http.Header, rawBody []byte, firstUserText string) string {
	for _, key := range []string{"X-Session-Id", "X-Pi-Session-Id", "X-Claude-Session-Id", "X-Conversation-Id"} {
		if v := strings.TrimSpace(headers.Get(key)); v != "" {
			return "hdr:" + v
		}
	}
	var meta struct {
		PromptCacheKey string `json:"prompt_cache_key"`
		Conversation   string `json:"conversation"`
		Metadata       struct {
			SessionID string `json:"session_id"`
			UserID    string `json:"user_id"`
		} `json:"metadata"`
	}
	_ = json.Unmarshal(rawBody, &meta)
	for _, v := range []string{meta.PromptCacheKey, meta.Conversation, meta.Metadata.SessionID, meta.Metadata.UserID} {
		if v = strings.TrimSpace(v); v != "" {
			return "body:" + v
		}
	}
	seed := firstUserText
	if len(seed) > 512 {
		seed = seed[:512]
	}
	if seed == "" {
		seed = "anonymous-session"
	}
	sum := sha256.Sum256([]byte(seed))
	return "hash:" + hex.EncodeToString(sum[:8])
}

func parseOverrides(userText string, cfg routerConfig) overrideResult {
	var res overrideResult
	fields := strings.Fields(strings.TrimSpace(userText))
	limit := len(fields)
	if limit > 4 {
		limit = 4
	}
	for i := 0; i < limit; i++ {
		tok := strings.ToLower(fields[i])
		switch tok {
		case "@opus", "@claude":
			res.Family = "claude"
		case "@neon", "@gemini":
			res.Family = "gemini"
		case "@codex", "@openai":
			res.Family = "codex"
		case "@qwen":
			res.Family = "qwen"
		case "@deepseek":
			res.Family = "deepseek"
		case "@review":
			res.ForceReview = true
		case "@codex-review":
			if cfg.Roles.CodexReviewModel != "" {
				res.ExactModel = cfg.Roles.CodexReviewModel
			} else {
				res.ForceReview = true
			}
		case "@low":
			res.Tier = "low"
		case "@medium":
			res.Tier = "medium"
		case "@high":
			res.Tier = "high"
		case "@xhigh", "@max":
			res.Tier = "xhigh"
		default:
			return res
		}
		res.MatchedTags = append(res.MatchedTags, tok)
	}
	return res
}

var (
	reAuthRisk  = regexp.MustCompile(`(?i)(auth|oauth|jwt|token|session|permission|rbac|security|encrypt|xss|sqli|csrf)`)
	reDBRisk    = regexp.MustCompile(`(?i)(migration|schema|sql|postgres|mysql|sqlite|transaction|index|prisma|drizzle|firestore)`)
	reConcRisk  = regexp.MustCompile(`(?i)(race condition|deadlock|mutex|concurren|parallel|async|stream|websocket|queue|worker)`)
	reArchScope = regexp.MustCompile(`(?i)(architect|design system|refactor|system design)`)
	reReview    = regexp.MustCompile(`(?i)(review|critique|audit|edge[- ]?case|second opinion|code review|find bugs)`)
	reRepoWide  = regexp.MustCompile(`(?i)(entire repo|whole codebase|across the codebase|all files|full repository)`)
	reStuck     = regexp.MustCompile(`(?i)(still failing|still broken|same error|doesn't work|did not work|still not working)`)
	reBugfix    = regexp.MustCompile(`(?i)(bug|error|exception|crash|fix|debug)`)
	reSimpleQA  = regexp.MustCompile(`(?i)(what is|explain|briefly|rename|typo|format|commit message|example|how to)`)
	reContinue  = regexp.MustCompile(`(?i)^(ok|yes|continue|great|now|next|also|please apply|proceed)\b`)
)

func heuristicFeatures(userText string, session sessionState) taskFeatures {
	var risks []string
	if reAuthRisk.MatchString(userText) {
		risks = append(risks, "auth_security")
	}
	if reDBRisk.MatchString(userText) {
		risks = append(risks, "db_schema")
	}
	if reConcRisk.MatchString(userText) {
		risks = append(risks, "concurrency")
	}
	if reArchScope.MatchString(userText) {
		risks = append(risks, "architecture_scope")
	}

	isReview := reReview.MatchString(userText)
	isRepoWide := reRepoWide.MatchString(userText)
	isStuck := reStuck.MatchString(userText)
	isShortSimple := len(userText) < 110 && !isReview && !isRepoWide && !isStuck && len(risks) == 0 && reSimpleQA.MatchString(userText)

	taskType := "coding"
	switch {
	case isReview:
		taskType = "review"
	case isRepoWide:
		taskType = "repo_analysis"
	case slices.Contains(risks, "architecture_scope"):
		taskType = "architecture"
	case reBugfix.MatchString(userText):
		taskType = "bugfix"
	case isShortSimple:
		taskType = "quick_qa"
	}

	complexity := 3
	switch {
	case isShortSimple:
		complexity = 1
	case isStuck || len(risks) >= 2 || taskType == "architecture" || isRepoWide:
		complexity = 5
	case len(risks) == 1 || isReview || len(userText) > 700:
		complexity = 4
	}

	isCont := session.ActiveModel != "" && !isReview && !isRepoWide && len(userText) < 400 && reContinue.MatchString(strings.TrimSpace(userText))

	return taskFeatures{
		TaskType:         taskType,
		Complexity:       complexity,
		RiskFlags:        risks,
		IsContinuation:   isCont,
		UserStuck:        isStuck,
		NeedsCrossReview: isReview,
		Confidence:       0.70,
		Source:           "heuristic",
	}
}

const triageSystemPrompt = `You are a fast, strict task feature extractor for a high-quality coding assistant router.
DO NOT answer the user's prompt. DO NOT pick a model name.
Return ONLY a valid JSON object matching this exact schema:
{
  "task_type": "quick_qa" | "coding" | "bugfix" | "refactor" | "architecture" | "repo_analysis" | "review",
  "complexity": 1 | 2 | 3 | 4 | 5,
  "risk_flags": string[],
  "is_continuation": boolean,
  "user_stuck": boolean,
  "needs_cross_review": boolean,
  "confidence": number
}
Rules:
- risk_flags may include: "auth_security", "db_schema", "concurrency", "multi_file", "public_api", "infra".
- Set needs_cross_review=true if the user asks to review, critique, audit, find bugs/edge cases, or verify a plan/diff (in any language).
- Set user_stuck=true if the user indicates the previous fix failed, the same error persists, or they are stuck on repeated failures (in any language).
- Set is_continuation=true ONLY if this prompt directly continues the active task in the same phase and does NOT shift to a new phase like review or repo-wide analysis.
- Err on the side of higher complexity when uncertain (quality matters more than speed).
- Output raw JSON only, no markdown fences.`

func runInternalTriage(host modelHost, cfg routerConfig, availableSet map[string]bool, userText string, session sessionState, estTokens int, cooldowns *cooldownTracker, metrics *metricsCollector) *taskFeatures {
	if !cfg.Triage.Enabled || host == nil || len(cfg.Triage.Models) == 0 {
		return nil
	}

	clipped := userText
	if len(clipped) > 2200 {
		clipped = clipped[:2200]
	}

	payloadObj := map[string]any{
		"session_state": map[string]any{
			"active_model":             session.ActiveModel,
			"active_family":            session.ActiveFamily,
			"previous_task_type":       session.LastTaskType,
			"turn_count":               session.TurnCount,
			"estimated_context_tokens": estTokens,
		},
		"latest_user_prompt": clipped,
	}
	userJSON, _ := json.Marshal(payloadObj)

	candidates := make([]string, 0, len(cfg.Triage.Models))
	for _, m := range cfg.Triage.Models {
		if len(availableSet) == 0 || availableSet[m] {
			candidates = append(candidates, m)
		}
	}
	if len(candidates) == 0 {
		candidates = cfg.Triage.Models
	}
	candidates, skipped, _ := cooldowns.FilterCandidates(candidates)
	if len(skipped) > 0 {
		metrics.RecordCooldownSkips(len(skipped))
	}

	for _, triageModel := range candidates {
		reqBody, _ := json.Marshal(map[string]any{
			"model":       triageModel,
			"temperature": 0,
			"max_tokens":  220,
			"stream":      false,
			"messages": []map[string]string{
				{"role": "system", "content": triageSystemPrompt},
				{"role": "user", "content": string(userJSON)},
			},
		})
		started := time.Now()
		resp, err := host.Execute(pluginapi.HostModelExecutionRequest{
			EntryProtocol: "openai",
			ExitProtocol:  "openai",
			Model:         triageModel,
			Stream:        false,
			Body:          reqBody,
		})
		elapsedMs := time.Since(started).Milliseconds()
		metrics.RecordTriage(elapsedMs)
		status := extractErrorStatus(resp.StatusCode, err)
		if err != nil || (status != 0 && (status < 200 || status >= 300)) {
			if isTransientFailure(status, err) {
				cooldowns.RecordFailure(triageModel, status, failureReason(status, err, resp.Body), resp.Headers)
			}
			continue
		}
		cooldowns.RecordSuccess(triageModel)
		var parsedResp struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(resp.Body, &parsedResp); err != nil || len(parsedResp.Choices) == 0 {
			continue
		}
		raw := parsedResp.Choices[0].Message.Content
		startIdx := strings.Index(raw, "{")
		endIdx := strings.LastIndex(raw, "}")
		if startIdx == -1 || endIdx <= startIdx {
			continue
		}
		var feat taskFeatures
		if err := json.Unmarshal([]byte(raw[startIdx:endIdx+1]), &feat); err != nil {
			continue
		}
		if feat.TaskType == "" {
			feat.TaskType = "coding"
		}
		if feat.Complexity < 1 {
			feat.Complexity = 1
		}
		if feat.Complexity > 5 {
			feat.Complexity = 5
		}
		if feat.Confidence <= 0 {
			feat.Confidence = 0.80
		}
		feat.Source = "llm:" + triageModel
		feat.TriageMs = elapsedMs
		return &feat
	}
	return nil
}

func chooseModelFromFeatures(vm virtualModelSpec, features taskFeatures, overrides overrideResult, session sessionState, estTokens int, cfg routerConfig, cooldowns *cooldownTracker) (model, family, tier, reason string) {
	if overrides.ExactModel != "" {
		return overrides.ExactModel, detectFamily(overrides.ExactModel), "high", "override:" + strings.Join(overrides.MatchedTags, ",")
	}

	effComplexity := features.Complexity
	if effComplexity < 1 {
		effComplexity = 3
	}
	if features.Confidence > 0 && features.Confidence < cfg.Triage.MinConfidence && effComplexity < 4 {
		effComplexity = 4
	}
	hasRisk := len(features.RiskFlags) > 0

	desiredTier := "medium"
	if effComplexity <= 2 && !hasRisk && features.TaskType == "quick_qa" {
		desiredTier = "low"
	} else if effComplexity >= 4 || hasRisk || features.TaskType == "architecture" {
		desiredTier = "high"
	}
	if effComplexity == 5 && (features.UserStuck || features.TaskType == "repo_analysis") {
		desiredTier = "xhigh"
	}

	desiredTier = maxTier(desiredTier, vm.MinTier)
	if overrides.Tier != "" {
		desiredTier = overrides.Tier
	}

	if overrides.Family != "" {
		m := cfg.familyModel(overrides.Family, desiredTier)
		return m, overrides.Family, desiredTier, "override:" + strings.Join(overrides.MatchedTags, ",")
	}

	if vm.ForceReview || overrides.ForceReview || features.NeedsCrossReview || features.TaskType == "review" {
		lastFam := session.ActiveFamily
		if lastFam == "" {
			lastFam = cfg.Roles.DefaultFamily
		}
		var reviewModel string
		switch lastFam {
		case "claude":
			reviewModel = cfg.Roles.ReviewWhenLastClaude
		case "gemini":
			reviewModel = cfg.Roles.ReviewWhenLastGemini
		default:
			reviewModel = cfg.Roles.ReviewWhenLastCodex
		}
		if reviewModel == "" {
			reviewModel = cfg.familyModel(cfg.Roles.DefaultFamily, "high")
		}
		return reviewModel, detectFamily(reviewModel), "high", fmt.Sprintf("cross_family_review(prev:%s)", lastFam)
	}

	if estTokens >= cfg.Thresholds.MegaContextTokens && cfg.Roles.MegaContextModel != "" {
		m := cfg.Roles.MegaContextModel
		t := "high"
		if desiredTier == "xhigh" && cfg.Roles.MegaContextMaxModel != "" {
			m = cfg.Roles.MegaContextMaxModel
			t = "xhigh"
		}
		return m, detectFamily(m), t, fmt.Sprintf("mega_context(%dtok)", estTokens)
	}

	if features.UserStuck && session.ActiveFamily != "" {
		var escalated string
		if session.ActiveFamily == "claude" {
			escalated = cfg.Roles.StuckEscalationFromClaude
		} else {
			escalated = cfg.Roles.StuckEscalationFromGemini
		}
		if escalated != "" {
			return escalated, detectFamily(escalated), "xhigh", fmt.Sprintf("stuck_escalation(from:%s)", session.ActiveFamily)
		}
	}

	if features.TaskType == "repo_analysis" && effComplexity >= 3 {
		if fm, ok := cfg.Families["gemini"]; ok && (fm.High != "" || fm.XHigh != "") {
			t := "high"
			if desiredTier == "xhigh" {
				t = "xhigh"
			}
			m := cfg.familyModel("gemini", t)
			return m, "gemini", t, fmt.Sprintf("repo_analysis(c%d)", effComplexity)
		}
	}

	if features.IsContinuation && session.ActiveFamily != "" && estTokens >= cfg.Thresholds.WarmCacheMinTokens {
		if _, ok := cfg.Families[session.ActiveFamily]; ok {
			m := cfg.familyModel(session.ActiveFamily, desiredTier)
			if m != "" && !cooldowns.IsCoolingDown(m) {
				return m, session.ActiveFamily, desiredTier, fmt.Sprintf("sticky_continuation(cache_warm:%dtok,c%d)", estTokens, effComplexity)
			}
		}
	}

	defFam := cfg.Roles.DefaultFamily
	if defFam == "" {
		defFam = "claude"
	}
	m := cfg.familyModel(defFam, desiredTier)
	riskSuffix := ""
	if hasRisk {
		riskSuffix = ",risk"
	}
	return m, defFam, desiredTier, fmt.Sprintf("quality_default(%s,c%d%s)", features.TaskType, effComplexity, riskSuffix)
}

func resolveLiveCandidates(primary string, cfg routerConfig, liveModels []catalogModel) []string {
	ordered := make([]string, 0, 4)
	seen := make(map[string]bool)
	add := func(m string) {
		m = strings.TrimSpace(m)
		if m != "" && !seen[m] {
			seen[m] = true
			ordered = append(ordered, m)
		}
	}
	add(primary)
	for _, fb := range cfg.Fallbacks[primary] {
		add(fb)
	}
	// Auto-append cross-family high-tier backups from effective config if no explicit fallbacks exist
	if len(ordered) == 1 {
		primFam := detectFamily(primary)
		for _, fam := range []string{"claude", "gemini", "codex", "deepseek", "qwen", "xai", "glm"} {
			if fam == primFam {
				continue
			}
			if fm, ok := cfg.Families[fam]; ok {
				if fm.High != "" {
					add(fm.High)
				} else if fm.Medium != "" {
					add(fm.Medium)
				}
			}
		}
	}

	if len(liveModels) == 0 {
		return ordered
	}

	liveSet := make(map[string]bool, len(liveModels))
	for _, item := range liveModels {
		liveSet[item.Model] = true
	}

	filtered := make([]string, 0, len(ordered))
	for _, m := range ordered {
		if liveSet[m] {
			filtered = append(filtered, m)
		}
	}

	if len(filtered) == 0 {
		for _, item := range liveModels {
			if !isNonChatSpecialtyModel(item.Model) {
				filtered = append(filtered, item.Model)
				if len(filtered) >= 3 {
					break
				}
			}
		}
	}
	if len(filtered) == 0 {
		return ordered
	}
	return filtered
}
