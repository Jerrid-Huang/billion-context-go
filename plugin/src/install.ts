#!/usr/bin/env node
// Installer CLI for the Go billion-context harness plugins.
//
//   bili-go-plugin install <agent> [--proxy URL] [--upstream URL] [--home DIR]
//   bili-go-plugin remove <agent> [--home DIR]
//   bili-go-plugin list
//
// Every write backs an existing file up to <file>.bili-bak before the first
// modification, merges JSON keys instead of replacing the document, and keeps
// TOML/YAML edits inside "# >>> bili-go >>>" managed blocks.

import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

import { normalizeOrigin } from "./core.js";

export const AGENTS = ["dsh", "pi", "omp", "opencode", "claude", "codex", "kimi", "hermes", "zcode"] as const;
export type Agent = (typeof AGENTS)[number];

export const DEFAULT_PROXY_ORIGIN = "http://127.0.0.1:8787";

const MANAGED_START = "# >>> bili-go >>>";
const MANAGED_END = "# <<< bili-go <<<";

type CliOptions = {
  proxy: string;
  upstream?: string;
  home: string;
  homeExplicit: boolean;
};

type JsonObject = Record<string, unknown>;

function isRecord(value: unknown): value is JsonObject {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}

function messageOf(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

function packageRoot(): string {
  return path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
}

function distFile(...segments: string[]): string {
  return path.join(packageRoot(), "dist", ...segments);
}

function packageVersion(): string {
  try {
    const parsed = JSON.parse(fs.readFileSync(path.join(packageRoot(), "package.json"), "utf8")) as { version?: unknown };
    return typeof parsed.version === "string" ? parsed.version : "0.1.1";
  } catch {
    return "0.1.1";
  }
}

function envDir(opts: CliOptions, ...names: string[]): string | undefined {
  if (opts.homeExplicit) return undefined;
  for (const name of names) {
    const raw = process.env[name]?.trim();
    if (raw !== undefined && raw.length > 0) return path.resolve(raw);
  }
  return undefined;
}

function homeDir(opts: CliOptions, ...segments: string[]): string {
  return path.join(opts.home, ...segments);
}

function readText(file: string): string | undefined {
  try {
    return fs.readFileSync(file, "utf8");
  } catch (error) {
    if ((error as NodeJS.ErrnoException).code === "ENOENT") return undefined;
    throw error;
  }
}

function readJson(file: string): JsonObject {
  const text = readText(file);
  if (text === undefined || text.trim().length === 0) return {};
  let parsed: unknown;
  try {
    parsed = JSON.parse(text);
  } catch (error) {
    throw new Error(`${file}: not valid JSON (${messageOf(error)}) - fix it or restore ${path.basename(file)}.bili-bak first; refusing to overwrite`);
  }
  if (!isRecord(parsed)) throw new Error(`${file}: expected a JSON object at top level; refusing to overwrite`);
  return parsed;
}

function jsonText(data: unknown): string {
  return `${JSON.stringify(data, null, 2)}\n`;
}

function hashText(text: string): string {
  return createHash("sha256").update(text).digest("hex");
}

function lastFile(file: string): string {
  return `${file}.bili-last`;
}

function backupBeforeWrite(file: string): void {
  if (!fs.existsSync(file)) return;
  const current = fs.readFileSync(file, "utf8");
  const last = readText(lastFile(file));
  if (last !== undefined && last.trim() === hashText(current)) return;
  const backup = `${file}.bili-bak`;
  if (!fs.existsSync(backup)) fs.copyFileSync(file, backup);
}

function writeText(file: string, text: string): void {
  fs.mkdirSync(path.dirname(file), { recursive: true });
  backupBeforeWrite(file);
  fs.writeFileSync(file, text);
  fs.writeFileSync(lastFile(file), `${hashText(text)}\n`);
}

function writeTextNoBackup(file: string, text: string): void {
  fs.mkdirSync(path.dirname(file), { recursive: true });
  fs.writeFileSync(file, text);
  fs.rmSync(lastFile(file), { force: true });
}

function deleteManagedFile(file: string): void {
  fs.rmSync(file, { force: true });
  fs.rmSync(lastFile(file), { force: true });
}

function writeJsonChanged(file: string, data: JsonObject): boolean {
  const text = jsonText(data);
  if (readText(file) === text) return false;
  writeText(file, text);
  return true;
}

function restoreBackup(file: string): boolean {
  const backup = `${file}.bili-bak`;
  if (!fs.existsSync(backup)) return false;
  fs.mkdirSync(path.dirname(file), { recursive: true });
  fs.copyFileSync(backup, file);
  fs.rmSync(backup);
  fs.rmSync(lastFile(file), { force: true });
  return true;
}

function objectField(data: JsonObject, key: string, file: string): JsonObject {
  const value = data[key];
  if (value === undefined) return {};
  if (!isRecord(value)) throw new Error(`${file}: "${key}" must be a JSON object`);
  return value;
}

function removeManagedBlock(text: string): { text: string; found: boolean } {
  const kept: string[] = [];
  let inside = false;
  let found = false;
  for (const line of text.split("\n")) {
    if (!inside && line.trim() === MANAGED_START) {
      inside = true;
      found = true;
      continue;
    }
    if (inside) {
      if (line.trim() === MANAGED_END) inside = false;
      continue;
    }
    kept.push(line);
  }
  if (inside) throw new Error(`unterminated ${MANAGED_START} block; refusing to edit`);
  return { text: kept.join("\n"), found };
}

function joinManagedBlock(base: string, block: string): string {
  const trimmed = base.replace(/\s+$/, "");
  return trimmed.length === 0 ? block : `${trimmed}\n\n${block}`;
}

function normalizeAfterRemoval(text: string): string {
  const trimmed = text.replace(/^\s*\n/, "").replace(/\s+$/, "");
  return trimmed.length === 0 ? "" : `${trimmed}\n`;
}

function wrapUpstream(proxy: string, upstream: string): string {
  const prefix = `${proxy.replace(/\/+$/, "")}/bili/`;
  return upstream.startsWith(prefix) ? upstream : `${prefix}${upstream}`;
}

function isRoutedBaseUrl(value: string): boolean {
  return /^https?:\/\/[^/\s]+\/bili\/https?:\/\//.test(value);
}

function isScriptPath(value: string, script: string): boolean {
  const normalized = value.replaceAll("\\", "/");
  return normalized === `dist/${script}` || normalized.endsWith(`/dist/${script}`);
}

function entryUsesScript(entry: unknown, script: string): boolean {
  if (!isRecord(entry)) return false;
  const args = Array.isArray(entry.args) ? entry.args : [];
  return args.some((arg) => typeof arg === "string" && isScriptPath(arg, script));
}

function commandUsesScript(entry: unknown, script: string): boolean {
  if (!isRecord(entry)) return false;
  const command = Array.isArray(entry.command) ? entry.command : [];
  return command.some((arg) => typeof arg === "string" && isScriptPath(arg, script));
}

function yamlScalar(value: string): string {
  return /^[A-Za-z0-9_./:-]+$/.test(value) ? value : JSON.stringify(value);
}

function topLevelYamlKey(line: string, key: string): "key" | "inline" | undefined {
  if (line.length !== line.trimStart().length) return undefined;
  if (!line.startsWith(`${key}:`)) return undefined;
  const rest = line.slice(key.length + 1).trim();
  if (rest.length === 0 || rest.startsWith("#")) return "key";
  return "inline";
}

function insertYamlListEntry(text: string, key: string, value: string): string {
  const lines = text.split("\n");
  let keyIndex = -1;
  for (let index = 0; index < lines.length; index += 1) {
    const parsed = topLevelYamlKey(lines[index]!, key);
    if (parsed === undefined) continue;
    if (parsed === "inline") throw new Error(`"${key}:" uses an inline value; convert it to a YAML block list first`);
    if (keyIndex !== -1) throw new Error(`multiple "${key}:" keys; refusing to edit`);
    keyIndex = index;
  }
  const item = `- ${yamlScalar(value)}`;
  if (keyIndex === -1) {
    const trimmed = text.replace(/\s+$/, "");
    const block = [MANAGED_START, `${key}:`, `  ${item}`, MANAGED_END].join("\n");
    return trimmed.length === 0 ? `${block}\n` : `${trimmed}\n\n${block}\n`;
  }
  let insertAt = keyIndex + 1;
  let indent = "  ";
  for (let index = keyIndex + 1; index < lines.length; index += 1) {
    const line = lines[index]!;
    const trimmed = line.trim();
    if (trimmed.length === 0 || trimmed.startsWith("#")) continue;
    const leading = line.length - line.trimStart().length;
    if (trimmed === "-" || trimmed.startsWith("- ")) {
      indent = line.slice(0, leading);
      insertAt = index + 1;
      continue;
    }
    if (leading > 0) {
      insertAt = index + 1;
      continue;
    }
    break;
  }
  lines.splice(insertAt, 0, `${indent}${MANAGED_START}`, `${indent}${item}`, `${indent}${MANAGED_END}`);
  return lines.join("\n");
}

function removeYamlListEntry(text: string, key: string, value: string): { text: string; found: boolean } {
  const lines = text.split("\n");
  let keyIndex = -1;
  for (let index = 0; index < lines.length; index += 1) {
    if (topLevelYamlKey(lines[index]!, key) === "key") {
      keyIndex = index;
      break;
    }
  }
  if (keyIndex === -1) return { text, found: false };
  let blockEnd = lines.length;
  for (let index = keyIndex + 1; index < lines.length; index += 1) {
    const line = lines[index]!;
    const trimmed = line.trim();
    if (trimmed.length === 0 || trimmed.startsWith("#")) continue;
    const leading = line.length - line.trimStart().length;
    if (trimmed === "-" || trimmed.startsWith("- ") || leading > 0) continue;
    blockEnd = index;
    break;
  }
  let found = false;
  const kept: string[] = [];
  for (let index = 0; index < lines.length; index += 1) {
    if (index > keyIndex && index < blockEnd) {
      const trimmed = lines[index]!.trim();
      if (trimmed.startsWith("- ")) {
        let item = trimmed.slice(2).trim();
        if (item.length >= 2 && ((item.startsWith('"') && item.endsWith('"')) || (item.startsWith("'") && item.endsWith("'")))) {
          item = item.slice(1, -1);
        }
        if (item === value) {
          found = true;
          continue;
        }
      }
    }
    kept.push(lines[index]!);
  }
  return { text: kept.join("\n"), found };
}

// --- claude ---

function claudeFile(opts: CliOptions): string {
  return path.join(envDir(opts, "CLAUDE_CONFIG_DIR") ?? homeDir(opts, ".claude"), "settings.json");
}

function claudeMcpEntry(opts: CliOptions): JsonObject {
  return {
    command: process.execPath,
    args: [distFile("mcp.js")],
    env: {
      BILLION_CONTEXT_GO_PROXY: opts.proxy,
      BILI_CONVERSATION_ID: "${CLAUDE_CODE_SESSION_ID}"
    }
  };
}

function claudeInstall(opts: CliOptions): string {
  const file = claudeFile(opts);
  const data = readJson(file);
  const hadEnv = data.env !== undefined;
  const env = objectField(data, "env", file);
  const servers = objectField(data, "mcpServers", file);
  if (opts.upstream !== undefined) env.ANTHROPIC_BASE_URL = wrapUpstream(opts.proxy, opts.upstream);
  if (hadEnv || Object.keys(env).length > 0) data.env = env;
  servers.bili = claudeMcpEntry(opts);
  data.mcpServers = servers;
  const changed = writeJsonChanged(file, data);
  if (!changed) return `claude: already installed (${file})`;
  const routing = opts.upstream !== undefined ? `env.ANTHROPIC_BASE_URL -> ${wrapUpstream(opts.proxy, opts.upstream)}` : "MCP only (no --upstream; existing model routing untouched)";
  return `claude: installed -> ${file} (${routing})`;
}

function claudeRemove(opts: CliOptions): string {
  const file = claudeFile(opts);
  if (restoreBackup(file)) return `claude: restored ${file} from ${path.basename(file)}.bili-bak`;
  if (!fs.existsSync(file)) return `claude: not installed (${file})`;
  const data = readJson(file);
  let removed = false;
  const servers = isRecord(data.mcpServers) ? data.mcpServers : undefined;
  if (servers !== undefined && entryUsesScript(servers.bili, "mcp.js")) {
    delete servers.bili;
    removed = true;
    if (Object.keys(servers).length === 0) delete data.mcpServers;
  }
  const env = isRecord(data.env) ? data.env : undefined;
  if (env !== undefined && typeof env.ANTHROPIC_BASE_URL === "string" && isRoutedBaseUrl(env.ANTHROPIC_BASE_URL)) {
    delete env.ANTHROPIC_BASE_URL;
    removed = true;
    if (Object.keys(env).length === 0) delete data.env;
  }
  if (!removed) return `claude: not installed (${file})`;
  if (Object.keys(data).length === 0) {
    deleteManagedFile(file);
  } else {
    writeTextNoBackup(file, jsonText(data));
  }
  return `claude: removed from ${file}`;
}

function claudeInstalled(opts: CliOptions): boolean {
  try {
    const data = readJson(claudeFile(opts));
    const servers = isRecord(data.mcpServers) ? data.mcpServers : undefined;
    return servers !== undefined && entryUsesScript(servers.bili, "mcp.js");
  } catch {
    return false;
  }
}

// --- codex ---

function codexFile(opts: CliOptions): string {
  return path.join(envDir(opts, "CODEX_HOME") ?? homeDir(opts, ".codex"), "config.toml");
}

function tomlString(value: string): string {
  return JSON.stringify(value);
}

function codexBlock(opts: CliOptions): string {
  const lines = [MANAGED_START];
  lines.push(
    "[mcp_servers.bili]",
    `command = ${tomlString(process.execPath)}`,
    `args = [${tomlString(distFile("mcp.js"))}]`,
    `env = { BILLION_CONTEXT_GO_PROXY = ${tomlString(opts.proxy)} }`
  );
  if (opts.upstream !== undefined) {
    lines.push(
      "",
      "# Select this provider with model_provider = \"bili\" in the root table.",
      "[model_providers.bili]",
      'name = "billion-context-go"',
      `base_url = ${tomlString(wrapUpstream(opts.proxy, opts.upstream))}`
    );
  }
  lines.push(MANAGED_END, "");
  return lines.join("\n");
}

function codexInstall(opts: CliOptions): string {
  const file = codexFile(opts);
  const current = readText(file) ?? "";
  const base = removeManagedBlock(current).text;
  const next = joinManagedBlock(base, codexBlock(opts));
  if (next === current) return `codex: already installed (${file})`;
  writeText(file, next);
  return `codex: installed -> ${file} (managed block${opts.upstream !== undefined ? ` with provider base_url ${wrapUpstream(opts.proxy, opts.upstream)}` : ""})`;
}

function codexRemove(opts: CliOptions): string {
  const file = codexFile(opts);
  if (restoreBackup(file)) return `codex: restored ${file} from ${path.basename(file)}.bili-bak`;
  const current = readText(file);
  if (current === undefined) return `codex: not installed (${file})`;
  const stripped = removeManagedBlock(current);
  if (!stripped.found) return `codex: not installed (${file})`;
  const cleaned = normalizeAfterRemoval(stripped.text);
  if (cleaned.length === 0) deleteManagedFile(file);
  else writeTextNoBackup(file, cleaned);
  return `codex: removed from ${file}`;
}

function codexInstalled(opts: CliOptions): boolean {
  try {
    const text = readText(codexFile(opts));
    return text !== undefined && text.includes(MANAGED_START) && text.includes("[mcp_servers.bili]");
  } catch {
    return false;
  }
}

// --- pi ---

function piFile(opts: CliOptions): string {
  return path.join(envDir(opts, "PI_CODING_AGENT_DIR", "PI_HOME") ?? homeDir(opts, ".pi", "agent"), "settings.json");
}

function piEntry(): string {
  return packageRoot();
}

function piInstall(opts: CliOptions): string {
  const file = piFile(opts);
  const data = readJson(file);
  const rawPackages = Array.isArray(data.packages) ? (data.packages as unknown[]) : [];
  const entry = piEntry();
  if (rawPackages.some((item) => item === entry)) return `pi: already installed (${file})`;
  data.packages = [...rawPackages, entry];
  writeJsonChanged(file, data);
  return `pi: installed -> ${file} packages += ${entry}`;
}

function piRemove(opts: CliOptions): string {
  const file = piFile(opts);
  if (restoreBackup(file)) return `pi: restored ${file} from ${path.basename(file)}.bili-bak`;
  if (!fs.existsSync(file)) return `pi: not installed (${file})`;
  const data = readJson(file);
  const rawPackages = Array.isArray(data.packages) ? (data.packages as unknown[]) : [];
  const kept = rawPackages.filter((item) => item !== piEntry());
  if (kept.length === rawPackages.length) return `pi: not installed (${file})`;
  if (kept.length === 0) delete data.packages;
  else data.packages = kept;
  if (Object.keys(data).length === 0) deleteManagedFile(file);
  else writeTextNoBackup(file, jsonText(data));
  return `pi: removed from ${file}`;
}

function piInstalled(opts: CliOptions): boolean {
  try {
    const data = readJson(piFile(opts));
    return Array.isArray(data.packages) && data.packages.some((item) => item === piEntry());
  } catch {
    return false;
  }
}

// --- omp ---

function ompFile(opts: CliOptions): string {
  let base = envDir(opts, "PI_CODING_AGENT_DIR") ?? homeDir(opts, ".omp", "agent");
  if (base.endsWith("-bili") && base.length > "-bili".length) base = base.slice(0, -"-bili".length);
  return path.join(base, "config.yml");
}

function ompEntry(): string {
  return distFile("agent", "omp-native.js");
}

function ompInstall(opts: CliOptions): string {
  const file = ompFile(opts);
  const current = readText(file) ?? "";
  const base = removeManagedBlock(current).text;
  const next = insertYamlListEntry(base, "extensions", ompEntry());
  if (next === current) return `omp: already installed (${file})`;
  writeText(file, next);
  return `omp: installed -> ${file} extensions += ${ompEntry()}`;
}

function ompRemove(opts: CliOptions): string {
  const file = ompFile(opts);
  if (restoreBackup(file)) return `omp: restored ${file} from ${path.basename(file)}.bili-bak`;
  const current = readText(file);
  if (current === undefined) return `omp: not installed (${file})`;
  const stripped = removeManagedBlock(current);
  let next = stripped.found ? stripped.text : current;
  let removed = stripped.found;
  if (!removed) {
    const plain = removeYamlListEntry(current, "extensions", ompEntry());
    next = plain.text;
    removed = plain.found;
  }
  if (!removed) return `omp: not installed (${file})`;
  const cleaned = normalizeAfterRemoval(next);
  if (cleaned.length === 0) deleteManagedFile(file);
  else writeTextNoBackup(file, cleaned);
  return `omp: removed from ${file}`;
}

function ompInstalled(opts: CliOptions): boolean {
  try {
    const text = readText(ompFile(opts));
    return text !== undefined && text.includes(MANAGED_START) && text.includes(ompEntry());
  } catch {
    return false;
  }
}

// --- opencode ---

function opencodeFile(opts: CliOptions): string {
  const explicit = envDir(opts, "OPENCODE_CONFIG");
  if (explicit !== undefined) return explicit;
  const xdg = envDir(opts, "XDG_CONFIG_HOME");
  const dir = path.join(xdg ?? homeDir(opts, ".config"), "opencode");
  for (const name of ["opencode.json", "config.json"]) {
    const candidate = path.join(dir, name);
    if (fs.existsSync(candidate)) return candidate;
  }
  return path.join(dir, "opencode.json");
}

function opencodeEntry(): string {
  return distFile("agent", "opencode-native.js");
}

const opencodeMajorCache = new Map<string, number>();

function resolveExecutable(command: string): { command: string; viaShell: boolean } {
  if (process.platform !== "win32") return { command, viaShell: false };
  const hasPath = command.includes("/") || command.includes("\\");
  const hasExtension = /\.[A-Za-z0-9]+$/.test(command);
  if (hasPath || hasExtension) return { command, viaShell: /\.(cmd|bat)$/i.test(command) };
  const dirs = (process.env.PATH ?? process.env.Path ?? "").split(path.delimiter).filter((dir) => dir.length > 0);
  const exts = (process.env.PATHEXT ?? ".COM;.EXE;.BAT;.CMD").split(";").filter((ext) => ext.length > 0);
  for (const dir of dirs) {
    for (const ext of exts) {
      const candidate = path.join(dir, command + ext.toLowerCase());
      if (fs.existsSync(candidate)) return { command: candidate, viaShell: /\.(cmd|bat)$/i.test(candidate) };
    }
  }
  return { command, viaShell: false };
}

function detectOpencodeMajor(): number {
  const command = process.env.BILI_CLIENT_BIN?.trim() || "opencode";
  const cached = opencodeMajorCache.get(command);
  if (cached !== undefined) return cached;
  let major = 1;
  try {
    const resolved = resolveExecutable(command);
    const output = resolved.viaShell
      ? execFileSync(`"${resolved.command.replaceAll("%", "%%")}" --version`, { shell: true, timeout: 5_000, encoding: "utf8", stdio: ["ignore", "pipe", "ignore"], windowsHide: true })
      : execFileSync(resolved.command, ["--version"], { timeout: 5_000, encoding: "utf8", stdio: ["ignore", "pipe", "ignore"], windowsHide: true });
    const match = /(\d+)\s*\./.exec(output);
    if (match !== null) major = Number.parseInt(match[1]!, 10);
  } catch {
    major = 1;
  }
  opencodeMajorCache.set(command, major);
  return major;
}

function opencodeShimDir(file: string): string {
  return path.join(path.dirname(file), "plugins", "billion-context-go");
}

function opencodeShimIndex(file: string): string {
  return path.join(opencodeShimDir(file), "index.js");
}

function opencodeShimText(opts: CliOptions, native: string): string {
  return [
    `if (!process.env.BILLION_CONTEXT_GO_PROXY) process.env.BILLION_CONTEXT_GO_PROXY = ${JSON.stringify(opts.proxy)};`,
    `export { default } from ${JSON.stringify(pathToFileURL(native).href)};`,
    ""
  ].join("\n");
}

function removeOpencodeShim(file: string): boolean {
  const dir = opencodeShimDir(file);
  const text = readText(opencodeShimIndex(file));
  if (text === undefined || !text.includes("opencode-native.js") || !text.includes("export { default }")) return false;
  fs.rmSync(dir, { recursive: true, force: true });
  return true;
}

function opencodePluginKey(major: number): "plugin" | "plugins" {
  return major >= 2 ? "plugins" : "plugin";
}

function stripOpencodeEntry(data: JsonObject, key: "plugin" | "plugins", isOurs: (value: unknown) => boolean): void {
  const raw = data[key];
  if (Array.isArray(raw)) {
    const kept = raw.filter((item) => !isOurs(item));
    if (kept.length === raw.length) return;
    if (kept.length === 0) delete data[key];
    else data[key] = kept;
    return;
  }
  if (!isRecord(raw)) return;
  const next = { ...raw };
  let hit = false;
  for (const name of Object.keys(next)) {
    if (!isOurs(name)) continue;
    delete next[name];
    hit = true;
  }
  if (!hit) return;
  if (Object.keys(next).length === 0) delete data[key];
  else data[key] = next;
}

function applyOpencodePluginEntry(data: JsonObject, entry: string, major: number, shimDir: string): void {
  const native = opencodeEntry();
  const isOurs = (value: unknown): boolean => value === native || value === shimDir;
  const key = opencodePluginKey(major);
  stripOpencodeEntry(data, key === "plugin" ? "plugins" : "plugin", isOurs);
  const raw = data[key];
  if (raw === undefined) {
    data[key] = [entry];
    return;
  }
  if (Array.isArray(raw)) {
    const kept = raw.filter((item) => !isOurs(item));
    if (kept.length === raw.length && raw.some((item) => item === entry)) return;
    data[key] = [...kept, entry];
    return;
  }
  if (isRecord(raw)) {
    const next: JsonObject = {};
    for (const [name, value] of Object.entries(raw)) {
      if (!isOurs(name)) next[name] = value;
    }
    next[entry] = true;
    data[key] = next;
    return;
  }
  throw new Error(`opencode: "${key}" must be an array or object`);
}

function opencodeInstall(opts: CliOptions): string {
  const file = opencodeFile(opts);
  const data = readJson(file);
  const major = detectOpencodeMajor();
  const native = opencodeEntry();
  const shimDir = opencodeShimDir(file);
  let shimChanged = false;
  let entry = native;
  if (major >= 2) {
    entry = shimDir;
    const index = opencodeShimIndex(file);
    const want = opencodeShimText(opts, native);
    if (readText(index) !== want) {
      writeText(index, want);
      shimChanged = true;
    }
  } else if (removeOpencodeShim(file)) {
    shimChanged = true;
  }
  const mcp = objectField(data, "mcp", file);
  mcp.bili = {
    type: "local",
    command: [process.execPath, distFile("mcp.js")],
    enabled: true,
    environment: { BILLION_CONTEXT_GO_PROXY: opts.proxy }
  };
  data.mcp = mcp;
  applyOpencodePluginEntry(data, entry, major, shimDir);
  const changed = writeJsonChanged(file, data);
  const mode = major >= 2 ? " (2.x directory shim)" : "";
  return changed || shimChanged
    ? `opencode: installed -> ${file} (mcp.bili + plugin ${entry}${mode})`
    : `opencode: already installed (${file})`;
}

function opencodeRemove(opts: CliOptions): string {
  const file = opencodeFile(opts);
  const shimRemoved = removeOpencodeShim(file);
  if (restoreBackup(file)) return `opencode: restored ${file} from ${path.basename(file)}.bili-bak${shimRemoved ? " (removed 2.x shim)" : ""}`;
  if (!fs.existsSync(file)) {
    return shimRemoved ? `opencode: removed 2.x shim ${opencodeShimDir(file)}` : `opencode: not installed (${file})`;
  }
  const data = readJson(file);
  let removed = shimRemoved;
  const mcp = isRecord(data.mcp) ? data.mcp : undefined;
  if (mcp !== undefined && commandUsesScript(mcp.bili, "mcp.js")) {
    delete mcp.bili;
    removed = true;
    if (Object.keys(mcp).length === 0) delete data.mcp;
  }
  const entries = [opencodeEntry(), opencodeShimDir(file)];
  for (const key of ["plugin", "plugins"] as const) {
    const raw = data[key];
    if (Array.isArray(raw)) {
      const kept = raw.filter((item) => !entries.some((entry) => entry === item));
      if (kept.length !== raw.length) {
        removed = true;
        if (kept.length === 0) delete data[key];
        else data[key] = kept;
      }
    } else if (isRecord(raw)) {
      const next = { ...raw };
      let hit = false;
      for (const entry of entries) {
        if (next[entry] !== undefined) {
          delete next[entry];
          hit = true;
        }
      }
      if (hit) {
        removed = true;
        if (Object.keys(next).length === 0) delete data[key];
        else data[key] = next;
      }
    }
  }
  if (!removed) return `opencode: not installed (${file})`;
  if (Object.keys(data).length === 0) deleteManagedFile(file);
  else writeTextNoBackup(file, jsonText(data));
  return `opencode: removed from ${file}`;
}

function opencodeInstalled(opts: CliOptions): boolean {
  try {
    const file = opencodeFile(opts);
    const data = readJson(file);
    const mcp = isRecord(data.mcp) ? data.mcp : undefined;
    if (mcp !== undefined && commandUsesScript(mcp.bili, "mcp.js")) return true;
    const entries = [opencodeEntry(), opencodeShimDir(file)];
    return ["plugin", "plugins"].some((key) => {
      const raw = data[key];
      if (Array.isArray(raw)) return raw.some((item) => entries.some((entry) => entry === item));
      return isRecord(raw) && entries.some((entry) => raw[entry] !== undefined);
    });
  } catch {
    return false;
  }
}
// --- kimi ---

function kimiHome(opts: CliOptions): string {
  const explicit = envDir(opts, "KIMI_CODE_HOME");
  if (explicit !== undefined) return explicit;
  const modern = homeDir(opts, ".kimi-code");
  const legacy = homeDir(opts, ".kimi");
  return fs.existsSync(modern) || !fs.existsSync(legacy) ? modern : legacy;
}

function kimiDir(opts: CliOptions): string {
  return path.join(kimiHome(opts), "plugins", "managed", "billion-context-go");
}

function kimiManifestFile(opts: CliOptions): string {
  return path.join(kimiDir(opts), "kimi.plugin.json");
}

function kimiManifest(opts: CliOptions): JsonObject {
  return {
    name: "billion-context-go",
    version: packageVersion(),
    description: "Thin MCP bridge to the Go billion-context proxy",
    mcpServers: {
      bili: {
        command: process.execPath,
        args: [distFile("mcp.js")],
        env: { BILLION_CONTEXT_GO_PROXY: opts.proxy }
      }
    }
  };
}

function kimiInstall(opts: CliOptions): string {
  const file = kimiManifestFile(opts);
  const changed = writeJsonChanged(file, kimiManifest(opts));
  return changed ? `kimi: installed -> ${file}` : `kimi: already installed (${file})`;
}

function kimiInstalled(opts: CliOptions): boolean {
  try {
    const data = readJson(kimiManifestFile(opts));
    const servers = isRecord(data.mcpServers) ? data.mcpServers : undefined;
    return servers !== undefined && entryUsesScript(servers.bili, "mcp.js");
  } catch {
    return false;
  }
}

function kimiRemove(opts: CliOptions): string {
  const dir = kimiDir(opts);
  const file = kimiManifestFile(opts);
  if (restoreBackup(file)) return `kimi: restored ${file} from ${path.basename(file)}.bili-bak`;
  if (!fs.existsSync(dir)) return `kimi: not installed (${dir})`;
  if (fs.existsSync(file) && !kimiInstalled(opts)) return `kimi: not installed (${dir})`;
  fs.rmSync(dir, { recursive: true, force: true });
  return `kimi: removed ${dir}`;
}

// --- hermes ---

function hermesDir(opts: CliOptions): string {
  return path.join(envDir(opts, "HERMES_HOME") ?? homeDir(opts, ".hermes"), "plugins", "billion-context-go");
}

function hermesFile(opts: CliOptions): string {
  return path.join(hermesDir(opts), "plugin.yaml");
}

function hermesYaml(opts: CliOptions): string {
  const lines = [
    MANAGED_START,
    "# Model routing needs an MCP-capable host: the Go proxy has no MITM.",
    "name: billion-context-go",
    `version: ${yamlScalar(packageVersion())}`,
    `description: "Thin MCP bridge to the Go billion-context proxy"`,
    "mcpServers:",
    "  bili:",
    `    command: ${yamlScalar(process.execPath)}`,
    "    args:",
    `      - ${yamlScalar(distFile("mcp.js"))}`,
    "    env:",
    `      BILLION_CONTEXT_GO_PROXY: ${yamlScalar(opts.proxy)}`,
    MANAGED_END,
    ""
  ];
  return lines.join("\n");
}

function hermesInstall(opts: CliOptions): string {
  const file = hermesFile(opts);
  const text = hermesYaml(opts);
  if (readText(file) === text) return `hermes: already installed (${file})`;
  writeText(file, text);
  return `hermes: installed -> ${file}`;
}

function hermesInstalled(opts: CliOptions): boolean {
  try {
    const text = readText(hermesFile(opts));
    return text !== undefined && text.includes(MANAGED_START) && text.includes("mcpServers:") && text.includes("mcp.js");
  } catch {
    return false;
  }
}

function hermesRemove(opts: CliOptions): string {
  const dir = hermesDir(opts);
  const file = hermesFile(opts);
  if (restoreBackup(file)) return `hermes: restored ${file} from ${path.basename(file)}.bili-bak`;
  if (!fs.existsSync(dir)) return `hermes: not installed (${dir})`;
  if (!hermesInstalled(opts)) return `hermes: not installed (${dir})`;
  fs.rmSync(dir, { recursive: true, force: true });
  return `hermes: removed ${dir}`;
}

// --- zcode ---

function zcodeFile(opts: CliOptions): string {
  return path.join(envDir(opts, "ZCODE_HOME") ?? homeDir(opts, ".zcode"), "cli", "config.json");
}

function zcodeInstall(opts: CliOptions): string {
  const file = zcodeFile(opts);
  const data = readJson(file);
  const hooks = objectField(data, "hooks", file);
  hooks.enabled = true;
  data.hooks = hooks;
  const mcp = objectField(data, "mcp", file);
  const servers = objectField(mcp, "servers", file);
  servers.bili = {
    type: "stdio",
    command: process.execPath,
    args: [distFile("mcp.js")],
    env: { BILLION_CONTEXT_GO_PROXY: opts.proxy }
  };
  mcp.servers = servers;
  data.mcp = mcp;
  const changed = writeJsonChanged(file, data);
  return changed ? `zcode: installed -> ${file} (mcp.servers.bili, hooks.enabled=true)` : `zcode: already installed (${file})`;
}

function zcodeInstalled(opts: CliOptions): boolean {
  try {
    const data = readJson(zcodeFile(opts));
    const hooks = isRecord(data.hooks) ? data.hooks : undefined;
    const mcp = isRecord(data.mcp) ? data.mcp : undefined;
    const servers = mcp !== undefined && isRecord(mcp.servers) ? mcp.servers : undefined;
    return hooks?.enabled === true && servers !== undefined && entryUsesScript(servers.bili, "mcp.js");
  } catch {
    return false;
  }
}

function zcodeRemove(opts: CliOptions): string {
  const file = zcodeFile(opts);
  if (restoreBackup(file)) return `zcode: restored ${file} from ${path.basename(file)}.bili-bak`;
  if (!fs.existsSync(file)) return `zcode: not installed (${file})`;
  const data = readJson(file);
  let removed = false;
  const mcp = isRecord(data.mcp) ? data.mcp : undefined;
  const servers = mcp !== undefined && isRecord(mcp.servers) ? mcp.servers : undefined;
  if (servers !== undefined && entryUsesScript(servers.bili, "mcp.js")) {
    delete servers.bili;
    removed = true;
    if (Object.keys(servers).length === 0) delete mcp!.servers;
    if (Object.keys(mcp!).length === 0) delete data.mcp;
  }
  const hooks = isRecord(data.hooks) ? data.hooks : undefined;
  if (hooks !== undefined && hooks.enabled === true) {
    delete hooks.enabled;
    removed = true;
    if (Object.keys(hooks).length === 0) delete data.hooks;
  }
  if (!removed) return `zcode: not installed (${file})`;
  if (Object.keys(data).length === 0) deleteManagedFile(file);
  else writeTextNoBackup(file, jsonText(data));
  return `zcode: removed from ${file}`;
}

// --- dsh ---

function dshInstall(opts: CliOptions): string {
  return [
    "dsh: no files written (dsh profiles are never edited silently) - two supported routes:",
    `  1. profile bundle:`,
    `       dsh plugin --profile <profile> add ${packageRoot()}`,
    `     then add "billion-context-go-plugin" to dsh.profile.bundles in`,
    `       ~/.dsh/profiles/<profile>/package.json`,
    `     and remove the reference "billion-context" entry (two compression plugins`,
    `     would both intercept model traffic).`,
    `  2. attach env (the reference plugin, no Go plugin): BILLION_CONTEXT_ATTACH=${opts.proxy}`,
    `     exported before starting dsh; this routes through the Go proxy but keeps`,
    `     the reference plugin's host-side behaviour.`
  ].join("\n");
}

function dshRemove(_opts: CliOptions): string {
  return "dsh: no files written by this installer; remove a profile bundle through the dsh plugin channel or unset BILLION_CONTEXT_ATTACH";
}

// --- status and CLI ---

function agentInstalled(agent: Agent, opts: CliOptions): boolean {
  switch (agent) {
    case "pi": return piInstalled(opts);
    case "omp": return ompInstalled(opts);
    case "claude": return claudeInstalled(opts);
    case "codex": return codexInstalled(opts);
    case "opencode": return opencodeInstalled(opts);
    case "dsh": return false;
    case "kimi": return kimiInstalled(opts);
    case "hermes": return hermesInstalled(opts);
    case "zcode": return zcodeInstalled(opts);
  }
}

function agentPaths(agent: Agent, opts: CliOptions): string[] {
  switch (agent) {
    case "pi": return [piFile(opts)];
    case "omp": return [ompFile(opts)];
    case "claude": return [claudeFile(opts)];
    case "codex": return [codexFile(opts)];
    case "opencode": return [opencodeFile(opts)];
    case "dsh": return [];
    case "kimi": return [kimiManifestFile(opts)];
    case "hermes": return [hermesFile(opts)];
    case "zcode": return [zcodeFile(opts)];
  }
}

function installAgent(agent: Agent, opts: CliOptions): string {
  switch (agent) {
    case "pi": return piInstall(opts);
    case "omp": return ompInstall(opts);
    case "claude": return claudeInstall(opts);
    case "codex": return codexInstall(opts);
    case "opencode": return opencodeInstall(opts);
    case "dsh": return dshInstall(opts);
    case "kimi": return kimiInstall(opts);
    case "hermes": return hermesInstall(opts);
    case "zcode": return zcodeInstall(opts);
  }
}

function removeAgent(agent: Agent, opts: CliOptions): string {
  switch (agent) {
    case "pi": return piRemove(opts);
    case "omp": return ompRemove(opts);
    case "claude": return claudeRemove(opts);
    case "codex": return codexRemove(opts);
    case "opencode": return opencodeRemove(opts);
    case "dsh": return dshRemove(opts);
    case "kimi": return kimiRemove(opts);
    case "hermes": return hermesRemove(opts);
    case "zcode": return zcodeRemove(opts);
  }
}

function isAgent(value: string): value is Agent {
  return (AGENTS as readonly string[]).includes(value);
}

function renderList(opts: CliOptions): string {
  const rows = AGENTS.map((agent) => {
    let installed = false;
    try {
      installed = agentInstalled(agent, opts);
    } catch {
      installed = false;
    }
    const paths = agent === "dsh"
      ? "manual (dsh profile bundle / BILLION_CONTEXT_ATTACH)"
      : installed ? agentPaths(agent, opts).join(", ") : "-";
    return { agent, status: installed ? "installed" : "missing", paths };
  });
  const headers = { agent: "agent", status: "status", paths: "paths touched" };
  const widths = {
    agent: Math.max(headers.agent.length, ...rows.map((row) => row.agent.length)),
    status: Math.max(headers.status.length, ...rows.map((row) => row.status.length)),
    paths: Math.max(headers.paths.length, ...rows.map((row) => row.paths.length))
  };
  const line = (a: string, s: string, p: string): string => `${a.padEnd(widths.agent)}  ${s.padEnd(widths.status)}  ${p.padEnd(widths.paths)}`.replace(/\s+$/, "");
  const out = [line(headers.agent, headers.status, headers.paths)];
  for (const row of rows) out.push(line(row.agent, row.status, row.paths));
  return `${out.join("\n")}\n`;
}

function parseCliOptions(args: string[]): CliOptions {
  let proxyRaw: string | undefined;
  let upstreamRaw: string | undefined;
  let homeRaw: string | undefined;
  for (let index = 0; index < args.length; index += 1) {
    const arg = args[index]!;
    const equals = arg.indexOf("=");
    const name = equals === -1 ? arg : arg.slice(0, equals);
    if (name !== "--proxy" && name !== "--upstream" && name !== "--home") {
      throw new Error(`unknown option ${JSON.stringify(arg)}`);
    }
    const inline = equals === -1 ? undefined : arg.slice(equals + 1);
    const value = inline === undefined ? args[index + 1] : inline;
    if (value === undefined || value.length === 0) throw new Error(`${name} requires a value`);
    if (inline === undefined) index += 1;
    if (name === "--proxy") proxyRaw = value;
    else if (name === "--upstream") upstreamRaw = value;
    else homeRaw = value;
  }
  const envProxy = process.env.BILLION_CONTEXT_GO_PROXY?.trim();
  const proxyInput = proxyRaw ?? (envProxy !== undefined && envProxy.length > 0 ? envProxy : DEFAULT_PROXY_ORIGIN);
  const proxy = normalizeOrigin(proxyInput);
  const upstream = upstreamRaw === undefined ? undefined : normalizeOrigin(upstreamRaw);
  const homeExplicit = homeRaw !== undefined;
  const home = path.resolve(homeRaw ?? os.homedir());
  return { proxy, upstream, home, homeExplicit };
}

function usage(): string {
  return [
    "usage: bili-go-plugin install <agent> [--proxy URL] [--upstream URL] [--home DIR]",
    "       bili-go-plugin remove <agent> [--home DIR]",
    "       bili-go-plugin list",
    `agents: ${AGENTS.join(", ")}`
  ].join("\n");
}

export function run(argv: string[]): number {
  try {
    const verb = argv[2];
    if (verb === undefined) {
      process.stderr.write(`${usage()}\n`);
      return 1;
    }
    if (verb === "list") {
      const opts = parseCliOptions(argv.slice(3));
      process.stdout.write(renderList(opts));
      return 0;
    }
    if (verb !== "install" && verb !== "remove") throw new Error(`unknown command ${JSON.stringify(verb)}`);
    const rawAgent = argv[3];
    if (rawAgent === undefined || rawAgent.startsWith("--")) throw new Error(`${verb} requires an agent (${AGENTS.join(", ")})`);
    if (!isAgent(rawAgent)) throw new Error(`unknown agent ${JSON.stringify(rawAgent)} (expected ${AGENTS.join(", ")})`);
    const opts = parseCliOptions(argv.slice(4));
    const output = verb === "install" ? installAgent(rawAgent, opts) : removeAgent(rawAgent, opts);
    process.stdout.write(`${output}\n`);
    return 0;
  } catch (error) {
    process.stderr.write(`bili-go-plugin: ${messageOf(error)}\n`);
    return 1;
  }
}

function isCliEntry(): boolean {
  const entry = process.argv[1];
  if (entry === undefined) return false;
  try {
    const entryPath = fs.realpathSync(path.resolve(entry));
    const selfPath = fs.realpathSync(fileURLToPath(import.meta.url));
    return process.platform === "win32" ? entryPath.toLowerCase() === selfPath.toLowerCase() : entryPath === selfPath;
  } catch {
    return false;
  }
}

if (isCliEntry()) process.exitCode = run(process.argv);
