// Native omp adapter for the Go billion-context proxy.
//
// Host API shape copied from billion-context 0.1.216 (the reference TypeScript
// package), src/agent/omp-native.ts + src/agent/omp.ts: the reference targets
// omp 17.3.8, which shares pi's ExtensionFactory API (on/registerTool; optional
// registerProvider/setModel); this file was smoke-tested on omp 18.1.12, which
// keeps that shape. The entry is a default-exported createBiliPlugin("omp")
// factory. omp never emits before_provider_headers \u2014 its per-request hook is
// before_provider_request \u2014 so identity headers are stamped by the shared fetch
// rewrite from the session id recorded there.
//
// ATTACH-ONLY Go equivalent: no proxy spawn/rotation. The proxy origin comes
// from resolveProxyOrigin(), the manifest is fetched with retry/backoff, the
// advertised tools are registered natively, and model traffic is routed as
// <origin>/bili/<upstream> by the shared fetch rewrite (omp has no hook that
// can rewrite the live provider base URL).

import { createBiliPlugin } from "./pi-native.js";

export { createBiliPlugin } from "./pi-native.js";
export type { BiliPluginOptions, PiContext, PiExtensionAPI, PiToolDefinition, PiToolResult } from "./pi-native.js";

export default createBiliPlugin("omp");
