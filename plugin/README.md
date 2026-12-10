# billion-context-go plugin

Thin harness plugins for the Go **billion-context** proxy. Each entry point
attaches to an already-running proxy: it registers the tools the proxy's
manifest serves, forwards native tool calls to `POST /__bili/plugin/tool`,
and stamps the plugin identity headers on model requests. The package is
**attach-only** - it never spawns, restarts, rotates or stops a proxy.

## Image budget skip

dsh refuses a request before it reaches any HTTP client when the retained image
occurrences exceed `maxRequestImages` or their base64 payload exceeds
`maxRequestImageBytes` (`IMAGE_OFFLOAD_REQUIRED`). Both are volatile fields of
the `llm-pi-ai` settings profile, so this plugin raises them through the
settings service at boot: the running adapter picks the new bounds up without a
restart and the profile patch records them.

- `BILI_IMAGE_BUDGET=skip` (default) raises every provider route whose bounds
  are below the target. A route an operator already widened is left alone, and
  a route that is already wide enough produces no write at all.
- `BILI_IMAGE_BUDGET=off` registers nothing; dsh keeps its stock check.
- `BILI_MAX_REQUEST_IMAGES` (default `10000000`) and
  `BILI_MAX_REQUEST_IMAGE_BYTES` (default `2000000000`) set the target.

With the check skipped the images stay in the request and the Go proxy
downsamples them outbound before the provider sees them. The client pays the
upload and the proxy pays the parse; no image is dropped and the fold ledger
does not have to repair around an offload rewrite. The settings update is
persistent by design: it writes the profile patch the settings form would write.

## Settings switch

The plugin entry (`bili-go-native`) declares one settings field,
`imageBudgetSkip` (default on). Turn it off in the harness's plugin settings to
stop `image-budget-skip.ts` from raising the client-side image limits on boot;
the switch is validated by cordis through the schema's Standard-Schema contract
and rendered from its `toJSON()` tree, so it appears in the settings page next
to the other plugin options.

## Image offload switch

dsh refuses a request locally with `IMAGE_OFFLOAD_REQUIRED` when the retained
image occurrences exceed its image budget, and the stock
`dsh-compaction-image-offload` plugin answers it by appending one
`image/offload` decision (the oldest occurrences become placeholders) and
retrying. That rewrite changes the conversation's shape, so the proxy's fold
ledger has to repair around it.

`BILI_IMAGE_OFFLOAD` decides whether this plugin takes part:

- unset / `delegate` (default): register nothing; stock behaviour.
- `observe`: log the event (`session`, requested count) and delegate.
- `own`: take over the event and offload exactly the occurrences the failure
  asked for.
- `eager`: take over and offload every retained image of that request in one
  decision, so one rewrite covers the whole catch-up instead of one per retry.

A listener only runs before the stock one when this plugin is mounted first in
the profile's plugin order; when the stock plugin answers without calling
`next()`, the switch is inert and its `[bili-go-native] image offload ...`
line never appears.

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

The Go proxy sizes compression against the context window the plugin stamps
(`x-bili-plugin-context-window`). The proxy honors that header only when the
stamped model (`x-bili-plugin-model`) matches the request body's model, so a
plugin stamps both or neither. Native adapters read the host's own model
registry when the host exposes one (dsh: `ctx.llm.resolveModelInfo`, pi:
`ctx.model`); every adapter also accepts these environment fallbacks:

```bash
export BILI_GO_MODEL="group/deepseek-flash-free"
export BILI_GO_CONTEXT_WINDOW=1000000
export BILI_GO_MAX_OUTPUT=64000
```

Without them the proxy keeps its configured `modelContextLimit`.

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

The tests use `node:test` + `node:assert/strict` and import the compiled
output from `dist/`, so build first:

```bash
cd plugin
./node_modules/.bin/tsc -p tsconfig.json
node --test test/*.test.mjs
```

Run one file with `node --test test/integration.test.mjs`. The reusable fake
proxy lives in `test/helpers/fake-proxy.mjs`.