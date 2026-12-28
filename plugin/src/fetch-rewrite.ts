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
  /** Optional transform for string request bodies; returning undefined keeps
   *  the original. Request-object bodies are streams and are left untouched. */
  rewriteBody?: (url: string, body: string) => string | undefined;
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
      // Another fetch wrapper in the host (notably dsh's network inspector)
      // may already have turned the string body into a Request stream before
      // this wrapper runs. Read it back so the optional body rewrite still
      // applies, then rebuild the Request with the same metadata.
      if (
        options.rewriteBody !== undefined &&
        input.body !== null &&
        input.method !== "GET" &&
        input.method !== "HEAD"
      ) {
        try {
          const bodyText = await input.clone().text();
          const rewritten = options.rewriteBody(url, bodyText);
          if (rewritten !== undefined && rewritten !== bodyText) {
            const headers = extra === undefined ? new Headers(input.headers) : mergeHeaders(input.headers, extra);
            headers.delete("content-length");
            const request = new Request(target, {
              method: input.method,
              headers,
              body: rewritten,
              signal: input.signal,
              redirect: input.redirect,
              credentials: input.credentials,
              mode: input.mode,
              cache: input.cache,
              referrer: input.referrer,
              referrerPolicy: input.referrerPolicy,
              integrity: input.integrity,
              keepalive: input.keepalive
            });
            void input.body?.cancel().catch(() => {});
            return original(request);
          }
        } catch {
          // If the body cannot be read as text, fall through to the ordinary
          // Request passthrough below.
        }
      }
      const request = new Request(target, input);
      // Request.headers is readonly in the DOM lib \u2014 clone with new headers
      // instead of assigning.
      const stamped = extra === undefined ? request : new Request(request, { headers: mergeHeaders(request.headers, extra) });
      return original(stamped, init);
    }
    const next: RequestInit = { ...(init ?? {}) };
    if (typeof next.body === "string" && options.rewriteBody !== undefined) {
      const rewritten = options.rewriteBody(url, next.body);
      if (rewritten !== undefined && rewritten !== next.body) {
        next.body = rewritten;
        const headers = new Headers(next.headers);
        if (headers.has("content-length")) {
          headers.delete("content-length");
          next.headers = headers;
        }
      }
    }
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
