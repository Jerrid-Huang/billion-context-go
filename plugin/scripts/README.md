# Windows plugin installer smoke test

`windows-smoke.mjs` is the Windows CI smoke test for `../src/install.ts`.
It runs on `windows-latest` with Node 20 and Node 22.

The test uses a temporary home and a fake `opencode.cmd` that reports
`2.1.0`, so it does not need a real opencode install. It checks:

- npm `.cmd` discovery and shell-based opencode version probing;
- the opencode 2.x `plugins` key and `file://` shim export;
- `process.execPath` in every generated MCP command;
- install/remove round trips for every agent;
- `CLAUDE_CONFIG_DIR`, `CODEX_HOME`, `PI_CODING_AGENT_DIR`,
  `HERMES_HOME`, `KIMI_CODE_HOME`, `ZCODE_HOME`, `OPENCODE_CONFIG`, and
  `XDG_CONFIG_HOME` path overrides;
- cleanup of the temporary tree.

## Run locally

```powershell
cd plugin
npm install
npm run build
node scripts/windows-smoke.mjs
```

The script refuses to run on non-Windows platforms. The GitHub Actions
workflow is [`.github/workflows/windows-smoke.yml`](../../.github/workflows/windows-smoke.yml).
