# TraceSlice Agent Tracing

[English](README.md) | [简体中文](README.zh-CN.md)

**TraceSlice Agent Tracing**（`traceslice-agent-tracing`）是一个轻量的 Go 单二进制本地轨迹采集器，用于采集各类 AI 编程与办公 Agent 的本地执行轨迹，并以标准 **OpenTelemetry（OTLP）GenAI** 语义规范上报至 [TraceSlice](https://github.com/traceslice)（或任意兼容 OTLP 的后端）。

> **当前状态**：积极开发中 —— 已支持 **Codex**、**Claude Code**、**DeepSeek Harness（`dsh`）**、**Grok Build**（原 Cursor）、**Antigravity**、**WorkBuddy**、**Qoder CN** 与 **ZCode**。

## 为什么做这个工具？

现代 CLI 与桌面端 AI Agent 在本地会产生丰富的多轮对话、工具调用、子智能体切换、推理过程与 Skill 调用记录，但各家的原生遥测能力差异很大，且往往缺少完整的 Prompt / Tool 语义树。

`traceslice-agent-tracing` 提供一个零运行时依赖的统一单二进制工具：

- **一键接入（`connect`）**：自动写入凭据、注册对应 Agent 的生命周期 Hook，并做连通性自检。
- **标准 OTLP GenAI 输出**：直接把各家会话轨迹映射为规范的 `gen_ai.*` + `traceslice.*` Span，告别各种第三方方言补丁。
- **严格 Fail-open、非阻塞**：Hook 短超时执行，网络异常时静默记录本地日志并正常退出，绝不卡住终端交互。
- **本地游标与去重**：按会话记录已上报的 Turn 偏移，支持会话恢复（resume）不重复上报，同时避免超出写入时间窗。

## 已支持与规划中的 Agent

| 状态 | Agent | 采集模式 |
| --- | --- | --- |
| 已支持 | **OpenAI Codex**（`codex`） | 生命周期 Hook + 本地 Rollout JSONL 轨迹（`hook-transcript`） |
| 已支持 | **Claude Code**（`claude-code`） | 生命周期 Hook + 本地 Session JSONL 轨迹（`hook-transcript`） |
| 已支持 | **DeepSeek Harness**（`dsh`） | 运行时原生 OTel 插件（通过 `cordis.patch.yml` 配置 `@loongsuite/dsh-plugin`，`native-otel`） |
| 已支持 | **Antigravity**（`antigravity`） | `PostInvocation`/`Stop` Hook + `transcript_full.jsonl`（`hook-transcript`） |
| 已支持 | **Grok Build**（`grok-build`，原 Cursor） | 多 Hook 事件缓冲（通过 `~/.cursor/hooks.json` 注册 `beforeSubmitPrompt`/`after*`/`stop`）+ 轨迹合并（`hook-transcript`） |
| 已支持 | **WorkBuddy**（`workbuddy`） | 兼容 Claude 规范的 `Stop` Hook + 本地轨迹（`hook-transcript`） |
| 已支持 | **Qoder CN**（`qoder-cn`） | 兼容 Claude 规范的 `Stop` Hook + 本地轨迹（`hook-transcript`） |
| 已支持 | **ZCode**（`zcode`） | 兼容 Claude 规范的 `Stop` Hook + 本地轨迹（`hook-transcript`） |
| 规划中 | **企业级 HTTP Hook 类 Agent**（如千问办公、Qoder HTTP Hook） | Webhook 接收端 → OTLP 桥接 |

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

# 接入 DeepSeek Harness（默认同时配置 web 与 headless 两个 profile）
traceslice-agent-tracing connect dsh \
  --endpoint https://<your-traceslice-host>:4318 \
  --api-key <your-write-api-key> \
  --profile web,headless

# 检查状态与排查本地配置
traceslice-agent-tracing doctor
```

## 开源协议

基于 [MIT License](LICENSE) 开源。
