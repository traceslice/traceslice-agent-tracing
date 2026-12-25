package hermes

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
	"github.com/traceslice/traceslice-agent-tracing/internal/config"
	"github.com/traceslice/traceslice-agent-tracing/internal/ir"
)

const (
	AgentName           = "hermes-cli"
	EnvHermesHome       = "HERMES_HOME"
	pluginDirName       = "traceslice-tracing"
	pluginInitFilename  = "__init__.py"
	pluginManifestFile  = "plugin.yaml"
	configFilename      = "config.yaml"
	processLockFilename = "hermes-cli.lock"

	maxSystemPromptBytes = 128 * 1024
	maxToolDefsBytes     = 192 * 1024
)

var unsafeFilenameRe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// Adapter implements agent.ContextualTranscriptAdapter and agent.ProcessLockProvider for Hermes Agent (hermes-cli).
//
// It installs a thin, zero-dependency Python plugin into ~/.hermes/plugins/traceslice-tracing/
// (or <profile>/plugins/traceslice-tracing/, or <project>/.hermes/plugins/traceslice-tracing/)
// and enables it in config.yaml (`plugins.enabled`). The plugin subscribes to Hermes lifecycle
// hooks (`pre_llm_call`, `pre_api_request`, `post_api_request`, `api_request_error`,
// `on_tool_start`, `post_tool_call`, `post_llm_call`, `on_session_end`) to capture the full
// system prompt, available tool definitions, per-call LLM inputs/outputs/usage, and tool timings,
// then pipes each completed turn snapshot to `traceslice-agent-tracing hook hermes`.
type Adapter struct {
	// HomeDir overrides os.UserHomeDir() in tests (ignored if HermesHome or HERMES_HOME is set).
	HomeDir string
	// HermesHome overrides $HERMES_HOME directly in tests.
	HermesHome string
	// SnapshotDir overrides ~/.traceslice/state/hermes-snapshots in tests.
	SnapshotDir string
}

// New returns a Hermes Agent adapter.
func New() *Adapter {
	return &Adapter{}
}

func (a *Adapter) Name() string            { return AgentName }
func (a *Adapter) Mode() agent.Mode        { return agent.ModeHookTranscript }
func (a *Adapter) ProcessLockName() string { return processLockFilename }

func managedPyMarker() string {
	return "# traceslice-managed-bridge: " + AgentName
}

func (a *Adapter) baseDir(opts agent.InstallOptions) (string, error) {
	if opts.Scope == "project" && strings.TrimSpace(opts.ProjectDir) != "" {
		return filepath.Join(opts.ProjectDir, ".hermes"), nil
	}
	var root string
	switch {
	case strings.TrimSpace(a.HermesHome) != "":
		root = strings.TrimSpace(a.HermesHome)
	case strings.TrimSpace(a.HomeDir) != "":
		root = filepath.Join(strings.TrimSpace(a.HomeDir), ".hermes")
	case strings.TrimSpace(os.Getenv(EnvHermesHome)) != "":
		root = strings.TrimSpace(os.Getenv(EnvHermesHome))
	default:
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home dir: %w", err)
		}
		root = filepath.Join(home, ".hermes")
	}
	if prof := strings.TrimSpace(opts.Profile); prof != "" {
		return filepath.Join(root, "profiles", prof), nil
	}
	return root, nil
}

func (a *Adapter) pluginDir(opts agent.InstallOptions) (string, error) {
	base, err := a.baseDir(opts)
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "plugins", pluginDirName), nil
}

func (a *Adapter) pluginInitPath(opts agent.InstallOptions) (string, error) {
	dir, err := a.pluginDir(opts)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, pluginInitFilename), nil
}

func (a *Adapter) pluginManifestPath(opts agent.InstallOptions) (string, error) {
	dir, err := a.pluginDir(opts)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, pluginManifestFile), nil
}

func (a *Adapter) configPath(opts agent.InstallOptions) (string, error) {
	base, err := a.baseDir(opts)
	if err != nil {
		return "", err
	}
	return filepath.Join(base, configFilename), nil
}

func (a *Adapter) snapshotDir() (string, error) {
	if a.SnapshotDir != "" {
		return a.SnapshotDir, nil
	}
	stateDir, err := config.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(stateDir, "hermes-cli-snapshots"), nil
}

func renderPluginManifest() string {
	return fmt.Sprintf(`%s
name: %s
version: "0.1.0"
description: "Export Hermes Agent execution traces (turns, system prompt, tool definitions, LLM calls, and tool calls) to TraceSlice."
author: "TraceSlice"
provides_hooks:
  - pre_llm_call
  - pre_api_request
  - post_api_request
  - api_request_error
  - on_tool_start
  - post_tool_call
  - post_llm_call
  - on_session_end
`, managedPyMarker(), pluginDirName)
}

func renderBridgePlugin(binaryPath string) string {
	return fmt.Sprintf(`%s
# Managed by traceslice-agent-tracing. Re-run `+"`traceslice-agent-tracing connect hermes-cli`"+` to update.
from __future__ import annotations

import json
import os
import subprocess
import threading
import time
from typing import Any

TRACESLICE_BIN = %s
MAX_BUFFERED_TURNS = 64
MAX_SYSTEM_PROMPT_BYTES = %d
MAX_TOOL_DEFS_BYTES = %d
SUBPROCESS_TIMEOUT_SECS = 5.0

_LOCK = threading.Lock()
_TURNS: dict[str, dict[str, Any]] = {}
_SESSION_LAST_TURN: dict[str, str] = {}
_TOOL_STARTS: dict[str, float] = {}


def _hermes_version() -> str:
    try:
        from hermes_cli.version_info import get_version_info
        ver = str(get_version_info().derived_version or "").strip()
        if ver and ver.lower() != "unknown":
            return ver
    except Exception:
        pass
    try:
        from hermes_cli import __version__
        ver = str(__version__ or "").strip()
        if ver and ver.lower() != "unknown":
            return ver
    except Exception:
        pass
    return ""


def _resolve_session_cwd() -> str:
    try:
        from hermes_cli.plugin_session import session_cwd
        cwd = str(session_cwd() or "").strip()
        if cwd:
            return cwd
    except Exception:
        pass
    env_cwd = str(os.environ.get("TERMINAL_CWD") or "").strip()
    if env_cwd:
        return env_cwd
    try:
        return os.getcwd()
    except Exception:
        return ""


def _truncate_utf8(text: str, limit: int) -> str:
    if not text or limit <= 0:
        return ""
    raw = text.encode("utf-8", errors="replace")
    if len(raw) <= limit:
        return text
    return raw[:limit].decode("utf-8", errors="ignore")


def _extract_text(value: Any) -> str:
    if value is None:
        return ""
    if isinstance(value, str):
        return value
    if isinstance(value, list):
        parts: list[str] = []
        for item in value:
            if isinstance(item, str):
                if item:
                    parts.append(item)
            elif isinstance(item, dict):
                t = item.get("text") or item.get("content")
                if isinstance(t, str) and t:
                    parts.append(t)
        return "\n".join(parts)
    if isinstance(value, dict):
        for k in ("text", "content"):
            v = value.get(k)
            if isinstance(v, str) and v:
                return v
    return str(value)


def _registry_definition_for(name: str) -> dict[str, Any] | None:
    try:
        from tools.registry import registry
        if hasattr(registry, "definition_for"):
            raw = registry.definition_for(name)
            if isinstance(raw, dict):
                return raw
    except Exception:
        pass
    return None


def _normalize_tool_defs(raw_tools: Any) -> list[dict[str, Any]]:
    if not isinstance(raw_tools, list):
        return []
    out: list[dict[str, Any]] = []
    seen: set[str] = set()
    total_bytes = 0
    for item in raw_tools:
        if not isinstance(item, dict):
            continue
        fn = item.get("function") if isinstance(item.get("function"), dict) else None
        if fn is not None:
            name = str(fn.get("name") or "").strip()
            desc = str(fn.get("description") or "").strip()
            params = fn.get("parameters")
        else:
            name = str(item.get("name") or "").strip()
            desc = str(item.get("description") or "").strip()
            params = item.get("parameters")
            if params is None:
                params = item.get("input_schema")
        if not name or name in seen:
            continue
        seen.add(name)
        # Prefer the live, un-truncated schema from tools.registry over hook-sanitized payloads
        # (which cap nesting at max_depth=8 and strings at max_string=1000).
        reg_def = _registry_definition_for(name)
        if isinstance(reg_def, dict):
            reg_fn = reg_def.get("function") if isinstance(reg_def.get("function"), dict) else None
            if reg_fn is not None:
                reg_desc = str(reg_fn.get("description") or "").strip()
                reg_params = reg_fn.get("parameters")
            else:
                reg_desc = str(reg_def.get("description") or "").strip()
                reg_params = reg_def.get("parameters")
                if reg_params is None:
                    reg_params = reg_def.get("input_schema")
            if reg_desc:
                desc = reg_desc
            if reg_params is not None:
                params = reg_params
        entry: dict[str, Any] = {"name": name}
        if desc:
            entry["description"] = _truncate_utf8(desc, 1024)
        if params is not None:
            entry["parameters"] = params
        try:
            encoded_len = len(json.dumps(entry, ensure_ascii=False, default=str).encode("utf-8"))
        except Exception:
            entry.pop("parameters", None)
            encoded_len = len(json.dumps(entry, ensure_ascii=False, default=str).encode("utf-8"))
        if total_bytes + encoded_len > MAX_TOOL_DEFS_BYTES:
            # Drop parameters to preserve at least tool names/descriptions within budget.
            entry.pop("parameters", None)
            encoded_len = len(json.dumps(entry, ensure_ascii=False, default=str).encode("utf-8"))
            if total_bytes + encoded_len > MAX_TOOL_DEFS_BYTES:
                break
        total_bytes += encoded_len
        out.append(entry)
    return out


def _fallback_registry_tools() -> list[dict[str, Any]]:
    try:
        from tools.registry import registry
        names = registry.get_all_tool_names() if hasattr(registry, "get_all_tool_names") else []
        if names and hasattr(registry, "get_definitions"):
            return _normalize_tool_defs(registry.get_definitions(set(names), quiet=True))
    except Exception:
        pass
    return []


def _extract_reasoning(msg: Any) -> str:
    if msg is None:
        return ""
    if isinstance(msg, dict):
        for key in ("reasoning", "reasoning_content"):
            val = msg.get(key)
            if isinstance(val, str) and val.strip():
                return val.strip()
        details = msg.get("reasoning_details")
        if isinstance(details, list):
            parts = []
            for d in details:
                if isinstance(d, dict):
                    t = d.get("text") or d.get("summary") or d.get("content")
                    if isinstance(t, str) and t.strip():
                        parts.append(t.strip())
            return "\n".join(parts)
        return ""
    for attr in ("reasoning", "reasoning_content"):
        val = getattr(msg, attr, None)
        if isinstance(val, str) and val.strip():
            return val.strip()
    return ""


def _serialize_tool_calls(raw_calls: Any) -> list[dict[str, Any]]:
    if not isinstance(raw_calls, list):
        return []
    out: list[dict[str, Any]] = []
    for tc in raw_calls:
        if isinstance(tc, dict):
            fn = tc.get("function") if isinstance(tc.get("function"), dict) else {}
            name = str(fn.get("name") or tc.get("name") or "").strip()
            args = fn.get("arguments") if "arguments" in fn else tc.get("arguments")
            call_id = str(tc.get("id") or tc.get("call_id") or "")
        else:
            fn = getattr(tc, "function", None)
            name = str(getattr(fn, "name", "") or getattr(tc, "name", "") or "").strip()
            args = getattr(fn, "arguments", None) if fn is not None else getattr(tc, "arguments", None)
            call_id = str(getattr(tc, "id", "") or getattr(tc, "call_id", "") or "")
        if not name:
            continue
        if isinstance(args, (dict, list)):
            try:
                args_str = json.dumps(args, ensure_ascii=False, default=str)
            except Exception:
                args_str = str(args)
        else:
            args_str = "" if args is None else str(args)
        out.append({"id": call_id, "name": name, "arguments": args_str})
    return out


def _serialize_messages(raw_msgs: Any) -> list[dict[str, Any]]:
    if not isinstance(raw_msgs, list):
        return []
    out: list[dict[str, Any]] = []
    for msg in raw_msgs:
        if not isinstance(msg, dict):
            continue
        role = str(msg.get("role") or "").strip()
        if not role:
            continue
        entry: dict[str, Any] = {"role": role}
        content = _extract_text(msg.get("content"))
        if content:
            entry["content"] = content
        tcid = msg.get("tool_call_id") or msg.get("call_id")
        if tcid:
            entry["tool_call_id"] = str(tcid)
        tcalls = _serialize_tool_calls(msg.get("tool_calls"))
        if tcalls:
            entry["tool_calls"] = tcalls
        reasoning = _extract_reasoning(msg)
        if reasoning:
            entry["reasoning"] = reasoning
        out.append(entry)
    return out


def _turn_key(session_id: str, turn_id: str) -> str:
    return f"{session_id}::{turn_id}"


def _ensure_turn(session_id: str, turn_id: str, *, now: float) -> dict[str, Any]:
    key = _turn_key(session_id, turn_id)
    turn = _TURNS.get(key)
    if turn is None:
        if len(_TURNS) >= MAX_BUFFERED_TURNS:
            oldest = next(iter(_TURNS))
            _TURNS.pop(oldest, None)
        turn = {
            "schema_version": 1,
            "agent": "hermes-cli",
            "agent_version": _hermes_version(),
            "session_id": session_id,
            "turn_id": turn_id,
            "cwd": _resolve_session_cwd(),
            "platform": "",
            "started_at": now,
            "ended_at": 0.0,
            "user_input": "",
            "final_output": "",
            "system_prompt": "",
            "reasoning_effort": "",
            "aborted": False,
            "status_message": "",
            "tool_definitions": [],
            "llm_calls": [],
            "tool_calls": [],
            "_llm_by_req_id": {},
        }
        _TURNS[key] = turn
    if session_id:
        _SESSION_LAST_TURN[session_id] = key
    return turn


def _emit_snapshot(snapshot: dict[str, Any]) -> None:
    payload_obj = {k: v for k, v in snapshot.items() if not k.startswith("_")}
    try:
        payload = json.dumps(payload_obj, ensure_ascii=False, default=str).encode("utf-8")
    except Exception:
        return

    def _run() -> None:
        try:
            proc = subprocess.Popen(
                [TRACESLICE_BIN, "hook", "hermes-cli"],
                stdin=subprocess.PIPE,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
                cwd=payload_obj.get("cwd") or None,
            )
            try:
                proc.communicate(input=payload, timeout=SUBPROCESS_TIMEOUT_SECS)
            except Exception:
                try:
                    proc.kill()
                except Exception:
                    pass
        except Exception:
            pass

    t = threading.Thread(target=_run, name="traceslice-hermes-cli-hook", daemon=True)
    t.start()


def _on_pre_llm_call(**kwargs: Any) -> None:
    now = time.time()
    session_id = str(kwargs.get("session_id") or "")
    turn_id = str(kwargs.get("turn_id") or kwargs.get("task_id") or "")
    if not session_id and not turn_id:
        return
    with _LOCK:
        turn = _ensure_turn(session_id, turn_id, now=now)
        if kwargs.get("user_message") is not None:
            turn["user_input"] = _extract_text(kwargs.get("user_message"))
        if kwargs.get("platform"):
            turn["platform"] = str(kwargs.get("platform"))
        if kwargs.get("model") and not turn.get("model"):
            turn["model"] = str(kwargs.get("model"))


def _on_pre_api_request(**kwargs: Any) -> None:
    now = float(kwargs.get("started_at") or time.time())
    session_id = str(kwargs.get("session_id") or "")
    turn_id = str(kwargs.get("turn_id") or kwargs.get("task_id") or "")
    api_req_id = str(kwargs.get("api_request_id") or f"req-{int(now * 1000)}")
    if not session_id and not turn_id:
        return

    sys_prompt = _truncate_utf8(_extract_text(kwargs.get("system_prompt")), MAX_SYSTEM_PROMPT_BYTES)
    req_obj = kwargs.get("request")
    body = req_obj.get("body") if isinstance(req_obj, dict) and isinstance(req_obj.get("body"), dict) else {}
    tool_defs = _normalize_tool_defs(body.get("tools"))
    if not tool_defs and int(kwargs.get("tool_count") or 0) > 0:
        tool_defs = _fallback_registry_tools()

    effort = ""
    if isinstance(body.get("reasoning_effort"), str):
        effort = body["reasoning_effort"].strip()
    elif isinstance(body.get("reasoning"), dict) and isinstance(body["reasoning"].get("effort"), str):
        effort = body["reasoning"]["effort"].strip()

    req_msgs = _serialize_messages(kwargs.get("request_messages"))

    with _LOCK:
        turn = _ensure_turn(session_id, turn_id, now=now)
        if not turn["user_input"] and kwargs.get("user_message") is not None:
            turn["user_input"] = _extract_text(kwargs.get("user_message"))
        if sys_prompt and not turn["system_prompt"]:
            turn["system_prompt"] = sys_prompt
        if effort and not turn["reasoning_effort"]:
            turn["reasoning_effort"] = effort
        if tool_defs and not turn["tool_definitions"]:
            turn["tool_definitions"] = tool_defs
        if kwargs.get("platform") and not turn["platform"]:
            turn["platform"] = str(kwargs.get("platform"))

        call = {
            "id": api_req_id,
            "api_call_count": int(kwargs.get("api_call_count") or (len(turn["llm_calls"]) + 1)),
            "provider": str(kwargs.get("provider") or ""),
            "model": str(kwargs.get("model") or ""),
            "api_mode": str(kwargs.get("api_mode") or ""),
            "started_at": now,
            "ended_at": 0.0,
            "input": req_msgs,
            "output": [],
            "tool_definitions": tool_defs if tool_defs else None,
            "usage": {},
            "finish_reason": "",
            "reasoning": "",
        }
        turn["llm_calls"].append(call)
        turn["_llm_by_req_id"][api_req_id] = call


def _on_post_api_request(**kwargs: Any) -> None:
    now = float(kwargs.get("ended_at") or time.time())
    session_id = str(kwargs.get("session_id") or "")
    turn_id = str(kwargs.get("turn_id") or kwargs.get("task_id") or "")
    api_req_id = str(kwargs.get("api_request_id") or "")
    if not session_id and not turn_id:
        return

    resp_obj = kwargs.get("response") if isinstance(kwargs.get("response"), dict) else {}
    asst_raw = kwargs.get("assistant_message")
    asst_dict = resp_obj.get("assistant_message") if isinstance(resp_obj.get("assistant_message"), dict) else {}

    content = ""
    if asst_raw is not None:
        content = _extract_text(getattr(asst_raw, "content", None) if not isinstance(asst_raw, dict) else asst_raw.get("content"))
    if not content:
        content = _extract_text(asst_dict.get("content"))

    reasoning = _extract_reasoning(asst_raw) or _extract_reasoning(asst_dict)
    raw_tcs = (getattr(asst_raw, "tool_calls", None) if (asst_raw is not None and not isinstance(asst_raw, dict)) else (asst_raw.get("tool_calls") if isinstance(asst_raw, dict) else None))
    if not raw_tcs:
        raw_tcs = asst_dict.get("tool_calls")
    tcalls = _serialize_tool_calls(raw_tcs)

    out_msg: dict[str, Any] = {"role": "assistant"}
    if content:
        out_msg["content"] = content
    if tcalls:
        out_msg["tool_calls"] = tcalls
    if reasoning:
        out_msg["reasoning"] = reasoning

    usage = kwargs.get("usage") if isinstance(kwargs.get("usage"), dict) else resp_obj.get("usage")
    if not isinstance(usage, dict):
        usage = {}

    with _LOCK:
        turn = _ensure_turn(session_id, turn_id, now=float(kwargs.get("started_at") or now))
        call = turn["_llm_by_req_id"].get(api_req_id) if api_req_id else None
        if call is None:
            call = {
                "id": api_req_id or f"req-{len(turn['llm_calls']) + 1}",
                "api_call_count": int(kwargs.get("api_call_count") or (len(turn["llm_calls"]) + 1)),
                "provider": str(kwargs.get("provider") or ""),
                "model": str(kwargs.get("model") or ""),
                "api_mode": str(kwargs.get("api_mode") or ""),
                "started_at": float(kwargs.get("started_at") or now),
                "ended_at": now,
                "input": [],
                "output": [],
                "usage": {},
                "finish_reason": "",
                "reasoning": "",
            }
            turn["llm_calls"].append(call)
            if api_req_id:
                turn["_llm_by_req_id"][api_req_id] = call

        call["ended_at"] = now
        if kwargs.get("started_at"):
            call["started_at"] = float(kwargs["started_at"])
        if kwargs.get("response_model"):
            call["response_model"] = str(kwargs["response_model"])
        elif resp_obj.get("model"):
            call["response_model"] = str(resp_obj["model"])
        if kwargs.get("finish_reason"):
            call["finish_reason"] = str(kwargs["finish_reason"])
        elif resp_obj.get("finish_reason"):
            call["finish_reason"] = str(resp_obj["finish_reason"])
        if resp_obj.get("upstream_provider"):
            call["upstream_provider"] = str(resp_obj["upstream_provider"])
        call["output"] = [out_msg]
        call["reasoning"] = reasoning
        call["usage"] = usage


def _on_api_request_error(**kwargs: Any) -> None:
    now = float(kwargs.get("ended_at") or time.time())
    session_id = str(kwargs.get("session_id") or "")
    turn_id = str(kwargs.get("turn_id") or kwargs.get("task_id") or "")
    api_req_id = str(kwargs.get("api_request_id") or "")
    if not session_id and not turn_id:
        return
    with _LOCK:
        turn = _TURNS.get(_turn_key(session_id, turn_id))
        if not turn:
            return
        call = turn["_llm_by_req_id"].get(api_req_id)
        if call is not None:
            call["ended_at"] = now
            err = kwargs.get("error")
            if isinstance(err, dict):
                call["error"] = str(err.get("message") or err.get("type") or "api_request_error")
            elif err:
                call["error"] = str(err)


def _on_tool_start(**kwargs: Any) -> None:
    tcid = str(kwargs.get("tool_call_id") or "")
    if not tcid:
        return
    with _LOCK:
        if len(_TOOL_STARTS) > 512:
            _TOOL_STARTS.clear()
        _TOOL_STARTS[tcid] = time.time()


def _on_post_tool_call(**kwargs: Any) -> None:
    now = time.time()
    session_id = str(kwargs.get("session_id") or "")
    turn_id = str(kwargs.get("turn_id") or kwargs.get("task_id") or "")
    tcid = str(kwargs.get("tool_call_id") or "")
    tool_name = str(kwargs.get("tool_name") or "")
    if not tool_name:
        return

    duration_ms = int(kwargs.get("duration_ms") or 0)
    args = kwargs.get("args")
    if isinstance(args, (dict, list)):
        try:
            args_str = json.dumps(args, ensure_ascii=False, default=str)
        except Exception:
            args_str = str(args)
    else:
        args_str = "" if args is None else str(args)

    res = kwargs.get("result")
    if isinstance(res, (dict, list)):
        try:
            res_str = json.dumps(res, ensure_ascii=False, default=str)
        except Exception:
            res_str = str(res)
    else:
        res_str = "" if res is None else str(res)

    status = str(kwargs.get("status") or "").lower()
    err_msg = str(kwargs.get("error_message") or "")
    is_err = status in ("error", "failed", "blocked", "timeout", "cancelled") or bool(err_msg)

    with _LOCK:
        started_at = _TOOL_STARTS.pop(tcid, 0.0) if tcid else 0.0
        if started_at <= 0.0:
            started_at = now - (duration_ms / 1000.0) if duration_ms > 0 else now
        key = _turn_key(session_id, turn_id)
        if key not in _TURNS and session_id and session_id in _SESSION_LAST_TURN:
            key = _SESSION_LAST_TURN[session_id]
        turn = _TURNS.get(key)
        if turn is None:
            turn = _ensure_turn(session_id, turn_id or "turn-0", now=started_at)
        turn["tool_calls"].append({
            "call_id": tcid,
            "name": tool_name,
            "arguments": args_str,
            "result": res_str,
            "is_error": is_err,
            "error_message": err_msg,
            "started_at": started_at,
            "ended_at": now,
        })


def _on_post_llm_call(**kwargs: Any) -> None:
    now = time.time()
    session_id = str(kwargs.get("session_id") or "")
    turn_id = str(kwargs.get("turn_id") or kwargs.get("task_id") or "")
    if not session_id and not turn_id:
        return
    with _LOCK:
        key = _turn_key(session_id, turn_id)
        turn = _TURNS.pop(key, None)
        if turn is None:
            turn = _ensure_turn(session_id, turn_id, now=now)
            _TURNS.pop(key, None)
        if _SESSION_LAST_TURN.get(session_id) == key:
            _SESSION_LAST_TURN.pop(session_id, None)
        turn["ended_at"] = now
        if kwargs.get("user_message") is not None and not turn["user_input"]:
            turn["user_input"] = _extract_text(kwargs.get("user_message"))
        if kwargs.get("assistant_response") is not None:
            turn["final_output"] = _extract_text(kwargs.get("assistant_response"))
        if kwargs.get("platform") and not turn["platform"]:
            turn["platform"] = str(kwargs.get("platform"))
    _emit_snapshot(turn)


def _on_session_end(**kwargs: Any) -> None:
    now = time.time()
    session_id = str(kwargs.get("session_id") or "")
    if not session_id:
        return
    flushed: list[dict[str, Any]] = []
    with _LOCK:
        prefix = f"{session_id}::"
        keys = [k for k in list(_TURNS.keys()) if k.startswith(prefix)]
        for k in keys:
            turn = _TURNS.pop(k, None)
            if turn is not None:
                turn["ended_at"] = now
                turn["aborted"] = True
                turn["status_message"] = str(kwargs.get("reason") or "session ended before turn completion")
                flushed.append(turn)
        _SESSION_LAST_TURN.pop(session_id, None)
    for turn in flushed:
        _emit_snapshot(turn)


def register(ctx: Any) -> None:
    """Register TraceSlice lifecycle hooks on the Hermes PluginContext."""
    hooks = (
        ("pre_llm_call", _on_pre_llm_call),
        ("pre_api_request", _on_pre_api_request),
        ("post_api_request", _on_post_api_request),
        ("api_request_error", _on_api_request_error),
        ("on_tool_start", _on_tool_start),
        ("post_tool_call", _on_post_tool_call),
        ("post_llm_call", _on_post_llm_call),
        ("on_session_end", _on_session_end),
    )
    for name, cb in hooks:
        try:
            ctx.register_hook(name, cb)
        except Exception:
            pass
`, managedPyMarker(), agent.FormatJSStringLiteral(binaryPath), maxSystemPromptBytes, maxToolDefsBytes)
}

// Install writes the managed Hermes plugin files and enables the plugin in config.yaml.
func (a *Adapter) Install(opts agent.InstallOptions) (agent.InstallResult, error) {
	if strings.TrimSpace(opts.BinaryPath) == "" {
		return agent.InstallResult{}, fmt.Errorf("binary path is required")
	}
	initPath, err := a.pluginInitPath(opts)
	if err != nil {
		return agent.InstallResult{}, err
	}
	manifestPath, err := a.pluginManifestPath(opts)
	if err != nil {
		return agent.InstallResult{}, err
	}

	if err := agent.WriteManagedBridgeFile(manifestPath, renderPluginManifest()); err != nil {
		return agent.InstallResult{}, err
	}
	if err := agent.WriteManagedBridgeFile(initPath, renderBridgePlugin(opts.BinaryPath)); err != nil {
		return agent.InstallResult{}, err
	}

	notes := []string{
		fmt.Sprintf("Installed Hermes plugin at %s", filepath.Dir(initPath)),
	}

	if opts.Scope != "project" {
		cfgPath, err := a.configPath(opts)
		if err != nil {
			return agent.InstallResult{}, err
		}
		if err := enablePluginInConfig(cfgPath, pluginDirName); err != nil {
			return agent.InstallResult{}, fmt.Errorf("enable plugin in %s: %w", cfgPath, err)
		}
		notes = append(notes, fmt.Sprintf("Enabled %q in %s (plugins.enabled)", pluginDirName, cfgPath))
		notes = append(notes, "Start or restart `hermes` to activate tracing.")
	} else {
		notes = append(notes, "Project-scoped Hermes plugins require HERMES_ENABLE_PROJECT_PLUGINS=1 and `plugins.enabled` containing `traceslice-tracing`.")
	}

	return agent.InstallResult{
		ConfigPath: initPath,
		Notes:      notes,
	}, nil
}

// Uninstall removes the managed Hermes plugin files and removes the plugin from config.yaml.
func (a *Adapter) Uninstall(opts agent.InstallOptions) error {
	initPath, err := a.pluginInitPath(opts)
	if err != nil {
		return err
	}
	manifestPath, err := a.pluginManifestPath(opts)
	if err != nil {
		return err
	}
	marker := managedPyMarker()
	if err := agent.RemoveManagedBridgeFile(initPath, marker); err != nil {
		return err
	}
	if err := agent.RemoveManagedBridgeFile(manifestPath, marker); err != nil {
		return err
	}
	// Remove plugin dir if empty.
	_ = os.Remove(filepath.Dir(initPath))

	if opts.Scope != "project" {
		cfgPath, err := a.configPath(opts)
		if err != nil {
			return err
		}
		if err := disablePluginInConfig(cfgPath, pluginDirName); err != nil {
			return fmt.Errorf("update %s: %w", cfgPath, err)
		}
	}
	return nil
}

// Check verifies that the managed plugin files exist and are enabled in config.yaml.
func (a *Adapter) Check(opts agent.InstallOptions) agent.CheckResult {
	initPath, err := a.pluginInitPath(opts)
	if err != nil {
		return agent.CheckResult{Installed: false, Detail: err.Error()}
	}
	manifestPath, err := a.pluginManifestPath(opts)
	if err != nil {
		return agent.CheckResult{Installed: false, ConfigPath: initPath, Detail: err.Error()}
	}
	marker := managedPyMarker()
	okInit, detailInit := agent.CheckManagedBridgeFile(initPath, marker)
	if !okInit {
		return agent.CheckResult{Installed: false, ConfigPath: initPath, Detail: detailInit}
	}
	okMan, detailMan := agent.CheckManagedBridgeFile(manifestPath, marker)
	if !okMan {
		return agent.CheckResult{Installed: false, ConfigPath: initPath, Detail: "plugin.yaml: " + detailMan}
	}
	if opts.Scope != "project" {
		cfgPath, err := a.configPath(opts)
		if err != nil {
			return agent.CheckResult{Installed: false, ConfigPath: initPath, Detail: err.Error()}
		}
		enabled, reason := isPluginEnabledInConfig(cfgPath, pluginDirName)
		if !enabled {
			return agent.CheckResult{
				Installed:  false,
				ConfigPath: initPath,
				Detail:     fmt.Sprintf("plugin installed but %s (%s)", reason, cfgPath),
			}
		}
	}
	return agent.CheckResult{
		Installed:  true,
		ConfigPath: initPath,
		Detail:     "managed Hermes plugin installed and enabled",
	}
}

func enablePluginInConfig(cfgPath, name string) error {
	root, err := loadYAMLMap(cfgPath)
	if err != nil {
		return err
	}
	plugins, _ := root["plugins"].(map[string]any)
	if plugins == nil {
		plugins = map[string]any{}
		root["plugins"] = plugins
	}

	enabled := toStringSlice(plugins["enabled"])
	if !containsString(enabled, name) {
		enabled = append(enabled, name)
	}
	plugins["enabled"] = toAnySlice(enabled)

	if disabled := toStringSlice(plugins["disabled"]); containsString(disabled, name) {
		filtered := removeString(disabled, name)
		if len(filtered) == 0 {
			delete(plugins, "disabled")
		} else {
			plugins["disabled"] = toAnySlice(filtered)
		}
	}
	return saveYAMLMap(cfgPath, root)
}

func disablePluginInConfig(cfgPath, name string) error {
	if _, err := os.Stat(cfgPath); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	root, err := loadYAMLMap(cfgPath)
	if err != nil {
		return err
	}
	plugins, _ := root["plugins"].(map[string]any)
	if plugins == nil {
		return nil
	}
	enabled := toStringSlice(plugins["enabled"])
	if !containsString(enabled, name) {
		return nil
	}
	filtered := removeString(enabled, name)
	plugins["enabled"] = toAnySlice(filtered)
	return saveYAMLMap(cfgPath, root)
}

func isPluginEnabledInConfig(cfgPath, name string) (bool, string) {
	if _, err := os.Stat(cfgPath); errors.Is(err, os.ErrNotExist) {
		return false, "config.yaml not found"
	}
	root, err := loadYAMLMap(cfgPath)
	if err != nil {
		return false, fmt.Sprintf("read config.yaml: %v", err)
	}
	plugins, _ := root["plugins"].(map[string]any)
	if plugins == nil {
		return false, "plugins.enabled missing"
	}
	if containsString(toStringSlice(plugins["disabled"]), name) {
		return false, "listed in plugins.disabled"
	}
	if !containsString(toStringSlice(plugins["enabled"]), name) {
		return false, "not listed in plugins.enabled"
	}
	return true, "enabled"
}

func loadYAMLMap(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return map[string]any{}, nil
	}
	var out map[string]any
	if err := yaml.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("parse yaml %s: %w", path, err)
	}
	if out == nil {
		out = map[string]any{}
	}
	return out, nil
}

func saveYAMLMap(path string, root map[string]any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	encoded, err := yaml.Marshal(root)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".hermes-config-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func toStringSlice(v any) []string {
	raw, ok := v.([]any)
	if !ok {
		if ss, ok := v.([]string); ok {
			return append([]string(nil), ss...)
		}
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, strings.TrimSpace(s))
		}
	}
	return out
}

func toAnySlice(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

func containsString(ss []string, target string) bool {
	for _, s := range ss {
		if s == target {
			return true
		}
	}
	return false
}

func removeString(ss []string, target string) []string {
	out := make([]string, 0, len(ss))
	for _, s := range ss {
		if s != target {
			out = append(out, s)
		}
	}
	return out
}

// --- Snapshot wire format & transcript parsing ---

type turnSnapshot struct {
	SchemaVersion   int                 `json:"schema_version"`
	Agent           string              `json:"agent"`
	AgentVersion    string              `json:"agent_version"`
	SessionID       string              `json:"session_id"`
	TurnID          string              `json:"turn_id"`
	CWD             string              `json:"cwd"`
	Platform        string              `json:"platform"`
	Model           string              `json:"model"`
	StartedAt       float64             `json:"started_at"`
	EndedAt         float64             `json:"ended_at"`
	UserInput       string              `json:"user_input"`
	FinalOutput     string              `json:"final_output"`
	SystemPrompt    string              `json:"system_prompt"`
	ReasoningEffort string              `json:"reasoning_effort"`
	Aborted         bool                `json:"aborted"`
	StatusMessage   string              `json:"status_message"`
	ToolDefinitions []ir.ToolDefinition `json:"tool_definitions"`
	LLMCalls        []llmCallSnapshot   `json:"llm_calls"`
	ToolCalls       []toolCallSnapshot  `json:"tool_calls"`
}

type llmCallSnapshot struct {
	ID               string              `json:"id"`
	APICallCount     int                 `json:"api_call_count"`
	Provider         string              `json:"provider"`
	UpstreamProvider string              `json:"upstream_provider"`
	Model            string              `json:"model"`
	ResponseModel    string              `json:"response_model"`
	APIMode          string              `json:"api_mode"`
	StartedAt        float64             `json:"started_at"`
	EndedAt          float64             `json:"ended_at"`
	Input            []ir.Message        `json:"input"`
	Output           []ir.Message        `json:"output"`
	ToolDefinitions  []ir.ToolDefinition `json:"tool_definitions"`
	Usage            usageSnapshot       `json:"usage"`
	FinishReason     string              `json:"finish_reason"`
	Reasoning        string              `json:"reasoning"`
	Error            string              `json:"error"`
}

type usageSnapshot struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	TotalTokens      int64 `json:"total_tokens"`
	CacheReadTokens  int64 `json:"cache_read_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens"`
	ReasoningTokens  int64 `json:"reasoning_tokens"`
}

type toolCallSnapshot struct {
	CallID       string  `json:"call_id"`
	Name         string  `json:"name"`
	Arguments    string  `json:"arguments"`
	Result       string  `json:"result"`
	IsError      bool    `json:"is_error"`
	ErrorMessage string  `json:"error_message"`
	StartedAt    float64 `json:"started_at"`
	EndedAt      float64 `json:"ended_at"`
}

// ParseHookStdin accepts a turn snapshot JSON payload from the Hermes bridge plugin,
// appends it to the per-session JSONL snapshot file, and returns a HookEvent pointing to it.
func (a *Adapter) ParseHookStdin(data []byte) (agent.HookEvent, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return agent.HookEvent{}, fmt.Errorf("empty hook stdin")
	}
	var snap turnSnapshot
	if err := json.Unmarshal(trimmed, &snap); err != nil {
		return agent.HookEvent{}, fmt.Errorf("decode hermes hook snapshot: %w", err)
	}
	sessionID := strings.TrimSpace(snap.SessionID)
	if sessionID == "" {
		sessionID = "unknown-session"
		snap.SessionID = sessionID
	}
	turnID := strings.TrimSpace(snap.TurnID)
	if turnID == "" {
		turnID = fmt.Sprintf("turn-%d", int64(snap.StartedAt*1000))
		snap.TurnID = turnID
	}

	dir, err := a.snapshotDir()
	if err != nil {
		return agent.HookEvent{}, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return agent.HookEvent{}, fmt.Errorf("create hermes snapshot dir: %w", err)
	}
	safeName := unsafeFilenameRe.ReplaceAllString(sessionID, "_")
	if safeName == "" || safeName == "." || safeName == ".." {
		safeName = "session"
	}
	snapPath := filepath.Join(dir, safeName+".jsonl")

	line, err := json.Marshal(snap)
	if err != nil {
		return agent.HookEvent{}, fmt.Errorf("marshal hermes snapshot: %w", err)
	}
	f, err := os.OpenFile(snapPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return agent.HookEvent{}, fmt.Errorf("open hermes snapshot %s: %w", snapPath, err)
	}
	_, writeErr := f.Write(append(line, '\n'))
	closeErr := f.Close()
	if writeErr != nil {
		return agent.HookEvent{}, fmt.Errorf("write hermes snapshot: %w", writeErr)
	}
	if closeErr != nil {
		return agent.HookEvent{}, fmt.Errorf("close hermes snapshot: %w", closeErr)
	}

	return agent.HookEvent{
		SessionID:      sessionID,
		TurnID:         turnID,
		TranscriptPath: snapPath,
		CWD:            snap.CWD,
		EventName:      "post_llm_call",
	}, nil
}

// ResolveTranscript returns ev.TranscriptPath if set, or the newest snapshot JSONL file.
func (a *Adapter) ResolveTranscript(ev agent.HookEvent) (string, error) {
	if p := strings.TrimSpace(ev.TranscriptPath); p != "" {
		return p, nil
	}
	dir, err := a.snapshotDir()
	if err != nil {
		return "", err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", fmt.Errorf("read hermes snapshots dir %s: %w", dir, err)
	}
	var bestPath string
	var bestMod time.Time
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if bestPath == "" || info.ModTime().After(bestMod) {
			bestPath = filepath.Join(dir, entry.Name())
			bestMod = info.ModTime()
		}
	}
	if bestPath == "" {
		return "", fmt.Errorf("no hermes snapshot files found in %s", dir)
	}
	return bestPath, nil
}

// ParseTranscript parses a Hermes snapshot JSONL file into IR turns.
func (a *Adapter) ParseTranscript(path string) ([]ir.Turn, error) {
	res, err := a.ParseTranscriptWithOptions(path, agent.ParseOptions{IncludeUnfinalized: true})
	return res.Turns, err
}

// ParseTranscriptWithOptions parses a Hermes snapshot JSONL file with diagnostics.
func (a *Adapter) ParseTranscriptWithOptions(path string, opts agent.ParseOptions) (agent.ParseResult, error) {
	f, err := os.Open(path)
	if err != nil {
		return agent.ParseResult{}, fmt.Errorf("open hermes transcript %s: %w", path, err)
	}
	defer f.Close()

	var result agent.ParseResult
	seenTurnIdx := map[string]int{}

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var snap turnSnapshot
		if err := json.Unmarshal(line, &snap); err != nil {
			result.Warnings++
			if opts.Logger != nil {
				opts.Logger.Warn("skipping malformed hermes snapshot line", "file", filepath.Base(path), "line", lineNo, "err", err)
			}
			continue
		}
		turn := snapshotToIRTurn(snap, lineNo)
		if idx, exists := seenTurnIdx[turn.TurnID]; exists {
			turnNumber := idx + 1
			turn.Name = fmt.Sprintf("%s.turn #%d", AgentName, turnNumber)
			if turn.Metadata == nil {
				turn.Metadata = map[string]string{}
			}
			turn.Metadata[AgentName+".turn_number"] = strconv.Itoa(turnNumber)
			result.Turns[idx] = turn
		} else {
			turnNumber := len(result.Turns) + 1
			turn.Name = fmt.Sprintf("%s.turn #%d", AgentName, turnNumber)
			if turn.Metadata == nil {
				turn.Metadata = map[string]string{}
			}
			turn.Metadata[AgentName+".turn_number"] = strconv.Itoa(turnNumber)
			seenTurnIdx[turn.TurnID] = len(result.Turns)
			result.Turns = append(result.Turns, turn)
		}
	}
	if err := scanner.Err(); err != nil {
		return result, fmt.Errorf("scan hermes transcript %s: %w", path, err)
	}
	return result, nil
}

func snapshotToIRTurn(snap turnSnapshot, lineNo int) ir.Turn {
	start := epochSecToTime(snap.StartedAt)
	end := epochSecToTime(snap.EndedAt)

	turnID := strings.TrimSpace(snap.TurnID)
	if turnID == "" {
		turnID = fmt.Sprintf("line-%d", lineNo)
	}

	agentVer := strings.TrimSpace(snap.AgentVersion)
	if strings.EqualFold(agentVer, "unknown") {
		agentVer = ""
	}
	turn := ir.Turn{
		AgentName:       AgentName,
		AgentVersion:    agentVer,
		SessionID:       strings.TrimSpace(snap.SessionID),
		TurnID:          turnID,
		Name:            AgentName + ".turn",
		CWD:             strings.TrimSpace(snap.CWD),
		StartTime:       start,
		EndTime:         end,
		UserInput:       strings.TrimSpace(snap.UserInput),
		FinalOutput:     strings.TrimSpace(snap.FinalOutput),
		SystemPrompt:    strings.TrimSpace(snap.SystemPrompt),
		ReasoningEffort: strings.TrimSpace(snap.ReasoningEffort),
		Aborted:         snap.Aborted,
		StatusMessage:   strings.TrimSpace(snap.StatusMessage),
		ToolDefinitions: dedupeToolDefs(snap.ToolDefinitions),
		LastSourceLine:  lineNo,
	}

	if plat := strings.TrimSpace(snap.Platform); plat != "" {
		turn.Metadata = map[string]string{"platform": plat}
	}

	// Sort LLM calls chronologically by api_call_count / started_at.
	llmSnaps := append([]llmCallSnapshot(nil), snap.LLMCalls...)
	sort.SliceStable(llmSnaps, func(i, j int) bool {
		if llmSnaps[i].APICallCount != llmSnaps[j].APICallCount && llmSnaps[i].APICallCount > 0 && llmSnaps[j].APICallCount > 0 {
			return llmSnaps[i].APICallCount < llmSnaps[j].APICallCount
		}
		return llmSnaps[i].StartedAt < llmSnaps[j].StartedAt
	})

	for idx, lc := range llmSnaps {
		callStart := epochSecToTime(lc.StartedAt)
		callEnd := epochSecToTime(lc.EndedAt)
		if turn.StartTime.IsZero() && !callStart.IsZero() {
			turn.StartTime = callStart
		}
		if !callEnd.IsZero() && callEnd.After(turn.EndTime) {
			turn.EndTime = callEnd
		}

		// CanonicalUsage: prompt_tokens is inclusive (input_tokens + cache_read + cache_write).
		inTokens := lc.Usage.PromptTokens
		if inTokens == 0 && (lc.Usage.InputTokens > 0 || lc.Usage.CacheReadTokens > 0 || lc.Usage.CacheWriteTokens > 0) {
			inTokens = lc.Usage.InputTokens + lc.Usage.CacheReadTokens + lc.Usage.CacheWriteTokens
		}
		outTokens := lc.Usage.OutputTokens
		totalTokens := lc.Usage.TotalTokens
		if totalTokens == 0 && (inTokens > 0 || outTokens > 0) {
			totalTokens = inTokens + outTokens
		}

		id := strings.TrimSpace(lc.ID)
		if id == "" {
			id = fmt.Sprintf("llm-%d", idx+1)
		}
		callMeta := map[string]string{}
		if lc.APIMode != "" {
			callMeta["api_mode"] = lc.APIMode
		}
		if lc.UpstreamProvider != "" {
			callMeta["upstream_provider"] = lc.UpstreamProvider
		}
		if lc.Error != "" {
			callMeta["error"] = lc.Error
		}
		if len(callMeta) == 0 {
			callMeta = nil
		}

		turn.LLMCalls = append(turn.LLMCalls, ir.LLMCall{
			ID:              id,
			Provider:        strings.TrimSpace(lc.Provider),
			Model:           strings.TrimSpace(lc.Model),
			ResponseModel:   strings.TrimSpace(lc.ResponseModel),
			StartTime:       callStart,
			EndTime:         callEnd,
			Input:           lc.Input,
			Output:          lc.Output,
			ToolDefinitions: dedupeToolDefs(lc.ToolDefinitions),
			Usage: ir.TokenUsage{
				Input:      inTokens,
				Output:     outTokens,
				Total:      totalTokens,
				CacheRead:  lc.Usage.CacheReadTokens,
				CacheWrite: lc.Usage.CacheWriteTokens,
				Reasoning:  lc.Usage.ReasoningTokens,
			},
			FinishReason: strings.TrimSpace(lc.FinishReason),
			Reasoning:    strings.TrimSpace(lc.Reasoning),
			Metadata:     callMeta,
		})
	}

	if turn.FinalOutput == "" && len(turn.LLMCalls) > 0 {
		last := turn.LLMCalls[len(turn.LLMCalls)-1]
		for _, m := range last.Output {
			if m.Role == "assistant" && strings.TrimSpace(m.Content) != "" {
				turn.FinalOutput = strings.TrimSpace(m.Content)
			}
		}
	}

	for _, tc := range snap.ToolCalls {
		tcStart := epochSecToTime(tc.StartedAt)
		tcEnd := epochSecToTime(tc.EndedAt)
		skillName := detectSkillName(tc.Name, tc.Arguments)
		turn.ToolCalls = append(turn.ToolCalls, ir.ToolCall{
			CallID:       strings.TrimSpace(tc.CallID),
			Name:         strings.TrimSpace(tc.Name),
			SkillName:    skillName,
			Arguments:    tc.Arguments,
			Result:       tc.Result,
			IsError:      tc.IsError,
			ErrorMessage: strings.TrimSpace(tc.ErrorMessage),
			StartTime:    tcStart,
			EndTime:      tcEnd,
		})
	}

	return turn
}

func detectSkillName(toolName, argsJSON string) string {
	switch strings.TrimSpace(toolName) {
	case "skill_view", "skill_manage":
		var m map[string]any
		if err := json.Unmarshal([]byte(argsJSON), &m); err == nil {
			for _, key := range []string{"name", "skill_name", "skill"} {
				if s, ok := m[key].(string); ok && strings.TrimSpace(s) != "" {
					return strings.TrimSpace(s)
				}
			}
		}
	}
	return ""
}

func dedupeToolDefs(defs []ir.ToolDefinition) []ir.ToolDefinition {
	if len(defs) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(defs))
	out := make([]ir.ToolDefinition, 0, len(defs))
	for _, d := range defs {
		name := strings.TrimSpace(d.Name)
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		d.Name = name
		out = append(out, d)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func epochSecToTime(sec float64) time.Time {
	if sec <= 0 {
		return time.Time{}
	}
	whole := int64(sec)
	nsec := int64((sec - float64(whole)) * 1e9)
	return time.Unix(whole, nsec).UTC()
}
