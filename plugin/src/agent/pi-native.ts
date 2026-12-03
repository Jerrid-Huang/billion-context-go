// Native pi adapter for the Go billion-context proxy.
//
// Host API shape copied from billion-context 0.1.216 (the reference TypeScript
// package), src/agent/pi-native.ts + src/agent/pi.ts: a default-exported
// createBiliPlugin() extension factory whose host object is pi's ExtensionAPI
// (on/registerTool; optional registerProvider/setModel). The reference targets
// pi 0.99.1; the event shapes also match the locally installed
// @earendil-works/pi-coding-agent 0.83.0 type declarations
// (dist/core/extensions/types.d.ts): before_provider_headers receives a
// mutable headers record, before_provider_request receives the request payload.
//
// This is the ATTACH-ONLY Go equivalent. It never spawns, rotates or stops a
// proxy: it resolves an already-running Go proxy origin, fetches the manifest
// with retry/backoff, registers the advertised tools as native pi tools, and
// routes model traffic through <origin>/bili/<upstream>. pi exposes no hook
// that can rewrite the live provider base URL (the header hook only receives
// headers; the request hook only receives the payload), so routing uses the
// shared fetch rewrite, exactly as the reference native adapter installs its
// fetch intercept.

import {
  fetchManifest,
  forwardTool,
  manifestTools,
  pluginHeaderExtrasFromEnv,
  pluginHeaders,
  resolveProxyOrigin,
  type PluginHeaderExtras
} from "../core.js";
import { installFetchRewrite } from "../fetch-rewrite.js";
import type { GoProxyTool } from "../protocol.js";

/** Host model facts for the Go proxy. The window is honored only when the
 *  stamped model matches the request body's model (a "provider/model" suffix
 *  match is accepted), so model and window travel together. */
function modelExtrasOf(ctx: PiContext | undefined): PluginHeaderExtras {
  const extras: PluginHeaderExtras = { ...pluginHeaderExtrasFromEnv() };
  const model = ctx?.model?.id;
  const window = ctx?.model?.contextWindow;
  const maxOutput = ctx?.model?.maxTokens;
  if (typeof model === "string" && model.length > 0) extras.model = model;
  if (typeof window === "number" && Number.isFinite(window) && window > 0) extras.contextWindow = String(Math.floor(window));
  if (typeof maxOutput === "number" && Number.isFinite(maxOutput) && maxOutput > 0) extras.maxOutput = String(Math.floor(maxOutput));
  return extras;
}

export type PiContext = {
  sessionManager?: { getSessionId?: () => string } | undefined;
  model?: {
    contextWindow?: number;
    baseUrl?: string;
    provider?: string;
    id?: string;
    api?: string;
    maxTokens?: number;
    [key: string]: unknown;
  } | undefined;
};

export type PiToolResult = {
  content: Array<{ type: "text"; text: string }>;
  isError?: boolean;
  details?: unknown;
};

export type PiToolDefinition = {
  name: string;
  description?: string;
  parameters: unknown;
  /** omp 17.x only mounts tools without this under xd:// devices. */
  loadMode?: string;
  execute: (
    toolCallId: string,
    params: Record<string, unknown>,
    signal: AbortSignal | undefined,
    onUpdate: ((update: unknown) => void) | undefined,
    ctx: PiContext
  ) => Promise<PiToolResult>;
};

export type PiExtensionAPI = {
  on: (event: string, handler: (event: unknown, ctx: PiContext) => unknown) => void;
  registerTool: (tool: PiToolDefinition) => void;
  registerCommand?: (name: string, options: { description?: string; handler: (args: string, ctx: PiContext) => void | Promise<void> }) => void;
  registerProvider?: (name: string, config: { baseUrl: string }) => void;
  setModel?: (model: Record<string, unknown> & { baseUrl?: string }) => Promise<boolean | void> | boolean | void;
};

export type BiliPluginOptions = {
  /** Base retry delay for manifest fetches; doubles per failure, capped. */
  retryIntervalMs?: number;
};

const DEFAULT_RETRY_INTERVAL_MS = 10_000;
const MAX_RETRY_INTERVAL_MS = 120_000;

function errorMessage(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

function sessionIdOf(ctx: PiContext | undefined): string | undefined {
  try {
    const sid = ctx?.sessionManager?.getSessionId?.();
    return typeof sid === "string" && sid.length > 0 ? sid : undefined;
  } catch {
    return undefined;
  }
}

function currentOrigin(): string | undefined {
  try {
    return resolveProxyOrigin();
  } catch {
    return undefined;
  }
}

function errorResult(message: string): PiToolResult {
  return { content: [{ type: "text", text: message }], isError: true };
}

/** The pi/omp extension entry factory shared by both native adapters. */
export function createBiliPlugin(agentOverride?: string, opts?: BiliPluginOptions): (pi: PiExtensionAPI) => void {
  return function biliPlugin(pi: PiExtensionAPI): void {
    const agent = agentOverride ?? "pi";
    const baseRetryMs = Math.max(1, opts?.retryIntervalMs ?? DEFAULT_RETRY_INTERVAL_MS);
    const registeredNames = new Set<string>();
    let toolsReady = false;
    let pending: Promise<void> | undefined;
    let retryAt = 0;
    let retryDelayMs = baseRetryMs;
    let retryTimer: ReturnType<typeof setTimeout> | undefined;
    let conversationId: string | undefined;

    const log = (message: string): void => {
      console.error(`bili-plugin(${agent}): ${message}`);
    };

    const rememberConversation = (ctx: PiContext | undefined): string | undefined => {
      const sid = sessionIdOf(ctx);
      if (sid !== undefined) conversationId = sid;
      return sid;
    };

    const toolDefinition = (tool: GoProxyTool): PiToolDefinition => ({
      name: tool.name,
      description: tool.description,
      parameters: tool.inputSchema,
      loadMode: "essential",
      execute: async (toolCallId, params, signal, _onUpdate, ctx) => {
        const sid = sessionIdOf(ctx);
        if (sid === undefined) {
          return errorResult(`bili tool error: ${tool.name} needs a host session id`);
        }
        const origin = currentOrigin();
        if (origin === undefined) {
          return errorResult("bili tool error: no Go proxy origin configured");
        }
        try {
          const output = await forwardTool(
            origin,
            { conversationId: sid, tool: tool.name, args: params, toolCallId, nativeCaller: true },
            { signal }
          );
          const details = output.outcome === undefined && output.blocksCreated === undefined
            ? undefined
            : { outcome: output.outcome, blocksCreated: output.blocksCreated };
          if (output.ok === false || output.outcome === "refused" || output.outcome === "failure") {
            return { content: [{ type: "text", text: output.result }], isError: true, details };
          }
          return { content: [{ type: "text", text: output.result }], details };
        } catch (error) {
          return errorResult(`bili tool error: ${errorMessage(error)}`);
        }
      }
    });

    const scheduleRetry = (): void => {
      if (retryTimer !== undefined) return;
      const delay = Math.max(0, retryAt - Date.now());
      retryTimer = setTimeout(() => {
        retryTimer = undefined;
        void ensureRegistered();
      }, delay);
      retryTimer.unref?.();
    };

    const ensureRegistered = async (ctx?: PiContext): Promise<void> => {
      rememberConversation(ctx);
      if (toolsReady) return;
      if (pending !== undefined) return pending;
      if (Date.now() < retryAt) {
        scheduleRetry();
        return;
      }
      const attempt = (async () => {
        try {
          const origin = currentOrigin();
          if (origin === undefined) throw new Error("no Go proxy origin configured");
          const manifest = await fetchManifest(origin);
          const advertised = manifestTools(manifest, "anthropic");
          let registered = 0;
          for (const tool of advertised) {
            if (registeredNames.has(tool.name)) {
              registered += 1;
              continue;
            }
            try {
              pi.registerTool(toolDefinition(tool));
            } catch (error) {
              // A repeated factory load may already own the name; adopt it
              // instead of retrying the manifest forever.
              if (!errorMessage(error).toLowerCase().includes("already registered")) throw error;
            }
            registeredNames.add(tool.name);
            registered += 1;
          }
          toolsReady = advertised.length > 0;
          retryDelayMs = baseRetryMs;
          retryAt = 0;
          console.error(`[bili-go-native] registered ${registered} tool(s) from ${origin}`);
          if (retryTimer !== undefined) {
            clearTimeout(retryTimer);
            retryTimer = undefined;
          }
        } catch (error) {
          retryAt = Date.now() + retryDelayMs;
          const delayText = retryDelayMs >= 1000 ? `${Math.round(retryDelayMs / 1000)}s` : `${retryDelayMs}ms`;
          log(`manifest fetch failed: ${errorMessage(error)} \u2014 retrying in ${delayText}`);
          retryDelayMs = Math.min(retryDelayMs * 2, MAX_RETRY_INTERVAL_MS);
          scheduleRetry();
        }
      })();
      pending = attempt;
      try {
        await attempt;
      } finally {
        if (pending === attempt) pending = undefined;
      }
    };

    // Tools are session-independent; register as soon as the proxy answers.
    void ensureRegistered();

    let lastModelExtras: PluginHeaderExtras = pluginHeaderExtrasFromEnv();
    pi.on("session_start", (_event, ctx) => {
      lastModelExtras = modelExtrasOf(ctx);
      void ensureRegistered(ctx);
    });
    pi.on("before_agent_start", async (_event, ctx) => {
      lastModelExtras = modelExtrasOf(ctx);
      await ensureRegistered(ctx);
    });
    // pi's per-request header seam. Ownership is claimed only once the tools
    // are actually registered, and never without a host session id.
    pi.on("before_provider_headers", async (event, ctx) => {
      try {
        await ensureRegistered(ctx);
        if (!toolsReady) return;
        const sid = sessionIdOf(ctx);
        if (sid === undefined) return;
        const headers = (event as { headers?: Record<string, string> } | undefined)?.headers;
        if (headers === undefined || headers === null || typeof headers !== "object") return;
        Object.assign(headers, pluginHeaders(agent, sid, modelExtrasOf(ctx)));
      } catch (error) {
        log(`header stamp skipped: ${errorMessage(error)}`);
      }
    });
    // Retry driver for hosts that do not emit header events (omp).
    pi.on("before_provider_request", async (_event, ctx) => {
      try {
        await ensureRegistered(ctx);
      } catch (error) {
        log(`tool registration failed: ${errorMessage(error)}`);
      }
      return undefined;
    });

    // Both hosts route model traffic at the fetch layer: the reference native
    // adapters patch globalThis.fetch, and the Go proxy accepts
    // <origin>/bili/<full upstream URL>. omp never emits before_provider_headers,
    // so its fetch layer also stamps the identity headers from the session id
    // recorded by before_provider_request/session_start.
    installFetchRewrite({
      origin: currentOrigin,
      headers: () => {
        if (agent !== "omp" || !toolsReady || conversationId === undefined) return undefined;
        return pluginHeaders(agent, conversationId, lastModelExtras);
      }
    });
  };
}

export default createBiliPlugin();

// Kept for parity with the reference pi-native entry, which re-exports the
// shared status probe from its factory module.
export { fetchStatus } from "../core.js";