# billion-context-go

[English](README.md) | [中文](README.zh-CN.md)

Go implementation of [billion-context](https://github.com/ranxianglei/billion-context):
a PostgreSQL-backed context-compression proxy for AI coding agents.

## Why this build

- **Performance.** Request/response codecs and the flat unit ledger are
  implemented in Go. Bodies are parsed once, compressed history is matched by
  hash sequence, and the common path avoids a Node runtime and extra process
  hops.
- **Small storage.** The database has only three tables: `summary_blocks`,
  `stats`, and `schema_version`. There is no session store, MCP server,
  snapshot renderer, cache ledger, or web session browser.
- **Migration.** [bili-migrate](https://github.com/Jerrid-Huang/bili-migrate)
  moves the ledger between PostgreSQL and SQLite, so a deployment can be
  moved or backed up.

## Usage

### Web console

After the proxy starts, open:

<http://127.0.0.1:8787/__bili/>

### CLI

Build:

```bash
go build -o build/bili ./cmd/bili
```

Start:

```bash
./build/bili start \
  --dsn postgres:///billion_context_go \
  --addr 127.0.0.1:8787
```

The start command has two options: the PostgreSQL DSN and the listen address.
`./build/bili version` prints the version.

### Plugin

Build and install the thin harness plugin:

```bash
cd plugin
npm install
npm run build
node dist/install.js install <agent> --proxy http://127.0.0.1:8787
```

Agents: `claude`, `codex`, `pi`, `omp`, `opencode`, `kimi`, `hermes`,
`zcode`, and `dsh` (manual). Use `node dist/install.js list` to inspect
installs and `remove` to uninstall. `--home DIR` creates a portable install.

## Modes

The proxy has two ownership models for the compression tool loop:

- **proxy** (default): the proxy injects `compress`/`decompress`/`delete`/
  `search_context` into every upstream request and intercepts the model's
  calls in the wire lane, so the client never sees them.
- **agent**: the harness (through the plugin manifest) registers the tools and
  executes them itself. The proxy stops intercepting them, forwards the calls
  to the client, and serves them from `POST /__bili/plugin/tool`. Because
  refs are numbered per request and never stored, the proxy keeps the finished
  request's view in memory (blocks, units and the rendered result) for
  `agentRetentionMs` (default 30s) so a call that arrives right after the
  response still resolves the refs the model just saw. Once the window has
  passed the endpoint answers 404 and the client must send a request through
  the proxy first.

Select the mode with `mode: agent` in the config file or `BILI_MODE=agent`;
tune the window with `agentRetentionMs` / `BILI_AGENT_RETENTION_MS`.

The mode can also be switched while the proxy is running:

```bash
curl -s http://127.0.0.1:8787/__bili/mode                     # {"ok":true,"mode":"proxy","retentionMs":30000}
curl -s -X POST -d '{"mode":"agent"}' http://127.0.0.1:8787/__bili/mode
```

The web console at `/__bili/` has a `mode` button that does the same. A switch
applies from the next request (retained views are dropped), and an attached
harness plugin re-reads the manifest every few seconds, so flipping the proxy
to `agent` registers the tools in the running harness without a restart.

The `settings` button next to `mode` opens the two knobs the proxy applies
live and stores in the user config directory (`os.UserConfigDir`:
`$XDG_CONFIG_HOME` or `~/.config` on Linux, `~/Library/Application Support` on
macOS, `%AppData%` on Windows):

```bash
curl -s http://127.0.0.1:8787/__bili/settings
curl -s -X POST -d '{"agentRetentionMs":30000,"contextTarget":262144}' http://127.0.0.1:8787/__bili/settings
```

- `agentRetentionMs` (1000-600000) is the agent-mode retention window: how
  long a finished request's view stays addressable by `/__bili/plugin/tool`.
- `contextTarget` (1024-4000000) is the token count the nudge and the trailing
  context note ask the model to stay under (the suggested K).

The file is `bili-go/settings.json` under that directory; a restart re-reads
it, and its values outrank the config file and `BILI_AGENT_RETENTION_MS` for
these two knobs.

## Reference

This is a Go rewrite of the original
[billion-context](https://github.com/ranxianglei/billion-context) TypeScript
project. The plugin protocol and wire behavior follow that project; this build
is intentionally smaller and performance-focused.

## Migrating

Use [bili-migrate](https://github.com/Jerrid-Huang/bili-migrate):

```bash
bili-migrate -from postgres:///billion_context_go -to sqlite:/tmp/copy.db
bili-migrate -from sqlite:/tmp/copy.db -to postgres:///billion_context_go
```
