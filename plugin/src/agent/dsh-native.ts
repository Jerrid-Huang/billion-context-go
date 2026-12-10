// Thin dsh (deepseek-harness) cordis plugin for the Go billion-context proxy.
//
// The Go proxy is ATTACH-ONLY: this module never spawns, rotates or
// health-manages a proxy process. It only owns the two host-side surfaces a
// thin adapter needs:
//   1. register the proxy's manifest tools (compress/decompress/acp_status/...)
//      into dsh's native tool registry, retrying the manifest fetch in the
//      background until it succeeds;
//   2. install the shared global-fetch rewrite so model-API requests reach
//      `<origin>/bili/<upstream>` and carry the dsh plugin identity headers.
//
// Everything the reference adapter wraps around a launcher (spawn/rotation,
// fork/incremental turns, recall, compaction gate, session naming, runtime
// info, watcher) is intentionally absent: the Go store exposes no endpoints
// for it and attach-only mode has no process to supervise.
//
// Host API used here is modelled as local structural types (no @deepseek
// imports):
//   - ctx.tools.register(definition) registers one native tool; the
//     definition shape below is what dsh's tool registry projects onto the
//     wire (parameters are JSON Schema, output renders a plain string);
//   - ctx.agents.currentInitiator() is dsh's AsyncLocalStorage attribution
//     for the request currently on the stack; it must be read synchronously
//     at request time, because the ambient agent changes between turns;
//   - ctx.effect(setup, label) is cordis's lifecycle hook: `setup` runs now
//     and may return a disposer that cordis invokes when this plugin context
//     deactivates. When the host has no effect hook, apply() returns the
//     disposer itself \u2014 the caller must keep it and invoke it on shutdown.

import {
  fetchManifest,
  forwardTool,
  GoProxyError,
  manifestTools,
  modelFromBody,
  pluginHeaderExtrasFromEnv,
  pluginHeaders,
  resolveProxyOrigin
} from "../core.js";
import type { GoProxyManifest, GoProxyTool } from "../protocol.js";
import { installFetchRewrite } from "../fetch-rewrite.js";
import { installImageBudgetSkip } from "./image-budget-skip.js";
import { installImageOffloadSwitch } from "./image-offload-switch.js";

export const name = "bili-go-native";
export const inject = ["tools", "agents"];

/**
 * Settings schema for this plugin entry.
 *
 * schemastery is not resolvable from the plugin package (it ships inside the
 * host install), so the schema is the small Standard-Schema surface the host
 * actually consumes: cordis validates the entry config through
 * `Config["~standard"].validate`, and dsh-settings renders the form from
 * `toJSON()` plus the `meta.volatile` flags. Keeping those two contracts is
 * enough for the settings page; nothing here re-implements schemastery.
 */
const imageBudgetSkipField = {
  type: "boolean",
  meta: { default: true, volatile: true },
  default: true
};

export const Config = {
  type: "object",
  meta: { default: {} },
  dict: { imageBudgetSkip: imageBudgetSkipField },
  toJSON(): unknown {
    return {
      uid: 3,
      refs: {
        2: { type: "boolean", meta: { default: true, volatile: true } },
        3: { type: "object", meta: { default: {} }, dict: { imageBudgetSkip: 2 } }
      },
      type: "object",
      meta: { default: {} },
      dict: { imageBudgetSkip: 2 }
    };
  },
  "~standard": {
    version: 1,
    vendor: "bili-go-native",
    validate(value: unknown) {
      const input = (value ?? {}) as Record<string, unknown>;
      const raw = input.imageBudgetSkip;
      return { value: { imageBudgetSkip: raw === undefined ? true : Boolean(raw) } };
    }
  }
};

/** The entry config this plugin reads; every field is optional at runtime. */
export type BiliGoConfig = { imageBudgetSkip?: boolean };

/** Fixed retry wall for the initial manifest fetch (attach-only: the proxy
 *  may simply not be started yet). */
const RETRY_INTERVAL_MS = 10_000;

/** How often a proxy-mode attachment re-reads the manifest, so a hot switch to
 *  agent mode registers the tools without restarting the harness. */
const MODE_POLL_MS = 5_000;

export type DshAgent = {
  session?:
    | {
        id?: unknown;
        /** dsh exposes the live request header config here; the reference
         *  adapter reads provider/model from it (#2381). */
        requestHeader?: () => { config?: { provider?: unknown; model?: unknown } } | undefined;
      }
    | undefined;
};

export type DshToolExecution = {
  agent?: DshAgent | undefined;
  signal?: AbortSignal | undefined;
};

export type DshToolResultPart = { type: string; text: string };

export type DshToolDefinition = {
  name: string;
  description: string;
  parameters: unknown;
  output: {
    schema: unknown;
    render: (args: unknown, value: unknown) => DshToolResultPart[];
  };
  execute: (args: Record<string, unknown>, exec: DshToolExecution) => Promise<unknown>;
};

export type DshModelInfo = {
  context?: { contextWindow?: number };
  defaultMaxTokens?: number;
};

export type DshLlm = {
  resolveModelInfo?: (provider: string, model: string, signal?: AbortSignal) => Promise<DshModelInfo | undefined>;
};

export type DshDefaultModel = {
  currentSelection?: () => { provider?: unknown; model?: unknown } | undefined;
};

export type DshPluginContext = {
  tools: { register: (definition: DshToolDefinition) => unknown };
  agents?: { currentInitiator?: () => DshAgent | undefined };
  /** dsh's model registry. Used only to stamp the context window the Go proxy
   *  sizes compression against; absence simply falls back to the proxy's
   *  configured limit. Cordis only exposes these services inside a dynamic
   *  inject, so apply() binds them that way and never requires them for boot. */
  llm?: DshLlm;
  agentDefaultModel?: DshDefaultModel;
  /** Cordis dynamic injection: the callback runs once the services are live,
   *  and a missing service must not block this plugin (the reference adapter
   *  uses the same discipline, #955). */
  inject?: (deps: string[], callback: (sub: Record<string, unknown>) => void) => unknown;
  /** Optional service lookup that does not require inject. */
  get?: (name: string) => unknown;
  /** Cordis lifecycle hook: runs `setup` now and disposes its return value
   *  when the plugin context is torn down. */
  effect?: (setup: () => void | (() => void), label?: string) => void;
};

export type DshPluginCleanup = () => void;

function messageOf(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

function sessionIdOf(agent: DshAgent | undefined): string | undefined {
  const id = agent?.session?.id;
  return typeof id === "string" && id.length > 0 ? id : undefined;
}

/** Read dsh's ambient attribution. A disposed/closing agent scope can throw;
 *  treat that as "no attribution" so the request stays unstamped (wire mode)
 *  instead of failing the model turn. */
function currentInitiatorId(ctx: DshPluginContext): string | undefined {
  try {
    return sessionIdOf(ctx.agents?.currentInitiator?.());
  } catch {
    return undefined;
  }
}

function resolveConversationId(ctx: DshPluginContext, exec: DshToolExecution | undefined, toolName: string): string {
  const direct = sessionIdOf(exec?.agent);
  if (direct !== undefined) return direct;
  const ambient = currentInitiatorId(ctx);
  if (ambient !== undefined) return ambient;
  throw new Error(
    `bili: tool ${toolName} cannot resolve the dsh conversation id \u2014 ` +
      "neither exec.agent.session.id nor agents.currentInitiator().session.id is available"
  );
}

/** One manifest tool rendered in the dsh definition shape. `parameters`
 *  passes the manifest's real JSON Schema through verbatim; `output` renders
 *  the proxy's plain-string result as a single text part. */
function toolDefinition(ctx: DshPluginContext, origin: string, tool: GoProxyTool): DshToolDefinition {
  return {
    name: tool.name,
    description: tool.description ?? "",
    parameters: tool.inputSchema,
    output: {
      schema: { type: "string" },
      render: (_args, value) => [
        { type: "text", text: typeof value === "string" ? value : String(value ?? "") }
      ]
    },
    execute: async (args, exec) => {
      const conversationId = resolveConversationId(ctx, exec, tool.name);
      try {
        const result = await forwardTool(
          origin,
          { conversationId, tool: tool.name, args: args ?? {} },
          { signal: exec?.signal }
        );
        return result.result;
      } catch (error) {
        // The host renders a thrown Error as a tool failure; surface the
        // proxy's human-readable explanation, not the raw wire error.
        if (error instanceof GoProxyError) throw new Error(error.message);
        throw error;
      }
    }
  };
}

/** Register every anthropic-wire manifest tool. A duplicate name (a
 *  re-applied context whose registrations are already live) is adopted
 *  rather than treated as a failure that would retry forever. */
function registerManifestTools(ctx: DshPluginContext, origin: string, manifest: GoProxyManifest): number {
  // Attach-only. Proxy mode owns the whole tool surface: the proxy injects the
  // four ACP declarations into every upstream request and intercepts the calls
  // in the model's response, so the host must not register them, must not
  // expose run_code bindings for them, and must never execute them. The plugin's
  // only jobs are rewriting the model request to the proxy and stamping the
  // x-bili-plugin-* headers.
  if (!manifest.toolEndpoint) return 0;
  let registered = 0;
  for (const tool of manifestTools(manifest, "anthropic")) {
    try {
      ctx.tools.register(toolDefinition(ctx, origin, tool));
      registered += 1;
    } catch (error) {
      if (!messageOf(error).includes("already registered")) throw error;
      registered += 1;
    }
  }
  return registered;
}

function sleep(ms: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve) => {
    if (signal.aborted) {
      resolve();
      return;
    }
    const done = (): void => {
      clearTimeout(timer);
      signal.removeEventListener("abort", done);
      resolve();
    };
    const timer = setTimeout(done, ms);
    timer.unref?.();
    signal.addEventListener("abort", done, { once: true });
  });
}

/**
 * Attach the Go proxy to the dsh host: register its tools and route model
 * traffic through it. The first manifest attempt runs before apply() resolves;
 * if the proxy is not up yet, the same attempt keeps retrying in the
 * background every RETRY_INTERVAL_MS.
 *
 * Lifetime: when `ctx.effect` exists the fetch rewrite is disposed with the
 * plugin context. Otherwise apply() RETURNS the disposer \u2014 the host (or test)
 * must call it to restore `globalThis.fetch` and stop the retry loop.
 */
export async function apply(ctx: DshPluginContext, config?: BiliGoConfig): Promise<DshPluginCleanup | void> {
  const origin = resolveProxyOrigin();
  const abort = new AbortController();
  let active = true;
  let toolsReady = false;

  const registerOnce = async (): Promise<number> => {
    const manifest = await fetchManifest(origin, { signal: abort.signal });
    if (!active) return 0;
    const count = registerManifestTools(ctx, origin, manifest);
    if (!active) return count;
    toolsReady = true;
    const mode = manifest.mode === "agent" ? "agent" : "proxy";
    console.error(
      `[bili-go-native] registered ${count} tool(s) from ${origin} (mode=${mode})` +
        (mode === "agent" ? `; the harness executes them via ${manifest.toolEndpoint ?? "/__bili/plugin/tool"}` : "")
    );
    return count;
  };

  // Proxy mode registers nothing (the proxy owns the tool loop there), so keep
  // reading the manifest: /__bili/mode switching the proxy to agent mode then
  // registers the tools in this live harness instead of needing a restart.
  let watchTimer: ReturnType<typeof setInterval> | undefined;
  const watchForAgentMode = (): void => {
    if (!active || watchTimer !== undefined) return;
    const poll = async (): Promise<void> => {
      if (!active) return;
      try {
        const manifest = await fetchManifest(origin, { signal: abort.signal });
        if (!active || !manifest.toolEndpoint) return;
        const count = registerManifestTools(ctx, origin, manifest);
        if (!active) return;
        console.error(`[bili-go-native] mode switched to agent: registered ${count} tool(s) from ${origin}`);
        if (watchTimer !== undefined) {
          clearInterval(watchTimer);
          watchTimer = undefined;
        }
      } catch {
        // The proxy may be restarting; keep watching until it answers.
      }
    };
    watchTimer = setInterval(() => { void poll(); }, MODE_POLL_MS);
    watchTimer.unref?.();
  };

  const logRegistrationFailure = (error: unknown): void => {
    console.error(
      `[bili-go-native] manifest fetch/registration at ${origin} failed: ${messageOf(error)} \u2014 retrying in ${RETRY_INTERVAL_MS / 1000}s`
    );
  };

  const retryInBackground = async (): Promise<void> => {
    for (;;) {
      await sleep(RETRY_INTERVAL_MS, abort.signal);
      if (!active) return;
      try {
        if ((await registerOnce()) === 0) watchForAgentMode();
        return;
      } catch (error) {
        if (!active) return;
        logRegistrationFailure(error);
      }
    }
  };

  // Operator switch: who handles dsh's client-side IMAGE_OFFLOAD_REQUIRED
  // (see image-offload-switch.ts). Registered before the manifest fetch so an
  // interception applies even while the proxy is down.
  installImageOffloadSwitch(ctx as unknown as Parameters<typeof installImageOffloadSwitch>[0]);

  // The cheaper alternative to intercepting the offload: raise the client-side
  // image budget so the size check that raises IMAGE_OFFLOAD_REQUIRED never
  // fires (see image-budget-skip.ts). It writes the volatile limits of the
  // llm-pi-ai routes through the settings service, so the running adapter picks
  // them up without a restart.
  if (config?.imageBudgetSkip !== false) {
    installImageBudgetSkip(ctx as unknown as Parameters<typeof installImageBudgetSkip>[0]);
  }

  // First attempt runs before apply() resolves so a host that is already up
  // has its tools at boot; failures fall back to the 10s background retry.
  try {
    if ((await registerOnce()) === 0) watchForAgentMode();
  } catch (error) {
    if (active) {
      logRegistrationFailure(error);
      void retryInBackground();
    }
  }

  // Bind the model services when the host exposes them. A direct `ctx.llm`
  // read throws on a real cordis context that did not inject "llm", so the
  // dynamic inject is the primary path and the guarded property read only
  // serves plain test hosts.
  let injectedLlm: DshLlm | undefined;
  let injectedDefaultModel: DshDefaultModel | undefined;
  if (typeof ctx.inject === "function") {
    try {
      ctx.inject(["llm", "agentDefaultModel"], (sub) => {
        injectedLlm = sub.llm as DshLlm | undefined;
        injectedDefaultModel = sub.agentDefaultModel as DshDefaultModel | undefined;
      });
    } catch {
      // services unavailable on this dsh build: the proxy keeps its own limit
    }
  }
  const llmService = (): DshLlm | undefined => {
    if (injectedLlm !== undefined) return injectedLlm;
    try {
      return ctx.llm;
    } catch {
      return undefined;
    }
  };
  const defaultModelService = (): DshDefaultModel | undefined => {
    if (injectedDefaultModel !== undefined) return injectedDefaultModel;
    try {
      return ctx.agentDefaultModel;
    } catch {
      return undefined;
    }
  };

  // Model facts for the Go proxy: the window only takes effect when the
  // stamped model matches the request body's model (a "provider/model"
  // suffix match is accepted), so both headers travel together.
  const modelInfo = new Map<string, { contextWindow?: number; maxOutput?: number }>();
  const modelInfoPending = new Set<string>();
  const bareModel = (model: string): string => {
    const slash = model.lastIndexOf("/");
    return slash >= 0 ? model.slice(slash + 1) : model;
  };
  const cachedModelInfo = (model: string | undefined) => {
    if (model === undefined) return undefined;
    return modelInfo.get(model) ?? modelInfo.get(bareModel(model));
  };
  /** Ask dsh's registry for the window/max-output once per model. Never
   *  awaited on the request path: the first turn rides the proxy's configured
   *  limit and later turns get the host's real numbers. */
  /** Provider/model the host is currently using: the session's live request
   *  header first, the global default selection as fallback (#2381). Every
   *  miss is non-fatal \u2014 the proxy just keeps its configured limit. */
  const modelTarget = (): { provider?: string; model?: string } => {
    try {
      const header = ctx.agents?.currentInitiator?.()?.session?.requestHeader?.();
      const config = header?.config;
      if (typeof config?.provider === "string" || typeof config?.model === "string") {
        return {
          ...(typeof config?.provider === "string" ? { provider: config.provider } : {}),
          ...(typeof config?.model === "string" ? { model: config.model } : {})
        };
      }
    } catch {
      // disposed scope: fall through to the global default
    }
    try {
      const selection = defaultModelService()?.currentSelection?.();
      return {
        ...(typeof selection?.provider === "string" ? { provider: selection.provider } : {}),
        ...(typeof selection?.model === "string" ? { model: selection.model } : {})
      };
    } catch {
      return {};
    }
  };

  const refreshModelInfo = (model: string | undefined): void => {
    if (model === undefined || modelInfo.has(model) || modelInfoPending.has(model)) return;
    const llm = llmService();
    const resolve = llm?.resolveModelInfo;
    if (typeof resolve !== "function") return;
    const provider = modelTarget().provider ?? process.env.BILI_GO_PROVIDER ?? "";
    modelInfoPending.add(model);
    void resolve
      .call(llm, provider, model)
      .then((info) => {
        const contextWindow = typeof info?.context?.contextWindow === "number" && info.context.contextWindow > 0 ? Math.floor(info.context.contextWindow) : undefined;
        const maxOutput = typeof info?.defaultMaxTokens === "number" && info.defaultMaxTokens > 0 ? Math.floor(info.defaultMaxTokens) : undefined;
        if (contextWindow === undefined && maxOutput === undefined) return;
        modelInfo.set(model, { contextWindow, maxOutput });
      })
      .catch(() => {
        // A registry miss is not an error for us: the proxy keeps its own limit.
      })
      .finally(() => {
        modelInfoPending.delete(model);
      });
  };

  const restore = installFetchRewrite({
    // Route model traffic through the proxy for the whole active lifetime:
    // before the local tools exist the proxy serves wire mode, which is
    // still better than bypassing compression entirely.
    origin: () => (active ? origin : undefined),
    headers: (_url, init) => {
      // Hold plugin headers until the tools are registered: the headers
      // flip the Go proxy into plugin mode, which suppresses its own tool
      // injection \u2014 stamping first would send a tool-less request.
      if (!active || !toolsReady) return undefined;
      const conversationId = currentInitiatorId(ctx);
      if (conversationId === undefined) return undefined;
      const model = modelFromBody(init?.body) ?? modelTarget().model;
      refreshModelInfo(model);
      const info = cachedModelInfo(model);
      const extras = {
        ...pluginHeaderExtrasFromEnv(),
        ...(model !== undefined ? { model } : {}),
        ...(info?.contextWindow !== undefined ? { contextWindow: String(info.contextWindow) } : {}),
        ...(info?.maxOutput !== undefined ? { maxOutput: String(info.maxOutput) } : {})
      };
      return pluginHeaders("dsh", conversationId, extras);
    }
  });

  let disposed = false;
  const dispose: DshPluginCleanup = () => {
    if (disposed) return;
    disposed = true;
    active = false;
    abort.abort();
    if (watchTimer !== undefined) {
      clearInterval(watchTimer);
      watchTimer = undefined;
    }
    restore();
  };

  if (typeof ctx.effect === "function") {
    // cordis runs the setup callback immediately and keeps its return value
    // as the teardown disposer.
    ctx.effect(() => dispose, "bili-go-native: fetch rewrite");
    return;
  }
  return dispose;
}