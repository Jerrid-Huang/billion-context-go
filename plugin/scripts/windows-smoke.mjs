#!/usr/bin/env node
// Windows smoke test for the plugin installer. Uses a temporary home and a
// fake opencode.cmd, so it needs no real opencode install.
import { spawnSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const pluginRoot = path.resolve(fileURLToPath(new URL("..", import.meta.url)));
const installer = path.join(pluginRoot, "dist", "install.js");
const agents = ["claude", "codex", "pi", "omp", "opencode", "kimi", "hermes", "zcode"];

if (process.platform !== "win32") {
  console.error("windows-smoke: run this script on Windows");
  process.exit(1);
}
if (!fs.existsSync(installer)) {
  console.error("windows-smoke: run npm run build first (missing " + installer + ")");
  process.exit(1);
}

const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "bili-win-smoke-"));
const home = path.join(tmp, "home");
const fakeBin = path.join(tmp, "bin");
const envRoot = path.join(tmp, "env");
fs.mkdirSync(fakeBin, { recursive: true });
fs.writeFileSync(path.join(fakeBin, "opencode.cmd"), "@echo off\r\necho 2.1.0\r\n");

function run(args, extraEnv = {}) {
  const result = spawnSync(process.execPath, [installer, ...args], {
    encoding: "utf8",
    env: {
      ...process.env,
      PATH: fakeBin + path.delimiter + (process.env.PATH ?? ""),
      BILI_CLIENT_BIN: "opencode",
      ...extraEnv
    }
  });
  if (result.status !== 0) {
    throw new Error("installer " + args.join(" ") + " failed\nstdout:\n" + result.stdout + "\nstderr:\n" + result.stderr);
  }
  return result.stdout.trim();
}

function read(file) { return fs.readFileSync(file, "utf8"); }
function readJson(file) { return JSON.parse(read(file)); }
function check(ok, message) { if (!ok) throw new Error(message); }
function file(...parts) { return path.join(tmp, ...parts); }
function envPath(name) { return path.join(envRoot, name); }

try {
  const node = process.execPath;
  for (const agent of agents) run(["install", agent, "--home", home]);

  const claude = readJson(file("home", ".claude", "settings.json"));
  check(claude.mcpServers.bili.command === node, "claude should use process.execPath");
  const codex = read(file("home", ".codex", "config.toml"));
  check(codex.includes(`command = ${JSON.stringify(node)}`), "codex should use process.execPath");
  check(fs.existsSync(file("home", ".pi", "agent", "settings.json")), "pi settings missing");
  check(fs.existsSync(file("home", ".omp", "agent", "config.yml")), "omp config missing");
  const opencode = readJson(file("home", ".config", "opencode", "opencode.json"));
  check(Array.isArray(opencode.plugins), "opencode should use the 2.x plugins key");
  check(opencode.mcp.bili.command[0] === node, "opencode should use process.execPath");
  const shim = read(file("home", ".config", "opencode", "plugins", "billion-context-go", "index.js"));
  check(shim.includes("file:///"), "opencode shim should export a file URL");
  const kimi = readJson(file("home", ".kimi-code", "plugins", "managed", "billion-context-go", "kimi.plugin.json"));
  check(kimi.mcpServers.bili.command === node, "kimi should use process.execPath");
  const hermes = read(file("home", ".hermes", "plugins", "billion-context-go", "plugin.yaml"));
  check(hermes.includes(`command: ${JSON.stringify(node)}`), "hermes should use process.execPath");
  const zcode = readJson(file("home", ".zcode", "cli", "config.json"));
  check(zcode.mcp.servers.bili.command === node, "zcode should use process.execPath");

  for (const agent of agents) run(["remove", agent, "--home", home]);
  check(!fs.existsSync(file("home", ".claude", "settings.json")), "claude config left behind");

  const roots = {
    CLAUDE_CONFIG_DIR: envPath("claude"),
    CODEX_HOME: envPath("codex"),
    PI_CODING_AGENT_DIR: envPath("pi"),
    HERMES_HOME: envPath("hermes"),
    KIMI_CODE_HOME: envPath("kimi"),
    ZCODE_HOME: envPath("zcode"),
    OPENCODE_CONFIG: envPath("opencode/opencode.json")
  };
  for (const agent of ["claude", "codex", "pi", "omp", "kimi", "hermes", "zcode"]) run(["install", agent], roots);
  run(["install", "opencode"], roots);
  check(fs.existsSync(envPath("claude/settings.json")), "CLAUDE_CONFIG_DIR not honored");
  check(fs.existsSync(envPath("codex/config.toml")), "CODEX_HOME not honored");
  check(fs.existsSync(envPath("pi/settings.json")), "PI_CODING_AGENT_DIR not honored");
  check(fs.existsSync(envPath("pi/config.yml")), "PI_CODING_AGENT_DIR not honored for omp");
  check(fs.existsSync(envPath("hermes/plugins/billion-context-go/plugin.yaml")), "HERMES_HOME not honored");
  check(fs.existsSync(envPath("kimi/plugins/managed/billion-context-go/kimi.plugin.json")), "KIMI_CODE_HOME not honored");
  check(fs.existsSync(envPath("zcode/cli/config.json")), "ZCODE_HOME not honored");
  check(fs.existsSync(envPath("opencode/opencode.json")), "OPENCODE_CONFIG not honored");

  const xdgEnv = { ...roots, XDG_CONFIG_HOME: envPath("xdg"), OPENCODE_CONFIG: "" };
  run(["install", "opencode"], xdgEnv);
  check(fs.existsSync(envPath("xdg/opencode/opencode.json")), "XDG_CONFIG_HOME not honored");

  for (const agent of ["claude", "codex", "pi", "omp", "kimi", "hermes", "zcode"]) run(["remove", agent], roots);
  run(["remove", "opencode"], roots);
  run(["remove", "opencode"], xdgEnv);
  console.log("windows-smoke: ok");
} finally {
  fs.rmSync(tmp, { recursive: true, force: true });
}
