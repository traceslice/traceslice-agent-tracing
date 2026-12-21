# TraceSlice Agent Tracing

[English](README.md) | [简体中文](README.zh-CN.md)

**TraceSlice Agent Tracing** (`traceslice-agent-tracing`) is a lightweight, single-binary Go collector that captures local execution traces from AI coding and workspace agents and exports standard **OpenTelemetry (OTLP) GenAI** traces to [TraceSlice](https://github.com/traceslice) (or any OTLP-compatible backend).

> **Status**: Early development — Phase 1 targets **OpenAI Codex** and **Claude Code**.

## Why?

Modern CLI and desktop AI agents maintain rich multi-turn sessions, tool calls, subagent handoffs, reasoning summaries, and skill invocations locally, but their native telemetry options vary wildly or omit full prompt/tool semantics.

`traceslice-agent-tracing` provides a single, zero-dependency binary with:

- **One-command setup** (`connect`) for supported agents — writes credentials, registers lifecycle hooks, and verifies connectivity.
- **Standard OTLP GenAI output** — maps agent transcripts and lifecycle events directly into clean `gen_ai.*` + `traceslice.*` spans without vendor-specific dialect hacks.
- **Fail-open & non-blocking** — hooks run fast and exit cleanly on network errors so they never interrupt your terminal workflow.
- **Deduplication & incremental cursors** — tracks exported turns per session locally to prevent duplicate spans on resume and stay within ingest time windows.

## Planned Agent Support

| Phase | Agent | Collection Mode |
| --- | --- | --- |
| Phase 1 | **OpenAI Codex** | Lifecycle Hook + Rollout JSONL transcript |
| Phase 1 | **Claude Code** | Lifecycle Hook + Session JSONL transcript (plus optional native OTel config) |
| Phase 2 | **DeepSeek Harness (`dsh`)** | Native OTel plugin configuration |
| Phase 2 | **WorkBuddy / Qoder / ZCode** | Claude-compatible Lifecycle Hook + local transcript |
| Phase 3 | **Enterprise HTTP Hook agents** (e.g., QwenWork / Qoder HTTP hooks) | Webhook receiver → OTLP bridge |

## Quick Start (Planned CLI)

```bash
# Connect OpenAI Codex to your TraceSlice project
traceslice-agent-tracing connect codex \
  --endpoint https://<your-traceslice-host>:4318 \
  --api-key <your-write-api-key>

# Connect Claude Code
traceslice-agent-tracing connect claude-code \
  --endpoint https://<your-traceslice-host>:4318 \
  --api-key <your-write-api-key>

# Check status and diagnose local setup
traceslice-agent-tracing doctor
```

## License

Released under the [MIT License](LICENSE).
