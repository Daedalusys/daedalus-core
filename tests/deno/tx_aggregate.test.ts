// Cross-module integration aggregate layer: verifies the full copilot tx
// channel flow: state read (real file) -> translate (injected capture) ->
// classify -> exec tx (mock chain). This is the outermost aggregate assertion:
// per-module behavior is pinned by main/exec/policy/audit/i18n tests; here we
// only verify cross-module wiring plus i18n/audit anti-regression invariants.
//
// Inherited patterns (setup/teardown not rewritten):
// - inject txBeginFn/txProposeFn/txPreviewFn/txApplyFn and record call order;
// - pin the DAEDALUS_STATE_PATH baseline and override/restore via withStateEnv;
// - aggregate difference: state reads use a real file and real parsing
//   (Deno.makeTempDir + real state.jsonl, readStateFn not injected); the tx
//   chain uses mock injection (never spawns a real binary).
import { expect } from "jsr:@std/expect@1";
import { runCopilot } from "../../plugin/copilot/main.ts";
import { ALLOWED_AUDIT_TOOLS, type AuditTool } from "../../plugin/copilot/audit.ts";
import { initI18n, t } from "../../plugin/copilot/i18n.ts";
import type { TxApplyOutcome, TxJournal, TxPreviewOutcome, TxProposeOutcome, TxStep } from "../../plugin/copilot/exec.ts";

// Locale baseline lock (same discipline as main.test.ts): assertions hardcode en_US copy.
if ((globalThis as any).Deno?.env?.set) {
  Deno.env.set("LC_ALL", "en_US.UTF-8");
} else {
  process.env.LC_ALL = "en_US.UTF-8";
}

// State baseline lock (same method): pin DAEDALUS_STATE_PATH to a nonexistent
// path by default so the developer's real ~/.local/share state memory never
// leaks into assertions; aggregate cases override it individually.
const BASELINE_STATE = "/tmp/daedalus-tx-aggregate-baseline-missing.jsonl";
if ((globalThis as any).Deno?.env?.set) {
  Deno.env.set("DAEDALUS_STATE_PATH", BASELINE_STATE);
}

let stdoutChunks: string[] = [];
let stderrChunks: string[] = [];
let auditLogs: Array<{ tool: string; args: any; outcome: string }> = [];

const mockStdout = { write: (text: string) => { stdoutChunks.push(text); } };
const mockStderr = { write: (text: string) => { stderrChunks.push(text); } };
const mockRecordAudit = async (tool: string, args: any, outcome: string) => {
  auditLogs.push({ tool, args, outcome });
  return true;
};

function setup() {
  stdoutChunks = [];
  stderrChunks = [];
  auditLogs = [];
}

const TX_ID = "f0e1d2c3b4a59687";

function txJournalFixture(status: string, steps: TxStep[]): TxJournal {
  return {
    id: TX_ID,
    created_at: "2026-09-07T00:00:00Z",
    status: status as TxJournal["status"],
    steps,
    rollback_plan: { steps: [] },
  };
}

const TX_STEP: TxStep = {
  index: 1,
  adapter: "service.set",
  args: { name: "sshd.service", desired_state: "stopped" },
  before_state: { ActiveState: "active" },
  after_state: { ActiveState: "inactive" },
  op_result: { returncode: 0 },
};

function makeTxMocks() {
  const calls: string[] = [];
  return {
    calls,
    txBeginFn: async () => {
      calls.push("begin");
      return { ok: true, txId: TX_ID } as const;
    },
    txProposeFn: async (_txId: string, _adapter: string, _args: unknown): Promise<TxProposeOutcome> => {
      calls.push("propose");
      return {
        ok: true,
        journal: txJournalFixture("proposed", [TX_STEP]),
        step: TX_STEP,
        beforeState: TX_STEP.before_state,
        afterState: TX_STEP.after_state,
      };
    },
    txPreviewFn: async (_txId: string): Promise<TxPreviewOutcome> => {
      calls.push("preview");
      return {
        ok: true,
        journal: txJournalFixture("proposed", [TX_STEP]),
        diff: [{
          index: 1,
          adapter: "service.set",
          args: TX_STEP.args,
          beforeState: TX_STEP.before_state,
          afterState: TX_STEP.after_state,
        }],
      };
    },
    txApplyFn: async (_txId: string): Promise<TxApplyOutcome> => {
      calls.push("apply");
      return { ok: true, journal: txJournalFixture("applied", [TX_STEP]), opResults: [{ returncode: 0 }] };
    },
  };
}

function txTranslate(command: string, args: string[], capture?: (systemContext?: string) => void) {
  return async (_q: string, _o?: unknown, systemContext?: string) => {
    capture?.(systemContext);
    return JSON.stringify({ command, args, explanation: "Apply desired_state to a user-scope service" });
  };
}

const txConfig = () => ({
  provider: "openai" as const,
  apiKey: "test-key",
  model: "gpt-4o-mini",
  baseUrl: "https://api.openai.com/v1",
});

async function writeRealStateFile(
  dir: string,
  entries: Array<{ name: string; active: string; sub: string; observedAt: string }>,
): Promise<string> {
  const file = `${dir}/state.jsonl`;
  const lines = entries.map((e) =>
    JSON.stringify({
      kind: "service",
      name: e.name,
      observed_at: e.observedAt,
      payload: {
        kind: "service",
        name: e.name,
        desired_state: "",
        properties: { ActiveState: e.active, SubState: e.sub },
      },
    })
  );
  await Deno.writeTextFile(file, lines.join("\n") + "\n");
  return file;
}

async function withStateEnv(path: string, fn: () => Promise<void>): Promise<void> {
  const prev = Deno.env.get("DAEDALUS_STATE_PATH");
  Deno.env.set("DAEDALUS_STATE_PATH", path);
  try {
    await fn();
  } finally {
    if (prev === undefined) Deno.env.delete("DAEDALUS_STATE_PATH");
    else Deno.env.set("DAEDALUS_STATE_PATH", prev);
  }
}

// ═══════════════════════════════════════════════════════════════════════
// Aggregate assertions 1-5: state injection x tx proposal wiring (real state file read -> tx channel routing)
// ═══════════════════════════════════════════════════════════════════════

Deno.test("Aggregate T29 - real state file feeds KNOWN STATE into translate; L0 tx.propose runs begin->propose->preview->y->apply", async () => {
  await initI18n();
  const dir = await Deno.makeTempDir({ prefix: "t29-state-tx-l0-" });
  const stateFile = await writeRealStateFile(dir, [
    { name: "sshd.service", active: "active", sub: "running", observedAt: "2026-09-07T02:00:00Z" },
  ]);

  await withStateEnv(stateFile, async () => {
    setup();
    const tx = makeTxMocks();
    let capturedSystemContext: string | undefined;

    const code = await runCopilot({
      query: "stop the sshd service",
      isTerminal: true,
      stdout: mockStdout,
      stderr: mockStderr,
      stdinReader: async () => "y",
      translateFn: txTranslate("tx.propose", ["sshd.service", "stopped"], (ctx) => {
        capturedSystemContext = ctx;
      }),
      execFn: async () => ({ stdout: "", stderr: "", returncode: 0, error: null }),
      recordAuditFn: mockRecordAudit,
      readConfigFn: txConfig,
      txBeginFn: tx.txBeginFn,
      txProposeFn: tx.txProposeFn,
      txPreviewFn: tx.txPreviewFn,
      txApplyFn: tx.txApplyFn,
    });

    // Wiring 1: real file -> readStateSummary parse -> systemContext contains the observation
    expect(capturedSystemContext).toBeDefined();
    expect(capturedSystemContext!.toLowerCase()).toContain("known state");
    expect(capturedSystemContext).toContain("sshd.service: ActiveState=active, SubState=running (observed 2026-09-07T02:00:00Z)");
    // Wiring 2: detectTxIntent hits -> strict tx channel call order
    expect(code).toBe(0);
    expect(tx.calls).toEqual(["begin", "propose", "preview", "apply"]);
    const allStdout = stdoutChunks.join("");
    expect(allStdout).toContain(`Planned changes (transaction ${TX_ID}`);
    expect(allStdout).toContain(`Transaction ${TX_ID} applied`);
    // Wiring 3: audit chain translate(tx_propose) -> tx_propose -> tx_apply(auto:false)
    const translateLog = auditLogs.find((l) => l.tool === "copilot_translate");
    expect(translateLog?.args.tx_kind).toBe("tx_propose");
    expect(translateLog?.args.risk_level).toBe("safe");
    const proposeLog = auditLogs.find((l) => l.tool === "copilot_tx_propose");
    expect(proposeLog?.outcome).toBe("success");
    expect(proposeLog?.args.target).toBe("sshd.service");
    expect(proposeLog?.args.desired_state).toBe("stopped");
    const applyLog = auditLogs.find((l) => l.tool === "copilot_tx_apply");
    expect(applyLog?.args.auto).toBe(false);
    // The shell channel must never participate
    expect(auditLogs.some((l) => l.tool === "copilot_confirm")).toBe(false);
    expect(stderrChunks.join("")).toBe("");
  });

  await Deno.remove(dir, { recursive: true });
});

Deno.test("Aggregate T29 - real state + L1 tx.apply restarted is display-only: no begin, no propose, no apply", async () => {
  await initI18n();
  const dir = await Deno.makeTempDir({ prefix: "t29-state-tx-l1-" });
  const stateFile = await writeRealStateFile(dir, [
    { name: "sshd.service", active: "active", sub: "running", observedAt: "2026-09-07T03:00:00Z" },
  ]);

  await withStateEnv(stateFile, async () => {
    setup();
    const tx = makeTxMocks();
    let readLineCalls = 0;
    let capturedSystemContext: string | undefined;

    const code = await runCopilot({
      query: "restart sshd",
      isTerminal: true,
      stdout: mockStdout,
      stderr: mockStderr,
      stdinReader: async () => {
        readLineCalls++;
        return "y";
      },
      translateFn: txTranslate("tx.apply", ["sshd.service", "restarted"], (ctx) => {
        capturedSystemContext = ctx;
      }),
      execFn: async () => ({ stdout: "", stderr: "", returncode: 0, error: null }),
      recordAuditFn: mockRecordAudit,
      readConfigFn: txConfig,
      txBeginFn: tx.txBeginFn,
      txProposeFn: tx.txProposeFn,
      txPreviewFn: tx.txPreviewFn,
      txApplyFn: tx.txApplyFn,
    });

    // State injection still works, but caution tx never enters the execution channel (not even begin)
    expect(capturedSystemContext).toContain("sshd.service: ActiveState=active");
    expect(code).toBe(0);
    expect(readLineCalls).toBe(0);
    expect(tx.calls).toEqual([]);
    const allStdout = stdoutChunks.join("");
    expect(allStdout).toContain("⚠");
    expect(allStdout).toContain("→ tx.apply sshd.service restarted");
    expect(allStdout).toContain("Please run this command in your terminal");
    const rejectLog = auditLogs.find((l) => l.tool === "copilot_reject");
    expect(rejectLog?.args.risk).toBe("caution");
    expect(rejectLog?.args.tx_kind).toBe("tx_apply");
    expect(rejectLog?.args.desired_state).toBe("restarted");
    expect(auditLogs.some((l) => l.tool.startsWith("copilot_tx_"))).toBe(false);
  });

  await Deno.remove(dir, { recursive: true });
});

Deno.test("Aggregate T29 - state read I/O failure degrades gracefully: empty context, translation proceeds, L0 tx chain completes", async () => {
  await initI18n();
  const dir = await Deno.makeTempDir({ prefix: "t29-state-io-err-" });

  // Point DAEDALUS_STATE_PATH at a directory -> a real non-NotFound I/O error
  // (chmod 000 is always bypassed under root; reading a directory is
  // euid-independent and more reliable).
  await withStateEnv(dir, async () => {
    setup();
    const tx = makeTxMocks();
    let capturedSystemContext: string | undefined = "sentinel-not-called";

    const code = await runCopilot({
      query: "stop sshd",
      isTerminal: true,
      stdout: mockStdout,
      stderr: mockStderr,
      stdinReader: async () => "y",
      translateFn: txTranslate("tx.propose", ["sshd.service", "stopped"], (ctx) => {
        capturedSystemContext = ctx;
      }),
      execFn: async () => ({ stdout: "", stderr: "", returncode: 0, error: null }),
      recordAuditFn: mockRecordAudit,
      readConfigFn: txConfig,
      txBeginFn: tx.txBeginFn,
      txProposeFn: tx.txProposeFn,
      txPreviewFn: tx.txPreviewFn,
      txApplyFn: tx.txApplyFn,
    });

    // Three degradation pins: (1) translation proceeds with empty systemContext
    // (not injected -> undefined); (2) the error path writes through
    // state.summary.error to stderr (visible to developers); (3) the L0 tx happy
    // path is unaffected by the state read failure and completes all steps.
    expect(code).toBe(0);
    expect(capturedSystemContext).toBeUndefined();
    expect(stderrChunks.join("")).toContain(`copilot: state read permission denied: ${dir}`);
    expect(tx.calls).toEqual(["begin", "propose", "preview", "apply"]);
    expect(stdoutChunks.join("")).toContain(`Transaction ${TX_ID} applied`);
    // State reads produce zero audit events (derived cache != evidence)
    expect(auditLogs.some((l) => l.tool.includes("state"))).toBe(false);
  });

  await Deno.remove(dir, { recursive: true });
});

Deno.test("Aggregate T29 - non-TTY auto-authorized L0 tx with real state read records copilot_tx_apply auto=true", async () => {
  await initI18n();
  const dir = await Deno.makeTempDir({ prefix: "t29-state-tx-auto-" });
  const stateFile = await writeRealStateFile(dir, [
    { name: "nginx.service", active: "inactive", sub: "dead", observedAt: "2026-09-07T04:00:00Z" },
  ]);

  await withStateEnv(stateFile, async () => {
    setup();
    const tx = makeTxMocks();
    let capturedSystemContext: string | undefined;

    const code = await runCopilot({
      query: "start nginx",
      isTerminal: false,
      yes: true,
      stdout: mockStdout,
      stderr: mockStderr,
      translateFn: txTranslate("tx.apply", ["nginx.service", "started"], (ctx) => {
        capturedSystemContext = ctx;
      }),
      execFn: async () => ({ stdout: "", stderr: "", returncode: 0, error: null }),
      recordAuditFn: mockRecordAudit,
      readConfigFn: txConfig,
      txBeginFn: tx.txBeginFn,
      txProposeFn: tx.txProposeFn,
      txPreviewFn: tx.txPreviewFn,
      txApplyFn: tx.txApplyFn,
    });

    expect(code).toBe(0);
    expect(capturedSystemContext).toContain("nginx.service: ActiveState=inactive");
    expect(tx.calls).toEqual(["begin", "propose", "preview", "apply"]);
    const applyLog = auditLogs.find((l) => l.tool === "copilot_tx_apply");
    expect(applyLog?.args.auto).toBe(true); // Non-TTY = system auto-authorization
    expect(auditLogs.some((l) => l.tool === "copilot_tx_reject")).toBe(false);
  });

  await Deno.remove(dir, { recursive: true });
});

Deno.test("Aggregate T29 - user 'n' after real state read drops L0 tx: begin/propose/preview happened, apply never, copilot_tx_reject on chain", async () => {
  await initI18n();
  const dir = await Deno.makeTempDir({ prefix: "t29-state-tx-n-" });
  const stateFile = await writeRealStateFile(dir, [
    { name: "sshd.service", active: "active", sub: "running", observedAt: "2026-09-07T05:00:00Z" },
  ]);

  await withStateEnv(stateFile, async () => {
    setup();
    const tx = makeTxMocks();

    const code = await runCopilot({
      query: "stop sshd please",
      isTerminal: true,
      stdout: mockStdout,
      stderr: mockStderr,
      stdinReader: async () => "n",
      translateFn: txTranslate("tx.propose", ["sshd.service", "stopped"]),
      execFn: async () => ({ stdout: "", stderr: "", returncode: 0, error: null }),
      recordAuditFn: mockRecordAudit,
      readConfigFn: txConfig,
      txBeginFn: tx.txBeginFn,
      txProposeFn: tx.txProposeFn,
      txPreviewFn: tx.txPreviewFn,
      txApplyFn: tx.txApplyFn,
    });

    expect(code).toBe(0);
    expect(tx.calls).toEqual(["begin", "propose", "preview"]); // apply never runs
    const rejectLog = auditLogs.find((l) => l.tool === "copilot_tx_reject");
    expect(rejectLog?.outcome).toBe("denied");
    expect(rejectLog?.args.reason).toBe("user denied tx");
    expect(rejectLog?.args.tx_id).toBe(TX_ID);
    expect(stdoutChunks.join("")).toContain("Transaction dropped");
    expect(auditLogs.some((l) => l.tool === "copilot_tx_apply")).toBe(false);
  });

  await Deno.remove(dir, { recursive: true });
});

// ═══════════════════════════════════════════════════════════════════════
// Aggregate assertions 6-7: i18n completeness (pure Deno, no jq shell call)
// ═══════════════════════════════════════════════════════════════════════

async function loadLocaleDict(locale: string): Promise<Record<string, string>> {
  const url = new URL(`../../plugin/copilot/i18n/${locale}.json`, import.meta.url);
  return JSON.parse(await Deno.readTextFile(url)) as Record<string, string>;
}

Deno.test("Aggregate T29 - i18n key-set parity: en_US and zh_CN keys are strictly identical (no jq, diff-of-sets empty both ways)", async () => {
  const en = await loadLocaleDict("en_US");
  const zh = await loadLocaleDict("zh_CN");
  const enKeys = Object.keys(en).sort();
  const zhKeys = Object.keys(zh).sort();
  const onlyEn = enKeys.filter((k) => !(k in zh));
  const onlyZh = zhKeys.filter((k) => !(k in en));
  expect(onlyEn).toEqual([]);
  expect(onlyZh).toEqual([]);
  expect(enKeys.length).toBeGreaterThan(0);
  expect(enKeys.length).toBe(zhKeys.length);
  // Minimum full-set size: 79 keys (scale once tx + state channels were added)
  expect(enKeys.length).toBeGreaterThanOrEqual(79);
});

Deno.test("Aggregate T29 - every t(\"literal\") in main.ts has a translation in both locales (zero raw-key fallback)", async () => {
  const mainSrc = await Deno.readTextFile(
    new URL("../../plugin/copilot/main.ts", import.meta.url),
  );
  // (?<![\w$]) excludes suffix-t false positives such as get( / split(; only literal first-arg keys are taken
  const re = /(?<![\w$])t\(\s*"([^"]+)"/g;
  const keys = [...new Set([...mainSrc.matchAll(re)].map((m) => m[1]))];
  expect(keys.length).toBeGreaterThanOrEqual(50);

  const en = await loadLocaleDict("en_US");
  const zh = await loadLocaleDict("zh_CN");
  const missingEn = keys.filter((k) => !(k in en));
  const missingZh = keys.filter((k) => !(k in zh));
  expect(missingEn).toEqual([]);
  expect(missingZh).toEqual([]);

  // Zero runtime fallback: LC_ALL is pinned to en_US, so t(key) never returns the raw key
  await initI18n();
  const rawFallback = keys.filter((k) => t(k) === k);
  expect(rawFallback).toEqual([]);
});

// ═══════════════════════════════════════════════════════════════════════
// Aggregate assertions 8-9: audit event allowlist completeness (anti-regression)
// ═══════════════════════════════════════════════════════════════════════

Deno.test("Aggregate T29 - ALLOWED_AUDIT_TOOLS contains the tx event trio and the legacy six (regression guard)", async () => {
  const required = [
    "copilot_translate",
    "copilot_reject",
    "copilot_confirm",
    "copilot_edit",
    "copilot_cancel",
    "copilot_error",
    "copilot_tx_propose",
    "copilot_tx_apply",
    "copilot_tx_reject",
  ];
  for (const tool of required) {
    expect(ALLOWED_AUDIT_TOOLS.has(tool)).toBe(true);
  }
  // The tx trio is the anti-regression core: pin it again explicitly
  expect(ALLOWED_AUDIT_TOOLS.has("copilot_tx_propose")).toBe(true);
  expect(ALLOWED_AUDIT_TOOLS.has("copilot_tx_apply")).toBe(true);
  expect(ALLOWED_AUDIT_TOOLS.has("copilot_tx_reject")).toBe(true);
});

Deno.test("Aggregate T29 - AuditTool union stays in sync with ALLOWED_AUDIT_TOOLS (type-level exhaustive + set equality)", async () => {
  // Type-level closure: Record<AuditTool,true> requires every member key -- adding
  // a union member without updating this table fails compilation (deno check/test
  // type gate); removing a member makes the extra literal key error.
  const unionExhaustive: Record<AuditTool, true> = {
    copilot_translate: true,
    copilot_reject: true,
    copilot_confirm: true,
    copilot_edit: true,
    copilot_cancel: true,
    copilot_error: true,
    copilot_tx_propose: true,
    copilot_tx_apply: true,
    copilot_tx_reject: true,
  };
  const unionMembers = Object.keys(unionExhaustive);
  // Bidirectional set equality: allowlist subset union and union subset allowlist (any drift turns red)
  for (const m of unionMembers) {
    expect(ALLOWED_AUDIT_TOOLS.has(m as string)).toBe(true);
  }
  expect([...ALLOWED_AUDIT_TOOLS].sort()).toEqual([...unionMembers].sort());
});
