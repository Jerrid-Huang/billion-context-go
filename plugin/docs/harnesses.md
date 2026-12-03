# Harness support matrix

How each supported harness attaches to the Go billion-context proxy. Every
entry point is attach-only: the host plugin registers the tools the proxy's
manifest serves and, where the harness exposes a request seam, routes model
traffic through the proxy. Nothing here spawns or supervises a proxy.

| Harness | Tool registration | Model routing | Entry point | Verified on this machine |
| --- | --- | --- | --- | --- |
| dsh | Native dsh/cordis plugin: every Anthropic-wire manifest tool is registered through `ctx.tools.register`; manifest fetch retries in the background until the proxy answers | Global `fetch` rewrite: model-API requests are rewritten to `<origin>/bili/<upstream-url>` and stamped with `x-bili-plugin: dsh` + conversation id once tools are registered | `dist/agent/dsh-native.js` | Yes - dsh 0.2.3-alpha.2 was booted for real (`dsh --profile go headless`, throwaway `DSH_HOME`) with the bundle: it registered 6 tools from the live Go proxy and routed a model call through `/bili/<upstream>` to a fake provider. `test/dsh.test.mjs` covers `apply()` against a fake host |
| pi | Native pi extension (default export of `createBiliPlugin`): registers the manifest's Anthropic tools via `pi.registerTool`; identity headers are stamped on `before_provider_headers` | Global `fetch` rewrite to `<origin>/bili/<upstream-url>` | `dist/agent/pi-native.js` | No - pi is not installed here; `test/pi-omp.test.mjs` runs the extension against a fake host and fake proxy |
| omp | Native omp extension (same `createBiliPlugin` factory): registers the manifest's Anthropic tools via `registerTool`; identity headers are stamped at the fetch layer because omp has no `before_provider_headers` | Global `fetch` rewrite to `<origin>/bili/<upstream-url>` | `dist/agent/omp-native.js` | Yes - real omp 18.1.12 was booted here (`omp --no-extensions -e dist/agent/omp-native.js --no-session -p hi`) against a fake Go proxy: manifest fetched, 2 tools registered, model requests observed at `/bili/<upstream-url>` |
| opencode | Native opencode plugin: V2 registers the manifest's OpenAI-wire tools through `ctx.tool.transform(editor => editor.add(...))`; V1 registers the same tools through the `server(ctx)` hooks `tool` map | V2 `ctx.session.hook("http.request", ...)` rewrites model-API URLs to `<origin>/bili/<upstream-url>`; V1 rewrites provider `options.baseURL` in the `config` hook. Identity headers (`x-bili-plugin: opencode` + conversation id) ride V1 `chat.headers` / V2 `http.request`, held until tools register | `dist/agent/opencode-native.js` | No - opencode CLI not installed; `test/opencode.test.mjs` uses a fake host + fake manifest, and the compiled adapter was additionally exercised against the live Go proxy on `127.0.0.1:8787` (V1/V2 registered 6 tools and routed/stamped model requests) |
| claude | MCP stdio server: exposes the manifest's Anthropic tools over JSON-RPC (`initialize` / `tools/list` / `tools/call`) | Not handled by the shim - the installer points the provider base URL at the Go proxy envelope `<origin>/bili/<upstream>` (e.g. `http://127.0.0.1:8787/bili/https://api.anthropic.com`) | `dist/mcp.js` | No - Claude Code is not installed here; the shim is covered by `test/mcp.test.mjs` against a fake proxy only |
| codex | MCP stdio server (same shared shim) | Provider base URL = `<origin>/bili/<upstream>` (written by `bili-go-plugin install`) | `dist/mcp.js` | No - Codex is not installed here; fake-proxy test only |
| kimi | MCP stdio server (same shared shim) | Provider base URL = `<origin>/bili/<upstream>` (written by `bili-go-plugin install`) | `dist/mcp.js` | No - Kimi is not installed here; fake-proxy test only |
| hermes | MCP stdio server (same shared shim) | **Not supported.** Hermes model traffic relies on CONNECT/certificate MITM (the reference launcher exports `HTTPS_PROXY` + `SSL_CERT_FILE`); the Go proxy has no CONNECT/MITM listener, so only tool registration is available | `dist/mcp.js` | No - Hermes is not installed here; fake-proxy test only |
| zcode | MCP stdio server (same shared shim) | Provider base URL = `<origin>/bili/<upstream>` (written by `bili-go-plugin install`) | `dist/mcp.js` | No - ZCode is not installed here; fake-proxy test only |

## What "verified on this machine" means

Status as of 2026-11-28.

- Only `dsh` (0.2.3-alpha.2) and `omp` (18.1.12) are installed on this
  machine, and both were booted for real. dsh ran a full headless task with
  this bundle against a live Go proxy and a fake provider (see its row); omp
  was booted against a fake Go proxy. Every other host CLI is absent, so none
  of the remaining adapters was run inside its real host.
- The opencode adapter was exercised against the live Go proxy on
  `127.0.0.1:8787` (V1/V2 registered 6 tools, rewrote/stamped model
  requests), but never inside the opencode CLI, which is not installed.
- The MCP shim is one process shared by claude / codex / kimi / hermes /
  zcode. Its tests drive the stdio JSON-RPC surface against a fake proxy; no
  MCP host was available here.
- Tests run against compiled output (`dist/`), so build first:
  `./node_modules/.bin/tsc -p tsconfig.json`.

## Notes

- `BILLION_CONTEXT_GO_PROXY` selects the proxy origin (default
  `http://127.0.0.1:8787`). The shared resolver also accepts
  `BILI_MCP_PROXY` as a compatibility fallback.
- The Go manifest advertises protocol v1 or v2 (depending on the build)
  with empty `capabilities`. There is no fork, snapshot, incremental-turn,
  external-summary or compaction-gate support, so no adapter offers those
  surfaces.
- Tool responses from the Go proxy may omit `outcome` and `blocksCreated`;
  adapters return the `result` text verbatim.
- The context window the proxy sizes compression against comes from
  `x-bili-plugin-context-window`; it is honored only when
  `x-bili-plugin-model` matches the request body's model. Native adapters read
  the host registry when available; all adapters also read
  `BILI_GO_MODEL` / `BILI_GO_CONTEXT_WINDOW` / `BILI_GO_MAX_OUTPUT`.