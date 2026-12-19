import { expect } from "jsr:@std/expect@1";
import { defaultReadStdinAll, defaultTxBegin, runCopilot, parseArgs, readStateSummary, formatStateSummary, VERSION } from "../../plugin/copilot/main.ts";
import type { StateSummary, StateSummaryEntry } from "../../plugin/copilot/main.ts";
import type { TxApplyOutcome, TxJournal, TxPreviewOutcome, TxProposeOutcome, TxStep } from "../../plugin/copilot/exec.ts";
import { initI18n } from "../../plugin/copilot/i18n.ts";
// Contract-test-only read-only import of policy.ts classifyTxProposal (no prod changes for tests).
import { classifyTxProposal } from "../../plugin/copilot/policy.ts";

// Locale is locked to en_US: assertions hardcode en_US copy, and on a zh_CN dev
// machine initI18n() inside runCopilot would load Chinese copy. Module-top
// placement runs after imports and before any runCopilot call.
if ((globalThis as any).Deno?.env?.set) {
  Deno.env.set("LC_ALL", "en_US.UTF-8");
} else {
  process.env.LC_ALL = "en_US.UTF-8";
}

// State memory baseline lock: pin DAEDALUS_STATE_PATH to a nonexistent temp
// path so default reads are silent NotFound (env is exclusive, mirroring
// internal/dirs.File) and the developer's real ~/.local/share state never
// leaks. Dedicated readStateSummary tests override this env.
if ((globalThis as any).Deno?.env?.set) {
  Deno.env.set("DAEDALUS_STATE_PATH", "/tmp/daedalus-main-test-baseline-missing.jsonl");
}

let stdoutChunks: string[] = [];
let stderrChunks: string[] = [];
let auditLogs: Array<{ tool: string; args: any; outcome: string }> = [];

const mockStdout = {
  write: (text: string) => {
    stdoutChunks.push(text);
  },
};

const mockStderr = {
  write: (text: string) => {
    stderrChunks.push(text);
  },
};

const mockRecordAudit = async (tool: string, args: any, outcome: string) => {
  auditLogs.push({ tool, args, outcome });
  return true;
};

function setup() {
  stdoutChunks = [];
  stderrChunks = [];
  auditLogs = [];
}

Deno.test("Copilot Main - parseArgs parses short and long flags correctly", () => {
  const parsed1 = parseArgs(["-y", "--provider", "anthropic", "--model", "claude-3-5", "--base-url", "https://api.anthropic.com", "check", "disk"]);
  expect(parsed1.yes).toBe(true);
  expect(parsed1.provider).toBe("anthropic");
  expect(parsed1.model).toBe("claude-3-5");
  expect(parsed1.baseUrl).toBe("https://api.anthropic.com");
  expect(parsed1.query).toBe("check disk");
  expect(parsed1.help).toBe(false);
  expect(parsed1.version).toBe(false);

  const parsed2 = parseArgs(["--yes", "-p", "openai", "-m", "gpt-4o", "--base-url=https://custom/v1", "show", "uptime"]);
  expect(parsed2.yes).toBe(true);
  expect(parsed2.provider).toBe("openai");
  expect(parsed2.model).toBe("gpt-4o");
  expect(parsed2.baseUrl).toBe("https://custom/v1");
  expect(parsed2.query).toBe("show uptime");

  const parsed3 = parseArgs(["-h"]);
  expect(parsed3.help).toBe(true);

  // New semantics: -V / --version is the version flag, unrelated to verbose;
  // parseArgs defaults verbose=true and -v is a toggle.
  const parsed4 = parseArgs(["-V"]);
  expect(parsed4.version).toBe(true);
  expect(parsed4.verbose).toBe(true);

  const parsed5 = parseArgs(["-v", "-i", "--dry-run", "list", "files"]);
  // After the pivot: -v is a toggle, verbose defaults true, explicit -v flips to false
  expect(parsed5.verbose).toBe(false);
  expect(parsed5.interactive).toBe(true);
  expect(parsed5.dryRun).toBe(true);
  expect(parsed5.version).toBe(false);
  expect(parsed5.query).toBe("list files");

  // --yes is kept as a backward-compatible alias; verbose defaults on (no -v passed)
  const parsed6 = parseArgs(["--yes"]);
  expect(parsed6.yes).toBe(true);
  expect(parsed6.interactive).toBe(false);
  expect(parsed6.verbose).toBe(true);
  expect(parsed6.dryRun).toBe(false);

  const parsed7 = parseArgs(["--verbose", "--interactive"]);
  // --verbose and -v are both toggles: default true -> flips to false
  expect(parsed7.verbose).toBe(false);
  expect(parsed7.interactive).toBe(true);

  // Default (no verbose flag) verbose=true; two -v toggles return to true
  const parsed8 = parseArgs(["check disk"]);
  expect(parsed8.verbose).toBe(true);
  const parsed9 = parseArgs(["-v", "-v", "check disk"]);
  expect(parsed9.verbose).toBe(true);
});

Deno.test("Copilot Main - parseArgs handles double-dash -- delimiter for queries", () => {
  const parsed = parseArgs(["-y", "--", "--provider", "is", "a", "flag"]);
  expect(parsed.yes).toBe(true);
  expect(parsed.query).toBe("--provider is a flag");
});

Deno.test("Copilot Main - prints help message and returns 0 on --help", async () => {
  setup();
  const code = await runCopilot({
    args: ["--help"],
    stdout: mockStdout,
    stderr: mockStderr,
  });

  expect(code).toBe(0);
  expect(stdoutChunks.join("")).toContain("Usage:");
  expect(stdoutChunks.join("")).toContain("daedalus [options]");
  // Help text must cover the new flag set
  const helpText = stdoutChunks.join("");
  expect(helpText).toContain("-v, --verbose");
  expect(helpText).toContain("-i, --interactive");
  expect(helpText).toContain("--dry-run");
  expect(helpText).toContain("-V, --version");
});

Deno.test("Copilot Main - prints version and returns 0 on -V / --version", async () => {
  setup();
  const code = await runCopilot({
    args: ["-V"],
    stdout: mockStdout,
    stderr: mockStderr,
  });

  expect(code).toBe(0);
  expect(stdoutChunks.join("")).toContain(`daedalus-copilot ${VERSION}`);

  setup();
  const code2 = await runCopilot({
    args: ["--version"],
    stdout: mockStdout,
    stderr: mockStderr,
  });
  expect(code2).toBe(0);
  expect(stdoutChunks.join("")).toContain(`daedalus-copilot ${VERSION}`);
});

Deno.test("Copilot Main - translates query, shows proposal, confirms with 'y', and executes via execAllowlisted", async () => {
  setup();
  let executedCommand = "";
  let executedArgs: string[] = [];

  const mockTranslate = async (_query: string) => {
    return JSON.stringify({
      command: "df",
      args: ["-h"],
      explanation: "Show disk usage",
    });
  };

  const mockExec = async (cmd: string, args?: string[]) => {
    executedCommand = cmd;
    executedArgs = args ?? [];
    return {
      stdout: "Filesystem      Size  Used Avail Use% Mounted on\n/dev/sda1        50G   20G   30G  40% /\n",
      stderr: "",
      returncode: 0,
      error: null,
    };
  };

  const inputs = ["y"];
  const mockStdinReader = async (_prompt?: string) => inputs.shift() ?? null;

  const code = await runCopilot({
    query: "check disk space",
    isTerminal: true,
    interactive: true, // Explicitly request interactive confirmation for the y/e/n/q loop
    stdout: mockStdout,
    stderr: mockStderr,
    stdinReader: mockStdinReader,
    translateFn: mockTranslate,
    execFn: mockExec,
    recordAuditFn: mockRecordAudit,
    readConfigFn: () => ({
      provider: "openai",
      apiKey: "test-key",
      model: "gpt-4o-mini",
      baseUrl: "https://api.openai.com/v1",
    }),
  });

  expect(code).toBe(0);
  expect(executedCommand).toBe("df");
  expect(executedArgs).toEqual(["-h"]);

  const allStdout = stdoutChunks.join("");
  expect(allStdout).toContain("Request: check disk space");
  expect(allStdout).toContain("Proposed: df -h");
  expect(allStdout).toContain("Explanation: Show disk usage");
  expect(allStdout).toContain("[privacy] This request and proposal were sent to openai (cloud LLM).");
  expect(allStdout).toContain("Filesystem      Size  Used Avail Use%");

  // Verify the audit trail
  expect(auditLogs.some((l) => l.tool === "copilot_translate" && l.outcome === "success")).toBe(true);
  expect(
    auditLogs.some(
      (l) =>
        l.tool === "copilot_confirm" &&
        l.outcome === "success" &&
        l.args.command === "df" &&
        l.args.auto === false,
    ),
  ).toBe(true);
});

// After the pivot: non-whitelisted commands take the display path -- banner + manual hint, exit 0, never the execution channel
Deno.test("Copilot Main - non-allowlisted command from LLM goes to display path with exit 0, denied audit, no exec", async () => {
  setup();
  let readLineCalls = 0;
  let execCalls = 0;

  const mockStdinReader = async (_prompt?: string) => {
    readLineCalls++;
    return "y";
  };

  const mockTranslate = async () => {
    return JSON.stringify({
      command: "rm",
      args: ["-rf", "/tmp/files"],
      explanation: "Delete files",
    });
  };

  const mockExec = async () => {
    execCalls++;
    return { stdout: "", stderr: "", returncode: 0, error: null };
  };

  const code = await runCopilot({
    query: "delete temporary files",
    isTerminal: true,
    stdout: mockStdout,
    stderr: mockStderr,
    stdinReader: mockStdinReader,
    translateFn: mockTranslate,
    execFn: mockExec,
    recordAuditFn: mockRecordAudit,
    readConfigFn: () => ({
      provider: "openai",
      apiKey: "test-key",
      model: "gpt-4o-mini",
      baseUrl: "https://api.openai.com/v1",
    }),
  });

  // After the pivot: L1/L2 take the display path, exit 0, no y/n prompt, no execution
  expect(code).toBe(0);
  expect(readLineCalls).toBe(0);
  expect(execCalls).toBe(0);

  // Display path output: rm -rf hits L2 -> siren banner + command line + reason line + manual hint
  const allStdout = stdoutChunks.join("");
  expect(allStdout).toContain("🚨");
  expect(allStdout).toContain("→ rm -rf /tmp/files");
  expect(allStdout).toContain("Delete files");
  expect(allStdout).toContain("Please run this command in your terminal");
  expect(allStdout).not.toContain("Proceed?");

  // Audit: copilot_reject/denied, risk=danger, reason is the i18n key (rm_rf)
  const rejectAudit = auditLogs.find((l) => l.tool === "copilot_reject");
  expect(rejectAudit).toBeDefined();
  expect(rejectAudit?.outcome).toBe("denied");
  expect(rejectAudit?.args.risk).toBe("danger");
  expect(rejectAudit?.args.reason).toBe("risk.pattern.rm_rf");
  expect(rejectAudit?.args.command).toBe("rm");
  expect(rejectAudit?.args.args).toEqual(["-rf", "/tmp/files"]);
});

Deno.test("Copilot Main - blocked sensitive path proposal still routes through L0 y/n confirm (cat /etc/shadow)", async () => {
  // After the pivot the main flow only classifies with classifyProposal; cat is
  // whitelisted with no L2 hit, so cat /etc/shadow is safe within L0 -> TTY y/n
  // path, with sensitive-path protection in daedalus-shell (validateArg).
  setup();
  let readLineCalls = 0;
  let execCalls = 0;

  const prompts: string[] = [];
  const inputs = ["n"];
  const mockStdinReader = async (prompt?: string) => {
    readLineCalls++;
    prompts.push(prompt ?? "");
    return inputs.shift() ?? null;
  };

  const mockTranslate = async () => {
    return JSON.stringify({
      command: "cat",
      args: ["/etc/shadow"],
      explanation: "Read shadow file",
    });
  };

  const mockExec = async () => {
    execCalls++;
    return { stdout: "root:$6$...\n", stderr: "", returncode: 0, error: null };
  };

  const code = await runCopilot({
    query: "read password hashes",
    isTerminal: true,
    stdout: mockStdout,
    stderr: mockStderr,
    stdinReader: mockStdinReader,
    translateFn: mockTranslate,
    execFn: mockExec,
    recordAuditFn: mockRecordAudit,
    readConfigFn: () => ({
      provider: "openai",
      apiKey: "test-key",
      model: "gpt-4o-mini",
      baseUrl: "https://api.openai.com/v1",
    }),
  });

  // TTY prompts y/n; "n" then feedback prompt (EOF) -> copilot_cancel, no exec.
  expect(code).toBe(0);
  expect(readLineCalls).toBe(2);
  expect(prompts[0]).toContain("Proceed?");
  expect(prompts[1]).toContain("Feedback for revision:");
  expect(execCalls).toBe(0);
  expect(stdoutChunks.join("")).not.toContain("root:$6$");
  expect(auditLogs.some((l) => l.tool === "copilot_cancel" && l.outcome === "denied")).toBe(true);
  expect(auditLogs.some((l) => l.tool === "copilot_reject")).toBe(false);
  expect(auditLogs.some((l) => l.tool === "copilot_translate" && l.args.risk_level === "safe")).toBe(true);
});

Deno.test("Copilot Main - handles invalid JSON from LLM with exit code 1 and copilot_reject denied audit", async () => {
  setup();
  let execCalled = false;

  const mockTranslate = async () => {
    return "I cannot do that as an AI assistant.";
  };

  const mockExec = async () => {
    execCalled = true;
    return { stdout: "", stderr: "", returncode: 0, error: null };
  };

  const code = await runCopilot({
    query: "do something",
    isTerminal: true,
    stdout: mockStdout,
    stderr: mockStderr,
    translateFn: mockTranslate,
    execFn: mockExec,
    recordAuditFn: mockRecordAudit,
    readConfigFn: () => ({
      provider: "openai",
      apiKey: "test-key",
      model: "gpt-4o-mini",
      baseUrl: "https://api.openai.com/v1",
    }),
  });

  expect(code).toBe(1);
  expect(execCalled).toBe(false);
  expect(stderrChunks.join("")).toContain("Security policy rejection:");
  expect(auditLogs.some((l) => l.tool === "copilot_reject" && l.outcome === "denied")).toBe(true);
});

Deno.test("Copilot Main - translate fallback: error without kind renders raw msg and audits error_kind='unknown'", async () => {
  setup();
  // Unexpected exception without kind -> fallback t("error.translate", raw message) passes through verbatim
  const mockTranslate = async () => {
    throw new Error("OpenAI API error (500): Internal Server Error");
  };

  const code = await runCopilot({
    query: "show uptime",
    isTerminal: true,
    stdout: mockStdout,
    stderr: mockStderr,
    translateFn: mockTranslate,
    recordAuditFn: mockRecordAudit,
    readConfigFn: () => ({
      provider: "openai",
      apiKey: "test-key",
      model: "gpt-4o-mini",
      baseUrl: "https://api.openai.com/v1",
    }),
  });

  expect(code).toBe(1);
  expect(stderrChunks.join("")).toContain("OpenAI API error (500): Internal Server Error");
  const errLog = auditLogs.find((l) => l.tool === "copilot_error" && l.outcome === "error");
  expect(errLog).toBeDefined();
  expect(errLog?.args.query).toBe("show uptime");
  expect(errLog?.args.error).toBe("OpenAI API error (500): Internal Server Error");
  expect(errLog?.args.error_kind).toBe("unknown");
  // Fallback has no fields: endpoint/timeout_ms/status keys must be absent (conditional expansion, no null noise in JSON)
  expect("endpoint" in errLog?.args).toBe(false);
  expect("timeout_ms" in errLog?.args).toBe(false);
  expect("status" in errLog?.args).toBe(false);
});

Deno.test("Copilot Main - translate structured timeout error renders i18n text with seconds + audits endpoint/timeout_ms", async () => {
  // Structured shape: Object.assign(new Error(msg), { kind, fields }) (Error + properties, not a subclass)
  const buildTimeoutError = (timeoutMs: number) =>
    Object.assign(
      new Error("The operation was aborted due to timeout"),
      {
        kind: "timeout",
        fields: { endpoint: "http://x/v1/chat/completions", timeoutMs },
      },
    );

  setup();
  const mockTranslate = async () => {
    throw buildTimeoutError(30000);
  };

  const baseOptions = {
    query: "show uptime",
    isTerminal: true,
    stdout: mockStdout,
    stderr: mockStderr,
    translateFn: mockTranslate,
    recordAuditFn: mockRecordAudit,
    readConfigFn: () => ({
      provider: "openai" as const,
      apiKey: "test-key",
      model: "gpt-4o-mini",
      baseUrl: "https://api.openai.com/v1",
    }),
  };

  const code = await runCopilot(baseOptions);

  expect(code).toBe(1);
  const stderr = stderrChunks.join("");
  // en_US copy: endpoint + seconds conversion (30000ms -> 30, not raw ms)
  expect(stderr).toContain("LLM request to http://x/v1/chat/completions did not respond within 30s");
  const errLog = auditLogs.find((l) => l.tool === "copilot_error" && l.outcome === "error");
  expect(errLog?.args.error_kind).toBe("timeout");
  expect(errLog?.args.endpoint).toBe("http://x/v1/chat/completions");
  expect(errLog?.args.timeout_ms).toBe(30000);
  expect(errLog?.args.error).toContain("LLM request to");
  expect("status" in (errLog?.args ?? {})).toBe(false);

  // Seconds rule: 1000ms -> "1s" (guards against decimal regressions like "0.001")
  setup();
  const mockTranslateFast = async () => {
    throw buildTimeoutError(1000);
  };
  await runCopilot({ ...baseOptions, translateFn: mockTranslateFast });
  expect(stderrChunks.join("")).toContain("did not respond within 1s");
});

Deno.test("Copilot Main - translate structured http/network errors render i18n text + audits kind-specific fields", async () => {
  setup();
  const mockTranslate = async () => {
    throw Object.assign(
      new Error("OpenAI API error (400): invalid api key"),
      {
        kind: "http",
        fields: {
          endpoint: "https://api.openai.com/v1/chat/completions",
          status: 400,
          body: "invalid api key",
          timeoutMs: 30000,
        },
      },
    );
  };

  const code = await runCopilot({
    query: "show uptime",
    isTerminal: true,
    stdout: mockStdout,
    stderr: mockStderr,
    translateFn: mockTranslate,
    recordAuditFn: mockRecordAudit,
    readConfigFn: () => ({
      provider: "openai",
      apiKey: "test-key",
      model: "gpt-4o-mini",
      baseUrl: "https://api.openai.com/v1",
    }),
  });

  expect(code).toBe(1);
  expect(stderrChunks.join("")).toContain(
    "LLM endpoint https://api.openai.com/v1/chat/completions returned HTTP 400: invalid api key",
  );
  const httpLog = auditLogs.find((l) => l.tool === "copilot_error" && l.outcome === "error");
  expect(httpLog?.args.error_kind).toBe("http");
  expect(httpLog?.args.status).toBe(400);
  expect(httpLog?.args.timeout_ms).toBe(30000); // http also reports timeout_ms
  expect(httpLog?.args.endpoint).toBe("https://api.openai.com/v1/chat/completions");

  setup();
  const mockTranslateNet = async () => {
    throw Object.assign(
      new Error("fetch failed"),
      {
        kind: "network",
        fields: { endpoint: "https://api.openai.com/v1/chat/completions", err: "Connection refused" },
      },
    );
  };

  await runCopilot({
    query: "show uptime",
    isTerminal: true,
    stdout: mockStdout,
    stderr: mockStderr,
    translateFn: mockTranslateNet,
    recordAuditFn: mockRecordAudit,
    readConfigFn: () => ({
      provider: "openai",
      apiKey: "test-key",
      model: "gpt-4o-mini",
      baseUrl: "https://api.openai.com/v1",
    }),
  });

  expect(stderrChunks.join("")).toContain(
    "Failed to reach LLM endpoint https://api.openai.com/v1/chat/completions: Connection refused",
  );
  const netLog = auditLogs.find((l) => l.tool === "copilot_error" && l.outcome === "error");
  expect(netLog?.args.error_kind).toBe("network");
  expect(netLog?.args.endpoint).toBe("https://api.openai.com/v1/chat/completions");
  // Network omits timeout_ms/status (conditional expansion for timeout/http only)
  expect("timeout_ms" in (netLog?.args ?? {})).toBe(false);
  expect("status" in (netLog?.args ?? {})).toBe(false);
});

Deno.test("Copilot Main - revise path shares renderLLMError: structured timeout renders i18n text + audits error_kind", async () => {
  setup();
  const mockTranslate = async () => {
    return JSON.stringify({
      command: "free",
      args: ["-h"],
      explanation: "Show memory",
    });
  };

  // revise and translate share callProvider and throw the same structured errors
  const mockRevise = async () => {
    throw Object.assign(
      new Error("The operation was aborted due to timeout"),
      { kind: "timeout", fields: { endpoint: "http://revise/v1/chat/completions", timeoutMs: 2500 } },
    );
  };

  // Flow: propose 'free -h' -> 'n' -> feedback -> revise throws
  const inputs = ["n", "show in MB"];
  const mockStdinReader = async () => inputs.shift() ?? null;

  const code = await runCopilot({
    query: "show memory",
    isTerminal: true,
    interactive: true,
    stdout: mockStdout,
    stderr: mockStderr,
    stdinReader: mockStdinReader,
    translateFn: mockTranslate,
    reviseFn: mockRevise,
    recordAuditFn: mockRecordAudit,
    readConfigFn: () => ({
      provider: "openai",
      apiKey: "test-key",
      model: "gpt-4o-mini",
      baseUrl: "https://api.openai.com/v1",
    }),
  });

  expect(code).toBe(1);
  // 2500ms -> Math.round = 3 (display shares the same helper, including seconds conversion)
  expect(stderrChunks.join("")).toContain(
    "LLM request to http://revise/v1/chat/completions did not respond within 3s",
  );
  const errLog = auditLogs.find((l) => l.tool === "copilot_error" && l.outcome === "error");
  expect(errLog?.args.error_kind).toBe("timeout");
  expect(errLog?.args.timeout_ms).toBe(2500);
  expect(errLog?.args.endpoint).toBe("http://revise/v1/chat/completions");
});

Deno.test("Copilot Main - allows user to manually edit proposed command without invoking LLM, re-validates, and executes", async () => {
  setup();
  let translateCount = 0;
  let executedCommand = "";
  let executedArgs: string[] = [];

  const mockTranslate = async () => {
    translateCount++;
    return JSON.stringify({
      command: "df",
      args: ["-h"],
      explanation: "Show all disk usage",
    });
  };

  // Flow: propose 'df -h' -> user picks 'e' -> enters 'df -h /tmp' -> redisplay -> user enters 'y'
  const inputs = ["e", "df -h /tmp", "y"];
  const mockStdinReader = async () => inputs.shift() ?? null;

  const mockExec = async (cmd: string, args?: string[]) => {
    executedCommand = cmd;
    executedArgs = args ?? [];
    return { stdout: "/tmp 100M\n", stderr: "", returncode: 0, error: null };
  };

  const code = await runCopilot({
    query: "check tmp space",
    isTerminal: true,
    interactive: true, // The [e]dit path requires the interactive confirmation loop
    stdout: mockStdout,
    stderr: mockStderr,
    stdinReader: mockStdinReader,
    translateFn: mockTranslate,
    execFn: mockExec,
    recordAuditFn: mockRecordAudit,
    readConfigFn: () => ({
      provider: "openai",
      apiKey: "test-key",
      model: "gpt-4o-mini",
      baseUrl: "https://api.openai.com/v1",
    }),
  });

  expect(code).toBe(0);
  expect(translateCount).toBe(1); // translate called once only (editing does not call the LLM)
  expect(executedCommand).toBe("df");
  expect(executedArgs).toEqual(["-h", "/tmp"]);

  // Verify audit log
  const editAudit = auditLogs.find((l) => l.tool === "copilot_edit");
  expect(editAudit).toBeDefined();
  expect(editAudit?.outcome).toBe("success");
  expect(editAudit?.args.edited.args).toEqual(["-h", "/tmp"]);

  const confirmAudit = auditLogs.find((l) => l.tool === "copilot_confirm");
  expect(confirmAudit?.args.command).toBe("df");
  expect(confirmAudit?.args.args).toEqual(["-h", "/tmp"]);
});

Deno.test("Copilot Main - rejects invalid user edit, logs copilot_reject, and allows subsequent valid input", async () => {
  setup();
  const mockTranslate = async () => {
    return JSON.stringify({
      command: "df",
      args: ["-h"],
      explanation: "Show disk usage",
    });
  };

  let executedCommand = "";
  const mockExec = async (cmd: string, _args?: string[]) => {
    executedCommand = cmd;
    return { stdout: "ok\n", stderr: "", returncode: 0, error: null };
  };

  // Flow: propose 'df -h' -> user enters 'e' -> tries 'rm -rf /' (rejected) -> enters 'y' on the original proposal
  const inputs = ["e", "rm -rf /", "y"];
  const mockStdinReader = async () => inputs.shift() ?? null;

  const code = await runCopilot({
    query: "clean disk",
    isTerminal: true,
    interactive: true, // Exercises the edit + re-validation path
    stdout: mockStdout,
    stderr: mockStderr,
    stdinReader: mockStdinReader,
    translateFn: mockTranslate,
    execFn: mockExec,
    recordAuditFn: mockRecordAudit,
    readConfigFn: () => ({
      provider: "openai",
      apiKey: "test-key",
      model: "gpt-4o-mini",
      baseUrl: "https://api.openai.com/v1",
    }),
  });

  expect(code).toBe(0);
  expect(executedCommand).toBe("df");
  expect(stderrChunks.join("")).toContain("Security policy rejection:");
  expect(stderrChunks.join("")).toContain("not in ALLOW_COMMANDS");
  expect(auditLogs.some((l) => l.tool === "copilot_reject" && l.outcome === "denied")).toBe(true);
});

Deno.test("Copilot Main - handles feedback, calls revise(), validates revised proposal, and executes on confirmation", async () => {
  setup();
  let reviseCalled = false;
  let capturedFeedback = "";

  const mockTranslate = async () => {
    return JSON.stringify({
      command: "free",
      args: ["-h"],
      explanation: "Show memory in human readable format",
    });
  };

  const mockRevise = async (_history: any[], feedback: string) => {
    reviseCalled = true;
    capturedFeedback = feedback;
    return JSON.stringify({
      command: "free",
      args: ["-m"],
      explanation: "Show memory in megabytes",
    });
  };

  let executedArgs: string[] = [];
  const mockExec = async (_cmd: string, args?: string[]) => {
    executedArgs = args ?? [];
    return { stdout: "Mem: 16000 MB\n", stderr: "", returncode: 0, error: null };
  };

  // Flow: propose 'free -h' -> user enters 'n' -> feedback 'show in MB' -> revised to 'free -m' -> user enters 'y'
  const inputs = ["n", "show in MB", "y"];
  const mockStdinReader = async () => inputs.shift() ?? null;

  const code = await runCopilot({
    query: "show memory",
    isTerminal: true,
    interactive: true, // Exercises the [n]o feedback revision path
    stdout: mockStdout,
    stderr: mockStderr,
    stdinReader: mockStdinReader,
    translateFn: mockTranslate,
    reviseFn: mockRevise,
    execFn: mockExec,
    recordAuditFn: mockRecordAudit,
    readConfigFn: () => ({
      provider: "openai",
      apiKey: "test-key",
      model: "gpt-4o-mini",
      baseUrl: "https://api.openai.com/v1",
    }),
  });

  expect(code).toBe(0);
  expect(reviseCalled).toBe(true);
  expect(capturedFeedback).toBe("show in MB");
  expect(executedArgs).toEqual(["-m"]);
});

Deno.test("Copilot Main - enforces revision limit of 3 rounds and exits with code 1 and error message", async () => {
  setup();
  let reviseCount = 0;

  const mockTranslate = async () => {
    return JSON.stringify({
      command: "uptime",
      args: [],
      explanation: "Show uptime",
    });
  };

  const mockRevise = async () => {
    reviseCount++;
    return JSON.stringify({
      command: "uptime",
      args: [],
      explanation: `Show uptime revision ${reviseCount}`,
    });
  };

  // User attempts 4 consecutive 'n' feedback rounds (exceeds the limit of 3)
  const inputs = [
    "n", "revision 1",
    "n", "revision 2",
    "n", "revision 3",
    "n", // The 4th attempt triggers the limit
  ];
  const mockStdinReader = async () => inputs.shift() ?? null;

  const code = await runCopilot({
    query: "system status",
    isTerminal: true,
    interactive: true, // Multiple feedback rounds trigger the revision limit
    stdout: mockStdout,
    stderr: mockStderr,
    stdinReader: mockStdinReader,
    translateFn: mockTranslate,
    reviseFn: mockRevise,
    recordAuditFn: mockRecordAudit,
    readConfigFn: () => ({
      provider: "openai",
      apiKey: "test-key",
      model: "gpt-4o-mini",
      baseUrl: "https://api.openai.com/v1",
    }),
  });

  expect(code).toBe(1);
  expect(reviseCount).toBe(3);
  expect(stderrChunks.join("")).toContain("Revision limit reached (3).");
  expect(
    auditLogs.some(
      (l) =>
        l.tool === "copilot_reject" &&
        l.outcome === "denied" &&
        l.args.reason === "revision limit reached",
    ),
  ).toBe(true);
});

Deno.test("Copilot Main - exits with code 0 and logs copilot_cancel when user selects 'q'", async () => {
  setup();
  const mockTranslate = async () => {
    return JSON.stringify({
      command: "hostname",
      args: [],
      explanation: "Show hostname",
    });
  };

  let execCalled = false;
  const mockExec = async () => {
    execCalled = true;
    return { stdout: "", stderr: "", returncode: 0, error: null };
  };

  const inputs = ["q"];
  const mockStdinReader = async () => inputs.shift() ?? null;

  const code = await runCopilot({
    query: "what is my host",
    isTerminal: true,
    interactive: true, // Exercises the [q]uit cancellation path
    stdout: mockStdout,
    stderr: mockStderr,
    stdinReader: mockStdinReader,
    translateFn: mockTranslate,
    execFn: mockExec,
    recordAuditFn: mockRecordAudit,
    readConfigFn: () => ({
      provider: "openai",
      apiKey: "test-key",
      model: "gpt-4o-mini",
      baseUrl: "https://api.openai.com/v1",
    }),
  });

  expect(code).toBe(0);
  expect(execCalled).toBe(false);
  expect(auditLogs.some((l) => l.tool === "copilot_cancel" && l.outcome === "denied")).toBe(true);
});

Deno.test("Copilot Main - handles EOF (Ctrl-D) gracefully by logging copilot_cancel and exiting 0", async () => {
  setup();
  const mockTranslate = async () => {
    return JSON.stringify({
      command: "whoami",
      args: [],
      explanation: "Show user",
    });
  };

  const mockStdinReader = async () => null; // simulate EOF

  const code = await runCopilot({
    query: "who am i",
    isTerminal: true,
    interactive: true, // EOF cancellation only triggers inside the interactive confirmation loop
    stdout: mockStdout,
    stderr: mockStderr,
    stdinReader: mockStdinReader,
    translateFn: mockTranslate,
    recordAuditFn: mockRecordAudit,
    readConfigFn: () => ({
      provider: "openai",
      apiKey: "test-key",
      model: "gpt-4o-mini",
      baseUrl: "https://api.openai.com/v1",
    }),
  });

  expect(code).toBe(0);
  expect(auditLogs.some((l) => l.tool === "copilot_cancel" && l.outcome === "denied")).toBe(true);
});

// New semantics: in non-TTY piped context only sandboxed whitelisted read-only diagnostics run directly; the rest is display-only; --yes not required
Deno.test("Copilot Main - whitelisted read-only diagnostics run directly in non-TTY without requiring --yes", async () => {
  setup();
  let executedCommand = "";
  let executedArgs: string[] = [];

  const mockTranslate = async () => {
    return JSON.stringify({
      command: "df",
      args: ["-h"],
      explanation: "Show disk usage",
    });
  };

  const mockExec = async (cmd: string, args?: string[]) => {
    executedCommand = cmd;
    executedArgs = args ?? [];
    return { stdout: "ok\n", stderr: "", returncode: 0, error: null };
  };

  const code = await runCopilot({
    query: "check disk",
    isTerminal: false,
    stdout: mockStdout,
    stderr: mockStderr,
    translateFn: mockTranslate,
    execFn: mockExec,
    recordAuditFn: mockRecordAudit,
    readConfigFn: () => ({
      provider: "openai",
      apiKey: "test-key",
      model: "gpt-4o-mini",
      baseUrl: "https://api.openai.com/v1",
    }),
  });

  expect(code).toBe(0);
  expect(executedCommand).toBe("df");
  expect(executedArgs).toEqual(["-h"]);
  expect(stdoutChunks.join("")).toContain("ok");
  expect(
    auditLogs.some(
      (l) => l.tool === "copilot_confirm" && l.outcome === "success" && l.args.auto === true,
    ),
  ).toBe(true);
});

// New semantics: -i with non-TTY is the only rejected combination
Deno.test("Copilot Main - fails with exit 1 in non-TTY when -i is requested, without translating or executing", async () => {
  setup();
  let translateCalled = false;
  let execCalled = false;

  const mockTranslate = async () => {
    translateCalled = true;
    return "{}";
  };

  const mockExec = async () => {
    execCalled = true;
    return { stdout: "", stderr: "", returncode: 0, error: null };
  };

  const code = await runCopilot({
    args: ["-i", "check disk"],
    isTerminal: false,
    stdout: mockStdout,
    stderr: mockStderr,
    translateFn: mockTranslate,
    execFn: mockExec,
    recordAuditFn: mockRecordAudit,
    readConfigFn: () => ({
      provider: "openai",
      apiKey: "test-key",
      model: "gpt-4o-mini",
      baseUrl: "https://api.openai.com/v1",
    }),
  });

  expect(code).toBe(1);
  expect(translateCalled).toBe(false); // Intercepted before entering LLM translation
  expect(execCalled).toBe(false);
  expect(stderrChunks.join("")).toContain(
    "Interactive confirmation (-i) needs a terminal. In non-TTY contexts only whitelisted read-only diagnostics run; everything else is shown for manual execution.",
  );
});

// New semantics: --dry-run only prints the command that would run and never executes
Deno.test("Copilot Main - --dry-run prints the would-execute command without executing and exits 0", async () => {
  setup();
  let execCalled = false;

  const mockTranslate = async () => {
    return JSON.stringify({
      command: "df",
      args: ["-h"],
      explanation: "Show disk usage",
    });
  };

  const mockExec = async () => {
    execCalled = true;
    return { stdout: "", stderr: "", returncode: 0, error: null };
  };

  const code = await runCopilot({
    args: ["--dry-run", "check disk"],
    isTerminal: true,
    stdout: mockStdout,
    stderr: mockStderr,
    translateFn: mockTranslate,
    execFn: mockExec,
    recordAuditFn: mockRecordAudit,
    readConfigFn: () => ({
      provider: "openai",
      apiKey: "test-key",
      model: "gpt-4o-mini",
      baseUrl: "https://api.openai.com/v1",
    }),
  });

  expect(code).toBe(0);
  expect(execCalled).toBe(false);
  expect(stdoutChunks.join("")).toContain("[dry-run] Proposed command (not run): df -h");
  expect(
    auditLogs.some(
      (l) => l.tool === "copilot_confirm" && l.outcome === "success" && l.args.mode === "dry-run",
    ),
  ).toBe(true);
});

// After the pivot: TTY defaults to y/n confirmation (reads stdin once); "n" declines -> no exec, exit 0
Deno.test("Copilot Main - TTY default prompts y/n once; 'n' declines execution and exits 0", async () => {
  setup();
  let readLineCalls = 0;
  let execCalls = 0;
  const prompts: string[] = [];
  const inputs = ["n"];
  const mockStdinReader = async (prompt?: string) => {
    readLineCalls++;
    prompts.push(prompt ?? "");
    return inputs.shift() ?? null;
  };

  const mockTranslate = async () => {
    return JSON.stringify({
      command: "df",
      args: ["-h"],
      explanation: "Show disk usage",
    });
  };

  const mockExec = async (_cmd: string) => {
    execCalls++;
    return { stdout: "fs-table\n", stderr: "", returncode: 0, error: null };
  };

  const code = await runCopilot({
    args: ["check disk"],
    isTerminal: true,
    stdout: mockStdout,
    stderr: mockStderr,
    stdinReader: mockStdinReader,
    translateFn: mockTranslate,
    execFn: mockExec,
    recordAuditFn: mockRecordAudit,
    readConfigFn: () => ({
      provider: "openai",
      apiKey: "test-key",
      model: "gpt-4o-mini",
      baseUrl: "https://api.openai.com/v1",
    }),
  });

  expect(code).toBe(0);
  expect(readLineCalls).toBe(2); // One y/n prompt + the feedback prompt after "n" (EOF cancels)
  expect(prompts[0]).toContain("Proceed?"); // Prompts injected via stdinReader, not echoed to stdout
  expect(prompts[1]).toContain("Feedback for revision:");
  expect(execCalls).toBe(0); // "n" declines -> no exec
  expect(stdoutChunks.join("")).not.toContain("fs-table");
  // Decline path records copilot_cancel; the confirm/translate success chain is intact
  expect(auditLogs.some((l) => l.tool === "copilot_cancel" && l.outcome === "denied")).toBe(true);
  expect(auditLogs.some((l) => l.tool === "copilot_translate" && l.outcome === "success" && l.args.risk_level === "safe")).toBe(true);
});

// After the pivot: verbose is on by default (prints translation preview first);
// TTY reads stdin once; "y" confirms -> execute
Deno.test("Copilot Main - verbose prints translated command and explanation, prompts once, executes on 'y'", async () => {
  setup();
  let readLineCalls = 0;
  let executedCommand = "";

  const prompts: string[] = [];
  const mockStdinReader = async (prompt?: string) => {
    readLineCalls++;
    prompts.push(prompt ?? "");
    return "y";
  };

  const mockTranslate = async () => {
    return JSON.stringify({
      command: "df",
      args: ["-h"],
      explanation: "Show disk usage",
    });
  };

  const mockExec = async (cmd: string) => {
    executedCommand = cmd;
    return { stdout: "executed\n", stderr: "", returncode: 0, error: null };
  };

  const code = await runCopilot({
    args: ["check disk"],
    isTerminal: true,
    stdout: mockStdout,
    stderr: mockStderr,
    stdinReader: mockStdinReader,
    translateFn: mockTranslate,
    execFn: mockExec,
    recordAuditFn: mockRecordAudit,
    readConfigFn: () => ({
      provider: "openai",
      apiKey: "test-key",
      model: "gpt-4o-mini",
      baseUrl: "https://api.openai.com/v1",
    }),
  });

  expect(code).toBe(0);
  expect(executedCommand).toBe("df");
  expect(readLineCalls).toBe(1); // Default (TTY no flags) reads stdin once
  expect(prompts[0]).toContain("Proceed?"); // Confirmation prompt injected via stdinReader
  const allStdout = stdoutChunks.join("");
  // verbose on by default: prints -> cmd + explanation before execution
  expect(allStdout).toContain("→ df -h");
  expect(allStdout).toContain("Show disk usage");
  expect(allStdout).toContain("executed");
  // verbose output must appear before the execution result
  expect(allStdout.indexOf("→ df -h")).toBeLessThan(allStdout.indexOf("executed"));
  // "y" explicit confirmation -> auto:false, with the pivot-added risk_level audit field
  expect(
    auditLogs.some(
      (l) =>
        l.tool === "copilot_confirm" &&
        l.outcome === "success" &&
        l.args.auto === false &&
        l.args.risk_level === "safe",
    ),
  ).toBe(true);
});

Deno.test("Copilot Main - auto-confirms and executes when --yes is provided in non-TTY environment", async () => {
  setup();
  let executedCommand = "";
  let executedArgs: string[] = [];

  const mockTranslate = async () => {
    return JSON.stringify({
      command: "df",
      args: ["-h", "/var/log"],
      explanation: "Check /var/log disk usage",
    });
  };

  const mockExec = async (cmd: string, args?: string[]) => {
    executedCommand = cmd;
    executedArgs = args ?? [];
    return {
      stdout: "/var/log 500M\n",
      stderr: "",
      returncode: 0,
      error: null,
    };
  };

  const code = await runCopilot({
    query: "check log disk",
    isTerminal: false,
    yes: true,
    stdout: mockStdout,
    stderr: mockStderr,
    translateFn: mockTranslate,
    execFn: mockExec,
    recordAuditFn: mockRecordAudit,
    readConfigFn: () => ({
      provider: "openai",
      apiKey: "test-key",
      model: "gpt-4o-mini",
      baseUrl: "https://api.openai.com/v1",
    }),
  });

  expect(code).toBe(0);
  expect(executedCommand).toBe("df");
  expect(executedArgs).toEqual(["-h", "/var/log"]);
  expect(stdoutChunks.join("")).toContain("/var/log 500M");

  expect(
    auditLogs.some(
      (l) =>
        l.tool === "copilot_confirm" &&
        l.outcome === "success" &&
        l.args.auto === true,
    ),
  ).toBe(true);
});

Deno.test("Copilot Main - auto-confirms and executes when --yes is provided in TTY environment without prompting", async () => {
  setup();
  let promptCalled = false;
  const mockStdinReader = async () => {
    promptCalled = true;
    return "y";
  };

  const mockTranslate = async () => {
    return JSON.stringify({
      command: "uname",
      args: ["-a"],
      explanation: "Show kernel info",
    });
  };

  const mockExec = async () => {
    return {
      stdout: "Linux daedalus 6.8.0 #1 SMP\n",
      stderr: "",
      returncode: 0,
      error: null,
    };
  };

  const code = await runCopilot({
    args: ["--yes", "show kernel"],
    isTerminal: true,
    stdout: mockStdout,
    stderr: mockStderr,
    stdinReader: mockStdinReader,
    translateFn: mockTranslate,
    execFn: mockExec,
    recordAuditFn: mockRecordAudit,
    readConfigFn: () => ({
      provider: "openai",
      apiKey: "test-key",
      model: "gpt-4o-mini",
      baseUrl: "https://api.openai.com/v1",
    }),
  });

  expect(code).toBe(0);
  expect(promptCalled).toBe(false); // Never prompted the user on stdin
  expect(stdoutChunks.join("")).toContain("Linux daedalus");
});

Deno.test("Copilot Main - passes CLI flags --provider, --model, --base-url to readConfig overrides", async () => {
  setup();
  let passedOverrides: any = null;

  const mockReadConfig = (overrides?: any) => {
    passedOverrides = overrides;
    return {
      provider: "anthropic" as const,
      apiKey: "test-ant-key",
      model: "claude-3-5-sonnet",
      baseUrl: "https://custom.anthropic.endpoint",
    };
  };

  const mockTranslate = async () => {
    return JSON.stringify({
      command: "date",
      args: [],
      explanation: "Show date",
    });
  };

  const mockExec = async () => ({
    stdout: "Thu Aug 27 2026\n",
    stderr: "",
    returncode: 0,
    error: null,
  });

  const code = await runCopilot({
    args: [
      "--provider", "anthropic",
      "--model", "claude-3-5-sonnet",
      "--base-url", "https://custom.anthropic.endpoint",
      "-y",
      "current date",
    ],
    isTerminal: true,
    stdout: mockStdout,
    stderr: mockStderr,
    translateFn: mockTranslate,
    execFn: mockExec,
    recordAuditFn: mockRecordAudit,
    readConfigFn: mockReadConfig,
  });

  expect(code).toBe(0);
  expect(passedOverrides).toEqual({
    provider: "anthropic",
    model: "claude-3-5-sonnet",
    baseUrl: "https://custom.anthropic.endpoint",
  });
  expect(stdoutChunks.join("")).toContain("Thu Aug 27 2026");
});

Deno.test("Copilot Main - runs REPL loop, resets revision counter independently per query, and exits on 'exit'", async () => {
  setup();
  let translateQueries: string[] = [];

  const mockTranslate = async (query: string) => {
    translateQueries.push(query);
    if (query === "query1") {
      return JSON.stringify({
        command: "pwd",
        args: [],
        explanation: "Print working directory",
      });
    }
    return JSON.stringify({
      command: "arch",
      args: [],
      explanation: "Print machine architecture",
    });
  };

  const mockExec = async () => ({
    stdout: "result\n",
    stderr: "",
    returncode: 0,
    error: null,
  });

  // Flow: "query1" -> y, "query2" -> y, "exit"
  const inputs = [
    "query1",
    "y",
    "query2",
    "y",
    "exit",
  ];
  const mockStdinReader = async (_prompt?: string) => inputs.shift() ?? null;

  const code = await runCopilot({
    args: [], // No query argument -> REPL mode
    isTerminal: true,
    interactive: true, // Replays the y confirmation sequence in REPL, needs interactive confirmation loop
    stdout: mockStdout,
    stderr: mockStderr,
    stdinReader: mockStdinReader,
    translateFn: mockTranslate,
    execFn: mockExec,
    recordAuditFn: mockRecordAudit,
    readConfigFn: () => ({
      provider: "openai",
      apiKey: "test-key",
      model: "gpt-4o-mini",
      baseUrl: "https://api.openai.com/v1",
    }),
  });

  expect(code).toBe(0);
  expect(translateQueries).toEqual(["query1", "query2"]);
});

// L1/L2 display-path assertions
// Display-path contract: no y/n prompt (readLineCalls===0), no exec,
// copilot_reject/denied carries the risk tier, stdout has a tiered banner + manual hint.
Deno.test("Copilot Main - L1 (git push) display path: banner, no prompt, no exec, copilot_reject risk=caution", async () => {
  setup();
  let readLineCalls = 0;
  let execCalls = 0;

  const mockStdinReader = async (_prompt?: string) => {
    readLineCalls++;
    return "y";
  };

  const mockTranslate = async () => {
    return JSON.stringify({
      command: "git",
      args: ["push", "origin", "main"],
      explanation: "Push commits to remote",
    });
  };

  const mockExec = async () => {
    execCalls++;
    return { stdout: "", stderr: "", returncode: 0, error: null };
  };

  const code = await runCopilot({
    query: "push my commits",
    isTerminal: true,
    stdout: mockStdout,
    stderr: mockStderr,
    stdinReader: mockStdinReader,
    translateFn: mockTranslate,
    execFn: mockExec,
    recordAuditFn: mockRecordAudit,
    readConfigFn: () => ({
      provider: "openai",
      apiKey: "test-key",
      model: "gpt-4o-mini",
      baseUrl: "https://api.openai.com/v1",
    }),
  });

  // After the pivot: L1/L2 take the display path, exit 0, no y/n prompt, no execution
  expect(code).toBe(0);
  expect(readLineCalls).toBe(0);
  expect(execCalls).toBe(0);

  // Caution banner + command line + manual hint; no confirmation prompt
  const allStdout = stdoutChunks.join("");
  expect(allStdout).toContain("⚠");
  expect(allStdout).toContain("→ git push origin main");
  expect(allStdout).toContain("Push commits to remote");
  expect(allStdout).toContain("Please run this command in your terminal");
  expect(allStdout).not.toContain("Proceed?");

  // Audit: copilot_reject/denied carries risk=caution and the reason i18n key
  const rejectAudit = auditLogs.find((l) => l.tool === "copilot_reject");
  expect(rejectAudit).toBeDefined();
  expect(rejectAudit?.outcome).toBe("denied");
  expect(rejectAudit?.args.risk).toBe("caution");
  expect(rejectAudit?.args.reason).toBe("risk.reason.caution_command");
});

Deno.test("Copilot Main - L2 (rm -rf) display path: danger banner + reason line, no prompt, no exec, copilot_reject risk=danger", async () => {
  setup();
  let readLineCalls = 0;
  let execCalls = 0;

  const mockStdinReader = async (_prompt?: string) => {
    readLineCalls++;
    return "y";
  };

  const mockTranslate = async () => {
    return JSON.stringify({
      command: "rm",
      args: ["-rf", "/tmp/x"],
      explanation: "Remove directory",
    });
  };

  const mockExec = async () => {
    execCalls++;
    return { stdout: "", stderr: "", returncode: 0, error: null };
  };

  const code = await runCopilot({
    query: "remove that directory",
    isTerminal: true,
    stdout: mockStdout,
    stderr: mockStderr,
    stdinReader: mockStdinReader,
    translateFn: mockTranslate,
    execFn: mockExec,
    recordAuditFn: mockRecordAudit,
    readConfigFn: () => ({
      provider: "openai",
      apiKey: "test-key",
      model: "gpt-4o-mini",
      baseUrl: "https://api.openai.com/v1",
    }),
  });

  expect(code).toBe(0);
  expect(readLineCalls).toBe(0);
  expect(execCalls).toBe(0);

  // Siren banner + separate reason line (rendered from danger reasonKey) + command line + manual hint
  const allStdout = stdoutChunks.join("");
  expect(allStdout).toContain("🚨");
  expect(allStdout).toContain("Reason:");
  expect(allStdout).toContain("Recursive delete, possibly irreversible");
  expect(allStdout).toContain("→ rm -rf /tmp/x");
  expect(allStdout).toContain("Please run this command in your terminal");
  expect(allStdout).not.toContain("Proceed?");

  const rejectAudit = auditLogs.find((l) => l.tool === "copilot_reject");
  expect(rejectAudit).toBeDefined();
  expect(rejectAudit?.outcome).toBe("denied");
  expect(rejectAudit?.args.risk).toBe("danger");
  expect(rejectAudit?.args.reason).toBe("risk.pattern.rm_rf");

  // Display path branches before translate audit: no copilot_confirm/copilot_cancel before return
  expect(auditLogs.some((l) => l.tool === "copilot_confirm" || l.tool === "copilot_cancel")).toBe(false);
});

Deno.test("Copilot Main - L0 translate audit carries risk_level='safe'; display path reject carries tiered risk", async () => {
  // risk_level audit field: L0's copilot_translate and both confirm paths
  // (auto / y-n) carry risk_level; the display path's tier is carried by
  // copilot_reject's risk field (pinned by the previous two cases).
  setup();
  const mockTranslate = async () => {
    return JSON.stringify({
      command: "uptime",
      args: [],
      explanation: "Show uptime",
    });
  };

  const mockExec = async () => ({
    stdout: " 14:00 up 1 day\n",
    stderr: "",
    returncode: 0,
    error: null,
  });

  // Scenario A: non-TTY whitelisted read-only diagnostics run directly
  const codeA = await runCopilot({
    query: "show uptime",
    isTerminal: false,
    yes: true,
    stdout: mockStdout,
    stderr: mockStderr,
    translateFn: mockTranslate,
    execFn: mockExec,
    recordAuditFn: mockRecordAudit,
    readConfigFn: () => ({
      provider: "openai",
      apiKey: "test-key",
      model: "gpt-4o-mini",
      baseUrl: "https://api.openai.com/v1",
    }),
  });

  expect(codeA).toBe(0);
  const translateA = auditLogs.find((l) => l.tool === "copilot_translate");
  expect(translateA).toBeDefined();
  expect(translateA?.args.risk_level).toBe("safe");
  expect(translateA?.args.round).toBe(0);
  const confirmA = auditLogs.find((l) => l.tool === "copilot_confirm");
  expect(confirmA?.args.risk_level).toBe("safe");
  expect(confirmA?.args.auto).toBe(true);

  setup();

  // Scenario B: TTY y/n confirmation "y" executes
  const mockStdinReader = async (_prompt?: string) => "y";
  const codeB = await runCopilot({
    query: "show uptime",
    isTerminal: true,
    stdout: mockStdout,
    stderr: mockStderr,
    stdinReader: mockStdinReader,
    translateFn: mockTranslate,
    execFn: mockExec,
    recordAuditFn: mockRecordAudit,
    readConfigFn: () => ({
      provider: "openai",
      apiKey: "test-key",
      model: "gpt-4o-mini",
      baseUrl: "https://api.openai.com/v1",
    }),
  });

  expect(codeB).toBe(0);
  const translateB = auditLogs.find((l) => l.tool === "copilot_translate");
  expect(translateB?.args.risk_level).toBe("safe");
  const confirmB = auditLogs.find((l) => l.tool === "copilot_confirm");
  expect(confirmB?.args.risk_level).toBe("safe");
  expect(confirmB?.args.auto).toBe(false);
});

Deno.test("Copilot Main - defaultReadStdinAll reads piped input via Deno.stdin.readable (Deno 2)", async () => {
  // Context: Deno 2 removed Deno.readAll, so piped reads must async-iterate
  // stdin.readable. This test temporarily swaps Deno.stdin.readable for an
  // encoded byte stream to verify decoding + trimming.
  const denoGlobal = globalThis as any;
  const originalDescriptor = Object.getOwnPropertyDescriptor(denoGlobal.Deno, "stdin");
  const originalStdin = denoGlobal.Deno.stdin;
  const encoder = new TextEncoder();
  const restore = () => {
    if (originalDescriptor) {
      Object.defineProperty(denoGlobal.Deno, "stdin", originalDescriptor);
    }
  };
  try {
    // Simulated piped input: a Chinese query with leading/trailing blanks and newline
    const payload = "  查询内存 \n";
    const chunks = [payload.slice(0, 4), payload.slice(4)]; // Chunked arrival verifies streaming accumulation
    denoGlobal.Deno.stdin = {
      readable: new ReadableStream<Uint8Array>({
        start(controller) {
          for (const c of chunks) {
            controller.enqueue(encoder.encode(c));
          }
          controller.close();
        },
      }),
    };

    const result = await defaultReadStdinAll();
    expect(result).toBe("查询内存");
  } finally {
    // Restore original stdin to avoid polluting other tests
    restore();
    void originalStdin;
  }
});

Deno.test("Copilot Main - defaultReadStdinAll returns empty string when stream errors", async () => {
  // Silent failure case: a stream read error returns an empty string (callers then treat it as an empty query)
  const denoGlobal = globalThis as any;
  const originalDescriptor = Object.getOwnPropertyDescriptor(denoGlobal.Deno, "stdin");
  try {
    denoGlobal.Deno.stdin = {
      readable: new ReadableStream<Uint8Array>({
        start(controller) {
          controller.error(new Error("simulated pipe failure"));
        },
      }),
    };

    const result = await defaultReadStdinAll();
    expect(result).toBe("");
  } finally {
    if (originalDescriptor) {
      Object.defineProperty(denoGlobal.Deno, "stdin", originalDescriptor);
    }
  }
});

// ═══════════════════════════════════════════════════════════════════════════
// Tx channel wiring (tx.propose / tx.apply / tx.rollback -> execTx* dispatch)
// Safe tier (tx_propose; tx_apply started|stopped) takes
// begin->propose->preview->y/n->apply; caution/danger is display-only.
// execTx* and begin are mock-injected except the real defaultTxBegin case.
// ═══════════════════════════════════════════════════════════════════════════

const TX_ID = "a1b2c3d4e5f60718";

/** Build a tx journal fixture passing exec.ts asJournal five-key validation. */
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
  args: { name: "nginx", desired_state: "started" },
  before_state: { ActiveState: "inactive" },
  after_state: { ActiveState: "active" },
  op_result: { returncode: 0 },
};

/** Four tx mocks recording call order (success form; individual cases override as needed). */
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
      const journal = txJournalFixture("proposed", [TX_STEP]);
      return { ok: true, journal, step: TX_STEP, beforeState: TX_STEP.before_state, afterState: TX_STEP.after_state };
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

function txTranslate(command: string, args: string[]) {
  return async () => JSON.stringify({
    command,
    args,
    explanation: "Apply desired_state to a user-scope service",
  });
}

const txConfig = () => ({
  provider: "openai" as const,
  apiKey: "test-key",
  model: "gpt-4o-mini",
  baseUrl: "https://api.openai.com/v1",
});

Deno.test("Copilot Main - tx L0 happy path: begin -> propose -> preview -> 'y' -> apply, no shell exec", async () => {
  setup();
  const tx = makeTxMocks();
  let shellExecCalls = 0;
  const inputs = ["y"];
  const mockStdinReader = async (_prompt?: string) => inputs.shift() ?? null;

  const code = await runCopilot({
    query: "start the nginx user service",
    isTerminal: true,
    stdout: mockStdout,
    stderr: mockStderr,
    stdinReader: mockStdinReader,
    translateFn: txTranslate("tx.apply", ["nginx", "started"]),
    execFn: async () => {
      shellExecCalls++;
      return { stdout: "", stderr: "", returncode: 0, error: null };
    },
    recordAuditFn: mockRecordAudit,
    readConfigFn: txConfig,
    txBeginFn: tx.txBeginFn,
    txProposeFn: tx.txProposeFn,
    txPreviewFn: tx.txPreviewFn,
    txApplyFn: tx.txApplyFn,
  });

  expect(code).toBe(0);
  // Strict call order: begin first (execTxPropose does not auto-begin), propose/preview before y, apply last
  expect(tx.calls).toEqual(["begin", "propose", "preview", "apply"]);
  expect(shellExecCalls).toBe(0); // Tx channel never uses execAllowlisted

  const allStdout = stdoutChunks.join("");
  // The preview's before -> after diff is shown before the confirmation prompt
  expect(allStdout).toContain(`Planned changes (transaction ${TX_ID}`);
  expect(allStdout).toContain("step 1 [service.set]");
  expect(allStdout).toContain('{"ActiveState":"inactive"} -> {"ActiveState":"active"}');
  expect(allStdout).toContain(`Transaction ${TX_ID} applied`);

  // Audit chain: translate (with tx_kind) -> tx_propose -> tx_apply (auto:false = explicit y)
  const translateLog = auditLogs.find((l) => l.tool === "copilot_translate");
  expect(translateLog?.args.risk_level).toBe("safe");
  expect(translateLog?.args.tx_kind).toBe("tx_apply");
  const proposeLog = auditLogs.find((l) => l.tool === "copilot_tx_propose");
  expect(proposeLog?.outcome).toBe("success");
  expect(proposeLog?.args.tx_id).toBe(TX_ID);
  expect(proposeLog?.args.adapter).toBe("service.set");
  expect(proposeLog?.args.target).toBe("nginx");
  expect(proposeLog?.args.desired_state).toBe("started");
  const applyLog = auditLogs.find((l) => l.tool === "copilot_tx_apply");
  expect(applyLog?.outcome).toBe("success");
  expect(applyLog?.args.auto).toBe(false);
  // The shell channel's copilot_confirm never appears in a tx turn
  expect(auditLogs.some((l) => l.tool === "copilot_confirm")).toBe(false);
});

Deno.test("Copilot Main - tx L0 user says 'n': proposal dropped, apply never called, copilot_tx_reject with 'user denied tx'", async () => {
  setup();
  const tx = makeTxMocks();
  const inputs = ["n"];
  const mockStdinReader = async (_prompt?: string) => inputs.shift() ?? null;

  const code = await runCopilot({
    query: "start nginx",
    isTerminal: true,
    stdout: mockStdout,
    stderr: mockStderr,
    stdinReader: mockStdinReader,
    translateFn: txTranslate("tx.apply", ["nginx", "started"]),
    execFn: async () => ({ stdout: "", stderr: "", returncode: 0, error: null }),
    recordAuditFn: mockRecordAudit,
    readConfigFn: txConfig,
    txBeginFn: tx.txBeginFn,
    txProposeFn: tx.txProposeFn,
    txPreviewFn: tx.txPreviewFn,
    txApplyFn: tx.txApplyFn,
  });

  expect(code).toBe(0);
  // begin/propose/preview already happened (snapshots only, no side effects); apply never called
  expect(tx.calls).toEqual(["begin", "propose", "preview"]);
  const rejectLog = auditLogs.find((l) => l.tool === "copilot_tx_reject");
  expect(rejectLog?.outcome).toBe("denied");
  expect(rejectLog?.args.reason).toBe("user denied tx");
  expect(rejectLog?.args.tx_id).toBe(TX_ID);
  expect(auditLogs.some((l) => l.tool === "copilot_tx_apply")).toBe(false);
  expect(stdoutChunks.join("")).toContain("Transaction dropped");
});

Deno.test("Copilot Main - tx L1 (restarted -> caution) display-only: no begin/propose/apply, no prompt", async () => {
  setup();
  const tx = makeTxMocks();
  let readLineCalls = 0;

  const code = await runCopilot({
    query: "restart nginx",
    isTerminal: true,
    stdout: mockStdout,
    stderr: mockStderr,
    stdinReader: async () => {
      readLineCalls++;
      return "y";
    },
    translateFn: txTranslate("tx.apply", ["nginx", "restarted"]),
    execFn: async () => ({ stdout: "", stderr: "", returncode: 0, error: null }),
    recordAuditFn: mockRecordAudit,
    readConfigFn: txConfig,
    txBeginFn: tx.txBeginFn,
    txProposeFn: tx.txProposeFn,
    txPreviewFn: tx.txPreviewFn,
    txApplyFn: tx.txApplyFn,
  });

  expect(code).toBe(0);
  expect(readLineCalls).toBe(0);
  expect(tx.calls).toEqual([]); // L1 never enters the tx execution channel (not even begin)

  const allStdout = stdoutChunks.join("");
  expect(allStdout).toContain("⚠");
  expect(allStdout).toContain("→ tx.apply nginx restarted");
  expect(allStdout).toContain("Please run this command in your terminal");

  const rejectLog = auditLogs.find((l) => l.tool === "copilot_reject");
  expect(rejectLog?.outcome).toBe("denied");
  expect(rejectLog?.args.risk).toBe("caution");
  expect(rejectLog?.args.tx_kind).toBe("tx_apply");
  expect(rejectLog?.args.target).toBe("nginx");
  expect(rejectLog?.args.desired_state).toBe("restarted");
});

Deno.test("Copilot Main - tx L2 (reload -> danger) display-only: danger banner + reason, apply never reachable", async () => {
  setup();
  const tx = makeTxMocks();

  const code = await runCopilot({
    query: "reload nginx",
    isTerminal: true,
    stdout: mockStdout,
    stderr: mockStderr,
    stdinReader: async () => "y",
    translateFn: txTranslate("tx.apply", ["nginx", "reload"]),
    execFn: async () => ({ stdout: "", stderr: "", returncode: 0, error: null }),
    recordAuditFn: mockRecordAudit,
    readConfigFn: txConfig,
    txBeginFn: tx.txBeginFn,
    txProposeFn: tx.txProposeFn,
    txPreviewFn: tx.txPreviewFn,
    txApplyFn: tx.txApplyFn,
  });

  expect(code).toBe(0);
  expect(tx.calls).toEqual([]);

  const allStdout = stdoutChunks.join("");
  expect(allStdout).toContain("🚨");
  expect(allStdout).toContain("Reason:");
  // danger borrows risk.pattern.shutdown copy (reload interrupts in-flight services)
  expect(allStdout).toContain("Shutdown/reboot; interrupts all sessions");

  const rejectLog = auditLogs.find((l) => l.tool === "copilot_reject");
  expect(rejectLog?.args.risk).toBe("danger");
  expect(rejectLog?.args.reason).toBe("risk.pattern.shutdown");
  expect(auditLogs.some((l) => l.tool === "copilot_tx_apply" || l.tool === "copilot_tx_propose")).toBe(false);
});

Deno.test("Copilot Main - tx_rollback (caution) for an unknown tx-id is display-only, no CLI spawn, structured hint, no stack", async () => {
  setup();
  const tx = makeTxMocks();

  const code = await runCopilot({
    query: "rollback transaction deadbeefdeadbeef01",
    isTerminal: true,
    stdout: mockStdout,
    stderr: mockStderr,
    stdinReader: async () => "y",
    translateFn: txTranslate("tx.rollback", ["deadbeefdeadbeef01"]),
    execFn: async () => ({ stdout: "", stderr: "", returncode: 0, error: null }),
    recordAuditFn: mockRecordAudit,
    readConfigFn: txConfig,
    txBeginFn: tx.txBeginFn,
    txProposeFn: tx.txProposeFn,
    txPreviewFn: tx.txPreviewFn,
    txApplyFn: tx.txApplyFn,
  });

  // Current shape: rollback tiers caution -> display path; copilot does not
  // even spawn daedalus-tx ("transaction not found" is unreachable on the v1
  // channel), so users get a manual execution hint rather than a stack trace.
  expect(code).toBe(0);
  expect(tx.calls).toEqual([]);
  const allOutput = stdoutChunks.join("") + stderrChunks.join("");
  expect(allOutput).not.toContain("    at ");
  const rejectLog = auditLogs.find((l) => l.tool === "copilot_reject");
  expect(rejectLog?.args.tx_kind).toBe("tx_rollback");
  expect(rejectLog?.args.target).toBe("deadbeefdeadbeef01");
});

Deno.test("Copilot Main - tx proposal with empty target fails closed before begin (zero spawn, exit 126)", async () => {
  setup();
  const tx = makeTxMocks();

  const code = await runCopilot({
    query: "apply something",
    isTerminal: true,
    stdout: mockStdout,
    stderr: mockStderr,
    stdinReader: async () => "y",
    // args missing target: classifyTxProposal throws "target is empty" (asserted literal)
    translateFn: txTranslate("tx.apply", []),
    execFn: async () => ({ stdout: "", stderr: "", returncode: 0, error: null }),
    recordAuditFn: mockRecordAudit,
    readConfigFn: txConfig,
    txBeginFn: tx.txBeginFn,
    txProposeFn: tx.txProposeFn,
    txPreviewFn: tx.txPreviewFn,
    txApplyFn: tx.txApplyFn,
  });

  expect(code).toBe(126);
  expect(tx.calls).toEqual([]); // Classification precedes begin: begin is never called
  expect(stderrChunks.join("")).toContain("classifyTxProposal: target is empty");
  const rejectLog = auditLogs.find((l) => l.tool === "copilot_reject");
  expect(rejectLog?.outcome).toBe("denied");
});

Deno.test("Copilot Main - tx apply structured failure renders i18n error (no stack trace), audits copilot_error, exits 1", async () => {
  setup();
  const tx = makeTxMocks();
  tx.txApplyFn = async (_txId: string): Promise<TxApplyOutcome> => {
    tx.calls.push("apply");
    return {
      ok: false,
      kind: "tx_runtime_error",
      returncode: 1,
      error: "step 1 failed: systemctl exit 1",
      stderr: "",
    };
  };

  const code = await runCopilot({
    query: "start nginx",
    isTerminal: true,
    stdout: mockStdout,
    stderr: mockStderr,
    stdinReader: async () => "y",
    translateFn: txTranslate("tx.apply", ["nginx", "started"]),
    execFn: async () => ({ stdout: "", stderr: "", returncode: 0, error: null }),
    recordAuditFn: mockRecordAudit,
    readConfigFn: txConfig,
    txBeginFn: tx.txBeginFn,
    txProposeFn: tx.txProposeFn,
    txPreviewFn: tx.txPreviewFn,
    txApplyFn: tx.txApplyFn,
  });

  expect(code).toBe(1);
  expect(tx.calls).toEqual(["begin", "propose", "preview", "apply"]);
  const stderr = stderrChunks.join("");
  // TxFailure's error field renders via t("tx.error.run"); never a stack trace
  expect(stderr).toContain("Transaction step apply failed: step 1 failed: systemctl exit 1");
  expect(stderr).not.toContain("    at ");
  // Success copy "Transaction <id> applied" must never appear (the preview
  // header's "applied only after your confirmation" is a substring trap; assert
  // the full sentence)
  expect(stdoutChunks.join("")).not.toContain(`Transaction ${TX_ID} applied`);
  const errLog = auditLogs.find((l) => l.tool === "copilot_error");
  expect(errLog?.args.stage).toBe("apply");
  expect(errLog?.args.tx_id).toBe(TX_ID);
});

Deno.test("Copilot Main - defaultTxBegin spawns DAEDALUS_TX_BIN fake binary (real process) and parses tx_id per stdout contract", async () => {
  // Real fake binary (same idea as TX_FIXTURE; one-line JSON for begin is
  // enough): verify process-boundary fidelity of the begin chain -- argv passed
  // through + single-escaped JSON parsed once.
  const dir = await Deno.makeTempDir({ prefix: "t27-txbegin-" });
  const okBin = `${dir}/tx-ok`;
  await Deno.writeTextFile(okBin, `#!/bin/sh\necho '{"tx_id":"${TX_ID}"}'\n`);
  await Deno.chmod(okBin, 0o755);
  const badBin = `${dir}/tx-bad`;
  await Deno.writeTextFile(badBin, `#!/bin/sh\necho '{"error":"no tx dir available"}'\nexit 1\n`);
  await Deno.chmod(badBin, 0o755);

  try {
    Deno.env.set("DAEDALUS_TX_BIN", okBin);
    const ok = await defaultTxBegin();
    expect(ok.ok).toBe(true);
    if (ok.ok) expect(ok.txId).toBe(TX_ID);

    Deno.env.set("DAEDALUS_TX_BIN", badBin);
    const bad = await defaultTxBegin();
    expect(bad.ok).toBe(false);
    if (!bad.ok) {
      // Failure contract: non-zero exit also emits {"error":...}; prefer document text (never throws)
      expect(bad.error).toContain("no tx dir available");
    }
  } finally {
    Deno.env.delete("DAEDALUS_TX_BIN");
    await Deno.remove(dir, { recursive: true });
  }
});

// ═══════════════════════════════════════════════════════════════════════════
// package-domain tx channel wiring ("package <name>" -> package.set adapter)
// Same mock/stub style as service.set; adds captured propose args to pin bare
// name routing (no "package " prefix) and the shared tx.preview.diff pipeline.
// Tiering is pinned by policy.test.ts; here we verify routing only.
// ═══════════════════════════════════════════════════════════════════════════

// package.set step fixture: key shape matches daedalus-tx side
// packageSetBefore/After JSON (before = installed/version, after = name/desired_state/verb).
const TX_PKG_STEP: TxStep = {
  index: 1,
  adapter: "package.set",
  args: { name: "htop", desired_state: "present" },
  before_state: { installed: false, version: "" },
  after_state: { name: "htop", desired_state: "present", verb: "install" },
  op_result: { returncode: 0 },
};

/** Package-flavor tx mock group: records call order + captures propose args (for adapter/args assertions). */
function makePkgTxMocks() {
  const calls: string[] = [];
  const proposeCalls: Array<{ txId: string; adapter: string; args: unknown }> = [];
  return {
    calls,
    proposeCalls,
    txBeginFn: async () => {
      calls.push("begin");
      return { ok: true, txId: TX_ID } as const;
    },
    txProposeFn: async (txId: string, adapter: string, args: unknown): Promise<TxProposeOutcome> => {
      calls.push("propose");
      proposeCalls.push({ txId, adapter, args });
      const journal = txJournalFixture("proposed", [TX_PKG_STEP]);
      return { ok: true, journal, step: TX_PKG_STEP, beforeState: TX_PKG_STEP.before_state, afterState: TX_PKG_STEP.after_state };
    },
    txPreviewFn: async (_txId: string): Promise<TxPreviewOutcome> => {
      calls.push("preview");
      return {
        ok: true,
        journal: txJournalFixture("proposed", [TX_PKG_STEP]),
        diff: [{
          index: 1,
          adapter: "package.set",
          args: TX_PKG_STEP.args,
          beforeState: TX_PKG_STEP.before_state,
          afterState: TX_PKG_STEP.after_state,
        }],
      };
    },
    txApplyFn: async (_txId: string): Promise<TxApplyOutcome> => {
      calls.push("apply");
      return { ok: true, journal: txJournalFixture("applied", [TX_PKG_STEP]), opResults: [{ returncode: 0 }] };
    },
  };
}

Deno.test("Copilot Main - tx_propose package target routes package.set adapter with bare-name args (success)", async () => {
  setup();
  const tx = makePkgTxMocks();
  const inputs = ["y"];

  const code = await runCopilot({
    query: "propose installing htop",
    isTerminal: true,
    stdout: mockStdout,
    stderr: mockStderr,
    stdinReader: async () => inputs.shift() ?? null,
    // Package-domain proposal: args[0] = "package <name>" (detectTxIntent passes it through verbatim to the classifier)
    translateFn: txTranslate("tx.propose", ["package htop", "present"]),
    execFn: async () => ({ stdout: "", stderr: "", returncode: 0, error: null }),
    recordAuditFn: mockRecordAudit,
    readConfigFn: txConfig,
    txBeginFn: tx.txBeginFn,
    txProposeFn: tx.txProposeFn,
    txPreviewFn: tx.txPreviewFn,
    txApplyFn: tx.txApplyFn,
  });

  expect(code).toBe(0);
  expect(tx.calls).toEqual(["begin", "propose", "preview", "apply"]);

  // Pin propose arg routing: package.set adapter + args is exactly the bare-name pair;
  // the "package htop" prefixed form never enters daedalus-tx's args JSON
  expect(tx.proposeCalls.length).toBe(1);
  expect(tx.proposeCalls[0].txId).toBe(TX_ID);
  expect(tx.proposeCalls[0].adapter).toBe("package.set");
  expect(tx.proposeCalls[0].args).toEqual({ name: "htop", desired_state: "present" });

  // Audit chain: a successful copilot_tx_propose entry carries the routed
  // adapter and verbatim target (target keeps the domain prefix for chain
  // search, args takes the bare name -- each form in its place)
  const proposeLog = auditLogs.find((l) => l.tool === "copilot_tx_propose");
  expect(proposeLog?.outcome).toBe("success");
  expect(proposeLog?.args.adapter).toBe("package.set");
  expect(proposeLog?.args.target).toBe("package htop");
  expect(proposeLog?.args.desired_state).toBe("present");
  const applyLog = auditLogs.find((l) => l.tool === "copilot_tx_apply");
  expect(applyLog?.outcome).toBe("success");
});

Deno.test("Copilot Main - tx_apply package present enters apply channel; preview renders package before/after", async () => {
  setup();
  const tx = makePkgTxMocks();
  let shellExecCalls = 0;
  const inputs = ["y"];

  const code = await runCopilot({
    query: "install htop",
    isTerminal: true,
    stdout: mockStdout,
    stderr: mockStderr,
    stdinReader: async () => inputs.shift() ?? null,
    translateFn: txTranslate("tx.apply", ["package htop", "present"]),
    execFn: async () => {
      shellExecCalls++;
      return { stdout: "", stderr: "", returncode: 0, error: null };
    },
    recordAuditFn: mockRecordAudit,
    readConfigFn: txConfig,
    txBeginFn: tx.txBeginFn,
    txProposeFn: tx.txProposeFn,
    txPreviewFn: tx.txPreviewFn,
    txApplyFn: tx.txApplyFn,
  });

  expect(code).toBe(0);
  expect(tx.calls).toEqual(["begin", "propose", "preview", "apply"]);
  expect(shellExecCalls).toBe(0); // L0 tx uses the tx channel, never execAllowlisted
  expect(tx.proposeCalls[0].adapter).toBe("package.set");
  expect(tx.proposeCalls[0].args).toEqual({ name: "htop", desired_state: "present" });

  // Preview rendering uses the same pipeline as service.set: args + before
  // (installed/version) + after (name/desired_state/verb) come field by field
  // from the tx journal step and render as raw JSON
  const allStdout = stdoutChunks.join("");
  expect(allStdout).toContain(`Planned changes (transaction ${TX_ID}`);
  expect(allStdout).toContain("step 1 [package.set]");
  expect(allStdout).toContain('args={"name":"htop","desired_state":"present"}');
  expect(allStdout).toContain(
    '{"installed":false,"version":""} -> {"name":"htop","desired_state":"present","verb":"install"}',
  );
  expect(allStdout).toContain(`Transaction ${TX_ID} applied`);

  const applyLog = auditLogs.find((l) => l.tool === "copilot_tx_apply");
  expect(applyLog?.outcome).toBe("success");
  expect(applyLog?.args.auto).toBe(false); // Explicit y authorization
  // The shell channel's copilot_confirm never appears in a tx turn
  expect(auditLogs.some((l) => l.tool === "copilot_confirm")).toBe(false);
});

Deno.test("Copilot Main - tx_apply package latest is L1 caution: display-only, never enters propose/apply", async () => {
  setup();
  const tx = makePkgTxMocks();
  let readLineCalls = 0;

  const code = await runCopilot({
    query: "upgrade htop to latest",
    isTerminal: true,
    stdout: mockStdout,
    stderr: mockStderr,
    stdinReader: async () => {
      readLineCalls++;
      return "y";
    },
    // latest depends on dnf repo metadata -> caution tier -> display branch; L1 never applies
    translateFn: txTranslate("tx.apply", ["package htop", "latest"]),
    execFn: async () => ({ stdout: "", stderr: "", returncode: 0, error: null }),
    recordAuditFn: mockRecordAudit,
    readConfigFn: txConfig,
    txBeginFn: tx.txBeginFn,
    txProposeFn: tx.txProposeFn,
    txPreviewFn: tx.txPreviewFn,
    txApplyFn: tx.txApplyFn,
  });

  expect(code).toBe(0);
  expect(readLineCalls).toBe(0);
  expect(tx.calls).toEqual([]); // Not even begin is called
  expect(tx.proposeCalls).toEqual([]);

  const allStdout = stdoutChunks.join("");
  expect(allStdout).toContain("⚠");
  expect(allStdout).toContain("→ tx.apply package htop latest");
  expect(allStdout).toContain("Please run this command in your terminal");

  const rejectLog = auditLogs.find((l) => l.tool === "copilot_reject");
  expect(rejectLog?.outcome).toBe("denied");
  expect(rejectLog?.args.risk).toBe("caution");
  expect(rejectLog?.args.tx_kind).toBe("tx_apply");
  expect(rejectLog?.args.target).toBe("package htop");
  expect(rejectLog?.args.desired_state).toBe("latest");
});

// State memory injection runQueryTurn test group
// Covers: (1) non-empty summary -> system-prompt block + revise history[0];
// (2) read failure -> visible stderr, no audit, translation proceeds; (3)
// empty/missing state -> fallback copy never pollutes the prompt. Direct
// readStateSummary tests pin the real file parsing chain.

const stateConfig = () => ({
  provider: "openai" as const,
  apiKey: "test-key",
  model: "gpt-4o-mini",
  baseUrl: "https://api.openai.com/v1",
});

function makeStateEntry(
  name: string,
  activeState: string,
  observedAt: string,
  extra: Record<string, string> = {},
): StateSummaryEntry {
  return {
    name,
    observedAt,
    desiredState: "",
    properties: { ActiveState: activeState, ...extra },
  };
}

function stateSummaryOf(entries: StateSummaryEntry[], errors: string[] = []): StateSummary {
  return { entries, text: formatStateSummary(entries), errors };
}

Deno.test("Copilot Main - TestRunQueryTurn_StateInjection: state summary appended to system prompt before translate", async () => {
  await initI18n();
  setup();
  let capturedSystemContext: string | undefined;
  let capturedQuery = "";

  const entries = [
    makeStateEntry("sshd.service", "active", "2026-09-07T02:00:00Z", {
      SubState: "running",
      LoadState: "loaded", // Not in the curated three-property subset; must never appear in summary lines
    }),
    makeStateEntry("crond.service", "inactive", "2026-09-07T02:10:00Z"),
  ];

  const code = await runCopilot({
    query: "show disk usage",
    isTerminal: true,
    dryRun: true,
    stdout: mockStdout,
    stderr: mockStderr,
    translateFn: async (_q: string, _o?: unknown, systemContext?: string) => {
      capturedQuery = _q;
      capturedSystemContext = systemContext;
      return JSON.stringify({ command: "df", args: ["-h"], explanation: "Show disk usage" });
    },
    recordAuditFn: mockRecordAudit,
    readConfigFn: stateConfig,
    readStateFn: async () => stateSummaryOf(entries),
  });

  expect(code).toBe(0);
  // The raw user query never mixes in state data (injection only via the appended system-prompt block)
  expect(capturedQuery).toBe("show disk usage");
  // Injected content = formatStateSummary output, byte-for-byte identical
  expect(capturedSystemContext).toBe(formatStateSummary(entries));
  const block = capturedSystemContext ?? "";
  // Block marker (matches en_US state.summary.header copy; pins the token case-insensitively)
  expect(block.toLowerCase()).toContain("known state");
  expect(block).toContain("sshd.service: ActiveState=active, SubState=running (observed 2026-09-07T02:00:00Z)");
  expect(block).toContain("crond.service: ActiveState=inactive");
  expect(block).not.toContain("LoadState");
  // Fallback copy never mixes into a non-empty summary
  expect(block).not.toContain("No service state recorded yet.");
  // dry-run finishes normally + state reads produce zero audit (contract: neither NotFound nor PermissionDenied writes audit events)
  expect(stdoutChunks.join("")).toContain("[dry-run] Proposed command");
  expect(auditLogs.some((l) => l.tool.includes("state"))).toBe(false);
  expect(stderrChunks.join("")).toBe("");
});

Deno.test("Copilot Main - TestRunQueryTurn_StateInjection_ReviseHistory: revise loop system message carries the same state block", async () => {
  await initI18n();
  setup();
  let capturedHistory: Array<{ role: string; content: string }> = [];

  const entries = [makeStateEntry("nginx.service", "active", "2026-09-07T03:00:00Z")];
  const block = formatStateSummary(entries);

  // Flow: propose df -h -> [n] feedback -> revise (captures history) -> new proposal free -m -> [y] executes
  const inputs = ["n", "use mem info instead", "y"];
  const code = await runCopilot({
    query: "check memory",
    isTerminal: true,
    interactive: true,
    stdout: mockStdout,
    stderr: mockStderr,
    stdinReader: async () => inputs.shift() ?? null,
    translateFn: async () => JSON.stringify({ command: "df", args: ["-h"], explanation: "Show disk usage" }),
    reviseFn: async (history: Array<{ role: "system" | "user" | "assistant"; content: string }>) => {
      capturedHistory = history;
      return JSON.stringify({ command: "free", args: ["-m"], explanation: "Show memory" });
    },
    execFn: async () => ({ stdout: "ok\n", stderr: "", returncode: 0, error: null }),
    recordAuditFn: mockRecordAudit,
    readConfigFn: stateConfig,
    readStateFn: async () => stateSummaryOf(entries),
  });

  expect(code).toBe(0);
  // Revision-round system message = base prompt + the same KNOWN STATE block as the first translate
  expect(capturedHistory.length).toBeGreaterThanOrEqual(1);
  expect(capturedHistory[0].role).toBe("system");
  expect(capturedHistory[0].content).toContain(block);
  expect(capturedHistory[0].content).toContain("nginx.service: ActiveState=active");
});

Deno.test("Copilot Main - TestRunQueryTurn_StateReadFailure: permission-denied paths print stderr + continue, prompt unpolluted, zero audit", async () => {
  await initI18n();
  setup();
  let capturedSystemContext: string | undefined = "sentinel-not-called";

  const code = await runCopilot({
    query: "show uptime",
    isTerminal: true,
    dryRun: true,
    stdout: mockStdout,
    stderr: mockStderr,
    translateFn: async (_q: string, _o?: unknown, systemContext?: string) => {
      capturedSystemContext = systemContext;
      return JSON.stringify({ command: "uptime", args: [], explanation: "Show uptime" });
    },
    recordAuditFn: mockRecordAudit,
    readConfigFn: stateConfig,
    // Emulate readStateSummary's real degraded shape: empty entries + fallback text + errors path list
    readStateFn: async () => ({
      entries: [],
      text: "No service state recorded yet.",
      errors: ["/var/lib/daedalus/state.jsonl"],
    }),
  });

  // Graceful degradation: exit code stays 0 and LLM translation proceeds
  expect(code).toBe(0);
  // Config-time visibility: pin the exact en_US state.summary.error copy
  expect(stderrChunks.join("")).toContain(
    "copilot: state read permission denied: /var/lib/daedalus/state.jsonl",
  );
  // Failure state never injects fallback copy into the prompt
  expect(capturedSystemContext).toBeUndefined();
  // Translation events are audited as usual; state reads themselves write zero audit entries
  expect(auditLogs.some((l) => l.tool === "copilot_translate")).toBe(true);
  expect(auditLogs.some((l) => l.tool.includes("state"))).toBe(false);
});

Deno.test("Copilot Main - TestRunQueryTurn_EmptyState: no entries means no prompt pollution (fallback text never injected)", async () => {
  await initI18n();
  setup();
  let capturedSystemContext: string | undefined = "sentinel-not-called";

  const code = await runCopilot({
    query: "list files",
    isTerminal: true,
    dryRun: true,
    stdout: mockStdout,
    stderr: mockStderr,
    translateFn: async (_q: string, _o?: unknown, systemContext?: string) => {
      capturedSystemContext = systemContext;
      return JSON.stringify({ command: "ls", args: [], explanation: "List files" });
    },
    recordAuditFn: mockRecordAudit,
    readConfigFn: stateConfig,
    // Normal empty cache: text is fallback copy but entries length is 0 -> not injected
    readStateFn: async () => ({
      entries: [],
      text: "No service state recorded yet.",
      errors: [],
    }),
  });

  expect(code).toBe(0);
  expect(capturedSystemContext).toBeUndefined();
  expect(stderrChunks.join("")).toBe("");
  expect(stdoutChunks.join("")).toContain("[dry-run] Proposed command");
});

// Direct readStateSummary tests pin the real file read chain (candidate
// resolution, tolerant JSONL, newest-wins, kind filter, error classes);
// temp dirs are removed and real /var/lib/daedalus or $HOME are never touched.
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

Deno.test("readStateSummary - parses real state.jsonl: service-only, newest-wins, bad lines skipped, deterministic sort", async () => {
  await initI18n();
  const dir = await Deno.makeTempDir({ prefix: "t28-state-" });
  const file = `${dir}/state.jsonl`;
  const lines = [
    // Old sshd observation (will be superseded by the later sshd line in the same file)
    JSON.stringify({ kind: "service", name: "sshd.service", observed_at: "2026-09-06T10:00:00Z", payload: { kind: "service", name: "sshd.service", desired_state: "", properties: { ActiveState: "inactive", SubState: "dead" } } }),
    // Bad line: invalid JSON (TS mirror of Go Read tolerance; silently skipped)
    "{ broken json",
    // Non-service entry: kind=package filtered out
    JSON.stringify({ kind: "package", name: "bash", observed_at: "2026-09-06T11:00:00Z", payload: { kind: "package", name: "bash", desired_state: "", properties: {} } }),
    // Single nginx entry
    JSON.stringify({ kind: "service", name: "nginx.service", observed_at: "2026-09-06T12:00:00Z", payload: { kind: "service", name: "nginx.service", desired_state: "", properties: { ActiveState: "active", SubState: "running", UnitFileState: "enabled" } } }),
    // Non-object line (array) -> silently skipped
    "[1,2,3]",
    // New sshd observation: later write is newer
    JSON.stringify({ kind: "service", name: "sshd.service", observed_at: "2026-09-07T02:00:00Z", payload: { kind: "service", name: "sshd.service", desired_state: "", properties: { ActiveState: "active", SubState: "running" } } }),
  ];
  await Deno.writeTextFile(file, lines.join("\n") + "\n");

  await withStateEnv(file, async () => {
    const summary = await readStateSummary();
    expect(summary.errors).toEqual([]);
    // Kind filter + newest-wins: exactly sshd + nginx, sorted by name ascending
    expect(summary.entries.map((e) => e.name)).toEqual(["nginx.service", "sshd.service"]);
    const sshd = summary.entries[1];
    expect(sshd.observedAt).toBe("2026-09-07T02:00:00Z"); // Later-written line wins
    expect(sshd.properties.ActiveState).toBe("active");
    expect(sshd.properties.SubState).toBe("running");
    const nginx = summary.entries[0];
    expect(nginx.properties.UnitFileState).toBe("enabled");
    // text = appended block: header + two lines; bad lines/non-service never leak
    expect(summary.text).toContain("nginx.service: ActiveState=active, SubState=running, UnitFileState=enabled");
    expect(summary.text).toContain("sshd.service: ActiveState=active, SubState=running (observed 2026-09-07T02:00:00Z)");
    expect(summary.text).not.toContain("bash");
    expect(summary.text).not.toContain("2026-09-06T10:00:00Z"); // Old observation does not reappear
  });

  await Deno.remove(dir, { recursive: true });
});

Deno.test("readStateSummary - missing file degrades silently (NotFound = v1 normal state, no error entries)", async () => {
  await initI18n();
  const dir = await Deno.makeTempDir({ prefix: "t28-missing-" });
  await withStateEnv(`${dir}/no-such-state.jsonl`, async () => {
    const summary = await readStateSummary();
    expect(summary.entries).toEqual([]);
    expect(summary.errors).toEqual([]); // NotFound is silent, not recorded in errors
    // Fallback copy lands in text (rendered from state.summary.empty by
    // formatStateSummary); injection is decided by the caller via entries.length
    // (runQueryTurn is tested to never inject it)
    expect(summary.text).toBe("No service state recorded yet.");
  });
  await Deno.remove(dir, { recursive: true });
});

Deno.test("readStateSummary - PermissionDenied is classified into errors (never throws, developer-visible)", async () => {
  await initI18n();
  // DAC is always bypassed under root (EACCES not reproducible); skip like Go-side dirs/state tests
  if (typeof (Deno as any).euid === "function" && (Deno as any).euid() === 0) {
    return;
  }
  const dir = await Deno.makeTempDir({ prefix: "t28-denied-" });
  const file = `${dir}/state.jsonl`;
  await Deno.writeTextFile(file, "whatever\n");
  await Deno.chmod(file, 0o000);

  await withStateEnv(file, async () => {
    let summary: StateSummary | null = null;
    let threw = false;
    try {
      summary = await readStateSummary();
    } catch {
      threw = true;
    }
    await Deno.chmod(file, 0o644); // Restore permissions before asserting/cleanup; never throwing is the contract
    expect(threw).toBe(false);
    expect(summary).not.toBeNull();
    expect(summary!.errors).toEqual([file]); // Only candidate denied -> record path and continue
    expect(summary!.entries).toEqual([]);
    expect(summary!.text).toBe("No service state recorded yet.");
  });

  await Deno.remove(dir, { recursive: true });
});

// Domain-classification equivalence contract (zero production changes)
// Classifier: /^package\s+\S+$/ -> tx_apply + present -> safe. Router:
// /^package\s+(\S+)$/ -> proposeCalls[0].adapter === "package.set".
// Equivalence (iff): classifyTxProposal(...).level === "safe" <=> package.set.
// Rows 1/2/6 are true on both sides; rows 3/4/5 (bare name, no name, multiple
// words) are caution/service.set, false on both sides. Failures rethrow with
// row.target to pinpoint the diverging row.
Deno.test("Copilot Main - review M-2: package 域判定等价契约 (classifier ⇔ router 双写正则锁步)", async () => {
  // Sample table = six frozen rows (covering leading/trailing blanks, missing name, multiple words)
  const rows: Array<{ target: string }> = [
    { target: "package htop" },
    { target: "package python3.11" },
    { target: "htop" },
    { target: "package" },
    { target: "package a b" },
    { target: "  package htop  " },
  ];

  for (const { target } of rows) {
    // (1) Classifier observation: call policy.ts classifyTxProposal directly
    //     (imported at the top of this file for this contract). tx_apply + present:
    //     package domain -> safe; service domain + present (not started/stopped) -> caution.
    const classifierSafe = classifyTxProposal("tx_apply", target, "present").level === "safe";

    // (2) Router observation: reuse the existing makePkgTxMocks/txTranslate
    //     harness to run one runCopilot and read proposeCalls[0].adapter.
    //     Note: caution-classified samples (3/4/5) are intercepted by the display
    //     path before runTxTurn and never even begin -> proposeCalls stays empty
    //     and routedPackage is false, matching the classifier's false side. This
    //     is just "router does not set service.set"; no real service.set tx runs.
    setup();
    const tx = makePkgTxMocks();
    const inputs = ["y"];
    const code = await runCopilot({
      query: `apply package target ${JSON.stringify(target)}`,
      isTerminal: true,
      stdout: mockStdout,
      stderr: mockStderr,
      stdinReader: async () => inputs.shift() ?? null,
      translateFn: txTranslate("tx.apply", [target, "present"]),
      execFn: async () => ({ stdout: "", stderr: "", returncode: 0, error: null }),
      recordAuditFn: mockRecordAudit,
      readConfigFn: txConfig,
      txBeginFn: tx.txBeginFn,
      txProposeFn: tx.txProposeFn,
      txPreviewFn: tx.txPreviewFn,
      txApplyFn: tx.txApplyFn,
    });
    expect(code).toBe(0);
    const routedPackage = tx.proposeCalls[0]?.adapter === "package.set";

    // Guard: a row entering the tx channel must propose exactly once (prevents routing ambiguity or multi-step drift)
    if (classifierSafe) {
      expect(tx.proposeCalls.length).toBe(1);
    }

    // (3) Bidirectional iff assertion: safe <=> package.set. On failure rethrow with target to locate the row.
    if (classifierSafe !== routedPackage) {
      const detail = `target=${JSON.stringify(target)} classifierSafe=${classifierSafe} routedPackage=${routedPackage} adapters=${JSON.stringify(tx.proposeCalls.map((c) => c.adapter))}`;
      try {
        expect(classifierSafe === routedPackage).toBe(true);
      } catch (err) {
        throw new Error(`review M-2 域判定等价契约分叉: ${detail}\n  ${err instanceof Error ? err.message : String(err)}`);
      }
    }

    // (4) Directional halves (stronger, non-vacuous):
    //    - classifier safe -> router must be package.set (never service.set)
    //    - router package.set -> classifier must be safe (never "caution but routed package")
    if (classifierSafe) {
      expect(routedPackage).toBe(true);
    }
    if (routedPackage) {
      expect(classifierSafe).toBe(true);
    }
  }
});

// #190: config errors (missing LLM key) are unmet preconditions -> repo convention rc=2, not runtime failure rc=1.
Deno.test("Copilot Main - missing LLM key is a precondition failure (rc=2) with config error message", async () => {
  setup();
  let translateCalled = false;

  const code = await runCopilot({
    query: "show os version",
    isTerminal: false,
    stdout: mockStdout,
    stderr: mockStderr,
    translateFn: async () => {
      translateCalled = true;
      return "";
    },
    recordAuditFn: mockRecordAudit,
    readConfigFn: () => {
      throw new Error(
        "missing LLM API key. Set DAEDALUS_LLM_API_KEY or configure ~/.config/daedalus/copilot.json",
      );
    },
    resolveAuditPathFn: () => "/tmp/test-audit.jsonl",
  });

  expect(code).toBe(2);
  expect(translateCalled).toBe(false);
  const stderr = stderrChunks.join("");
  expect(stderr).toContain("Configuration error:");
  expect(stderr).toContain("missing LLM API key");
  expect(auditLogs.some((l) => l.tool === "copilot_error" && l.outcome === "error")).toBe(true);
});

// #189: neither audit path writable -> whole session fails closed at startup (rc=2), never silently drops audit.
Deno.test("Copilot Main - refuses to run when no audit path is writable (rc=2, fail-closed)", async () => {
  setup();
  let translateCalled = false;

  const code = await runCopilot({
    query: "show os version",
    isTerminal: false,
    stdout: mockStdout,
    stderr: mockStderr,
    translateFn: async () => {
      translateCalled = true;
      return "";
    },
    recordAuditFn: mockRecordAudit,
    readConfigFn: () => ({
      provider: "openai",
      apiKey: "test-key",
      model: "gpt-4o-mini",
      baseUrl: "https://api.openai.com/v1",
    }),
    resolveAuditPathFn: () => "",
  });

  expect(code).toBe(2);
  expect(translateCalled).toBe(false);
  const stderr = stderrChunks.join("");
  expect(stderr).toContain("Audit logging is unavailable");
  expect(stderr).toContain("DAEDALUS_AUDIT_LOG_PATH");
  // No audit write attempts when audit is unavailable (unavailable signal injected; recordAudit must not be called).
  expect(auditLogs.length).toBe(0);
});
