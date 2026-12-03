# billion-context (Go)

A PostgreSQL-backed, sessionless context-compression proxy for AI coding
agents. It speaks the Anthropic Messages, OpenAI Chat Completions, OpenAI
Responses and Gemini generateContent protocols, stores compressed ranges as
ordered unit-hash sequences, and keeps a single global statistics row.

This is a Go rewrite of the TypeScript [billion-context](../billion-context).
Only the compression proxy plus the cooperative plugin protocol are in scope:
the host-side plugin remains the original thin client and attaches to this
proxy. There is no session store, MCP server, host installer, fold reconciler,
snapshot renderer, cache ledger, web session browser or billing.

## Status

| Area | State |
|------|-------|
| Anthropic / OpenAI / Responses / Google codecs | ported; each body is parsed once by silentjson and bound top-down through `jsonkit.ValueUnmarshaler`, encode through `jsonkit`, byte-stable fixtures |
| Four compression lanes | end-to-end; native SSE relay and ACP tool loop |
| Flat unit ledger | active; unit-hash sequences -> stored summaries |
| PostgreSQL storage | 3 tables: `summary_blocks`, `stats`, `schema_version` |
| Compression tools | `compress`, `decompress`, `delete`, `search_context`, plus `acp_read_original_image` |
| Global statistics | requests, provider input/cached/output tokens, cache hit, folds, compressed tokens; debounced PostgreSQL flush |
| Management API + console | health, stats, upstreams, memory, logs; bilingual boxed console |
| Image handling | outbound PNG/JPEG downscale, image token reserve, original-image escape hatch |
| Upstream protection | failure alerts, per-host circuit breaker, fail-fast 503 |
| Sessions, MCP, host installers, kernel, fold reconcile, snapshots | removed |

## Request path

All four lanes share the same pipeline. Only the extract and render steps know
protocol document shapes:

1. Read the HTTP body once, decode the typed request plus its raw top-level
   document in one pass.
2. Project the wire messages to `[]core.CoreMessage`. Wire-only details
   (`cache_control`, raw blocks, thinking signatures, tool-call ids) live in
   `RenderHints` and do not affect compression.
3. Give every decoded message one identity:
   `h_` + 64 hex chars of SHA-256 over role, content type, tool name, tool
   error flag, normalized text, thinking text and media seeds (decoded image
   bytes or stable references). Message position is not part of the identity.
4. Number every input wire message in this request as `m00000`, `m00001`,
   ... . Tool calls, tool results, and images each occupy one ref. These refs
   are derived per request and are never read from a database.
5. `flatledger.Match` walks the request's compression units left to right.
   A stored block whose unit-hash sequence matches the rendered suffix is
   replaced by one summary message; unmatched units stay raw. Every rendered
   element carries exactly one ref: `mNNNNN` for a unit, `bNN` for a block.
6. Rebuild the wire body: replace only `messages`/`input`/`contents`, merge
   ACP tools, append the compress prompt when tools are enabled, and forward
   upstream.
7. Intercept ACP tool calls on the way back. A call never appears in the
   upstream conversation: the round is dropped, the ledger mutates, and the
   next request is a fresh render of the same source. Failures and read
   results the model must see are appended to the tail note of the next
   request. A round that applies nothing three times fails the turn.

The outbound body is protocol-valid but not byte-identical to the client body:
messages are re-serialized, summary messages are inserted, ACP tags are added
and the system prompt may gain the compression instructions. Everything else in
the top-level document is preserved.

## Identity and matching

An identity is a content identity, not a session identity. The same decoded
message in two different requests or two different sessions gets the same
identity, so a range compressed in one request renders in the next one.

A compression unit is one wire message, or a tool call together with the
results that answer it. The flat matcher stores each block as the ordered unit
hashes it covers plus the hash that ends it; the ending is unique across the
whole table. For each position it looks for a row ending there and walks its
hashes backwards against the rendered suffix. A mismatch is recoverable only
through a nested block: that block is expanded and its whole sequence must be
consumed. A row with no match is left raw, so failures degrade to less
compression, never to wrong content.

`compress` accepts `mNNNNN` range refs. It rejects a range that ends on the
newest visible unit and a range whose ending another block already owns. Ref
numbers are recomputed for every request and are never stored.

Because matching is exact on hashes, a client that rewrites a message
(including tool-argument key order or image encoding) changes its hash and that
range no longer matches. The safe fallback is the original message, not a
fuzzy match.

## Storage

PostgreSQL is the only durable store. The flat ledger is one table:

```sql
summary_blocks(block_id bytea primary key,
               units bytea[] not null,
               last_hash bytea not null unique,
               summary_hash bytea not null,
               summary text not null,
               summary_tokens integer not null default 0,
               alive boolean not null default true)
stats(id smallint primary key default 1 check (id = 1),
      requests bigint, input_tokens bigint, cached_tokens bigint,
      output_tokens bigint, folds bigint, compressed_tokens bigint,
      updated_at timestamptz)
schema_version(version integer primary key, name text not null,
               applied_at timestamptz)
```

There is no scope column, no block tree and no original-transcript table:
matching is a global content-hash cache shared by every conversation, and
`decompress` works only while the caller still sends the folded history. There
is no down-migration and no SQLite compatibility mode.

Migrations are embedded and applied on startup under a PostgreSQL advisory
lock. `0015_single_table.sql` dropped the legacy forest tables.

## Statistics

`stats` is one process-wide row. Counters accumulate in memory and are written
back five seconds after the last change, and once on shutdown. They survive
restarts.

- `requests`: upstream responses that carried a usage report.
- `inputTokens`, `cachedTokens`, `outputTokens`: provider-reported values,
  with each wire's cache fields folded into cached.
- `folds`: successful `compress` calls.
- `compressedTokens`: estimated source tokens covered by those calls.

`GET /__bili/stats` returns `{totals, metrics}`; `metrics.cacheHitPct` is
computed as cached / input, rounded to one decimal.

## Compression tools

The tool surface is defined once in `internal/acp` and rendered in each wire's
native schema.

| Tool | Input | Behavior |
|------|-------|----------|
| `compress` | `content`: first line `m00012-m00040 topic`, remaining lines the summary | Folds the range into `summary_blocks`; later requests render it in place of the originals |
| `decompress` | `blockId`, optional `full` | Appends the block's source units to this request only |
| `delete` | `blockId` | Marks the block dead and clears its summary; its units render inline again |
| `search_context` | `query` | Case-insensitive scan of stored block summaries |

When outbound image rescaling is active, `acp_read_original_image` is also
offered on all four wires. It returns the original image bytes attached to a
tool result; rescaled tool-result images are not rewritten.

## Management API

`GET /__bili` and `GET /__bili/` serve a dependency-free, bilingual
(English/Chinese) boxed console. It fetches the JSON endpoints below and has no
external assets.

| Endpoint | Content |
|----------|---------|
| `/__bili/health` | `{ok, version}` |
| `/__bili/stats` | global totals and metrics |
| `/__bili/upstreams` | per-host failure alerts and open circuits |
| `/__bili/memory` | Go heap/RSS process report |
| `/__bili/logs` | bounded in-memory log ring; `q`, `lines`, `ctx`, `win`, `raw` |

Management paths are answered locally and never forwarded upstream.
Request logging and the log ring are process-local and reset on restart.

## Run

```bash
export ACP_MODEL_CONTEXT_LIMIT=200000
./build/bili start --addr 127.0.0.1:8787 --dsn postgres:///billion_context
```

The proxy has no default provider. Every client request must name its target
in the `/bili/[protocol/]<absolute-url>` envelope (the bundled plugin does
this), or arrive as an absolute-form forward-proxy request. Origin-form model
requests such as a bare `POST /v1/messages` are rejected with `400`.

The optional config file is read from `BILI_CONFIG_FILE` or
`$XDG_CONFIG_HOME/billion-context/billion-context.json` (default
`~/.config/billion-context/billion-context.json`). The only compression knobs
are under `compress`:

```json
{
  "modelContextLimit": 200000,
  "compress": {
    "preserveRecentMessages": 4,
    "preserveRecentTokens": 6000
  }
}
```

Environment: `BILI_CONFIG_FILE`, `ACP_MODEL_CONTEXT_LIMIT`,
`BILI_IMAGE_RESCALE`, `BILI_IMAGE_RESCALE_MAX_DIM`,
`BILI_IMAGE_BILLING`, `BILI_IMAGE_TOKEN_CAP`.

The PostgreSQL DSN is required via `--dsn`.

## Harness plugin deployment

The cooperative plugin and the proxy are separate: the host plugin talks to
this proxy over the plugin protocol, and the proxy is **attach-only** - no
plugin in `plugin/` spawns, rotates or stops it. Keep the proxy running with
whatever supervises it (a service manager, a container, or a terminal), then
point the plugin at it.

### Go plugin package

`plugin/` is a dependency-free TypeScript package of thin adapters, one per
supported harness. It replaces the reference `billion-context` host plugin for
Go deployments:

```bash
cd plugin && ./node_modules/.bin/tsc -p tsconfig.json
node dist/install.js install dsh          # or pi, omp, opencode, claude, codex, kimi, hermes, zcode
```

Every adapter registers the tools the manifest serves and routes model
traffic through `<origin>/bili/<upstream-url>`; `BILLION_CONTEXT_GO_PROXY`
selects the origin (default `http://127.0.0.1:8787`). See
[`plugin/docs/harnesses.md`](plugin/docs/harnesses.md) for the per-harness
matrix and `plugin/README.md` for the context-window headers.

If you would rather keep the reference host plugin, it can still attach to the
Go proxy with `BILLION_CONTEXT_ATTACH=http://127.0.0.1:8787`; in that mode the
reference plugin owns host-side behaviour and the Go proxy owns compression,
storage and tool execution.

The manifest advertises protocol v2; fork capabilities are not advertised
because the Go store has no fork endpoint.

## Build and test

```bash
export GOPROXY=https://goproxy.cn,direct GOSUMDB=off
go build -o build/bili ./cmd/bili
go vet ./...
go test ./...
```

The tests use in-memory fakes for the server and the flat ledger. PostgreSQL
behavior is exercised separately with a real database when needed; set
`BILI_DATABASE_URL` for manual migration checks.

## Layout

```
cmd/bili/                 CLI: start, version
internal/acp/             compression tool schemas, names, system prompt
internal/config/          config file + environment resolution
internal/core/            CoreMessage, RenderHints, compression config
internal/imgtokens/       image token reserve
internal/marker/          <acp ...>mNNNNN</acp> tags
internal/media/           outbound image downscale
internal/proxy/           HTTP listener, management routing, upstream forwarding
internal/server/          shared turn pipeline, four lanes, SSE, tools, stats, admin
internal/storage/         PostgreSQL pool, migrations, flat ledger and stats stores
internal/summary/         compression units, refs, compress args, system prompt
internal/tokenize/        token estimate and memoization
internal/wire/            identity derivation, media facts
internal/wire/anthropic/  Anthropic codec
internal/wire/openai/     OpenAI Chat Completions codec
internal/wire/responses/  OpenAI Responses codec
internal/wire/google/     Gemini codec
plugin/                   attach-only harness plugins for dsh/pi/omp/opencode and MCP hosts
```

## Design notes

- The compression unit is one stored identity sequence, rendered as one
  summary message. The old LSM-style block tiers, refs table, checkpoints and
  fold reconciliation are gone.
- `acp_summary_<segmentID>` is the core/wire id of a rendered summary message.
  It is not a stored block or a session object.
- The protocol-neutral middle never sees a wire document. Each wire package
  exposes extract and render functions; `normalizeMessages` counts tokens and
  image presence once for all four lanes.
- Upstream responses are streamed through natively. When the upstream pauses
  for an ACP tool call, the call is withheld, executed locally, answered, and
  the continuation is appended to the same client stream.
- Auth headers are forwarded verbatim. There is no credential rewriting, MITM,
  billing, announcement or self-update.
- A `/bili/[protocol/]<absolute-url>` envelope is authoritative for compression
  lanes too: the embedded origin is the only source of the upstream, and the
  embedded path is kept verbatim, so a host plugin routes each provider to its
  own URL. Non-lane traffic is a transparent forward proxy.
- Outbound PNG/JPEG re-encoding happens only when the longest edge exceeds
  1600 px or the payload exceeds 100 KB and the result saves at least 20%;
  GIF/WebP/BMP and tool-result images pass through.
- Upstream transport failures raise per-host alerts and open a three-strike
  circuit for 60 seconds; all four lanes answer `503` with `Retry-After`
  while it is open.

### Performance

Measured on one host with a local mock upstream (TCP_NODELAY) and a 64 MiB
Anthropic request (4096 x 16 KiB, 67,340,333 B, 16.8 M tokens):

- 0.12-0.17 s wall / 0.11-0.21 s CPU per turn with no stored segment;
- after folding 4000 messages into one summary, the upstream body drops to
  1.6 MB / 96 messages and steady turns take 0.057-0.101 s;
- a cold restart takes 0.112 s on the first turn, then 0.067-0.079 s.

This covers request read, decode/projection, identity matching, summary
rendering and outbound encoding. PostgreSQL is read once at startup for the
segments and written only when a new summary is stored or stats are flushed.
