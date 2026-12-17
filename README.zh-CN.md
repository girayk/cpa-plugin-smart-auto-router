<div align="center">
  <img src="./logo.png" width="128" height="128" alt="Smart Auto Router Logo" />
  <h1>Smart Auto Router</h1>
  <p><strong>面向 CLIProxyAPI v8 的质量优先原生智能路由插件</strong></p>
  <p>在每一轮对话中动态选择最合适的模型家族与推理级别（<code>low</code> / <code>medium</code> / <code>high</code> / <code>xhigh</code>）——完全在进程内运行，无需额外代理或端口。</p>

  <p>
    <a href="https://github.com/girayk/cpa-plugin-smart-auto-router/releases"><img src="https://img.shields.io/github/v/release/girayk/cpa-plugin-smart-auto-router?style=flat-square&color=22d3ee" alt="Release" /></a>
    <a href="./LICENSE"><img src="https://img.shields.io/badge/license-MIT-818cf8?style=flat-square" alt="License: MIT" /></a>
    <img src="https://img.shields.io/badge/CLIProxyAPI-v8%20native-0f172a?style=flat-square" alt="CLIProxyAPI v8" />
    <img src="https://img.shields.io/badge/platforms-macOS%20%7C%20Linux%20%7C%20Windows%20(amd64%20%2F%20arm64)-334155?style=flat-square" alt="Platforms" />
  </p>

  <p>
    <a href="./README.md">English</a> · <strong>简体中文</strong>
  </p>
  <p>
    <a href="#核心特性">核心特性</a> ·
    <a href="#工作原理">工作原理</a> ·
    <a href="#安装方式">安装方式</a> ·
    <a href="#配置说明">配置说明</a> ·
    <a href="#管理-api">管理 API</a> ·
    <a href="#配套插件套件">配套插件</a>
  </p>
</div>

---

在 **PI-Desktop**、Cursor、Claude Code、Codex CLI、OpenCode 或任何兼容 OpenAI / Anthropic / Gemini 的客户端中选择 `smart-auto`（或 `auto`、`auto-max`、`auto-review`）即可使用。

## 核心特性

| 能力 | 说明 |
| :--- | :--- |
| **零硬编码模型** | 自动读取 CLIProxyAPI 实时模型目录（`host.auth.models`），开箱即用分配快速分类模型、各家族推理档位（`low`/`medium`/`high`/`xhigh`）、跨家族评审配对与回退链。 |
| **4 个内置虚拟模型** | `smart-auto` / `auto`（日常质量优先）、`auto-max`（强制 `high`/`xhigh` 档位）、`auto-review`（始终选择与上一轮*不同*的模型家族进行评审）。 |
| **熔断与智能冷却** | 按模型跟踪瞬时错误（`429`、`5xx`、`529` 及上游超时）。HTTP `429` 首次即触发冷却；其余瞬时错误连续达到 `cooldown_threshold`（默认 `2`）次后触发。重复触发采用上限为 `900s` 的指数退避（若 `Retry-After` 更大则优先遵循）。内置**死锁保护**：当所有候选模型均在冷却中时，自动选择最早解除冷却的模型。 |
| **缓存与 Agent 安全** | **工具循环锁定**：在多步工具调用期间绝不切换模型。**热缓存粘性**（>12K tokens）：同任务续聊优先保持当前模型家族。**跨家族思考块清理**：切换家族时自动剔除特定厂商的 `thinking` / `reasoning_content` / `thought_signature` 字段，避免上游报错。 |
| **内置可视化面板** | 直接集成于 CLIProxyAPI 管理界面，包含 **Configuration**、**Live Decisions** 与 **Metrics** 三个标签页（KPI 卡片、模型占比条形图、活跃冷却表与一键清除、自动同步宿主 Light/White/Dark 主题）。 |
| **提示词快捷覆盖** | 在提示词开头添加 `@opus`、`@claude`、`@neon`、`@gemini`、`@codex`、`@qwen`、`@deepseek`、`@low`、`@medium`、`@high`、`@xhigh`、`@max`、`@review` 或 `@codex-review`（发送给上游前会自动剥离）。 |
| **首包前自动回退** | 在首个响应分片发出前遇到 `429` / `5xx` 时，自动切换至下一个候选模型。 |

---

## 工作原理

```mermaid
flowchart TD
    A["客户端 (PI-Desktop / IDE / CLI) → model: smart-auto"] --> B["1. 工具循环锁定与 @标签覆盖 (0 ms)"]
    B -->|"锁定 / 覆盖"| E["CLIProxyAPI 原生执行 (SSE)"]
    B -->|"常规轮次"| C["2. 进程内快速 LLM 分类 (Triage)"]
    C -->|"JSON: task_type, risk, complexity, stuck, review"| D["3. 质量优先决策引擎"]
    D --> D1["热缓存粘性 · 超长上下文保护 (>130K)"]
    D --> D2["跨家族评审 · 思考块清理"]
    D --> D3["熔断冷却 · 429/5xx 自动回退"]
    D1 --> E
    D2 --> E
    D3 --> E
```

---

## 安装方式

### 环境要求
- **CLIProxyAPI v8+**（需开启 `plugins.enabled: true`）
- 源码编译需 **Go 1.24+** 及 CGO 工具链（`clang` / `gcc`）

### 方式一：CLIProxyAPI 插件商店
在官方 [CLIProxyAPI Plugins Store](https://github.com/router-for-me/CLIProxyAPI-Plugins-Store) 中搜索 **Smart Auto Router**（`smart-auto-router`）一键安装。

### 方式二：下载预编译二进制
前往 [Releases](https://github.com/girayk/cpa-plugin-smart-auto-router/releases) 下载对应系统与架构的压缩包（已提供全部 6 个平台及 `checksums.txt`：`darwin`、`linux`、`windows` × `amd64`、`arm64`），解压后放入：

```text
~/.cli-proxy-api/plugins/<GOOS>/<GOARCH>/
```

例如 Apple Silicon macOS：
```text
~/.cli-proxy-api/plugins/darwin/arm64/smart-auto-router-v1.0.1.dylib
```

### 方式三：源码编译安装

```bash
git clone https://github.com/girayk/cpa-plugin-smart-auto-router.git
cd cpa-plugin-smart-auto-router
make install-local
```

### 在 `~/.cli-proxy-api/config.yaml` 中启用

最小配置（未自定义前将自动从实时目录发现模型）：

```yaml
plugins:
  enabled: true
  configs:
    smart-auto-router:
      enabled: true
```

重启 CLIProxyAPI（macOS 示例：`brew services restart cliproxyapi`）。

---

## 配置说明

### 可视化面板（推荐）
1. 打开 **CLIProxyAPI 管理界面** → **Smart Auto Router**（或访问 `/v0/resource/plugins/smart-auto-router/config`）。
2. 按提示输入管理密钥（Management Key）。
3. 从实时目录下拉框中选择分类模型、各家族档位模型、角色目标及熔断冷却参数。
4. 点击 **Save to CLIProxyAPI** 持久化并热重载（或点击 **Copy YAML**）。

### YAML 参考配置

```yaml
plugins:
  enabled: true
  configs:
    smart-auto-router:
      enabled: true
      log_path: "/Users/you/.cli-proxy-api/smart-auto-router-decisions.jsonl"
      cooldown_seconds: 180   # 基础冷却时长（秒），设为 0 禁用冷却
      cooldown_threshold: 2   # 连续 5xx/超时失败次数阈值（429 立即触发）
      triage:
        enabled: true
        min_confidence: 0.72
        models: []            # 留空则自动发现快速模型
      thresholds:
        warm_cache_min_tokens: 12000
        mega_context_tokens: 130000
      families: {}            # 可选：按家族覆盖 low / medium / high / xhigh
      roles: {}               # 可选：default_family、mega_context_*、stuck_escalation_*、review_when_last_*
```

### 客户端建议（PI-Desktop）
在 CLIProxyAPI 提供商下刷新模型列表后即可看到 `smart-auto`、`auto-max` 与 `auto-review`：
- **`smart-auto`：** 上下文 `400000`，最大输出 `65536`，Images ✅，PDF ✅，AI delegation ✅
- **`auto-max`：** 上下文 `400000`，最大输出 `65536`，Images ✅，PDF ✅，AI delegation ❌
- **`auto-review`：** 上下文 `400000`，最大输出 `32768`，Images ✅，PDF ✅，AI delegation ✅

---

## 管理 API

所有接口均使用 `Authorization: Bearer <management-key>` 鉴权：

| 方法 | 路径 | 说明 |
| :--- | :--- | :--- |
| `GET` | `/v0/management/plugins/smart-auto-router/catalog` | 实时对话模型与自动发现默认值 |
| `GET` | `/v0/management/plugins/smart-auto-router/effective-config` | 已保存配置及生效的自动发现映射 |
| `GET` | `/v0/management/plugins/smart-auto-router/decisions` | 近期路由决策与活跃会话数 |
| `GET` | `/v0/management/plugins/smart-auto-router/metrics` | 路由指标、各模型占比及活跃冷却列表 |
| `POST` | `/v0/management/plugins/smart-auto-router/metrics/reset` | 重置内存中的路由指标计数 |
| `GET` | `/v0/management/plugins/smart-auto-router/cooldowns` | 当前处于熔断冷却中的模型 |
| `POST` | `/v0/management/plugins/smart-auto-router/cooldowns/reset` | 清除全部冷却，或通过 `{"model":"..."}` / `?model=...` 清除单个 |

---

## 开发与测试

```bash
make test          # 运行单元测试
make build         # 编译动态库至 dist/
make install-local # 编译并安装到 ~/.cli-proxy-api/plugins/<GOOS>/<GOARCH>/
```

---

## 配套插件套件

| 插件 | 定位 | 仓库 |
| :--- | :--- | :--- |
| **Smart Auto Router** *（当前仓库）* | 质量优先多家族智能路由、熔断冷却与指标监控 | [cpa-plugin-smart-auto-router](https://github.com/girayk/cpa-plugin-smart-auto-router) |
| **LLM Council** | Karpathy 风格三阶段多模型委员会、辩论角色与预设 | [cpa-plugin-llm-council](https://github.com/girayk/cpa-plugin-llm-council) |
| **MCP Bridge** | 原生 Streamable HTTP MCP 服务端、回退对比与跨端交接 | [cpa-plugin-mcp](https://github.com/girayk/cpa-plugin-mcp) |

## 开源协议

基于 [MIT License](./LICENSE) 开源。
