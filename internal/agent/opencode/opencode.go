package opencode

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
	"github.com/traceslice/traceslice-agent-tracing/internal/config"
	"github.com/traceslice/traceslice-agent-tracing/internal/ir"
)

const (
	AgentName            = "opencode"
	EnvOpenCodeConfigDir = "OPENCODE_CONFIG_DIR"
	bridgeFilename       = "traceslice-tracing.ts"
	processLockFilename  = "opencode.lock"

	maxSystemPromptBytes = 128 * 1024
	maxToolDefsBytes     = 192 * 1024
	maxContextTotalBytes = 256 * 1024
)

var unsafeFilenameRe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// Adapter implements agent.ContextualTranscriptAdapter and agent.ProcessLockProvider for OpenCode.
// It installs a thin TypeScript plugin in ~/.config/opencode/plugins/traceslice-tracing.ts
// (or <project>/.opencode/plugins/traceslice-tracing.ts) that listens for session completion events,
// fetches session messages via OpenCode v2 `session.message.list` (with legacy fallback) and
// optional context metadata via `experimental.session.contextUsage`, and pipes a JSON snapshot
// to `traceslice-agent-tracing hook opencode` — keeping the Go collector zero-CGO and SQLite-free.
type Adapter struct {
	// HomeDir overrides os.UserHomeDir() in tests (ignored if ConfigDir or OPENCODE_CONFIG_DIR is set).
	HomeDir string
	// ConfigDir overrides $OPENCODE_CONFIG_DIR directly in tests.
	ConfigDir string
	// SnapshotDir overrides ~/.traceslice/state/opencode-snapshots in tests.
	SnapshotDir string
}

// New returns an OpenCode adapter.
func New() *Adapter {
	return &Adapter{}
}

func (a *Adapter) Name() string            { return AgentName }
func (a *Adapter) Mode() agent.Mode        { return agent.ModeHookTranscript }
func (a *Adapter) ProcessLockName() string { return processLockFilename }

func (a *Adapter) configDir(opts agent.InstallOptions) (string, error) {
	if opts.Scope == "project" && opts.ProjectDir != "" {
		return filepath.Join(opts.ProjectDir, ".opencode"), nil
	}
	if a.ConfigDir != "" {
		return a.ConfigDir, nil
	}
	if env := strings.TrimSpace(os.Getenv(EnvOpenCodeConfigDir)); env != "" {
		return env, nil
	}
	if a.HomeDir != "" {
		return filepath.Join(a.HomeDir, ".config", "opencode"), nil
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(xdg, "opencode"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home dir: %w", err)
	}
	return filepath.Join(home, ".config", "opencode"), nil
}

func (a *Adapter) pluginPath(opts agent.InstallOptions) (string, error) {
	dir, err := a.configDir(opts)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "plugins", bridgeFilename), nil
}

func (a *Adapter) snapshotDir() (string, error) {
	if a.SnapshotDir != "" {
		return a.SnapshotDir, nil
	}
	stateDir, err := config.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(stateDir, "opencode-snapshots"), nil
}

func renderBridgePlugin(binaryPath string) string {
	return fmt.Sprintf(`%s
// Managed by traceslice-agent-tracing. Re-run `+"`traceslice-agent-tracing connect opencode`"+` to update.
import { spawn } from "node:child_process";
import * as path from "node:path";

const TRACESLICE_BIN = %s;

const MESSAGE_PAGE_LIMIT = 100;
const MAX_MESSAGE_PAGES = 100;
const CONTEXT_USAGE_TIMEOUT_MS = 2500;
const MAX_SYSTEM_PROMPT_BYTES = 128 * 1024;
const MAX_TOOL_DEFS_BYTES = 192 * 1024;
const MAX_CONTEXT_BYTES = 256 * 1024;

const COMPLETION_EVENTS = new Set([
  "session.idle",
  "session.execution.succeeded",
  "session.execution.failed",
  "session.execution.interrupted",
]);

function extractSessionID(event: any): string {
  return (
    event?.data?.sessionID ??
    event?.data?.sessionId ??
    event?.sessionID ??
    event?.sessionId ??
    event?.properties?.sessionID ??
    event?.properties?.sessionId ??
    ""
  );
}

function isCompletionEvent(event: any): boolean {
  if (!event || typeof event.type !== "string") return false;
  if (COMPLETION_EVENTS.has(event.type)) return true;
  if (event.type === "session.status") {
    const st =
      event?.data?.status?.type ??
      event?.properties?.status?.type ??
      event?.status?.type ??
      "";
    return st === "idle";
  }
  return false;
}

function normalizeDir(dir: string): string {
  const trimmed = typeof dir === "string" ? dir.trim() : "";
  if (!trimmed) return "";
  let resolved = path.resolve(trimmed);
  if (resolved.length > 1) {
    resolved = resolved.replace(/[\\/]+$/, "");
  }
  return process.platform === "win32" ? resolved.toLowerCase() : resolved;
}

function extractEventDirectory(raw: any, event: any): string {
  const candidates = [
    raw?.directory,
    raw?.location?.directory,
    event?.directory,
    event?.data?.directory,
    event?.data?.location?.directory,
    event?.properties?.directory,
    event?.location?.directory,
  ];
  for (const c of candidates) {
    if (typeof c === "string" && c.trim() !== "") return c.trim();
  }
  return "";
}

function matchesPluginDirectory(pluginDir: string, eventDir: string): boolean {
  const p = normalizeDir(pluginDir);
  const e = normalizeDir(eventDir);
  if (!p || !e) return true;
  return p === e;
}

function resolveAPI(client: any): any {
  return client?.api ?? client;
}

function unwrapMessagePage(res: any): { items: any[]; nextCursor: string } {
  const body =
    res?.data &&
    typeof res.data === "object" &&
    !Array.isArray(res.data) &&
    (Array.isArray(res.data.data) ||
      Array.isArray(res.data.items) ||
      Array.isArray(res.data.messages))
      ? res.data
      : res;
  if (Array.isArray(body)) {
    return { items: body, nextCursor: "" };
  }
  const items = Array.isArray(body?.data)
    ? body.data
    : Array.isArray(body?.items)
      ? body.items
      : Array.isArray(body?.messages)
        ? body.messages
        : [];
  const next =
    body?.cursor?.next ??
    body?.nextCursor ??
    body?.next_cursor ??
    "";
  return {
    items,
    nextCursor: typeof next === "string" ? next : "",
  };
}

async function callMessageListPage(listFn: any, sessionID: string, cursor: string): Promise<any> {
  const flatParams = cursor
    ? { sessionID, cursor, limit: MESSAGE_PAGE_LIMIT }
    : { sessionID, order: "asc", limit: MESSAGE_PAGE_LIMIT };
  try {
    return await listFn(flatParams);
  } catch {
    const queryParams = cursor
      ? { cursor, limit: MESSAGE_PAGE_LIMIT }
      : { order: "asc", limit: MESSAGE_PAGE_LIMIT };
    return await listFn({ path: { sessionID }, query: queryParams });
  }
}

async function fetchSessionMessages(
  client: any,
  sessionID: string,
): Promise<{ messages: any[]; apiMode: string; pagesFetched: number; error: string }> {
  const api = resolveAPI(client);
  const listFn = api?.session?.message?.list;
  if (typeof listFn === "function") {
    try {
      const boundList = listFn.bind(api.session.message);
      const all: any[] = [];
      const seenCursors = new Set<string>();
      let cursor = "";
      let pages = 0;
      while (pages < MAX_MESSAGE_PAGES) {
        const res = await callMessageListPage(boundList, sessionID, cursor);
        pages++;
        const { items, nextCursor } = unwrapMessagePage(res);
        if (items.length > 0) {
          all.push(...items);
        }
        if (!nextCursor || seenCursors.has(nextCursor) || items.length === 0) {
          break;
        }
        seenCursors.add(nextCursor);
        cursor = nextCursor;
      }
      return { messages: all, apiMode: "v2", pagesFetched: pages, error: "" };
    } catch (err: any) {
      const v2Err = err instanceof Error ? err.message : String(err ?? "unknown error");
      // Fall through to session.context or legacy v1 API if available
      if (typeof api?.session?.context !== "function" && typeof api?.session?.messages !== "function") {
        return { messages: [], apiMode: "v2", pagesFetched: 0, error: v2Err };
      }
    }
  }

  if (typeof api?.session?.context === "function") {
    const boundContext = api.session.context.bind(api.session);
    try {
      const res = await boundContext({ sessionID });
      const { items } = unwrapMessagePage(res);
      if (items.length > 0) {
        return { messages: items, apiMode: "v2-context", pagesFetched: 1, error: "" };
      }
    } catch {
      // Fallback to path-wrapped parameter shape
    }
    try {
      const res = await boundContext({ path: { sessionID } });
      const { items } = unwrapMessagePage(res);
      if (items.length > 0) {
        return { messages: items, apiMode: "v2-context", pagesFetched: 1, error: "" };
      }
    } catch (err: any) {
      const ctxErr = err instanceof Error ? err.message : String(err ?? "unknown error");
      if (typeof api?.session?.messages !== "function") {
        return { messages: [], apiMode: "v2-context", pagesFetched: 0, error: ctxErr };
      }
    }
  }

  if (typeof api?.session?.messages === "function") {
    try {
      const res = await api.session.messages({ sessionID });
      const data = res?.data ?? res;
      if (Array.isArray(data)) {
        return { messages: data, apiMode: "v1", pagesFetched: 1, error: "" };
      }
    } catch {
      // Fallback to SDK v1 parameter shape
    }
    try {
      const res = await api.session.messages({ path: { id: sessionID } });
      const data = res?.data ?? res;
      if (Array.isArray(data)) {
        return { messages: data, apiMode: "v1", pagesFetched: 1, error: "" };
      }
    } catch (err: any) {
      return {
        messages: [],
        apiMode: "v1",
        pagesFetched: 0,
        error: err instanceof Error ? err.message : String(err ?? "unknown error"),
      };
    }
  }
  return { messages: [], apiMode: "none", pagesFetched: 0, error: "no message list api" };
}

function collectSystemPrompt(raw: any): string {
  const parts: string[] = [];
  const pushText = (v: any) => {
    if (typeof v === "string" && v.trim() !== "") {
      parts.push(v.trim());
    } else if (v && typeof v === "object") {
      const text = v.text ?? v.content ?? "";
      if (typeof text === "string" && text.trim() !== "") {
        parts.push(text.trim());
      }
    }
  };
  const walk = (src: any) => {
    if (!src) return;
    if (Array.isArray(src)) {
      for (const item of src) pushText(item);
    } else {
      pushText(src);
    }
  };

  walk(raw?.prompt?.system);
  if (parts.length === 0) {
    walk(raw?.system ?? raw?.systemPrompt ?? raw?.system_prompt);
  }
  if (parts.length === 0 && Array.isArray(raw?.buckets)) {
    for (const b of raw.buckets) {
      if (typeof b?.name === "string" && b.name.toLowerCase() === "system" && Array.isArray(b.items)) {
        for (const item of b.items) pushText(item);
      }
    }
  }
  return parts.join("\n\n");
}

function parseToolEntry(entry: any): { name: string; description?: string; parameters?: any } | null {
  if (!entry) return null;
  let obj = entry;
  if (typeof entry === "string") {
    try {
      obj = JSON.parse(entry);
    } catch {
      return null;
    }
  }
  if (!obj || typeof obj !== "object") return null;

  let parsedText: any = null;
  if (typeof obj.text === "string" && obj.text.trim().startsWith("{")) {
    try {
      parsedText = JSON.parse(obj.text);
    } catch {
      parsedText = null;
    }
  }

  const src = parsedText && typeof parsedText === "object" ? { ...obj, ...parsedText } : obj;
  const fn = src.function && typeof src.function === "object" ? src.function : null;
  const name = String(src.name ?? src.tool ?? fn?.name ?? src.id ?? "").trim();
  if (!name) return null;
  const description = typeof (src.description ?? fn?.description) === "string"
    ? (src.description ?? fn?.description)
    : "";
  const parameters =
    src.parameters ??
    src.inputSchema ??
    src.input_schema ??
    src.schema ??
    fn?.parameters;

  const def: { name: string; description?: string; parameters?: any } = { name };
  if (description) def.description = description;
  if (parameters !== undefined) def.parameters = parameters;
  return def;
}

function collectToolDefinitions(raw: any): Array<{ name: string; description?: string; parameters?: any }> {
  let list: any[] = [];
  if (Array.isArray(raw?.prompt?.tools)) {
    list = raw.prompt.tools;
  } else if (Array.isArray(raw?.tools)) {
    list = raw.tools;
  } else if (raw?.tools && typeof raw.tools === "object" && !Array.isArray(raw.tools)) {
    list = Object.entries(raw.tools).map(([name, def]: [string, any]) =>
      def && typeof def === "object"
        ? {
            name,
            description: def.description,
            parameters: def.input ?? def.inputSchema ?? def.input_schema ?? def.parameters ?? def.schema,
          }
        : { name },
    );
  } else if (Array.isArray(raw?.toolDefinitions)) {
    list = raw.toolDefinitions;
  } else if (Array.isArray(raw?.tool_definitions)) {
    list = raw.tool_definitions;
  } else if (Array.isArray(raw?.buckets)) {
    for (const b of raw.buckets) {
      if (typeof b?.name === "string" && b.name.toLowerCase() === "tools" && Array.isArray(b.items)) {
        list = b.items;
        break;
      }
    }
  }
  const seen = new Set<string>();
  const out: Array<{ name: string; description?: string; parameters?: any }> = [];
  for (const item of list) {
    const def = parseToolEntry(item);
    if (!def || seen.has(def.name)) continue;
    seen.add(def.name);
    out.push(def);
  }
  return out;
}

function extractContextMetadata(raw: any): {
  systemPrompt: string;
  toolDefinitions: Array<{ name: string; description?: string; parameters?: any }>;
  status: string;
} {
  const body =
    raw?.data && typeof raw.data === "object" && !Array.isArray(raw.data)
      ? raw.data
      : raw;
  if (!body || typeof body !== "object") {
    return { systemPrompt: "", toolDefinitions: [], status: "incompatible_format" };
  }

  let systemPrompt = collectSystemPrompt(body);
  let toolDefinitions = collectToolDefinitions(body);
  let status = "ok";

  const sysBytes = systemPrompt ? Buffer.byteLength(systemPrompt, "utf8") : 0;
  if (sysBytes > MAX_SYSTEM_PROMPT_BYTES) {
    systemPrompt = "";
    status = "degraded_size_limit";
  }

  let toolsBytes = 0;
  if (toolDefinitions.length > 0) {
    try {
      toolsBytes = Buffer.byteLength(JSON.stringify(toolDefinitions), "utf8");
    } catch {
      toolDefinitions = [];
      status = "serialize_error";
    }
  }
  if (toolsBytes > MAX_TOOL_DEFS_BYTES) {
    toolDefinitions = [];
    status = "degraded_size_limit";
  }

  let totalBytes = systemPrompt ? Buffer.byteLength(systemPrompt, "utf8") : 0;
  if (toolDefinitions.length > 0) {
    totalBytes += toolsBytes;
  }
  if (totalBytes > MAX_CONTEXT_BYTES) {
    systemPrompt = "";
    toolDefinitions = [];
    status = "degraded_size_limit";
  }

  if (status === "ok" && !systemPrompt && toolDefinitions.length === 0) {
    status = "incompatible_format";
  }
  return { systemPrompt, toolDefinitions, status };
}

async function fetchContextUsage(client: any, sessionID: string): Promise<{
  systemPrompt: string;
  toolDefinitions: Array<{ name: string; description?: string; parameters?: any }>;
  status: string;
  error: string;
}> {
  const api = resolveAPI(client);
  const fn = api?.experimental?.session?.contextUsage;
  if (typeof fn !== "function") {
    return { systemPrompt: "", toolDefinitions: [], status: "unavailable", error: "" };
  }

  const boundFn = fn.bind(api.experimental.session);
  const ac = new AbortController();
  let timer: ReturnType<typeof setTimeout> | undefined;
  let timedOut = false;

  const invoke = async () => {
    try {
      return await boundFn({ sessionID, includeText: true, signal: ac.signal });
    } catch (err) {
      if (timedOut) throw err;
      return await boundFn({
        path: { sessionID },
        query: { includeText: "true" },
        signal: ac.signal,
      });
    }
  };

  try {
    const res = await Promise.race([
      invoke(),
      new Promise<null>((resolve) => {
        timer = setTimeout(() => {
          timedOut = true;
          ac.abort();
          resolve(null);
        }, CONTEXT_USAGE_TIMEOUT_MS);
      }),
    ]);
    if (timedOut) {
      return { systemPrompt: "", toolDefinitions: [], status: "timeout", error: "contextUsage timed out after 2500ms" };
    }
    const extracted = extractContextMetadata(res);
    return { ...extracted, error: "" };
  } catch (err: any) {
    return {
      systemPrompt: "",
      toolDefinitions: [],
      status: timedOut ? "timeout" : "error",
      error: err instanceof Error ? err.message : String(err ?? "unknown error"),
    };
  } finally {
    if (timer !== undefined) clearTimeout(timer);
  }
}

const MAX_CACHED_CONTEXTS = 50;

type CachedContext = {
  systemPrompt: string;
  toolDefinitions: Array<{ name: string; description?: string; parameters?: any }>;
  status: string;
};

const sharedContextCache = new Map<string, CachedContext>();

function cacheSessionContext(
  cache: Map<string, CachedContext>,
  sessionID: string,
  meta: CachedContext,
): void {
  if (!sessionID) return;
  if (cache.has(sessionID)) {
    cache.delete(sessionID);
  } else if (cache.size >= MAX_CACHED_CONTEXTS) {
    const oldest = cache.keys().next().value;
    if (oldest !== undefined) cache.delete(oldest);
  }
  cache.set(sessionID, meta);
}

async function resolveSessionDirectory(client: any, sessionID: string): Promise<string> {
  const api = resolveAPI(client);
  const getFn = api?.session?.get;
  if (typeof getFn !== "function") return "";
  try {
    const res = await getFn.call(api.session, { sessionID });
    const info = res?.data && typeof res.data === "object" ? res.data : res;
    const candidates = [
      info?.directory,
      info?.location?.directory,
      info?.cwd,
    ];
    for (const c of candidates) {
      if (typeof c === "string" && c.trim() !== "") return c.trim();
    }
  } catch {
    // Fail-open if session.get is unavailable or fails.
  }
  return "";
}

async function exportSession(
  client: any,
  pluginDirectory: string,
  eventDirectory: string,
  event: any,
  contextCache: Map<string, CachedContext>,
): Promise<void> {
  if (!isCompletionEvent(event)) return;
  const sessionID = extractSessionID(event);
  if (!sessionID) return;

  let resolvedDir = eventDirectory;
  if (!resolvedDir) {
    const sessionDir = await resolveSessionDirectory(client, sessionID);
    if (sessionDir && !matchesPluginDirectory(pluginDirectory, sessionDir)) {
      return;
    }
    resolvedDir = sessionDir;
  }

  const msgRes = await fetchSessionMessages(client, sessionID);
  if (!Array.isArray(msgRes.messages) || msgRes.messages.length === 0) return;

  // Try-best context metadata: prefer in-memory hook cache (0ms, no experimental RPC),
  // otherwise fall back to experimental contextUsage with timeout, and never block core export.
  const hookedCtx = contextCache.get(sessionID) ?? sharedContextCache.get(sessionID);
  let ctxMeta: {
    systemPrompt: string;
    toolDefinitions: Array<{ name: string; description?: string; parameters?: any }>;
    status: string;
    error: string;
  };
  if (hookedCtx && (hookedCtx.systemPrompt || hookedCtx.toolDefinitions.length > 0)) {
    ctxMeta = {
      systemPrompt: hookedCtx.systemPrompt,
      toolDefinitions: hookedCtx.toolDefinitions,
      status: hookedCtx.status,
      error: "",
    };
  } else {
    try {
      ctxMeta = await fetchContextUsage(client, sessionID);
    } catch (err: any) {
      ctxMeta = {
        systemPrompt: "",
        toolDefinitions: [],
        status: "error",
        error: err instanceof Error ? err.message : String(err ?? "unknown error"),
      };
    }
    if (hookedCtx && !ctxMeta.systemPrompt && ctxMeta.toolDefinitions.length === 0) {
      ctxMeta = {
        systemPrompt: hookedCtx.systemPrompt,
        toolDefinitions: hookedCtx.toolDefinitions,
        status: hookedCtx.status,
        error: ctxMeta.error,
      };
    }
  }

  const payloadObj: Record<string, any> = {
    session_id: sessionID,
    cwd: resolvedDir || pluginDirectory || process.cwd(),
    hook_event_name: event.type,
    messages: msgRes.messages,
    diagnostics: {
      api_mode: msgRes.apiMode,
      pages_fetched: msgRes.pagesFetched,
      message_fetch_error: msgRes.error || undefined,
      context_usage_status: ctxMeta.status,
      context_usage_error: ctxMeta.error || undefined,
    },
  };
  if (ctxMeta.systemPrompt) {
    payloadObj.system_prompt = ctxMeta.systemPrompt;
  }
  if (ctxMeta.toolDefinitions.length > 0) {
    payloadObj.tool_definitions = ctxMeta.toolDefinitions;
  }

  let payload: string;
  try {
    payload = JSON.stringify(payloadObj);
  } catch (err: any) {
    delete payloadObj.system_prompt;
    delete payloadObj.tool_definitions;
    payloadObj.diagnostics.context_usage_status = "serialize_error";
    payloadObj.diagnostics.context_usage_error = err instanceof Error ? err.message : String(err ?? "serialize error");
    payload = JSON.stringify(payloadObj);
  }
  const child = spawn(TRACESLICE_BIN, ["hook", "opencode"], {
    stdio: ["pipe", "ignore", "ignore"],
    windowsHide: true,
  });
  child.on("error", () => {});
  child.stdin?.on("error", () => {});
  child.stdin?.end(payload);
  child.unref();
}

export default {
  id: "traceslice-tracing",
  async setup(ctx: any) {
    const ac = new AbortController();
    const client = ctx?.client ?? ctx?.api ?? ctx;
    const directory = ctx?.location?.directory ?? ctx?.directory ?? process.cwd();
    const contextCache = new Map<string, CachedContext>();
    let contextHookHandle: any = null;

    const disposeHook = (handle: any) => {
      try {
        if (typeof handle?.dispose === "function") {
          void Promise.resolve(handle.dispose()).catch(() => {});
        } else if (typeof handle === "function") {
          handle();
        }
      } catch {
        // Ignore cleanup errors.
      }
    };

    const sessionHook = resolveAPI(client)?.session?.hook;
    if (typeof sessionHook === "function") {
      // Register try-best in background so slow/unsupported hook APIs never block setup or event subscription.
      void (async () => {
        try {
          const handle = await sessionHook.call(
            resolveAPI(client).session,
            "context",
            (hookCtx: any) => {
              try {
                const sid = hookCtx?.sessionID ?? hookCtx?.sessionId ?? "";
                if (!sid) return;
                const extracted = extractContextMetadata({
                  system: hookCtx?.system,
                  tools: hookCtx?.tools,
                });
                if (extracted.systemPrompt || extracted.toolDefinitions.length > 0 || extracted.status === "degraded_size_limit") {
                  cacheSessionContext(contextCache, sid, extracted);
                  cacheSessionContext(sharedContextCache, sid, extracted);
                }
              } catch {
                // Fail-open: never interrupt OpenCode execution.
              }
            },
          );
          if (ac.signal.aborted) {
            disposeHook(handle);
          } else {
            contextHookHandle = handle;
          }
        } catch {
          // Ignore if session.hook("context") is unsupported.
        }
      })();
    }

    const subscribe = ctx?.event?.subscribe ?? ctx?.client?.event?.subscribe;
    if (typeof subscribe === "function") {
      void (async () => {
        try {
          const stream = await subscribe.call(
            ctx?.event?.subscribe ? ctx.event : ctx.client.event,
            { signal: ac.signal },
          );
          const iterable = stream?.stream ?? stream;
          if (!iterable || typeof iterable[Symbol.asyncIterator] !== "function") return;
          for await (const raw of iterable) {
            try {
              const ev = raw?.payload ?? raw;
              const eventDir = extractEventDirectory(raw, ev);
              if (!matchesPluginDirectory(directory, eventDir)) {
                continue;
              }
              if (!isCompletionEvent(ev)) {
                continue;
              }
              void exportSession(client, directory, eventDir, ev, contextCache).catch(() => {});
            } catch {
              // Fail-open: never interrupt OpenCode execution.
            }
          }
        } catch {
          // Ignore abort / stream errors.
        }
      })();
    }

    return () => {
      ac.abort();
      disposeHook(contextHookHandle);
      contextHookHandle = null;
    };
  },
};
`, agent.ManagedBridgeMarker(AgentName), agent.FormatJSStringLiteral(binaryPath))
}

// Install writes the managed OpenCode TypeScript plugin to ~/.config/opencode/plugins/traceslice-tracing.ts
// (or <project>/.opencode/plugins/traceslice-tracing.ts for project scope).
func (a *Adapter) Install(opts agent.InstallOptions) (agent.InstallResult, error) {
	p, err := a.pluginPath(opts)
	if err != nil {
		return agent.InstallResult{}, err
	}
	if err := agent.WriteManagedBridgeFile(p, renderBridgePlugin(opts.BinaryPath)); err != nil {
		return agent.InstallResult{}, err
	}
	return agent.InstallResult{
		ConfigPath: p,
		Notes: []string{
			"Installed OpenCode tracing plugin at " + p,
			"Restart OpenCode to load the plugin and begin exporting traces.",
		},
	}, nil
}

// Uninstall removes the managed OpenCode tracing plugin.
func (a *Adapter) Uninstall(opts agent.InstallOptions) error {
	p, err := a.pluginPath(opts)
	if err != nil {
		return err
	}
	return agent.RemoveManagedBridgeFile(p, agent.ManagedBridgeMarker(AgentName))
}

// Check verifies whether the managed OpenCode tracing plugin is installed.
func (a *Adapter) Check(opts agent.InstallOptions) agent.CheckResult {
	p, err := a.pluginPath(opts)
	if err != nil {
		return agent.CheckResult{Detail: err.Error()}
	}
	ok, detail := agent.CheckManagedBridgeFile(p, agent.ManagedBridgeMarker(AgentName))
	return agent.CheckResult{
		Installed:  ok,
		ConfigPath: p,
		Detail:     detail,
	}
}

type hookDiagnostics struct {
	APIMode            string `json:"api_mode,omitempty"`
	PagesFetched       int    `json:"pages_fetched,omitempty"`
	MessageFetchError  string `json:"message_fetch_error,omitempty"`
	ContextUsageStatus string `json:"context_usage_status,omitempty"`
	ContextUsageError  string `json:"context_usage_error,omitempty"`
}

type hookPayload struct {
	SessionID       string           `json:"session_id"`
	CWD             string           `json:"cwd"`
	HookEventName   string           `json:"hook_event_name"`
	TranscriptPath  string           `json:"transcript_path"`
	Messages        []sessionMessage `json:"messages"`
	Data            []sessionMessage `json:"data,omitempty"`
	SystemPrompt    json.RawMessage  `json:"system_prompt,omitempty"`
	ToolDefinitions json.RawMessage  `json:"tool_definitions,omitempty"`
	ContextUsage    json.RawMessage  `json:"context_usage,omitempty"`
	Diagnostics     *hookDiagnostics `json:"diagnostics,omitempty"`
}

// ParseHookStdin decodes the OpenCode plugin payload and persists any inline session snapshot
// so the standard collector pipeline (state deduplication, manual sync) works seamlessly.
func (a *Adapter) ParseHookStdin(data []byte) (agent.HookEvent, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return agent.HookEvent{}, nil
	}
	var raw hookPayload
	if err := json.Unmarshal(data, &raw); err != nil {
		return agent.HookEvent{}, fmt.Errorf("parse opencode hook stdin: %w", err)
	}

	msgs := raw.Messages
	if len(msgs) == 0 {
		msgs = raw.Data
	}

	tp := raw.TranscriptPath
	if tp == "" && len(msgs) > 0 {
		snapDir, err := a.snapshotDir()
		if err != nil {
			return agent.HookEvent{}, fmt.Errorf("resolve opencode snapshot dir: %w", err)
		}
		sid := sanitizeSessionID(raw.SessionID)
		snapPath := filepath.Join(snapDir, sid+".json")
		if err := agent.WriteManagedBridgeFile(snapPath, string(data)); err != nil {
			return agent.HookEvent{}, fmt.Errorf("write opencode snapshot: %w", err)
		}
		tp = snapPath
	}

	return agent.HookEvent{
		SessionID:      raw.SessionID,
		TranscriptPath: tp,
		CWD:            raw.CWD,
		EventName:      raw.HookEventName,
	}, nil
}

// ResolveTranscript locates the OpenCode session snapshot JSON file.
func (a *Adapter) ResolveTranscript(ev agent.HookEvent) (string, error) {
	if ev.TranscriptPath != "" {
		if _, err := os.Stat(ev.TranscriptPath); err == nil {
			return ev.TranscriptPath, nil
		}
	}
	snapDir, err := a.snapshotDir()
	if err != nil {
		return "", err
	}
	if ev.SessionID != "" {
		candidate := filepath.Join(snapDir, sanitizeSessionID(ev.SessionID)+".json")
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("opencode session snapshot not found for session %q", ev.SessionID)
}

// ParseTranscript parses an OpenCode session snapshot JSON file into normalized IR turns.
func (a *Adapter) ParseTranscript(path string) ([]ir.Turn, error) {
	res, err := a.ParseTranscriptWithOptions(path, agent.ParseOptions{IncludeUnfinalized: true})
	return res.Turns, err
}

// sessionMessage supports both legacy OpenCode v1 `{ info, parts }` entries
// and OpenCode v2 flat `session.message.list` message objects.
type sessionMessage struct {
	// Legacy v1 fields
	Info  *messageInfo  `json:"info,omitempty"`
	Parts []messagePart `json:"parts,omitempty"`

	// OpenCode v2 flat fields
	ID               string          `json:"id,omitempty"`
	SessionID        string          `json:"sessionID,omitempty"`
	SessionIDAlt     string          `json:"sessionId,omitempty"`
	Role             string          `json:"role,omitempty"`
	Type             string          `json:"type,omitempty"`
	ProviderID       string          `json:"providerID,omitempty"`
	ProviderIDAlt    string          `json:"providerId,omitempty"`
	Provider         json.RawMessage `json:"provider,omitempty"`
	ModelID          string          `json:"modelID,omitempty"`
	ModelIDAlt       string          `json:"modelId,omitempty"`
	Model            json.RawMessage `json:"model,omitempty"`
	Finish           string          `json:"finish,omitempty"`
	FinishReason     string          `json:"finishReason,omitempty"`
	FinishReasonSnk  string          `json:"finish_reason,omitempty"`
	StopReason       string          `json:"stopReason,omitempty"`
	StopReasonSnk    string          `json:"stop_reason,omitempty"`
	Time             *messageTime    `json:"time,omitempty"`
	CreatedAt        json.RawMessage `json:"createdAt,omitempty"`
	CompletedAt      json.RawMessage `json:"completedAt,omitempty"`
	Tokens           *messageTokens  `json:"tokens,omitempty"`
	Usage            *messageTokens  `json:"usage,omitempty"`
	Error            any             `json:"error,omitempty"`
	Content          json.RawMessage `json:"content,omitempty"`
	Text             string          `json:"text,omitempty"`
	CallID           string          `json:"callID,omitempty"`
	ToolCallID       string          `json:"toolCallId,omitempty"`
	ToolCallIDSnk    string          `json:"tool_call_id,omitempty"`
}

type messageInfo struct {
	ID              string          `json:"id,omitempty"`
	SessionID       string          `json:"sessionID,omitempty"`
	SessionIDAlt    string          `json:"sessionId,omitempty"`
	Role            string          `json:"role,omitempty"`
	Type            string          `json:"type,omitempty"`
	ProviderID      string          `json:"providerID,omitempty"`
	ProviderIDAlt   string          `json:"providerId,omitempty"`
	Provider        json.RawMessage `json:"provider,omitempty"`
	ModelID         string          `json:"modelID,omitempty"`
	ModelIDAlt      string          `json:"modelId,omitempty"`
	Model           json.RawMessage `json:"model,omitempty"`
	Finish          string          `json:"finish,omitempty"`
	FinishReason    string          `json:"finishReason,omitempty"`
	FinishReasonSnk string          `json:"finish_reason,omitempty"`
	StopReason      string          `json:"stopReason,omitempty"`
	StopReasonSnk   string          `json:"stop_reason,omitempty"`
	Time            *messageTime    `json:"time,omitempty"`
	CreatedAt       json.RawMessage `json:"createdAt,omitempty"`
	CompletedAt     json.RawMessage `json:"completedAt,omitempty"`
	Tokens          *messageTokens  `json:"tokens,omitempty"`
	Usage           *messageTokens  `json:"usage,omitempty"`
	Error           any             `json:"error,omitempty"`
}

type messageTime struct {
	Created   json.RawMessage `json:"created,omitempty"`
	Completed json.RawMessage `json:"completed,omitempty"`
	Start     json.RawMessage `json:"start,omitempty"`
	End       json.RawMessage `json:"end,omitempty"`
}

type messageTokens struct {
	Input           int64         `json:"input,omitempty"`
	InputTokens     int64         `json:"inputTokens,omitempty"`
	InputTokensSnk  int64         `json:"input_tokens,omitempty"`
	Output          int64         `json:"output,omitempty"`
	OutputTokens    int64         `json:"outputTokens,omitempty"`
	OutputTokensSnk int64         `json:"output_tokens,omitempty"`
	Reasoning       int64         `json:"reasoning,omitempty"`
	ReasoningTok    int64         `json:"reasoningTokens,omitempty"`
	ReasoningTokSnk int64         `json:"reasoning_tokens,omitempty"`
	Total           int64         `json:"total,omitempty"`
	TotalTokens     int64         `json:"totalTokens,omitempty"`
	TotalTokensSnk  int64         `json:"total_tokens,omitempty"`
	CacheRead       int64         `json:"cacheRead,omitempty"`
	CacheReadSnk    int64         `json:"cache_read,omitempty"`
	CacheWrite      int64         `json:"cacheWrite,omitempty"`
	CacheWriteSnk   int64         `json:"cache_write,omitempty"`
	Cache           *messageCache `json:"cache,omitempty"`
}

type messageCache struct {
	Read  int64 `json:"read,omitempty"`
	Write int64 `json:"write,omitempty"`
}

type messagePart struct {
	Type          string          `json:"type,omitempty"`
	Text          string          `json:"text,omitempty"`
	Thinking      string          `json:"thinking,omitempty"`
	Reasoning     string          `json:"reasoning,omitempty"`
	Content       json.RawMessage `json:"content,omitempty"`
	Tool          string          `json:"tool,omitempty"`
	Name          string          `json:"name,omitempty"`
	ToolName      string          `json:"toolName,omitempty"`
	CallID        string          `json:"callID,omitempty"`
	CallIDAlt     string          `json:"callId,omitempty"`
	ToolCallID    string          `json:"toolCallId,omitempty"`
	ToolCallIDSnk string          `json:"tool_call_id,omitempty"`
	ID            string          `json:"id,omitempty"`
	Status        string          `json:"status,omitempty"`
	Input         any             `json:"input,omitempty"`
	Arguments     any             `json:"arguments,omitempty"`
	Args          any             `json:"args,omitempty"`
	Output        any             `json:"output,omitempty"`
	Result        any             `json:"result,omitempty"`
	Error         any             `json:"error,omitempty"`
	IsError       bool            `json:"isError,omitempty"`
	IsErrorSnk    bool            `json:"is_error,omitempty"`
	Time          *toolStateTime  `json:"time,omitempty"`
	DurationMs    float64         `json:"durationMs,omitempty"`
	DurationMsSnk float64         `json:"duration_ms,omitempty"`
	Duration      float64         `json:"duration,omitempty"`
	State         *toolState      `json:"state,omitempty"`
}

type toolState struct {
	Status        string          `json:"status,omitempty"`
	Input         any             `json:"input,omitempty"`
	Output        any             `json:"output,omitempty"`
	Content       json.RawMessage `json:"content,omitempty"`
	Error         any             `json:"error,omitempty"`
	Time          *toolStateTime  `json:"time,omitempty"`
	DurationMs    float64         `json:"durationMs,omitempty"`
	DurationMsSnk float64         `json:"duration_ms,omitempty"`
	Duration      float64         `json:"duration,omitempty"`
}

type toolStateTime struct {
	Start     json.RawMessage `json:"start,omitempty"`
	End       json.RawMessage `json:"end,omitempty"`
	Created   json.RawMessage `json:"created,omitempty"`
	Ran       json.RawMessage `json:"ran,omitempty"`
	Completed json.RawMessage `json:"completed,omitempty"`
}

type normalizedMessage struct {
	ID         string
	SessionID  string
	Role       string
	ProviderID string
	ModelID    string
	Finish     string
	Created    time.Time
	Completed  time.Time
	Tokens     *messageTokens
	Error      any
	Parts      []messagePart
	CallID     string
}

func (m sessionMessage) normalize() normalizedMessage {
	info := messageInfo{
		ID:              m.ID,
		SessionID:       m.SessionID,
		SessionIDAlt:    m.SessionIDAlt,
		Role:            m.Role,
		Type:            m.Type,
		ProviderID:      m.ProviderID,
		ProviderIDAlt:   m.ProviderIDAlt,
		Provider:        m.Provider,
		ModelID:         m.ModelID,
		ModelIDAlt:      m.ModelIDAlt,
		Model:           m.Model,
		Finish:          m.Finish,
		FinishReason:    m.FinishReason,
		FinishReasonSnk: m.FinishReasonSnk,
		StopReason:      m.StopReason,
		StopReasonSnk:   m.StopReasonSnk,
		Time:            m.Time,
		CreatedAt:       m.CreatedAt,
		CompletedAt:     m.CompletedAt,
		Tokens:          m.Tokens,
		Usage:           m.Usage,
		Error:           m.Error,
	}
	if m.Info != nil {
		info.ID = firstNonEmpty(m.Info.ID, info.ID)
		info.SessionID = firstNonEmpty(m.Info.SessionID, m.Info.SessionIDAlt, info.SessionID, info.SessionIDAlt)
		info.Role = firstNonEmpty(m.Info.Role, info.Role)
		info.Type = firstNonEmpty(m.Info.Type, info.Type)
		info.ProviderID = firstNonEmpty(m.Info.ProviderID, m.Info.ProviderIDAlt, info.ProviderID, info.ProviderIDAlt)
		if len(m.Info.Provider) > 0 {
			info.Provider = m.Info.Provider
		}
		info.ModelID = firstNonEmpty(m.Info.ModelID, m.Info.ModelIDAlt, info.ModelID, info.ModelIDAlt)
		if len(m.Info.Model) > 0 {
			info.Model = m.Info.Model
		}
		info.Finish = firstNonEmpty(
			m.Info.Finish, m.Info.FinishReason, m.Info.FinishReasonSnk, m.Info.StopReason, m.Info.StopReasonSnk,
			info.Finish, info.FinishReason, info.FinishReasonSnk, info.StopReason, info.StopReasonSnk,
		)
		if m.Info.Time != nil {
			info.Time = m.Info.Time
		}
		if len(m.Info.CreatedAt) > 0 {
			info.CreatedAt = m.Info.CreatedAt
		}
		if len(m.Info.CompletedAt) > 0 {
			info.CompletedAt = m.Info.CompletedAt
		}
		if m.Info.Tokens != nil {
			info.Tokens = m.Info.Tokens
		}
		if m.Info.Usage != nil {
			info.Usage = m.Info.Usage
		}
		if m.Info.Error != nil {
			info.Error = m.Info.Error
		}
	}

	providerID, modelID := resolveProviderAndModel(
		firstNonEmpty(info.ProviderID, info.ProviderIDAlt),
		info.Provider,
		firstNonEmpty(info.ModelID, info.ModelIDAlt),
		info.Model,
	)

	var created, completed time.Time
	if info.Time != nil {
		created = parseFlexTime(info.Time.Created)
		if created.IsZero() {
			created = parseFlexTime(info.Time.Start)
		}
		completed = parseFlexTime(info.Time.Completed)
		if completed.IsZero() {
			completed = parseFlexTime(info.Time.End)
		}
	}
	if created.IsZero() {
		created = parseFlexTime(info.CreatedAt)
	}
	if completed.IsZero() {
		completed = parseFlexTime(info.CompletedAt)
	}

	tokens := info.Tokens
	if tokens == nil {
		tokens = info.Usage
	}

	role := strings.ToLower(strings.TrimSpace(firstNonEmpty(info.Role, info.Type)))

	parts := m.Parts
	if len(parts) == 0 && len(m.Content) > 0 {
		parts = decodeContentParts(m.Content)
	}
	if len(parts) == 0 && strings.TrimSpace(m.Text) != "" {
		parts = []messagePart{{Type: "text", Text: m.Text}}
	}

	return normalizedMessage{
		ID:         info.ID,
		SessionID:  firstNonEmpty(info.SessionID, info.SessionIDAlt),
		Role:       role,
		ProviderID: providerID,
		ModelID:    modelID,
		Finish: firstNonEmpty(
			info.Finish, info.FinishReason, info.FinishReasonSnk, info.StopReason, info.StopReasonSnk,
		),
		Created:   created,
		Completed: completed,
		Tokens:    tokens,
		Error:     info.Error,
		Parts:     parts,
		CallID:    firstNonEmpty(m.CallID, m.ToolCallID, m.ToolCallIDSnk),
	}
}

func resolveProviderAndModel(providerID string, providerRaw json.RawMessage, modelID string, modelRaw json.RawMessage) (string, string) {
	if providerID == "" && len(providerRaw) > 0 {
		var s string
		if json.Unmarshal(providerRaw, &s) == nil {
			providerID = strings.TrimSpace(s)
		} else {
			var obj struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			}
			if json.Unmarshal(providerRaw, &obj) == nil {
				providerID = firstNonEmpty(obj.ID, obj.Name)
			}
		}
	}
	if modelID == "" && len(modelRaw) > 0 {
		var s string
		if json.Unmarshal(modelRaw, &s) == nil {
			modelID = strings.TrimSpace(s)
		} else {
			var obj struct {
				ID            string `json:"id"`
				ModelID       string `json:"modelID"`
				ProviderID    string `json:"providerID"`
				ProviderIDAlt string `json:"providerId"`
			}
			if json.Unmarshal(modelRaw, &obj) == nil {
				modelID = firstNonEmpty(obj.ID, obj.ModelID)
				if providerID == "" {
					providerID = firstNonEmpty(obj.ProviderID, obj.ProviderIDAlt)
				}
			}
		}
	}
	if providerID == "" && strings.Contains(modelID, "/") {
		parts := strings.SplitN(modelID, "/", 2)
		if parts[0] != "" && parts[1] != "" {
			providerID = parts[0]
			modelID = parts[1]
		}
	}
	return providerID, modelID
}

func decodeContentParts(raw json.RawMessage) []messagePart {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if strings.TrimSpace(s) == "" {
			return nil
		}
		return []messagePart{{Type: "text", Text: s}}
	}
	var parts []messagePart
	if json.Unmarshal(raw, &parts) == nil {
		return parts
	}
	return nil
}

// ParseTranscriptWithOptions parses an OpenCode session snapshot JSON file with hook/sync options.
func (a *Adapter) ParseTranscriptWithOptions(path string, opts agent.ParseOptions) (agent.ParseResult, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return agent.ParseResult{}, fmt.Errorf("read opencode snapshot %s: %w", path, err)
	}

	var (
		sessionID string
		cwd       string
		messages  []sessionMessage
		wrapper   hookPayload
		isArray   bool
	)

	trimmed := strings.TrimSpace(string(data))
	if strings.HasPrefix(trimmed, "[") {
		isArray = true
		if err := json.Unmarshal(data, &messages); err != nil {
			return agent.ParseResult{}, fmt.Errorf("parse opencode messages array: %w", err)
		}
	} else {
		if err := json.Unmarshal(data, &wrapper); err != nil {
			return agent.ParseResult{}, fmt.Errorf("parse opencode snapshot: %w", err)
		}
		sessionID = wrapper.SessionID
		cwd = wrapper.CWD
		messages = wrapper.Messages
		if len(messages) == 0 {
			messages = wrapper.Data
		}
	}

	if !isArray && wrapper.Diagnostics != nil && opts.Logger != nil {
		d := wrapper.Diagnostics
		if d.MessageFetchError != "" {
			opts.Logger.Warn("opencode plugin reported message fetch issue",
				"session_id", sessionID,
				"api_mode", d.APIMode,
				"pages_fetched", d.PagesFetched,
				"err", d.MessageFetchError,
			)
		}
		if d.ContextUsageStatus != "" && d.ContextUsageStatus != "ok" && d.ContextUsageStatus != "unavailable" {
			opts.Logger.Warn("opencode contextUsage degraded",
				"session_id", sessionID,
				"status", d.ContextUsageStatus,
				"err", d.ContextUsageError,
			)
		}
	}

	normalized := make([]normalizedMessage, 0, len(messages))
	for _, rawMsg := range messages {
		nm := rawMsg.normalize()
		if sessionID == "" && nm.SessionID != "" {
			sessionID = nm.SessionID
		}
		normalized = append(normalized, nm)
	}
	if sessionID == "" {
		sessionID = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}

	var sysPrompt string
	var toolDefs []ir.ToolDefinition
	if !isArray {
		sysPrompt, toolDefs = resolveContextMetadata(&wrapper, opts)
	}

	type activeTurn struct {
		turn         ir.Turn
		userMsgID    string
		lastAssistID string
		finalized    bool
		toolIdxByID  map[string]int
	}

	var (
		res     agent.ParseResult
		turns   []*activeTurn
		cur     *activeTurn
		history []ir.Message
		turnIdx int
	)

	applyToolResult := func(callID, output, errMsg string, isErr bool, endTime time.Time, dur time.Duration) {
		if cur == nil {
			return
		}
		if idx, ok := cur.toolIdxByID[callID]; ok && idx >= 0 && idx < len(cur.turn.ToolCalls) {
			tc := &cur.turn.ToolCalls[idx]
			if output != "" {
				tc.Result = output
			}
			if errMsg != "" {
				tc.ErrorMessage = errMsg
				tc.IsError = true
				if tc.Result == "" {
					tc.Result = errMsg
				}
			}
			if isErr {
				tc.IsError = true
			}
			if !endTime.IsZero() {
				tc.EndTime = endTime
			} else if dur > 0 && !tc.StartTime.IsZero() {
				tc.EndTime = tc.StartTime.Add(dur)
			}
			if !tc.EndTime.IsZero() && tc.EndTime.After(cur.turn.EndTime) {
				cur.turn.EndTime = tc.EndTime
			}
		}
		for hi := len(history) - 1; hi >= 0; hi-- {
			if history[hi].Role == "tool" && history[hi].ToolCallID == callID {
				if output != "" {
					history[hi].Content = output
				} else if errMsg != "" && history[hi].Content == "" {
					history[hi].Content = errMsg
				}
				return
			}
		}
		resContent := output
		if resContent == "" {
			resContent = errMsg
		}
		history = append(history, ir.Message{
			Role:       "tool",
			ToolCallID: callID,
			Content:    resContent,
		})
	}

	for i, msg := range normalized {
		created := msg.Created
		completed := msg.Completed

		switch msg.Role {
		case "user":
			if cur != nil {
				cur.finalized = true
			}
			turnIdx++
			userText := extractUserText(msg.Parts)
			uid := msg.ID
			if uid == "" {
				uid = fmt.Sprintf("%s-msg-%d", sessionID, i+1)
			}
			t := &activeTurn{
				turn: ir.Turn{
					AgentName:      AgentName,
					SessionID:      sessionID,
					TurnID:         uid,
					Name:           fmt.Sprintf("%s.turn #%d", AgentName, turnIdx),
					CWD:            cwd,
					StartTime:      created,
					UserInput:      userText,
					LastSourceLine: i + 1,
				},
				userMsgID:   uid,
				toolIdxByID: map[string]int{},
			}
			history = append(history, ir.Message{Role: "user", Content: userText})
			turns = append(turns, t)
			cur = t

		case "tool":
			if cur == nil {
				continue
			}
			cur.turn.LastSourceLine = i + 1
			handled := false
			for _, p := range msg.Parts {
				ptype := strings.ToLower(strings.TrimSpace(p.Type))
				if ptype == "tool-result" || ptype == "tool_result" || ptype == "tool" {
					callID := firstNonEmpty(p.CallID, p.CallIDAlt, p.ToolCallID, p.ToolCallIDSnk, msg.CallID)
					output, errMsg, isErr, _, tEnd, dur := extractToolIO(p, created, completed)
					applyToolResult(callID, output, errMsg, isErr, tEnd, dur)
					handled = true
				}
			}
			if !handled && msg.CallID != "" {
				output := extractUserText(msg.Parts)
				endT := completed
				if endT.IsZero() {
					endT = created
				}
				applyToolResult(msg.CallID, output, "", false, endT, 0)
			}

		case "assistant":
			if cur == nil {
				continue
			}
			cur.turn.LastSourceLine = i + 1
			if msg.ID != "" {
				cur.lastAssistID = msg.ID
			}

			var (
				textParts      []string
				reasoningParts []string
				msgToolCalls   []ir.MessageToolCall
				turnToolCalls  []ir.ToolCall
				hasPendingTool bool
			)

			for _, p := range msg.Parts {
				ptype := strings.ToLower(strings.TrimSpace(p.Type))
				switch ptype {
				case "text", "output_text":
					txt := extractPartText(p)
					if strings.TrimSpace(txt) != "" {
						textParts = append(textParts, txt)
					}
				case "reasoning", "thinking":
					rtxt := extractReasoningText(p)
					if strings.TrimSpace(rtxt) != "" {
						reasoningParts = append(reasoningParts, rtxt)
					}
				case "tool", "tool-call", "tool_call", "tool_use":
					callID := firstNonEmpty(p.CallID, p.CallIDAlt, p.ToolCallID, p.ToolCallIDSnk, p.ID)
					toolName := firstNonEmpty(p.Tool, p.Name, p.ToolName)
					args := extractToolInput(p)
					output, errMsg, isErr, tStart, tEnd, dur := extractToolIO(p, created, completed)

					status := strings.ToLower(strings.TrimSpace(p.Status))
					if p.State != nil && strings.TrimSpace(p.State.Status) != "" {
						status = strings.ToLower(strings.TrimSpace(p.State.Status))
					}
					if status == "pending" || status == "running" {
						hasPendingTool = true
					}
					if tStart.IsZero() {
						tStart = created
					}
					if tEnd.IsZero() {
						if dur > 0 && !tStart.IsZero() {
							tEnd = tStart.Add(dur)
						} else if !completed.IsZero() && !completed.Before(tStart) {
							tEnd = completed
						} else {
							tEnd = tStart
						}
					}

					msgToolCalls = append(msgToolCalls, ir.MessageToolCall{
						ID:        callID,
						Name:      toolName,
						Arguments: args,
					})
					turnToolCalls = append(turnToolCalls, ir.ToolCall{
						CallID:       callID,
						Name:         toolName,
						Arguments:    args,
						Result:       output,
						IsError:      isErr,
						ErrorMessage: errMsg,
						StartTime:    tStart,
						EndTime:      tEnd,
					})
				case "tool-result", "tool_result":
					callID := firstNonEmpty(p.CallID, p.CallIDAlt, p.ToolCallID, p.ToolCallIDSnk, p.ID)
					output, errMsg, isErr, _, tEnd, dur := extractToolIO(p, created, completed)
					// Check in-flight tool calls in this same message first.
					matched := false
					for ti := range turnToolCalls {
						if turnToolCalls[ti].CallID == callID && callID != "" {
							if output != "" {
								turnToolCalls[ti].Result = output
							}
							if errMsg != "" {
								turnToolCalls[ti].ErrorMessage = errMsg
								turnToolCalls[ti].IsError = true
								if turnToolCalls[ti].Result == "" {
									turnToolCalls[ti].Result = errMsg
								}
							}
							if isErr {
								turnToolCalls[ti].IsError = true
							}
							if !tEnd.IsZero() {
								turnToolCalls[ti].EndTime = tEnd
							} else if dur > 0 && !turnToolCalls[ti].StartTime.IsZero() {
								turnToolCalls[ti].EndTime = turnToolCalls[ti].StartTime.Add(dur)
							}
							matched = true
							break
						}
					}
					if !matched {
						applyToolResult(callID, output, errMsg, isErr, tEnd, dur)
					}
				}
			}

			text := strings.TrimSpace(strings.Join(textParts, "\n"))
			reasoning := strings.TrimSpace(strings.Join(reasoningParts, "\n"))
			endTime := completed
			if endTime.IsZero() {
				endTime = created
			}
			for _, tc := range turnToolCalls {
				if tc.EndTime.After(endTime) {
					endTime = tc.EndTime
				}
			}

			outMsg := ir.Message{
				Role:      "assistant",
				Content:   text,
				Reasoning: reasoning,
				ToolCalls: msgToolCalls,
			}
			llmEnd := completed
			if llmEnd.IsZero() {
				llmEnd = created
			}
			llm := ir.LLMCall{
				ID:           firstNonEmpty(msg.ID, fmt.Sprintf("%s-llm-%d", cur.userMsgID, len(cur.turn.LLMCalls)+1)),
				Provider:     msg.ProviderID,
				Model:        msg.ModelID,
				StartTime:    created,
				EndTime:      llmEnd,
				Input:        append([]ir.Message(nil), history...),
				Output:       []ir.Message{outMsg},
				Usage:        normalizeOpenCodeUsage(msg.Tokens),
				FinishReason: normalizeOpenCodeFinish(msg.Finish, len(msgToolCalls) > 0),
				Reasoning:    reasoning,
			}
			cur.turn.LLMCalls = append(cur.turn.LLMCalls, llm)
			baseToolIdx := len(cur.turn.ToolCalls)
			cur.turn.ToolCalls = append(cur.turn.ToolCalls, turnToolCalls...)
			for ti, tc := range turnToolCalls {
				if tc.CallID != "" {
					cur.toolIdxByID[tc.CallID] = baseToolIdx + ti
				}
			}

			history = append(history, outMsg)
			for _, tc := range turnToolCalls {
				history = append(history, ir.Message{
					Role:       "tool",
					ToolCallID: tc.CallID,
					Content:    tc.Result,
				})
			}

			if text != "" {
				cur.turn.FinalOutput = text
			}
			if !endTime.IsZero() && endTime.After(cur.turn.EndTime) {
				cur.turn.EndTime = endTime
			}
			if msg.Error != nil {
				cur.turn.Aborted = true
				cur.turn.StatusMessage = stringifyValue(msg.Error)
			}
			if !hasPendingTool && (!completed.IsZero() || msg.Finish != "") {
				cur.finalized = true
			}
		}
	}

	// Attach SystemPrompt and ToolDefinitions ONLY to the latest turn.
	if len(turns) > 0 && (sysPrompt != "" || len(toolDefs) > 0) {
		latest := turns[len(turns)-1]
		if sysPrompt != "" {
			latest.turn.SystemPrompt = sysPrompt
		}
		if len(toolDefs) > 0 {
			latest.turn.ToolDefinitions = toolDefs
		}
	}

	for _, t := range turns {
		if t.lastAssistID != "" {
			t.turn.TurnID = t.userMsgID + ":" + t.lastAssistID
		}
		if t.turn.EndTime.IsZero() {
			t.turn.EndTime = t.turn.StartTime
		}
		if t.turn.StartTime.IsZero() {
			t.turn.StartTime = t.turn.EndTime
		}
		if !t.finalized && !opts.IncludeUnfinalized {
			res.SkippedUnfinalized++
			continue
		}
		res.Turns = append(res.Turns, t.turn)
	}
	return res, nil
}

func resolveContextMetadata(w *hookPayload, opts agent.ParseOptions) (string, []ir.ToolDefinition) {
	var sysPrompt string
	if len(w.SystemPrompt) > 0 && string(bytes.TrimSpace(w.SystemPrompt)) != "null" {
		if err := json.Unmarshal(w.SystemPrompt, &sysPrompt); err != nil {
			if opts.Logger != nil {
				opts.Logger.Warn("opencode system_prompt malformed; degrading gracefully", "err", err)
			}
			sysPrompt = ""
		}
		sysPrompt = strings.TrimSpace(sysPrompt)
	}

	var toolDefs []ir.ToolDefinition
	if len(w.ToolDefinitions) > 0 && string(bytes.TrimSpace(w.ToolDefinitions)) != "null" {
		if err := json.Unmarshal(w.ToolDefinitions, &toolDefs); err != nil {
			if opts.Logger != nil {
				opts.Logger.Warn("opencode tool_definitions malformed; degrading gracefully", "err", err)
			}
			toolDefs = nil
		}
	}

	if sysPrompt == "" && len(toolDefs) == 0 && len(w.ContextUsage) > 0 {
		pSys, pTools, ok := parseRawContextUsage(w.ContextUsage)
		if !ok {
			if opts.Logger != nil {
				opts.Logger.Warn("opencode context_usage incompatible format; degrading gracefully")
			}
			return "", nil
		}
		sysPrompt = pSys
		toolDefs = pTools
	}

	if len(sysPrompt) > maxSystemPromptBytes {
		if opts.Logger != nil {
			opts.Logger.Warn("opencode system_prompt exceeds size limit; degrading gracefully",
				"bytes", len(sysPrompt), "limit", maxSystemPromptBytes)
		}
		sysPrompt = ""
	}
	if len(toolDefs) > 0 {
		if b, err := json.Marshal(toolDefs); err != nil || len(b) > maxToolDefsBytes {
			if opts.Logger != nil {
				opts.Logger.Warn("opencode tool_definitions exceeds size limit; degrading gracefully",
					"bytes", len(b), "limit", maxToolDefsBytes)
			}
			toolDefs = nil
		}
	}
	totalBytes := len(sysPrompt)
	if len(toolDefs) > 0 {
		if b, err := json.Marshal(toolDefs); err == nil {
			totalBytes += len(b)
		}
	}
	if totalBytes > maxContextTotalBytes {
		if opts.Logger != nil {
			opts.Logger.Warn("opencode context metadata exceeds total size limit; degrading gracefully",
				"bytes", totalBytes, "limit", maxContextTotalBytes)
		}
		return "", nil
	}
	return sysPrompt, toolDefs
}

func parseRawContextUsage(raw json.RawMessage) (string, []ir.ToolDefinition, bool) {
	var top map[string]any
	if err := json.Unmarshal(raw, &top); err != nil || top == nil {
		return "", nil, false
	}
	if dataObj, ok := top["data"].(map[string]any); ok {
		top = dataObj
	}

	var sysParts []string
	appendSys := func(v any) {
		switch x := v.(type) {
		case string:
			if s := strings.TrimSpace(x); s != "" {
				sysParts = append(sysParts, s)
			}
		case map[string]any:
			if s, ok := x["text"].(string); ok && strings.TrimSpace(s) != "" {
				sysParts = append(sysParts, strings.TrimSpace(s))
			} else if s, ok := x["content"].(string); ok && strings.TrimSpace(s) != "" {
				sysParts = append(sysParts, strings.TrimSpace(s))
			}
		}
	}
	walkSys := func(v any) {
		if arr, ok := v.([]any); ok {
			for _, item := range arr {
				appendSys(item)
			}
		} else {
			appendSys(v)
		}
	}

	if promptObj, ok := top["prompt"].(map[string]any); ok {
		walkSys(promptObj["system"])
	}
	if len(sysParts) == 0 {
		for _, k := range []string{"system", "systemPrompt", "system_prompt"} {
			if v, ok := top[k]; ok {
				walkSys(v)
				if len(sysParts) > 0 {
					break
				}
			}
		}
	}
	if len(sysParts) == 0 {
		if buckets, ok := top["buckets"].([]any); ok {
			for _, b := range buckets {
				bm, ok := b.(map[string]any)
				if !ok {
					continue
				}
				if name, _ := bm["name"].(string); strings.EqualFold(name, "system") {
					walkSys(bm["items"])
				}
			}
		}
	}

	var rawTools []any
	if promptObj, ok := top["prompt"].(map[string]any); ok {
		if arr, ok := promptObj["tools"].([]any); ok {
			rawTools = arr
		}
	}
	if len(rawTools) == 0 {
		for _, k := range []string{"tools", "toolDefinitions", "tool_definitions"} {
			if arr, ok := top[k].([]any); ok {
				rawTools = arr
				break
			}
		}
	}
	if len(rawTools) == 0 {
		if buckets, ok := top["buckets"].([]any); ok {
			for _, b := range buckets {
				bm, ok := b.(map[string]any)
				if !ok {
					continue
				}
				if name, _ := bm["name"].(string); strings.EqualFold(name, "tools") {
					if arr, ok := bm["items"].([]any); ok {
						rawTools = arr
						break
					}
				}
			}
		}
	}

	seen := map[string]bool{}
	var toolDefs []ir.ToolDefinition
	for _, entry := range rawTools {
		def, ok := parseRawToolDef(entry)
		if !ok || seen[def.Name] {
			continue
		}
		seen[def.Name] = true
		toolDefs = append(toolDefs, def)
	}

	sysPrompt := strings.Join(sysParts, "\n\n")
	if sysPrompt == "" && len(toolDefs) == 0 {
		return "", nil, false
	}
	return sysPrompt, toolDefs, true
}

func parseRawToolDef(entry any) (ir.ToolDefinition, bool) {
	var m map[string]any
	switch x := entry.(type) {
	case string:
		if err := json.Unmarshal([]byte(x), &m); err != nil {
			return ir.ToolDefinition{}, false
		}
	case map[string]any:
		m = x
	default:
		return ir.ToolDefinition{}, false
	}
	if m == nil {
		return ir.ToolDefinition{}, false
	}
	if textStr, ok := m["text"].(string); ok && strings.HasPrefix(strings.TrimSpace(textStr), "{") {
		var nested map[string]any
		if json.Unmarshal([]byte(textStr), &nested) == nil {
			merged := make(map[string]any, len(m)+len(nested))
			for k, v := range m {
				merged[k] = v
			}
			for k, v := range nested {
				merged[k] = v
			}
			m = merged
		}
	}

	fnMap, _ := m["function"].(map[string]any)
	strField := func(mp map[string]any, keys ...string) string {
		if mp == nil {
			return ""
		}
		for _, k := range keys {
			if s, ok := mp[k].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
		return ""
	}
	name := firstNonEmpty(strField(m, "name", "tool"), strField(fnMap, "name"), strField(m, "id"))
	if name == "" {
		return ir.ToolDefinition{}, false
	}
	desc := firstNonEmpty(strField(m, "description"), strField(fnMap, "description"))
	var params any
	for _, k := range []string{"parameters", "inputSchema", "input_schema", "schema"} {
		if v, ok := m[k]; ok && v != nil {
			params = v
			break
		}
	}
	if params == nil && fnMap != nil {
		params = fnMap["parameters"]
	}
	return ir.ToolDefinition{
		Name:        name,
		Description: desc,
		Parameters:  params,
	}, true
}

func extractPartText(p messagePart) string {
	if p.Text != "" {
		return p.Text
	}
	if len(p.Content) > 0 {
		return extractRawContentText(p.Content)
	}
	return ""
}

func extractRawContentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil && len(blocks) > 0 {
		var parts []string
		for _, b := range blocks {
			if b.Text != "" {
				parts = append(parts, b.Text)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	return strings.TrimSpace(string(raw))
}

func extractReasoningText(p messagePart) string {
	if p.Text != "" {
		return p.Text
	}
	if p.Thinking != "" {
		return p.Thinking
	}
	if p.Reasoning != "" {
		return p.Reasoning
	}
	return extractPartText(p)
}

func extractToolInput(p messagePart) string {
	if p.State != nil && p.State.Input != nil {
		return stringifyValue(p.State.Input)
	}
	if p.Input != nil {
		return stringifyValue(p.Input)
	}
	if p.Arguments != nil {
		return stringifyValue(p.Arguments)
	}
	if p.Args != nil {
		return stringifyValue(p.Args)
	}
	return ""
}

func extractToolIO(p messagePart, fallbackStart, fallbackEnd time.Time) (output, errMsg string, isErr bool, tStart, tEnd time.Time, dur time.Duration) {
	tStart = fallbackStart
	tEnd = fallbackEnd

	var status string
	var stateTime *toolStateTime
	var durMs float64

	if p.State != nil {
		status = strings.ToLower(strings.TrimSpace(p.State.Status))
		output = stringifyValue(p.State.Output)
		if output == "" && len(p.State.Content) > 0 {
			output = extractRawContentText(p.State.Content)
		}
		errMsg = stringifyValue(p.State.Error)
		stateTime = p.State.Time
		if stateTime == nil {
			stateTime = p.Time
		}
		durMs = firstPositiveFloat(p.State.DurationMs, p.State.DurationMsSnk, p.State.Duration, p.DurationMs, p.DurationMsSnk, p.Duration)
	} else {
		status = strings.ToLower(strings.TrimSpace(p.Status))
		if p.Output != nil {
			output = stringifyValue(p.Output)
		} else if p.Result != nil {
			output = stringifyValue(p.Result)
		} else if len(p.Content) > 0 {
			output = extractPartText(p)
		}
		if p.Error != nil {
			errMsg = stringifyValue(p.Error)
		}
		stateTime = p.Time
		durMs = firstPositiveFloat(p.DurationMs, p.DurationMsSnk, p.Duration)
	}

	if status == "error" || errMsg != "" || p.IsError || p.IsErrorSnk {
		isErr = true
		if output == "" {
			output = errMsg
		}
	}

	if durMs > 0 {
		dur = time.Duration(durMs * float64(time.Millisecond))
	}

	if stateTime != nil {
		if ts := parseFlexTime(stateTime.Start); !ts.IsZero() {
			tStart = ts
		} else if ts := parseFlexTime(stateTime.Ran); !ts.IsZero() {
			tStart = ts
		} else if ts := parseFlexTime(stateTime.Created); !ts.IsZero() {
			tStart = ts
		}
		if te := parseFlexTime(stateTime.End); !te.IsZero() {
			tEnd = te
		} else if te := parseFlexTime(stateTime.Completed); !te.IsZero() {
			tEnd = te
		} else if dur > 0 && !tStart.IsZero() {
			tEnd = tStart.Add(dur)
		}
	} else if dur > 0 && !tStart.IsZero() {
		tEnd = tStart.Add(dur)
	}

	return output, errMsg, isErr, tStart, tEnd, dur
}

func firstPositiveFloat(vals ...float64) float64 {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

func extractUserText(parts []messagePart) string {
	var out []string
	for _, p := range parts {
		ptype := strings.ToLower(strings.TrimSpace(p.Type))
		if ptype == "" || ptype == "text" || ptype == "input_text" {
			txt := extractPartText(p)
			if strings.TrimSpace(txt) != "" {
				out = append(out, txt)
			}
		}
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func normalizeOpenCodeUsage(t *messageTokens) ir.TokenUsage {
	if t == nil {
		return ir.TokenUsage{}
	}
	rawInput := firstPositiveInt64(t.Input, t.InputTokens, t.InputTokensSnk)
	rawOutput := firstPositiveInt64(t.Output, t.OutputTokens, t.OutputTokensSnk)
	reasoning := firstPositiveInt64(t.Reasoning, t.ReasoningTok, t.ReasoningTokSnk)
	rawTotal := firstPositiveInt64(t.Total, t.TotalTokens, t.TotalTokensSnk)

	cacheRead := firstPositiveInt64(t.CacheRead, t.CacheReadSnk)
	cacheWrite := firstPositiveInt64(t.CacheWrite, t.CacheWriteSnk)
	if t.Cache != nil {
		if t.Cache.Read > 0 {
			cacheRead = t.Cache.Read
		}
		if t.Cache.Write > 0 {
			cacheWrite = t.Cache.Write
		}
	}

	input := rawInput
	// OpenCode reports non-cached input separately from cache.read and cache.write.
	if cacheRead+cacheWrite > 0 {
		if rawTotal == 0 || rawTotal >= rawInput+rawOutput+reasoning+cacheRead+cacheWrite {
			input = rawInput + cacheRead + cacheWrite
		}
	}
	output := rawOutput
	if reasoning > 0 && (rawTotal == 0 || rawTotal >= input+rawOutput+reasoning) {
		output = rawOutput + reasoning
	}
	total := rawTotal
	if total == 0 {
		total = input + output
	}
	return ir.TokenUsage{
		Input:      input,
		Output:     output,
		Total:      total,
		CacheRead:  cacheRead,
		CacheWrite: cacheWrite,
		Reasoning:  reasoning,
	}
}

func firstPositiveInt64(vals ...int64) int64 {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

func normalizeOpenCodeFinish(finish string, hasToolCalls bool) string {
	switch strings.ToLower(strings.TrimSpace(finish)) {
	case "tool-calls", "tool_calls", "tool_use":
		return "tool_calls"
	case "stop", "end_turn":
		return "stop"
	case "length", "max_tokens":
		return "length"
	case "":
		if hasToolCalls {
			return "tool_calls"
		}
		return "stop"
	default:
		return finish
	}
}

func parseFlexTime(raw json.RawMessage) time.Time {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return time.Time{}
	}
	var f float64
	if json.Unmarshal(raw, &f) == nil {
		return parseEpoch(f)
	}
	var str string
	if json.Unmarshal(raw, &str) == nil {
		str = strings.TrimSpace(str)
		if str == "" {
			return time.Time{}
		}
		if t, err := time.Parse(time.RFC3339Nano, str); err == nil {
			return t.UTC()
		}
		if t, err := time.Parse(time.RFC3339, str); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func parseEpoch(v float64) time.Time {
	if v <= 0 {
		return time.Time{}
	}
	if v > 1e12 {
		sec := int64(v) / 1000
		nsec := (int64(v) % 1000) * int64(time.Millisecond)
		return time.Unix(sec, nsec).UTC()
	}
	sec := int64(v)
	nsec := int64((v - float64(sec)) * float64(time.Second))
	return time.Unix(sec, nsec).UTC()
}

func sanitizeSessionID(sid string) string {
	s := strings.TrimSpace(sid)
	if s == "" {
		return "unknown-session"
	}
	s = unsafeFilenameRe.ReplaceAllString(s, "_")
	s = strings.Trim(s, "._-")
	if s == "" {
		return "unknown-session"
	}
	return s
}

func stringifyValue(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
