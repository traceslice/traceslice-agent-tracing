# TraceSlice Agent Tracing

[English](README.md) | [简体中文](README.zh-CN.md)

**TraceSlice Agent Tracing** (`traceslice-agent-tracing`) is a lightweight, single-binary Go collector that captures local execution traces from AI coding and workspace agents and exports standard **OpenTelemetry (OTLP) GenAI** traces to [TraceSlice](https://github.com/traceslice) (or any OTLP-compatible backend).

> **Status**: Active development — supports **Codex**, **Claude Code**, **DeepSeek Harness Desktop (`dsh-desktop`)**, **Grok Build** (formerly Cursor), **Hermes CLI (`hermes-cli`)**, **Antigravity**, **Kimi Desktop (`kimi-desktop`)**, **Pi (`pi`)**, **OpenCode (`opencode`)**, **WorkBuddy**, **Qoder CN**, **Trae CN (`trae-cn`)**, and **ZCode**.

## Why?

Modern CLI and desktop AI agents maintain rich multi-turn sessions, tool calls, subagent handoffs, reasoning summaries, and skill invocations locally, but their native telemetry options vary wildly or omit full prompt/tool semantics.

`traceslice-agent-tracing` provides a single, zero-dependency binary with:

- **One-command setup** (`connect`) for supported agents — writes credentials, registers lifecycle hooks, and verifies connectivity.
- **Standard OTLP GenAI output** — maps agent transcripts and lifecycle events directly into clean `gen_ai.*` + `traceslice.*` spans without vendor-specific dialect hacks.
- **Fail-open & non-blocking** — hooks run fast and exit cleanly on network errors so they never interrupt your terminal workflow.
- **Deduplication & incremental cursors** — tracks exported turns per session locally to prevent duplicate spans on resume and stay within ingest time windows.

## Supported Platforms

| OS | Architectures | Archive Format |
| --- | --- | --- |
| **macOS** (`darwin`) | `arm64` (Apple Silicon), `amd64` (Intel) | `.tar.gz` |
| **Linux** (`linux`) | `arm64`, `amd64` | `.tar.gz` |
| **Windows** (`windows`) | `amd64` *(ARM64 not yet built)* | `.zip` |

No Go toolchain or external runtime is required to install or run the CLI.

## Installation

### One-Line Install & Connect (Recommended)

Download the CLI, configure your TraceSlice credentials, register agent hooks, and verify connectivity in a single command:

**macOS / Linux (interactive prompt):**

```sh
curl -fsSL https://dl.traceslice.com/install.sh | sh -s -- codex
```

**macOS / Linux (non-interactive, copy & paste):**

```sh
curl -fsSL https://dl.traceslice.com/install.sh | sh -s -- codex --api-key <your-write-api-key>
```

**Windows (PowerShell 5.1 / 7+):**

```powershell
# Interactive prompt
$env:TRACESLICE_AGENT = "codex"; irm https://dl.traceslice.com/install.ps1 | iex

# Non-interactive
$env:TRACESLICE_AGENT = "codex"; $env:TRACESLICE_API_KEY = "<your-write-api-key>"; irm https://dl.traceslice.com/install.ps1 | iex
```

> If older Windows PowerShell 5.1 reports a TLS/connection error (`The underlying connection was closed`), prepend `[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12;` before `irm`.

> Replace `codex` with any supported agent name (e.g. `claude-code`, `dsh-desktop`, `antigravity`, `grok-build`, `hermes-cli`, `kimi-desktop`, `pi`, `opencode`, `workbuddy`, `qoder-cn`, `trae-cn`, `zcode`). The endpoint defaults to `https://cloud.traceslice.com`; pass `--endpoint <url>` (or `$env:TRACESLICE_OTLP_ENDPOINT`) for self-hosted deployments.

### Install or Upgrade CLI Only

Run the installer without an agent argument to install or upgrade only the binary without touching agent hooks:

**macOS / Linux:**

```sh
curl -fsSL https://dl.traceslice.com/install.sh | sh
```

**Windows (PowerShell 5.1 / 7+):**

```powershell
irm https://dl.traceslice.com/install.ps1 | iex
```

Verify the installation:

```sh
traceslice-agent-tracing --version
```

### Pin a Specific Version

**macOS / Linux:**

```sh
curl -fsSL https://dl.traceslice.com/install.sh | TRACESLICE_VERSION=v0.0.1 sh
```

**Windows (PowerShell):**

```powershell
$env:TRACESLICE_VERSION = "v0.0.1"
irm https://dl.traceslice.com/install.ps1 | iex
```

### Custom Install Directory

By default, macOS / Linux installs to `$HOME/.local/bin` (no `sudo` required) and Windows installs to `%LOCALAPPDATA%\TraceSlice\bin\` (no Administrator privileges required).

**macOS / Linux:**

```sh
curl -fsSL https://dl.traceslice.com/install.sh | TRACESLICE_INSTALL_DIR=/custom/bin sh
```

**Windows (PowerShell):**

```powershell
$env:TRACESLICE_INSTALL_DIR = "C:\Tools\TraceSlice\bin"
irm https://dl.traceslice.com/install.ps1 | iex
```

### Manual Installation from GitHub Releases

1. Download the archive for your platform and `checksums.txt` from [GitHub Releases](https://github.com/traceslice/traceslice-agent-tracing/releases).
2. Verify the SHA256 checksum:
   ```sh
   # macOS
   shasum -a 256 -c checksums.txt --ignore-missing
   # Linux
   sha256sum -c checksums.txt --ignore-missing
   ```
3. Extract the binary (`traceslice-agent-tracing` or `traceslice-agent-tracing.exe`) into a directory on your `PATH`.

### Upgrading

Re-run the one-line installer to upgrade to the latest release. As long as the install directory stays the same, all previously registered agent hooks continue to work without re-running `connect`.

### Uninstalling

1. Remove registered hooks for each connected agent:
   ```sh
   traceslice-agent-tracing disconnect codex
   traceslice-agent-tracing disconnect claude-code
   # Repeat for any other connected agents
   ```
2. Remove the CLI binary:
   - **macOS / Linux:** `rm -f "$HOME/.local/bin/traceslice-agent-tracing"`
   - **Windows (PowerShell):** `Remove-Item "$env:LOCALAPPDATA\TraceSlice" -Recurse -Force`
3. *(Optional)* Remove local configuration, state cursors, and logs:
   - **macOS / Linux:** `rm -rf "$HOME/.traceslice"`
   - **Windows (PowerShell):** `Remove-Item "$HOME\.traceslice" -Recurse -Force`

### PATH Troubleshooting

- **macOS / Linux (`command not found`)**: Add `$HOME/.local/bin` to your shell profile:
  - Zsh (`~/.zshrc`): `echo 'export PATH="$HOME/.local/bin:$PATH"' >> ~/.zshrc && source ~/.zshrc`
  - Bash (`~/.bashrc`): `echo 'export PATH="$HOME/.local/bin:$PATH"' >> ~/.bashrc && source ~/.bashrc`
- **Windows**: The installer updates both your User `PATH` and the current PowerShell session. If another terminal window does not recognize `traceslice-agent-tracing`, open a new terminal window.

## Supported & Planned Agents

| Status | Agent | Collection Mode |
| --- | --- | --- |
| Supported | **OpenAI Codex** (`codex`) | Lifecycle Hook + Rollout JSONL transcript (`hook-transcript`) |
| Supported | **Claude Code** (`claude-code`) | Lifecycle Hook + Session JSONL transcript (`hook-transcript`) |
| Supported | **DeepSeek Harness Desktop** (`dsh-desktop`) | Embedded zero-dependency Cordis OTel plugin (`~/.dsh/profiles/desktop/traceslice-dsh-plugin` via `cordis.patch.yml`, `native-otel`) |
| Supported | **Antigravity** (`antigravity`) | `PostInvocation`/`Stop` Hook + `transcript_full.jsonl` (`hook-transcript`) |
| Supported | **Grok Build** (`grok-build`, formerly Cursor) | Multi-hook event buffer (`beforeSubmitPrompt` / `after*` / `stop` via `~/.cursor/hooks.json`) + transcript merge (`hook-transcript`) |
| Supported | **Hermes CLI** (`hermes-cli`) | Managed Python plugin (`~/.hermes/plugins/traceslice-tracing/`, enabled in `~/.hermes/config.yaml`) capturing lifecycle hooks (`pre_api_request` / `post_api_request` / `post_tool_call` / `post_llm_call`) (`hook-transcript`) |
| Supported | **Kimi Desktop** (`kimi-desktop`) | `Stop` Hook in Kimi Desktop's embedded `kimi-code/home/config.toml` + `wire.jsonl` v1.5 stream (`hook-transcript`) |
| Supported | **Pi** (`pi`) | Managed TS extension (`~/.pi/agent/extensions/traceslice-tracing.ts`) + tree-structured `session.jsonl` (`hook-transcript`) |
| Supported | **OpenCode** (`opencode`) | Managed TS plugin (`~/.config/opencode/plugins/traceslice-tracing.ts`) on `session.idle` + session snapshot (`hook-transcript`) |
| Supported | **WorkBuddy** (`workbuddy`) | Claude-compatible `Stop` Hook + local transcript (`hook-transcript`) |
| Supported | **Qoder CN** (`qoder-cn`) | Claude-compatible `Stop` Hook + local transcript (`hook-transcript`) |
| Supported | **Trae CN** (`trae-cn`) | Multi-hook event buffer (`UserPromptSubmit` / `PreToolUse` / `PostToolUse` / `PostToolUseFailure` / `Stop` via `~/.trae-cn/hooks.json`, `hook-transcript`) |
| Supported | **ZCode** (`zcode`) | Claude-compatible `Stop` Hook + local transcript (`hook-transcript`) |
| Planned | **Enterprise HTTP Hook agents** (e.g., QwenWork / Qoder HTTP hooks) | Webhook receiver → OTLP bridge |

### Agent-Specific Runtime Notes

- **DeepSeek Harness Desktop (`dsh-desktop`)**: Uses an embedded zero-dependency Cordis OTel plugin (`traceslice-dsh-plugin`) with no `dsh` CLI, `pnpm`, or npm dependency. `connect dsh-desktop` extracts the plugin into `~/.dsh/profiles/desktop/traceslice-dsh-plugin` and mounts `./traceslice-dsh-plugin/index.mjs` in `~/.dsh/profiles/desktop/cordis.patch.yml` via a Cordis `insert` patch entry. Restart DeepSeek Harness Desktop to activate.
- **Grok Build (`grok-build`)**: Core transcript and hook-buffer collection has zero external dependencies. If `sqlite3` is available on `PATH`, the collector additionally enriches turns with model/timing/token metadata from Cursor/Grok Build's local `state.vscdb` (strictly fail-open when `sqlite3` is absent).
- **Trae CN (`trae-cn`, tested on v3.4.44)**: After running `connect trae-cn`, open Trae CN **Settings → Hooks**, enable **已配置的 Hooks** (Configured Hooks), and set **Hooks 命令运行方式** (Hook Execution Mode) to **本地自动运行** (Run Automatically Locally). If `sqlite3` is on `PATH`, the selected model name is read in read-only mode from `globalStorage/state.vscdb`. Note that Trae CN currently does not expose token usage, system prompt, or full available tool definitions.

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

# Connect DeepSeek Harness Desktop (configures ~/.dsh/profiles/desktop by default)
traceslice-agent-tracing connect dsh-desktop \
  --endpoint https://<your-traceslice-host>:4318 \
  --api-key <your-write-api-key>

# Check status and diagnose local setup
traceslice-agent-tracing doctor
```

## Data Collection & Privacy

- **Exported**: prompts and responses, system prompts, tool definitions, tool call arguments and results (which may include file contents, code snippets, and command output), model and token usage, timing, session IDs, the working directory path, and the Git branch name.
- The collector does **not** scan your repository, but any file content the agent reads is exported as part of the tool result.
- **Secret redaction**: before export, fixed patterns replace `Bearer` tokens, `sk-` keys, GitHub tokens such as `ghp_`, AWS access key IDs, and values written like `password=...`. This is not exhaustive: passwords in JSON fields, database connection strings, and private keys are not detected.
- **Opting out**: create `.traceslice.json` containing `{"enabled": false}` in the project root, or set `TRACESLICE_DISABLED=1`. Neither applies to `dsh-desktop`; use `disconnect` instead.
- **Metadata only**: currently supported by `dsh-desktop` only, via `--capture-content=false` on `connect`.
- **Local files**: `~/.traceslice` holds the config (including the API key), export cursors, and logs. Grok Build, Trae CN, Hermes CLI, and OpenCode also keep unredacted session caches there, which are not cleaned up automatically.

See [Data collection and privacy](https://docs.traceslice.com/ingest/data-privacy/) (Chinese) for storage, retention, and deletion.

## License

Released under the [MIT License](LICENSE).
