// Wire types for the Go billion-context proxy's cooperative plugin protocol.
// The Go proxy is attach-only: a plugin never spawns it, so these types model
// only the manifest / tool / status surface the proxy actually implements.

/** One tool declaration as the proxy serves it, normalized to the Anthropic shape. */
export type GoProxyTool = {
  name: string;
  description?: string;
  inputSchema: unknown;
};

/** Raw manifest tool entry; anthropic/Responses entries are flat, OpenAI nested. */
export type ManifestToolEntry = {
  name?: string;
  description?: string;
  input_schema?: unknown;
  parameters?: unknown;
  function?: {
    name?: string;
    description?: string;
    parameters?: unknown;
  };
};

/** GET /__bili/plugin/manifest. Go serves protocolVersion 1 or 2 with an empty
 *  capabilities object: there is no fork, snapshot, incremental-turn or
 *  external-summary support in the Go store.
 *
 *  mode is "proxy" when the proxy intercepts the ACP tools in its own wire
 *  lanes (the host must not register them) and "agent" when the host owns the
 *  tool loop: the manifest then advertises toolEndpoint and the host forwards
 *  each call to it. */
export type GoProxyManifest = {
  ok?: boolean;
  protocolVersion: number;
  mode?: "proxy" | "agent";
  toolRetentionMs?: number;
  proxy: string;
  version: string;
  commit?: string;
  toolNames: string[];
  tools: {
    anthropic?: ManifestToolEntry[];
    openai?: ManifestToolEntry[];
    responses?: ManifestToolEntry[];
  };
  headers?: Record<string, string>;
  toolEndpoint?: string;
  statusEndpoint?: string;
  runtimeInfoEndpoint?: string;
  capabilities?: Record<string, unknown>;
};

export type ForwardToolRequest = {
  conversationId: string;
  tool: string;
  args?: unknown;
  /** Optional fork/asynchronous revision guard; Go accepts and validates it. */
  expectedRevision?: string;
  /** Host-native tool-call id; the Go proxy uses it as the ACP call id. */
  toolCallId?: string;
  /** Marks the conversation id as host-stamped rather than model-transcribed. */
  nativeCaller?: boolean;
};

/** POST /__bili/plugin/tool. Go answers {ok, tool, conversationId, result}
 *  only \u2014 the reference proxy's outcome/blocksCreated fields are optional. */
export type ForwardToolResult = {
  ok: boolean;
  tool?: string;
  conversationId?: string;
  result: string;
  outcome?: "committed" | "partial" | "refused" | "success" | "failure";
  blocksCreated?: number;
};

export type ProxyStatus = {
  ok: boolean;
  version?: string;
  conversationId?: string;
  sessionId?: string;
  phase?: string;
  lane?: string;
  contextLimit?: number;
  messages?: number;
  sourceMessages?: number;
  [key: string]: unknown;
};

/** Header names are served by the manifest but stable across Go builds. */
export const PLUGIN_HEADERS = {
  agent: "x-bili-plugin",
  conversation: "x-bili-plugin-conversation",
  contextWindow: "x-bili-plugin-context-window",
  maxOutput: "x-bili-plugin-max-output",
  model: "x-bili-plugin-model",
  instructionsMutable: "x-bili-plugin-instructions-mutable",
  compression: "x-bili-plugin-compression"
} as const;
