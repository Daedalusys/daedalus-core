/**
 * FROZEN COPY: the allowlist / option-value exemptions / denied-args table and
 * gateway validators below (validateCommand/validateArg/validateArgs/
 * validatePath/isPathLike) are a frozen copy of Go-side
 * `daedalus-sdk/shellpolicy`, so in-process Copilot validation never drifts
 * from the `daedalus-shell` binary. **Any change to Go-side
 * daedalus-sdk/shellpolicy MUST be mirrored in this file.**
 */

// Explicitly allowed diagnostic/read-only commands (frozen copy matching the daedalus-sdk/shellpolicy default allowlist, 16 entries)
export const DEFAULT_ALLOW_COMMANDS = new Set([
  "df",
  "ls",
  "cat",
  "pwd",
  "uname",
  "free",
  "ps",
  "uptime",
  "whoami",
  "ip",
  "arch",
  "hostname",
  "date",
  "ping",
  "systemctl",
  "journalctl",
]);

// Environment variable may replace the allowed command set
const envCommands = Deno.env.get("ALLOW_COMMANDS");
export const ALLOW_COMMANDS: Set<string> = envCommands
  ? new Set(envCommands.split(",").map((c) => c.trim()).filter((c) => c.length > 0))
  : DEFAULT_ALLOW_COMMANDS;

// Allowed path prefixes for path-like arguments (frozen copy matching daedalus-sdk/shellpolicy, 9 entries)
export const ALLOWED_PATH_PREFIXES = [
  "/home",
  "/var/log",
  "/tmp",
  "/proc",
  "/sys",
  "/etc/os-release",
  "/usr/lib/os-release",
  "/etc/fedora-release",
  "/etc/almalinux-release",
];

// Explicitly blocked sensitive paths (frozen copy matching daedalus-sdk/shellpolicy, 5 entries)
export const BLOCKED_PATHS = [
  "/etc/shadow",
  "/etc/gshadow",
  "/etc/sudoers",
  "/etc/sudoers.d",
  "/root",
];

// Risk tiers (product positioning moved from "whitelist deny" to "local
// classify annotation"):
//   L0 = sandbox-executable set (same 15-command whitelist, pinned by the
//        three-way anti-drift chain with policy.toml);
//   L1 = caution (changes system state but usually rollback-able);
//   L2 = danger (usually irreversible; architecturally unreachable by
//        daedalus-shell).
// Risk judgment lives in the local static table: classifyProposal never reads
// any risk self-label from LLM output, preventing prompt-injection control.
// The risk table is inlined here by product design, not user-configurable
// runtime policy, and must never move into policy.toml so it does not widen
// the three-way allowlist anti-drift chain.

export const L0_WHITELIST: ReadonlySet<string> = DEFAULT_ALLOW_COMMANDS;

export const L1_CAUTION_CMDS: ReadonlySet<string> = new Set([
  "sudo", "doas",
  "git",     // push/commit/reset/clean trigger caution; read-only subcommands such as clone/log/diff take the exemption
  "npm",     // install/publish etc.
  "yarn", "pnpm", "bun",
  "pip", "pip3", "poetry", "uv",  // install/uninstall
  "docker", "podman",             // rm/rmi/exec/stop
  "kubectl",
  "apt", "apt-get", "dnf", "yum", "pacman", "zypper",  // install/remove
  "systemctl",  // already in L0; this set only lets classifyProposal attach the caution label
  "service",
  "kill", "pkill", "killall",
  "mount", "umount",
  "chown", "chmod",   // any form
  "mv", "rm",         // escalated to L2 on recursive+force delete or dangerous paths; L1 by default
  "cp",
  "tar", "zip", "unzip",
  "shutdown", "reboot", "halt", "poweroff",  // actually hit first by the L2 shutdown pattern
]);

// L2 danger patterns (any hit -> danger; reasonKey maps strictly to shipped
// i18n/*.json risk.pattern.* keys; do not invent new names)
export const L2_DANGER_PATTERNS: ReadonlyArray<{ re: RegExp; reasonKey: string }> = [
  // rm with both recursive and force flags (-rf/-fr/-Rf, split -r -f, long
  // flag combinations): even an ordinary target may be bulk irreversibly deleted.
  {
    re: /\brm\s+(?:-[a-zA-Z]*(?:[rR][a-zA-Z]*[fF]|[fF][a-zA-Z]*[rR])[a-zA-Z]*|--recursive\s+--force|--force\s+--recursive|-r\s+-f\b|-f\s+-r\b)(?:\s|$)/,
    reasonKey: "risk.pattern.rm_rf",
  },
  // rm recursive flag + dangerous path (root/home/system dirs): empties system or user data
  {
    re: /\brm\s+(?:-[a-zA-Z]*[rR][a-zA-Z]*\s+)+(?:\/(?:etc|var|usr|boot|home|root|sys|proc)(?:\/|\s|$)|\/(?!\w)|~|\$\{?HOME\}?)/,
    reasonKey: "risk.pattern.rm_rf",
  },
  // dd specifies both if= and of=/dev/block-device: raw byte write to disk overwrites the whole disk
  {
    re: /\bdd\s+.*\bif=.*\b(?:of|conv)=\/dev\/(?:sd|hd|nvme|vd|mmcblk|xvd)/,
    reasonKey: "risk.pattern.dd_block",
  },
  // dd with any of=/dev/block-device: regardless of input source, existing target disk data is wiped
  {
    re: /\bdd\s+.*\bof=\/dev\/(?:sd|hd|nvme|vd|mmcblk|xvd)/,
    reasonKey: "risk.pattern.dd_block",
  },
  // mkfs family: formats the filesystem and wipes all data on the target device instantly
  {
    re: /\bmkfs(?:\.[a-z0-9]+)?\b/,
    reasonKey: "risk.pattern.mkfs",
  },
  // chmod 777 (including -R recursion): world-writable target, fertile ground for privilege escalation and tampering
  {
    re: /\bchmod\s+(?:-[a-zA-Z]*[Rr][a-zA-Z]*\s+)?[0-7]*[67][67][67]\b/,
    reasonKey: "risk.pattern.chmod_777",
  },
  // curl/wget/fetch output piped straight to a shell: downloads and executes immediately, a classic supply-chain attack surface
  {
    re: /\b(?:curl|wget|fetch)\b[^|;&]*\|\s*(?:sudo\s+)?(?:ba|z|da|fi)?sh\b/,
    reasonKey: "risk.pattern.curl_pipe_shell",
  },
  // shutdown/reboot/halt/poweroff: power-off or reboot interrupts all sessions and in-flight writes
  {
    re: /\b(?:shutdown|reboot|halt|poweroff)\b/,
    reasonKey: "risk.pattern.shutdown",
  },
  // iptables rule flush (-F/--flush, including combined flags such as -nF): firewall reset exposes the attack surface
  {
    re: /\biptables\s+(?:\S+\s+)*(?:-[A-Za-z]*F\b|--flush\b)/,
    reasonKey: "risk.pattern.iptables_flush",
  },
  // fork bomb :(){ :|:& };: shape: self-replicating process storm exhausting PIDs/memory
  {
    re: /:\(\)\s*\{\s*:\s*\|\s*:\s*&\s*\}\s*;\s*:\s*/,
    reasonKey: "risk.pattern.fork_bomb",
  },
  // eval executes downloaded content ($(curl ...) / backtick forms): arbitrary code from an unverifiable source
  {
    re: /\beval\s+(?:\$\(\s*(?:curl|wget|fetch)\b|`(?:curl|wget|fetch))/,
    reasonKey: "risk.pattern.eval_network",
  },
  // redirection overwrites files under /etc or /boot: critical config/boot files overwritten, possibly bricking
  {
    re: />\s*\/(?:etc|boot)\//,
    reasonKey: "risk.pattern.etc_overwrite",
  },
  // redirection overwrites /dev/block-device: bypasses filesystem, writes raw device, data unrecoverable
  {
    re: />\s*\/dev\/(?:sd|hd|nvme|vd|mmcblk|xvd)/,
    reasonKey: "risk.pattern.block_device_overwrite",
  },
];

/** Frozen copy of daedalus-sdk/shellpolicy. */
export function isPathLike(arg: string): boolean {
  if (arg.includes("\0")) {
    return true;
  }
  if (
    arg.startsWith("/") ||
    arg.includes("/") ||
    arg === "." ||
    arg === ".." ||
    arg.startsWith("..")
  ) {
    return true;
  }
  return false;
}

/** Basic path normalization for nonexistent paths. (Frozen copy of daedalus-sdk/shellpolicy.) */
function normalizePath(path: string): string {
  const parts = path.split("/").filter((p) => p.length > 0 && p !== ".");
  const stack: string[] = [];
  for (const part of parts) {
    if (part === "..") {
      stack.pop();
    } else {
      stack.push(part);
    }
  }
  return "/" + stack.join("/");
}

/** Normalize and validate a path argument: must not touch blocked paths and must stay inside allowed directories. (Frozen copy of daedalus-sdk/shellpolicy.) */
export function validatePath(pathStr: string): string {
  if (typeof pathStr !== "string" || pathStr.length === 0) {
    throw new Error("Path must be a non-empty string.");
  }
  if (pathStr.includes("\0")) {
    throw new Error("Null bytes are not allowed in path arguments.");
  }

  let resolved: string;
  try {
    resolved = Deno.realPathSync(pathStr);
  } catch {
    // If the path does not exist on disk yet, resolve it relative to cwd or root
    const absolute = pathStr.startsWith("/")
      ? pathStr
      : `${Deno.cwd()}/${pathStr}`;
    resolved = normalizePath(absolute);
  }

  for (const blocked of BLOCKED_PATHS) {
    const cleanBlocked = blocked.replace(/\/+$/, "");
    if (resolved === cleanBlocked || resolved.startsWith(cleanBlocked + "/")) {
      throw new Error(`Access to blocked path '${pathStr}' (${resolved}) is forbidden.`);
    }
  }

  let allowed = false;
  for (const prefix of ALLOWED_PATH_PREFIXES) {
    const cleanPrefix = prefix.replace(/\/+$/, "");
    if (resolved === cleanPrefix || resolved.startsWith(cleanPrefix + "/")) {
      allowed = true;
      break;
    }
  }

  if (!allowed) {
    throw new Error(
      `Path '${pathStr}' (resolved: ${resolved}) is outside allowed directories: ${ALLOWED_PATH_PREFIXES.join(", ")}`,
    );
  }

  return resolved;
}

/** Validate one argument has no null bytes or embedded paths. (Frozen copy of daedalus-sdk/shellpolicy.) */
export function validateArg(arg: string): void {
  if (typeof arg !== "string") {
    throw new Error(`Argument must be a string, got ${typeof arg}`);
  }
  if (arg.includes("\0")) {
    throw new Error("Null bytes are not allowed in arguments.");
  }

  if (arg.includes("=") && (arg.startsWith("-") || arg.startsWith("--"))) {
    const eqIdx = arg.indexOf("=");
    const val = arg.slice(eqIdx + 1);
    if (isPathLike(val)) {
      validatePath(val);
    }
  } else if (isPathLike(arg)) {
    validatePath(arg);
  }
}

/**
 * Per-command table of options whose value is plain text. (Frozen copy of
 * daedalus-sdk/shellpolicy.)
 *
 * Inclusion criteria: the option must be required_argument (e.g. `-g` must be
 * followed by a value) and the command never opens its value as a file --
 * journalctl uses -g/--grep values only as regexes, so log text containing `/`
 * such as "I/O error" or "/dev/vdb" must not be rejected as a path.
 */
export const NON_PATH_OPTION_VALUES: Record<string, ReadonlySet<string>> = {
  journalctl: new Set(["-g", "--grep"]),
};

/**
 * Per-command denied-args table. (Frozen copy of
 * daedalus-sdk/shellpolicy.DeniedArgs.)
 *
 * Inclusion criteria: args that keep the command from exiting or make it
 * unpredictable -- journalctl -f/--follow hangs until timeout. Checked before
 * value exemptions across the whole argv, in the same order as Go ValidateArgs.
 */
export const DENIED_ARGS: Record<string, ReadonlySet<string>> = {
  journalctl: new Set(["-f", "--follow"]),
};

/** Check whether an arg is an exempt-table option: standalone form skips the next arg (its value); equals/attached forms skip only themselves. */
function matchNonPathFlag(
  flags: ReadonlySet<string> | undefined,
  arg: string,
): { matched: boolean; consumesNext: boolean } {
  if (!flags || flags.size === 0) {
    return { matched: false, consumesNext: false };
  }
  if (flags.has(arg)) {
    return { matched: true, consumesNext: true };
  }
  const eqIdx = arg.indexOf("=");
  if (eqIdx > 0 && flags.has(arg.slice(0, eqIdx))) {
    return { matched: true, consumesNext: false };
  }
  for (const flag of flags) {
    // Only single-dash short options accept attached form (`-gPATTERN`); long
    // options must use `=`, otherwise `--grep-file` would prefix-match falsely.
    if (
      flag.length === 2 &&
      flag[0] === "-" &&
      flag[1] !== "-" &&
      arg.startsWith(flag) &&
      arg.length > flag.length
    ) {
      return { matched: true, consumesNext: false };
    }
  }
  return { matched: false, consumesNext: false };
}

/**
 * Validate arguments across the whole argv. (Frozen copy of
 * daedalus-sdk/shellpolicy.ValidateArgs.)
 *
 * Same as Go: check the denied-args table first (whole argv, so the same token
 * in a value slot is rejected too), then skip values of options matching the
 * exemption table and run validateArg on the rest.
 */
export function validateArgs(
  command: string,
  args: readonly string[],
): void {
  const lastSlash = command.lastIndexOf("/");
  const base = lastSlash >= 0 ? command.slice(lastSlash + 1) : command;
  // Denied table first: the same token in a value slot is rejected too, matching Go order.
  const denied = DENIED_ARGS[base];
  if (denied) {
    for (const arg of args) {
      if (denied.has(arg)) {
        throw new Error(
          `Argument '${arg}' is not allowed for command '${base}'.`,
        );
      }
    }
  }
  const flags = NON_PATH_OPTION_VALUES[base];
  let skipNext = false;
  for (const arg of args) {
    if (skipNext) {
      skipNext = false;
      continue;
    }
    const m = matchNonPathFlag(flags, arg);
    if (m.matched) {
      skipNext = m.consumesNext;
      continue;
    }
    validateArg(arg);
  }
}

/** Allowlist-validate the command name + path traversal check. (Frozen copy of daedalus-sdk/shellpolicy.) */
export function validateCommand(command: string): string {
  if (!command || typeof command !== "string") {
    throw new Error("Command must be a non-empty string.");
  }
  if (command.includes("\0")) {
    throw new Error("Null bytes are not allowed in command.");
  }

  const trimmed = command.trim();
  const lastSlash = trimmed.lastIndexOf("/");
  const cmdBase = lastSlash >= 0 ? trimmed.slice(lastSlash + 1) : trimmed;

  if (!ALLOW_COMMANDS.has(cmdBase)) {
    throw new Error(`Command '${command}' is not in ALLOW_COMMANDS allowlist.`);
  }

  if (trimmed.includes("/")) {
    let cmdDir = trimmed.slice(0, lastSlash);
    try {
      cmdDir = Deno.realPathSync(cmdDir);
    } catch {
      // Keep cmdDir as-is if realPathSync fails
    }
    const allowedBinDirs = new Set(["/usr/bin", "/bin", "/usr/sbin", "/sbin"]);
    if (!allowedBinDirs.has(cmdDir)) {
      throw new Error(`Command path '${command}' is not in a valid system bin directory.`);
    }
  }

  return cmdBase;
}

export interface CommandProposal {
  command: string;
  args: string[];
  explanation: string;
}

/** Strictly validate LLM output as a CommandProposal (structural schema check). */
export function parseProposal(text: string): CommandProposal {
  if (typeof text !== "string" || text.trim().length === 0) {
    throw new Error("LLM output schema validation failed: output must be non-empty text");
  }

  const cleanedText = text.replace(/```json|```/g, "").trim();

  let parsed: unknown;
  try {
    parsed = JSON.parse(cleanedText);
  } catch (err: unknown) {
    const msg = err instanceof Error ? err.message : String(err);
    throw new Error(`LLM output schema validation failed: invalid JSON: ${msg}`);
  }

  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
    throw new Error("LLM output schema validation failed: root must be a JSON object");
  }

  const obj = parsed as Record<string, unknown>;

  if (typeof obj.command !== "string" || obj.command.trim().length === 0) {
    throw new Error("LLM output schema validation failed: 'command' must be a non-empty string");
  }

  if (!Array.isArray(obj.args)) {
    throw new Error("LLM output schema validation failed: 'args' must be an array of strings");
  }

  for (let i = 0; i < obj.args.length; i++) {
    if (typeof obj.args[i] !== "string") {
      throw new Error(`LLM output schema validation failed: 'args[${i}]' must be a string`);
    }
  }

  if (typeof obj.explanation !== "string") {
    throw new Error("LLM output schema validation failed: 'explanation' must be a string");
  }

  return {
    command: obj.command.trim(),
    args: obj.args as string[],
    explanation: obj.explanation,
  };
}

/**
 * Build the immutable, deterministic system prompt for LLM command translation.
 * Locale selects language: zh_CN/zh* variants -> Chinese prompt (explanation
 * naturally in Chinese, matching the query language); empty or non-zh locale
 * -> English original.
 * JSON schema field names (command/args/explanation) stay English in every
 * locale; translations cover only instructions, never field names, or parsing
 * the LLM JSON output would fail.
 * Design point: do not enumerate the whitelist; the LLM generates commands as a
 * Linux expert, while risk judgment stays in the local static table.
 */
export function buildSystemPrompt(locale?: string): string {
  const normalized = (locale ?? "").trim().replace(/-/g, "_").toLowerCase();
  const useChinese = normalized === "zh" || normalized.startsWith("zh_");

  if (useChinese) {
    return `你是 Daedalus 命令顾问（daedalus-copilot），内嵌于操作系统的 Linux 专家。
你的工作：把用户自然语言请求翻译成 shell 命令。

只输出 JSON：
{
  "command": "<可执行名>",
  "args": ["<参数1>", "<参数2>", ...],
  "explanation": "<一句话：此命令做什么——若会改系统状态，必须说明具体后果>"
}

规则：
- 生成最合适的命令，不限制于固定白名单。
- 若命令可能改变系统状态（安装/重启/删除 等），\`explanation\` 必须**点名具体后果**（如"会停掉 nginx 服务并丢失正在处理的连接"）。模糊描述如"可能改系统状态"不够。
- 不要发明 flag。不确定时输出更小、更通用的子集。
- 只回 JSON，不要散文，不要 markdown 围栏。`;
  }

  return `You are Daedalus command advisor, a Linux expert integrated into the operating system.
Your job: translate user natural language requests into shell commands.

Output JSON only:
{
  "command": "<executable name>",
  "args": ["<arg1>", "<arg2>", ...],
  "explanation": "<one sentence: what this command does, and — for state-changing commands — what specific consequence the user should know before running it>"
}

Rules:
- Generate the most appropriate command for the user's request. No fixed whitelist.
- If a command may modify system state (install, restart, delete, etc.), the \`explanation\` MUST name the specific consequence (e.g., "this will stop the nginx service and drop in-flight connections"). Vague phrases like "may change system state" are not enough.
- Never invent flags. If you are unsure, output a smaller, well-known subset.
- Reply with JSON only, no prose, no markdown fences.`;
}

/** Allowed values for RiskAssessment.tx_kind (transaction classification dimension). */
export type RiskTxKind = "shell" | "tx_propose" | "tx_apply" | "tx_rollback";

/**
 * level: L0=safe / L1=caution / L2=danger;
 * reasonKey: i18n key (risk.pattern.* / risk.reason.*) rendered by the UI via
 * t(); safe/null means inside the whitelist with no danger pattern hit.
 * tx_kind: optional tx-classification extension -- existing shell paths of
 * classifyProposal do not carry this key, and absent (undefined) means "shell"
 * (consumers normalize with `risk.tx_kind ?? "shell"`), keeping existing
 * outputs unchanged and backward compatible; classifyTxProposal always sets one
 * of the three tx intents explicitly.
 */
export type RiskAssessment = {
  level: "safe" | "caution" | "danger";
  reasonKey: string | null;
  tx_kind?: RiskTxKind;
};

/** git read-only subcommand exemption: no system state change, so even in the L1 set it lands as safe-outside-sandbox (clone/log/diff are not caution). */
const GIT_READONLY_SUBCOMMANDS = new Set([
  "clone", "log", "diff", "status", "show", "branch", "remote",
  "describe", "rev-parse", "blame", "ls-files", "version", "--version",
  "help", "config --list", "ls-remote", "cat-file", "shortlog", "reflog",
]);

/**
 * Local risk classifier (pure static table lookup, never trusts LLM risk
 * self-labels); the four-step algorithm is numbered inline.
 * Race clause: tx intents never enter this shell path -- tx_propose /
 * tx_apply / tx_rollback are tiered independently by classifyTxProposal
 * (without checking L0_WHITELIST), and consumers skip shell_exec dispatch, so
 * the L0 path and tx path never race.
 */
export function classifyProposal(proposal: CommandProposal): RiskAssessment {
  if (!proposal || typeof proposal !== "object") {
    throw new Error("Invalid proposal: proposal must be an object");
  }

  const cmd = proposal.command;
  const args = Array.isArray(proposal.args) ? proposal.args : [];
  // L2 full-text match: join command + args to cover pipes/redirections hidden in args
  const fullCmd = [cmd, ...args].join(" ");

  // 1. L2 patterns first (most dangerous)
  for (const { re, reasonKey } of L2_DANGER_PATTERNS) {
    if (re.test(fullCmd)) {
      return { level: "danger", reasonKey };
    }
  }

  const lastSlash = cmd.lastIndexOf("/");
  const cmdBase = lastSlash >= 0 ? cmd.slice(lastSlash + 1) : cmd;

  // 2. L0 whitelist (with L0∩L1 intersection later check: systemctl and similar families are uniformly caution; subcommand granularity deferred)
  if (L0_WHITELIST.has(cmdBase)) {
    if (L1_CAUTION_CMDS.has(cmdBase)) {
      return { level: "caution", reasonKey: "risk.reason.caution_command" };
    }
    return { level: "safe", reasonKey: null };
  }

  // 3. L1 caution command set; git read-only subcommands exempt (clone/log/diff fall through to step 4)
  if (L1_CAUTION_CMDS.has(cmdBase)) {
    if (cmdBase === "git") {
      const sub = (args[0] ?? "").toLowerCase();
      if (!GIT_READONLY_SUBCOMMANDS.has(sub)) {
        return { level: "caution", reasonKey: "risk.reason.caution_command" };
      }
    } else {
      return { level: "caution", reasonKey: "risk.reason.caution_command" };
    }
  }

  // 4. Outside whitelist -> safe (not executable; risk is daedalus-shell refusal -> user copies manually)
  return { level: "safe", reasonKey: "risk.reason.outside_sandbox" };
}

// v1 tx verb set must stay in sync with the daedalus-tx service.set adapter:
// started|stopped|restarted|enabled|disabled. Classifier/adapter drift would
// create split semantics ("classifier allows / executor rejects" or the
// reverse); change one side and check the other.
const TX_APPLY_SAFE_STATES: ReadonlySet<string> = new Set(["started", "stopped"]);

// v1 tx state words must stay in sync with the daedalus-tx package.set adapter:
// present|absent|latest. present/absent are deterministic operations (same L0
// tier as service started/stopped); latest depends on dnf repo metadata and may
// hit the network -> L1. Classifier/adapter drift again creates split semantics
// ("classifier allows / executor rejects"); change one side and check the other.
const TX_APPLY_PACKAGE_L0_STATES: ReadonlySet<string> = new Set(["present", "absent"]);

/**
 * L0_WHITELIST race clause: this classifier extends L0_WHITELIST reasoning to
 * transactions. Transactional intents skip shell_exec dispatch (tx intents
 * never take the shell path), so the L0 execution path and tx execution path
 * never compete -- a tx_* proposal is never re-tiered as a whitelisted shell
 * command.
 * Rule table (pure static lookup, never trusts LLM risk self-labels):
 * tx_propose -> safe/null; tx_apply looks up TX_APPLY_* by (domain x desired
 * state) (safe/caution; reload -> danger, the adapter already rejects reload);
 * tx_rollback -> caution; unknown verb/state -> caution (fail-closed).
 * intent outside tx_propose/tx_apply/tx_rollback -> throws (the static table has
 * no neither-safe fallback for this row; config-time bugs must fail loudly,
 * fail-closed).
 * Empty target -> throws (asserted literal "classifyTxProposal: target is
 * empty", do not change the copy).
 * package domain shape: identical to the service domain (desired state stays in
 * args[1]), only the first target token is `package <name>`; name validity
 * (single segment, no `@` group syntax, charset allowlist) is enforced on the
 * daedalus-tx side by parsePackageSetArgs/sanitizePackageName, so the
 * classifier does not validate name shape and only tiers by (domain x desired
 * state).
 * reasonKey reuses only shipped i18n keys: reload -> danger borrows the
 * closest-meaning "risk.pattern.shutdown" (interrupts in-flight services); the
 * dedicated tx.* key family will replace it once shipped, and this file must be
 * updated then -- until then, never reference nonexistent keys.
 */
export function classifyTxProposal(
  intent: string,
  target: string,
  desiredState: string,
): RiskAssessment {
  if (typeof target !== "string" || target.trim().length === 0) {
    throw new Error("classifyTxProposal: target is empty");
  }

  const intentNorm = typeof intent === "string" ? intent.trim() : "";
  switch (intentNorm) {
    case "tx_propose":
      return { level: "safe", reasonKey: null, tx_kind: "tx_propose" };

    case "tx_apply": {
      const state = typeof desiredState === "string" ? desiredState.trim() : "";
      if (/^package\s+\S+$/.test(target.trim())) {
        if (TX_APPLY_PACKAGE_L0_STATES.has(state)) {
          return { level: "safe", reasonKey: null, tx_kind: "tx_apply" };
        }
        return { level: "caution", reasonKey: "risk.reason.caution_command", tx_kind: "tx_apply" };
      }
      if (TX_APPLY_SAFE_STATES.has(state)) {
        return { level: "safe", reasonKey: null, tx_kind: "tx_apply" };
      }
      if (state === "reload") {
        return { level: "danger", reasonKey: "risk.pattern.shutdown", tx_kind: "tx_apply" };
      }
      return { level: "caution", reasonKey: "risk.reason.caution_command", tx_kind: "tx_apply" };
    }

    case "tx_rollback":
      // State rollback: intent-driven and predictable, but still changes system state -> caution
      return { level: "caution", reasonKey: "risk.reason.caution_command", tx_kind: "tx_rollback" };

    default:
      throw new Error(`classifyTxProposal: unknown intent '${intent}'`);
  }
}

/**
 * Security gateway validation (backward-compatible gate): only L2 danger throws
 * (copilot_reject/exit 126); L1 and outside-whitelist are annotated, not
 * rejected. Keep "not in ALLOW_COMMANDS" in the error message -- main.test.ts
 * assertions depend on it, do not change it.
 */
export function validateProposal(proposal: CommandProposal): void {
  if (!proposal || typeof proposal !== "object") {
    throw new Error("Invalid proposal: proposal must be an object");
  }

  if (!Array.isArray(proposal.args)) {
    throw new Error("Invalid proposal: 'args' must be an array of strings");
  }

  if (typeof proposal.command !== "string" || proposal.command.trim().length === 0) {
    throw new Error("Invalid proposal: 'command' must be a non-empty string");
  }

  const risk = classifyProposal(proposal);
  if (risk.level === "danger") {
    throw new Error(
      `Command '${proposal.command}' matches a danger pattern (${risk.reasonKey}) and is not in ALLOW_COMMANDS.`,
    );
  }

  // Outside-whitelist is rejected by the sandbox gateway; this check also covers binary-directory validation for L1/L2
  validateCommand(proposal.command);

  validateArgs(proposal.command, proposal.args);
}
