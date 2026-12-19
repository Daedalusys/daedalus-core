package main

// package_set_behavior_test.go covers the package.set Propose, Apply, and Rollback behavior paths.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Daedalusys/daedalus-core/internal/tx"
	"github.com/Daedalusys/daedalus-sdk/audit"
	// Required to compile (tx.Step/tx.OpResult assertion types). The Go spec requires
	// all imports to precede other declarations, so they cannot live in a separate
	// group; appended to the header block. bytes/os/path/filepath and audit serve
	// the real-file round trip and E2E audit-chain replay in the Rollback section.
)

// Propose/Apply/Rollback behavior tests follow below; the mock injection contract
// is documented in the package_set.go header (six package-level var seams + geteuid
// + withTxID channel).

// stubRpmQuery overrides the rpmQueryFn injection seam and registers t.Cleanup to
// restore it -- t.Cleanup is semantically equivalent to "restore in defer" (runs
// when the test function returns).
// Production call sites go through the var seam; this helper is the consumer of the
// mock injection contract.
func stubRpmQuery(t *testing.T, fn func(context.Context, string) (bool, string, error)) {
	t.Helper()
	orig := rpmQueryFn
	t.Cleanup(func() { rpmQueryFn = orig })
	rpmQueryFn = fn
}

// TestPackageSet_Propose_HappyInstalled pins the installed-state dual snapshot: before
// echoes each field of the stub (installed=true, version), after maps verb by
// desired_state, and the name argument received by the stub is the parsed value
// (pinning that the query target is the allowlist-validated package name).
func TestPackageSet_Propose_HappyInstalled(t *testing.T) {
	var calls int
	var gotName string
	stubRpmQuery(t, func(_ context.Context, name string) (bool, string, error) {
		calls++
		gotName = name
		return true, "2.4.1-1.fc40", nil
	})

	before, after, err := packageSetAdapter{}.Propose(context.Background(),
		json.RawMessage(`{"name":"htop","desired_state":"present"}`))
	if err != nil {
		t.Fatalf("合法 args + 已装现状不应失败: %v", err)
	}
	if calls != 1 {
		t.Errorf("rpm 查询调用次数 = %d, want 1", calls)
	}
	if gotName != "htop" {
		t.Errorf("传给 rpm 查询的 name = %q, want %q", gotName, "htop")
	}

	var b packageSetBefore
	if err := json.Unmarshal(before, &b); err != nil {
		t.Fatalf("before_state 非法 JSON(%v): %s", err, before)
	}
	if b != (packageSetBefore{Name: "htop", Installed: true, Version: "2.4.1-1.fc40"}) {
		t.Errorf("before = %+v, want {htop true 2.4.1-1.fc40}", b)
	}
	var a packageSetAfter
	if err := json.Unmarshal(after, &a); err != nil {
		t.Fatalf("after_state 非法 JSON(%v): %s", err, after)
	}
	if a != (packageSetAfter{Name: "htop", DesiredState: "present", Verb: "install"}) {
		t.Errorf("after = %+v, want {htop present install}", a)
	}
}

// TestPackageSet_Propose_HappyNotInstalled pins the not-installed shape: the "version"
// key is absent altogether from before (the real omitempty shape; decoded into a map
// to assert key absence rather than struct zero values which cannot tell absent from
// empty string), while installed=false is present; after's verb is decided independently
// by desired_state (absent->remove), proving the two snapshots are independent of the
// stub boolean.
func TestPackageSet_Propose_HappyNotInstalled(t *testing.T) {
	stubRpmQuery(t, func(context.Context, string) (bool, string, error) {
		return false, "", nil
	})

	before, after, err := packageSetAdapter{}.Propose(context.Background(),
		json.RawMessage(`{"name":"htop","desired_state":"absent"}`))
	if err != nil {
		t.Fatalf("合法 args + 未装现状不应失败: %v", err)
	}

	var m map[string]json.RawMessage
	if err := json.Unmarshal(before, &m); err != nil {
		t.Fatalf("before_state 非法 JSON(%v): %s", err, before)
	}
	if _, has := m["version"]; has {
		t.Errorf(`未装时 before 不应含 "version" 键(omitempty 缺席), 实际: %s`, before)
	}
	if _, has := m["installed"]; !has {
		t.Fatalf(`before 缺 "installed" 键(恒在), 实际: %s`, before)
	}
	var installed bool
	if err := json.Unmarshal(m["installed"], &installed); err != nil {
		t.Fatalf("installed 键非布尔(%v): %s", err, m["installed"])
	}
	if installed {
		t.Errorf("installed = true, want false(stub 返回未装)")
	}
	if want := `"name":"htop"`; !strings.Contains(string(before), want) {
		t.Errorf("before 应含 %s, 实际: %s", want, before)
	}

	var a packageSetAfter
	if err := json.Unmarshal(after, &a); err != nil {
		t.Fatalf("after_state 非法 JSON(%v): %s", err, after)
	}
	if a != (packageSetAfter{Name: "htop", DesiredState: "absent", Verb: "remove"}) {
		t.Errorf("after = %+v, want {htop absent remove}(verb 独立于 stub 布尔)", a)
	}
}

// TestPackageSet_Propose_RejectsBadArgs pins the "every rejection happens before the
// rpm query" design contract: the five guard exits (unknown key/trailing data/missing
// field via the parse gate, bad name via the name gate, out-of-table value via the
// triple gate) each yield err != nil + verbatim error prefix + both before/after nil +
// the stub call count stays 0.
func TestPackageSet_Propose_RejectsBadArgs(t *testing.T) {
	cases := []struct {
		name       string
		raw        string
		wantPrefix string
	}{
		{"unknown_field", `{"name":"htop","desired_state":"present","extra":"x"}`, "invalid package.set args: "},
		{"trailing_data", `{"name":"htop","desired_state":"present"}{"name":"nginx","desired_state":"absent"}`, "invalid package.set args: "},
		{"missing_desired_state", `{"name":"htop"}`, "invalid package.set args: "},
		{"bad_name", `{"name":"foo..bar","desired_state":"present"}`, "Invalid package name or pattern"},
		{"unknown_desired_state", `{"name":"htop","desired_state":"weird"}`, "unknown desired_state"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			stubRpmQuery(t, func(context.Context, string) (bool, string, error) {
				calls++
				return true, "stub-must-not-run", nil
			})

			before, after, err := packageSetAdapter{}.Propose(context.Background(), json.RawMessage(tc.raw))
			if err == nil {
				t.Fatalf("非法 args 必须被拒: raw=%s", tc.raw)
			}
			if !strings.HasPrefix(err.Error(), tc.wantPrefix) {
				t.Errorf("错误串 = %q, want 以 %q 开头", err.Error(), tc.wantPrefix)
			}
			if before != nil || after != nil {
				t.Errorf("拒绝时双快照必须为 nil, got before=%s after=%s", before, after)
			}
			if calls != 0 {
				t.Errorf("守卫拒绝时 rpm 查询调用次数 = %d, want 0(查询必须排在全部守卫之后)", calls)
			}
		})
	}
}

// TestPackageSet_Propose_RpmQueryError pins that a query failure propagates verbatim:
// the stub errors -> the same error passes through (not wrapped, not swallowed), both
// snapshots nil, no panic (this test returning at all proves no panic).
func TestPackageSet_Propose_RpmQueryError(t *testing.T) {
	stubErr := errors.New("rpm 查询执行失败: rpmdb locked")
	stubRpmQuery(t, func(context.Context, string) (bool, string, error) {
		return false, "", stubErr
	})

	before, after, err := packageSetAdapter{}.Propose(context.Background(),
		json.RawMessage(`{"name":"htop","desired_state":"present"}`))
	if err == nil {
		t.Fatal("rpm 查询失败必须原样上抛 error, 绝不谎报现状")
	}
	if err.Error() != stubErr.Error() {
		t.Errorf("错误串 = %q, want 同字透传 %q", err.Error(), stubErr.Error())
	}
	if before != nil || after != nil {
		t.Errorf("查询失败时双快照必须为 nil, got before=%s after=%s", before, after)
	}
}

// applyTxID is the transaction id carried in happy-path ctx: 16 lowercase hex digits,
// the same shape as the tx log id gate -- the sidecar triple assertion compares the
// txID component verbatim, so a real shape is used rather than an arbitrary string.
const applyTxID = "0a1b2c3d4e5f6071"

// applyStubs describes the stub behavior of the four injection seams; the zero value
// is the "full happy path" default: euid=0 (root), dnf returns a zero OpResult (rc=0,
// no output), history id returns histID, and the read/write seams inject no failure.
type applyStubs struct {
	euid    int
	dnf     tx.OpResult
	histID  int64
	histErr error
	sideErr error
}

// applySpy captures arguments and counts when the four seams are called -- the argv
// verbatim, the sidecar triple values, and the physically zero calls on failure paths
// all rely on it for assertions.
type applySpy struct {
	dnfCalls   int
	dnfArgs    []string
	histCalls  int
	histVerb   string
	histName   string
	sideCalls  int
	sideTxID   string
	sideIndex  int
	sideHistID int64
}

// stubApplyDeps overrides the four package-level vars geteuid/dnfExecFn/
// readDnfHistoryIDFn/writeDnfHistorySidecarFn (the consumer of the mock injection
// contract), registering t.Cleanup per seam to restore the original value -- one
// restore per seam, preventing cross-test state leakage.
// Never bypass the var to call the original function directly (then the mock would
// not take effect).
func stubApplyDeps(t *testing.T, st applyStubs) *applySpy {
	t.Helper()
	spy := &applySpy{}

	origEuid := geteuid
	t.Cleanup(func() { geteuid = origEuid })
	geteuid = func() int { return st.euid }

	origDnf := dnfExecFn
	t.Cleanup(func() { dnfExecFn = origDnf })
	dnfExecFn = func(_ context.Context, args ...string) tx.OpResult {
		spy.dnfCalls++
		spy.dnfArgs = append([]string(nil), args...)
		return st.dnf
	}

	origHist := readDnfHistoryIDFn
	t.Cleanup(func() { readDnfHistoryIDFn = origHist })
	readDnfHistoryIDFn = func(_ context.Context, wantVerb, wantName string) (int64, error) {
		spy.histCalls++
		spy.histVerb, spy.histName = wantVerb, wantName
		if st.histErr != nil {
			return 0, st.histErr
		}
		return st.histID, nil
	}

	origSide := writeDnfHistorySidecarFn
	t.Cleanup(func() { writeDnfHistorySidecarFn = origSide })
	writeDnfHistorySidecarFn = func(txID string, stepIndex int, id int64) error {
		spy.sideCalls++
		spy.sideTxID, spy.sideIndex, spy.sideHistID = txID, stepIndex, id
		return st.sideErr
	}

	return spy
}

// applyArgsJSON builds the wire shape of step.Args (two-key schema, htop always passing the name gate).
func applyArgsJSON(desiredState string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"name":"htop","desired_state":%q}`, desiredState))
}

// runApplyHappy drives one fully happy-path Apply (euid=0 + dnf rc=0 with Stdout +
// history id=42 + sidecar write success); ctx carries the transaction id via withTxID.
// The verb/triple assertions stay in each test function. stepIndex takes distinct
// non-zero values, proving the sidecar triple's second component really carries
// step.Index and not any default.
func runApplyHappy(t *testing.T, desiredState string, stepIndex int) (tx.OpResult, *applySpy) {
	t.Helper()
	spy := stubApplyDeps(t, applyStubs{
		euid:   0,
		dnf:    tx.OpResult{Stdout: "Complete!"},
		histID: 42,
	})
	res := packageSetAdapter{}.Apply(withTxID(context.Background(), applyTxID),
		tx.Step{Index: stepIndex, Adapter: "package.set", Args: applyArgsJSON(desiredState)})
	return res, spy
}

// assertDnfArgv pins the argv received by the dnf injection seam verbatim =
// [verb, "-y", "htop"] (variadic argument snapshot, serialized with %q so failure
// messages are directly readable).
func assertDnfArgv(t *testing.T, spy *applySpy, verb string) {
	t.Helper()
	want := fmt.Sprintf("%q", []string{verb, "-y", "htop"})
	if got := fmt.Sprintf("%q", spy.dnfArgs); spy.dnfCalls != 1 || got != want {
		t.Fatalf("dnf 注入缝实参 = %s (calls=%d), want %s (calls=1)", got, spy.dnfCalls, want)
	}
}

// TestPackageSet_Apply_RejectsNonRoot pins the root gate: the geteuid seam flipped to
// 1000 -> rc=1 + verbatim locked error string (full-equality implies the "requires
// root" substring), and all three seams dnf/history/sidecar are physically not called
// -- the gate precedes every side effect.
func TestPackageSet_Apply_RejectsNonRoot(t *testing.T) {
	spy := stubApplyDeps(t, applyStubs{euid: 1000, histID: 42})
	res := packageSetAdapter{}.Apply(withTxID(context.Background(), applyTxID),
		tx.Step{Index: 1, Adapter: "package.set", Args: applyArgsJSON("present")})
	if res.Returncode != 1 {
		t.Fatalf("非 root 必须 rc=1, got %+v", res)
	}
	if want := "package.set requires root (euid=0); re-run via sudo"; res.Error != want {
		t.Errorf("错误串 = %q, want 逐字 %q", res.Error, want)
	}
	if spy.dnfCalls != 0 || spy.histCalls != 0 || spy.sideCalls != 0 {
		t.Errorf("非 root 拒绝时三条副作用缝必须零调用, got dnf=%d hist=%d side=%d",
			spy.dnfCalls, spy.histCalls, spy.sideCalls)
	}
}

// TestPackageSet_Apply_HappyInstall pins the present->install chain: rc=0 no error,
// dnf Stdout passes through unchanged on success (same convention as service.set
// Apply), argv verbatim ["install","-y","htop"], sidecar triple values
// (applyTxID, step.Index=3, 42).
func TestPackageSet_Apply_HappyInstall(t *testing.T) {
	res, spy := runApplyHappy(t, "present", 3)
	if res.Returncode != 0 || res.Error != "" {
		t.Fatalf("全 happy 链路必须 rc=0 无 error, got %+v", res)
	}
	if res.Stdout != "Complete!" {
		t.Errorf("dnf Stdout 应原样透传, got %q", res.Stdout)
	}
	assertDnfArgv(t, spy, "install")
	if spy.sideCalls != 1 || spy.sideTxID != applyTxID || spy.sideIndex != 3 || spy.sideHistID != 42 {
		t.Errorf("sidecar 三元组 = (%q, %d, %d) calls=%d, want (%q, 3, 42) calls=1",
			spy.sideTxID, spy.sideIndex, spy.sideHistID, spy.sideCalls, applyTxID)
	}
}

// TestPackageSet_Apply_HappyAbsent pins that the absent->remove verb mapping reaches the real argv.
func TestPackageSet_Apply_HappyAbsent(t *testing.T) {
	res, spy := runApplyHappy(t, "absent", 5)
	if res.Returncode != 0 || res.Error != "" {
		t.Fatalf("absent 全 happy 链路必须 rc=0 无 error, got %+v", res)
	}
	assertDnfArgv(t, spy, "remove")
	if spy.sideCalls != 1 || spy.sideIndex != 5 {
		t.Errorf("sidecar 必须落一次且 Index 分量搬运 step.Index=5, got calls=%d index=%d",
			spy.sideCalls, spy.sideIndex)
	}
}

// TestPackageSet_Apply_HappyLatest pins that the latest->upgrade verb mapping reaches the real argv.
func TestPackageSet_Apply_HappyLatest(t *testing.T) {
	res, spy := runApplyHappy(t, "latest", 7)
	if res.Returncode != 0 || res.Error != "" {
		t.Fatalf("latest 全 happy 链路必须 rc=0 无 error, got %+v", res)
	}
	assertDnfArgv(t, spy, "upgrade")
	if spy.sideCalls != 1 || spy.sideIndex != 7 {
		t.Errorf("sidecar 必须落一次且 Index 分量搬运 step.Index=7, got calls=%d index=%d",
			spy.sideCalls, spy.sideIndex)
	}
}

// TestPackageSet_Apply_RejectsBadDesiredState pins that the triple gate's re-check also
// takes effect on the Apply side (euid stubbed to 0, excluding a false green from
// "mistakenly rejected by the root gate"): the error string shares the Propose-side
// source verbatim, and dnf plus the subsequent two seams are not called.
func TestPackageSet_Apply_RejectsBadDesiredState(t *testing.T) {
	spy := stubApplyDeps(t, applyStubs{euid: 0, histID: 42})
	res := packageSetAdapter{}.Apply(withTxID(context.Background(), applyTxID),
		tx.Step{Index: 1, Adapter: "package.set", Args: applyArgsJSON("weird")})
	if res.Returncode != 1 {
		t.Fatalf(`表外 desired_state "weird" 必须 rc=1, got %+v`, res)
	}
	if want := `unknown desired_state "weird" (v1 支持 present|absent|latest)`; res.Error != want {
		t.Errorf("错误串 = %q, want 逐字 %q", res.Error, want)
	}
	if !strings.Contains(res.Error, "unknown desired_state") {
		t.Errorf("错误串必须含 %q, got %q", "unknown desired_state", res.Error)
	}
	if spy.dnfCalls != 0 || spy.histCalls != 0 || spy.sideCalls != 0 {
		t.Errorf("守卫拒绝时三条副作用缝必须零调用, got dnf=%d hist=%d side=%d",
			spy.dnfCalls, spy.histCalls, spy.sideCalls)
	}
}

// TestPackageSet_Apply_DnfExecFails pins verbatim passthrough of a dnf failure: the
// stub returns rc=1 with Stderr -> the returned OpResult is wholly equal to the stub
// value (rc/Stdout/Stderr/Error unchanged), and the read/sidecar seams are not called
// -- a dnf failure never enters the sidecar path (a failed transaction has no rollback
// material to write).
func TestPackageSet_Apply_DnfExecFails(t *testing.T) {
	boom := tx.OpResult{Returncode: 1, Stderr: "Error: Unable to find a match: htop"}
	spy := stubApplyDeps(t, applyStubs{euid: 0, dnf: boom, histID: 42})
	res := packageSetAdapter{}.Apply(withTxID(context.Background(), applyTxID),
		tx.Step{Index: 1, Adapter: "package.set", Args: applyArgsJSON("present")})
	if res != boom {
		t.Errorf("dnf 失败必须整 OpResult 原样透传, got %+v, want %+v", res, boom)
	}
	assertDnfArgv(t, spy, "install")
	if spy.histCalls != 0 {
		t.Errorf("dnf 失败后不得读取 history id, got histCalls=%d", spy.histCalls)
	}
	if spy.sideCalls != 0 {
		t.Errorf("dnf 失败后不得进 sidecar 路径(critical #1 守门), got sideCalls=%d", spy.sideCalls)
	}
}

// TestPackageSet_Apply_HistoryIDReadFails pins the first failure branch of critical #1:
// reading the history id errors -> rc=1 + verbatim prefix "rollback unavailable: dnf
// history cannot be captured: " + the raw error detail passes through, and the
// writeDnfHistorySidecarFn counter stays 0 -- with no id, never persist a sidecar.
// The successful dnf Stdout stays on the passed-through res for auditing.
func TestPackageSet_Apply_HistoryIDReadFails(t *testing.T) {
	spy := stubApplyDeps(t, applyStubs{
		euid:    0,
		dnf:     tx.OpResult{Stdout: "Complete!"},
		histErr: errors.New("dnf history 执行失败: rpmdb locked"),
	})
	res := packageSetAdapter{}.Apply(withTxID(context.Background(), applyTxID),
		tx.Step{Index: 1, Adapter: "package.set", Args: applyArgsJSON("present")})
	if res.Returncode != 1 {
		t.Fatalf("history id 读取失败必须整体判 Apply 失败, got %+v", res)
	}
	const prefix = "rollback unavailable: dnf history cannot be captured: "
	if !strings.HasPrefix(res.Error, prefix) {
		t.Errorf("错误串 = %q, want 以逐字前缀 %q 开头", res.Error, prefix)
	}
	if !strings.Contains(res.Error, "rpmdb locked") {
		t.Errorf("原始错误细节必须透传进错误串, got %q", res.Error)
	}
	if spy.sideCalls != 0 {
		t.Errorf("read 失败时 sidecar 缝必须未被调用(plan 逐字要求), got sideCalls=%d", spy.sideCalls)
	}
	if res.Stdout != "Complete!" {
		t.Errorf("dnf 成功输出应保留供审计, got Stdout=%q", res.Stdout)
	}
}

// TestPackageSet_Apply_SidecarWriteFails pins the second failure branch of critical #1:
// a sidecar write failure -> Returncode==1 + verbatim prefix "rollback unavailable:
// dnf history sidecar write failed: " + **never report success** (dnf has actually
// changed the system but the rollback material did not persist; reporting success
// would manufacture an unrollbackable transaction).
func TestPackageSet_Apply_SidecarWriteFails(t *testing.T) {
	spy := stubApplyDeps(t, applyStubs{
		euid:    0,
		dnf:     tx.OpResult{Stdout: "Complete!"},
		histID:  42,
		sideErr: errors.New("permission denied"),
	})
	res := packageSetAdapter{}.Apply(withTxID(context.Background(), applyTxID),
		tx.Step{Index: 1, Adapter: "package.set", Args: applyArgsJSON("present")})
	if res.Returncode != 1 {
		t.Fatalf("sidecar 写失败绝不返 success, got rc=%d error=%q", res.Returncode, res.Error)
	}
	const prefix = "rollback unavailable: dnf history sidecar write failed: "
	if !strings.HasPrefix(res.Error, prefix) {
		t.Errorf("错误串 = %q, want 以逐字前缀 %q 开头", res.Error, prefix)
	}
	if !strings.Contains(res.Error, "permission denied") {
		t.Errorf("原始错误细节必须透传进错误串, got %q", res.Error)
	}
	if spy.sideCalls != 1 {
		t.Errorf("sidecar 缝应恰被尝试一次, got sideCalls=%d", spy.sideCalls)
	}
}

// TestPackageSet_Apply_MissingTxIDCtx: a bare context.Background() (txID not passed) ->
// rc=1 + verbatim locked error string, and the dnf seam is not called -- the gate sits
// before every dnf side effect: with no txID, never run dnf first, or it would create
// an unrollbackable fait accompli. euid stubbed to 0 to exclude a false green from
// being rejected by the root gate.
func TestPackageSet_Apply_MissingTxIDCtx(t *testing.T) {
	spy := stubApplyDeps(t, applyStubs{euid: 0, histID: 42})
	res := packageSetAdapter{}.Apply(context.Background(),
		tx.Step{Index: 1, Adapter: "package.set", Args: applyArgsJSON("present")})
	if res.Returncode != 1 {
		t.Fatalf("txID 缺失必须 fail-closed rc=1, got %+v", res)
	}
	if want := "rollback unavailable: tx id 未透传"; res.Error != want {
		t.Errorf("错误串 = %q, want 逐字 %q", res.Error, want)
	}
	if spy.dnfCalls != 0 || spy.histCalls != 0 || spy.sideCalls != 0 {
		t.Errorf("txID 守门必须排在 dnf 之前, got dnf=%d hist=%d side=%d",
			spy.dnfCalls, spy.histCalls, spy.sideCalls)
	}
}

// TestPackageSet_Apply_HistoryCmdlineMismatchFailClosed pins the call-site contract: the
// real readDnfHistoryID raises a "mismatch with this transaction command" error when
// the last row's Command line does not match this transaction (its own behavior is
// pinned by package_set_exec_test.go) -- Apply must pass the verb actually issued and
// the package name to the injection seam (the stub asserts it receives
// wantVerb=="install"/wantName=="htop", proving the new parameters really flow from
// the call site), and failure takes the same family of channel as HistoryIDReadFails:
// rc=1 + verbatim prefix + zero sidecar calls.
func TestPackageSet_Apply_HistoryCmdlineMismatchFailClosed(t *testing.T) {
	spy := stubApplyDeps(t, applyStubs{
		euid: 0,
		dnf:  tx.OpResult{Stdout: "Complete!"},
		histErr: errors.New(
			`dnf history 末行 Command line "remove -y vim" 与本次事务命令不符(期望 install htop), 捕获不可信`),
	})
	res := packageSetAdapter{}.Apply(withTxID(context.Background(), applyTxID),
		tx.Step{Index: 1, Adapter: "package.set", Args: applyArgsJSON("present")})
	if res.Returncode != 1 {
		t.Fatalf("捕获不可信必须整体判 Apply 失败, got %+v", res)
	}
	const prefix = "rollback unavailable: dnf history cannot be captured: "
	if !strings.HasPrefix(res.Error, prefix) {
		t.Errorf("错误串 = %q, want 以逐字前缀 %q 开头", res.Error, prefix)
	}
	if !strings.Contains(res.Error, "与本次事务命令不符") {
		t.Errorf("相关性校验细节必须透传进错误串, got %q", res.Error)
	}
	if spy.histCalls != 1 || spy.histVerb != "install" || spy.histName != "htop" {
		t.Errorf("调用点必须把本次实发 verb/name 透传给捕获缝, got calls=%d verb=%q name=%q",
			spy.histCalls, spy.histVerb, spy.histName)
	}
	if spy.sideCalls != 0 {
		t.Errorf("捕获不可信时 sidecar 缝必须未被调用, got sideCalls=%d", spy.sideCalls)
	}
}

//
// The Rollback gate order is the contract: triple re-validation -> geteuid ->
// txIDFromCtx -> readDnfHistorySidecar (real file read) -> dnfHistoryExistsFn probe ->
// dispatch (undo passthrough / remove best-effort / absent strict error). The sidecar
// read gate sits before the probe, and the probe before every dnf action -- each
// negative test locks this via the corresponding seam's zero-call count.
// The read side has no mock seam: tests set DAEDALUS_TX_DIR to a temp root and write
// and read for real, closer to production round-trip behavior.

// isolateTxDir points the transaction root at an isolated temp directory (first in the
// dirs override chain; the value must be an absolute path).
// Rollback/E2E tests always go through this helper first, preventing sidecar/tx journal
// writes into $HOME or system paths.
func isolateTxDir(t *testing.T) {
	t.Helper()
	t.Setenv("DAEDALUS_TX_DIR", t.TempDir())
}

// seedSidecar pre-populates rollback material with the real writeDnfHistorySidecar
// (same source and format as production readDnfHistorySidecar:
// `<txID>-<stepIndex>.dnf_history_id`, content is a bare decimal id). Calls the
// original function directly rather than the var seam: overriding does not interfere,
// and real file IO has zero system side effects.
func seedSidecar(t *testing.T, txID string, stepIndex int, id int64) {
	t.Helper()
	if err := writeDnfHistorySidecar(txID, stepIndex, id); err != nil {
		t.Fatalf("预置 sidecar 失败: %v", err)
	}
}

// existsSpy captures the call count and most recent arguments of the dnfHistoryExistsFn
// probe seam -- it backs the assertions "no probe when the gate rejects" (exists
// calls==0) and "the probe receives the id really read from the sidecar".
type existsSpy struct {
	calls  int
	lastID int64
}

// stubRollbackExists overrides the sixth injection seam dnfHistoryExistsFn (the four
// seams combined by stubApplyDeps exclude the probe seam; the Rollback section
// overrides it separately), returning fixed probe behavior + restoring the original
// via t.Cleanup.
func stubRollbackExists(t *testing.T, exists bool, probeErr error) *existsSpy {
	t.Helper()
	spy := &existsSpy{}
	orig := dnfHistoryExistsFn
	t.Cleanup(func() { dnfHistoryExistsFn = orig })
	dnfHistoryExistsFn = func(_ context.Context, id int64) (bool, error) {
		spy.calls++
		spy.lastID = id
		return exists, probeErr
	}
	return spy
}

// runRollback drives one Rollback with the given ctx (whether ctx came from withTxID is
// left to each test, on the same channel as production cmdRollback's injection point).
func runRollback(ctx context.Context, desiredState string, stepIndex int) tx.OpResult {
	return packageSetAdapter{}.Rollback(ctx,
		tx.Step{Index: stepIndex, Adapter: "package.set", Args: applyArgsJSON(desiredState)})
}

// assertUndoArgv pins the dnf injection seam arguments verbatim = [history, undo, -y,
// 42] -- "42" can only come from a real sidecar round trip (readDnfHistorySidecar has
// no mock seam), so this assertion also pins the read-side parsing.
func assertUndoArgv(t *testing.T, spy *applySpy) {
	t.Helper()
	want := fmt.Sprintf("%q", []string{"history", "undo", "-y", "42"})
	if got := fmt.Sprintf("%q", spy.dnfArgs); spy.dnfCalls != 1 || got != want {
		t.Fatalf("dnf 注入缝实参 = %s (calls=%d), want %s (calls=1)", got, spy.dnfCalls, want)
	}
}

// isHex64 reports whether s is exactly 64 lowercase hex digits (the shape contract of entry_hash/prev_hash).
func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	return strings.IndexFunc(s, func(r rune) bool {
		return !strings.ContainsRune("0123456789abcdef", r)
	}) < 0
}

// TestPackageSet_Rollback_HappyUndo pins the undo main branch: real sidecar (id=42) +
// probe exists=true -> argv verbatim ["history","undo","-y","42"], the whole dnf
// OpResult passes through unchanged, the probe received the id really read from the
// sidecar, and the sidecar write seam is not called (a consumer-only contract).
func TestPackageSet_Rollback_HappyUndo(t *testing.T) {
	isolateTxDir(t)
	seedSidecar(t, applyTxID, 2, 42)
	want := tx.OpResult{Stdout: "Undone"}
	spy := stubApplyDeps(t, applyStubs{euid: 0, dnf: want})
	ex := stubRollbackExists(t, true, nil)

	res := runRollback(withTxID(context.Background(), applyTxID), "present", 2)
	if res != want {
		t.Errorf("undo 结果必须整 OpResult 原样透传, got %+v, want %+v", res, want)
	}
	assertUndoArgv(t, spy)
	if ex.calls != 1 || ex.lastID != 42 {
		t.Errorf("探测缝 = calls %d id %d, want 1 次且 id=42(来自 sidecar 真读)", ex.calls, ex.lastID)
	}
	if spy.sideCalls != 0 {
		t.Errorf("Rollback 是纯消费侧, sidecar 写必须零调用, got sideCalls=%d", spy.sideCalls)
	}
}

// TestPackageSet_Rollback_BestEffortAfterHistoryCleanup pins the best-effort dispatch
// after history cleanup: probe exists=false + both desired_state=present/latest go to
// remove -y htop as the fallback (uninstalling what was installed returns to the
// absent state), and rc=0 passes through as success.
func TestPackageSet_Rollback_BestEffortAfterHistoryCleanup(t *testing.T) {
	for _, state := range []string{"present", "latest"} {
		t.Run(state, func(t *testing.T) {
			isolateTxDir(t)
			seedSidecar(t, applyTxID, 1, 42)
			spy := stubApplyDeps(t, applyStubs{euid: 0, dnf: tx.OpResult{Stdout: "Complete!"}})
			ex := stubRollbackExists(t, false, nil)

			res := runRollback(withTxID(context.Background(), applyTxID), state, 1)
			if res.Returncode != 0 || res.Error != "" {
				t.Fatalf("兜底成功必须 rc=0 无 error, got %+v", res)
			}
			assertDnfArgv(t, spy, "remove")
			if ex.calls != 1 || ex.lastID != 42 {
				t.Errorf("探测缝 = calls %d id %d, want 1 次且 id=42(先探测再分流)", ex.calls, ex.lastID)
			}
			if spy.sideCalls != 0 {
				t.Errorf("兜底分支同样不得写 sidecar, got sideCalls=%d", spy.sideCalls)
			}
		})
	}
}

// TestPackageSet_Rollback_AbsentNoFallback pins the strict absent gate:
// exists=false + absent -> strict error, rc=1, verbatim long string (full-equality
// assertion), and the dnf seam is physically not called -- dnf remove on an
// already-absent package is a no-op, and a fallback would misreport "nothing rolled
// back" as a successful rollback.
// The dnf stub deliberately returns rc=0: if the dispatch were broken, the call-count
// assertion would fail first.
func TestPackageSet_Rollback_AbsentNoFallback(t *testing.T) {
	isolateTxDir(t)
	seedSidecar(t, applyTxID, 0, 42)
	spy := stubApplyDeps(t, applyStubs{euid: 0, dnf: tx.OpResult{Stdout: "must-not-run"}})
	stubRollbackExists(t, false, nil)

	res := runRollback(withTxID(context.Background(), applyTxID), "absent", 0)
	if res.Returncode != 1 {
		t.Fatalf("absent 不可逆必须 rc=1, got %+v", res)
	}
	if want := "rollback 不可逆：desired_state=absent 的 rollback 在 dnf history 清理后无可靠回滚手段（dnf remove 对已 absent 包是空操作会误报 success，dnf install 又需要版本信息；强制要求人工处理）"; res.Error != want {
		t.Errorf("错误串 = %q, want 逐字 %q", res.Error, want)
	}
	if spy.dnfCalls != 0 {
		t.Errorf("absent 分支 dnf 必须物理零调用(C1 守门: 空操作兜底=误报 success), got dnfCalls=%d", spy.dnfCalls)
	}
	if spy.sideCalls != 0 {
		t.Errorf("absent 分支不得写 sidecar, got sideCalls=%d", spy.sideCalls)
	}
}

// TestPackageSet_Rollback_RejectsNonRoot pins the root gate: the geteuid seam flipped to
// 1000 -> rc=1 + verbatim error string (same source as the Apply side), and the
// probe/dnf/sidecar-write seams are physically not called -- the gate precedes the real
// sidecar read and every side effect. The sidecar is pre-seeded, excluding a false
// green from "rejected for the missing file".
func TestPackageSet_Rollback_RejectsNonRoot(t *testing.T) {
	isolateTxDir(t)
	seedSidecar(t, applyTxID, 1, 42)
	spy := stubApplyDeps(t, applyStubs{euid: 1000})
	ex := stubRollbackExists(t, true, nil)

	res := runRollback(withTxID(context.Background(), applyTxID), "present", 1)
	if res.Returncode != 1 {
		t.Fatalf("非 root 必须 rc=1, got %+v", res)
	}
	if want := "package.set requires root (euid=0); re-run via sudo"; res.Error != want {
		t.Errorf("错误串 = %q, want 逐字 %q", res.Error, want)
	}
	if spy.dnfCalls != 0 || ex.calls != 0 || spy.sideCalls != 0 {
		t.Errorf("非 root 拒绝时探测/dnf/sidecar 缝必须零调用, got dnf=%d exists=%d side=%d",
			spy.dnfCalls, ex.calls, spy.sideCalls)
	}
}

// TestPackageSet_Rollback_NoSidecar pins the sidecar read gate: the sidecar file is
// missing -> strict rc=1 + Error verbatim (no interpolation), read-failure detail
// through the Stderr diagnostic channel, and **no probe, no fallback** (both exists and
// dnf calls are zero) -- no rollback material means the trail ends there.
func TestPackageSet_Rollback_NoSidecar(t *testing.T) {
	isolateTxDir(t) // Deliberately not seeded: this case pins the file-absent state
	spy := stubApplyDeps(t, applyStubs{euid: 0, dnf: tx.OpResult{Stdout: "must-not-run"}})
	ex := stubRollbackExists(t, true, nil)

	res := runRollback(withTxID(context.Background(), applyTxID), "present", 9)
	if res.Returncode != 1 {
		t.Fatalf("sidecar 缺失必须 fail-closed rc=1, got %+v", res)
	}
	if want := "rollback 缺少 dnf history id（sidecar 不存在或不可读）"; res.Error != want {
		t.Errorf("错误串 = %q, want 逐字 %q", res.Error, want)
	}
	if res.Stderr == "" {
		t.Errorf("读失败细节必须走 Stderr 诊断通道(Error 保持逐字), got 空")
	}
	if ex.calls != 0 {
		t.Errorf("sidecar 缺失时不得探测 history(读门排在探测之前), got existsCalls=%d", ex.calls)
	}
	if spy.dnfCalls != 0 {
		t.Errorf("sidecar 缺失时不得兜底动 dnf(review important #3), got dnfCalls=%d", spy.dnfCalls)
	}
}

// TestPackageSet_Rollback_HistoryUndoFails pins verbatim passthrough of an undo failure:
// dnf returns rc=1 with Stderr -> the whole OpResult passes through equal (no swallowed
// error, no rewrite), argv is still the four-part undo.
func TestPackageSet_Rollback_HistoryUndoFails(t *testing.T) {
	isolateTxDir(t)
	seedSidecar(t, applyTxID, 1, 42)
	boom := tx.OpResult{Returncode: 1, Stderr: "conflicts with installed package"}
	spy := stubApplyDeps(t, applyStubs{euid: 0, dnf: boom})
	stubRollbackExists(t, true, nil)

	res := runRollback(withTxID(context.Background(), applyTxID), "present", 1)
	if res != boom {
		t.Errorf("undo 失败必须整 OpResult 原样透传(不吞), got %+v, want %+v", res, boom)
	}
	assertUndoArgv(t, spy)
}

// TestPackageSet_Rollback_BestEffortFails pins the fallback failure shape: exists=false + present
// + remove rc=1 -> Error is a two-part concatenation (full-equality implies the
// "rollback-dependent dnf history was cleaned up" prefix and the remove fallback
// failure detail "rpmdb locked", with the id interpolated verbatim), and rc keeps the
// passed-through value 1.
func TestPackageSet_Rollback_BestEffortFails(t *testing.T) {
	isolateTxDir(t)
	seedSidecar(t, applyTxID, 1, 42)
	spy := stubApplyDeps(t, applyStubs{euid: 0, dnf: tx.OpResult{Returncode: 1, Stderr: "rpmdb locked"}})
	stubRollbackExists(t, false, nil)

	res := runRollback(withTxID(context.Background(), applyTxID), "present", 1)
	if res.Returncode != 1 {
		t.Fatalf("兜底失败必须 rc=1, got %+v", res)
	}
	if want := "rollback 依赖的 dnf history 已清理（id=42），且 remove 兜底失败：rpmdb locked"; res.Error != want {
		t.Errorf("错误串 = %q, want 逐字 %q", res.Error, want)
	}
	assertDnfArgv(t, spy, "remove")
}

// TestPackageSet_Rollback_MissingTxIDCtx (symmetric with the Apply-side case of the same
// name): a bare ctx -> rc=1 + verbatim string, and the probe/dnf/sidecar seams are not
// called -- the txID gate precedes the sidecar read, so nothing downstream of the read
// should happen. euid stubbed to 0 excludes a false green from the root gate; the
// pre-seeded sidecar proves the rejection comes from the missing txID in ctx, not a
// missing file.
func TestPackageSet_Rollback_MissingTxIDCtx(t *testing.T) {
	isolateTxDir(t)
	seedSidecar(t, applyTxID, 1, 42)
	spy := stubApplyDeps(t, applyStubs{euid: 0})
	ex := stubRollbackExists(t, true, nil)

	res := runRollback(context.Background(), "present", 1)
	if res.Returncode != 1 {
		t.Fatalf("txID 缺失必须 fail-closed rc=1, got %+v", res)
	}
	if want := "rollback unavailable: tx id 未透传"; res.Error != want {
		t.Errorf("错误串 = %q, want 逐字 %q", res.Error, want)
	}
	if spy.dnfCalls != 0 || ex.calls != 0 || spy.sideCalls != 0 {
		t.Errorf("txID 守门必须排在 sidecar 读与探测之前, got dnf=%d exists=%d side=%d",
			spy.dnfCalls, ex.calls, spy.sideCalls)
	}
}

// TestPackageSet_EndToEnd_AuditChain pins the end-to-end evidence chain:
// a real JSONL audit file (audit subsystem not mocked), cmdBegin->cmdPropose->cmdApply->
// cmdRollback all exit code 0 across four steps, audit.Verify replays the whole chain
// cleanly, chain length >= 4, every in-tx entry shares the same TxID, and the last
// entry's prev_hash links to the second-to-last entry_hash (64 hex shape).
//
// Note: **do not** mock writeDnfHistorySidecarFn to return a fake id: then Rollback's
// real readDnfHistorySidecar would not find the file and the in-process chain breaks.
// This test does not override that seam; Apply really writes the sidecar to the
// DAEDALUS_TX_DIR temp root (pure file IO, zero system side effects) and Rollback
// really reads it -- the dnf seam arguments containing "history undo -y 42" verbatim
// are the ironclad proof of the round trip (42 can only come from a real file, and the
// probe stub only accepts id==42).
//
// The error-string shape of the three-state probe error (dnfHistoryExistsFn returning
// err) is not pinned in this file.
func TestPackageSet_EndToEnd_AuditChain(t *testing.T) {
	isolateTxDir(t)
	logPath := filepath.Join(t.TempDir(), "audit.jsonl")
	t.Setenv(audit.EnvLogPath, logPath)

	// The five mock seams: root gate / rpm status / dnf process / history id capture / history probe.
	// writeDnfHistorySidecarFn and readDnfHistorySidecar are left unguarded (the latter has no var seam): real round trip.
	origEuid := geteuid
	t.Cleanup(func() { geteuid = origEuid })
	geteuid = func() int { return 0 }

	origRpm := rpmQueryFn
	t.Cleanup(func() { rpmQueryFn = origRpm })
	rpmQueryFn = func(context.Context, string) (bool, string, error) { return false, "", nil }

	var dnfArgvs []string
	origDnf := dnfExecFn
	t.Cleanup(func() { dnfExecFn = origDnf })
	dnfExecFn = func(_ context.Context, args ...string) tx.OpResult {
		dnfArgvs = append(dnfArgvs, strings.Join(args, " "))
		return tx.OpResult{Stdout: "Complete!"}
	}

	origHist := readDnfHistoryIDFn
	t.Cleanup(func() { readDnfHistoryIDFn = origHist })
	readDnfHistoryIDFn = func(context.Context, string, string) (int64, error) { return 42, nil }

	origEx := dnfHistoryExistsFn
	t.Cleanup(func() { dnfHistoryExistsFn = origEx })
	dnfHistoryExistsFn = func(_ context.Context, id int64) (bool, error) { return id == 42, nil }

	// Driver chain: calls the four subcommand orchestration functions directly (same process, same functions as production; the txID injection point uses the real channel).
	var out, errBuf bytes.Buffer
	if code := cmdBegin(&out, &errBuf); code != exitOK {
		t.Fatalf("begin 退出码 = %d; stderr: %s", code, errBuf.String())
	}
	var doc beginDoc
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &doc); err != nil {
		t.Fatalf("begin stdout 非 beginDoc JSON: %v (%q)", err, out.String())
	}
	txID := doc.TxID

	out.Reset()
	errBuf.Reset()
	if code := cmdPropose([]string{txID, "package.set", string(applyArgsJSON("present"))}, &out, &errBuf); code != exitOK {
		t.Fatalf("propose 退出码 = %d; stderr: %s", code, errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := cmdApply([]string{txID}, &out, &errBuf); code != exitOK {
		t.Fatalf("apply 退出码 = %d; stderr: %s", code, errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := cmdRollback([]string{txID}, &out, &errBuf); code != exitOK {
		t.Fatalf("rollback 退出码 = %d; stderr: %s", code, errBuf.String())
	}

	// dnf process seam observation: install really issues and undo carries the 42 really read back (ironclad proof of the sidecar round trip).
	if len(dnfArgvs) != 2 || dnfArgvs[0] != "install -y htop" || dnfArgvs[1] != "history undo -y 42" {
		t.Fatalf("dnf 缝调用序列 = %q, want [install -y htop, history undo -y 42]", dnfArgvs)
	}

	// The audit file exists + whole-chain Verify replay (global chain + per-transaction dual chain, including genesis seeding).
	if _, err := os.Stat(logPath); err != nil {
		t.Fatalf("审计日志未生成: %v", err)
	}
	count, err := audit.Verify(logPath)
	if err != nil {
		t.Fatalf("audit.Verify 回放失败: %v", err)
	}
	if count < 4 {
		t.Fatalf("审计链长 = %d, want ≥ 4(begin + propose 外围 + apply + rollback)", count)
	}

	// Re-read line by line: exactly three in-tx entries begin/apply/rollback, all with a
	// TxID equal to the id returned by begin (propose emits an empty TxID per the stamping
	// rule); the last entry's prev_hash is 64 hex digits and links to the second-to-last
	// entry_hash (Verify rule 3 already covers global continuity; this redundantly pins
	// the last entry's shape).
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("读审计日志失败: %v", err)
	}
	type auditLine struct {
		TxID      string `json:"tx_id"`
		PrevHash  string `json:"prev_hash"`
		EntryHash string `json:"entry_hash"`
	}
	var recs []auditLine
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var r auditLine
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("审计行非法 JSON: %v (%q)", err, line)
		}
		recs = append(recs, r)
	}
	var inTx int
	for i, r := range recs {
		if r.TxID == "" {
			continue
		}
		inTx++
		if r.TxID != txID {
			t.Errorf("第 %d 条 in-tx 条目 TxID = %q, want 恒等于 begin 返的 %q", i+1, r.TxID, txID)
		}
	}
	if inTx != 3 {
		t.Errorf("in-tx 条目数 = %d, want 3(begin + apply + rollback, propose 发空 TxID)", inTx)
	}
	last, prev := recs[len(recs)-1], recs[len(recs)-2]
	if !isHex64(last.PrevHash) {
		t.Errorf("末条 prev_hash 非 64 位小写十六进制: %q", last.PrevHash)
	}
	if last.PrevHash != prev.EntryHash {
		t.Errorf("末条 prev_hash = %s, want 衔接倒数第二条 entry_hash %s", last.PrevHash, prev.EntryHash)
	}
}
