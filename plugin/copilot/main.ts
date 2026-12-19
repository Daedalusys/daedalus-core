/**
 * Daedalus OS Copilot CLI orchestrator: REPL + one-shot queries.
 * Propose first: display every command with a risk label; whitelisted
 * read-only diagnostics run in the sandbox after confirmation, all else is
 * display-only. Tx and shell sandbox channels are mutually exclusive, and
 * every lifecycle event is hash-chain audited.
 */

import {
  parseProposal,
  classifyProposal,
  classifyTxProposal,
  L0_WHITELIST,
  validateProposal,
  buildSystemPrompt,
  type CommandProposal,
  type RiskAssessment,
} from "./policy.ts";
import { recordAudit, resolveAuditPath, type AuditOutcome } from "./audit.ts";
import { readConfig, translate, revise, type Config } from "./llm.ts";
import {
  execAllowlisted,
  execTxPropose,
  execTxPreview,
  execTxApply,
  type ExecResult,
  type TxProposeOutcome,
  type TxPreviewOutcome,
  type TxApplyOutcome,
} from "./exec.ts";
import { initI18n, t, currentLocale } from "./i18n.ts";

export const VERSION = "1.0.0";

export interface ParsedArgs {
  yes: boolean;
  verbose: boolean;
  interactive: boolean;
  dryRun: boolean;
  provider?: string;
  model?: string;
  baseUrl?: string;
  help: boolean;
  version: boolean;
  query: string;
}

export interface CopilotIO {
  isTerminal?: boolean;
  writeStdout: (text: string) => Promise<void> | void;
  writeStderr: (text: string) => Promise<void> | void;
  readLine: (promptText?: string) => Promise<string | null>;
  readStdinAll?: () => Promise<string>;
}

export interface CopilotOptions {
  args?: string[];
  query?: string;
  yes?: boolean;
  verbose?: boolean;
  interactive?: boolean;
  dryRun?: boolean;
  provider?: string;
  model?: string;
  baseUrl?: string;
  isTerminal?: boolean;
  stdinReader?: (prompt?: string) => Promise<string | null>;
  stdout?: { write: (str: string) => void | Promise<void> };
  stderr?: { write: (str: string) => void | Promise<void> };
  // Injectable dependencies for unit tests
  translateFn?: typeof translate;
  reviseFn?: typeof revise;
  execFn?: typeof execAllowlisted;
  recordAuditFn?: typeof recordAudit;
  readConfigFn?: typeof readConfig;
  // Audit-readiness check seam: defaults to the real implementation; empty string = neither path writable (fail-closed)
  resolveAuditPathFn?: typeof resolveAuditPath;
  // Tx channel injection points: begin is implemented here; propose/preview/apply come from exec.ts execTx*; mockable in tests
  txBeginFn?: typeof defaultTxBegin;
  txProposeFn?: typeof execTxPropose;
  txPreviewFn?: typeof execTxPreview;
  txApplyFn?: typeof execTxApply;
  // State memory injection point: mirrors translateFn's stubbable shape; defaults to readStateSummary (reads state.jsonl directly, never throws)
  readStateFn?: typeof readStateSummary;
}

// Transaction channel
//
// The LLM proposes a tx as command = "tx.propose"|"tx.apply"|"tx.rollback",
// args = [target, desiredState?] (rollback: tx-id only, empty desiredState).
// detectTxIntent hits route to classifyTxProposal; the shell classifier never
// handles tx intents, so the two execution channels never race.
// exec.ts provides no auto-begin and daedalus-tx propose uses mustLoad (empty
// journal = not found), so this file spawns `daedalus-tx begin` directly.

/** Tx proposal triple: input shape of classifyTxProposal (intent is an underscore token). */
interface TxIntent {
  intent: "tx_propose" | "tx_apply" | "tx_rollback";
  target: string;
  desiredState: string;
}

/** One of the v1 tx adapters; matches daedalus-tx service.set vocabulary verbatim. */
const TX_ADAPTER_SERVICE_SET = "service.set";

/** The second v1 tx adapter; matches the daedalus-tx package.set adapter name verbatim. */
const TX_ADAPTER_PACKAGE_SET = "package.set";

/**
 * Package-domain test for a tx target: same regex as classifyTxProposal; on hit
 * strip "package " and return the bare name (propose args take only the bare
 * name). Exported so tests can pin classifier/router domain agreement.
 */
export function packageTargetName(target: string): string | null {
  const m = /^package\s+(\S+)$/.exec(target.trim());
  return m ? m[1] : null;
}

/** begin watchdog in ms: same constant as the 40s default of execAllowlisted / execTx*. */
const TX_BEGIN_TIMEOUT_MS = 40000;

/** Reserved verb -> tx intent map (static table, do not mutate at runtime). */
const TX_COMMAND_INTENTS: Record<string, TxIntent["intent"]> = {
  "tx.propose": "tx_propose",
  "tx.apply": "tx_apply",
  "tx.rollback": "tx_rollback",
};

/**
 * Tx-intent test for a proposal: reserved verb -> {intent, target,
 * desiredState}, else null (shell path). target/desiredState pass verbatim to
 * classifyTxProposal, whose empty-target throw is fail-closed; callers must
 * not swallow it.
 */
export function detectTxIntent(proposal: CommandProposal): TxIntent | null {
  const intent = TX_COMMAND_INTENTS[proposal.command];
  if (!intent) {
    return null;
  }
  return {
    intent,
    target: proposal.args[0] ?? "",
    desiredState: proposal.args[1] ?? "",
  };
}

/** begin result: success carries only the 16-hex tx_id; failure carries only an error string (never throws). */
export type TxBeginOutcome =
  | { ok: true; txId: string }
  | { ok: false; error: string };

// tx_id shape gate (crypto/rand 8-byte hex); shape mismatch is a parse failure.
const TX_ID_RE = /^[a-f0-9]{16}$/;

/**
 * Resolve the daedalus-tx binary for begin: same chain as exec.ts
 * resolveTxBinary (DAEDALUS_TX_BIN -> production /usr/local/bin/daedalus-tx ->
 * repo dev artifacts). exec.ts's resolver is not exported, so this is a
 * deliberately minimal mirror; if execTxBegin is added later, collapse to one
 * implementation.
 */
function resolveTxBeginBinary(): string {
  const envPath = typeof (globalThis as any).Deno?.env?.get === "function"
    ? (globalThis as any).Deno.env.get("DAEDALUS_TX_BIN")
    : (globalThis as any).process?.env?.DAEDALUS_TX_BIN;
  if (envPath) {
    return envPath;
  }

  const exists = (target: string): boolean => {
    try {
      (globalThis as any).Deno.statSync(target);
      return true;
    } catch {
      return false;
    }
  };

  const productionPath = "/usr/local/bin/daedalus-tx";
  if (exists(productionPath)) {
    return productionPath;
  }
  for (const rel of [
    "daedalus-core/bin/daedalus-tx",
    "../daedalus-core/bin/daedalus-tx",
  ]) {
    if (exists(rel)) {
      return rel;
    }
  }
  return productionPath;
}

/**
 * `daedalus-tx begin` -- open a journal and return tx_id (stdout contract: one
 * JSON document {"tx_id":"<16hex>"}); failures normalize to {ok:false,error},
 * never throw, and render via t("tx.error.run") in runTxTurn.
 */
export async function defaultTxBegin(): Promise<TxBeginOutcome> {
  const CommandConstructor = (globalThis as any).Deno?.Command;
  if (!CommandConstructor) {
    return {
      ok: false,
      error: "Deno.Command is not available in the current runtime environment",
    };
  }

  const binary = resolveTxBeginBinary();
  let output: any;
  try {
    // Direct argv begin with no /bin/sh wrapper; AbortSignal timeout (one-shot CLI, no activeProcesses chain).
    output = await new CommandConstructor(binary, {
      args: ["begin"],
      stdin: "null",
      stdout: "piped",
      stderr: "piped",
      signal: AbortSignal.timeout(TX_BEGIN_TIMEOUT_MS),
    }).output();
  } catch (err: unknown) {
    return {
      ok: false,
      error: `Failed to spawn daedalus-tx begin: ${err instanceof Error ? err.message : String(err)}`,
    };
  }

  const decoder = new TextDecoder();
  const stdout = decoder.decode(output.stdout ?? new Uint8Array());
  const stderr = decoder.decode(output.stderr ?? new Uint8Array());

  if (typeof output.code === "number" && output.code !== 0) {
    // CLI failure contract: errors also emit {"error":...}; prefer the document error field
    const errText = stdout.trim() || stderr.trim() ||
      `daedalus-tx begin exited with code ${output.code}`;
    return { ok: false, error: errText };
  }

  // stdout contract: compact single-line JSON, single-level escaping, one JSON.parse yields final values
  const line = stdout.split("\n").map((l) => l.trim()).filter((l) => l.length > 0)[0];
  if (!line) {
    return { ok: false, error: "daedalus-tx begin stdout 为空(契约要求恰一份 JSON 文档)" };
  }
  try {
    const doc = JSON.parse(line) as { tx_id?: unknown };
    if (typeof doc?.tx_id !== "string" || !TX_ID_RE.test(doc.tx_id)) {
      return { ok: false, error: `daedalus-tx begin 输出缺少合法 tx_id: ${line.slice(0, 200)}` };
    }
    return { ok: true, txId: doc.tx_id };
  } catch {
    return { ok: false, error: `daedalus-tx begin stdout 解析失败: ${line.slice(0, 200)}` };
  }
}

// State memory read: copilot reads internal/state's append-only cache
// state.jsonl and injects each resource's latest observation as an appended
// system-prompt block (KNOWN STATE) before translation.
//
// Why not daedalus-service MCP: the daemon runs in a DynamicUser namespace, so
// its /var/lib/daedalus lands in host /var/lib/private/daedalus, unreadable
// from user space; service.query is live systemctl and not allowed in manifest
// --allow-run. Consumption mirrors internal/dirs.File: DAEDALUS_STATE_PATH
// (env-exclusive) -> /var/lib/daedalus/state.jsonl -> $HOME/.local/share/daedalus/state.jsonl.
//
// NotFound is silent; PermissionDenied and other real I/O errors go to errors[]
// and stderr (config-time bugs must be visible). No audit: state is a derived
// cache, not evidence. readStateSummary never throws.

/** One service observation in the summary (consumer-side shape of internal/state StateEntry + objectmodel.ServiceState). */
export interface StateSummaryEntry {
  /** Unit name (including .service suffix, verbatim systemctl). */
  name: string;
  /** Observation time (verbatim StateEntry.observed_at, UTC RFC3339Nano). */
  observedAt: string;
  /** Declared desired state (ServiceState.desired_state, always empty on the query path). */
  desiredState: string;
  /** systemctl property payload (ServiceState.properties, keys are verbatim property names). */
  properties: Record<string, string>;
}

/** readStateSummary result. With empty entries, text is fallback copy (filtered by callers via entries.length and never enters the prompt). */
export interface StateSummary {
  /** Latest service observation per resource name, sorted by name ascending (mirrors LatestByKind newest-wins + deterministic order). */
  entries: StateSummaryEntry[];
  /** Appended system-prompt block (KNOWN STATE); when entries is empty, state.summary.empty fallback copy. */
  text: string;
  /** Paths hitting PermissionDenied / other real I/O errors (caller renders to stderr and then continues). */
  errors: string[];
}

/** System-level default location of the dirs chain (verbatim internal/dirs.StateSystemFile). */
const STATE_SYSTEM_FILE = "/var/lib/daedalus/state.jsonl";

/** $HOME-relative location of the dirs chain (verbatim internal/dirs.StateHomeRel). */
const STATE_HOME_REL = ".local/share/daedalus/state.jsonl";

/** Property subset shown in summary lines (three most proposal-relevant entries from the curated read-only whitelist, fixed order). */
const STATE_SUMMARY_PROPERTIES = ["ActiveState", "SubState", "UnitFileState"];

/** Deno / Node dual-runtime env lookup (same guard shape as audit.ts). */
function getEnvValue(name: string): string | undefined {
  const deno = (globalThis as any).Deno;
  if (typeof deno?.env?.get === "function") {
    return deno.env.get(name) ?? undefined;
  }
  return (globalThis as any).process?.env?.[name];
}

/**
 * Resolve the state.jsonl path chain. An env value is exclusive (dirs.File stops
 * probing once set; the Go writer rejects relative values, TS treats them as a
 * normal candidate -> silent NotFound). Unset: system path -> $HOME path.
 */
function resolveStatePathCandidates(): string[] {
  const envPath = getEnvValue("DAEDALUS_STATE_PATH");
  if (envPath) {
    return [envPath];
  }
  const home = getEnvValue("HOME") || "/root";
  return [STATE_SYSTEM_FILE, `${home}/${STATE_HOME_REL}`];
}

/**
 * Summary line for one observation. Property tokens and unit names are
 * machine-readable LLM data and stay in original English; the line template
 * goes through i18n state.summary.line.
 */
function summarizeEntryLine(entry: StateSummaryEntry): string {
  const shown = STATE_SUMMARY_PROPERTIES
    .filter((k) => typeof entry.properties?.[k] === "string" && entry.properties[k] !== "")
    .map((k) => `${k}=${entry.properties[k]}`)
    .join(", ");
  const detail = shown || (entry.desiredState ? `desired_state=${entry.desiredState}` : "-");
  return t("state.summary.line", entry.name, detail, entry.observedAt || "-");
}

/**
 * Render the appended system-prompt block. Empty entries return
 * state.summary.empty fallback copy; callers inject by entries.length only.
 */
export function formatStateSummary(entries: StateSummaryEntry[]): string {
  if (entries.length === 0) {
    return t("state.summary.empty");
  }
  return [t("state.summary.header"), ...entries.map(summarizeEntryLine)].join("\n");
}

/**
 * Parse full state.jsonl text: kind=service entries are newest-wins per name
 * (same criterion as Go LatestByKind), output sorted by name ascending.
 * Tolerance matches Go Read: bad lines are silently skipped, never an error.
 */
function parseStateEntries(text: string): StateSummaryEntry[] {
  const latest = new Map<string, StateSummaryEntry>();
  for (const rawLine of text.split("\n")) {
    const line = rawLine.trim();
    if (!line) {
      continue;
    }
    let obj: unknown;
    try {
      obj = JSON.parse(line);
    } catch {
      continue; // Silently skip bad lines
    }
    const e = obj as Record<string, unknown> | null;
    if (!e || typeof e !== "object" || e.kind !== "service" || typeof e.name !== "string") {
      continue; // Non-service entry / malformed shape
    }
    const payload = (e.payload && typeof e.payload === "object"
      ? e.payload
      : {}) as Record<string, unknown>;
    const properties: Record<string, string> = {};
    if (payload.properties && typeof payload.properties === "object") {
      for (const [k, v] of Object.entries(payload.properties as Record<string, unknown>)) {
        if (typeof v === "string") {
          properties[k] = v;
        }
      }
    }
    latest.set(e.name, {
      name: e.name,
      observedAt: typeof e.observed_at === "string" ? e.observed_at : "",
      desiredState: typeof payload.desired_state === "string" ? payload.desired_state : "",
      properties,
    });
  }
  return [...latest.values()].sort((a, b) => (a.name < b.name ? -1 : a.name > b.name ? 1 : 0));
}

/**
 * Read the state memory cache (best-effort, never throws). NotFound is silent;
 * real I/O errors are recorded in errors and probing continues with the next
 * candidate.
 */
export async function readStateSummary(): Promise<StateSummary> {
  const deno = (globalThis as any).Deno;
  if (typeof deno?.readTextFile !== "function") {
    // Non-Deno runtime (Node test host etc.): no FS means no state, degrade silently
    return { entries: [], text: t("state.summary.empty"), errors: [] };
  }
  const errors: string[] = [];
  let content: string | null = null;
  for (const candidate of resolveStatePathCandidates()) {
    try {
      content = await deno.readTextFile(candidate);
      break;
    } catch (err: unknown) {
      const name = (err as { name?: string })?.name ?? "";
      if (name === "NotFound") {
        continue; // Missing = normal state (fresh v1 image / no writer in demo)
      }
      // PermissionDenied and other I/O errors: visible to developers, record then continue
      errors.push(candidate);
    }
  }
  const entries = content === null ? [] : parseStateEntries(content);
  return { entries, text: formatStateSummary(entries), errors };
}

export function parseArgs(argv: string[]): ParsedArgs {
  const result: ParsedArgs = {
    yes: false,
    // verbose is on by default: print the translation (-> cmd + explanation)
    // before execution so users can Ctrl-C after translation and before running.
    // -v toggles it off (whitelisted read-only diagnostics still follow their path).
    verbose: true,
    interactive: false,
    dryRun: false,
    help: false,
    version: false,
    query: "",
  };

  const positional: string[] = [];
  let i = 0;
  while (i < argv.length) {
    const arg = argv[i];
    if (arg === "-y" || arg === "--yes") {
      result.yes = true;
      i++;
    } else if (arg === "-v" || arg === "--verbose") {
      // Explicit -v toggle: on by default (show), -v turns it off (silent), preserving compatibility with historical -v usage.
      result.verbose = !result.verbose;
      i++;
    } else if (arg === "-i" || arg === "--interactive") {
      result.interactive = true;
      i++;
    } else if (arg === "--dry-run") {
      result.dryRun = true;
      i++;
    } else if (arg === "-h" || arg === "--help") {
      result.help = true;
      i++;
    } else if (arg === "-V" || arg === "--version") {
      result.version = true;
      i++;
    } else if (arg === "-p" || arg === "--provider") {
      if (i + 1 < argv.length) {
        result.provider = argv[i + 1];
        i += 2;
      } else {
        i++;
      }
    } else if (arg.startsWith("--provider=")) {
      result.provider = arg.slice("--provider=".length);
      i++;
    } else if (arg === "-m" || arg === "--model") {
      if (i + 1 < argv.length) {
        result.model = argv[i + 1];
        i += 2;
      } else {
        i++;
      }
    } else if (arg.startsWith("--model=")) {
      result.model = arg.slice("--model=".length);
      i++;
    } else if (arg === "--base-url" || arg === "--baseUrl") {
      if (i + 1 < argv.length) {
        result.baseUrl = argv[i + 1];
        i += 2;
      } else {
        i++;
      }
    } else if (arg.startsWith("--base-url=")) {
      result.baseUrl = arg.slice("--base-url=".length);
      i++;
    } else if (arg.startsWith("--baseUrl=")) {
      result.baseUrl = arg.slice("--baseUrl=".length);
      i++;
    } else if (arg === "--") {
      positional.push(...argv.slice(i + 1));
      break;
    } else {
      positional.push(arg);
      i++;
    }
  }

  result.query = positional.join(" ").trim();
  return result;
}

function checkIsTerminal(): boolean {
  if (typeof (globalThis as any).Deno?.stdin?.isTerminal === "function") {
    try {
      return (globalThis as any).Deno.stdin.isTerminal();
    } catch {
      return false;
    }
  }
  return Boolean((process.stdin as any)?.isTTY);
}

let globalStdinBuffer = "";
const globalStdinDecoder = new TextDecoder();

async function defaultReadLineFromStdin(): Promise<string | null> {
  while (true) {
    const idx = globalStdinBuffer.indexOf("\n");
    if (idx !== -1) {
      const line = globalStdinBuffer.slice(0, idx).replace(/\r$/, "");
      globalStdinBuffer = globalStdinBuffer.slice(idx + 1);
      return line;
    }

    if (typeof (globalThis as any).Deno?.stdin?.read === "function") {
      const buf = new Uint8Array(1024);
      const n = await (globalThis as any).Deno.stdin.read(buf);
      if (n === null || n === 0) {
        if (globalStdinBuffer.length > 0) {
          const remaining = globalStdinBuffer.replace(/\r$/, "");
          globalStdinBuffer = "";
          return remaining;
        }
        return null;
      }
      globalStdinBuffer += globalStdinDecoder.decode(buf.subarray(0, n));
    } else {
      try {
        const fs = require("fs");
        const buf = Buffer.alloc(1024);
        const n = fs.readSync(0, buf, 0, 1024, null);
        if (n === 0) {
          if (globalStdinBuffer.length > 0) {
            const remaining = globalStdinBuffer.replace(/\r$/, "");
            globalStdinBuffer = "";
            return remaining;
          }
          return null;
        }
        globalStdinBuffer += buf.toString("utf-8", 0, n);
      } catch {
        return null;
      }
    }
  }
}

/**
 * Read all stdin for piped input. Deno 2 removed `Deno.readAll`, so chunks are
 * accumulated over `Deno.stdin.readable`; read errors return an empty string.
 */
export async function defaultReadStdinAll(): Promise<string> {
  const deno = (globalThis as any).Deno;
  if (deno?.stdin?.readable) {
    try {
      const decoder = new TextDecoder();
      let text = "";
      for await (const chunk of deno.stdin.readable as ReadableStream<Uint8Array>) {
        text += decoder.decode(chunk, { stream: true });
      }
      // Final no-arg decode flushes residual decoder bytes
      text += decoder.decode();
      return text.trim();
    } catch {
      return "";
    }
  }
  try {
    const fs = require("fs");
    return fs.readFileSync(0, "utf-8").trim();
  } catch {
    return "";
  }
}

function createIO(options?: CopilotOptions): CopilotIO {
  const isTerminal = options?.isTerminal ?? checkIsTerminal();
  const encoder = new TextEncoder();

  const writeStdout = async (text: string) => {
    if (options?.stdout) {
      await options.stdout.write(text);
      return;
    }
    if (typeof (globalThis as any).Deno?.stdout?.write === "function") {
      await (globalThis as any).Deno.stdout.write(encoder.encode(text));
    } else if (typeof process?.stdout?.write === "function") {
      process.stdout.write(text);
    }
  };

  const writeStderr = async (text: string) => {
    if (options?.stderr) {
      await options.stderr.write(text);
      return;
    }
    if (typeof (globalThis as any).Deno?.stderr?.write === "function") {
      await (globalThis as any).Deno.stderr.write(encoder.encode(text));
    } else if (typeof process?.stderr?.write === "function") {
      process.stderr.write(text);
    }
  };

  const readLine = async (promptText?: string): Promise<string | null> => {
    if (options?.stdinReader) {
      return await options.stdinReader(promptText);
    }
    if (typeof (globalThis as any).prompt === "function" && isTerminal) {
      // Pass promptText as prompt()'s first arg, else the bare "Prompt " swallows it.
      const line = (globalThis as any).prompt(promptText ?? t("confirm.prompt"));
      return line;
    }
    if (promptText) {
      await writeStdout(promptText);
    }
    return await defaultReadLineFromStdin();
  };

  return {
    isTerminal,
    writeStdout,
    writeStderr,
    readLine,
    readStdinAll: defaultReadStdinAll,
  };
}

/** CLI usage help; all copy goes through t() i18n, concatenated so locale switches stay coherent. */
export function getHelpMessage(): string {
  return [
    t("help.banner"),
    "",
    t("help.usage"),
    t("help.usage_pattern"),
    "",
    t("help.default_behavior"),
    "",
    t("help.options"),
    t("help.flag.verbose"),
    t("help.flag.interactive"),
    t("help.flag.yes"),
    t("help.flag.dry_run"),
    t("help.flag.provider"),
    t("help.flag.model"),
    t("help.flag.base_url"),
    t("help.flag.version"),
    t("help.flag.help"),
    "",
    t("help.examples"),
    t("help.example.run"),
    t("help.example.dry_run"),
    t("help.example.interactive"),
    t("help.example.repl"),
  ].join("\n") + "\n";
}

interface TurnContext {
  query: string;
  yes: boolean;
  verbose: boolean;
  interactive: boolean;
  dryRun: boolean;
  configOverrides: Partial<Config>;
  isTerminal: boolean;
  io: CopilotIO;
  translateFn: typeof translate;
  reviseFn: typeof revise;
  execFn: typeof execAllowlisted;
  recordAuditFn: typeof recordAudit;
  readConfigFn: typeof readConfig;
  // Tx channel dependencies (see the matching injection points in CopilotOptions)
  txBeginFn: typeof defaultTxBegin;
  txProposeFn: typeof execTxPropose;
  txPreviewFn: typeof execTxPreview;
  txApplyFn: typeof execTxApply;
  // State memory read dependency (see the matching injection point in CopilotOptions)
  readStateFn: typeof readStateSummary;
}

/** Rendered result of renderLLMError: stderr copy + class + passthrough fields (for conditional audit expansion). */
interface RenderedLLMError {
  msg: string;
  kind: string;
  fields: {
    endpoint?: string;
    timeoutMs?: number;
    status?: number;
    body?: string;
    err?: string;
  };
}

/** Fallback class constant for errors without a kind property (unexpected exceptions), aligned with tests; not a member of llm.ts ErrorKind. */
const ERROR_KIND_UNKNOWN = "unknown";

/**
 * Render structured llm.ts errors as localized actionable copy. Upstream shape
 * is Error + (kind in timeout|http|network|config, fields); errors without kind
 * fall back to t("error.translate", raw message) + error_kind "unknown".
 * Timeout {1} is seconds: Math.round(timeoutMs/1000).
 */
function renderLLMError(err: unknown): RenderedLLMError {
  const originalMsg = err instanceof Error ? err.message : String(err);
  const e = err as { kind?: unknown; fields?: unknown } | null;
  const kind = typeof e?.kind === "string" ? e.kind : "";
  const fields = (e?.fields && typeof e.fields === "object"
    ? e.fields
    : {}) as RenderedLLMError["fields"];

  switch (kind) {
    case "timeout": {
      const timeoutSec = Math.round((fields.timeoutMs ?? 0) / 1000);
      return {
        msg: t("error.llm.timeout", fields.endpoint ?? "", timeoutSec),
        kind,
        fields,
      };
    }
    case "http":
      return {
        msg: t("error.llm.http", fields.endpoint ?? "", fields.status ?? "", fields.body ?? ""),
        kind,
        fields,
      };
    case "network":
      return {
        msg: t("error.llm.network", fields.endpoint ?? "", fields.err ?? originalMsg),
        kind,
        fields,
      };
    case "config":
      // Fixed copy (reminder to set key), no placeholders
      return { msg: t("error.llm.config"), kind, fields };
    default:
      return {
        msg: t("error.translate", originalMsg),
        kind: ERROR_KIND_UNKNOWN,
        fields,
      };
  }
}

/**
 * Build copilot_error audit args: three constant core keys, conditional field
 * details (no value means no key), no null/undefined noise.
 */
function buildErrorAuditArgs(
  query: string,
  rendered: RenderedLLMError,
): Record<string, unknown> {
  const { kind, fields } = rendered;
  return {
    query,
    error: rendered.msg,
    error_kind: kind,
    ...(fields.endpoint ? { endpoint: fields.endpoint } : {}),
    // timeout_ms is reported only for timeout/http (both llm.ts classes carry the field)
    ...(((kind === "timeout" || kind === "http") && typeof fields.timeoutMs === "number")
      ? { timeout_ms: fields.timeoutMs }
      : {}),
    ...(kind === "http" && typeof fields.status === "number" ? { status: fields.status } : {}),
  };
}

/**
 * Tx channel turn: begin -> propose (snapshot) -> preview (before/after diff)
 * -> y/n -> apply (real side effects). Only safe-tier (L0) tx reaches here;
 * caution/danger is intercepted by the display branch (L1/L2 never applies).
 * Failures render via t("tx.error.run") + copilot_error audit, never a stack.
 * "n" leaves the journal proposed and records copilot_tx_reject ("user denied
 * tx"). v1 tx has no [e]dit/[n] revision loop; tx feedback is a fresh query.
 */
async function runTxTurn(
  ctx: TurnContext,
  proposal: CommandProposal,
  txIntent: TxIntent,
): Promise<number> {
  const {
    query,
    yes,
    isTerminal,
    io,
    recordAuditFn,
    txBeginFn,
    txProposeFn,
    txPreviewFn,
    txApplyFn,
  } = ctx;
  // Same gate as the shell channel: -y / non-TTY counts as authorized (auto), TTY defaults to y/n
  const requireConfirmation = isTerminal && !yes;

  const begun = await txBeginFn();
  if (!begun.ok) {
    await io.writeStderr(t("tx.error.run", "begin", begun.error) + "\n");
    await recordAuditFn(
      "copilot_error",
      { query, stage: "begin", error: begun.error },
      "error",
    );
    return 1;
  }
  const txId = begun.txId;

  // Route propose by domain: "package <name>" -> package.set (bare name); else service.set.
  const pkgName = packageTargetName(txIntent.target);
  const txAdapter = pkgName !== null ? TX_ADAPTER_PACKAGE_SET : TX_ADAPTER_SERVICE_SET;
  const txTargetName = pkgName ?? txIntent.target;
  const proposed: TxProposeOutcome = await txProposeFn(txId, txAdapter, {
    name: txTargetName,
    desired_state: txIntent.desiredState,
  });
  if (!proposed.ok) {
    await io.writeStderr(t("tx.error.run", "propose", proposed.error) + "\n");
    await recordAuditFn(
      "copilot_error",
      { query, tx_id: txId, stage: "propose", error: proposed.error },
      "error",
    );
    return proposed.returncode || 1;
  }
  await recordAuditFn(
    "copilot_tx_propose",
    {
      query,
      tx_id: txId,
      adapter: txAdapter,
      target: txIntent.target,
      desired_state: txIntent.desiredState,
    },
    "success",
  );

  // Step 3: preview -- show the before -> after diff; failure does not block confirmation.
  const preview: TxPreviewOutcome = await txPreviewFn(txId);
  if (preview.ok) {
    await io.writeStdout(t("tx.preview.header", txId) + "\n");
    for (const entry of preview.diff) {
      await io.writeStdout(
        t(
          "tx.preview.diff",
          entry.index,
          entry.adapter,
          JSON.stringify(entry.args ?? null),
          JSON.stringify(entry.beforeState ?? null),
          JSON.stringify(entry.afterState ?? null),
        ) + "\n",
      );
    }
  } else {
    await io.writeStderr(t("tx.error.run", "preview", preview.error) + "\n");
  }

  // Step 4: y/n confirmation (L0 only; apply's real side effects must be authorized by this y)
  if (requireConfirmation) {
    while (true) {
      const choiceRaw = await io.readLine(t("tx.prompt.confirm"));
      if (choiceRaw === null) {
        // EOF (Ctrl-D) counts as decline: journal stays proposed, zero side effects
        await recordAuditFn("copilot_cancel", { query, proposal, tx_id: txId }, "denied");
        return 0;
      }

      const choice = choiceRaw.trim().toLowerCase();
      if (choice === "y" || choice === "yes") {
        break;
      }
      if (choice === "n" || choice === "no") {
        await recordAuditFn(
          "copilot_tx_reject",
          { query, tx_id: txId, reason: "user denied tx" },
          "denied",
        );
        await io.writeStdout(t("tx.reject.dropped") + "\n");
        return 0;
      }
      if (choice === "q" || choice === "quit") {
        await recordAuditFn("copilot_cancel", { query, proposal, tx_id: txId }, "denied");
        return 0;
      }
      await io.writeStdout(t("tx.prompt.invalid") + "\n");
    }
  }

  const applied: TxApplyOutcome = await txApplyFn(txId);
  if (!applied.ok) {
    await io.writeStderr(t("tx.error.run", "apply", applied.error) + "\n");
    await recordAuditFn(
      "copilot_error",
      { query, tx_id: txId, stage: "apply", error: applied.error },
      "error",
    );
    return applied.returncode || 1;
  }
  await io.writeStdout(t("tx.result.applied", txId) + "\n");
  await recordAuditFn(
    "copilot_tx_apply",
    {
      query,
      tx_id: txId,
      target: txIntent.target,
      desired_state: txIntent.desiredState,
      // auto:true = -y / non-TTY auto-authorization; false = explicit "y" in the y/n loop
      auto: !requireConfirmation,
    },
    "success",
  );
  return 0;
}

/** One query turn: translate -> parse/validate -> verbose/dryRun -> interactive confirmation -> execute. */
async function runQueryTurn(ctx: TurnContext): Promise<number> {
  const {
    query,
    yes,
    verbose,
    interactive,
    dryRun,
    configOverrides,
    isTerminal,
    io,
    translateFn,
    reviseFn,
    execFn,
    recordAuditFn,
    readConfigFn,
    readStateFn,
  } = ctx;

  const stateSummary = await readStateFn();
  for (const deniedPath of stateSummary.errors) {
    await io.writeStderr(t("state.summary.error", deniedPath) + "\n");
  }
  const stateBlock = stateSummary.entries.length > 0 ? stateSummary.text : "";

  let config: Config;
  try {
    config = readConfigFn(configOverrides);
  } catch (err: unknown) {
    const msg = err instanceof Error ? err.message : String(err);
    await io.writeStderr(t("error.config", msg) + "\n");
    await recordAuditFn("copilot_error", { query, error: msg }, "error");
    // Config errors (missing LLM key etc.) are unmet preconditions: 0 success / 1 runtime failure / 2 usage/precondition unmet
    return 2;
  }

  // Step 1: translate; stateBlock appends KNOWN STATE, empty passes undefined (prompt unchanged).
  let rawLlmOutput: string;
  try {
    rawLlmOutput = await translateFn(query, configOverrides, stateBlock || undefined);
  } catch (err: unknown) {
    // Structured error -> i18n actionable copy; audit carries error_kind + conditional fields.
    const rendered = renderLLMError(err);
    await io.writeStderr(rendered.msg + "\n");
    await recordAuditFn(
      "copilot_error",
      buildErrorAuditArgs(query, rendered),
      "error",
    );
    return 1;
  }

  let proposal: CommandProposal;
  try {
    proposal = parseProposal(rawLlmOutput);
  } catch (err: unknown) {
    const msg = err instanceof Error ? err.message : String(err);
    await io.writeStderr(t("error.policy_reject", msg) + "\n");
    await recordAuditFn(
      "copilot_reject",
      { query, rawOutput: rawLlmOutput, reason: msg },
      "denied",
    );
    return 1;
  }

  // Step 2: tx intent detection; a reserved verb routes to classifyTxProposal (shell classifier not involved, race clause)
  const txIntent = detectTxIntent(proposal);

  // Step 3: local static risk tiering (LLM never self-labels). Only L0 (safe +
  // whitelisted shell, or safe tx) may run; everything else is display-only.
  let risk: RiskAssessment;
  try {
    risk = txIntent
      ? classifyTxProposal(txIntent.intent, txIntent.target, txIntent.desiredState)
      : classifyProposal(proposal);
  } catch (err: unknown) {
    // Input defense: empty target / unknown intent fail closed before begin (zero spawn).
    const msg = err instanceof Error ? err.message : String(err);
    await io.writeStderr(t("error.policy_reject", msg) + "\n");
    await recordAuditFn(
      "copilot_reject",
      { query, proposal, reason: msg },
      "denied",
    );
    return 126;
  }

  // Normalization contract: the shell path carries no tx_kind, absent means "shell" (do not compare literals).
  const txKind = risk.tx_kind ?? "shell";
  // Tx channel admission: require explicit tx_kind and safe tier; caution/danger tx takes the display path.
  const isTxChannel = txKind !== "shell" && risk.level === "safe";

  const proposedStr = proposal.args.length > 0
    ? `${proposal.command} ${proposal.args.join(" ")}`
    : proposal.command;

  // Display path: caution / danger / safe outside whitelist / caution-danger
  // tx. Architecturally unexecutable (no y offered); L1/L2 tx never applies.
  if (!isTxChannel && (risk.level !== "safe" || !L0_WHITELIST.has(proposal.command))) {
    if (risk.level === "safe") {
      // Safe outside whitelist: check-mark banner + manual execution hint (e.g. git --version)
      await io.writeStdout(t("risk.banner.safe") + "\n");
    } else if (risk.level === "caution") {
      await io.writeStdout(t("risk.banner.caution") + "\n");
    } else {
      // danger: siren banner; reason line only for pattern keys (defensive).
      await io.writeStdout(t("risk.banner.danger") + "\n");
      if (
        risk.reasonKey &&
        risk.reasonKey !== "risk.reason.outside_sandbox" &&
        risk.reasonKey !== "risk.reason.caution_command"
      ) {
        await io.writeStdout(`${t("risk.reason_label")}${t(risk.reasonKey)}\n`);
      }
    }
    await io.writeStdout(`→ ${proposedStr}\n`);
    if (proposal.explanation) {
      await io.writeStdout(`  ${proposal.explanation}\n`);
    }
    await io.writeStdout(t("risk.manual_hint") + "\n");
    // Display path records copilot_reject/denied (even dry-run); reason holds
    // the raw i18n key; tx proposals add intent/target/desired_state.
    await recordAuditFn(
      "copilot_reject",
      {
        command: proposal.command,
        args: proposal.args,
        risk: risk.level,
        reason: risk.reasonKey,
        ...(txIntent
          ? {
            tx_kind: txKind,
            target: txIntent.target,
            desired_state: txIntent.desiredState,
          }
          : {}),
      },
      "denied",
    );
    return 0;
  }

  // Step 4: verbose prints the translation before any I/O-triggering action
  // (recordAudit may pop a deno permission prompt). dryRun has its own preview.
  if (verbose && !dryRun) {
    await io.writeStdout(t("verbose.preview", proposedStr) + "\n");
    if (proposal.explanation) {
      await io.writeStdout(t("verbose.explanation", proposal.explanation) + "\n");
    }
  }

  // Step 5: audit the translation event (after verbose); hash-chain digests args as a whole.
  await recordAuditFn(
    "copilot_translate",
    {
      query,
      round: 0,
      risk_level: risk.level,
      ...(txIntent ? { tx_kind: txKind } : {}),
    },
    "success",
  );

  if (dryRun) {
    await io.writeStdout(t("dryrun.would_execute", proposedStr) + "\n");
    if (verbose && proposal.explanation) {
      await io.writeStdout(t("dryrun.explanation", proposal.explanation) + "\n");
    }
    await recordAuditFn(
      "copilot_confirm",
      {
        command: proposal.command,
        args: proposal.args,
        mode: "dry-run",
        risk_level: "safe",
        // dry-run also has zero side effects for tx: no begin, no propose, no apply
        ...(txIntent ? { tx_kind: txKind } : {}),
      },
      "success",
    );
    return 0;
  }

  // Step 6: confirmation policy. TTY defaults y/n, -y skips; non-TTY runs only
  // whitelisted read-only diagnostics; -i + non-TTY is rejected at runCopilot.
  const requireConfirmation = isTerminal && !yes;

  // Step 7: safe tx routes to the tx channel; caution/danger already returned.
  if (isTxChannel && txIntent) {
    return await runTxTurn(ctx, proposal, txIntent);
  }

  if (!requireConfirmation) {
    // Sandbox execution path (reachable only by L0 whitelisted read-only diagnostics)
    await recordAuditFn(
      "copilot_confirm",
      {
        command: proposal.command,
        args: proposal.args,
        // Non-requireConfirmation runs automatically (auto true); the y path writes auto false.
        auto: !requireConfirmation,
        // Reaching here implies L0 (safe + whitelisted); risk_level is for audit chain queries
        risk_level: "safe",
      },
      "success",
    );
    const execResult = await execFn(proposal.command, proposal.args);
    if (execResult.stdout) {
      await io.writeStdout(execResult.stdout);
    }
    if (execResult.stderr) {
      await io.writeStderr(execResult.stderr);
    }
    return execResult.returncode;
  }

  // Revision state: base prompt + KNOWN STATE, matching first translate (injection symmetry).
  const history: Array<{
    role: "system" | "user" | "assistant";
    content: string;
  }> = [
    {
      role: "system",
      content: stateBlock
        ? `${buildSystemPrompt(currentLocale())}\n\n${stateBlock}`
        : buildSystemPrompt(currentLocale()),
    },
    { role: "user", content: query },
    { role: "assistant", content: rawLlmOutput },
  ];
  let revisionRound = 0;

  while (true) {
    const proposedStr =
      proposal.args.length > 0
        ? `${proposal.command} ${proposal.args.join(" ")}`
        : proposal.command;

    const display =
      t("confirm.request", query) + "\n" +
      t("confirm.proposed", proposedStr) + "\n" +
      t("confirm.explanation", proposal.explanation) + "\n" +
      t("confirm.privacy", config.provider) + "\n";

    await io.writeStdout(display);

    const choiceRaw = await io.readLine(t("confirm.prompt"));
    if (choiceRaw === null) {
      // EOF (Ctrl-D) counts as quit
      await recordAuditFn("copilot_cancel", { query, proposal }, "denied");
      return 0;
    }

    const choice = choiceRaw.trim().toLowerCase();

    if (choice === "y" || choice === "yes") {
      await recordAuditFn(
        "copilot_confirm",
        {
          command: proposal.command,
          args: proposal.args,
          auto: false,
          // Explicit user confirmation before L0 sandbox execution; risk_level is always safe (non-L0 was intercepted by the display path)
          risk_level: "safe",
        },
        "success",
      );

      const execResult = await execFn(proposal.command, proposal.args);
      if (execResult.stdout) {
        await io.writeStdout(execResult.stdout);
      }
      if (execResult.stderr) {
        await io.writeStderr(execResult.stderr);
      }
      return execResult.returncode;
    }

    if (choice === "e" || choice === "edit") {
      const editLine = await io.readLine(t("confirm.edit_prompt"));
      if (editLine === null) {
        await recordAuditFn("copilot_cancel", { query, proposal }, "denied");
        return 0;
      }

      const trimmed = editLine.trim();
      if (!trimmed) {
        continue;
      }

      const parts = trimmed.split(/\s+/);
      const newProposal: CommandProposal = {
        command: parts[0],
        args: parts.slice(1),
        explanation: `${proposal.explanation} (user edited)`,
      };

      try {
        validateProposal(newProposal);
      } catch (err: unknown) {
        const msg = err instanceof Error ? err.message : String(err);
        await io.writeStderr(t("error.policy_reject", msg) + "\n");
        await recordAuditFn(
          "copilot_reject",
          {
            query,
            proposal: newProposal,
            reason: msg,
          },
          "denied",
        );
        continue;
      }

      await recordAuditFn(
        "copilot_edit",
        {
          original: proposal,
          edited: newProposal,
        },
        "success",
      );

      proposal = newProposal;
      continue;
    }

    if (choice === "n" || choice === "no") {
      revisionRound++;
      if (revisionRound > 3) {
        await io.writeStderr(t("confirm.revision_limit") + "\n");
        await recordAuditFn(
          "copilot_reject",
          {
            query,
            reason: "revision limit reached",
          },
          "denied",
        );
        return 1;
      }

      const feedback = await io.readLine(t("confirm.feedback_prompt"));
      if (feedback === null) {
        await recordAuditFn("copilot_cancel", { query, proposal }, "denied");
        return 0;
      }

      let revisedRawOutput: string;
      try {
        revisedRawOutput = await reviseFn(history, feedback, configOverrides);
      } catch (err: unknown) {
        // revise shares callProvider/error shape: renderLLMError + copilot_error audit.
        const rendered = renderLLMError(err);
        await io.writeStderr(rendered.msg + "\n");
        await recordAuditFn(
          "copilot_error",
          buildErrorAuditArgs(query, rendered),
          "error",
        );
        return 1;
      }

      let revisedProposal: CommandProposal;
      try {
        revisedProposal = parseProposal(revisedRawOutput);
      } catch (err: unknown) {
        const msg = err instanceof Error ? err.message : String(err);
        await io.writeStderr(t("error.policy_reject", msg) + "\n");
        await recordAuditFn(
          "copilot_reject",
          {
            query,
            rawOutput: revisedRawOutput,
            reason: msg,
          },
          "denied",
        );
        return 1;
      }

      try {
        validateProposal(revisedProposal);
      } catch (err: unknown) {
        const msg = err instanceof Error ? err.message : String(err);
        await io.writeStderr(t("error.policy_reject", msg) + "\n");
        await recordAuditFn(
          "copilot_reject",
          {
            query,
            proposal: revisedProposal,
            reason: msg,
          },
          "denied",
        );
        return 126;
      }

      history.push({ role: "user", content: feedback });
      history.push({ role: "assistant", content: revisedRawOutput });
      proposal = revisedProposal;
      continue;
    }

    if (choice === "q" || choice === "quit") {
      await recordAuditFn("copilot_cancel", { query, proposal }, "denied");
      return 0;
    }

    await io.writeStdout(t("confirm.invalid_choice") + "\n");
  }
}

export async function runCopilot(options?: CopilotOptions): Promise<number> {
  // i18n init must run first so subsequent t() calls get localized copy.
  // Do not call t() before it, and do not hoist parseArgs above it.
  await initI18n();

  const io = createIO(options);
  const rawArgs =
    options?.args ??
    (typeof Deno?.args !== "undefined"
      ? Deno.args
      : (globalThis as any).process?.argv?.slice(2) ?? []);

  const parsed = parseArgs(rawArgs);

  const yes = options?.yes ?? parsed.yes;
  const verbose = options?.verbose ?? parsed.verbose;
  const interactive = options?.interactive ?? parsed.interactive;
  const dryRun = options?.dryRun ?? parsed.dryRun;
  const provider = options?.provider ?? parsed.provider;
  const model = options?.model ?? parsed.model;
  const baseUrl = options?.baseUrl ?? parsed.baseUrl;
  const help = parsed.help;
  const version = parsed.version;

  const configOverrides: Partial<Config> = {
    provider: (provider === "openai" || provider === "anthropic") ? provider : undefined,
    model,
    baseUrl,
  };

  const translateFn = options?.translateFn ?? translate;
  const reviseFn = options?.reviseFn ?? revise;
  const execFn = options?.execFn ?? execAllowlisted;
  const recordAuditFn = options?.recordAuditFn ?? recordAudit;
  const readConfigFn = options?.readConfigFn ?? readConfig;
  const resolveAuditPathFn = options?.resolveAuditPathFn ?? resolveAuditPath;
  const txBeginFn = options?.txBeginFn ?? defaultTxBegin;
  const txProposeFn = options?.txProposeFn ?? execTxPropose;
  const txPreviewFn = options?.txPreviewFn ?? execTxPreview;
  const txApplyFn = options?.txApplyFn ?? execTxApply;
  const readStateFn = options?.readStateFn ?? readStateSummary;

  if (help) {
    await io.writeStdout(getHelpMessage());
    return 0;
  }

  if (version) {
    await io.writeStdout(t("version.banner", VERSION) + "\n");
    return 0;
  }

  // Audit-readiness check precedes any query turn: neither path writable means
  // fail-closed at startup (rc=2), never silently drop hash-chain audit.
  if (!resolveAuditPathFn()) {
    await io.writeStderr(t("error.audit_unavailable") + "\n");
    return 2;
  }

  let query = (options?.query ?? parsed.query).trim();

  if (!io.isTerminal) {
    // The only rejected combination: explicit interactive confirmation requested but stdin is not a terminal
    if (interactive) {
      await io.writeStderr(t("error.interactive_non_tty"));
      return 1;
    }

    if (!query && io.readStdinAll) {
      query = await io.readStdinAll();
    }

    if (!query) {
      return 0;
    }

    return await runQueryTurn({
      query,
      yes: true,
      verbose,
      interactive: false,
      dryRun,
      configOverrides,
      isTerminal: false,
      io,
      translateFn,
      reviseFn,
      execFn,
      recordAuditFn,
      readConfigFn,
      txBeginFn,
      txProposeFn,
      txPreviewFn,
      txApplyFn,
      readStateFn,
    });
  }

  if (query) {
    return await runQueryTurn({
      query,
      yes,
      verbose,
      interactive,
      dryRun,
      configOverrides,
      isTerminal: true,
      io,
      translateFn,
      reviseFn,
      execFn,
      recordAuditFn,
      readConfigFn,
      txBeginFn,
      txProposeFn,
      txPreviewFn,
      txApplyFn,
      readStateFn,
    });
  }

  while (true) {
    const line = await io.readLine(t("repl.prompt"));
    if (line === null) {
      await io.writeStdout("\n");
      return 0;
    }

    const trimmed = line.trim();
    if (trimmed === "exit" || trimmed === "quit") {
      return 0;
    }
    if (!trimmed) {
      continue;
    }

    // CLI-level verbose/interactive/dryRun flags apply to every REPL query.
    await runQueryTurn({
      query: trimmed,
      yes: false,
      verbose,
      interactive,
      dryRun,
      configOverrides,
      isTerminal: true,
      io,
      translateFn,
      reviseFn,
      execFn,
      recordAuditFn,
      readConfigFn,
      txBeginFn,
      txProposeFn,
      txPreviewFn,
      txApplyFn,
      readStateFn,
    });
  }
}

if (import.meta.main) {
  const code = await runCopilot();
  if (typeof (globalThis as any).Deno?.exit === "function") {
    (globalThis as any).Deno.exit(code);
  } else if (typeof process?.exit === "function") {
    process.exit(code);
  }
}
