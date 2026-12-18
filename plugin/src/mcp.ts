#!/usr/bin/env node
// MCP stdio shell for the Go billion-context proxy.
//
// One MCP server exposes the proxy manifest's Anthropic tool surface to every
// MCP-capable host (Claude Code, Codex, Kimi, Hermes, Zcode). The Go proxy is
// attach-only: this shim never spawns, stops or health-manages it. All proxy
// traffic goes through the cooperative plugin protocol implemented in core.ts.
//
// stdout is reserved for newline-delimited JSON-RPC. Every diagnostic goes to
// stderr so an MCP host's JSON parser never sees anything else.

import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

import {
  GoProxyError,
  fetchManifest,
  forwardTool,
  manifestTools,
  resolveProxyOrigin
} from "./core.js";
import type { ForwardToolRequest, GoProxyTool } from "./protocol.js";

export const MCP_PROTOCOL_VERSION = "2024-11-05";
export const MCP_SERVER_NAME = "billion-context-go";
export const MCP_SERVER_VERSION = "0.1.1";
export const DEFAULT_MANIFEST_WAIT_MS = 15_000;

const LOG_PREFIX = "[billion-context-go-mcp]";

type JsonRpcId = string | number | null;

export type JsonRpcResponse = {
  jsonrpc: "2.0";
  id: JsonRpcId;
  result?: unknown;
  error?: { code: number; message: string };
};

export type McpToolCallResult = {
  content: Array<{ type: "text"; text: string }>;
  isError?: true;
};

function log(message: string): void {
  process.stderr.write(`${LOG_PREFIX} ${message}\n`);
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function nonEmptyString(value: unknown): string | undefined {
  if (typeof value !== "string") return undefined;
  const trimmed = value.trim();
  return trimmed.length > 0 ? trimmed : undefined;
}

// ---------------------------------------------------------------------------
// Manifest
//
// The manifest is the single source of truth for the tool list. It is fetched
// once at startup (startMcpServer pre-warms it) and again lazily if the module
// is used through handleRequest directly. A dead proxy must never kill the MCP
// process: after BILI_GO_MCP_WAIT_MS of backoff the server degrades to an empty
// tool list and loud isError results.
// ---------------------------------------------------------------------------

let cachedTools: GoProxyTool[] | undefined;
let manifestError: string | undefined;
let manifestPromise: Promise<void> | undefined;

/** BILI_GO_MCP_WAIT_MS with a 15s default. Invalid or negative values fall back. */
export function manifestWaitMs(env: NodeJS.ProcessEnv = process.env): number {
  const raw = nonEmptyString(env.BILI_GO_MCP_WAIT_MS);
  if (raw === undefined) return DEFAULT_MANIFEST_WAIT_MS;
  const parsed = Number(raw);
  return Number.isFinite(parsed) && parsed >= 0 ? parsed : DEFAULT_MANIFEST_WAIT_MS;
}

function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

async function loadManifest(): Promise<void> {
  let origin: string;
  try {
    origin = resolveProxyOrigin();
  } catch (error) {
    const message = error instanceof Error ? error.message : String(error);
    cachedTools = [];
    manifestError = `the Go proxy origin is invalid (${message})`;
    log(`invalid proxy origin: ${message}`);
    return;
  }
  const waitMs = manifestWaitMs();
  const deadline = Date.now() + waitMs;
  let delayMs = 200;
  let lastError = "no fetch attempt was made";

  for (;;) {
    try {
      // Keep each attempt short so a hung listener cannot consume the whole
      // startup budget; the final attempt still gets a minimum 250ms window.
      const budget = Math.min(2_000, Math.max(250, deadline - Date.now()));
      const manifest = await fetchManifest(origin, { timeoutMs: budget });
      cachedTools = manifestTools(manifest, "anthropic");
      manifestError = undefined;
      return;
    } catch (error) {
      lastError = error instanceof Error ? error.message : String(error);
      const remaining = deadline - Date.now();
      if (remaining <= 0) break;
      await sleep(Math.min(delayMs, remaining));
      delayMs = Math.min(delayMs * 2, 1_000);
    }
  }

  cachedTools = [];
  manifestError = `the Go proxy at ${origin} is unreachable (${lastError})`;
  log(`manifest unavailable after ${waitMs}ms: ${lastError}`);
}

/** Resolve the manifest once; every caller shares the same promise. */
export function ensureManifest(): Promise<void> {
  manifestPromise ??= loadManifest();
  return manifestPromise;
}
// ---------------------------------------------------------------------------
// JSON-RPC dispatch
// ---------------------------------------------------------------------------

function errorResponse(id: JsonRpcId, code: number, message: string): JsonRpcResponse {
  return { jsonrpc: "2.0", id, error: { code, message } };
}

function toolError(text: string): McpToolCallResult {
  return { content: [{ type: "text", text }], isError: true };
}

function toolFailureText(tool: string, error: unknown, origin: string): string {
  if (error instanceof GoProxyError) {
    if (error.status === 0 || error.code === "UNREACHABLE" || error.code === "TIMEOUT") {
      return `${tool} failed: ${error.message} \u2014 start the Go proxy or set BILLION_CONTEXT_GO_PROXY`;
    }
    return `${tool} failed: ${error.message}`;
  }
  return `${tool} failed: ${error instanceof Error ? error.message : String(error)}`;
}

/**
 * Run one tools/call.
 *
 * Conversation-id precedence (first match wins):
 *   1. params._meta.threadId             \u2014 Codex native thread id; per-call and
 *      flagged nativeCaller so the proxy treats it as host-stamped. Never
 *      stored on the module: one MCP process may serve parallel threads.
 *   2. params.arguments.conversation_id  \u2014 model-supplied, per-call only.
 *   3. CLAUDE_CODE_SESSION_ID env
 *   4. BILI_CONVERSATION_ID env
 * Any other case is an isError result: without a conversation id the proxy
 * cannot know which request history the tool operates on.
 *
 * params._meta["claudecode/toolUseId"] is forwarded as toolCallId only; it is
 * not a conversation id.
 */
async function callTool(tool: string, params: Record<string, unknown>): Promise<McpToolCallResult> {
  await ensureManifest();
  if (manifestError !== undefined) {
    return toolError(`${manifestError}. Start it, or set BILLION_CONTEXT_GO_PROXY to its origin.`);
  }

  let origin: string;
  try {
    origin = resolveProxyOrigin();
  } catch (error) {
    const message = error instanceof Error ? error.message : String(error);
    return toolError(`${tool} failed: invalid Go proxy origin (${message}) \u2014 set BILLION_CONTEXT_GO_PROXY to an http(s) URL`);
  }

  const meta = isRecord(params._meta) ? params._meta : {};
  const nativeThreadId = nonEmptyString(meta.threadId);
  const hostToolUseId = nonEmptyString(meta["claudecode/toolUseId"]);

  const rawArgs = isRecord(params.arguments) ? { ...params.arguments } : {};
  const perCallConversationId = nonEmptyString(rawArgs.conversation_id);
  delete rawArgs.conversation_id;
  // expectedRevision is a protocol-level field, not a tool input. It rides on
  // ForwardToolRequest so the Go proxy validates it against the conversation.
  const expectedRevision = nonEmptyString(rawArgs.expectedRevision);
  delete rawArgs.expectedRevision;

  const envConversationId =
    nonEmptyString(process.env.CLAUDE_CODE_SESSION_ID) ?? nonEmptyString(process.env.BILI_CONVERSATION_ID);
  const conversationId = nativeThreadId ?? perCallConversationId ?? envConversationId;

  if (conversationId === undefined) {
    return toolError(
      "the host did not provide a conversation id for this tool call \u2014 set BILLION_CONVERSATION_ID " +
        "(or pass conversation_id as a tool argument) so billion-context-go can route the call to the Go proxy"
    );
  }

  const request: ForwardToolRequest = { conversationId, tool, args: rawArgs };
  if (expectedRevision !== undefined) request.expectedRevision = expectedRevision;
  if (hostToolUseId !== undefined) request.toolCallId = hostToolUseId;
  if (nativeThreadId !== undefined) request.nativeCaller = true;

  try {
    const forwarded = await forwardTool(origin, request);
    if (forwarded.ok === false) return toolError(forwarded.result);
    return { content: [{ type: "text", text: forwarded.result }] };
  } catch (error) {
    return toolError(toolFailureText(tool, error, origin));
  }
}

async function dispatch(message: unknown): Promise<JsonRpcResponse | undefined> {
  if (!isRecord(message)) {
    return errorResponse(null, -32600, "invalid request: expected a JSON object");
  }

  const hasId = message.id !== undefined && message.id !== null;
  const id: JsonRpcId = hasId ? (message.id as JsonRpcId) : null;
  const method = typeof message.method === "string" ? message.method : undefined;

  // JSON-RPC notifications (no id) never receive a response, even for unknown
  // methods. This covers notifications/initialized and every other host event.
  if (!hasId) return undefined;
  if (method === undefined) return errorResponse(id, -32600, "invalid request: missing method");

  switch (method) {
    case "initialize":
      return {
        jsonrpc: "2.0",
        id,
        result: {
          protocolVersion: MCP_PROTOCOL_VERSION,
          capabilities: { tools: {} },
          serverInfo: { name: MCP_SERVER_NAME, version: MCP_SERVER_VERSION }
        }
      };
    case "notifications/initialized":
      return undefined;
    case "ping":
      return { jsonrpc: "2.0", id, result: {} };
    case "tools/list":
      await ensureManifest();
      return { jsonrpc: "2.0", id, result: { tools: cachedTools ?? [] } };
    case "tools/call": {
      const params = isRecord(message.params) ? message.params : {};
      const tool = nonEmptyString(params.name);
      if (tool === undefined) return errorResponse(id, -32602, "params.name is required");
      return { jsonrpc: "2.0", id, result: await callTool(tool, params) };
    }
    default:
      if (method.startsWith("notifications/")) return undefined;
      return errorResponse(id, -32601, `method not found: ${method}`);
  }
}

/**
 * Parse and handle one newline-delimited JSON-RPC line.
 * Returns undefined for notifications (nothing must be written); otherwise the
 * exact response object the stdio loop should serialize.
 */
export async function handleRequest(line: string): Promise<JsonRpcResponse | undefined> {
  let parsed: unknown;
  try {
    parsed = JSON.parse(line);
  } catch {
    return errorResponse(null, -32700, "parse error");
  }
  return dispatch(parsed);
}

// ---------------------------------------------------------------------------
// Executable stdio loop
// ---------------------------------------------------------------------------

function isProcessEntry(): boolean {
  const entry = process.argv[1];
  if (entry === undefined) return false;
  try {
    return fs.realpathSync(path.resolve(entry)) === fs.realpathSync(fileURLToPath(import.meta.url));
  } catch {
    return false;
  }
}

/** Start the stdio MCP server. Keeps reading until stdin closes; never exits on proxy failure. */
export function startMcpServer(): void {
  // Pre-warm the manifest while the host performs its handshake. tools/list
  // awaits the same promise, so an unreachable proxy costs one bounded wait.
  void ensureManifest();

  // A host that shuts down closes our stdout; a write to it raises EPIPE. That
  // is a normal shutdown, not a crash \u2014 stop serving quietly.
  process.stdout.on("error", (error: NodeJS.ErrnoException) => {
    if (error.code === "EPIPE") {
      process.exit(0);
    }
    log(`stdout failed: ${error.message}`);
    process.exit(1);
  });

  let buffer = "";
  // JSON-RPC replies must not race each other on stdout; serialize handling so
  // pipelined requests answer in input order.
  let queue: Promise<void> = Promise.resolve();

  const enqueue = (line: string): void => {
    queue = queue
      .then(async () => {
        const response = await handleRequest(line);
        if (response !== undefined) process.stdout.write(`${JSON.stringify(response)}\n`);
      })
      .catch((error: unknown) => {
        log(`request handling failed: ${error instanceof Error ? (error.stack ?? error.message) : String(error)}`);
      });
  };

  process.stdin.setEncoding("utf8");
  process.stdin.on("data", (chunk: string) => {
    buffer += chunk;
    let newline: number;
    while ((newline = buffer.indexOf("\n")) >= 0) {
      const line = buffer.slice(0, newline).replace(/\r$/, "");
      buffer = buffer.slice(newline + 1);
      if (line.trim().length === 0) continue;
      enqueue(line);
    }
  });
  process.stdin.on("end", () => {
    void queue.finally(() => {
      process.exitCode = 0;
    });
  });
}

if (isProcessEntry()) {
  startMcpServer();
}
