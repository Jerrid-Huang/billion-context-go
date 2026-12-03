// Shared fetch interceptor for host-native adapters (dsh / pi / omp / opencode).
//
// The Go proxy is HTTP-only for model traffic: a request reaches it as
// <origin>/bili/<full upstream URL>. A host that cannot be configured with a
// static base URL gets its global fetch wrapped instead.

import { isModelEndpoint, routedModelURL } from "./core.js";

export type FetchRewriteOptions = {
  /** Current proxy origin; undefined disables rewriting (e.g. tools not ready). */
  origin: () => string | undefined;
  /** Headers to stamp for this upstream URL; undefined leaves headers alone.
   *  `init` is the caller's RequestInit (undefined for Request objects, whose
   *  body is a stream the interceptor must not consume). */
  headers: (url: string, init?: RequestInit) => Record<string, string> | undefined;
  /** Optional extra gate (side requests, already-routed URLs, ...). */
  shouldRewrite?: (url: string) => boolean;
};

function requestURL(input: string | URL | Request): string {
  if (typeof input === "string") return input;
  if (input instanceof URL) return input.toString();
  return input.url;
}

function mergeHeaders(base: HeadersInit | Headers | undefined, extra: Record<string, string>): Headers {
  const headers = new Headers(base);
  for (const [name, value] of Object.entries(extra)) headers.set(name, value);
  return headers;
}

/**
 * Patch globalThis.fetch so model requests are routed through the Go proxy and
 * stamped with the plugin identity headers. Returns a restore function.
 * Idempotent per process: installing twice returns the existing restorer.
 */
let restoreActive: (() => void) | undefined;

export function installFetchRewrite(options: FetchRewriteOptions): () => void {
  if (restoreActive !== undefined) return restoreActive;
  const original = globalThis.fetch;
  const wrapped: typeof fetch = async (input, init) => {
    const origin = options.origin();
    if (origin === undefined) return original(input, init);
    const url = requestURL(input);
    if (!isModelEndpoint(url)) return original(input, init);
    if (options.shouldRewrite !== undefined && !options.shouldRewrite(url)) return original(input, init);
    const target = routedModelURL(origin, url);
    if (target === url) return original(input, init);
    const extra = options.headers(url, init);
    if (input instanceof Request) {
      const request = new Request(target, input);
      // Request.headers is readonly in the DOM lib \u2014 clone with new headers
      // instead of assigning.
      const stamped = extra === undefined ? request : new Request(request, { headers: mergeHeaders(request.headers, extra) });
      return original(stamped, init);
    }
    const next: RequestInit = { ...(init ?? {}) };
    if (extra !== undefined) next.headers = mergeHeaders(next.headers, extra);
    return original(target, next);
  };
  globalThis.fetch = wrapped;
  const restore = (): void => {
    if (globalThis.fetch === wrapped) globalThis.fetch = original;
    if (restoreActive === restore) restoreActive = undefined;
  };
  restoreActive = restore;
  return restore;
}
