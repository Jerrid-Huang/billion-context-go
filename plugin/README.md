# billion-context-go plugin

Thin harness plugins for the Go **billion-context** proxy. Each entry point
attaches to an already-running proxy: it registers the tools the proxy's
manifest serves, forwards native tool calls to `POST /__bili/plugin/tool`,
and stamps the plugin identity headers on model requests. The package is
**attach-only** - it never spawns, restarts, rotates or stops a proxy.

## Image budget skip

dsh rejects a request before it reaches any HTTP client when the retained image
occurrences exceed `maxRequestImages` or their base64 payload exceeds
`maxRequestImageBytes` (`IMAGE_OFFLOAD_REQUIRED`). The stock
`dsh-compaction-image-offload` plugin answers that failure by marking the oldest
images offloaded and retrying; the projection then sends placeholder text
instead of the image, which changes the conversation shape and breaks the
proxy's fold ledger.

This plugin therefore always raises both bounds on every `llm-pi-ai` provider
route at boot:

- `maxRequestImages`: `10000000`
- `maxRequestImageBytes`: `2000000000`

Both are volatile fields of the `llm-pi-ai` settings profile, so the running
adapter picks the new bounds up without a restart and the profile patch records
them. There is deliberately no plugin setting and no environment variable that
turns the raise off: the images stay in the request, the Go proxy downsamples
them outbound before the provider sees them, and the fold ledger never has to
repair around an offload rewrite. If the host has no settings service the
plugin logs a warning and dsh keeps its stock check.

The only supported way to restore dsh's stock budget is to remove the
`maxRequestImages` / `maxRequestImageBytes` entries from the profile patch; the
plugin will raise them again on the next boot.

## DSH output-token clamp

dsh's pi-ai clamps `max_tokens` / `max_completion_tokens` against its own
estimate of the *uncompressed* local context. Bili compresses only after the
request leaves the harness, so long sessions can receive
`"max_completion_tokens": 1` and end after one token with
`finish_reason: "length"` even though the proxy reports only a fraction of the
window in use.

The dsh adapter restores any top-level output limit below the live request
header's configured `maxTokens` (falling back to the resolved model max output)
before forwarding, effectively skipping that clamp while the proxy is active.
Only string request bodies are rewritten; `Request` objects with stream bodies
are left untouched.

## Modes

The proxy runs in one of two modes (`mode` in the proxy config or
`BILI_MODE`), and the manifest tells the plugin which one is active:

- `proxy` (default): the proxy injects the compression tools into every
  upstream request and intercepts the model's calls itself. The manifest does
  not advertise a tool endpoint, so the plugin registers nothing.
- `agent`: the host owns the tool loop. The manifest advertises
  `toolEndpoint` and `toolRetentionMs`, the plugin registers the tools, and
  every native call is forwarded to the proxy. The proxy keeps the finished
  request's view (refs, blocks, rendered result) in memory for that window so
  the forwarded refs still resolve.

## Build

```bash
cd plugin
./node_modules/.bin/tsc -p tsconfig.json
```

Build output goes to `dist/`. The compiled JavaScript is ESM and needs
Node.js >= 20.

## Configure

Point the plugin at the proxy origin:

```bash
export BILLION_CONTEXT_GO_PROXY="http://127.0.0.1:8787"
```

The default is `http://127.0.0.1:8787`. The Go proxy must already be
running (for example `../build/bili start --addr 127.0.0.1:8787 --dsn postgres:///billion_context`); these plugins never
start one. The shared resolver also accepts `BILI_GO_PROXY` and
`BILI_MCP_PROXY` (compatibility); an explicit `BILLION_CONTEXT_GO_PROXY`
wins when several are set.

### Context window

Native adapters read the host's own model registry when the host exposes one
(dsh: `ctx.llm.resolveModelInfo`, pi: `ctx.model`) and stamp it as
`x-bili-plugin-context-window` / `x-bili-plugin-max-output` alongside
`x-bili-plugin-model`; every adapter also accepts these environment fallbacks:

```bash
export BILI_GO_MODEL="group/deepseek-flash-free"
export BILI_GO_CONTEXT_WINDOW=1000000
export BILI_GO_MAX_OUTPUT=64000
```

Without them the plugin omits those headers. The Go proxy does not configure a
separate context-window limit; compression is triggered by upstream
context-overflow responses.

## Platform support

The installer runs on Linux, macOS, and Windows with Node.js 20 or newer. It
uses the host home directory by default and honors the native config roots
`CLAUDE_CONFIG_DIR`, `CODEX_HOME`, `PI_CODING_AGENT_DIR`/`PI_HOME`,
`OPENCODE_CONFIG`/`XDG_CONFIG_HOME`, `KIMI_CODE_HOME`, `HERMES_HOME`, and
`ZCODE_HOME`; `--home` overrides them. On Windows npm `.cmd`/`.bat` shims are
resolved before probing opencode, and the opencode 2.x shim exports a `file://`
URL. The Windows smoke test is
[`scripts/windows-smoke.mjs`](scripts/windows-smoke.mjs); see
[`scripts/README.md`](scripts/README.md).

## Entry points

| Harness | Entry point |
| --- | --- |
| dsh | `dist/agent/dsh-native.js` |
| pi | `dist/agent/pi-native.js` |
| omp | `dist/agent/omp-native.js` |
| opencode | `dist/agent/opencode-native.js` |
| MCP hosts (claude, codex, kimi, hermes, zcode) | `dist/mcp.js` |

The same files are re-exported from `package.json` as `./dsh`, `./pi`,
`./omp`, `./opencode` and `./mcp`. See [docs/harnesses.md](docs/harnesses.md)
for the per-harness support matrix and what was actually exercised locally.

## Differences from the reference plugin

This package is a thin client for the Go proxy, not a port of the reference
`billion-context` launcher. In particular:

- **No proxy lifecycle.** The reference plugin spawns, health-manages and
  rotates a Node proxy child; these plugins only attach to an existing proxy.
- **No fork / snapshot / incremental-turn support.** The Go proxy does not
  implement those endpoints.
- **No external-summary or compaction-gate support.** The Go proxy owns no
  external-summary or host-compaction lifecycle, so there are no
  `dsh-compaction-gate`-style entry points.
- **Empty capabilities.** The Go manifest advertises an empty `capabilities`
  object, so consumers must not infer fork/snapshot support from the manifest.
- **Smaller tool-result contract.** Go tool responses may omit the reference
  proxy's optional `outcome` and `blocksCreated` fields; consumers must rely
  on `result` alone.

## Tests

This checkout has no local plugin test suite. Typecheck and compile the
published JavaScript with:

```bash
cd plugin
./node_modules/.bin/tsc -p tsconfig.json --noEmit
./node_modules/.bin/tsc -p tsconfig.json
```
