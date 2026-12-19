package main

// main_test.go -- end-to-end tests for the daedalus-tx CLI (calling run() directly,
// without spawning a subprocess).
// Fixtures are isolated via t.Setenv: DAEDALUS_TX_DIR->t.TempDir,
// DAEDALUS_AUDIT_LOG_PATH->a temp jsonl.
// Load-bearing assertions: the stamping rule (only begin/apply/rollback carry a
// tx_id), the transaction chain passing audit.Verify, the stdout JSON contract,
// exit codes, path gates, and failed step -> MarkFailed + partial rollback.

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Daedalusys/daedalus-core/internal/tx"
	"github.com/Daedalusys/daedalus-sdk/audit"
)

// harness builds an isolated environment and returns (audit log path, runCapture closure).
func harness(t *testing.T) (string, func(...string) (int, string, string)) {
	t.Helper()
	d := t.TempDir()
	t.Setenv("DAEDALUS_TX_DIR", filepath.Join(d, "tx"))
	logPath := filepath.Join(d, "audit.jsonl")
	t.Setenv(audit.EnvLogPath, logPath)
	return logPath, func(argv ...string) (int, string, string) {
		var out, errBuf bytes.Buffer
		code := run(argv, &out, &errBuf)
		return code, out.String(), errBuf.String()
	}
}

// doBegin runs begin and parses out the tx_id (stdout contract {"tx_id":"..."}).
func doBegin(t *testing.T, rc func(...string) (int, string, string)) string {
	t.Helper()
	code, out, errOut := rc("begin")
	if code != exitOK {
		t.Fatalf("begin 退出码 = %d, want 0; stderr: %s", code, errOut)
	}
	var doc beginDoc
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); err != nil {
		t.Fatalf("begin stdout 非 beginDoc JSON: %v (%q)", err, out)
	}
	if !txIDPattern.MatchString(doc.TxID) {
		t.Fatalf("begin tx_id 形状非法: %q", doc.TxID)
	}
	return doc.TxID
}

// auditRec is the minimal view for reading audit lines as needed.
type auditRec struct {
	Tool      string `json:"tool"`
	Outcome   string `json:"outcome"`
	TxID      string `json:"tx_id"`
	TxStep    int    `json:"tx_step"`
	EntryHash string `json:"entry_hash"`
}

// readAudit reads every audit line (one JSON document per line).
func readAudit(t *testing.T, path string) []auditRec {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读审计日志失败: %v", err)
	}
	var recs []auditRec
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var r auditRec
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("审计行非法 JSON: %v (%q)", err, line)
		}
		recs = append(recs, r)
	}
	return recs
}

func inTxCount(recs []auditRec, id string) int {
	n := 0
	for _, r := range recs {
		if r.TxID == id {
			n++
		}
	}
	return n
}

func mustVerify(t *testing.T, path string) {
	t.Helper()
	if _, err := audit.Verify(path); err != nil {
		t.Fatalf("audit.Verify 失败: %v", err)
	}
}

// statusDoc is the parsed view of the transaction log stdout.
type statusDoc struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Steps  []struct {
		Index    int `json:"index"`
		OpResult struct {
			Returncode int    `json:"returncode"`
			Error      string `json:"error"`
		} `json:"op_result"`
	} `json:"steps"`
}

func parseStatus(t *testing.T, out string) statusDoc {
	t.Helper()
	var d statusDoc
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &d); err != nil {
		t.Fatalf("status stdout 非法 JSON: %v (%q)", err, out)
	}
	return d
}

func TestTx_Roundtrip_StampingRuleAndChain(t *testing.T) {
	logPath, rc := harness(t)
	id := doBegin(t, rc)

	// propose twice (noop) -- each call produces an **empty tx_id** outer audit entry.
	for _, arg := range []string{`{"n":1}`, `{"n":2}`} {
		code, _, errOut := rc("propose", id, "noop", arg)
		if code != exitOK {
			t.Fatalf("propose 退出码 = %d; stderr: %s", code, errOut)
		}
	}
	// apply two steps -> two tx_apply entries for steps 1..2.
	code, out, errOut := rc("apply", id)
	if code != exitOK {
		t.Fatalf("apply 退出码 = %d; stderr: %s\nout=%s", code, errOut, out)
	}
	if st := parseStatus(t, out); st.Status != "applied" || len(st.Steps) != 2 {
		t.Fatalf("apply 后状态异常: %+v", st)
	}
	// status -- an empty tx_id outer audit entry.
	if c, _, e := rc("status", id); c != exitOK {
		t.Fatalf("status 退出码 = %d; stderr: %s", c, e)
	}
	// rollback two steps -> two tx_rollback entries for steps 3..4.
	if c, _, e := rc("rollback", id); c != exitOK {
		t.Fatalf("rollback 退出码 = %d; stderr: %s", c, e)
	}

	recs := readAudit(t, logPath)
	// Stamping rule: the in-tx records for this tx_id are exactly begin(1)+apply(2)+rollback(2)=5.
	if got := inTxCount(recs, id); got != 5 {
		t.Fatalf("同 tx_id 记录数 = %d, want 5 (begin+2apply+2rollback)", got)
	}
	// The outer entries for propose/status must carry an empty tx_id.
	var plain int
	for _, r := range recs {
		if r.TxID == "" {
			plain++
			if r.Tool != "daedalus_tx_propose" && r.Tool != "daedalus_tx_status" {
				t.Fatalf("空 tx_id 条目 tool 应为 propose/status, 实得 %s", r.Tool)
			}
		}
	}
	if plain != 3 { // 2 propose + 1 status
		t.Fatalf("外围(空 tx_id)条目数 = %d, want 3", plain)
	}
	// The in-tx step order ascends 0..4.
	var steps []int
	for _, r := range recs {
		if r.TxID == id {
			steps = append(steps, r.TxStep)
		}
	}
	for i, s := range steps {
		if s != i {
			t.Fatalf("in-tx 步序非升序连续: %+v (index %d = %d)", steps, i, s)
		}
	}
	// Tool name mapping.
	tools := map[string]bool{}
	for _, r := range recs {
		tools[r.Tool] = true
	}
	for _, want := range []string{"daedalus_tx_begin", "daedalus_tx_apply", "daedalus_tx_rollback", "daedalus_tx_propose", "daedalus_tx_status"} {
		if !tools[want] {
			t.Fatalf("缺少审计 tool %s", want)
		}
	}
	// Dual-chain end to end: the whole log passes audit.Verify (global + per transaction).
	mustVerify(t, logPath)
}

func TestTx_BeginSeedsGenesisFromAudit(t *testing.T) {
	logPath, rc := harness(t)
	// Prepend a real non-tx record (simulating a shell call); the transaction begin must
	// chain past it and hang genesis off it.
	if _, err := audit.LogAudit(audit.Entry{Identity: "cli", Tool: "shell_exec",
		Args: audit.NewObject(), Outcome: "success", LogPath: logPath}); err != nil {
		t.Fatal(err)
	}
	id := doBegin(t, rc)
	// Check that the persisted begin row's tx_prev_hash equals the entry_hash of the
	// preceding non-tx record (not the 64-zero genesis).
	data, _ := os.ReadFile(logPath)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	nonTxHash := auditLineField(t, lines[0], "entry_hash")
	if got := auditLineField(t, lines[1], "tx_id"); got != id {
		t.Fatalf("第二条记录 tx_id = %s, 期望 begin 的 %s", got, id)
	}
	beginPrev := auditLineField(t, lines[1], "tx_prev_hash")
	if beginPrev != nonTxHash || beginPrev == audit.GenesisHash {
		t.Fatalf("begin tx_prev_hash = %s, 期望前置非 tx 哈希 %s(且非创世)", beginPrev, nonTxHash)
	}
	mustVerify(t, logPath)
}

// auditLineField reads a top-level string field of an audit line.
func auditLineField(t *testing.T, line, key string) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		t.Fatalf("审计行非法 JSON: %v (%q)", err, line)
	}
	s, _ := m[key].(string)
	return s
}

func TestTx_FailedApplyMarksFailedAndPartialRollback(t *testing.T) {
	logPath, rc := harness(t)
	id := doBegin(t, rc)
	if c, _, e := rc("propose", id, "noop", `{}`); c != exitOK {
		t.Fatalf("propose noop: %d %s", c, e)
	}
	if c, _, e := rc("propose", id, "failapply", `{}`); c != exitOK {
		t.Fatalf("propose failapply: %d %s", c, e)
	}
	// apply: step1(noop) succeeds -> step2(failapply) fails -> exit 1 + {"error":...}.
	code, out, _ := rc("apply", id)
	if code != exitRuntime {
		t.Fatalf("失败 apply 退出码 = %d, want 1; out=%s", code, out)
	}
	var e errDoc
	if json.Unmarshal([]byte(strings.TrimSpace(out)), &e) != nil || !strings.Contains(e.Error, "boom") {
		t.Fatalf("失败 apply 应回含 boom 的 error 文档, 实得 %q", out)
	}
	// The state read back via status: failed + the step OpResults persisted
	// (noop succeeded / failapply error boom).
	c2, statusOut, _ := rc("status", id)
	if c2 != exitOK {
		t.Fatalf("失败后 status 仍应可读, 得 %d", c2)
	}
	st := parseStatus(t, statusOut)
	if st.Status != "failed" {
		t.Fatalf("失败后状态 = %s, want failed", st.Status)
	}
	if len(st.Steps) != 2 || st.Steps[0].OpResult.Returncode != 0 || st.Steps[1].OpResult.Error != "boom" {
		t.Fatalf("步骤 OpResult 不符: %+v", st.Steps)
	}
	// rollback (failed transaction) -> rolls back only the successful prefix (noop), still
	// succeeds, and the state stays failed.
	if c, _, e := rc("rollback", id); c != exitOK {
		t.Fatalf("部分回滚退出码 = %d; stderr: %s", c, e)
	}
	recs := readAudit(t, logPath)
	// in-tx: begin + apply(noop) + apply(fail) + rollback(noop) = 4.
	if got := inTxCount(recs, id); got != 4 {
		t.Fatalf("失败往返 in-tx 记录数 = %d, want 4", got)
	}
	// The rollback entry's outcome should be success (the noop rolled back fine), while the
	// failapply step's outcome is error.
	var sawErrApply, sawOkRollback bool
	for _, r := range recs {
		if r.TxID == id && r.Tool == "daedalus_tx_apply" && r.Outcome == "error" {
			sawErrApply = true
		}
		if r.TxID == id && r.Tool == "daedalus_tx_rollback" && r.Outcome == "success" {
			sawOkRollback = true
		}
	}
	if !sawErrApply || !sawOkRollback {
		t.Fatalf("失败/回滚 outcome 缺失: errApply=%v okRollback=%v", sawErrApply, sawOkRollback)
	}
	mustVerify(t, logPath) // A failed step is still a legal stamping chain -> Verify passes
}

// TestTx_ResolveCrashRecovery is a gate test: the applying stuck state left by a
// process crashing mid-apply needs an explicit recovery path (resolve -> failed), and
// before recovery both apply and rollback must refuse entry (fail-closed, never masking
// the half-done state); after recovery rollback must not blindly roll back unproven steps.
// The crash shape is reproduced precisely with tx.Load + MarkApplying: on disk the
// state is applying and each step's OpResult is unpersisted (all zero), byte-for-byte
// the same shape as a real mid-flight kill.
func TestTx_ResolveCrashRecovery(t *testing.T) {
	logPath, rc := harness(t)
	id := doBegin(t, rc)
	if c, _, e := rc("propose", id, "noop", `{}`); c != exitOK {
		t.Fatalf("propose noop: %d %s", c, e)
	}

	// Reproduce the crash: the journal is persisted as applying (the step OpResults stay
	// in their not-yet-executed shape).
	tt, err := tx.Load(id)
	if err != nil {
		t.Fatalf("载入 journal 失败: %v", err)
	}
	if err := tt.MarkApplying(); err != nil {
		t.Fatalf("MarkApplying 失败: %v", err)
	}

	// In the stuck state both re-entering apply and rollback must refuse with exit 1.
	if c, out, _ := rc("apply", id); c != exitRuntime || !strings.Contains(out, "无法进入 applying") {
		t.Fatalf("applying 态 apply 重入应被拒, 得 %d / %q", c, out)
	}
	c, out, _ := rc("rollback", id)
	if c != exitRuntime || !strings.Contains(out, "正在应用中") {
		t.Fatalf("applying 态 rollback 应被拒, 得 %d / %q", c, out)
	}
	// The refusal message must point at the recovery command (operator discoverability).
	if !strings.Contains(out, "resolve") {
		t.Fatalf("rollback 拒绝消息应提示 resolve 恢复路径: %q", out)
	}

	// resolve -> failed: stdout returns the full transaction and the final state is failed.
	c, out, errOut := rc("resolve", id)
	if c != exitOK {
		t.Fatalf("resolve 退出码 = %d; stderr: %s", c, errOut)
	}
	if st := parseStatus(t, out); st.Status != "failed" {
		t.Fatalf("resolve 后状态 = %s, want failed", st.Status)
	}
	// A second resolve: a non-applying state -> exit 1 (resolve is a one-shot decision and
	// cannot be replayed).
	if c, out, _ := rc("resolve", id); c != exitRuntime || !strings.Contains(out, "仅适用于卡在 applying") {
		t.Fatalf("重复 resolve 应被拒, 得 %d / %q", c, out)
	}
	// rollback after resolve: the failed state has an empty unproven-step prefix -> no blind
	// rollback; it succeeds and stays failed.
	c, out, errOut = rc("rollback", id)
	if c != exitOK {
		t.Fatalf("resolve 后 rollback 退出码 = %d; stderr: %s", c, errOut)
	}
	if st := parseStatus(t, out); st.Status != "failed" {
		t.Fatalf("failed 态回滚后应保持 failed, 实得 %s", st.Status)
	}

	// Audit: resolve is an outer entry (empty tx_id, tool=daedalus_tx_resolve), so it
	// does not pollute the transaction stamping chain; the whole chain passes Verify.
	recs := readAudit(t, logPath)
	var sawResolve, resolveInTx bool
	for _, r := range recs {
		if r.Tool == "daedalus_tx_resolve" {
			sawResolve = true
			if r.TxID != "" {
				resolveInTx = true
			}
		}
	}
	if !sawResolve {
		t.Fatal("审计缺少 daedalus_tx_resolve 条目")
	}
	if resolveInTx {
		t.Fatal("resolve 条目必须空 tx_id(盖章规则: 仅 begin/apply/rollback 入链)")
	}
	mustVerify(t, logPath)
}

// txFakeAttrs injects without root, for the cross-rotation tests.
type txFakeAttrs struct{}

func (txFakeAttrs) HasAppend(string) (bool, error) { return false, nil }
func (txFakeAttrs) ClearAppend(string) error       { return nil }
func (txFakeAttrs) SetAppend(string) error         { return nil }

// TestTxScanTail_FindsRecordsInArchive: after begin is rotated into the archive,
// apply must still find that transaction's max step and chain-tail hash via
// OpenLog(NewestFirst) (otherwise apply would silently chain onto the wrong tail).
func TestTxScanTail_FindsRecordsInArchive(t *testing.T) {
	logPath, _ := harness(t)
	orig := audit.CurrentAppendOnlyOps()
	audit.SetAppendOnlyOps(txFakeAttrs{})
	t.Cleanup(func() { audit.SetAppendOnlyOps(orig) })

	txID := "0a1b2c3d4e5f6071"
	beginRec, err := audit.LogAudit(audit.Entry{
		Identity: "daedalus-tx", Tool: "daedalus_tx_begin", TxID: txID, TxStep: 0, LogPath: logPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Rotation: begin moves into the archive
	archiveDir := filepath.Join(filepath.Dir(logPath), "archive")
	if _, err := audit.Rotate(audit.RotateOptions{LogPath: logPath, ArchiveDir: archiveDir, Force: true}); err != nil {
		t.Fatal(err)
	}
	// Scanning after begin entered the archive but before apply is written: the old
	// implementation scanned only the active file and would get an empty tail hash.
	tail := scanTxTail(txID)
	if tail.prevHash != beginRec.EntryHash {
		t.Fatalf("应从归档找到 begin 尾哈希: got %q want %q", tail.prevHash, beginRec.EntryHash)
	}
	// Write apply with that tail hash; rescanning must yield maxStep=1 and apply's entry_hash.
	applyRec, err := audit.LogAudit(audit.Entry{
		Identity: "daedalus-tx", Tool: "daedalus_tx_apply", TxID: txID, TxStep: 1,
		TxPrevHash: tail.prevHash, LogPath: logPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	tail2 := scanTxTail(txID)
	if tail2.maxStep != 1 {
		t.Fatalf("apply 后 maxStep 应为 1, got %d", tail2.maxStep)
	}
	if tail2.prevHash != applyRec.EntryHash {
		t.Fatalf("prevHash 应为 apply 的 entry_hash, got %s want %s", tail2.prevHash, applyRec.EntryHash)
	}
}
