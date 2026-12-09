// Image-offload interception switch.
//
// dsh's pi-ai adapter refuses a request locally (IMAGE_OFFLOAD_REQUIRED) when
// the retained image occurrences exceed its budget; the stock
// dsh-compaction-image-offload plugin listens on the agent/request-error
// waterfall, appends one image/offload decision and retries. That rewrite is
// what destabilises the proxy's unit ledger, so this module lets the operator
// decide who handles the event:
//
//   BILI_IMAGE_OFFLOAD=delegate (default) - register nothing; stock behaviour.
//   BILI_IMAGE_OFFLOAD=observe            - log the event and delegate.
//   BILI_IMAGE_OFFLOAD=own                - take over: offload exactly the
//                                           occurrences the failure asked for.
//   BILI_IMAGE_OFFLOAD=eager              - take over and offload every
//                                           retained image in this request in
//                                           one decision (one rewrite instead
//                                           of one per retry).
//
// A listener only runs before the stock one when this plugin is mounted first;
// when the stock plugin answers without calling next(), this switch is inert.
// That failure is visible: the [bili-go-native] line never appears.

type OffloadBlock = { type?: string; offloaded?: boolean };
type OffloadMessage = { content?: readonly OffloadBlock[] };
type OffloadEvent = { type?: string };

/** dsh session surface used to find the retained occurrences. */
export type OffloadSession = {
  id?: unknown;
  surface?: { nodes?: readonly unknown[] };
  eventAt?: (seq: unknown) => OffloadEvent | undefined;
  deriveEventMessage?: (event: OffloadEvent) => OffloadMessage | undefined;
  append?: (type: string, payload: unknown) => void;
};

type OffloadPayload = {
  agent?: { session?: OffloadSession };
  failure?: { code?: unknown; offloadImages?: unknown };
  signal?: { aborted?: boolean };
};

type OffloadNext = () => Promise<unknown>;

/** The host context surface this module needs. */
export type OffloadContext = {
  on?: (event: string, handler: (payload: OffloadPayload, next: OffloadNext) => Promise<unknown>) => unknown;
};

/**
 * Record one image/offload decision selecting the oldest retained occurrences
 * in request order. A non-positive or infinite count offloads every retained
 * occurrence in one pass.
 */
export function offloadImages(session: OffloadSession, sourceEventSeqs: readonly unknown[], count: number): boolean {
  const targets: { seq: unknown; imageIndexes: number[] }[] = [];
  let remaining = count;
  for (const seq of sourceEventSeqs) {
    if (remaining === 0) break;
    const event = session.eventAt?.(seq);
    if (event === undefined || (event.type !== "user/message" && event.type !== "tool/result")) continue;
    const message = session.deriveEventMessage?.(event);
    if (message === undefined) continue;
    const imageIndexes: number[] = [];
    let imageIndex = 0;
    for (const block of message.content ?? []) {
      if (remaining === 0) break;
      if (block?.type !== "image") continue;
      if (block.offloaded !== true) {
        imageIndexes.push(imageIndex);
        remaining -= 1;
      }
      imageIndex += 1;
    }
    if (imageIndexes.length > 0) targets.push({ seq, imageIndexes });
  }
  if (targets.length === 0) return false;
  session.append?.("image/offload", { targets });
  return true;
}

/**
 * Read BILI_IMAGE_OFFLOAD and, when it asks for interception, register the
 * agent/request-error listener. Returns the installed mode (or "delegate").
 */
export function installImageOffloadSwitch(ctx: OffloadContext): string {
  const mode = (process.env.BILI_IMAGE_OFFLOAD ?? "").trim().toLowerCase();
  if (mode !== "observe" && mode !== "own" && mode !== "eager") return "delegate";
  if (typeof ctx.on !== "function") return "delegate";
  ctx.on("agent/request-error", async (payload, next) => {
    if (payload?.signal?.aborted === true) return next();
    if (payload?.failure?.code !== "IMAGE_OFFLOAD_REQUIRED") return next();
    const requested = payload.failure.offloadImages;
    if (typeof requested !== "number") return next();
    const session = payload.agent?.session;
    if (session === undefined) return next();
    const seqs = session.surface?.nodes ?? [];
    const wanted = mode === "eager" ? Number.POSITIVE_INFINITY : requested;
    if (mode === "observe") {
      console.error(`[bili-go-native] image offload required: session=${String(session.id ?? "")} offload=${requested} mode=observe; delegating`);
      return next();
    }
    const applied = offloadImages(session, seqs, wanted);
    console.error(
      `[bili-go-native] image offload required: session=${String(session.id ?? "")} offload=${requested} mode=${mode} applied=${applied}`
    );
    if (!applied) return next();
    return { kind: "retry" };
  });
  console.error(`[bili-go-native] image offload interception enabled (mode=${mode})`);
  return mode;
}
