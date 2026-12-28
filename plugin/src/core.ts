// Core client for the Go billion-context proxy.
//
// The Go proxy is ATTACH-ONLY: it is a process the harness (or the operator)
// starts, and every plugin here talks to it over the cooperative plugin
// protocol. No plugin in this package spawns, rotates or stops a proxy \u2014 that
// is the main difference from the reference TypeScript plugin, whose launcher
// owns a Node child.
//
// Two knobs, in order:
//   BILLION_CONTEXT_GO_PROXY  explicit Go proxy origin
//   BILI_MCP_PROXY            shared origin used by MCP shims (kept compatible)
//   default                   http://127.0.0.1:8787

import {
  PLUGIN_HEADERS,
  type ForwardToolRequest,
  type ForwardToolResult,
  type GoProxyManifest,
  type GoProxyTool,
  type ManifestToolEntry,
  type ProxyStatus
} from "./protocol.js";

export const DEFAULT_PROXY_ORIGIN = "http://127.0.0.1:8787";
export const DEFAULT_TIMEOUT_MS = 5_000;
export const TOOL_TIMEOUT_MS = 60_000;
/** Extra slack for compress calls, mirroring the reference shell's budget. */
export const TOOL_TIMEOUT_OVERHEAD_MS = 30_000;

/** A structured failure from the Go proxy (or from the transport to it). */
export class GoProxyError extends Error {
  readonly status: number;
  readonly code?: string;
  readonly body?: string;

  constructor(message: string, status = 0, code?: string, body?: string) {
    super(message);
    this.name = "GoProxyError";
    this.status = status;
    this.code = code;
    this.body = body;
  }
}

/** Normalize an origin: require http(s), strip trailing slashes. */
export function normalizeOrigin(raw: string): string {
  const value = raw.trim();
  if (value.length === 0) throw new GoProxyError("empty proxy origin");
  let url: URL;
  try {
    url = new URL(value);
  } catch {
    throw new GoProxyError(`invalid proxy origin ${JSON.stringify(value)}: not a URL`);
  }
  if (url.protocol !== "http:" && url.protocol !== "https:") {
    throw new GoProxyError(`invalid proxy origin ${JSON.stringify(value)}: expected http(s)`);
  }
  return url.origin + url.pathname.replace(/\/+$/, "");
}

/** Resolve the Go proxy origin from the environment. */
export function resolveProxyOrigin(env: NodeJS.ProcessEnv = process.env): string {
  const explicit = (env.BILLION_CONTEXT_GO_PROXY ?? env.BILI_GO_PROXY ?? "").trim();
  if (explicit.length > 0) return normalizeOrigin(explicit);
  const shared = (env.BILI_MCP_PROXY ?? "").trim();
  if (shared.length > 0) return normalizeOrigin(shared);
  return DEFAULT_PROXY_ORIGIN;
}

function timeoutSignal(timeoutMs: number, external?: AbortSignal): { signal: AbortSignal; cancel: () => void } {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(new Error(`timeout after ${timeoutMs}ms`)), timeoutMs);
  const onAbort = (): void => controller.abort(external?.reason);
  if (external !== undefined) {
    if (external.aborted) controller.abort(external.reason);
    else external.addEventListener("abort", onAbort, { once: true });
  }
  return {
    signal: controller.signal,
    cancel: () => {
      clearTimeout(timer);
      external?.removeEventListener("abort", onAbort);
    }
  };
}

async function readBodyText(response: Response): Promise<string> {
  try {
    return await response.text();
  } catch {
    return "";
  }
}

/** Explain the Go proxy's plugin-tool errors in host terms. */
export function explainToolFailure(status: number, tool: string, body: string): string {
  if (status === 404) {
    const match = body.match(/"error"\s*:\s*"([^"]+)"/);
    const detail = match ? match[1] : body.trim();
    return detail
      ? `the Go proxy refused ${tool}: ${detail}`
      : `the Go proxy has not seen conversation traffic for this session yet \u2014 send one model request through it before calling ${tool}`;
  }
  if (status === 400 && body.includes("unknown tool")) {
    return `the Go proxy does not offer tool ${tool} (its manifest may be older than this plugin)`;
  }
  if (status === 409) {
    return `the Go proxy rejected ${tool}: stale conversation revision (expectedRevision conflict)`;
  }
  return `${tool} failed with HTTP ${status}${body ? `: ${body.slice(0, 300)}` : ""}`;
}

async function fetchJSON<T>(
  url: string,
  init: RequestInit,
  timeoutMs: number,
  externalSignal?: AbortSignal
): Promise<{ response: Response; data: T }> {
  const { signal, cancel } = timeoutSignal(timeoutMs, externalSignal);
  try {
    const response = await fetch(url, { ...init, signal });
    const text = await readBodyText(response);
    let data: unknown;
    try {
      data = text.length > 0 ? JSON.parse(text) : undefined;
    } catch {
      throw new GoProxyError(`${url} returned non-JSON (HTTP ${response.status})`, response.status, undefined, text.slice(0, 500));
    }
    return { response, data: data as T };
  } catch (error) {
    if (error instanceof GoProxyError) throw error;
    if (error instanceof Error && error.name === "AbortError") {
      throw new GoProxyError(`${url} timed out after ${timeoutMs}ms`, 0, "TIMEOUT");
    }
    throw new GoProxyError(`cannot reach the Go proxy at ${url}: ${error instanceof Error ? error.message : String(error)}`, 0, "UNREACHABLE");
  } finally {
    cancel();
  }
}

/** GET /__bili/health. */
export async function fetchHealth(
  origin: string,
  init: { timeoutMs?: number; signal?: AbortSignal } = {}
): Promise<{ ok: boolean; version?: string }> {
  const { response, data } = await fetchJSON<{ ok?: boolean; version?: string }>(
    `${origin}/__bili/health`,
    { method: "GET" },
    init.timeoutMs ?? DEFAULT_TIMEOUT_MS,
    init.signal
  );
  return { ok: response.ok && data?.ok === true, version: data?.version };
}

/** Wait until the Go proxy answers /__bili/health, with bounded backoff. */
export async function waitForProxy(
  origin: string,
  options: { timeoutMs?: number; pollMs?: number; signal?: AbortSignal } = {}
): Promise<boolean> {
  const deadline = Date.now() + (options.timeoutMs ?? 15_000);
  const pollMs = options.pollMs ?? 250;
  for (;;) {
    try {
      const health = await fetchHealth(origin, { timeoutMs: Math.min(2_000, Math.max(250, deadline - Date.now())), signal: options.signal });
      if (health.ok) return true;
    } catch {
      // keep polling until the deadline
    }
    if (Date.now() >= deadline) return false;
    await new Promise((resolve) => setTimeout(resolve, pollMs));
  }
}

/** GET /__bili/plugin/manifest. */
export async function fetchManifest(
  origin: string,
  init: { timeoutMs?: number; signal?: AbortSignal } = {}
): Promise<GoProxyManifest> {
  const { response, data } = await fetchJSON<GoProxyManifest>(
    `${origin}/__bili/plugin/manifest`,
    { method: "GET" },
    init.timeoutMs ?? DEFAULT_TIMEOUT_MS,
    init.signal
  );
  if (!response.ok) {
    throw new GoProxyError(`manifest fetch failed with HTTP ${response.status}`, response.status);
  }
  if (!data || typeof data !== "object" || !Array.isArray(data.toolNames)) {
    throw new GoProxyError("manifest is malformed: missing toolNames");
  }
  return data;
}

/** Normalize one wire's manifest entries to {name, description, inputSchema}. */
export function normalizeManifestTools(entries: ManifestToolEntry[] | undefined): GoProxyTool[] {
  const tools: GoProxyTool[] = [];
  for (const entry of entries ?? []) {
    const name = entry.name ?? entry.function?.name;
    if (typeof name !== "string" || name.length === 0) continue;
    tools.push({
      name,
      description: entry.description ?? entry.function?.description,
      inputSchema: entry.input_schema ?? entry.parameters ?? entry.function?.parameters ?? { type: "object", properties: {} }
    });
  }
  return tools;
}

/** Read one wire's tools from a manifest. */
export function manifestTools(manifest: GoProxyManifest, wire: "anthropic" | "openai" | "responses" = "anthropic"): GoProxyTool[] {
  return normalizeManifestTools(manifest.tools?.[wire]);
}

/** POST /__bili/plugin/tool. */
export async function forwardTool(
  origin: string,
  request: ForwardToolRequest,
  init: { timeoutMs?: number; signal?: AbortSignal } = {}
): Promise<ForwardToolResult> {
  const body: Record<string, unknown> = {
    conversationId: request.conversationId,
    tool: request.tool,
    args: request.args ?? {}
  };
  if (request.expectedRevision !== undefined) body.expectedRevision = request.expectedRevision;
  if (request.toolCallId !== undefined) body.toolCallId = request.toolCallId;
  if (request.nativeCaller !== undefined) body.nativeCaller = request.nativeCaller;
  const { response, data } = await fetchJSON<ForwardToolResult>(
    `${origin}/__bili/plugin/tool`,
    {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify(body)
    },
    init.timeoutMs ?? TOOL_TIMEOUT_MS,
    init.signal
  );
  if (!response.ok) {
    const text = typeof data === "object" && data !== null ? JSON.stringify(data) : "";
    throw new GoProxyError(explainToolFailure(response.status, request.tool, text), response.status, undefined, text);
  }
  if (typeof data?.result !== "string") {
    throw new GoProxyError(`${request.tool} returned no result text`, response.status);
  }
  return data;
}

/** GET /__bili/plugin/status. An unknown conversation still answers ok. */
export async function fetchStatus(
  origin: string,
  conversationId?: string,
  init: { timeoutMs?: number; signal?: AbortSignal } = {}
): Promise<ProxyStatus> {
  const query = conversationId !== undefined && conversationId.length > 0
    ? `?conversationId=${encodeURIComponent(conversationId)}`
    : "";
  const { data } = await fetchJSON<ProxyStatus>(
    `${origin}/__bili/plugin/status${query}`,
    { method: "GET" },
    init.timeoutMs ?? DEFAULT_TIMEOUT_MS,
    init.signal
  );
  return data;
}

/** POST /__bili/plugin/register \u2014 advisory early identity registration. */
export async function registerConversation(
  origin: string,
  conversationId: string,
  agent: string,
  init: { timeoutMs?: number; signal?: AbortSignal } = {}
): Promise<void> {
  const { response } = await fetchJSON<unknown>(
    `${origin}/__bili/plugin/register`,
    {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ conversationId, agent })
    },
    init.timeoutMs ?? DEFAULT_TIMEOUT_MS,
    init.signal
  );
  if (!response.ok) throw new GoProxyError(`register failed with HTTP ${response.status}`, response.status);
}

/** Optional host facts a plugin may stamp. The Go proxy has no separate
 *  context-window limit of its own; compression is triggered by upstream
 *  context-overflow responses. These headers are advisory facts only.
 *
 *  Adapters that can read the host's model registry may stamp them; every
 *  adapter can also fall back to these environment knobs:
 *    BILI_GO_MODEL, BILI_GO_CONTEXT_WINDOW, BILI_GO_MAX_OUTPUT */
export type PluginHeaderExtras = Partial<
  Record<"contextWindow" | "maxOutput" | "model" | "instructionsMutable" | "compression", string>
>;

export function pluginHeaderExtrasFromEnv(env: NodeJS.ProcessEnv = process.env): PluginHeaderExtras {
  const extras: PluginHeaderExtras = {};
  const model = (env.BILI_GO_MODEL ?? "").trim();
  const window = (env.BILI_GO_CONTEXT_WINDOW ?? "").trim();
  const maxOutput = (env.BILI_GO_MAX_OUTPUT ?? "").trim();
  if (model.length > 0) extras.model = model;
  if (window.length > 0) extras.contextWindow = window;
  if (maxOutput.length > 0) extras.maxOutput = maxOutput;
  return extras;
}

/** Read the model name out of a JSON request body without consuming streams. */
export function modelFromBody(body: unknown): string | undefined {
  if (typeof body === "string") {
    try {
      const parsed = JSON.parse(body) as { model?: unknown };
      return typeof parsed.model === "string" && parsed.model.length > 0 ? parsed.model : undefined;
    } catch {
      return undefined;
    }
  }
  if (body !== null && typeof body === "object") {
    const model = (body as { model?: unknown }).model;
    return typeof model === "string" && model.length > 0 ? model : undefined;
  }
  return undefined;
}

const OUTPUT_TOKEN_LIMIT_FIELDS = ["max_completion_tokens", "max_tokens", "max_output_tokens"] as const;

function hasClampedOutputLimit(body: string, ceiling: number): boolean {
  for (const field of OUTPUT_TOKEN_LIMIT_FIELDS) {
    const pattern = new RegExp(`"${field}"\\s*:\\s*([0-9]+)`, "g");
    let match: RegExpExecArray | null;
    while ((match = pattern.exec(body)) !== null) {
      if (Number(match[1]) < ceiling) return true;
    }
  }
  return false;
}

/**
 * Restore a top-level output-token limit that a client-side context clamp
 * reduced below the configured budget. Bili compresses the request later, so
 * such a reduction makes the upstream answer stop after a handful of tokens
 * even though the effective prompt fits comfortably.
 *
 * Returns undefined when the body is not a JSON object, has no output-limit
 * field, already allows the configured budget, or cannot be parsed. Only
 * top-level fields are changed.
 */
export function restoreClampedOutputLimit(body: string, configuredMax: number): string | undefined {
  const ceiling = Math.floor(configuredMax);
  if (!Number.isFinite(ceiling) || ceiling <= 1) return undefined;
  if (!hasClampedOutputLimit(body, ceiling)) return undefined;
  let parsed: unknown;
  try {
    parsed = JSON.parse(body);
  } catch {
    return undefined;
  }
  if (parsed === null || typeof parsed !== "object" || Array.isArray(parsed)) return undefined;
  const record = parsed as Record<string, unknown>;
  let changed = false;
  for (const field of OUTPUT_TOKEN_LIMIT_FIELDS) {
    const value = record[field];
    if (typeof value === "number" && Number.isFinite(value) && value > 0 && value < ceiling) {
      record[field] = ceiling;
      changed = true;
    }
  }
  return changed ? JSON.stringify(record) : undefined;
}

/** Headers a plugin stamps on every model request for one conversation. */
export function pluginHeaders(
  agent: string,
  conversationId: string,
  extra: Partial<Record<"contextWindow" | "maxOutput" | "model" | "instructionsMutable" | "compression", string>> = {}
): Record<string, string> {
  const headers: Record<string, string> = {
    [PLUGIN_HEADERS.agent]: agent,
    [PLUGIN_HEADERS.conversation]: conversationId
  };
  if (extra.contextWindow !== undefined) headers[PLUGIN_HEADERS.contextWindow] = extra.contextWindow;
  if (extra.maxOutput !== undefined) headers[PLUGIN_HEADERS.maxOutput] = extra.maxOutput;
  if (extra.model !== undefined) headers[PLUGIN_HEADERS.model] = extra.model;
  if (extra.instructionsMutable !== undefined) headers[PLUGIN_HEADERS.instructionsMutable] = extra.instructionsMutable;
  if (extra.compression !== undefined) headers[PLUGIN_HEADERS.compression] = extra.compression;
  return headers;
}

/** The wire paths the Go proxy routes; used by fetch-rewriting adapters. */
export function isModelEndpoint(rawURL: string): boolean {
  let url: URL;
  try {
    url = new URL(rawURL);
  } catch {
    return false;
  }
  if (url.protocol !== "http:" && url.protocol !== "https:") return false;
  const path = url.pathname;
  return (
    path.endsWith("/v1/messages") ||
    path.endsWith("/messages") ||
    path.endsWith("/v1/chat/completions") ||
    path.endsWith("/chat/completions") ||
    path.endsWith("/v1/responses") ||
    path.endsWith("/responses") ||
    path.includes(":streamGenerateContent") ||
    path.includes(":generateContent")
  );
}

/** True when the URL already points at the Go proxy's /bili/ envelope. */
export function isRoutedThroughProxy(rawURL: string, origin: string): boolean {
  try {
    const url = new URL(rawURL);
    return url.origin === new URL(origin).origin && /^\/bili\//.test(url.pathname);
  } catch {
    return false;
  }
}

/** Wrap an upstream model URL in the Go proxy's /bili/ envelope. */
export function routedModelURL(origin: string, rawURL: string): string {
  if (isRoutedThroughProxy(rawURL, origin)) return rawURL;
  return `${origin}/bili/${rawURL}`;
}
