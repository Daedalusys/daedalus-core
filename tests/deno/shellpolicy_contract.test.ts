// Cross-language contract test (Go <-> Deno): copilot policy.ts's frozen copy
// must match three ways: daedalus-sdk/shellpolicy defaults and the single source
// of truth files/system/opt/daedalus/shared/policy.toml.
//
// Sync obligation: anyone changing the allowlist / prefix / denylist sets on the
// Go side (daedalus-sdk/shellpolicy or policy.toml) must update the frozen
// policy.ts copy in lockstep, or this file turns red. This test parses string
// literals directly from the Go source and TOML for set comparison, with no Go
// toolchain dependency, so `deno test` runs standalone.
import { expect } from "jsr:@std/expect@1";
import {
  ALLOWED_PATH_PREFIXES,
  BLOCKED_PATHS,
  DEFAULT_ALLOW_COMMANDS,
  DENIED_ARGS,
  NON_PATH_OPTION_VALUES,
} from "../../plugin/copilot/policy.ts";

// Repo root: this file lives at <root>/tests/deno/, two levels up.
const repoRoot = new URL("../../", import.meta.url);
const goSourceUrl = new URL(
  "../daedalus-sdk/shellpolicy/shellpolicy.go",
  repoRoot,
);
const policyTomlUrl = new URL(
  "files/system/opt/daedalus/shared/policy.toml",
  repoRoot,
);

/** Extract string literals from `var <name> = map[string]struct{}{...}` or `[]string{...}` in Go source. */
function extractGoLiterals(src: string, declName: string): string[] {
  // Match var <declName> = map[string]struct{}{ ... } or = []string{ ... } up to the closing brace.
  const re = new RegExp(
    `var\\s+${declName}\\s*=\\s*(?:map\\[string\\]struct\\{\\}|\\[\\]string)\\{([\\s\\S]*?)\\n\\}`,
  );
  const m = re.exec(src);
  if (!m) {
    throw new Error(`在 Go 源码中找不到声明: ${declName}(格式变动需同步本解析器)`);
  }
  return [...m[1].matchAll(/"([^"]*)"/g)].map((q) => q[1]);
}

/** Extract string literals from a `<key> = [ ... ]` inline array in policy.toml. */
function extractTomlArray(src: string, key: string): string[] {
  const re = new RegExp(`^${key}\\s*=\\s*\\[([^\\]]*)\\]`, "m");
  const m = re.exec(src);
  if (!m) {
    throw new Error(`在 policy.toml 中找不到键: ${key}`);
  }
  return [...m[1].matchAll(/"([^"]*)"/g)].map((q) => q[1]);
}

const sorted = (xs: readonly string[]): string[] => [...xs].sort();

Deno.test("跨语言契约 - policy.ts 冻结 ALLOW_COMMANDS 恰为 16 项(与 daedalus-sdk/shellpolicy 默认一致)", () => {
  expect(DEFAULT_ALLOW_COMMANDS.size).toBe(16);
});

Deno.test("跨语言契约 - policy.ts DEFAULT_ALLOW_COMMANDS == Go DefaultAllowCommands(shellpolicy.go)", async () => {
  const goSrc = await Deno.readTextFile(goSourceUrl);
  const goCommands = extractGoLiterals(goSrc, "DefaultAllowCommands");
  expect(sorted(goCommands)).toEqual(sorted([...DEFAULT_ALLOW_COMMANDS]));
});

Deno.test("跨语言契约 - policy.ts DEFAULT_ALLOW_COMMANDS == policy.toml [shell].allowed_commands(单一事实源)", async () => {
  const tomlSrc = await Deno.readTextFile(policyTomlUrl);
  const tomlCommands = extractTomlArray(tomlSrc, "allowed_commands");
  expect(sorted(tomlCommands)).toEqual(sorted([...DEFAULT_ALLOW_COMMANDS]));
});

Deno.test("跨语言契约 - policy.ts ALLOWED_PATH_PREFIXES == Go AllowedPathPrefixes == policy.toml", async () => {
  const goSrc = await Deno.readTextFile(goSourceUrl);
  const tomlSrc = await Deno.readTextFile(policyTomlUrl);
  const goPrefixes = extractGoLiterals(goSrc, "AllowedPathPrefixes");
  const tomlPrefixes = extractTomlArray(tomlSrc, "allowed_path_prefixes");
  // 9 prefixes: the TS frozen copy matches both sources verbatim (TS/Go are ordered lists, compared in order).
  expect(ALLOWED_PATH_PREFIXES.length).toBe(9);
  expect(ALLOWED_PATH_PREFIXES).toEqual(goPrefixes);
  expect(ALLOWED_PATH_PREFIXES).toEqual(tomlPrefixes);
});

Deno.test("跨语言契约 - policy.ts BLOCKED_PATHS == Go BlockedPaths == policy.toml", async () => {
  const goSrc = await Deno.readTextFile(goSourceUrl);
  const tomlSrc = await Deno.readTextFile(policyTomlUrl);
  const goBlocked = extractGoLiterals(goSrc, "BlockedPaths");
  const tomlBlocked = extractTomlArray(tomlSrc, "blocked_paths");
  // 5 sensitive-path denylist entries: all three sources match verbatim.
  expect(BLOCKED_PATHS.length).toBe(5);
  expect(BLOCKED_PATHS).toEqual(goBlocked);
  expect(BLOCKED_PATHS).toEqual(tomlBlocked);
});

Deno.test("跨语言契约 - ALLOW_COMMANDS 环境变量为整体替换(REPLACE)语义,与 Go ResolveAllowCommands 一致", async () => {
  // policy.ts parses ALLOW_COMMANDS once at module load, so we must inject the
  // env var into a child process and re-evaluate to assert the real code path
  // (not a reimplementation in the test).
  // Semantic contract (same as Go shellpolicy.ResolveAllowCommands):
  //   non-empty env -> comma-separated, trim each item, drop empties, REPLACE
  //   the default set as a whole (no union);
  //   empty/absent env -> fall back to the default 16 commands.
  const policyUrl = new URL("plugin/copilot/policy.ts", repoRoot);
  const probe = `
    const { ALLOW_COMMANDS, DEFAULT_ALLOW_COMMANDS } = await import("${policyUrl.href}");
    console.log(JSON.stringify({
      allowed: [...ALLOW_COMMANDS].sort(),
      defaultSize: DEFAULT_ALLOW_COMMANDS.size,
    }));
  `;

  // Case 1: explicit env (with blanks and trailing comma) -> exact replacement set.
  // Note: the inherited env is not cleared (the deno child needs HOME), but
  // ALLOW_COMMANDS is always set explicitly so any parent value cannot leak in.
  const replaced = await new Deno.Command(Deno.execPath(), {
    args: ["eval", probe],
    env: { ALLOW_COMMANDS: " rm , echo ,,cat" },
    stdout: "piped",
    stderr: "piped",
  }).output();
  expect(replaced.code).toBe(0);
  const replacedJson = JSON.parse(new TextDecoder().decode(replaced.stdout));
  expect(replacedJson.allowed).toEqual(["cat", "echo", "rm"]); // REPLACE: default entries such as df are gone
  expect(replacedJson.defaultSize).toBe(16);

  // Case 2: empty env string -> fallback semantics matching Go (envValue == "" -> copy of defaults).
  const fallback = await new Deno.Command(Deno.execPath(), {
    args: ["eval", probe],
    env: { ALLOW_COMMANDS: "" },
    stdout: "piped",
    stderr: "piped",
  }).output();
  expect(fallback.code).toBe(0);
  const fallbackJson = JSON.parse(new TextDecoder().decode(fallback.stdout));
  expect(fallbackJson.allowed).toEqual(sorted([...DEFAULT_ALLOW_COMMANDS]));
});

/** Parse Go's `var nonPathOptionValues = map[string]map[string]struct{}{...}`. */
function extractGoNonPathTable(src: string): Record<string, string[]> {
  const decl = /var\s+nonPathOptionValues\s*=\s*map\[string\]map\[string\]struct\{\}\{([\s\S]*?)\n\}/.exec(
    src,
  );
  if (!decl) {
    throw new Error("在 Go 源码中找不到 nonPathOptionValues(格式变动需同步本解析器)");
  }
  // gofmt puts each command on one line (one top-level key per line). The
  // literals in a line are "command, option..."; the inner `{}` has no literals,
  // so taking literals per line suffices without parsing the nested map.
  const out: Record<string, string[]> = {};
  for (const line of decl[1].split("\n")) {
    if (!/^\t"/.test(line)) continue;
    const literals = [...line.matchAll(/"([^"]+)"/g)].map((m) => m[1]);
    out[literals[0]] = literals.slice(1).sort();
  }
  return out;
}

Deno.test("跨语言契约 - 选项取值豁免表 Go 与 policy.ts 一致", async () => {
  const goSrc = await Deno.readTextFile(goSourceUrl);
  const goTable = extractGoNonPathTable(goSrc);
  const tsTable: Record<string, string[]> = {};
  for (const [cmd, flags] of Object.entries(NON_PATH_OPTION_VALUES)) {
    tsTable[cmd] = [...flags].sort();
  }
  expect(tsTable).toEqual(goTable);
});

/** Parse Go's `var DeniedArgs = map[string][]string{...}` (one command per line). */
function extractGoDeniedArgs(src: string): Record<string, string[]> {
  const decl = /var\s+DeniedArgs\s*=\s*map\[string\]\[\]string\{([\s\S]*?)\n\}/.exec(
    src,
  );
  if (!decl) {
    throw new Error("在 Go 源码中找不到 DeniedArgs(格式变动需同步本解析器)");
  }
  const out: Record<string, string[]> = {};
  for (const line of decl[1].split("\n")) {
    if (!/^\t"/.test(line)) continue;
    const literals = [...line.matchAll(/"([^"]+)"/g)].map((m) => m[1]);
    out[literals[0]] = literals.slice(1).sort();
  }
  return out;
}

Deno.test("跨语言契约 - 拒绝参数表 DeniedArgs Go 与 policy.ts 一致", async () => {
  const goSrc = await Deno.readTextFile(goSourceUrl);
  const goTable = extractGoDeniedArgs(goSrc);
  const tsTable: Record<string, string[]> = {};
  for (const [cmd, flags] of Object.entries(DENIED_ARGS)) {
    tsTable[cmd] = [...flags].sort();
  }
  expect(tsTable).toEqual(goTable);
});
