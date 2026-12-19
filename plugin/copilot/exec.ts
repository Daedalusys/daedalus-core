/**
 * Daedalus OS Copilot command execution bridge: spawns the sandboxed
 * daedalus-shell Go MCP server (stdio JSON-RPC) and calls `shell_exec` over
 * newline-delimited JSON-RPC 2.0; enforces a 40s watchdog, separates stderr/
 * stdout, cleans up on SIGINT, and parses the inner result.
 */

export interface ExecResult {
  stdout: string;
  stderr: string;
  returncode: number;
  error?: string | null;
  // Outcome vocabulary (ok/ran_and_failed/denied/timeout) produced by
  // daedalus-shell: ran_and_failed means the command ran with a non-zero exit,
  // error is null, and callers inspect returncode.
  outcome?: string;
}

// Track active child processes for safe cleanup on signal termination
const activeProcesses = new Set<{ kill(signo?: string): void }>();

let signalHandlerRegistered = false;

function ensureSignalHandlerRegistered(): void {
  if (signalHandlerRegistered) {
    return;
  }
  signalHandlerRegistered = true;

  const handleSigint = () => {
    for (const proc of activeProcesses) {
      try {
        proc.kill("SIGKILL");
      } catch {
        // The child may already have exited (kill failure means it is dead; ignoring is safe).
      }
    }
    activeProcesses.clear();

    if (typeof (globalThis as any).Deno?.exit === "function") {
      (globalThis as any).Deno.exit(130);
    } else if (typeof process?.exit === "function") {
      process.exit(130);
    }
  };

  if (typeof (globalThis as any).Deno?.addSignalListener === "function") {
    try {
      (globalThis as any).Deno.addSignalListener("SIGINT", handleSigint);
    } catch {
      // Fall back if the Deno environment lacks signal listeners
      if (typeof process?.on === "function") {
        process.on("SIGINT", handleSigint);
      }
    }
  } else if (typeof process?.on === "function") {
    process.on("SIGINT", handleSigint);
  }
}

function pathExists(target: string): boolean {
  try {
    (globalThis as any).Deno.statSync(target);
    return true;
  } catch {
    return false;
  }
}

// Watchdog default 40s; valid env override range is clamped to [1000, 300000].
const DEFAULT_WATCHDOG_TIMEOUT_MS = 40000;

/**
 * Read the watchdog timeout in ms: DAEDALUS_WATCHDOG_TIMEOUT_MS env override ->
 * default 40000. execAllowlisted (MCP bridge) and the tx CLI layer (execTx*)
 * share this knob so both execution channels have byte-identical timeout
 * semantics (rc 124 / SIGKILL / same message copy).
 *
 * Range handling matches llm.ts parseTimeoutMs: unset/non-decimal-integer/
 * non-positive falls back to default; valid values clamp to [1000, 300000].
 * This prevents `setTimeout(NaN|0)` from firing immediately -- which would mark
 * every normal command as timed out with a false rc 124, worse than no watchdog;
 * huge values would make the watchdog useless (a process could hang forever).
 */
export function resolveWatchdogTimeoutMs(): number {
  const raw = typeof (globalThis as any).Deno?.env?.get === "function"
    ? (globalThis as any).Deno.env.get("DAEDALUS_WATCHDOG_TIMEOUT_MS")
    : process.env.DAEDALUS_WATCHDOG_TIMEOUT_MS;
  if (raw === undefined || raw === "") {
    return DEFAULT_WATCHDOG_TIMEOUT_MS;
  }
  // Strict decimal-integer shape gate. parseInt silently parses prefixes:
  // "1e5" -> 1 and "30s" -> 30, reading an operator override as something else
  // (and hitting the clamp lower bound, firing the watchdog in seconds); on a
  // shape mismatch fall back to default explicitly, never guess intent.
  if (!/^\d+$/.test(raw)) {
    return DEFAULT_WATCHDOG_TIMEOUT_MS;
  }
  const n = Number(raw);
  if (!Number.isFinite(n) || n <= 0) {
    return DEFAULT_WATCHDOG_TIMEOUT_MS;
  }
  return Math.min(300_000, Math.max(1_000, n));
}

/**
 * Resolve the Go daedalus-shell MCP server (stdio JSON-RPC) binary path.
 * Order: (1) DAEDALUS_SHELL_BIN env override (the only channel for out-of-repo
 * paths and demo layout locations; scripts/copilot-prep.sh injects it for
 * `just dev-copilot`) -> (2) production default /usr/local/bin/daedalus-shell
 * (image shipping path; always takes precedence over all dev candidates --
 * the production resolution order is a byte-frozen guardrail, do not touch) ->
 * (3) dev fallback = in-repo install state
 * files/system/usr/local/bin/daedalus-shell (materialized by `just plugin-pack`).
 * Demo prefix rewriting does not live here: host-side
 * cmd/daedalus-host/paths_demo.go rewrites image paths while constructing the
 * entrypoint, and its runtime chain ends up in (1).
 * Host argv rule: candidates must stay inside this repo and never climb parent
 * directories; when every probe fails, fall back to the production path (so the
 * user sees a friendly error).
 */
function resolveShellBinary(): string {
  const envPath =
    typeof (globalThis as any).Deno?.env?.get === "function"
      ? (globalThis as any).Deno.env.get("DAEDALUS_SHELL_BIN")
      : process.env.DAEDALUS_SHELL_BIN;
  if (envPath) {
    return envPath;
  }

  const productionPath = "/usr/local/bin/daedalus-shell";
  if (pathExists(productionPath)) {
    return productionPath;
  }

  // In-repo install-state candidates (1:1 with tests/deno/exec.test.ts enumeration; never probe outside the repo)
  const devCandidates = [
    "files/system/usr/local/bin/daedalus-shell",
    "daedalus-core/files/system/usr/local/bin/daedalus-shell",
    "../daedalus-core/files/system/usr/local/bin/daedalus-shell",
  ];
  for (const rel of devCandidates) {
    if (pathExists(rel)) {
      return rel;
    }
  }
  return productionPath;
}

/**
 * Resolve the Go daedalus-tx transaction primitive CLI (plain CLI, not an MCP
 * server) binary path. Mirrors resolveShellBinary item by item:
 * DAEDALUS_TX_BIN override -> production default /usr/local/bin/daedalus-tx ->
 * in-repo build artifacts (including climbing up to 10 parent directories);
 * on total failure fall back to the production path. The manifest
 * `--allow-run` permits this binary; override + walk-up in dev is the agreed
 * compliant dev flow (v1: daedalus-tx is the calling user's own process).
 */
function resolveTxBinary(): string {
  const envPath = typeof (globalThis as any).Deno?.env?.get === "function"
    ? (globalThis as any).Deno.env.get("DAEDALUS_TX_BIN")
    : process.env.DAEDALUS_TX_BIN;
  if (envPath) {
    return envPath;
  }

  const productionPath = "/usr/local/bin/daedalus-tx";
  if (pathExists(productionPath)) {
    return productionPath;
  }

  const devCandidates = [
    "daedalus-core/bin/daedalus-tx",
    "../daedalus-core/bin/daedalus-tx",
  ];
  for (const rel of devCandidates) {
    if (pathExists(rel)) {
      return rel;
    }
  }

  // Climb up to 10 parent directories looking for an in-repo build artifact
  let cwd = (globalThis as any).Deno.cwd();
  for (let i = 0; i < 10; i++) {
    const tryPath = `${cwd}/daedalus-core/bin/daedalus-tx`;
    if (pathExists(tryPath)) {
      return tryPath;
    }
    const parent = cwd.replace(/\/[^/]+\/?$/, "");
    if (parent === cwd) break;
    cwd = parent;
  }
  return productionPath;
}

export async function execAllowlisted(
  command: string,
  args: string[] = [],
): Promise<ExecResult> {
  ensureSignalHandlerRegistered();

  const shellBinary = resolveShellBinary();

  const CommandConstructor = (globalThis as any).Deno?.Command;
  if (!CommandConstructor) {
    throw new Error("Deno.Command is not available in the current runtime environment");
  }

  // The Go binary is a self-contained static executable; the stdio MCP
  // handshake is unchanged. Runtime permission sandboxing is carried by the
  // systemd unit (DynamicUser/ProtectSystem/Landlock/seccomp).
  const childCmd = new CommandConstructor(shellBinary, {
    args: [],
    stdin: "piped",
    stdout: "piped",
    stderr: "piped",
  });

  let childProcess: any;
  try {
    childProcess = childCmd.spawn();
  } catch (err: unknown) {
    const msg = err instanceof Error ? err.message : String(err);
    return {
      stdout: "",
      stderr: `Failed to spawn shell MCP server: ${msg}`,
      returncode: 1,
      error: msg,
    };
  }

  activeProcesses.add(childProcess);

  const encoder = new TextEncoder();
  const decoder = new TextDecoder();

  let childStderrText = "";
  const stderrPromise = (async () => {
    try {
      if (childProcess.stderr && typeof childProcess.stderr.getReader === "function") {
        const reader = childProcess.stderr.getReader();
        while (true) {
          const { value, done } = await reader.read();
          if (done) break;
          if (value) {
            childStderrText += decoder.decode(value, { stream: true });
          }
        }
      } else if (childProcess.stderr && typeof childProcess.stderr.read === "function") {
        const buf = new Uint8Array(4096);
        while (true) {
          const n = await childProcess.stderr.read(buf);
          if (n === null || n === 0) break;
          childStderrText += decoder.decode(buf.subarray(0, n), { stream: true });
        }
      }
    } catch {
      // Ignore stderr stream transfer errors
    }
  })();

  let timeoutId: any;
  let isTimedOut = false;

  // Watchdog timeout shares the same resolution as the tx call layer
  const timeoutMs = resolveWatchdogTimeoutMs();

  const watchdogPromise = new Promise<ExecResult>((resolve) => {
    timeoutId = setTimeout(() => {
      isTimedOut = true;
      try {
        childProcess.kill("SIGKILL");
      } catch {
        // Ignore if already terminated
      }
      resolve({
        stdout: "",
        stderr: `Timeout: command execution exceeded ${timeoutMs / 1000}s`,
        returncode: 124,
        error: "copilot exec timeout",
      });
    }, timeoutMs);
  });

  const rpcPromise = (async (): Promise<ExecResult> => {
    try {
      const stdinWriter = childProcess.stdin?.getWriter
        ? childProcess.stdin.getWriter()
        : null;

      const writeLine = async (msg: Record<string, unknown>) => {
        const line = encoder.encode(JSON.stringify(msg) + "\n");
        if (stdinWriter) {
          await stdinWriter.write(line);
        } else if (childProcess.stdin?.write) {
          await childProcess.stdin.write(line);
        }
      };

      let stdoutBuffer = "";
      const stdoutReader = childProcess.stdout?.getReader
        ? childProcess.stdout.getReader()
        : null;

      const readNextJsonLine = async (): Promise<Record<string, unknown>> => {
        while (true) {
          const newlineIdx = stdoutBuffer.indexOf("\n");
          if (newlineIdx !== -1) {
            const rawLine = stdoutBuffer.slice(0, newlineIdx).trim();
            stdoutBuffer = stdoutBuffer.slice(newlineIdx + 1);
            if (rawLine.length > 0) {
              return JSON.parse(rawLine);
            }
            continue;
          }

          let chunk: Uint8Array | null = null;
          if (stdoutReader) {
            const { value, done } = await stdoutReader.read();
            if (done) {
              break;
            }
            chunk = value;
          } else if (childProcess.stdout?.read) {
            const buf = new Uint8Array(4096);
            const n = await childProcess.stdout.read(buf);
            if (n === null || n === 0) {
              break;
            }
            chunk = buf.subarray(0, n);
          } else {
            break;
          }

          if (chunk) {
            stdoutBuffer += decoder.decode(chunk, { stream: true });
          }
        }

        const remaining = stdoutBuffer.trim();
        if (remaining.length > 0) {
          stdoutBuffer = "";
          return JSON.parse(remaining);
        }

        throw new Error("Unexpected EOF from shell MCP server stdout");
      };

      await writeLine({
        jsonrpc: "2.0",
        id: 1,
        method: "initialize",
        params: {
          protocolVersion: "2024-11-05",
          capabilities: {},
          clientInfo: {
            name: "daedalus-copilot",
            version: "1.0",
          },
        },
      });

      const initResp = await readNextJsonLine();
      if (initResp.id !== 1 || initResp.error) {
        throw new Error(
          `MCP initialize failed: ${
            initResp.error
              ? JSON.stringify(initResp.error)
              : `unexpected id ${initResp.id}`
          }`,
        );
      }

      await writeLine({
        jsonrpc: "2.0",
        method: "notifications/initialized",
      });

      await writeLine({
        jsonrpc: "2.0",
        id: 2,
        method: "tools/call",
        params: {
          name: "shell_exec",
          arguments: {
            command,
            args,
          },
        },
      });

      const callResp = await readNextJsonLine();
      if (callResp.id !== 2) {
        throw new Error(`Expected response id 2, got ${callResp.id}`);
      }

      if (callResp.error) {
        const errObj = callResp.error as Record<string, unknown>;
        return {
          stdout: "",
          stderr: String(errObj.message || "MCP tools/call error"),
          returncode: typeof errObj.code === "number" ? errObj.code : 1,
          error: String(errObj.message || "MCP tools/call error"),
        };
      }

      const result = callResp.result as Record<string, unknown>;
      const contentList = (result?.content as Array<{ type: string; text: string }>) || [];
      const firstText = contentList[0]?.text;

      if (typeof firstText !== "string") {
        throw new Error("MCP response missing result.content[0].text payload");
      }

      const innerResult = JSON.parse(firstText) as {
        stdout?: string;
        stderr?: string;
        returncode?: number;
        error?: string | null;
        outcome?: string;
      };

      return {
        stdout: typeof innerResult.stdout === "string" ? innerResult.stdout : "",
        stderr: typeof innerResult.stderr === "string" ? innerResult.stderr : "",
        returncode:
          typeof innerResult.returncode === "number" ? innerResult.returncode : 0,
        error: innerResult.error ?? null,
        outcome: typeof innerResult.outcome === "string"
          ? innerResult.outcome
          : undefined,
      };
    } catch (rpcErr: unknown) {
      if (isTimedOut) {
        return {
          stdout: "",
          stderr: `Timeout: command execution exceeded ${timeoutMs / 1000}s`,
          returncode: 124,
          error: "copilot exec timeout",
        };
      }
      const msg = rpcErr instanceof Error ? rpcErr.message : String(rpcErr);
      return {
        stdout: "",
        stderr: msg,
        returncode: 1,
        error: msg,
      };
    } finally {
      // Clean up the child process unless it was terminated by the watchdog
      if (!isTimedOut) {
        try {
          childProcess.kill("SIGTERM");
        } catch {
          // The child process may already be terminated
        }
      }
    }
  })();

  try {
    const result = await Promise.race([rpcPromise, watchdogPromise]);
    return result;
  } finally {
    if (timeoutId) {
      clearTimeout(timeoutId);
    }
    activeProcesses.delete(childProcess);
    await stderrPromise.catch(() => {});
  }
}

// ===========================================================================
// daedalus-tx transaction primitive call layer.
//
// Key difference from execAllowlisted: daedalus-tx is a user-space one-shot CLI,
// not a stdio MCP server -- each call spawns argv and reads exactly one
// machine-readable JSON document from stdout; errors also use {"error":...} +
// non-zero exit (1 runtime / 2 usage). This layer directly JSON.parses CLI
// stdout without the MCP result.content[].text double-wrapping -- no MCP-wire
// double-backslash escaping (\"ActiveState\" shape), just one layer of document
// escaping parsed once to get final values.
// Failures never throw: non-zero exit / unparseable stdout / spawn failure /
// watchdog timeout all normalize to a structured TxFailure (discriminated by
// kind) rendered by the caller (main.ts).
// The watchdog is fully shared with the shell channel: resolveWatchdogTimeoutMs
// + SIGKILL + rc 124 + "copilot exec timeout" copy + activeProcesses cleanup.
// ===========================================================================

/** Transaction lifecycle status (byte-identical to internal/tx Status wire tokens). */
export type TxStatus =
  | "proposed"
  | "applying"
  | "applied"
  | "rolled_back"
  | "failed";

/** Normalized step execution result -- JSON keys are the internal/tx/tx.go OpResult wire contract. */
export interface TxOpResult {
  returncode: number;
  stdout?: string;
  stderr?: string;
  error?: string;
}

/** Transaction step -- wire keys stay snake_case (args/before_state/after_state/op_result), not remapped. */
export interface TxStep {
  index: number;
  adapter: string;
  args?: unknown;
  before_state?: unknown;
  after_state?: unknown;
  op_result: TxOpResult;
}

/** Full transaction journal -- serialized form of internal/tx.Transaction (five keys on the Go side). */
export interface TxJournal {
  id: string;
  created_at: string;
  status: TxStatus;
  steps?: TxStep[];
  rollback_plan: { steps?: TxStep[] };
}

/** Structured failure discriminator: not found / usage (exit 2) / runtime (exit 1) / watchdog / spawn failure / parse failure. */
export type TxErrorKind =
  | "tx_not_found"
  | "tx_usage_error"
  | "tx_runtime_error"
  | "tx_timeout"
  | "tx_spawn_error"
  | "tx_parse_error";

/** Unified failure shape for execTx* (the only exit; never throws). */
export interface TxFailure {
  ok: false;
  kind: TxErrorKind;
  returncode: number;
  error: string;
  stderr: string;
}

/** propose success: full journal + convenience Before/AfterState views of the newly appended last step. */
export interface TxProposeSuccess {
  ok: true;
  journal: TxJournal;
  step: TxStep;
  beforeState: unknown;
  afterState: unknown;
}

/** Single preview diff entry: before -> after view of one step. */
export interface TxPreviewDiffEntry {
  index: number;
  adapter: string;
  args: unknown;
  beforeState: unknown;
  afterState: unknown;
}

/** preview success: full journal + step diff view for rendering (typed form of the status subcommand). */
export interface TxPreviewSuccess {
  ok: true;
  journal: TxJournal;
  diff: TxPreviewDiffEntry[];
}

/** apply success: full journal + per-step op_result set (OpResult set of the wire contract). */
export interface TxApplySuccess {
  ok: true;
  journal: TxJournal;
  opResults: TxOpResult[];
}

export type TxProposeOutcome = TxProposeSuccess | TxFailure;
export type TxPreviewOutcome = TxPreviewSuccess | TxFailure;
export type TxApplyOutcome = TxApplySuccess | TxFailure;

// Full status validation table (wire-protocol fail-closed: unknown status token is a parse failure).
const TX_STATUS_SET = new Set<string>([
  "proposed",
  "applying",
  "applied",
  "rolled_back",
  "failed",
]);

// "transaction <16hex> not found" is the not-found sentinel of cmdApply/
// cmdStatus (commands.go mustLoad), normalized to tx_not_found for callers.
const TX_NOT_FOUND_RE = /^transaction [a-f0-9]{16} not found$/;

/** Raw runTxCli result: ExecResult shape plus a failure-channel discriminator (kind). */
interface TxRawRun {
  stdout: string;
  stderr: string;
  returncode: number;
  kind: "" | "timeout" | "spawn_error";
  error: string | null;
}

/**
 * Spawn the daedalus-tx resolved by resolveTxBinary() (argv passed directly, no
 * shell interpretation), collect stdout/stderr until exit, and apply the same
 * watchdog as execAllowlisted throughout (SIGKILL on timeout, rc 124). This
 * function does no JSON parsing.
 */
async function runTxCli(argv: string[]): Promise<TxRawRun> {
  ensureSignalHandlerRegistered();

  const txBinary = resolveTxBinary();

  const CommandConstructor = (globalThis as any).Deno?.Command;
  if (!CommandConstructor) {
    throw new Error(
      "Deno.Command is not available in the current runtime environment",
    );
  }

  // daedalus-tx is a one-shot CLI: no stdin pipe needed; stdout/stderr collected until exit.
  let childProcess: any;
  try {
    childProcess = new CommandConstructor(txBinary, {
      args: argv,
      stdin: "null",
      stdout: "piped",
      stderr: "piped",
    }).spawn();
  } catch (err: unknown) {
    const msg = err instanceof Error ? err.message : String(err);
    return {
      stdout: "",
      stderr: `Failed to spawn daedalus-tx: ${msg}`,
      returncode: 1,
      kind: "spawn_error",
      error: msg,
    };
  }

  activeProcesses.add(childProcess);

  const timeoutMs = resolveWatchdogTimeoutMs();
  let timeoutId: any;
  const outputPromise = childProcess.output();

  try {
    const raced = await Promise.race([
      outputPromise.then((out: any) => ({ timedOut: false, out })),
      new Promise<{ timedOut: boolean; out?: any }>((resolve) => {
        timeoutId = setTimeout(() => {
          try {
            childProcess.kill("SIGKILL");
          } catch {
            // Ignore if already terminated
          }
          resolve({ timedOut: true });
        }, timeoutMs);
      }),
    ]);

    if (raced.timedOut) {
      return {
        stdout: "",
        stderr: `Timeout: command execution exceeded ${timeoutMs / 1000}s`,
        returncode: 124,
        kind: "timeout",
        error: "copilot exec timeout",
      };
    }

    const out = raced.out;
    const decoder = new TextDecoder();
    return {
      stdout: decoder.decode(out.stdout ?? new Uint8Array()),
      stderr: decoder.decode(out.stderr ?? new Uint8Array()),
      // Abnormal exits such as signal termination report code as null: conservatively normalize to non-zero (1), never report success falsely.
      returncode: typeof out.code === "number" ? out.code : 1,
      kind: "",
      error: null,
    };
  } finally {
    if (timeoutId) {
      clearTimeout(timeoutId);
    }
    activeProcesses.delete(childProcess);
    // After a watchdog hit the process is SIGKILLed and output() settles when
    // stdio closes; await reaping here so no dangling child process or async op
    // remains (Deno test resource hygiene).
    try {
      await outputPromise;
    } catch {
      // Reaping failure need not be reported: the result is already decided
    }
  }
}

/** Extract the single contract-mandated JSON document from stdout (compact single line + newline). */
function parseTxStdout(
  stdout: string,
): { doc: unknown } | { parseError: string } {
  const lines = stdout.split("\n").map((l) => l.trim()).filter((l) =>
    l.length > 0
  );
  if (lines.length === 0) {
    return { parseError: "daedalus-tx stdout 为空(契约要求恰一份 JSON 文档)" };
  }
  try {
    return { doc: JSON.parse(lines[0]) };
  } catch {
    return {
      parseError: `daedalus-tx stdout 解析失败: ${lines[0].slice(0, 200)}`,
    };
  }
}

function makeTxFailure(
  kind: TxErrorKind,
  raw: TxRawRun,
  error: string,
): TxFailure {
  return {
    ok: false,
    kind,
    returncode: raw.returncode,
    error,
    stderr: raw.stderr,
  };
}

/**
 * Normalize one raw CLI run into a success document or structured failure:
 * timeout/spawn_error pass straight through; on non-zero exit, prefer the
 * document's {"error":...} text and assign kind by sentinel regex / exit code
 * (not found / usage / runtime); zero exit with non-JSON stdout -> tx_parse_error.
 */
function interpretTxRun(
  raw: TxRawRun,
): { failure: TxFailure } | { doc: unknown } {
  if (raw.kind === "timeout") {
    return {
      failure: makeTxFailure("tx_timeout", raw, "copilot exec timeout"),
    };
  }
  if (raw.kind === "spawn_error") {
    return {
      failure: makeTxFailure(
        "tx_spawn_error",
        raw,
        raw.error ?? raw.stderr ?? "spawn failed",
      ),
    };
  }

  const parsed = parseTxStdout(raw.stdout);
  const doc = "parseError" in parsed
    ? null
    : (parsed.doc as Record<string, unknown> | null);

  if (raw.returncode !== 0) {
    // On non-zero exit classify by exit code first (CLI failure contract: errors
    // also emit {"error":...}); fall back to stderr text when stdout has no error
    // document -- process failure is the fact, parse failure is only a symptom.
    const errText = typeof doc?.error === "string" && doc.error.length > 0
      ? doc.error
      : ("parseError" in parsed
        ? (raw.stderr.trim() || parsed.parseError)
        : (raw.stderr.trim() ||
          `daedalus-tx exited with code ${raw.returncode}`));
    let kind: TxErrorKind = "tx_runtime_error";
    if (TX_NOT_FOUND_RE.test(errText)) {
      kind = "tx_not_found";
    } else if (raw.returncode === 2) {
      kind = "tx_usage_error";
    }
    return { failure: makeTxFailure(kind, raw, errText) };
  }

  if ("parseError" in parsed) {
    return { failure: makeTxFailure("tx_parse_error", raw, parsed.parseError) };
  }

  // Contract: an error document always accompanies a non-zero exit. Zero exit
  // with an error key is an anomalous shape; conservatively classify it as a
  // runtime error so callers never mistake it for success.
  if (typeof doc?.error === "string" && doc.error.length > 0) {
    return { failure: makeTxFailure("tx_runtime_error", raw, doc.error) };
  }
  return { doc: parsed.doc };
}

/** Structural validation (fail-closed): accepts only the five-key internal/tx.Transaction shape. */
function asJournal(doc: unknown): TxJournal | null {
  if (typeof doc !== "object" || doc === null) {
    return null;
  }
  const o = doc as Record<string, unknown>;
  if (typeof o.id !== "string") return null;
  if (typeof o.status !== "string" || !TX_STATUS_SET.has(o.status)) return null;
  if (o.steps !== undefined && !Array.isArray(o.steps)) return null;
  if (typeof o.rollback_plan !== "object" || o.rollback_plan === null) {
    return null;
  }
  return doc as TxJournal;
}

/**
 * `daedalus-tx propose <tx-id> <adapter> <args-json>` -- append one adapter
 * step (snapshot only, no side effects). Returns the new last step and its
 * BeforeState/AfterState views; failures return a structured TxFailure (no throw).
 */
export async function execTxPropose(
  txId: string,
  adapter: string,
  args: unknown,
): Promise<TxProposeOutcome> {
  const raw = await runTxCli([
    "propose",
    txId,
    adapter,
    JSON.stringify(args ?? {}),
  ]);
  const run = interpretTxRun(raw);
  if ("failure" in run) return run.failure;

  const journal = asJournal(run.doc);
  if (!journal) {
    return makeTxFailure(
      "tx_parse_error",
      raw,
      "propose 输出不是可识别的事务日志文档(id/status/rollback_plan)",
    );
  }
  const steps = journal.steps ?? [];
  const step = steps[steps.length - 1];
  if (!step) {
    return makeTxFailure(
      "tx_parse_error",
      raw,
      "propose 输出缺少新追加步骤(steps 为空)",
    );
  }
  return {
    ok: true,
    journal,
    step,
    beforeState: step.before_state,
    afterState: step.after_state,
  };
}

/**
 * `daedalus-tx status <tx-id>` -- read the full journal and render a before ->
 * after step diff view (display only, no side effects); failures return a
 * structured TxFailure (no throw).
 */
export async function execTxPreview(txId: string): Promise<TxPreviewOutcome> {
  const raw = await runTxCli(["status", txId]);
  const run = interpretTxRun(raw);
  if ("failure" in run) return run.failure;

  const journal = asJournal(run.doc);
  if (!journal) {
    return makeTxFailure(
      "tx_parse_error",
      raw,
      "status 输出不是可识别的事务日志文档(id/status/rollback_plan)",
    );
  }
  const diff: TxPreviewDiffEntry[] = (journal.steps ?? []).map((s) => ({
    index: s.index,
    adapter: s.adapter,
    args: s.args,
    beforeState: s.before_state,
    afterState: s.after_state,
  }));
  return { ok: true, journal, diff };
}

/**
 * `daedalus-tx apply <tx-id>` -- execute all steps in order (real side effects)
 * and return the per-step op_result set; if any step fails the CLI exits with
 * {"error":...} + exit 1, normalized here to a structured TxFailure
 * (tx_runtime_error etc.), never throwing.
 */
export async function execTxApply(txId: string): Promise<TxApplyOutcome> {
  const raw = await runTxCli(["apply", txId]);
  const run = interpretTxRun(raw);
  if ("failure" in run) return run.failure;

  const journal = asJournal(run.doc);
  if (!journal) {
    return makeTxFailure(
      "tx_parse_error",
      raw,
      "apply 输出不是可识别的事务日志文档(id/status/rollback_plan)",
    );
  }
  const opResults: TxOpResult[] = (journal.steps ?? []).map((s) => s.op_result);
  return { ok: true, journal, opResults };
}
