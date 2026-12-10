// Operator switch: raise dsh-llm-pi-ai's image budget so the client-side size
// check never fires. The check lives in dsh-llm-pi-ai (toPiContextWithImages):
// a request whose retained image occurrences exceed maxRequestImages, or whose
// base64 payload exceeds maxRequestImageBytes, is rejected with
// IMAGE_OFFLOAD_REQUIRED and the stock plugin rewrites the request to fit.
// Every field of that profile is volatile in its settings schema, so raising
// the two bounds through the settings service applies to the running adapter
// immediately and persists in the profile patch. Without the check the images
// stay in the request; the Go proxy downsamples them outbound before the
// provider sees them.
//
// BILI_IMAGE_BUDGET=skip (default) raises the bounds; off leaves dsh alone.
// BILI_MAX_REQUEST_IMAGES / BILI_MAX_REQUEST_IMAGE_BYTES override the target.

const SETTINGS_NS = "llm-pi-ai";
const DEFAULT_MAX_IMAGES = 10_000_000;
const DEFAULT_MAX_BYTES = 2_000_000_000;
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

const positive = (raw: string | undefined, fallback: number): number => {
  const value = Number(raw);
  return Number.isFinite(value) && value > 0 ? Math.floor(value) : fallback;
};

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
// bounds are below the target. Only higher values are written: a route an
// operator already widened is left untouched.
async function raiseBudgets(
  settings: SettingsLike,
  targetImages: number,
  targetBytes: number,
  log: (level: Level, message: string) => void,
  attemptsLeft: number
): Promise<void> {
  if (typeof settings.describe !== "function" || typeof settings.update !== "function") {
    log("debug", "[bili-go-native] image budget: the settings service is unavailable on this dsh build");
    return;
  }
  let forms: SettingsEntry[];
  try {
    forms = settings.describe();
  } catch (error) {
    if (attemptsLeft > 0) {
      await delay(RETRY_DELAY_MS);
      return raiseBudgets(settings, targetImages, targetBytes, log, attemptsLeft - 1);
    }
    log("warn", "[bili-go-native] image budget: cannot read the settings forms: " + String(error));
    return;
  }
  const entry = forms.find((item) => item.ns === SETTINGS_NS);
  if (entry === undefined) {
    if (attemptsLeft > 0) {
      await delay(RETRY_DELAY_MS);
      return raiseBudgets(settings, targetImages, targetBytes, log, attemptsLeft - 1);
    }
    log("warn", "[bili-go-native] image budget: no " + SETTINGS_NS + " settings entry; the dsh image size check stays in force");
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
    const wantImages = images !== undefined && images >= targetImages ? images : targetImages;
    const wantBytes = bytes !== undefined && bytes >= targetBytes ? bytes : targetBytes;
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

// installImageBudgetSkip raises the dsh image budget when the operator did not
// turn the skip off. It never throws: a host without the settings service just
// logs and keeps the stock dsh behaviour.
export function installImageBudgetSkip(ctx: BudgetContext): void {
  const mode = (process.env.BILI_IMAGE_BUDGET ?? "skip").trim().toLowerCase();
  if (mode === "off" || mode === "delegate" || mode === "0" || mode === "false") return;
  const targetImages = positive(process.env.BILI_MAX_REQUEST_IMAGES, DEFAULT_MAX_IMAGES);
  const targetBytes = positive(process.env.BILI_MAX_REQUEST_IMAGE_BYTES, DEFAULT_MAX_BYTES);
  const log = makeLog(ctx);
  const run = (settings: SettingsLike): void => {
    void raiseBudgets(settings, targetImages, targetBytes, log, RETRY_ATTEMPTS).catch((error: unknown) => {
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
    log("debug", "[bili-go-native] image budget: no settings service; skipping");
  }
}
