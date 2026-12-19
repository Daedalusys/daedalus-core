/**
 * Daedalus OS Copilot hash-chained audit logger: invokes the Go audit CLI
 * (daedalus-audit) via Deno.Command so the SHA-256 hash chain and file-lock
 * contract hold byte-for-byte with the Python reference; falls back to
 * $HOME/.local/share/daedalus when /var/log/daedalus is not writable.
 * Never write the audit file directly with Deno filesystem APIs.
 */

export const ALLOWED_AUDIT_TOOLS = new Set([
  "copilot_translate",
  "copilot_reject",
  "copilot_confirm",
  "copilot_edit",
  "copilot_cancel",
  "copilot_error",
  // Tx-channel audit event family (emitted by main.ts runTxTurn):
  // copilot_tx_propose = open tx and snapshot proposed steps;
  // copilot_tx_apply = actually apply after user approval;
  // copilot_tx_reject = user declines at y/n (log stays proposed, zero side effects).
  "copilot_tx_propose",
  "copilot_tx_apply",
  "copilot_tx_reject",
]);

export type AuditTool =
  | "copilot_translate"
  | "copilot_reject"
  | "copilot_confirm"
  | "copilot_edit"
  | "copilot_cancel"
  | "copilot_error"
  | "copilot_tx_propose"
  | "copilot_tx_apply"
  | "copilot_tx_reject";

export type AuditOutcome = "success" | "denied" | "error";

function pathExists(target: string): boolean {
  try {
    if (typeof (Deno as any).statSync === "function") {
      (Deno as any).statSync(target);
      return true;
    } else if (typeof (Deno as any).stat === "function") {
      (Deno as any).stat(target);
      return true;
    }
  } catch {
    // missing or inaccessible
  }
  return false;
}

/**
 * Audit CLI (daedalus-audit) path resolution: DAEDALUS_AUDIT_BIN -> production
 * default /usr/local/bin/daedalus-audit -> repo build artifact; fall back to
 * the production path when every probe fails.
 */
export function getAuditBinary(): string {
  const envBinary = Deno.env.get("DAEDALUS_AUDIT_BIN");
  if (envBinary) {
    return envBinary;
  }
  const productionPath = "/usr/local/bin/daedalus-audit";
  if (pathExists(productionPath)) {
    return productionPath;
  }
  const devCandidates = [
    "daedalus-core/bin/daedalus-audit",
    "../daedalus-core/bin/daedalus-audit",
  ];
  for (const rel of devCandidates) {
    if (pathExists(rel)) {
      return rel;
    }
  }
  let cwd = Deno.cwd();
  for (let i = 0; i < 10; i++) {
    const tryPath = `${cwd}/daedalus-core/bin/daedalus-audit`;
    if (pathExists(tryPath)) {
      return tryPath;
    }
    const parent = cwd.replace(/\/[^/]+\/?$/, "");
    if (parent === cwd) break;
    cwd = parent;
  }
  return productionPath;
}

/**
 * Audit log path resolution: DAEDALUS_AUDIT_LOG_PATH ->
 * /var/log/daedalus/audit.jsonl -> $HOME/.local/share/daedalus/audit.jsonl;
 * returns an empty string when neither directory is writable.
 *
 * The decision rule is "can the current user actually write here": probe by
 * creating and removing a file. Checking only directory existence or mode
 * bits is fooled by root and ACLs (a non-root user can stat /var/log/daedalus
 * and traverse it without write permission), which would let writes fail
 * silently and lose hash-chain audit records.
 */
export interface ResolveAuditPathOptions {
  primaryDir?: string;
  home?: string;
}

/** Probe with a real file create+remove; failure means unwritable (leftover probe files do not affect the verdict). */
function directoryWritable(dir: string): boolean {
  const pid = (globalThis as any).Deno?.pid ?? 0;
  const probe = `${dir}/.daedalus-audit-write-probe-${pid}-${
    Math.random().toString(36).slice(2)
  }`;
  try {
    Deno.writeTextFileSync(probe, "");
  } catch {
    return false;
  } finally {
    try {
      Deno.removeSync(probe);
    } catch {
      // If the write failed the file may never exist; cleanup failure does not change the writability verdict
    }
  }
  return true;
}

/** mkdir -p; an existing directory counts as success; creation failure is left to the writability probe. */
function ensureDirectory(dir: string): boolean {
  try {
    Deno.mkdirSync(dir, { recursive: true });
    return true;
  } catch {
    return false;
  }
}

export function resolveAuditPath(opts: ResolveAuditPathOptions = {}): string {
  const envPath = Deno.env.get("DAEDALUS_AUDIT_LOG_PATH");
  if (envPath) {
    // Explicit override is returned verbatim: do not probe or rewrite the caller's intent (a failing path still reaches the CLI and reports its error).
    return envPath;
  }

  const primaryDir = opts.primaryDir ?? "/var/log/daedalus";
  const home = (opts.home ?? Deno.env.get("HOME") ?? "/root").replace(/\/+$/, "");
  const fallbackDir = `${home}/.local/share/daedalus`;

  if (directoryWritable(primaryDir)) {
    return `${primaryDir}/audit.jsonl`;
  }
  if (ensureDirectory(fallbackDir) && directoryWritable(fallbackDir)) {
    return `${fallbackDir}/audit.jsonl`;
  }
  // Empty string = explicit "audit unavailable" signal; never return a path whose write is bound to fail.
  return "";
}

/**
 * Record one audit entry through the daedalus-audit CLI; catches every
 * subprocess failure and exception, logs to console.error and returns false,
 * and never throws (tool must be in ALLOWED_AUDIT_TOOLS).
 */
export async function recordAudit(
  tool: string,
  args: Record<string, unknown> | unknown[],
  outcome: AuditOutcome,
  logPath?: string,
): Promise<boolean> {
  try {
    if (!ALLOWED_AUDIT_TOOLS.has(tool)) {
      console.error(`Invalid audit tool name '${tool}'. Must be one of: ${Array.from(ALLOWED_AUDIT_TOOLS).join(", ")}`);
      return false;
    }

    const binary = getAuditBinary();
    const resolvedLogPath = logPath ?? resolveAuditPath();
    const argsJson = JSON.stringify(args ?? {});

    const cmdArgs = [
      "--identity",
      "daedalus-copilot",
      "--tool",
      tool,
      "--args",
      argsJson,
      "--outcome",
      outcome,
      "--log-path",
      resolvedLogPath,
    ];

    const command = new Deno.Command(binary, {
      args: cmdArgs,
      stdout: "piped",
      stderr: "piped",
    });

    const output = await command.output();
    if (output.code === 0) {
      return true;
    }

    const stderrText = new TextDecoder().decode(output.stderr);
    console.error(`Audit logging process failed (code ${output.code}): ${stderrText}`);
    return false;
  } catch (err: unknown) {
    const msg = err instanceof Error ? err.message : String(err);
    console.error(`Audit logging invocation exception: ${msg}`);
    return false;
  }
}
