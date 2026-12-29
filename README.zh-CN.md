# TraceSlice Agent Tracing

[English](README.md) | [简体中文](README.zh-CN.md)

**TraceSlice Agent Tracing**（`traceslice-agent-tracing`）是一个轻量的 Go 单二进制本地轨迹采集器，用于采集各类 AI 编程与办公 Agent 的本地执行轨迹，并以标准 **OpenTelemetry（OTLP）GenAI** 语义规范上报至 [TraceSlice](https://github.com/traceslice)（或任意兼容 OTLP 的后端）。

> **当前状态**：积极开发中 —— 已支持 **Codex**、**Claude Code**、**DeepSeek Harness Desktop（`dsh-desktop`）**、**Grok Build**（原 Cursor）、**Hermes CLI（`hermes-cli`）**、**Antigravity**、**Kimi Desktop（`kimi-desktop`）**、**Pi（`pi`）**、**OpenCode（`opencode`）**、**WorkBuddy**、**Qoder CN**、**Trae CN（`trae-cn`）** 与 **ZCode**。

## 为什么做这个工具？

现代 CLI 与桌面端 AI Agent 在本地会产生丰富的多轮对话、工具调用、子智能体切换、推理过程与 Skill 调用记录，但各家的原生遥测能力差异很大，且往往缺少完整的 Prompt / Tool 语义树。

`traceslice-agent-tracing` 提供一个零运行时依赖的统一单二进制工具：

- **一键接入（`connect`）**：自动写入凭据、注册对应 Agent 的生命周期 Hook，并做连通性自检。
- **标准 OTLP GenAI 输出**：直接把各家会话轨迹映射为规范的 `gen_ai.*` + `traceslice.*` Span，告别各种第三方方言补丁。
- **严格 Fail-open、非阻塞**：Hook 短超时执行，网络异常时静默记录本地日志并正常退出，绝不卡住终端交互。
- **本地游标与去重**：按会话记录已上报的 Turn 偏移，支持会话恢复（resume）不重复上报，同时避免超出写入时间窗。

## 支持的操作系统与架构

| 操作系统 | CPU 架构 | 安装包格式 |
| --- | --- | --- |
| **macOS**（`darwin`） | `arm64`（Apple Silicon）、`amd64`（Intel） | `.tar.gz` |
| **Linux**（`linux`） | `arm64`、`amd64` | `.tar.gz` |
| **Windows**（`windows`） | `amd64` *（暂不提供 ARM64 构建）* | `.zip` |

无需预装 Go、GoReleaser 等任何开发工具。

## 安装指南

### 一条命令完成安装与接入（推荐）

一条命令自动完成下载 CLI、引导配置凭据、注册 Agent Hook 与连通性校验，执行完即可开始上报轨迹：

**macOS / Linux（交互式引导）：**

```sh
curl -fsSL https://dl.traceslice.com/install.sh | sh -s -- codex
```

**macOS / Linux（无交互直连）：**

```sh
curl -fsSL https://dl.traceslice.com/install.sh | sh -s -- codex --api-key <your-write-api-key>
```

**Windows（PowerShell 5.1 / 7+）：**

```powershell
# 交互式引导
$env:TRACESLICE_AGENT = "codex"; irm https://dl.traceslice.com/install.ps1 | iex

# 无交互直连
$env:TRACESLICE_AGENT = "codex"; $env:TRACESLICE_API_KEY = "<your-write-api-key>"; irm https://dl.traceslice.com/install.ps1 | iex
```

> 若老版本 Windows PowerShell 5.1 报错 `基础连接已经关闭: 发送时发生错误`，请在 `irm` 前加上 `[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12;`。

> 将 `codex` 替换为任意已支持的 Agent 名称（如 `claude-code`、`dsh-desktop`、`antigravity`、`grok-build`、`hermes-cli`、`kimi-desktop`、`pi`、`opencode`、`workbuddy`、`qoder-cn`、`trae-cn`、`zcode`）。Endpoint 默认指向 `https://cloud.traceslice.com`，私有化部署可通过 `--endpoint <url>`（或 `$env:TRACESLICE_OTLP_ENDPOINT`）指定。

### 仅安装或升级 CLI

不传 Agent 参数时，安装脚本仅下载并安装/升级二进制，不会修改任何 Agent 的 Hook 配置：

**macOS / Linux:**

```sh
curl -fsSL https://dl.traceslice.com/install.sh | sh
```

**Windows（PowerShell 5.1 / 7+）：**

```powershell
irm https://dl.traceslice.com/install.ps1 | iex
```

安装完成后验证版本：

```sh
traceslice-agent-tracing --version
```

### 指定版本安装

**macOS / Linux：**

```sh
curl -fsSL https://dl.traceslice.com/install.sh | TRACESLICE_VERSION=v0.0.1 sh
```

**Windows（PowerShell）：**

```powershell
$env:TRACESLICE_VERSION = "v0.0.1"
irm https://dl.traceslice.com/install.ps1 | iex
```

### 自定义安装目录

默认安装路径：macOS / Linux 为 `$HOME/.local/bin`（无需 `sudo`），Windows 为 `%LOCALAPPDATA%\TraceSlice\bin\`（用户级 PATH，无需管理员权限）。

**macOS / Linux：**

```sh
curl -fsSL https://dl.traceslice.com/install.sh | TRACESLICE_INSTALL_DIR=/custom/bin sh
```

**Windows（PowerShell）：**

```powershell
$env:TRACESLICE_INSTALL_DIR = "C:\Tools\TraceSlice\bin"
irm https://dl.traceslice.com/install.ps1 | iex
```

### 从 GitHub Releases 手动下载安装

1. 前往 [GitHub Releases](https://github.com/traceslice/traceslice-agent-tracing/releases) 下载对应平台的压缩包与 `checksums.txt`。
2. 校验 SHA256：
   ```sh
   # macOS
   shasum -a 256 -c checksums.txt --ignore-missing
   # Linux
   sha256sum -c checksums.txt --ignore-missing
   ```
3. 解压出二进制文件（`traceslice-agent-tracing` 或 `traceslice-agent-tracing.exe`）并放入 `PATH` 所在目录。

### 升级方式

直接重新执行一键安装命令即可原地原子升级到最新版本。只要安装目录不变，之前已注册的 Agent Hook 会自动继续生效，无需重新执行 `connect`。

### 卸载方式

1. 先清理已注册的 Agent Hook：
   ```sh
   traceslice-agent-tracing disconnect codex
   traceslice-agent-tracing disconnect claude-code
   # 对其他已接入的 Agent 重复执行 disconnect
   ```
2. 删除二进制文件：
   - **macOS / Linux：** `rm -f "$HOME/.local/bin/traceslice-agent-tracing"`
   - **Windows（PowerShell）：** `Remove-Item "$env:LOCALAPPDATA\TraceSlice" -Recurse -Force`
3. *（可选）* 清理本地配置、游标状态和日志：
   - **macOS / Linux：** `rm -rf "$HOME/.traceslice"`
   - **Windows（PowerShell）：** `Remove-Item "$HOME\.traceslice" -Recurse -Force`

### PATH 常见问题

- **macOS / Linux 提示 `command not found`**：将 `$HOME/.local/bin` 加入对应 Shell 配置文件：
  - Zsh（`~/.zshrc`）：`echo 'export PATH="$HOME/.local/bin:$PATH"' >> ~/.zshrc && source ~/.zshrc`
  - Bash（`~/.bashrc`）：`echo 'export PATH="$HOME/.local/bin:$PATH"' >> ~/.bashrc && source ~/.bashrc`
- **Windows 提示找不到命令**：安装脚本会自动写入用户级 `PATH` 并更新当前 PowerShell 会话。如果其他已打开的终端窗口仍找不到命令，请重新打开一个新的终端窗口。

## 已支持与规划中的 Agent

| 状态 | Agent | 采集模式 |
| --- | --- | --- |
| 已支持 | **OpenAI Codex**（`codex`） | 生命周期 Hook + 本地 Rollout JSONL 轨迹（`hook-transcript`） |
| 已支持 | **Claude Code**（`claude-code`） | 生命周期 Hook + 本地 Session JSONL 轨迹（`hook-transcript`） |
| 已支持 | **DeepSeek Harness Desktop**（`dsh-desktop`） | 内置零依赖 Cordis OTel 插件（释放至 `~/.dsh/profiles/desktop/traceslice-dsh-plugin`，通过 `cordis.patch.yml` 相对路径挂载，`native-otel`） |
| 已支持 | **Antigravity**（`antigravity`） | `PostInvocation`/`Stop` Hook + `transcript_full.jsonl`（`hook-transcript`） |
| 已支持 | **Grok Build**（`grok-build`，原 Cursor） | 多 Hook 事件缓冲（通过 `~/.cursor/hooks.json` 注册 `beforeSubmitPrompt`/`after*`/`stop`）+ 轨迹合并（`hook-transcript`） |
| 已支持 | **Hermes CLI**（`hermes-cli`） | 托管 Python 插件（`~/.hermes/plugins/traceslice-tracing/`，自动写入 `~/.hermes/config.yaml` 的 `plugins.enabled`），通过生命周期 Hook 采集系统提示词、可用工具定义、LLM 与工具调用（`hook-transcript`） |
| 已支持 | **Kimi Desktop**（`kimi-desktop`） | Kimi 桌面端内嵌 `kimi-code/home/config.toml` `Stop` Hook + `wire.jsonl` v1.5 事件流（`hook-transcript`） |
| 已支持 | **Pi**（`pi`） | 托管 TS 扩展（`~/.pi/agent/extensions/traceslice-tracing.ts`）+ 树状 `session.jsonl`（`hook-transcript`） |
| 已支持 | **OpenCode**（`opencode`） | 托管 TS 插件（`~/.config/opencode/plugins/traceslice-tracing.ts`）监听 `session.idle` + 会话快照（`hook-transcript`） |
| 已支持 | **WorkBuddy**（`workbuddy`） | 兼容 Claude 规范的 `Stop` Hook + 本地轨迹（`hook-transcript`） |
| 已支持 | **Qoder CN**（`qoder-cn`） | 兼容 Claude 规范的 `Stop` Hook + 本地轨迹（`hook-transcript`） |
| 已支持 | **Trae CN**（`trae-cn`） | 多 Hook 事件缓冲（通过 `~/.trae-cn/hooks.json` 注册 `UserPromptSubmit`/`PreToolUse`/`PostToolUse`/`PostToolUseFailure`/`Stop`，`hook-transcript`） |
| 已支持 | **ZCode**（`zcode`） | 兼容 Claude 规范的 `Stop` Hook + 本地轨迹（`hook-transcript`） |
| 规划中 | **企业级 HTTP Hook 类 Agent**（如千问办公、Qoder HTTP Hook） | Webhook 接收端 → OTLP 桥接 |

### 部分 Agent 的额外运行时依赖说明

- **DeepSeek Harness Desktop（`dsh-desktop`）**：采用内置零依赖 Cordis OTel 插件（`traceslice-dsh-plugin`），**无需安装 `dsh` CLI、`pnpm` 或 npm 包**。`connect dsh-desktop` 会将插件释放到 `~/.dsh/profiles/desktop/traceslice-dsh-plugin`，并在 `~/.dsh/profiles/desktop/cordis.patch.yml` 中以相对路径 `./traceslice-dsh-plugin/index.mjs` 挂载；重启 DeepSeek Harness 桌面端即可生效。
- **Grok Build（`grok-build`）**：核心轨迹与 Hook 事件缓冲采集零外部依赖；若本机 `PATH` 中安装了 `sqlite3` CLI，还会以只读方式读取本地 `state.vscdb` 补充模型、耗时与 Token 元数据（缺少 `sqlite3` 时自动降级，不影响正常上报）。
- **Trae CN（`trae-cn`，实测版本 3.4.44）**：执行 `connect trae-cn` 后，需在 Trae CN 的 **设置 → Hooks** 中开启「**已配置的 Hooks**」，并将「**Hooks 命令运行方式**」设置为「**本地自动运行**」。若本机 `PATH` 中有 `sqlite3`，会以只读方式从 `globalStorage/state.vscdb` 补充模型名。注：受 Trae CN 当前版本机制限制，暂无法采集 Token 用量、系统提示词与完整可用工具定义。

## 快速开始

```bash
# 接入 OpenAI Codex
traceslice-agent-tracing connect codex \
  --endpoint https://<your-traceslice-host>:4318 \
  --api-key <your-write-api-key>

# 接入 Claude Code
traceslice-agent-tracing connect claude-code \
  --endpoint https://<your-traceslice-host>:4318 \
  --api-key <your-write-api-key>

# 接入 DeepSeek Harness 桌面端（默认配置 ~/.dsh/profiles/desktop）
traceslice-agent-tracing connect dsh-desktop \
  --endpoint https://<your-traceslice-host>:4318 \
  --api-key <your-write-api-key>

# 检查状态与排查本地配置
traceslice-agent-tracing doctor
```

## 数据采集与隐私

- **会上报**：对话输入与输出、系统提示词、工具定义、工具调用参数与返回结果（可能包含文件内容、代码片段和命令输出）、模型与 Token 用量、耗时、会话标识、工作目录路径和 Git 分支名。
- **不会**主动扫描代码仓库，但 Agent 读过的文件内容会随工具返回结果上报。
- **密钥脱敏**：上报前按固定格式替换 `Bearer` 令牌、`sk-` 密钥、`ghp_` 等格式的 GitHub 令牌、AWS Access Key ID，以及 `password=…` 这类写法的取值。脱敏无法覆盖所有敏感信息，例如 JSON 字段形式的密码、数据库连接串和私钥。
- **停止采集**：在项目根目录新建 `.traceslice.json`，内容为 `{"enabled": false}`；或设置 `TRACESLICE_DISABLED=1`。两者均不适用于 `dsh-desktop`，请用 `disconnect`。
- **不上报正文**：目前仅 `dsh-desktop` 支持，接入时加 `--capture-content=false`。
- **本地文件**：`~/.traceslice` 保存配置（含 API Key）、上报进度和日志；Grok Build、Trae CN、Hermes CLI、OpenCode 还会在此保存未脱敏的会话缓存，不会自动清理。

存储位置、保留期与删除方式见 [数据采集与隐私](https://docs.traceslice.com/ingest/data-privacy/)。

## 开源协议

基于 [MIT License](LICENSE) 开源。
