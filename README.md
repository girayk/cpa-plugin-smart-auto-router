<div align="center">
  <img src="./logo.png" width="128" height="128" alt="Smart Auto Router Logo" />
  <h1>Smart Auto Router</h1>
  <p><strong>Quality-first native auto-router plugin for CLIProxyAPI v8</strong></p>
  <p>Dynamically picks the best model family and reasoning tier (<code>low</code> / <code>medium</code> / <code>high</code> / <code>xhigh</code>) on every turn — completely in-process with zero extra proxies or ports.</p>

  <p>
    <a href="https://github.com/girayk/cpa-plugin-smart-auto-router/releases"><img src="https://img.shields.io/github/v/release/girayk/cpa-plugin-smart-auto-router?style=flat-square&color=22d3ee" alt="Release" /></a>
    <a href="./LICENSE"><img src="https://img.shields.io/badge/license-MIT-818cf8?style=flat-square" alt="License: MIT" /></a>
    <img src="https://img.shields.io/badge/CLIProxyAPI-v8%20native-0f172a?style=flat-square" alt="CLIProxyAPI v8" />
    <img src="https://img.shields.io/badge/platforms-macOS%20%7C%20Linux%20%7C%20Windows%20(amd64%20%2F%20arm64)-334155?style=flat-square" alt="Platforms" />
  </p>

  <p>
    <strong>English</strong> · <a href="./README.zh-CN.md">简体中文</a>
  </p>
  <p>
    <a href="#features">Features</a> ·
    <a href="#architecture">Architecture</a> ·
    <a href="#installation">Installation</a> ·
    <a href="#configuration">Configuration</a> ·
    <a href="#management-api">API</a> ·
    <a href="#companion-suite">Companion Suite</a>
  </p>
</div>

---

Select `smart-auto` (or `auto`, `auto-max`, `auto-review`) in **PI-Desktop**, Cursor, Claude Code, Codex CLI, OpenCode, or any OpenAI / Anthropic / Gemini client.

## Features

| Capability | Details |
| :--- | :--- |
| **Zero Hardcoded Models** | Reads your live CLIProxyAPI catalog (`host.auth.models`) and assigns triage models, per-family tiers (`low`/`medium`/`high`/`xhigh`), cross-family review pairs, and fallback chains automatically. |
| **4 Virtual Models** | `smart-auto` / `auto` (daily balanced quality-first), `auto-max` (`high`/`xhigh` floor), and `auto-review` (always selects a *different* family from the previous turn). |
| **Circuit Breaker / Smart Cooldown** | Tracks transient per-model failures (`429`, `5xx`, `529`, upstream timeouts). HTTP `429` trips immediately; others trip after `cooldown_threshold` consecutive failures (default `2`). Repeated trips apply capped exponential backoff (up to `900s`, respecting `Retry-After`). A **deadlock guard** picks the earliest-expiring model if all candidates are cooled down. |
| **Prompt Cache & Agent Safe** | **Tool-Loop Lock** never switches mid tool-call loop (`tool`, `tool_result`, `function_call_output`). **Warm-Cache Hysteresis** (>12K tokens) keeps the active family on same-task turns. **Cross-Family Sanitizer** strips provider-specific `thinking` / `reasoning_content` / `thought_signature` blocks on family switches. |
| **Built-In Visual Dashboard** | Embedded directly in CLIProxyAPI's Management UI with **Configuration**, **Live Decisions**, and **Metrics** tabs (KPI cards, per-model distribution bars, active cooldowns with per-model/bulk clear, plus Light/White/Dark host theme sync). |
| **Prompt Override Tags** | Prefix any prompt with `@opus`, `@claude`, `@neon`, `@gemini`, `@codex`, `@qwen`, `@deepseek`, `@low`, `@medium`, `@high`, `@xhigh`, `@max`, `@review`, or `@codex-review` (stripped cleanly before sending upstream). |
| **Pre-First-Chunk Fallback** | Automatically falls back to the next candidate on `429`/`5xx` before the first response chunk is emitted. |

---

## Architecture

```mermaid
flowchart TD
    A["Client (PI-Desktop / IDE / CLI) → model: smart-auto"] --> B["1. Tool-Loop Lock & @Tag Overrides (0 ms)"]
    B -->|"Locked / Override"| E["Native CLIProxyAPI Execution (SSE)"]
    B -->|"Normal turn"| C["2. Fast In-Process LLM Triage"]
    C -->|"JSON: task_type, risk, complexity, stuck, review"| D["3. Quality-First Decision Engine"]
    D --> D1["Warm-cache hysteresis · Mega-context guard (>130K)"]
    D --> D2["Cross-family review · Thinking-block sanitizer"]
    D --> D3["Circuit-breaker cooldown · 429/5xx fallback"]
    D1 --> E
    D2 --> E
    D3 --> E
```

---

## Installation

### Prerequisites
- **CLIProxyAPI v8+** with `plugins.enabled: true`
- **Go 1.24+** with CGO enabled (`clang` / `gcc`) when building from source

### Option 1: CLIProxyAPI Plugins Store
Search for **Smart Auto Router** (`smart-auto-router`) in the official [CLIProxyAPI Plugins Store](https://github.com/router-for-me/CLIProxyAPI-Plugins-Store) and install it with one click.

### Option 2: Prebuilt Release Binary
Download the archive matching your OS and architecture from [Releases](https://github.com/girayk/cpa-plugin-smart-auto-router/releases) (all 6 platforms published with `checksums.txt`: `darwin`, `linux`, `windows` × `amd64`, `arm64`), extract the shared library, and place it into:

```text
~/.cli-proxy-api/plugins/<GOOS>/<GOARCH>/
```

For example on Apple Silicon macOS:
```text
~/.cli-proxy-api/plugins/darwin/arm64/smart-auto-router-v1.0.1.dylib
```

### Option 3: Build & Install from Source

```bash
git clone https://github.com/girayk/cpa-plugin-smart-auto-router.git
cd cpa-plugin-smart-auto-router
make install-local
```

### Enable in `~/.cli-proxy-api/config.yaml`

Minimal setup (auto-discovers from your live catalog until you customize in the dashboard):

```yaml
plugins:
  enabled: true
  configs:
    smart-auto-router:
      enabled: true
```

Restart CLIProxyAPI (e.g. `brew services restart cliproxyapi` on macOS).

---

## Configuration

### Visual Panel (Recommended)
1. Open the **CLIProxyAPI Management UI** → **Smart Auto Router** (or visit `/v0/resource/plugins/smart-auto-router/config`).
2. Enter your management key if prompted.
3. Choose triage models, per-family tier models, role targets, and circuit-breaker cooldown values directly from your live catalog.
4. Click **Save to CLIProxyAPI** to persist and hot-reload immediately (or **Copy YAML**).

### Full YAML Reference

```yaml
plugins:
  enabled: true
  configs:
    smart-auto-router:
      enabled: true
      log_path: "/Users/you/.cli-proxy-api/smart-auto-router-decisions.jsonl"
      cooldown_seconds: 180   # Base cooldown duration in seconds (0 disables cooldown)
      cooldown_threshold: 2   # Consecutive 5xx/timeout failures before tripping (429 trips immediately)
      triage:
        enabled: true
        min_confidence: 0.72
        models: []            # Leave empty to auto-discover fast models
      thresholds:
        warm_cache_min_tokens: 12000
        mega_context_tokens: 130000
      families: {}            # Optional: per-family low / medium / high / xhigh overrides
      roles: {}               # Optional: default_family, mega_context_*, stuck_escalation_*, review_when_last_*
```

### Client Tips (PI-Desktop)
Refresh models under your CLIProxyAPI provider so `smart-auto`, `auto-max`, and `auto-review` appear:
- **`smart-auto`:** Context `400000`, Max Output `65536`, Images ✅, PDF ✅, AI delegation ✅
- **`auto-max`:** Context `400000`, Max Output `65536`, Images ✅, PDF ✅, AI delegation ❌
- **`auto-review`:** Context `400000`, Max Output `32768`, Images ✅, PDF ✅, AI delegation ✅

---

## Management API

All endpoints require CLIProxyAPI's `Authorization: Bearer <management-key>` header:

| Method | Endpoint | Description |
| :--- | :--- | :--- |
| `GET` | `/v0/management/plugins/smart-auto-router/catalog` | Live chat models and auto-discovered defaults |
| `GET` | `/v0/management/plugins/smart-auto-router/effective-config` | Saved config alongside effective auto-discovered assignments |
| `GET` | `/v0/management/plugins/smart-auto-router/decisions` | Recent routing decisions and active session count |
| `GET` | `/v0/management/plugins/smart-auto-router/metrics` | Routing KPIs, per-model share, and active cooldowns |
| `POST` | `/v0/management/plugins/smart-auto-router/metrics/reset` | Reset in-memory routing metrics counters |
| `GET` | `/v0/management/plugins/smart-auto-router/cooldowns` | Active model circuit-breaker cooldowns |
| `POST` | `/v0/management/plugins/smart-auto-router/cooldowns/reset` | Clear all cooldowns, or one via `{"model":"..."}` / `?model=...` |

---

## Development

```bash
make test          # Run unit tests
make build         # Compile shared library into dist/
make install-local # Build and install into ~/.cli-proxy-api/plugins/<GOOS>/<GOARCH>/
```

---

## Companion Suite

| Plugin | Role | Repository |
| :--- | :--- | :--- |
| **Smart Auto Router** *(this repo)* | Quality-first multi-family router, cooldown circuit breaker & metrics | [cpa-plugin-smart-auto-router](https://github.com/girayk/cpa-plugin-smart-auto-router) |
| **LLM Council** | Karpathy-style 3-stage multi-model deliberation, debate roles & presets | [cpa-plugin-llm-council](https://github.com/girayk/cpa-plugin-llm-council) |
| **MCP Bridge** | Native Streamable HTTP MCP server with fallback, compare & session handoffs | [cpa-plugin-mcp](https://github.com/girayk/cpa-plugin-mcp) |

## License

Licensed under the [MIT License](./LICENSE).
