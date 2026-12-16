# cpa-plugin-smart-auto-router

A native **CLIProxyAPI v8** quality-first auto-router plugin that dynamically picks the right **model family** and **reasoning tier** (`low`, `medium`, `high`, `xhigh`) on every turn — running completely **in-process** on your existing CLIProxyAPI port with **zero extra proxies or ports**.

Select `smart-auto` (or `auto`, `auto-max`, `auto-review`) in **PI-Desktop**, Cursor, Claude Code, Codex CLI, OpenCode, or any OpenAI / Anthropic / Gemini client.

---

## Architecture

```text
Client (PI-Desktop / IDE / CLI)  ──►  model: "smart-auto"
                                             │
                                             ▼
                        ┌─────────────────────────────────────────┐
                        │  1. Tool-Loop Lock & Overrides (0 ms)   │
                        │     • Active tool loop -> stay locked   │
                        │     • Leading @tags -> force target     │
                        └────────────────────┬────────────────────┘
                                             ▼
                        ┌─────────────────────────────────────────┐
                        │  2. Fast LLM Feature Extractor (Triage) │
                        │     • Calls fast model in-process       │
                        │     • Extracts JSON: task_type, risk,   │
                        │       complexity (1-5), stuck, review   │
                        └────────────────────┬────────────────────┘
                                             ▼
                        ┌─────────────────────────────────────────┐
                        │  3. Quality-First Decision Engine       │
                        │     • Asymmetric safety (uncertain -> ↑)│
                        │     • Warm-cache stickiness (hysteresis)│
                        │     • Mega-context guard (>130K tokens) │
                        │     • Cross-family review & stuck jump  │
                        │     • Cross-family thinking sanitizer   │
                        │     • Automatic 429 / 5xx fallback      │
                        └────────────────────┬────────────────────┘
                                             ▼
                       Native CLIProxyAPI Provider Execution (SSE)
```

---

## Features

* **Zero Hardcoded Models Required:** Automatically discovers your live CLIProxyAPI models (`host.auth.models`) and assigns fast triage models, per-family reasoning tiers (`low`/`medium`/`high`/`xhigh`), cross-family review pairs, and automatic fallback chains out-of-the-box.
* **Visual Configuration Panel & Live Decisions Monitor:** Built directly into CLIProxyAPI's Management UI (**Smart Auto Router** panel) with:
  * **Configuration Tab:** Inspect and edit your active auto-router pool — pick triage models, per-family tier models, default family, mega-context target, stuck escalation, and cross-family review targets directly from your live CLIProxyAPI catalog, then **Save to CLIProxyAPI** with one-click hot-reload (or **Copy YAML**).
  * **Live Decisions Tab:** Real-time metrics (total decisions, active sessions, family switches, fallbacks, avg triage latency) and a live table of every routing decision.
  * **Host Theme Sync:** Automatically follows CLIProxyAPI's Light, White, and Dark themes.
* **4 Built-In Virtual Models:**
  * `smart-auto` / `auto`: Daily quality-first smart router with automatic tier selection and cross-family escalation.
  * `auto-max`: Forces a `high` / `xhigh` reasoning floor for maximum quality.
  * `auto-review`: Dedicated cross-family reviewer (always picks a *different* model family from the previous turn to catch blind spots).
* **Prompt Cache & Agent Safe:**
  * **Tool-Loop Lock:** Never switches models in the middle of a multi-step tool-call loop (`tool`, `tool_result`, `function_call_output`).
  * **Cache-Friendly Hysteresis:** On warm sessions (>12K tokens) continuing the same task, keeps the active model family and adjusts only the reasoning tier.
  * **Cross-Family Sanitizer:** Automatically strips provider-specific `thinking` / `reasoning_content` / `thought_signature` / `signature` blocks whenever switching families so upstream providers never reject mid-session handoffs.
* **Prompt Override Shortcuts:** Prefix any prompt with `@opus`, `@claude`, `@neon`, `@gemini`, `@codex`, `@qwen`, `@deepseek`, `@low`, `@medium`, `@high`, `@xhigh`, `@max`, `@review`, or `@codex-review` (tags are stripped cleanly before reaching the model).

---

## Installation

### Prerequisites
* **CLIProxyAPI v8+** with `plugins.enabled: true`
* **Go 1.24+** with CGO enabled (`clang` / `gcc`) when building from source

### Option 1: Prebuilt Release Binary
Download the library matching your OS and architecture from the [Releases](https://github.com/girayk/cpa-plugin-smart-auto-router/releases) page and place it into:

```text
~/.cli-proxy-api/plugins/<GOOS>/<GOARCH>/
```

For example on Apple Silicon macOS:
`~/.cli-proxy-api/plugins/darwin/arm64/smart-auto-router-v1.0.0.dylib`

### Option 2: Build & Install from Source

```bash
git clone https://github.com/girayk/cpa-plugin-smart-auto-router.git
cd cpa-plugin-smart-auto-router
make install-local
```

### Enable in `~/.cli-proxy-api/config.yaml`

Minimal setup (auto-discovers from your live CLIProxyAPI catalog until you customize in the Config Panel):

```yaml
plugins:
  enabled: true
  configs:
    smart-auto-router:
      enabled: true
```

Then restart CLIProxyAPI (e.g., `brew services restart cliproxyapi` on macOS).

---

## Configuring Models in the Visual Panel

1. Open your **CLIProxyAPI Management UI** and click **Smart Auto Router** (or visit `/v0/resource/plugins/smart-auto-router/config` on your CLIProxyAPI host).
2. Enter your management key if prompted.
3. Review the **Active Auto-Router Pool Summary**, select your preferred triage models, per-family tier models, and role targets from your live catalog dropdowns.
4. Click **Save to CLIProxyAPI** to persist and hot-reload immediately.

---

## Manual YAML Configuration Reference

```yaml
plugins:
  enabled: true
  configs:
    smart-auto-router:
      enabled: true
      log_path: "/Users/you/.cli-proxy-api/smart-auto-router-decisions.jsonl"
      triage:
        enabled: true
        min_confidence: 0.72
        models:
          - "qwen3.8-flash"
          - "gemini-3.8-flash"
      thresholds:
        warm_cache_min_tokens: 12000
        mega_context_tokens: 130000
      families:
        claude:
          low: "claude-opus-5-5-low"
          medium: "claude-opus-5-5-medium"
          high: "claude-opus-5-5-high"
          xhigh: "claude-opus-5-5-high"
        gemini:
          low: "gemini-4-neon-low"
          medium: "gemini-4-neon-medium"
          high: "gemini-4-neon-high"
          xhigh: "gemini-4-neon-xhigh"
        codex:
          low: "gpt-6.2-sol"
          medium: "gpt-6.3-astra"
          high: "gpt-6.3-astra"
          xhigh: "gpt-6.3-astra"
          review: "codex-auto-review"
      roles:
        default_family: "claude"
        mega_context_model: "gemini-4-neon-high"
        mega_context_max_model: "gemini-4-neon-xhigh"
        stuck_escalation_from_claude: "gemini-4-neon-xhigh"
        stuck_escalation_from_gemini: "claude-opus-5-5-high"
        review_when_last_claude: "gemini-4-neon-high"
        review_when_last_gemini: "claude-opus-5-5-high"
        review_when_last_codex: "claude-opus-5-5-high"
        codex_review_model: "codex-auto-review"
```

---

## Client Setup Tips (PI-Desktop)

1. Refresh models in your existing CLIProxyAPI provider — `smart-auto`, `auto-max`, and `auto-review` appear automatically.
2. Recommended PI-Desktop model settings:
   * **`smart-auto`:** Context Window `400000`, Max Output `65536`, Images ✅, PDF ✅, AI delegation ✅
   * **`auto-max`:** Context Window `400000`, Max Output `65536`, Images ✅, PDF ✅, AI delegation ❌
   * **`auto-review`:** Context Window `400000`, Max Output `32768`, Images ✅, PDF ✅, AI delegation ✅

---

## Development & Testing

```bash
make test          # Run unit tests (auto-discovery, tool-loop lock, cross-family sanitization, 429 fallback, management API)
make build         # Compile shared library into dist/
make install-local # Build and install into ~/.cli-proxy-api/plugins/<GOOS>/<GOARCH>/
```

---

## License

Licensed under the [MIT License](LICENSE).
