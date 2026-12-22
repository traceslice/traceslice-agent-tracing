# TraceSlice Agent Tracing

[English](README.md) | [简体中文](README.zh-CN.md)

**TraceSlice Agent Tracing** (`traceslice-agent-tracing`) is a lightweight, single-binary Go collector that captures local execution traces from AI coding and workspace agents and exports standard **OpenTelemetry (OTLP) GenAI** traces to [TraceSlice](https://github.com/traceslice) (or any OTLP-compatible backend).

> **Status**: Active development — supports **Codex**, **Claude Code**, **DeepSeek Harness (`dsh`)**, **Grok Build** (formerly Cursor), **Antigravity**, **WorkBuddy**, **Qoder CN**, and **ZCode**.

## Why?

Modern CLI and desktop AI agents maintain rich multi-turn sessions, tool calls, subagent handoffs, reasoning summaries, and skill invocations locally, but their native telemetry options vary wildly or omit full prompt/tool semantics.

`traceslice-agent-tracing` provides a single, zero-dependency binary with:

- **One-command setup** (`connect`) for supported agents — writes credentials, registers lifecycle hooks, and verifies connectivity.
- **Standard OTLP GenAI output** — maps agent transcripts and lifecycle events directly into clean `gen_ai.*` + `traceslice.*` spans without vendor-specific dialect hacks.
- **Fail-open & non-blocking** — hooks run fast and exit cleanly on network errors so they never interrupt your terminal workflow.
- **Deduplication & incremental cursors** — tracks exported turns per session locally to prevent duplicate spans on resume and stay within ingest time windows.

## Supported & Planned Agents

| Status | Agent | Collection Mode |
| --- | --- | --- |
| Supported | **OpenAI Codex** (`codex`) | Lifecycle Hook + Rollout JSONL transcript (`hook-transcript`) |
| Supported | **Claude Code** (`claude-code`) | Lifecycle Hook + Session JSONL transcript (`hook-transcript`) |
| Supported | **DeepSeek Harness** (`dsh`) | Native runtime OTel plugin (`@loongsuite/dsh-plugin` via `cordis.patch.yml`, `native-otel`) |
| Supported | **Antigravity** (`antigravity`) | `PostInvocation`/`Stop` Hook + `transcript_full.jsonl` (`hook-transcript`) |
| Supported | **Grok Build** (`grok-build`, formerly Cursor) | Multi-hook event buffer (`beforeSubmitPrompt` / `after*` / `stop` via `~/.cursor/hooks.json`) + transcript merge (`hook-transcript`) |
| Supported | **WorkBuddy** (`workbuddy`) | Claude-compatible `Stop` Hook + local transcript (`hook-transcript`) |
| Supported | **Qoder CN** (`qoder-cn`) | Claude-compatible `Stop` Hook + local transcript (`hook-transcript`) |
| Supported | **ZCode** (`zcode`) | Claude-compatible `Stop` Hook + local transcript (`hook-transcript`) |
| Planned | **Enterprise HTTP Hook agents** (e.g., QwenWork / Qoder HTTP hooks) | Webhook receiver → OTLP bridge |

## Quick Start

```bash
# Connect OpenAI Codex
traceslice-agent-tracing connect codex \
  --endpoint https://<your-traceslice-host>:4318 \
  --api-key <your-write-api-key>

# Connect Claude Code
traceslice-agent-tracing connect claude-code \
  --endpoint https://<your-traceslice-host>:4318 \
  --api-key <your-write-api-key>

# Connect DeepSeek Harness (configures web & headless profiles by default)
traceslice-agent-tracing connect dsh \
  --endpoint https://<your-traceslice-host>:4318 \
  --api-key <your-write-api-key> \
  --profile web,headless

# Check status and diagnose local setup
traceslice-agent-tracing doctor
```

## License

Released under the [MIT License](LICENSE).
