// Native opencode adapter for the Go billion-context proxy.
//
// The Go proxy is ATTACH-ONLY: this module never spawns, rotates, stops or
// health-manages a proxy. It only owns the two host-side surfaces a thin
// adapter needs:
//   1. register the proxy manifest's tools through opencode's native tool
//      registration API (V2 `ctx.tool.transform`, and the V1 `tool` map);
//   2. route model traffic through `<origin>/bili/<upstream>` and stamp the
//      plugin identity headers from the opencode session id.
//
// Host API shape is copied from billion-context 0.1.216 (the reference
// TypeScript package):
//   - V2: default export `{ id, setup }`; `setup(ctx)` registers
//     `ctx.session.hook("http.request", ...)` and
//     `ctx.tool.transform(editor => editor.add(...))`, then returns a cleanup.
//   - V1 (opencode >= 1.18.29): default export also carries `server(ctx)`,
//     which returns a hooks object with `config` (provider baseURL rewrite),
//     `chat.headers` (identity stamping) and `tool` (native tool map).
//
// Everything the reference adapter wraps around a launcher (spawn/rotation,
// fork/incremental turns, recall, compaction gates, runtime info, /acp
// commands, session naming) is intentionally absent: the Go store exposes no
// endpoints for it and attach-only mode has no process to supervise.

import {
  fetchManifest,
  forwardTool,
  GoProxyError,
  isModelEndpoint,
  manifestTools,
  pluginHeaderExtrasFromEnv,
  pluginHeaders,
  resolveProxyOrigin,
  routedModelURL
} from "../core.js";
import type { GoProxyManifest, GoProxyTool } from "../protocol.js";

/** Stable plugin id, copied from the reference opencode-native entry. */
export const PLUGIN_ID = "billion-context-opencode-native";
/** Lane name stamped as `x-bili-plugin`. */
export const PLUGIN_AGENT = "opencode";

const LOG_PREFIX = "[billion-context-go-opencode]";
/** Initial manifest fetch: three short attempts with a small backoff. */
const MANIFEST_ATTEMPTS = 3;
const MANIFEST_BASE_DELAY_MS = 150;
const MANIFEST_TIMEOUT_MS = 1_000;
/** Background retry cadence while the proxy is down (pi/omp parity). */
const DEFAULT_RETRY_INTERVAL_MS = 10_000;
const MAX_RETRY_INTERVAL_MS = 120_000;

// ---------------------------------------------------------------------------
// Structural host types
//
// These deliberately mirror the reference adapter instead of importing
// @opencode-ai/plugin: the package has no runtime dependencies, and the host
// surface is version-specific (see opencode-v2.ts in the reference).
// ---------------------------------------------------------------------------

type JsonObject = Record<string, unknown>;

function isObject(value: unknown): value is JsonObject {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function errorMessage(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

export type V2Headers = { set(name: string, value: string): void };

export type V2RequestLike = {
  url?: unknown;
  headers?: V2Headers | null;
};

/** The subset of the V2 http.request event this adapter reads. */
export type V2HttpRequestEvent = {
  sessionID?: unknown;
  request?: V2RequestLike;
  url?: unknown;
  headers?: Record<string, string>;
};

export type V2Registration = { dispose?: () => void | Promise<void> };

export type V2ToolEditor = {
  add(tool: {
    name: string;
    description?: string;
    input: unknown;
    options?: { namespace?: string; permission?: string; codemode?: boolean; pinned?: boolean };
    execute: (input: Record<string, unknown>, context: { sessionID: string }) => Promise<{ content: string }>;
  }): void;
};

export type V2PluginContext = {
  session?: {
    hook?: (
      name: string,
      callback: (event: V2HttpRequestEvent) => void | Promise<void>
    ) => V2Registration | void | Promise<V2Registration | undefined>;
  };
  tool?: {
    transform?: (
      callback: (editor: V2ToolEditor) => void
    ) => V2Registration | void | Promise<V2Registration | undefined>;
  };
};

export type V1ProviderOptions = { baseURL?: unknown; [key: string]: unknown };
export type V1ProviderDef = { options?: V1ProviderOptions | null; [key: string]: unknown };
export type V1Config = {
  provider?: Record<string, V1ProviderDef | null | undefined> | null;
  [key: string]: unknown;
};

export type V1ChatHeadersInput = { sessionID?: unknown; [key: string]: unknown };

export type V1ToolContext = { sessionID?: unknown; [key: string]: unknown };

export type V1Tool = {
  description: string;
  /**
   * Current opencode derives a JSON Schema from these entries when none of
   * them is a Zod type (tool/registry.ts `legacyJsonSchema`); the reference
   * adapter passes Zod fields instead. The Go package has no runtime
   * dependencies, so the manifest's JSON Schema properties are passed through
   * verbatim. Hosts that still hard-require Zod schemas are not supported by
   * this no-dependency V1 tool map; the V2 JSON-Schema path is unaffected.
   */
  args: Record<string, unknown>;
  execute: (args: Record<string, unknown>, context: V1ToolContext) => Promise<string>;
};

export type V1Hooks = {
  config?: (config: V1Config) => Promise<void>;
  "chat.headers"?: (input: V1ChatHeadersInput, output: { headers?: Record<string, string> }) => Promise<void>;
  tool?: Record<string, V1Tool>;
  [key: string]: unknown;
};

export type V1PluginContext = { [key: string]: unknown };

export type OpencodePlugin = {
  id: string;
  setup: (ctx: V2PluginContext) => Promise<() => void>;
  server: (ctx?: V1PluginContext) => Promise<V1Hooks>;
};

// ---------------------------------------------------------------------------
// Options and small utilities
// ---------------------------------------------------------------------------

export type OpencodeAdapterOptions = {
  /** Proxy origin resolver; defaults to resolveProxyOrigin(). */
  origin?: () => string | undefined;
  /** Injectable manifest client (tests); defaults to core.fetchManifest. */
  fetchManifest?: typeof fetchManifest;
  /** Injectable tool forwarder (tests); defaults to core.forwardTool. */
  forwardTool?: typeof forwardTool;
  /** Initial manifest attempts (default 3). */
  manifestAttempts?: number;
  manifestBaseDelayMs?: number;
  manifestTimeoutMs?: number;
  /** First background retry delay (default 10s, doubling to 120s). */
  retryIntervalMs?: number;
  /** Diagnostics sink; defaults to stderr (never stdout). */
  log?: (message: string) => void;
};

type ResolvedOptions = {
  origin: () => string | undefined;
  fetchManifest: typeof fetchManifest;
  forwardTool: typeof forwardTool;
  manifestAttempts: number;
  manifestBaseDelayMs: number;
  manifestTimeoutMs: number;
  retryIntervalMs: number;
  log: (message: string) => void;
};

function resolveOptions(options: OpencodeAdapterOptions = {}): ResolvedOptions {
  const log = options.log ?? ((message: string): void => {
    // opencode hosts reserve stdout for their own protocols; stderr is safe.
    process.stderr.write(`${LOG_PREFIX} ${message}\n`);
  });
  return {
    origin: options.origin ?? (() => resolveProxyOrigin()),
    fetchManifest: options.fetchManifest ?? fetchManifest,
    forwardTool: options.forwardTool ?? forwardTool,
    manifestAttempts: Math.max(1, options.manifestAttempts ?? MANIFEST_ATTEMPTS),
    manifestBaseDelayMs: Math.max(0, options.manifestBaseDelayMs ?? MANIFEST_BASE_DELAY_MS),
    manifestTimeoutMs: Math.max(1, options.manifestTimeoutMs ?? MANIFEST_TIMEOUT_MS),
    retryIntervalMs: Math.max(1, options.retryIntervalMs ?? DEFAULT_RETRY_INTERVAL_MS),
    log
  };
}

/** Resolve the Go origin once; an invalid env value degrades to "no proxy". */
function resolveOrigin(options: ResolvedOptions): string | undefined {
  try {
    return options.origin();
  } catch (error) {
    options.log(`cannot resolve the Go proxy origin: ${errorMessage(error)}`);
    return undefined;
  }
}

function sleep(ms: number, signal?: AbortSignal): Promise<void> {
  if (ms <= 0) return Promise.resolve();
  return new Promise((resolve) => {
    if (signal?.aborted) {
      resolve();
      return;
    }
    const done = (): void => {
      clearTimeout(timer);
      signal?.removeEventListener("abort", done);
      resolve();
    };
    const timer = setTimeout(done, ms);
    signal?.addEventListener("abort", done, { once: true });
  });
}

/**
 * Fetch the manifest with bounded retry/backoff. A dead proxy is never fatal:
 * the caller keeps its hooks and a background loop retries later.
 */
export async function fetchManifestWithRetry(
  origin: string,
  load: typeof fetchManifest = fetchManifest,
  options: {
    attempts?: number;
    baseDelayMs?: number;
    timeoutMs?: number;
    signal?: AbortSignal;
    log?: (message: string) => void;
  } = {}
): Promise<GoProxyManifest | undefined> {
  const attempts = Math.max(1, options.attempts ?? MANIFEST_ATTEMPTS);
  const timeoutMs = Math.max(1, options.timeoutMs ?? MANIFEST_TIMEOUT_MS);
  let delayMs = Math.max(0, options.baseDelayMs ?? MANIFEST_BASE_DELAY_MS);
  let lastError: unknown;
  for (let attempt = 1; attempt <= attempts; attempt += 1) {
    if (options.signal?.aborted) return undefined;
    try {
      return await load(origin, { timeoutMs, signal: options.signal });
    } catch (error) {
      lastError = error;
      if (attempt === attempts) break;
      await sleep(delayMs, options.signal);
      delayMs = Math.min(delayMs * 2, 1_000);
    }
  }
  options.log?.(`manifest fetch at ${origin} failed: ${errorMessage(lastError)}`);
  return undefined;
}

/** OpenAI-wire tools (what opencode consumes), falling back to Anthropic. */
export function manifestToolSurface(manifest: GoProxyManifest): GoProxyTool[] {
  const openai = manifestTools(manifest, "openai");
  return openai.length > 0 ? openai : manifestTools(manifest, "anthropic");
}

/** Human-readable tool failure for a host tool result. */
function toolFailureText(tool: string, error: unknown, origin: string): string {
  if (error instanceof GoProxyError) {
    if (error.status === 0 || error.code === "UNREACHABLE" || error.code === "TIMEOUT") {
      return `bili: cannot reach the Go proxy at ${origin} (${error.message}) \u2014 start it or set BILLION_CONTEXT_GO_PROXY`;
    }
    return `bili: ${tool} failed: ${error.message}`;
  }
  return `bili: ${tool} failed: ${errorMessage(error)}`;
}

// ---------------------------------------------------------------------------
// Model routing and header stamping
// ---------------------------------------------------------------------------

/**
 * Recover the upstream URL from a URL that may already carry the Go proxy's
 * `/bili/` envelope (possibly from an older origin). Returns undefined for
 * non-model endpoints.
 */
function modelUpstreamURL(rawURL: string): string | undefined {
  let url: URL;
  try {
    url = new URL(rawURL);
  } catch {
    return undefined;
  }
  if (url.protocol !== "http:" && url.protocol !== "https:") return undefined;
  const marker = "/bili/";
  const at = rawURL.indexOf(marker);
  if (at >= 0) {
    const inner = rawURL.slice(at + marker.length);
    if (/^https?:\/\//i.test(inner) && isModelEndpoint(inner)) return inner;
  }
  return isModelEndpoint(rawURL) ? rawURL : undefined;
}

/** Replace the hook's request reference with one pointed at the proxy. */
function replaceRequestTarget(event: V2HttpRequestEvent, target: string): void {
  const old = event.request;
  if (old === undefined || old === null) return;
  if (typeof Request !== "undefined" && old instanceof Request) {
    try {
      event.request = new Request(target, old);
      return;
    } catch {
      // undici refuses to copy a body-bearing Request without explicit duplex.
      try {
        const source = old as unknown as {
          method?: unknown;
          headers?: HeadersInit | null;
          body?: BodyInit | null;
        };
        const init: RequestInit & { duplex?: "half" } = {
          method: typeof source.method === "string" ? source.method : "GET"
        };
        if (source.headers !== undefined && source.headers !== null) init.headers = source.headers;
        if (source.body !== undefined && source.body !== null) {
          init.body = source.body;
          init.duplex = "half";
        }
        event.request = new Request(target, init);
        return;
      } catch {
        // Replacement impossible (exotic body) \u2014 leave the request direct.
        return;
      }
    }
  }
  // Structural hosts may hand a plain `{ url, headers }` object instead of a
  // real fetch Request; mutating its url is enough for them.
  try {
    (old as { url?: unknown }).url = target;
  } catch {
    // Read-only structural object \u2014 the request stays direct.
  }
}

/**
 * Stamp the plugin identity on a V2 request. Never stamps without a session
 * id: the conversation header is what binds the request to ACP state.
 */
function stampV2Headers(event: V2HttpRequestEvent): boolean {
  const sessionID = typeof event.sessionID === "string" ? event.sessionID : "";
  if (sessionID.length === 0) return false;
  const headers = event.request?.headers;
  if (headers === null || headers === undefined || typeof headers.set !== "function") return false;
  for (const [name, value] of Object.entries(pluginHeaders(PLUGIN_AGENT, sessionID, pluginHeaderExtrasFromEnv()))) {
    headers.set(name, value);
  }
  return true;
}

/**
 * Rewrite provider baseURLs to `<origin>/bili/<original base URL>` in place.
 * Only `provider.<id>.options.baseURL` is touched \u2014 the reference adapter also
 * flips `compaction.auto`, but the Go proxy owns no compaction lifecycle, so
 * unrelated config fields are preserved verbatim.
 */
export function rewriteProviderBaseURLs(config: unknown, origin: string): number {
  if (!isObject(config)) return 0;
  const providers = config.provider;
  if (!isObject(providers)) return 0;
  let rewritten = 0;
  for (const provider of Object.values(providers)) {
    if (!isObject(provider)) continue;
    const options = provider.options;
    if (!isObject(options)) continue;
    const baseURL = options.baseURL;
    if (typeof baseURL !== "string" || baseURL.trim().length === 0) continue;
    if (!/^https?:\/\//i.test(baseURL)) continue;
    const next = routeProviderBaseURL(origin, baseURL);
    if (next === baseURL) continue;
    try {
      options.baseURL = next;
      rewritten += 1;
    } catch {
      // A frozen provider record is left untouched; the hook must not throw.
    }
  }
  return rewritten;
}

/** Strip any existing `/bili/` envelope, then wrap with this proxy origin. */
export function routeProviderBaseURL(origin: string, rawURL: string): string {
  const marker = "/bili/";
  const at = rawURL.indexOf(marker);
  let upstream = at >= 0 ? rawURL.slice(at + marker.length) : rawURL;
  // The reference proxy also accepts `/bili/<protocol>/<url>`; a baseURL
  // carried over from it must lose that segment before re-wrapping.
  const slash = upstream.indexOf("/");
  if (slash > 0 && ["anthropic", "openai", "responses", "google"].includes(upstream.slice(0, slash))) {
    upstream = upstream.slice(slash + 1);
  }
  if (!/^https?:\/\//i.test(upstream)) upstream = rawURL;
  // The reference wrapper trims trailing slashes before adding the envelope.
  return routedModelURL(origin, upstream.replace(/\/+$/, ""));
}

/** Stamp V1 `chat.headers` output; an empty/missing session id is a no-op. */
export function stampChatHeaders(
  input: V1ChatHeadersInput,
  output: { headers?: Record<string, string> }
): boolean {
  const sessionID = typeof input?.sessionID === "string" ? input.sessionID : "";
  if (sessionID.length === 0) return false;
  if (output === null || typeof output !== "object") return false;
  let headers = output.headers;
  if (headers === undefined) {
    headers = {};
    output.headers = headers;
  }
  if (headers === null || typeof headers !== "object") return false;
  const setter = (headers as { set?: unknown }).set;
  if (typeof setter === "function") {
    for (const [name, value] of Object.entries(pluginHeaders(PLUGIN_AGENT, sessionID, pluginHeaderExtrasFromEnv()))) {
      (headers as unknown as V2Headers).set(name, value);
    }
    return true;
  }
  Object.assign(headers, pluginHeaders(PLUGIN_AGENT, sessionID, pluginHeaderExtrasFromEnv()));
  return true;
}

// ---------------------------------------------------------------------------
// Tool definitions
// ---------------------------------------------------------------------------

function v2ToolDefinition(
  origin: string,
  tool: GoProxyTool,
  options: ResolvedOptions
): {
  name: string;
  description?: string;
  input: unknown;
  options: { codemode: boolean; permission: string };
  execute: (input: Record<string, unknown>, context: { sessionID: string }) => Promise<{ content: string }>;
} {
  return {
    name: tool.name,
    description: tool.description,
    input: tool.inputSchema,
    options: { codemode: false, permission: "allow" },
    execute: async (input, context) => {
      const sessionID = typeof context?.sessionID === "string" ? context.sessionID : "";
      if (sessionID.length === 0) {
        return { content: `bili: ${tool.name} needs an opencode session id` };
      }
      try {
        const result = await options.forwardTool(origin, {
          conversationId: sessionID,
          tool: tool.name,
          args: input ?? {},
          nativeCaller: true
        });
        return { content: result.result };
      } catch (error) {
        return { content: toolFailureText(tool.name, error, origin) };
      }
    }
  };
}

/** JSON Schema properties as the V1 tool map's `args` record. */
function jsonSchemaArgs(inputSchema: unknown): Record<string, unknown> {
  if (!isObject(inputSchema)) return {};
  const properties = inputSchema.properties;
  if (!isObject(properties)) return {};
  const args: Record<string, unknown> = {};
  for (const [name, schema] of Object.entries(properties)) {
    if (isObject(schema) || typeof schema === "boolean") args[name] = schema;
  }
  return args;
}

function v1ToolDefinition(origin: string, tool: GoProxyTool, options: ResolvedOptions): V1Tool {
  return {
    description: tool.description ?? tool.name,
    args: jsonSchemaArgs(tool.inputSchema),
    execute: async (input, context) => {
      const sessionID = typeof context?.sessionID === "string" ? context.sessionID : "";
      if (sessionID.length === 0) {
        throw new Error(`bili: ${tool.name} needs an opencode session id`);
      }
      try {
        const result = await options.forwardTool(origin, {
          conversationId: sessionID,
          tool: tool.name,
          args: input ?? {},
          nativeCaller: true
        });
        if (result.ok === false) throw new Error(result.result);
        return result.result;
      } catch (error) {
        throw error instanceof Error ? error : new Error(errorMessage(error));
      }
    }
  };
}

// ---------------------------------------------------------------------------
// V2 plugin (opencode 2.x setup API)
// ---------------------------------------------------------------------------

type V2RegistrationOutcome = "registered" | "unsupported" | "failed";

async function registerV2Tools(
  ctx: V2PluginContext,
  origin: string,
  tools: GoProxyTool[],
  options: ResolvedOptions,
  registrations: V2Registration[]
): Promise<V2RegistrationOutcome> {
  const transform = ctx.tool?.transform;
  if (typeof transform !== "function") {
    options.log("host exposes no ctx.tool.transform \u2014 the Go proxy will inject tools on the wire");
    return "unsupported";
  }
  try {
    const registration = await transform((editor) => {
      for (const tool of tools) editor.add(v2ToolDefinition(origin, tool, options));
    });
    if (registration !== undefined && registration !== null) registrations.push(registration);
    return "registered";
  } catch (error) {
    options.log(`native tool registration failed: ${errorMessage(error)}`);
    return "failed";
  }
}

async function setupV2(ctx: V2PluginContext, options: ResolvedOptions): Promise<() => void> {
  const origin = resolveOrigin(options);
  const abort = new AbortController();
  const registrations: V2Registration[] = [];
  let disposed = false;
  let toolsReady = false;
  let retryTimer: ReturnType<typeof setTimeout> | undefined;
  let retryDelayMs = options.retryIntervalMs;

  const clearRetry = (): void => {
    if (retryTimer !== undefined) {
      clearTimeout(retryTimer);
      retryTimer = undefined;
    }
  };

  const handleRequest = async (event: V2HttpRequestEvent): Promise<void> => {
    if (disposed || origin === undefined) return;
    const url = typeof event.request?.url === "string" ? event.request.url : undefined;
    if (url === undefined) return;
    const upstream = modelUpstreamURL(url);
    if (upstream === undefined) return;
    const target = routedModelURL(origin, upstream);
    if (target !== url) replaceRequestTarget(event, target);
    // Hold the identity headers until the native tools are registered: the
    // header flips the Go proxy into plugin mode, which suppresses its own
    // tool injection. Until then traffic stays in proxy mode (compressed).
    if (toolsReady) stampV2Headers(event);
  };

  try {
    const registration = await ctx.session?.hook?.("http.request", handleRequest);
    if (registration !== undefined && registration !== null) registrations.push(registration);
  } catch (error) {
    options.log(`http.request hook registration failed: ${errorMessage(error)}`);
  }

  const scheduleRetry = (): void => {
    if (disposed || origin === undefined || retryTimer !== undefined) return;
    const delay = retryDelayMs;
    retryTimer = setTimeout(() => {
      retryTimer = undefined;
      void attemptRegistration();
    }, delay);
    retryTimer.unref?.();
    retryDelayMs = Math.min(retryDelayMs * 2, MAX_RETRY_INTERVAL_MS);
  };

  const attemptRegistration = async (): Promise<void> => {
    if (disposed || origin === undefined) return;
    const manifest = await fetchManifestWithRetry(origin, options.fetchManifest, {
      attempts: 1,
      timeoutMs: options.manifestTimeoutMs,
      signal: abort.signal,
      log: options.log
    });
    if (disposed) return;
    if (manifest === undefined) {
      scheduleRetry();
      return;
    }
    const tools = manifestToolSurface(manifest);
    if (tools.length === 0) {
      options.log(`manifest at ${origin} advertises no tools`);
      return;
    }
    const outcome = await registerV2Tools(ctx, origin, tools, options, registrations);
    if (disposed || outcome === "unsupported") return;
    if (outcome === "failed") {
      scheduleRetry();
      return;
    }
    toolsReady = true;
    retryDelayMs = options.retryIntervalMs;
    options.log(`registered ${tools.length} native tool(s) from ${origin}`);
  };

  if (origin === undefined) {
    options.log("no Go proxy origin configured \u2014 model traffic stays direct");
  } else {
    const manifest = await fetchManifestWithRetry(origin, options.fetchManifest, {
      attempts: options.manifestAttempts,
      baseDelayMs: options.manifestBaseDelayMs,
      timeoutMs: options.manifestTimeoutMs,
      signal: abort.signal,
      log: options.log
    });
    if (manifest !== undefined && !disposed) {
      const tools = manifestToolSurface(manifest);
      if (tools.length === 0) {
        options.log(`manifest at ${origin} advertises no tools`);
      } else {
        const outcome = await registerV2Tools(ctx, origin, tools, options, registrations);
        if (outcome === "registered") {
          toolsReady = true;
          options.log(`registered ${tools.length} native tool(s) from ${origin}`);
        } else if (outcome === "failed" && !disposed) {
          scheduleRetry();
        }
      }
    } else if (!disposed) {
      scheduleRetry();
    }
  }

  return () => {
    if (disposed) return;
    disposed = true;
    clearRetry();
    abort.abort();
    for (const registration of registrations) {
      try {
        void registration.dispose?.();
      } catch {
        // A host teardown must never throw back into opencode.
      }
    }
  };
}

// ---------------------------------------------------------------------------
// V1 plugin (opencode 1.x server API)
// ---------------------------------------------------------------------------

async function serverV1(options: ResolvedOptions): Promise<V1Hooks> {
  const origin = resolveOrigin(options);
  let toolsReady = false;
  let retryTimer: ReturnType<typeof setTimeout> | undefined;
  let retryDelayMs = options.retryIntervalMs;

  const hooks: V1Hooks = {
    config: async (config: V1Config): Promise<void> => {
      if (origin === undefined) return;
      try {
        const count = rewriteProviderBaseURLs(config, origin);
        if (count > 0) options.log(`rewrote ${count} provider baseURL(s) -> ${origin}/bili/`);
      } catch (error) {
        // A malformed config must never break opencode startup; leave it alone.
        options.log(`provider baseURL rewrite skipped: ${errorMessage(error)}`);
      }
    },
    "chat.headers": async (input, output): Promise<void> => {
      // Same ownership gate as the V2 lane: stamp only once native tools are
      // live, and never without an opencode session id.
      if (origin === undefined || !toolsReady) return;
      stampChatHeaders(input, output);
    }
  };

  const applyManifest = (manifest: GoProxyManifest): boolean => {
    const tools = manifestToolSurface(manifest);
    if (tools.length === 0) {
      options.log(`manifest at ${origin} advertises no tools`);
      return false;
    }
    if (hooks.tool === undefined) hooks.tool = {};
    for (const tool of tools) hooks.tool[tool.name] = v1ToolDefinition(origin ?? "", tool, options);
    toolsReady = true;
    retryDelayMs = options.retryIntervalMs;
    options.log(`registered ${tools.length} native tool(s) from ${origin}`);
    return true;
  };

  const scheduleRetry = (): void => {
    if (origin === undefined || retryTimer !== undefined) return;
    const delay = retryDelayMs;
    retryTimer = setTimeout(() => {
      retryTimer = undefined;
      void attemptRegistration();
    }, delay);
    retryTimer.unref?.();
    retryDelayMs = Math.min(retryDelayMs * 2, MAX_RETRY_INTERVAL_MS);
  };

  const attemptRegistration = async (): Promise<void> => {
    if (origin === undefined) return;
    const manifest = await fetchManifestWithRetry(origin, options.fetchManifest, {
      attempts: 1,
      timeoutMs: options.manifestTimeoutMs,
      log: options.log
    });
    if (manifest === undefined) {
      scheduleRetry();
      return;
    }
    if (!applyManifest(manifest)) return;
  };

  if (origin !== undefined) {
    const manifest = await fetchManifestWithRetry(origin, options.fetchManifest, {
      attempts: options.manifestAttempts,
      baseDelayMs: options.manifestBaseDelayMs,
      timeoutMs: options.manifestTimeoutMs,
      log: options.log
    });
    if (manifest !== undefined) {
      if (!applyManifest(manifest)) return hooks;
    } else {
      scheduleRetry();
    }
  }
  return hooks;
}

// ---------------------------------------------------------------------------
// Plugin export
// ---------------------------------------------------------------------------

/** Build a plugin object with injectable proxy clients (tests/embedding). */
export function createOpencodeNativePlugin(options: OpencodeAdapterOptions = {}): OpencodePlugin {
  const resolved = resolveOptions(options);
  return {
    id: PLUGIN_ID,
    setup: (ctx: V2PluginContext) => setupV2(ctx, resolved),
    server: (ctx?: V1PluginContext) => {
      void ctx;
      return serverV1(resolved);
    }
  };
}

const plugin = createOpencodeNativePlugin();

/** V2 setup export, also reachable through the default plugin object. */
export const setup = plugin.setup;
/** V1 server export, also reachable through the default plugin object. */
export const server = plugin.server;

export default plugin;