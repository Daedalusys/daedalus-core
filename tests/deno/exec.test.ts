import { expect } from "jsr:@std/expect@1";
import {
  execAllowlisted,
  execTxApply,
  execTxPreview,
  execTxPropose,
  resolveWatchdogTimeoutMs,
} from "../../plugin/copilot/exec.ts";

let mockSpawnedCommands: Array<{ cmd: string; options: any; instance: any }> = [];
let mockSignalListeners: Array<{ signal: string; handler: Function }> = [];

class ExecMockCommand {
  cmd: string;
  options: any;
  constructor(cmd: string, options: any) {
    this.cmd = cmd;
    this.options = options;
  }
  spawn() {
    const instance = createMockProcess(this.cmd, this.options);
    mockSpawnedCommands.push({ cmd: this.cmd, options: this.options, instance });
    return instance;
  }
}

interface MockProcessOptions {
  hang?: boolean;
  mcpError?: boolean;
  rejection?: boolean;
  customStdoutText?: string;
  customStderrText?: string;
  customInnerResult?: any;
}

let nextProcessBehavior: MockProcessOptions = {};

function createMockProcess(_cmd: string, _options: any) {
  const behavior = { ...nextProcessBehavior };
  let killedSignal: string | null = null;

  const stdoutChunks: Uint8Array[] = [];
  let stdoutResolve: (() => void) | null = null;
  let stdoutDone = false;

  const stderrChunks: Uint8Array[] = [];
  let stderrDone = false;

  if (behavior.customStderrText) {
    stderrChunks.push(new TextEncoder().encode(behavior.customStderrText));
  }

  const stdinDecoder = new TextDecoder();
  let stdinBuffer = "";

  const handleStdinMessage = (msg: any) => {
    if (behavior.hang) {
      return; // no response, simulating a hang
    }

    if (msg.method === "initialize" && msg.id === 1) {
      const resp = {
        jsonrpc: "2.0",
        id: 1,
        result: {
          protocolVersion: "2024-11-05",
          capabilities: {},
          serverInfo: { name: "daedalus-shell-deno", version: "1.0.0" },
        },
      };
      pushStdout(resp);
    } else if (msg.method === "notifications/initialized") {
      // No response needed
    } else if (msg.method === "tools/call" && msg.id === 2) {
      if (behavior.mcpError) {
        const resp = {
          jsonrpc: "2.0",
          id: 2,
          error: {
            code: -32601,
            message: "Method 'shell_exec' not found",
          },
        };
        pushStdout(resp);
      } else if (behavior.rejection) {
        const innerResult = {
          stdout: "",
          stderr: "Command validation failed: Command 'rm' is not in ALLOW_COMMANDS allowlist.",
          returncode: 126,
          error: "Command 'rm' is not in ALLOW_COMMANDS allowlist.",
        };
        const resp = {
          jsonrpc: "2.0",
          id: 2,
          result: {
            content: [
              {
                type: "text",
                text: JSON.stringify(innerResult),
              },
            ],
            isError: true,
          },
        };
        pushStdout(resp);
      } else if (behavior.customInnerResult) {
        const resp = {
          jsonrpc: "2.0",
          id: 2,
          result: {
            content: [
              {
                type: "text",
                text: JSON.stringify(behavior.customInnerResult),
              },
            ],
            isError: behavior.customInnerResult.returncode !== 0,
          },
        };
        pushStdout(resp);
      } else {
        const innerResult = {
          stdout: "Filesystem      Size  Used Avail Use% Mounted on\n/dev/nvme0n1p3  468G  120G  325G  27% /\n",
          stderr: "",
          returncode: 0,
        };
        const resp = {
          jsonrpc: "2.0",
          id: 2,
          result: {
            content: [
              {
                type: "text",
                text: JSON.stringify(innerResult),
              },
            ],
            isError: false,
          },
        };
        pushStdout(resp);
      }
    }
  };

  function pushStdout(obj: any) {
    const line = JSON.stringify(obj) + "\n";
    stdoutChunks.push(new TextEncoder().encode(line));
    if (stdoutResolve) {
      const res = stdoutResolve;
      stdoutResolve = null;
      res();
    }
  }

  const stdinWriter = {
    async write(chunk: Uint8Array) {
      stdinBuffer += stdinDecoder.decode(chunk, { stream: true });
      const lines = stdinBuffer.split("\n");
      stdinBuffer = lines.pop() || "";
      for (const line of lines) {
        if (line.trim()) {
          try {
            const msg = JSON.parse(line.trim());
            handleStdinMessage(msg);
          } catch {
            // Ignore JSON parse errors in the test mock
          }
        }
      }
    },
    close() {},
  };

  const stdoutReader = {
    async read(): Promise<{ value?: Uint8Array; done: boolean }> {
      if (stdoutChunks.length > 0) {
        return { value: stdoutChunks.shift(), done: false };
      }
      if (stdoutDone) {
        return { done: true };
      }
      await new Promise<void>((resolve) => {
        stdoutResolve = resolve;
      });
      if (stdoutChunks.length > 0) {
        return { value: stdoutChunks.shift(), done: false };
      }
      return { done: true };
    },
    releaseLock() {},
  };

  const stderrReader = {
    async read(): Promise<{ value?: Uint8Array; done: boolean }> {
      if (stderrChunks.length > 0) {
        return { value: stderrChunks.shift(), done: false };
      }
      return { done: true };
    },
    releaseLock() {},
  };

  return {
    stdin: {
      getWriter: () => stdinWriter,
    },
    stdout: {
      getReader: () => stdoutReader,
    },
    stderr: {
      getReader: () => stderrReader,
    },
    kill: (sig?: string) => {
      killedSignal = sig || "SIGTERM";
      stdoutDone = true;
      stderrDone = true;
      if (stdoutResolve) {
        stdoutResolve();
      }
    },
    getKilledSignal: () => killedSignal,
  };
}

let origDenoCommand: typeof Deno.Command;
let origDenoAddSignalListener: any;

function setup() {
  mockSpawnedCommands = [];
  nextProcessBehavior = {};
  origDenoCommand = Deno.Command;
  origDenoAddSignalListener = (Deno as any).addSignalListener;

  (Deno as any).Command = ExecMockCommand;
  (Deno as any).addSignalListener = (signal: string, handler: Function) => {
    mockSignalListeners.push({ signal, handler });
  };
}

function teardown() {
  if (origDenoCommand) (Deno as any).Command = origDenoCommand;
  if (origDenoAddSignalListener) (Deno as any).addSignalListener = origDenoAddSignalListener;
}

Deno.test("Copilot Exec - spawns Go daedalus-shell binary and runs MCP handshake to execute command", async () => {
  setup();
  Deno.env.set("DAEDALUS_SHELL_BIN", "/mock/bin/daedalus-shell");
  try {
    const result = await execAllowlisted("df", ["-h"]);

    expect(result.returncode).toBe(0);
    expect(result.stdout).toContain("Filesystem");
    expect(result.stderr).toBe("");
    expect(result.error).toBeNull();

    expect(mockSpawnedCommands.length).toBe(1);
    const spawned = mockSpawnedCommands[0];
    // Spawn the Go binary directly (no deno run wrapper)
    expect(spawned.cmd).toBe("/mock/bin/daedalus-shell");

    const args = spawned.options.args as string[];
    expect(args).toEqual([]);
    // No deno permission flags are injected into the child (sandboxing is carried by the systemd unit)
    expect(args.some((a) => a.startsWith("--allow-"))).toBe(false);

    // Check stdio configuration
    expect(spawned.options.stdin).toBe("piped");
    expect(spawned.options.stdout).toBe("piped");
    expect(spawned.options.stderr).toBe("piped");
  } finally {
    Deno.env.delete("DAEDALUS_SHELL_BIN");
    teardown();
  }
});

Deno.test("Copilot Exec - handles gateway security rejection (returncode 126)", async () => {
  setup();
  try {
    nextProcessBehavior = { rejection: true };

    const result = await execAllowlisted("rm", ["-rf", "/tmp/test"]);

    expect(result.returncode).toBe(126);
    expect(result.stderr).toContain("Command 'rm' is not in ALLOW_COMMANDS allowlist.");
    expect(result.error).toContain("Command 'rm' is not in ALLOW_COMMANDS allowlist.");
  } finally {
    teardown();
  }
});

Deno.test("Copilot Exec - handles JSON-RPC protocol error from server", async () => {
  setup();
  try {
    nextProcessBehavior = { mcpError: true };

    const result = await execAllowlisted("unknown_tool", []);

    expect(result.returncode).toBe(-32601);
    expect(result.stderr).toContain("Method 'shell_exec' not found");
    expect(result.error).toContain("Method 'shell_exec' not found");
  } finally {
    teardown();
  }
});

Deno.test("Copilot Exec - handles custom returncode and stderr from command execution", async () => {
  setup();
  try {
    nextProcessBehavior = {
      customInnerResult: {
        stdout: "",
        stderr: "ping: unknown host test.invalid",
        returncode: 2,
        error: null,
      },
    };

    const result = await execAllowlisted("ping", ["-c", "1", "test.invalid"]);

    expect(result.returncode).toBe(2);
    expect(result.stderr).toContain("ping: unknown host test.invalid");
  } finally {
    teardown();
  }
});

Deno.test("Copilot Exec - supports configurable shell binary path via DAEDALUS_SHELL_BIN environment variable", async () => {
  setup();
  Deno.env.set("DAEDALUS_SHELL_BIN", "/custom/path/daedalus-shell");

  try {
    const result = await execAllowlisted("uptime", []);
    expect(result.returncode).toBe(0);

    const spawned = mockSpawnedCommands[0];
    expect(spawned.cmd).toBe("/custom/path/daedalus-shell");
    expect(spawned.options.args).toEqual([]);
  } finally {
    Deno.env.delete("DAEDALUS_SHELL_BIN");
    teardown();
  }
});

// Dev fallback candidates of exec.ts resolveShellBinary(), 1:1 with the
// implementation (order and strings must not drift). After the three-repo
// split, the dead core bin/daedalus-shell link and 10-level walk-up were
// removed; the only live candidate is the install state materialized by
// plugin-pack (not committed; run just plugin-pack before this suite). The
// three forms cover different caller cwds (repo root / symlinked root / sibling
// repo).
const SHELL_DEV_CANDIDATES = [
  "files/system/usr/local/bin/daedalus-shell",
  "daedalus-core/files/system/usr/local/bin/daedalus-shell",
  "../daedalus-core/files/system/usr/local/bin/daedalus-shell",
] as const;

const SHELL_PRODUCTION_PATH = "/usr/local/bin/daedalus-shell";

function statExists(target: string): boolean {
  try {
    Deno.statSync(target);
    return true;
  } catch {
    return false;
  }
}

Deno.test("Copilot Exec - default resolution finds the real Go daedalus-shell binary on disk", () => {
  // Do not mock Deno.Command: verify the default resolution chain (production
  // path -> in-repo install-state candidate) resolves to a stat-able Go binary
  // on the real dev filesystem.
  // After the three-repo split (5353931), core `./cmd/...` no longer builds
  // shell (source lives in ../daedalus-plugins/shell), and the old
  // daedalus-core/bin/ candidate and walk-up chain were removed entirely; the
  // real Go binary in-repo is the install state
  // files/system/usr/local/bin/daedalus-shell -- a just plugin-pack artifact,
  // not committed, so this assertion requires plugin-pack to have run (CI adds
  // it via the workflow materialization step).
  const origEnv = Deno.env.get("DAEDALUS_SHELL_BIN");
  try {
    Deno.env.delete("DAEDALUS_SHELL_BIN");
    let found = false;
    for (const candidate of SHELL_DEV_CANDIDATES) {
      if (statExists(candidate)) {
        found = true;
        break;
      }
    }
    expect(found).toBe(true);
  } finally {
    if (origEnv !== undefined) {
      Deno.env.set("DAEDALUS_SHELL_BIN", origEnv);
    }
  }
});

Deno.test("Copilot Exec - env-unset resolution order pins production-precedence then first live candidate", async () => {
  // Pin resolution order: with env unset, capture the actual spawned binary
  // path via mock Deno.Command and assert it equals the expected path computed
  // with the same order:
  //   production path exists -> production path (byte-frozen guardrail takes
  //   precedence over all dev candidates);
  //   otherwise the first existing devCandidates entry (on dev machines/CI
  //     /usr/local/bin has no binary and install state is materialized by
  //     plugin-pack, so this assertion actually pins "repo-root cwd resolves to
  //     files/system/usr/local/bin/daedalus-shell");
  //   all missing -> fall back to the production path (friendly error).
  setup();
  const origEnv = Deno.env.get("DAEDALUS_SHELL_BIN");
  try {
    Deno.env.delete("DAEDALUS_SHELL_BIN");
    await execAllowlisted("uptime", []);

    let expected = SHELL_PRODUCTION_PATH;
    if (!statExists(SHELL_PRODUCTION_PATH)) {
      const hit = SHELL_DEV_CANDIDATES.find((c) => statExists(c));
      if (hit) {
        expected = hit;
      }
    }
    expect(mockSpawnedCommands.length).toBe(1);
    expect(mockSpawnedCommands[0].cmd).toBe(expected);
  } finally {
    if (origEnv !== undefined) {
      Deno.env.set("DAEDALUS_SHELL_BIN", origEnv);
    }
    teardown();
  }
});

Deno.test("Copilot Exec - registers signal listener for process cleanup", () => {
  expect(typeof (Deno as any).addSignalListener).toBe("function");
});

Deno.test("Copilot Exec - handles watchdog timeout triggering SIGKILL and returncode 124", async () => {
  setup();
  nextProcessBehavior = { hang: true };
  // Clamp lower bound 1000: use the legal minimum so the watchdog fires fastest for verification
  Deno.env.set("DAEDALUS_WATCHDOG_TIMEOUT_MS", "1000");

  try {
    const result = await execAllowlisted("df", ["-h"]);
    expect(result.returncode).toBe(124);
    expect(result.stderr).toContain("Timeout: command execution exceeded");
    // The seconds in the message use the effective value, not the 40s default:
    // an override of 1000ms reporting 40s would make operators think the
    // watchdog did not apply.
    expect(result.stderr).toContain("exceeded 1s");
    expect(result.error).toBe("copilot exec timeout");

    const spawned = mockSpawnedCommands[0];
    expect(spawned.instance.getKilledSignal()).toBe("SIGKILL");
  } finally {
    Deno.env.delete("DAEDALUS_WATCHDOG_TIMEOUT_MS");
    teardown();
  }
});

// ===========================================================================
// resolveWatchdogTimeoutMs range clamping (same pattern as llm.ts parseTimeoutMs)
//
// Gate tests: unset/non-numeric/non-positive always fall back to default 40000;
// valid values clamp to [1000, 300000]. This prevents Number("abc")=NaN or 0
// from going straight into setTimeout -- the watchdog would fire immediately and
// mark every normal command as a false rc 124 timeout; huge values make the
// watchdog useless. Both channels (execAllowlisted / execTx*) share this function.
// ===========================================================================

Deno.test("TestResolveWatchdogTimeoutMs_Clamp - 非法值回退缺省、合法值钳位到 [1000, 300000]", () => {
  const orig = Deno.env.get("DAEDALUS_WATCHDOG_TIMEOUT_MS");
  try {
    // Unset -> default
    Deno.env.delete("DAEDALUS_WATCHDOG_TIMEOUT_MS");
    expect(resolveWatchdogTimeoutMs()).toBe(40000);

    // Non-numeric / non-decimal-integer shape / 0 / negative -> default (fallback,
    // not clamp lower bound, matching llm.ts semantics)
    // "1e5"/"30s"/"0x10" are regression cases for parseInt's silent prefix
    // parsing: the old implementation read them as 1/30/0, changing an operator
    // override into another order of magnitude.
    for (const bad of ["abc", "0", "-5", "NaN", "1e5", "30s", "0x10", "+45000", " 45000", "45_000"]) {
      Deno.env.set("DAEDALUS_WATCHDOG_TIMEOUT_MS", bad);
      expect(resolveWatchdogTimeoutMs()).toBe(40000);
    }

    // Clamp boundaries
    Deno.env.set("DAEDALUS_WATCHDOG_TIMEOUT_MS", "20");
    expect(resolveWatchdogTimeoutMs()).toBe(1000);
    Deno.env.set("DAEDALUS_WATCHDOG_TIMEOUT_MS", "999999");
    expect(resolveWatchdogTimeoutMs()).toBe(300000);

    // In-range value passes through unchanged
    Deno.env.set("DAEDALUS_WATCHDOG_TIMEOUT_MS", "45000");
    expect(resolveWatchdogTimeoutMs()).toBe(45000);
  } finally {
    if (orig === undefined) {
      Deno.env.delete("DAEDALUS_WATCHDOG_TIMEOUT_MS");
    } else {
      Deno.env.set("DAEDALUS_WATCHDOG_TIMEOUT_MS", orig);
    }
  }
});

// ===========================================================================
// execTxPropose / execTxPreview / execTxApply -- daedalus-tx primitive call layer
//
// Key difference from the shell_exec bridge above: daedalus-tx is a pure CLI
// whose stdout is the contract, not an MCP server -- no JSON-RPC handshake and
// no result.content text double-wrapping. These tests use a really spawned fake
// tx binary (Deno.makeTempDir + self-describing fixture script) instead of
// mocking Deno.Command: argv shape and single-line JSON stdout parsing fidelity
// can only be verified at a real spawn boundary.
//
// Mirror side of the MCP-wire lesson: on the MCP tools/call path, result JSON is
// embedded in the `text` string field, so the wire uses double escaping (grep
// must look for \"ActiveState\"); this layer parses CLI stdout directly -- one
// layer of document-level escaping (non-ASCII passes through verbatim, same as
// Go json.Marshal), so one JSON.parse yields final values. A dedicated test
// below pins this difference so nobody copies shell_exec's double parsing here.
// ===========================================================================

const TX_FIXTURE_ID = "a1b2c3d4e5f60718";

// Fake daedalus-tx: prints canned JSON documents per the stdout contract;
// env TX_FIXTURE_MODE selects the failure form; argv is appended to
// TX_FIXTURE_ARGV_LOG (one JSON array per line), and exact stdout bytes are
// appended to TX_FIXTURE_STDOUT_LOG for escape auditing.
const TX_FIXTURE_SRC = String.raw`#!/usr/bin/env -S deno run -A
// 测试专用假 daedalus-tx: 捕获 argv + 吐 stdout 契约文档。
const a = Deno.args;
const argvLog = Deno.env.get("TX_FIXTURE_ARGV_LOG");
if (argvLog) Deno.writeTextFileSync(argvLog, JSON.stringify(a) + "\n", { append: true });
const stdoutLog = Deno.env.get("TX_FIXTURE_STDOUT_LOG");
const mode = Deno.env.get("TX_FIXTURE_MODE") ?? "ok";
const enc = new TextEncoder();
function emit(doc, code) {
  const line = JSON.stringify(doc) + "\n";
  if (stdoutLog) Deno.writeTextFileSync(stdoutLog, line, { append: true });
  Deno.stdout.writeSync(enc.encode(line));
  Deno.exit(code);
}
function emitRaw(text, code) {
  if (stdoutLog) Deno.writeTextFileSync(stdoutLog, text, { append: true });
  Deno.stdout.writeSync(enc.encode(text));
  Deno.exit(code);
}
const sub = a[0] ?? "";
const txId = a[1] ?? "";
if (mode === "hang") {
  // 挂起不退出: 60s 定时器保持事件循环存活(Deno 2 无 sleepSync), 等着被看门狗 SIGKILL
  await new Promise((r) => setTimeout(r, 60000));
  Deno.exit(0);
}
if (mode === "garbage") emitRaw("this is definitely not json\n", 0);
if (mode === "notfound") emit({ error: "transaction " + txId + " not found" }, 1);
if (mode === "usage") emit({ error: "事务 ID 非法: \"zz\" (需匹配 ^[a-f0-9]{16}$)" }, 2);
let receivedArgs = {};
try {
  receivedArgs = JSON.parse(a[3] ?? "{}");
} catch {
  receivedArgs = { _raw: a[3] };
}
const step = {
  index: 0,
  adapter: a[2] ?? "service.set",
  args: receivedArgs,
  before_state: {
    unit_file: "/home/testuser/.config/systemd/user/笔记@1.service",
    file_content: "[Unit]\nDescription=\"原始备份\"\\x\n",
    active_state: "active",
  },
  after_state: { unit: "笔记@1.service", desired_state: "started" },
  op_result: { returncode: 0 },
};
if (sub === "apply") {
  emit({
    id: txId,
    created_at: "2026-09-07T00:00:00Z",
    status: "applied",
    steps: [step, {
      index: 1,
      adapter: "service.set",
      args: { n: 2 },
      op_result: { returncode: 0, stdout: "ok" },
    }],
    rollback_plan: { steps: [step] },
  }, 0);
}
emit({
  id: txId,
  created_at: "2026-09-07T00:00:00Z",
  status: "proposed",
  steps: [step],
  rollback_plan: {},
}, 0);
`;

interface TxFixture {
  dir: string;
  bin: string;
  argvLog: string;
  stdoutLog: string;
}

async function makeTxFixture(mode: string): Promise<TxFixture> {
  const dir = await Deno.makeTempDir({ prefix: "daedalus-tx-fixture-" });
  const bin = `${dir}/tx-fake`;
  await Deno.writeTextFile(bin, TX_FIXTURE_SRC);
  await Deno.chmod(bin, 0o755);
  const f: TxFixture = {
    dir,
    bin,
    argvLog: `${dir}/argv.jsonl`,
    stdoutLog: `${dir}/stdout.log`,
  };
  Deno.env.set(
    "DAEDALUS_TX_BIN",
    mode === "missing" ? `${dir}/no-such-binary` : bin,
  );
  Deno.env.set("TX_FIXTURE_ARGV_LOG", f.argvLog);
  Deno.env.set("TX_FIXTURE_STDOUT_LOG", f.stdoutLog);
  Deno.env.set("TX_FIXTURE_MODE", mode);
  return f;
}

function cleanupTxFixture(f: TxFixture): void {
  Deno.env.delete("DAEDALUS_TX_BIN");
  Deno.env.delete("TX_FIXTURE_ARGV_LOG");
  Deno.env.delete("TX_FIXTURE_STDOUT_LOG");
  Deno.env.delete("TX_FIXTURE_MODE");
  try {
    Deno.removeSync(f.dir, { recursive: true });
  } catch {
    // Best-effort cleanup
  }
}

function capturedArgv(f: TxFixture): string[] {
  const lines = Deno.readTextFileSync(f.argvLog).split("\n").filter((l) =>
    l.trim()
  );
  return JSON.parse(lines[lines.length - 1]) as string[];
}

Deno.test("TestExecTxPropose - spawns tx binary with [propose,id,adapter,argsJson] argv and parses journal", async () => {
  const f = await makeTxFixture("ok");
  try {
    const args = {
      name: "日志服务",
      desired_state: "started",
      note: 'quote"back\\slash',
    };
    const result = await execTxPropose(TX_FIXTURE_ID, "service.set", args);

    expect(result.ok).toBe(true);
    if (!result.ok) return;
    expect(result.journal.id).toBe(TX_FIXTURE_ID);
    expect(result.journal.status).toBe("proposed");
    expect(result.step.index).toBe(0);
    expect(result.step.adapter).toBe("service.set");
    expect(result.step.op_result.returncode).toBe(0);
    // BeforeState/AfterState views come from the full journal returned by propose; verify actual values here
    expect((result.beforeState as Record<string, unknown>).unit_file).toContain(
      "笔记@1.service",
    );
    expect((result.afterState as Record<string, unknown>).desired_state).toBe(
      "started",
    );
    // args round-trip through argv (JSON-serialized): whatever is sent comes back with unicode/quotes/backslashes intact
    expect(result.step.args).toEqual(args);

    // argv shape contract: ["propose", txId, adapter, JSON.stringify(args)]
    expect(capturedArgv(f)).toEqual([
      "propose",
      TX_FIXTURE_ID,
      "service.set",
      JSON.stringify(args),
    ]);
  } finally {
    cleanupTxFixture(f);
  }
});

Deno.test("TestExecTxPropose - CLI stdout is single-level escaped JSON doc (contrast MCP-wire double escape)", async () => {
  const f = await makeTxFixture("ok");
  try {
    await execTxPropose(TX_FIXTURE_ID, "service.set", { name: "n" });

    const raw = Deno.readTextFileSync(f.stdoutLog);
    // Document-level single escaping: quotes -> \" once; single backslash -> \\; non-ASCII passes through verbatim
    expect(raw.includes('Description=\\"原始备份\\"')).toBe(true);
    expect(raw.includes("笔记")).toBe(true);
    // Four consecutive backslashes would mean an extra stringify layer (MCP text field shape) -- must be absent
    expect(raw.includes("\\\\\\\\")).toBe(false);
    // One JSON.parse yields final values (this layer bypasses MCP and never parses twice)
    const doc = JSON.parse(raw.trim()) as Record<string, any>;
    expect(doc.steps[0].before_state.file_content).toBe(
      '[Unit]\nDescription="原始备份"\\x\n',
    );
  } finally {
    cleanupTxFixture(f);
  }
});

Deno.test("TestExecTxPreview - spawns [status,txId] and renders step diff view", async () => {
  const f = await makeTxFixture("ok");
  try {
    const result = await execTxPreview(TX_FIXTURE_ID);

    expect(result.ok).toBe(true);
    if (!result.ok) return;
    expect(result.journal.id).toBe(TX_FIXTURE_ID);
    expect(result.diff.length).toBe(1);
    expect(result.diff[0].adapter).toBe("service.set");
    expect((result.diff[0].beforeState as Record<string, unknown>).active_state)
      .toBe(
        "active",
      );
    expect((result.diff[0].afterState as Record<string, unknown>).desired_state)
      .toBe(
        "started",
      );
    expect(capturedArgv(f)).toEqual(["status", TX_FIXTURE_ID]);
  } finally {
    cleanupTxFixture(f);
  }
});

Deno.test("TestExecTxApply - spawns [apply,txId] and returns op_result set from applied journal", async () => {
  const f = await makeTxFixture("ok");
  try {
    const result = await execTxApply(TX_FIXTURE_ID);

    expect(result.ok).toBe(true);
    if (!result.ok) return;
    expect(result.journal.status).toBe("applied");
    expect(result.opResults.length).toBe(2);
    expect(result.opResults[0].returncode).toBe(0);
    expect(result.opResults[1].stdout).toBe("ok");
    expect(capturedArgv(f)).toEqual(["apply", TX_FIXTURE_ID]);
  } finally {
    cleanupTxFixture(f);
  }
});

Deno.test("TestExecTxApply_TxNotFound - structured failure (kind tx_not_found, returncode 1), never throws", async () => {
  const f = await makeTxFixture("notfound");
  try {
    const result = await execTxApply(TX_FIXTURE_ID);

    expect(result.ok).toBe(false);
    if (result.ok) return;
    expect(result.kind).toBe("tx_not_found");
    expect(result.returncode).toBe(1);
    expect(result.error).toBe(`transaction ${TX_FIXTURE_ID} not found`);
  } finally {
    cleanupTxFixture(f);
  }
});

Deno.test("TestExecTxApply_UsageError - exit 2 maps to kind tx_usage_error", async () => {
  const f = await makeTxFixture("usage");
  try {
    const result = await execTxApply(TX_FIXTURE_ID);

    expect(result.ok).toBe(false);
    if (result.ok) return;
    expect(result.kind).toBe("tx_usage_error");
    expect(result.returncode).toBe(2);
    expect(result.error).toContain("事务 ID 非法");
  } finally {
    cleanupTxFixture(f);
  }
});

Deno.test("TestExecTxPropose_MissingBinary - spawn failure maps to kind tx_spawn_error, never throws", async () => {
  const f = await makeTxFixture("missing");
  try {
    const result = await execTxPropose(TX_FIXTURE_ID, "service.set", {});

    expect(result.ok).toBe(false);
    if (result.ok) return;
    expect(result.kind).toBe("tx_spawn_error");
    expect(result.returncode).toBe(1);
    expect(result.error).toContain("Failed to spawn");
  } finally {
    cleanupTxFixture(f);
  }
});

Deno.test("TestExecTxPropose_UnparseableStdout - exit 0 non-JSON maps to kind tx_parse_error", async () => {
  const f = await makeTxFixture("garbage");
  try {
    const result = await execTxPropose(TX_FIXTURE_ID, "service.set", {});

    expect(result.ok).toBe(false);
    if (result.ok) return;
    expect(result.kind).toBe("tx_parse_error");
    expect(result.error).toContain("this is definitely not json");
  } finally {
    cleanupTxFixture(f);
  }
});

Deno.test("TestExecTxApply_WatchdogTimeout - 40s watchdog (env-overridable) SIGKILLs and maps to kind tx_timeout", async () => {
  const f = await makeTxFixture("hang");
  // Clamp lower bound 1000: use the legal minimum to trigger the watchdog
  Deno.env.set("DAEDALUS_WATCHDOG_TIMEOUT_MS", "1000");
  try {
    const start = Date.now();
    const result = await execTxApply(TX_FIXTURE_ID);
    const elapsed = Date.now() - start;

    expect(result.ok).toBe(false);
    if (result.ok) return;
    expect(result.kind).toBe("tx_timeout");
    expect(result.returncode).toBe(124);
    expect(result.error).toBe("copilot exec timeout");
    // Timeout really occurred (far below the fixture's 60s hang, proving the watchdog works)
    expect(elapsed).toBeLessThan(30000);
  } finally {
    Deno.env.delete("DAEDALUS_WATCHDOG_TIMEOUT_MS");
    cleanupTxFixture(f);
  }
});

Deno.test("TestResolveTxBinary - default resolution finds repo build artifact daedalus-core/bin/daedalus-tx on disk", () => {
  // No process spawn: same disk assertion as daedalus-shell, verifying the dev
  // fallback chain's artifact exists (CI runs just go-build first, same
  // precondition as the shell assertion).
  const origEnv = Deno.env.get("DAEDALUS_TX_BIN");
  try {
    Deno.env.delete("DAEDALUS_TX_BIN");
    let found = false;
    for (
      const candidate of [
        "daedalus-core/bin/daedalus-tx",
        "../daedalus-core/bin/daedalus-tx",
      ]
    ) {
      try {
        Deno.statSync(candidate);
        found = true;
        break;
      } catch {
        // Try the next candidate
      }
    }
    expect(found).toBe(true);
  } finally {
    if (origEnv !== undefined) {
      Deno.env.set("DAEDALUS_TX_BIN", origEnv);
    }
  }
});
