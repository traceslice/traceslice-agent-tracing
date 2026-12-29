import { randomBytes } from "node:crypto";
import { gzipSync } from "node:zlib";

export const name = "traceslice-dsh-plugin";

const SCOPE_NAME = "github.com/traceslice/traceslice-agent-tracing";
const SCOPE_VERSION = "0.1.0";
const DEFAULT_MAX_ATTR_BYTES = 262144;
const EXPORT_TIMEOUT_MS = 5000;
const FLUSH_TIMEOUT_MS = 3000;

const SECRET_PATTERNS = [
  { re: /\b(Bearer\s+)[A-Za-z0-9._\-]{16,}/gi, repl: "$1[REDACTED]" },
  { re: /\b(sk-[A-Za-z0-9_-]{20,})\b/g, repl: "[REDACTED]" },
  { re: /\b(sk-proj-[A-Za-z0-9_-]{20,})\b/g, repl: "[REDACTED]" },
  { re: /\b(sk-ant-[A-Za-z0-9_-]{20,})\b/g, repl: "[REDACTED]" },
  { re: /\b(gh[pousr]_[A-Za-z0-9]{20,})\b/g, repl: "[REDACTED]" },
  { re: /\b(AKIA[0-9A-Z]{16})\b/g, repl: "[REDACTED]" },
  { re: /\b(ts_(?:write|read)_[A-Za-z0-9_-]{12,})\b/g, repl: "[REDACTED]" },
  {
    re: /((?:api[_-]?key|secret[_-]?key|access[_-]?token|password)\s*[:=]\s*["']?)[^\s"',;]{8,}/gi,
    repl: "$1[REDACTED]",
  },
];

function redactSecrets(text) {
  if (typeof text !== "string" || text.length === 0) return "";
  let out = text;
  for (const { re, repl } of SECRET_PATTERNS) {
    out = out.replace(re, repl);
  }
  return out;
}

function truncateUTF8(text, maxBytes) {
  if (typeof text !== "string") return { value: "", truncated: false };
  const buf = Buffer.from(text, "utf8");
  if (buf.length <= maxBytes) {
    return { value: text, truncated: false };
  }
  let end = maxBytes;
  while (end > 0 && (buf[end] & 0xc0) === 0x80) {
    end--;
  }
  return { value: buf.subarray(0, end).toString("utf8"), truncated: true };
}

function hexId(bytes) {
  return randomBytes(bytes).toString("hex");
}

function msToNanoString(ms) {
  const safe = Number.isFinite(ms) ? Math.max(0, Math.floor(ms)) : Date.now();
  return (BigInt(safe) * 1000000n).toString();
}

function kvStr(key, value) {
  return { key, value: { stringValue: String(value) } };
}

function kvInt(key, value) {
  return { key, value: { intValue: String(Math.trunc(value)) } };
}

function kvBool(key, value) {
  return { key, value: { boolValue: Boolean(value) } };
}

function kvStrArray(key, values) {
  return {
    key,
    value: {
      arrayValue: {
        values: values.map((v) => ({ stringValue: String(v) })),
      },
    },
  };
}

function extractTextFromContent(content) {
  if (typeof content === "string") return content;
  if (!Array.isArray(content)) {
    if (content && typeof content === "object") {
      if (content.type === "reasoning" || content.type === "thinking") return "";
      if (typeof content.text === "string") return content.text;
      if (typeof content.content === "string") return content.content;
    }
    return "";
  }
  const parts = [];
  for (const block of content) {
    if (!block) continue;
    if (typeof block === "string") {
      parts.push(block);
    } else if (block.type === "reasoning" || block.type === "thinking") {
      continue;
    } else if (typeof block.text === "string") {
      parts.push(block.text);
    } else if (block.type === "tool-result" || block.type === "tool_result") {
      const inner = extractTextFromContent(block.content);
      if (inner) parts.push(inner);
    }
  }
  return parts.join("\n").trim();
}

function normalizeMessages(rawMessages, systemText) {
  const out = [];
  if (typeof systemText === "string" && systemText.trim()) {
    out.push({ role: "system", content: redactSecrets(systemText) });
  }
  if (!Array.isArray(rawMessages)) return out;
  for (const msg of rawMessages) {
    if (!msg || typeof msg !== "object") continue;
    const role = typeof msg.role === "string" ? msg.role : "user";
    const entry = { role };

    if (typeof msg.toolCallId === "string" && msg.toolCallId) {
      entry.tool_call_id = msg.toolCallId;
    } else if (typeof msg.tool_call_id === "string" && msg.tool_call_id) {
      entry.tool_call_id = msg.tool_call_id;
    }

    if (Array.isArray(msg.content)) {
      const textParts = [];
      const reasoningParts = [];
      const calls = [];
      for (const block of msg.content) {
        if (!block) continue;
        if (typeof block === "string") {
          textParts.push(block);
        } else if (block.type === "reasoning" || block.type === "thinking") {
          if (typeof block.text === "string" && block.text) reasoningParts.push(block.text);
        } else if (block.type === "tool-call" || block.type === "tool_use") {
          let argsStr = "";
          const rawArgs = block.arguments ?? block.input;
          if (typeof rawArgs === "string") {
            argsStr = rawArgs;
          } else if (rawArgs !== undefined) {
            try {
              argsStr = JSON.stringify(rawArgs);
            } catch {
              argsStr = String(rawArgs);
            }
          }
          calls.push({
            ...(block.id ? { id: String(block.id) } : {}),
            name: String(block.name || "tool"),
            ...(argsStr ? { arguments: redactSecrets(argsStr) } : {}),
          });
        } else if (block.type === "tool-result" || block.type === "tool_result") {
          if (!entry.tool_call_id && (block.toolCallId || block.tool_use_id || block.id)) {
            entry.tool_call_id = String(block.toolCallId || block.tool_use_id || block.id);
          }
          const inner = extractTextFromContent(block.content);
          if (inner) textParts.push(inner);
        } else if (typeof block.text === "string" && block.text) {
          textParts.push(block.text);
        }
      }
      const text = textParts.join("\n").trim();
      if (text) entry.content = redactSecrets(text);
      const reasoning = reasoningParts.join("\n").trim();
      if (reasoning) entry.reasoning = redactSecrets(reasoning);
      if (calls.length > 0) entry.tool_calls = calls;
    } else {
      const text = extractTextFromContent(msg.content);
      if (text) entry.content = redactSecrets(text);
    }

    if (entry.content || entry.reasoning || entry.tool_calls) {
      out.push(entry);
    }
  }
  return out;
}

function normalizeFinishReason(reason) {
  let raw = "";
  if (typeof reason === "string") {
    raw = reason.trim();
  } else if (reason && typeof reason === "object" && typeof reason.kind === "string") {
    raw = reason.kind.trim();
  }
  if (!raw) return "";
  switch (raw) {
    case "tool-calls":
    case "tool_use":
      return "tool_calls";
    case "max-tokens":
    case "max_tokens":
      return "length";
    case "end_turn":
    case "stop_sequence":
      return "stop";
    default:
      return raw;
  }
}

function safeJSONString(val, maxBytes) {
  let raw = "";
  try {
    raw = typeof val === "string" ? val : JSON.stringify(val);
  } catch {
    raw = String(val);
  }
  return truncateUTF8(redactSecrets(raw), maxBytes);
}

function extractToolDefinitions(options) {
  const byName = new Map();
  const addList = (list) => {
    if (!Array.isArray(list)) return;
    for (const t of list) {
      if (!t || typeof t !== "object" || typeof t.name !== "string" || !t.name) continue;
      const def = { name: t.name };
      if (typeof t.description === "string" && t.description) {
        def.description = redactSecrets(t.description);
      }
      if (t.parameters !== undefined) {
        def.parameters = t.parameters;
      }
      byName.set(t.name, def);
    }
  };

  if (Array.isArray(options?.tools) && options.tools.length > 0) {
    addList(options.tools);
  } else if (options?.toolHistory && typeof options.toolHistory === "object") {
    addList(options.toolHistory.tools);
    if (Array.isArray(options.toolHistory.updates)) {
      for (const upd of options.toolHistory.updates) {
        addList(upd?.additions);
      }
    }
  }
  return Array.from(byName.values());
}

function resolveSessionId(obj) {
  if (!obj || typeof obj !== "object") return "";
  if (typeof obj.sessionId === "string" && obj.sessionId) return obj.sessionId;
  if (obj.session && typeof obj.session.id === "string") return obj.session.id;
  if (obj.agent && obj.agent.session && typeof obj.agent.session.id === "string") {
    return obj.agent.session.id;
  }
  if (obj.agent && typeof obj.agent.sessionId === "string") {
    return obj.agent.sessionId;
  }
  return "";
}

export function apply(ctx, rawConfig = {}) {
  const config = rawConfig && typeof rawConfig === "object" ? rawConfig : {};
  const endpoint = typeof config.endpoint === "string" ? config.endpoint.trim() : "";
  if (!endpoint) {
    return;
  }

  const serviceName =
    typeof config.serviceName === "string" && config.serviceName.trim()
      ? config.serviceName.trim()
      : "dsh-desktop";
  const captureContent = config.captureContent !== false;
  const maxAttrBytes =
    Number.isInteger(config.maxAttrBytes) && config.maxAttrBytes > 0
      ? config.maxAttrBytes
      : DEFAULT_MAX_ATTR_BYTES;
  const environment =
    typeof config.environment === "string" ? config.environment.trim() : "";
  const userId = typeof config.userId === "string" ? config.userId.trim() : "";
  const extraTags = Array.isArray(config.tags)
    ? config.tags.filter((t) => typeof t === "string" && t.trim()).map((t) => t.trim())
    : [];

  const headers = {
    "Content-Type": "application/json",
    "Content-Encoding": "gzip",
    "User-Agent": `traceslice-dsh-plugin/${SCOPE_VERSION}`,
  };
  if (config.headers && typeof config.headers === "object") {
    for (const [k, v] of Object.entries(config.headers)) {
      if (typeof v === "string" && v.trim()) {
        headers[k] = v;
      }
    }
  }

  const resourceAttrs = [kvStr("service.name", serviceName)];
  if (environment) {
    resourceAttrs.push(kvStr("deployment.environment.name", environment));
  }

  const inflight = new Set();
  // Active turns keyed by sessionId (or "__default__" fallback).
  const activeTurns = new Map();
  // Fallback per-session 1-based turn counter when event.data.turn is absent.
  const sessionTurnCounters = new Map();
  let lastActiveSessionId = "";

  function mergedTags() {
    const set = new Set(extraTags);
    set.add(`agent:${serviceName}`);
    return Array.from(set);
  }

  function sendSpans(spans) {
    if (!Array.isArray(spans) || spans.length === 0) return Promise.resolve();
    const payload = {
      resourceSpans: [
        {
          resource: { attributes: resourceAttrs },
          scopeSpans: [
            {
              scope: { name: SCOPE_NAME, version: SCOPE_VERSION },
              spans,
            },
          ],
        },
      ],
    };

    const body = gzipSync(Buffer.from(JSON.stringify(payload), "utf8"));
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), EXPORT_TIMEOUT_MS);
    if (typeof timer.unref === "function") timer.unref();

    const promise = fetch(endpoint, {
      method: "POST",
      headers,
      body,
      signal: controller.signal,
    })
      .then((res) => {
        // Drain body to release socket cleanly.
        return res.text().catch(() => {});
      })
      .catch(() => {
        // Telemetry export must never crash or disrupt dsh.
      })
      .finally(() => {
        clearTimeout(timer);
        inflight.delete(promise);
      });

    inflight.add(promise);
    return promise;
  }

  async function flushAll() {
    if (inflight.size === 0) return;
    const pending = Array.from(inflight);
    await Promise.race([
      Promise.allSettled(pending),
      new Promise((resolve) => {
        const t = setTimeout(resolve, FLUSH_TIMEOUT_MS);
        if (typeof t.unref === "function") t.unref();
      }),
    ]);
  }

  function nextTurnNumber(sessionId, explicitTurn) {
    const key = sessionId || "__default__";
    if (Number.isInteger(explicitTurn) && explicitTurn > 0) {
      sessionTurnCounters.set(key, Math.max(sessionTurnCounters.get(key) || 0, explicitTurn));
      return explicitTurn;
    }
    const next = (sessionTurnCounters.get(key) || 0) + 1;
    sessionTurnCounters.set(key, next);
    return next;
  }

  function startTurn(sessionId, startMs, initial = {}) {
    const key = sessionId || "__default__";
    const turnNumber = nextTurnNumber(sessionId, initial.turnNumber);
    const turn = {
      sessionId: sessionId || "",
      turnNumber,
      traceId: hexId(16),
      rootSpanId: hexId(8),
      startMs: Number.isFinite(startMs) ? startMs : Date.now(),
      userInput: initial.userInput || "",
      finalOutput: "",
      systemPrompt: initial.systemPrompt || "",
      cwd: initial.cwd || "",
      aborted: false,
      statusMessage: "",
      spans: [],
    };
    activeTurns.set(key, turn);
    if (sessionId) lastActiveSessionId = sessionId;
    return turn;
  }

  function findActiveTurn(sessionId) {
    if (sessionId && activeTurns.has(sessionId)) {
      return activeTurns.get(sessionId);
    }
    if (lastActiveSessionId && activeTurns.has(lastActiveSessionId)) {
      return activeTurns.get(lastActiveSessionId);
    }
    if (activeTurns.size === 1) {
      return activeTurns.values().next().value;
    }
    return null;
  }

  function finishTurn(sessionId, endMs, opts = {}) {
    const key = sessionId || "__default__";
    const turn = activeTurns.get(key);
    if (!turn) return;
    activeTurns.delete(key);

    const end = Math.max(turn.startMs, Number.isFinite(endMs) ? endMs : Date.now());
    const attrs = [
      kvStr("gen_ai.operation.name", "invoke_agent"),
      kvStr("gen_ai.agent.name", serviceName),
    ];
    if (turn.sessionId) {
      attrs.push(kvStr("gen_ai.conversation.id", turn.sessionId));
    }
    if (userId) {
      attrs.push(kvStr("traceslice.user.id", userId));
    }
    const tags = mergedTags();
    if (tags.length > 0) {
      attrs.push(kvStrArray("traceslice.tags", tags));
    }
    if (turn.cwd) {
      attrs.push(kvStr("traceslice.metadata.cwd", turn.cwd));
    }
    if (captureContent && turn.systemPrompt) {
      const { value, truncated } = truncateUTF8(redactSecrets(turn.systemPrompt), maxAttrBytes);
      attrs.push(kvStr("gen_ai.system_instructions", value));
      if (truncated) attrs.push(kvBool("traceslice.metadata.system_truncated", true));
    }
    if (captureContent && turn.userInput) {
      const { value, truncated } = safeJSONString(
        [{ role: "user", content: redactSecrets(turn.userInput) }],
        maxAttrBytes
      );
      attrs.push(kvStr("gen_ai.input.messages", value));
      if (truncated) attrs.push(kvBool("traceslice.metadata.input_truncated", true));
    }
    if (captureContent && turn.finalOutput) {
      const { value, truncated } = safeJSONString(
        [{ role: "assistant", content: redactSecrets(turn.finalOutput) }],
        maxAttrBytes
      );
      attrs.push(kvStr("gen_ai.output.messages", value));
      if (truncated) attrs.push(kvBool("traceslice.metadata.output_truncated", true));
    }
    const aborted = Boolean(opts.aborted || turn.aborted);
    if (aborted) {
      attrs.push(kvBool("traceslice.metadata.aborted", true));
    }

    const turnNumber =
      Number.isInteger(opts.turnNumber) && opts.turnNumber > 0
        ? opts.turnNumber
        : turn.turnNumber;
    const rootName =
      Number.isInteger(turnNumber) && turnNumber > 0
        ? `${serviceName}.turn #${turnNumber}`
        : `${serviceName}.turn`;

    const rootSpan = {
      traceId: turn.traceId,
      spanId: turn.rootSpanId,
      name: rootName,
      kind: 1, // SPAN_KIND_INTERNAL
      startTimeUnixNano: msToNanoString(turn.startMs),
      endTimeUnixNano: msToNanoString(end),
      attributes: attrs,
      status: {
        code: 1, // STATUS_CODE_OK
        ...(aborted ? { message: opts.statusMessage || turn.statusMessage || "Turn interrupted" } : {}),
      },
    };

    sendSpans([rootSpan, ...turn.spans]);
  }

  // 1. Session event stream: track turn boundaries & user/assistant text.
  ctx.on("session/event", (session, event) => {
    try {
      if (!event || typeof event !== "object") return;
      const sessionId = session && typeof session.id === "string" ? session.id : "";
      const eventTime = typeof event.time === "number" ? event.time : Date.now();
      const type = event.type;
      const data = event.data && typeof event.data === "object" ? event.data : {};

      if (type === "turn/start") {
        // Flush any stale unclosed turn on the same session.
        if (sessionId && activeTurns.has(sessionId)) {
          finishTurn(sessionId, eventTime);
        }
        startTurn(sessionId, eventTime, {
          turnNumber: typeof data.turn === "number" ? data.turn : undefined,
          cwd: session && typeof session.cwd === "string" ? session.cwd : "",
        });
      } else if (type === "user/message") {
        let turn = findActiveTurn(sessionId);
        if (!turn) {
          turn = startTurn(sessionId, eventTime, {
            cwd: session && typeof session.cwd === "string" ? session.cwd : "",
          });
        }
        const text = extractTextFromContent(data.content ?? data.message?.content ?? data.text);
        if (text && !turn.userInput) {
          turn.userInput = text;
        }
      } else if (type === "assistant/message") {
        const turn = findActiveTurn(sessionId);
        if (turn) {
          const text = extractTextFromContent(data.content ?? data.message?.content ?? data.text);
          if (text) {
            turn.finalOutput = text;
          }
        }
      } else if (type === "turn/end") {
        const reasonKind = data.reason && typeof data.reason.kind === "string" ? data.reason.kind : "";
        const aborted = reasonKind === "aborted" || reasonKind === "cancelled" || reasonKind === "interrupted";
        finishTurn(sessionId, eventTime, {
          turnNumber: typeof data.turn === "number" ? data.turn : undefined,
          aborted,
          statusMessage: reasonKind || "",
        });
      }
    } catch {
      // Never disrupt session log emission.
    }
  });

  ctx.on("session/flush", async () => {
    await flushAll();
  });

  ctx.on("session/disposed", (session) => {
    const sessionId = session && typeof session.id === "string" ? session.id : "";
    if (sessionId && activeTurns.has(sessionId)) {
      finishTurn(sessionId, Date.now());
    }
  });

  // 2. LLM streaming waterfall: capture model, usage, messages, latency, finish reason.
  ctx.on("llm/stream", async function* (options, next) {
    const startMs = Date.now();
    const sessionId = resolveSessionId(options);
    const turn = findActiveTurn(sessionId);
    const traceId = turn ? turn.traceId : hexId(16);
    const parentSpanId = turn ? turn.rootSpanId : undefined;
    const spanId = hexId(8);

    let textOut = "";
    let reasoningOut = "";
    const toolCalls = new Map();
    let usage = null;
    let finishReason = "";
    let errMsg = "";
    let failed = false;

    try {
      const stream = next();
      for await (const chunk of stream) {
        if (chunk && typeof chunk === "object") {
          switch (chunk.type) {
            case "text-delta":
              if (typeof chunk.text === "string") textOut += chunk.text;
              break;
            case "reasoning-delta":
              if (typeof chunk.text === "string") reasoningOut += chunk.text;
              break;
            case "tool-call-delta": {
              const key = chunk.id || String(chunk.index ?? 0);
              const existing = toolCalls.get(key) || {
                id: chunk.id || "",
                name: "",
                arguments: "",
              };
              if (chunk.name) existing.name = chunk.name;
              if (typeof chunk.argumentsDelta === "string") {
                existing.arguments += chunk.argumentsDelta;
              }
              toolCalls.set(key, existing);
              break;
            }
            case "usage":
              if (chunk.usage && typeof chunk.usage === "object") {
                usage = chunk.usage;
              }
              break;
            case "finish": {
              const normalized = normalizeFinishReason(chunk.reason);
              if (normalized) {
                finishReason = normalized;
              }
              break;
            }
            default:
              break;
          }
        }
        yield chunk;
      }
    } catch (err) {
      failed = true;
      errMsg = err instanceof Error ? err.message : String(err);
      throw err;
    } finally {
      try {
        const endMs = Math.max(startMs, Date.now());
        const model = typeof options?.model === "string" ? options.model : "";
        const provider = typeof options?.provider === "string" ? options.provider : "";
        const attrs = [kvStr("gen_ai.operation.name", "chat")];

        if (turn?.sessionId || sessionId) {
          attrs.push(kvStr("gen_ai.conversation.id", turn?.sessionId || sessionId));
        }
        if (userId) attrs.push(kvStr("traceslice.user.id", userId));
        if (provider) attrs.push(kvStr("gen_ai.provider.name", provider));
        if (model) {
          attrs.push(kvStr("gen_ai.request.model", model));
          attrs.push(kvStr("gen_ai.response.model", model));
        }
        if (finishReason) {
          attrs.push(kvStrArray("gen_ai.response.finish_reasons", [finishReason]));
        }
        if (typeof options?.reasoningEffort === "string" && options.reasoningEffort) {
          attrs.push(kvStr("gen_ai.request.reasoning_effort", options.reasoningEffort));
        }

        const toolDefs = extractToolDefinitions(options);
        if (toolDefs.length > 0) {
          try {
            const defsJSON = JSON.stringify(toolDefs);
            if (Buffer.byteLength(defsJSON, "utf8") <= maxAttrBytes) {
              attrs.push(kvStr("gen_ai.tool.definitions", defsJSON));
            }
          } catch {
            // Skip unserializable tool schemas.
          }
        }

        // Capture system prompt on active turn only from primary agent-loop calls
        // (skip auxiliary one-shot calls such as session title generation or compaction,
        // which carry `options.purpose` or pass a standalone `options.system` without tools).
        const isAuxiliaryCall =
          (typeof options?.purpose === "string" && options.purpose.trim() !== "") ||
          (typeof options?.system === "string" &&
            options.system.trim() !== "" &&
            (!Array.isArray(options?.tools) || options.tools.length === 0));
        if (typeof options?.purpose === "string" && options.purpose.trim() !== "") {
          attrs.push(kvStr("traceslice.metadata.llm_purpose", options.purpose.trim()));
        }
        if (turn && !turn.systemPrompt && !isAuxiliaryCall) {
          if (Array.isArray(options?.messages)) {
            const sys = options.messages.find((m) => m && m.role === "system");
            if (sys) turn.systemPrompt = extractTextFromContent(sys.content);
          }
          if (!turn.systemPrompt && typeof options?.system === "string" && options.system) {
            turn.systemPrompt = options.system;
          }
        }

        if (captureContent) {
          const inputMsgs = normalizeMessages(options?.messages, options?.system);
          if (inputMsgs.length > 0) {
            const { value, truncated } = safeJSONString(inputMsgs, maxAttrBytes);
            attrs.push(kvStr("gen_ai.input.messages", value));
            if (truncated) attrs.push(kvBool("traceslice.metadata.input_truncated", true));
          }

          const outMsg = { role: "assistant" };
          if (textOut) outMsg.content = redactSecrets(textOut);
          if (reasoningOut) outMsg.reasoning = redactSecrets(reasoningOut);
          if (toolCalls.size > 0) {
            outMsg.tool_calls = Array.from(toolCalls.values()).map((tc) => ({
              id: tc.id,
              name: tc.name,
              arguments: redactSecrets(tc.arguments),
            }));
          }
          if (outMsg.content || outMsg.reasoning || outMsg.tool_calls) {
            const { value, truncated } = safeJSONString([outMsg], maxAttrBytes);
            attrs.push(kvStr("gen_ai.output.messages", value));
            if (truncated) attrs.push(kvBool("traceslice.metadata.output_truncated", true));
          }
        }

        if (usage) {
          const rawInput = typeof usage.inputTokens === "number" && usage.inputTokens > 0 ? usage.inputTokens : 0;
          const output = typeof usage.outputTokens === "number" && usage.outputTokens > 0 ? usage.outputTokens : 0;
          const cacheRead =
            typeof usage.cacheReadTokens === "number" && usage.cacheReadTokens > 0
              ? usage.cacheReadTokens
              : 0;
          const cacheWrite =
            typeof usage.cacheWriteTokens === "number" && usage.cacheWriteTokens > 0
              ? usage.cacheWriteTokens
              : 0;
          const reasoning =
            typeof usage.reasoningTokens === "number" && usage.reasoningTokens > 0
              ? usage.reasoningTokens
              : 0;
          // dsh-llm-deepseek reports non-cached inputTokens and adds cacheRead/cacheWrite into totalTokens.
          // Convert to OTel GenAI inclusive input_tokens semantics (input includes cache_read + cache_write).
          const isExclusiveInput =
            cacheRead + cacheWrite > 0 &&
            (usage.totalTokens === rawInput + output + cacheRead + cacheWrite || rawInput < cacheRead);
          const inclusiveInput = isExclusiveInput ? rawInput + cacheRead + cacheWrite : rawInput;
          const total =
            typeof usage.totalTokens === "number" && usage.totalTokens > 0
              ? usage.totalTokens
              : inclusiveInput + output;

          if (inclusiveInput > 0) attrs.push(kvInt("gen_ai.usage.input_tokens", inclusiveInput));
          if (output > 0) attrs.push(kvInt("gen_ai.usage.output_tokens", output));
          if (total > 0) attrs.push(kvInt("gen_ai.usage.total_tokens", total));
          if (cacheRead > 0) {
            attrs.push(kvInt("gen_ai.usage.cache_read.input_tokens", cacheRead));
          }
          if (cacheWrite > 0) {
            attrs.push(kvInt("gen_ai.usage.cache_write.input_tokens", cacheWrite));
          }
          if (reasoning > 0) {
            attrs.push(kvInt("gen_ai.usage.reasoning.output_tokens", reasoning));
          }
        }

        const span = {
          traceId,
          spanId,
          ...(parentSpanId ? { parentSpanId } : {}),
          name: model ? `chat ${model}` : "chat",
          kind: 3, // SPAN_KIND_CLIENT
          startTimeUnixNano: msToNanoString(startMs),
          endTimeUnixNano: msToNanoString(endMs),
          attributes: attrs,
          status: failed
            ? { code: 2, message: truncateUTF8(redactSecrets(errMsg), 1024).value }
            : { code: 1 },
        };

        if (turn) {
          turn.spans.push(span);
        } else {
          sendSpans([span]);
        }
      } catch {
        // Telemetry must never break LLM stream.
      }
    }
  });

  // 3. Tool execution waterfall: capture tool name, args, result, latency, errors.
  ctx.on("tools/execute", async (exec, next) => {
    const startMs = Date.now();
    const sessionId = resolveSessionId(exec);
    const turn = findActiveTurn(sessionId);
    const traceId = turn ? turn.traceId : hexId(16);
    const parentSpanId = turn ? turn.rootSpanId : undefined;
    const spanId = hexId(8);

    let result;
    let failed = false;
    let errMsg = "";
    try {
      result = await next();
      if (result && typeof result === "object") {
        if (result.ok === false || result.isError === true || result.error) {
          failed = true;
          errMsg =
            (typeof result.error === "string" ? result.error : result.error?.message) ||
            extractTextFromContent(result.content) ||
            "tool execution failed";
        }
      }
      return result;
    } catch (err) {
      failed = true;
      errMsg = err instanceof Error ? err.message : String(err);
      throw err;
    } finally {
      try {
        const endMs = Math.max(startMs, Date.now());
        const toolName = typeof exec?.name === "string" && exec.name ? exec.name : "tool";
        const callId =
          typeof exec?.callId === "string" && exec.callId
            ? exec.callId
            : typeof exec?.rootCallId === "string"
              ? exec.rootCallId
              : "";

        const attrs = [
          kvStr("gen_ai.operation.name", "execute_tool"),
          kvStr("gen_ai.tool.name", toolName),
        ];
        if (turn?.sessionId || sessionId) {
          attrs.push(kvStr("gen_ai.conversation.id", turn?.sessionId || sessionId));
        }
        if (userId) attrs.push(kvStr("traceslice.user.id", userId));
        if (callId) attrs.push(kvStr("gen_ai.tool.call.id", callId));

        if (captureContent) {
          const rawArgs = exec?.arguments ?? exec?.args;
          if (rawArgs !== undefined) {
            const { value, truncated } = safeJSONString(rawArgs, maxAttrBytes);
            attrs.push(kvStr("gen_ai.tool.call.arguments", value));
            if (truncated) attrs.push(kvBool("traceslice.metadata.input_truncated", true));
          }
          if (result !== undefined) {
            const resultContent =
              result && typeof result === "object" && "content" in result
                ? extractTextFromContent(result.content) || result.value || result
                : result;
            const { value, truncated } = safeJSONString(resultContent, maxAttrBytes);
            attrs.push(kvStr("gen_ai.tool.call.result", value));
            if (truncated) attrs.push(kvBool("traceslice.metadata.output_truncated", true));
          }
        }

        const span = {
          traceId,
          spanId,
          ...(parentSpanId ? { parentSpanId } : {}),
          name: toolName,
          kind: 1, // SPAN_KIND_INTERNAL
          startTimeUnixNano: msToNanoString(startMs),
          endTimeUnixNano: msToNanoString(endMs),
          attributes: attrs,
          status: failed
            ? { code: 2, message: truncateUTF8(redactSecrets(errMsg), 1024).value }
            : { code: 1 },
        };

        if (turn) {
          turn.spans.push(span);
        } else {
          sendSpans([span]);
        }
      } catch {
        // Telemetry must never break tool execution.
      }
    }
  });

  ctx.on("dispose", async () => {
    for (const sid of Array.from(activeTurns.keys())) {
      finishTurn(sid === "__default__" ? "" : sid, Date.now());
    }
    await flushAll();
  });
}
