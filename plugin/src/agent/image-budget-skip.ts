// DSH enforces its request image budget before any HTTP request exists:
// dsh-llm-pi-ai throws IMAGE_OFFLOAD_REQUIRED when the retained image
// occurrences exceed maxRequestImages, or their base64 payload exceeds
// maxRequestImageBytes. The stock dsh-compaction-image-offload plugin then
// marks the oldest occurrences offloaded and retries; the model projection
// replaces them with placeholder text, which changes the wire message and
// makes the proxy unfold any block that covered it.
//
// This module always raises both bounds on every llm-pi-ai provider route, so
// the check never fires and the fold ledger sees a stable conversation. Both
// fields are volatile in the settings schema: the running adapter picks the
// new bounds up immediately, and the profile patch records them. There is
// deliberately no switch or environment variable that lowers them again.

const SETTINGS_NS = "llm-pi-ai";
const MAX_IMAGES = 10_000_000;
const MAX_BYTES = 2_000_000_000;
const RETRY_DELAY_MS = 2_000;
const RETRY_ATTEMPTS = 15;

interface SettingsEntry {
  ns: string;
  value?: unknown;
}

interface SettingsLike {
  describe?: () => SettingsEntry[];
  update?: (ns: string, patch: object) => Promise<void>;
}

interface BudgetContext {
  inject?: (names: string[], callback: (sub: { settings?: SettingsLike }) => void) => unknown;
  settings?: SettingsLike;
  logger?: { info?: (message: string) => void; warn?: (message: string) => void; debug?: (message: string) => void };
}

type Level = "info" | "warn" | "debug";

const delay = (ms: number): Promise<void> => new Promise((resolve) => setTimeout(resolve, ms));

function makeLog(ctx: BudgetContext): (level: Level, message: string) => void {
  return (level, message) => {
    try {
      const logger = ctx.logger;
      if (logger === undefined) return;
      const emit = logger[level] ?? logger.info;
      if (typeof emit === "function") emit.call(logger, message);
    } catch {
      // logging must never break the plugin
    }
  };
}

const asNumber = (value: unknown): number | undefined =>
  typeof value === "number" && Number.isFinite(value) ? value : undefined;

// raiseBudgets waits for the llm-pi-ai settings entry to become describable
// (the profile loads its plugins in order), then raises every route whose
// bounds are below the fixed target. Only higher values are written: a route
// an operator already widened is left untouched.
async function raiseBudgets(
  settings: SettingsLike,
  log: (level: Level, message: string) => void,
  attemptsLeft: number
): Promise<void> {
  if (typeof settings.describe !== "function" || typeof settings.update !== "function") {
    log("warn", "[bili-go-native] image budget: the settings service is unavailable; dsh keeps its stock image check");
    return;
  }
  let forms: SettingsEntry[];
  try {
    forms = settings.describe();
  } catch (error) {
    if (attemptsLeft > 0) {
      await delay(RETRY_DELAY_MS);
      return raiseBudgets(settings, log, attemptsLeft - 1);
    }
    log("warn", "[bili-go-native] image budget: cannot read the settings forms: " + String(error));
    return;
  }
  const entry = forms.find((item) => item.ns === SETTINGS_NS);
  if (entry === undefined) {
    if (attemptsLeft > 0) {
      await delay(RETRY_DELAY_MS);
      return raiseBudgets(settings, log, attemptsLeft - 1);
    }
    log("warn", "[bili-go-native] image budget: no " + SETTINGS_NS + " settings entry; dsh keeps its stock image check");
    return;
  }
  const providers = (entry.value as { providers?: Record<string, unknown> } | undefined)?.providers;
  if (providers === undefined || typeof providers !== "object" || providers === null) {
    log("warn", "[bili-go-native] image budget: " + SETTINGS_NS + " has no provider routes");
    return;
  }
  const patch: Record<string, { maxRequestImages: number; maxRequestImageBytes: number }> = {};
  for (const [route, raw] of Object.entries(providers)) {
    const profile = (raw ?? {}) as Record<string, unknown>;
    const images = asNumber(profile.maxRequestImages);
    const bytes = asNumber(profile.maxRequestImageBytes);
    const wantImages = images !== undefined && images >= MAX_IMAGES ? images : MAX_IMAGES;
    const wantBytes = bytes !== undefined && bytes >= MAX_BYTES ? bytes : MAX_BYTES;
    if (wantImages === images && wantBytes === bytes) continue;
    patch[route] = { maxRequestImages: wantImages, maxRequestImageBytes: wantBytes };
    log("info", "[bili-go-native] image budget: " + route + " maxRequestImages " + (images ?? "default") + " -> " + wantImages + ", maxRequestImageBytes " + (bytes ?? "default") + " -> " + wantBytes);
  }
  if (Object.keys(patch).length === 0) {
    log("debug", "[bili-go-native] image budget: every route already allows the requested image sizes");
    return;
  }
  try {
    await settings.update(SETTINGS_NS, { providers: patch });
    log("info", "[bili-go-native] image budget: raised " + Object.keys(patch).join(", ") + "; dsh will not offload images");
  } catch (error) {
    log("warn", "[bili-go-native] image budget: settings update failed: " + String(error));
  }
}

// installImageBudgetSkip always raises the dsh image budget. It never throws:
// a host without the settings service logs a warning and keeps the stock dsh
// behaviour, which is the only case where offload can still happen.
export function installImageBudgetSkip(ctx: BudgetContext): void {
  const log = makeLog(ctx);
  const run = (settings: SettingsLike): void => {
    void raiseBudgets(settings, log, RETRY_ATTEMPTS).catch((error: unknown) => {
      log("warn", "[bili-go-native] image budget: " + String(error));
    });
  };
  if (typeof ctx.inject === "function") {
    try {
      ctx.inject(["settings"], (sub) => {
        if (sub.settings !== undefined) run(sub.settings);
      });
      return;
    } catch {
      // fall through to the guarded property read
    }
  }
  try {
    if (ctx.settings !== undefined) run(ctx.settings);
  } catch {
    log("warn", "[bili-go-native] image budget: no settings service; dsh keeps its stock image check");
  }
}
