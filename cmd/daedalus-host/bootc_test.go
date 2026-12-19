package main

// Tests for the bootc subcommand. All driven by a **fake bootc executable +
// PATH injection**: neither the dev machine nor CI is guaranteed to have bootc,
// and real bootc switch/rollback changes the system, so it must never appear in
// tests. The fake appends one line per call's args to a marker file --
// "the gate worked" is evidenced not by a mock count but by the absence of the
// trace that command would have left in production.

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Daedalusys/daedalus-sdk/audit"
)

const testDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// writeFakeBootc writes a fake bootc into a temp dir, puts it first on PATH, and
// returns the call record file path. body is extra behavior of the script beyond
// recording (stdout/stderr/exit code).
func writeFakeBootc(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	marker := filepath.Join(dir, "calls.log")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + marker + "\n" + body
	if err := os.WriteFile(filepath.Join(dir, "bootc"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return marker
}

// bootcCalls reads the fake bootc call record; missing file = never ran, returns nil.
func bootcCalls(t *testing.T, marker string) []string {
	t.Helper()
	data, err := os.ReadFile(marker)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("读假 bootc 调用记录失败: %v", err)
	}
	return strings.Split(strings.TrimRight(string(data), "\n"), "\n")
}

// assertBootcNotExecuted asserts the fake bootc was called zero times (marker file absent or zero lines).
func assertBootcNotExecuted(t *testing.T, marker string) {
	t.Helper()
	if calls := bootcCalls(t, marker); len(calls) > 0 {
		t.Fatalf("闸门失效:不应执行任何 bootc 调用,实际调用了 %d 次: %v", len(calls), calls)
	}
}

// stubBootcTimeout shortens write/read timeouts for timeout cases.
func stubBootcTimeout(t *testing.T, status, write time.Duration) {
	t.Helper()
	origStatus, origWrite := bootcStatusTimeout, bootcWriteTimeout
	bootcStatusTimeout, bootcWriteTimeout = status, write
	t.Cleanup(func() { bootcStatusTimeout, bootcWriteTimeout = origStatus, origWrite })
}

// ---------------------------------------------------------------- status ----

// TestBootcStatusPassthrough: status is read-only and passes bootc's json through verbatim.
func TestBootcStatusPassthrough(t *testing.T) {
	writeFakeBootc(t, `echo '{"status":"ok","deployments":[{"id":"dep-1","booted":true}]}'
`)
	var out, errb bytes.Buffer
	if rc := cmdBootc(&out, &errb, []string{"status", "--json"}); rc != 0 {
		t.Fatalf("rc=%d stderr=%s", rc, errb.String())
	}
	if !strings.Contains(out.String(), `"dep-1"`) {
		t.Fatalf("stdout 应原样透传 JSON, got %q", out.String())
	}
}

// TestBootcStatusAlwaysJSON: v1 supports only json. Even without --json the user
// must get a `status --json` call -- otherwise output format drifts with bootc
// versions and frontends cannot depend on it.
func TestBootcStatusAlwaysJSON(t *testing.T) {
	marker := writeFakeBootc(t, `echo '{}'
`)
	var out, errb bytes.Buffer
	if rc := cmdBootc(&out, &errb, []string{"status"}); rc != 0 {
		t.Fatalf("rc=%d stderr=%s", rc, errb.String())
	}
	calls := bootcCalls(t, marker)
	if len(calls) != 1 || calls[0] != "status --json" {
		t.Fatalf("应恰好调用一次 `bootc status --json`, 实际 %v", calls)
	}
}

// TestBootcStatusPermissionHint: running status as non-root may make bootc report
// a permission error. It must give an actionable sudo hint instead of swallowing
// stderr or silently degrading to an empty result.
func TestBootcStatusPermissionHint(t *testing.T) {
	writeFakeBootc(t, `echo 'must be root' >&2
exit 1
`)
	var out, errb bytes.Buffer
	rc := cmdBootc(&out, &errb, []string{"status"})
	if rc != 1 {
		t.Fatalf("rc=%d, want 1(透传子进程退出码)", rc)
	}
	if !strings.Contains(errb.String(), "must be root") {
		t.Errorf("应透传 bootc 的 stderr, got %q", errb.String())
	}
	if !strings.Contains(errb.String(), "sudo daedalus-host bootc status") {
		t.Errorf("权限失败时应提示 `sudo daedalus-host bootc status`, got %q", errb.String())
	}
}

// TestBootcStatusMissingBinary: missing bootc reports a clear error, not silent success.
func TestBootcStatusMissingBinary(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // empty PATH: bootc is definitely not found
	var out, errb bytes.Buffer
	if rc := cmdBootc(&out, &errb, []string{"status"}); rc == 0 {
		t.Fatalf("bootc 缺失时应非零退出, got 0; stdout=%q", out.String())
	}
	if !strings.Contains(errb.String(), "bootc") {
		t.Errorf("stderr 应提到 bootc, got %q", errb.String())
	}
}

// TestBootcTimeouts: timeouts are hard constraints (status 60s, switch/rollback
// 900s) and must not be bypassed by `--yes` or argument parsing.
func TestBootcTimeouts(t *testing.T) {
	if bootcStatusTimeout != 60*time.Second {
		t.Errorf("status 超时 = %v, want 60s", bootcStatusTimeout)
	}
	if bootcWriteTimeout != 900*time.Second {
		t.Errorf("switch/rollback 超时 = %v, want 900s", bootcWriteTimeout)
	}
}

// TestBootcStatusTimeoutEnforced: the timeout must really take effect
// (exec.CommandContext), not just sit in constants as decoration.
func TestBootcStatusTimeoutEnforced(t *testing.T) {
	stubBootcTimeout(t, 50*time.Millisecond, time.Second)
	writeFakeBootc(t, `exec sleep 2
`)
	var out, errb bytes.Buffer
	start := time.Now()
	rc := cmdBootc(&out, &errb, []string{"status"})
	if rc == 0 {
		t.Fatalf("超时应非零退出, got 0")
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("超时未生效:耗时 %v(假 bootc 睡 2s)", elapsed)
	}
	if !strings.Contains(errb.String(), "超时") {
		t.Errorf("stderr 应说明超时, got %q", errb.String())
	}
}

// ---------------------------------------------------------------- switch ----

// TestBootcSwitchWithoutYesDoesNothing: without --yes it only prints what would
// run, exits 2, and executes no write command (marker proves it).
func TestBootcSwitchWithoutYesDoesNothing(t *testing.T) {
	marker := writeFakeBootc(t, "")
	ref := "quay.io/daedalusys/daedalus-os:latest"
	var out, errb bytes.Buffer
	rc := cmdBootc(&out, &errb, []string{"switch", ref, "--digest", testDigest})
	if rc != exitUsage {
		t.Fatalf("rc=%d, want %d", rc, exitUsage)
	}
	assertBootcNotExecuted(t, marker)
	want := "would run: bootc switch " + ref + "@" + testDigest
	if !strings.Contains(errb.String(), want) {
		t.Errorf("stderr 应打印计划 %q, got %q", want, errb.String())
	}
}

// TestBootcSwitchMissingDigest: digest is required -- a tag-only switch means
// "you inspected A, installed B". Missing digest is rejected outright without running.
func TestBootcSwitchMissingDigest(t *testing.T) {
	marker := writeFakeBootc(t, "")
	var out, errb bytes.Buffer
	rc := cmdBootc(&out, &errb, []string{"switch", "quay.io/daedalusys/daedalus-os:latest", "--yes"})
	if rc != exitUsage {
		t.Fatalf("rc=%d, want %d", rc, exitUsage)
	}
	assertBootcNotExecuted(t, marker)
	for _, want := range []string{"--digest", "bootc status --json"} {
		if !strings.Contains(errb.String(), want) {
			t.Errorf("stderr 应包含 %q, got %q", want, errb.String())
		}
	}
}

// TestBootcSwitchInvalidDigest: any malformed digest is rejected (only
// sha256:<64 lowercase hex> accepted), without running.
func TestBootcSwitchInvalidDigest(t *testing.T) {
	cases := []string{
		"sha256:abc",                              // too short
		"sha256:" + strings.Repeat("A", 64),       // uppercase hex
		strings.Repeat("0", 64),                   // missing sha256: prefix
		"sha512:" + strings.Repeat("0", 128),      // wrong algorithm
		"sha256:" + strings.Repeat("0", 63) + "z", // not hex
	}
	for _, dg := range cases {
		t.Run(dg, func(t *testing.T) {
			marker := writeFakeBootc(t, "")
			var out, errb bytes.Buffer
			rc := cmdBootc(&out, &errb, []string{"switch", "quay.io/x/y:1", "--digest", dg, "--yes"})
			if rc != exitUsage {
				t.Fatalf("digest %q: rc=%d, want %d", dg, rc, exitUsage)
			}
			assertBootcNotExecuted(t, marker)
			if !strings.Contains(errb.String(), "sha256") {
				t.Errorf("stderr 应说明 digest 格式要求, got %q", errb.String())
			}
		})
	}
}

// TestBootcSwitchWithYesExecutes: --yes runs one `switch <ref>@<digest>`,
// then fetches status again to print the new deployment id (a switch needs self-evidence).
func TestBootcSwitchWithYesExecutes(t *testing.T) {
	marker := writeFakeBootc(t, `if [ "$1" = status ]; then
  echo '{"deployments":[{"id":"dep-9","booted":true}]}'
fi
`)
	ref := "quay.io/daedalusys/daedalus-os:latest"
	var out, errb bytes.Buffer
	rc := cmdBootc(&out, &errb, []string{"switch", ref, "--digest", testDigest, "--yes"})
	if rc != 0 {
		t.Fatalf("rc=%d stderr=%s", rc, errb.String())
	}
	calls := bootcCalls(t, marker)
	if len(calls) != 2 {
		t.Fatalf("应恰好两次调用(switch + status),实际 %v", calls)
	}
	if want := "switch " + ref + "@" + testDigest; calls[0] != want {
		t.Errorf("第一次调用 = %q, want %q", calls[0], want)
	}
	if calls[1] != "status --json" {
		t.Errorf("第二次调用 = %q, want %q", calls[1], "status --json")
	}
	if !strings.Contains(out.String(), "dep-9") {
		t.Errorf("stdout 应打印新部署 id, got %q", out.String())
	}
}

// TestBootcSwitchDigestEqualsForm: the `--digest=<hex>` equals form works too
// (rejecting it would trap users; only the spelling is relaxed, not digest requirement).
func TestBootcSwitchDigestEqualsForm(t *testing.T) {
	marker := writeFakeBootc(t, "")
	var out, errb bytes.Buffer
	rc := cmdBootc(&out, &errb, []string{"switch", "quay.io/x/y:1", "--digest=" + testDigest, "--yes"})
	if rc != 0 {
		t.Fatalf("rc=%d stderr=%s", rc, errb.String())
	}
	calls := bootcCalls(t, marker)
	if len(calls) == 0 || !strings.HasPrefix(calls[0], "switch quay.io/x/y:1@sha256:") {
		t.Fatalf("第一次调用应带 digest, 实际 %v", calls)
	}
}

// TestBootcSwitchRejectsExtraArgs: an extra ref or unknown flag -> usage error, nothing runs.
func TestBootcSwitchRejectsExtraArgs(t *testing.T) {
	for _, argv := range [][]string{
		{"switch", "quay.io/x/y:1", "quay.io/x/z:2", "--digest", testDigest, "--yes"},
		{"switch", "quay.io/x/y:1", "--digest", testDigest, "--force"},
		{"switch", "--digest", testDigest, "--yes"}, // missing ref
	} {
		t.Run(strings.Join(argv, " "), func(t *testing.T) {
			marker := writeFakeBootc(t, "")
			var out, errb bytes.Buffer
			if rc := cmdBootc(&out, &errb, argv); rc != exitUsage {
				t.Fatalf("rc=%d, want %d; stderr=%s", rc, exitUsage, errb.String())
			}
			assertBootcNotExecuted(t, marker)
		})
	}
}

// -------------------------------------------------------------- rollback ----

// TestBootcRollbackWithoutYesDoesNothing: rollback also requires --yes, otherwise only prints the plan.
func TestBootcRollbackWithoutYesDoesNothing(t *testing.T) {
	marker := writeFakeBootc(t, "")
	var out, errb bytes.Buffer
	rc := cmdBootc(&out, &errb, []string{"rollback"})
	if rc != exitUsage {
		t.Fatalf("rc=%d, want %d", rc, exitUsage)
	}
	assertBootcNotExecuted(t, marker)
	if !strings.Contains(errb.String(), "would run: bootc rollback") {
		t.Errorf("stderr 应打印计划, got %q", errb.String())
	}
}

// TestBootcRollbackWithYesExecutes: with --yes runs one rollback, then fetches
// status again to print the new deployment id -- otherwise a user cannot tell
// "rollback succeeded" from "command returned 0 but did nothing".
func TestBootcRollbackWithYesExecutes(t *testing.T) {
	marker := writeFakeBootc(t, `if [ "$1" = status ]; then
  echo '{"deployments":[{"id":"dep-0","booted":true}]}'
fi
`)
	var out, errb bytes.Buffer
	if rc := cmdBootc(&out, &errb, []string{"rollback", "--yes"}); rc != 0 {
		t.Fatalf("rc=%d stderr=%s", rc, errb.String())
	}
	calls := bootcCalls(t, marker)
	if len(calls) != 2 || calls[0] != "rollback" || calls[1] != "status --json" {
		t.Fatalf("应 `rollback` 后紧跟 `status --json`,实际 %v", calls)
	}
	if !strings.Contains(out.String(), "dep-0") {
		t.Errorf("stdout 应打印回滚后的部署 id, got %q", out.String())
	}
}

// TestBootcRollbackStatusUnreadableStillSucceeds: write succeeded but self-evidence
// cannot be read -> still counts as success (a read failure is not a write failure),
// but it must explicitly say "cannot read deployment, manual confirmation recommended".
func TestBootcRollbackStatusUnreadableStillSucceeds(t *testing.T) {
	writeFakeBootc(t, `if [ "$1" = status ]; then
  echo 'status exploded' >&2
  exit 1
fi
`)
	var out, errb bytes.Buffer
	if rc := cmdBootc(&out, &errb, []string{"rollback", "--yes"}); rc != 0 {
		t.Fatalf("回滚成功时 rc 应为 0, got %d; stderr=%s", rc, errb.String())
	}
	if !strings.Contains(errb.String(), "读不到部署") {
		t.Errorf("stderr 应提示读不到部署、建议人工确认, got %q", errb.String())
	}
}

// TestBootcRollbackRejectsExtraArgs: rollback accepts neither positional args nor unknown flags.
func TestBootcRollbackRejectsExtraArgs(t *testing.T) {
	for _, argv := range [][]string{
		{"rollback", "dep-1"},
		{"rollback", "--digest", testDigest},
	} {
		t.Run(strings.Join(argv, " "), func(t *testing.T) {
			marker := writeFakeBootc(t, "")
			var out, errb bytes.Buffer
			if rc := cmdBootc(&out, &errb, argv); rc != exitUsage {
				t.Fatalf("rc=%d, want %d; stderr=%s", rc, exitUsage, errb.String())
			}
			assertBootcNotExecuted(t, marker)
		})
	}
}

// ------------------------------------------------- Dispatch and help ----------

// TestBootcUnknownSubcommand: unknown subcommand is a usage error (exit 2) and executes nothing.
func TestBootcUnknownSubcommand(t *testing.T) {
	marker := writeFakeBootc(t, "")
	var out, errb bytes.Buffer
	if rc := cmdBootc(&out, &errb, []string{"upgrade"}); rc != exitUsage {
		t.Fatalf("rc=%d, want %d", rc, exitUsage)
	}
	assertBootcNotExecuted(t, marker)
	// Help text must state digest is required for switch (this is the user's first encounter).
	if !strings.Contains(errb.String(), "--digest") {
		t.Errorf("帮助文本应说明 switch 必须带 --digest, got %q", errb.String())
	}
}

// TestBootcNoArgsPrintsUsage: no subcommand -> usage error + help.
func TestBootcNoArgsPrintsUsage(t *testing.T) {
	var out, errb bytes.Buffer
	if rc := cmdBootc(&out, &errb, nil); rc != exitUsage {
		t.Fatalf("rc=%d, want %d", rc, exitUsage)
	}
	for _, want := range []string{"status", "switch", "rollback", "--yes"} {
		if !strings.Contains(errb.String(), want) {
			t.Errorf("帮助文本应包含 %q, got %q", want, errb.String())
		}
	}
}

// TestBootcHelpIsOK: `bootc --help` prints to stdout and exits 0 (consistent with host's other subcommands).
func TestBootcHelpIsOK(t *testing.T) {
	var out, errb bytes.Buffer
	if rc := cmdBootc(&out, &errb, []string{"--help"}); rc != exitOK {
		t.Fatalf("rc=%d, want %d", rc, exitOK)
	}
	if !strings.Contains(out.String(), "bootc") {
		t.Errorf("stdout 应打印 bootc 帮助, got %q", out.String())
	}
}

// ------------------------------------------------- Exit codes and audit -------

// TestBootcWriteExitCodePassesThrough: when bootc itself fails, its exit code is
// passed through (not collapsed to 1), otherwise scripts cannot distinguish "usage
// error" from "runtime failure".
func TestBootcWriteExitCodePassesThrough(t *testing.T) {
	writeFakeBootc(t, `exit 3
`)
	var out, errb bytes.Buffer
	if rc := cmdBootc(&out, &errb, []string{"rollback", "--yes"}); rc != 3 {
		t.Fatalf("rc=%d, want 3(透传子进程退出码)", rc)
	}
}

// TestBootcRunDispatchAndAudit: run() must dispatch bootc to cmdBootc and write a
// host_bootc audit entry (write operations are traceable privileged actions; denials
// also leave a trace).
func TestBootcRunDispatchAndAudit(t *testing.T) {
	marker := writeFakeBootc(t, "")
	logPath := filepath.Join(t.TempDir(), "audit.jsonl")
	t.Setenv(audit.EnvLogPath, logPath)

	code, _, errOut := runCapture(t, "bootc", "rollback")
	if code != exitUsage {
		t.Fatalf("run(bootc rollback) rc=%d, want %d; stderr=%s", code, exitUsage, errOut)
	}
	assertBootcNotExecuted(t, marker)

	recs := readAuditLines(t, logPath, 1)
	if recs[0]["tool"] != "host_bootc" || recs[0]["outcome"] != "denied" {
		t.Fatalf("审计 = %v/%v, want host_bootc/denied", recs[0]["tool"], recs[0]["outcome"])
	}
}

// TestBootcStatusRejectsUnknownFlags: status accepts only --json; any other flag is a usage error.
func TestBootcStatusRejectsUnknownFlags(t *testing.T) {
	marker := writeFakeBootc(t, "")
	var out, errb bytes.Buffer
	if rc := cmdBootc(&out, &errb, []string{"status", "--yaml"}); rc != exitUsage {
		t.Fatalf("rc=%d, want %d; stderr=%s", rc, exitUsage, errb.String())
	}
	assertBootcNotExecuted(t, marker)
}

// TestExtractBootedDeployment: self-evidence takes only stable fields -- the id
// with booted=true in deployments, fallback status.booted.image. Parse failure returns
// empty string (caller turns it into a hint), no panic.
func TestExtractBootedDeployment(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"deployments 取 booted 的 id",
			`{"deployments":[{"id":"dep-1","booted":false},{"id":"dep-2","booted":true}]}`, "dep-2"},
		{"退路 status.booted.image",
			`{"status":{"booted":{"image":"quay.io/x/y@sha256:abc"}}}`,
			"quay.io/x/y@sha256:abc"},
		{"都没有 → 空串", `{"hello":"world"}`, ""},
		{"非法 JSON → 空串", `not json`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractBootedDeployment([]byte(tc.in)); got != tc.want {
				t.Errorf("extractBootedDeployment(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestBootcSubcommandList: subcommands listed in help must match dispatch (drift guard).
func TestBootcSubcommandList(t *testing.T) {
	want := []string{"status", "switch", "rollback"}
	if !slices.Equal(bootcSubcommands, want) {
		t.Fatalf("bootcSubcommands = %v, want %v", bootcSubcommands, want)
	}
}
