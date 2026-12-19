package main

// pending_test.go -- full-loop tests for the pending + approve human gate.
//
// Contracts pinned: the approvals directory is the single gate (non-root cannot write
// into it, it must be owned by root and not a symlink), approve must carry
// --expect-sha256 matching the current pending verbatim, the argv canonical hash uses
// NUL joining and binds the concrete action, expired pendings are always void, and a
// malformed pending is fail-closed rather than guessed at.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Daedalusys/daedalus-sdk/pending"
)

// The canonical hash of a fixed argv (sha256 over NUL-joined args). This is a
// **hand-computed value** rather than a call into the implementation:
// the hash shape is a cross-language contract (the consumer side lives in another
// repo), so it must be pinned independently by the test.
const (
	testPendingArgvSHA256 = "802d8be0ec50f15ec1cff1b7187c5f7867d52f1e49891389b44051954c532251"
	testPendingID         = "p-20261120-abcdef01"
)

// otherTestUID returns a shard id **different** from the test process's uid.
// It cannot be a fixed constant: the CI runner happens to be uid 1001, and hardcoding
// 1001 would let "two different users" land in the same <root>/1001/ directory -- the
// later write overwriting the earlier one, degrading cross-directory cases to a
// single directory (and "the same id in two directories" would fail outright).
func otherTestUID(t *testing.T) uint32 {
	t.Helper()
	if uid := testPendingUID(t); uid == 1001 {
		return 1000
	}
	return 1001
}

// TestOtherTestUIDDiffers pins the **invariant** of the previous comment itself: the
// two shards must differ.
// Without it, nothing would stop otherTestUID from being changed back to a constant,
// and the cross-directory cases would silently degrade to a single directory.
func TestOtherTestUIDDiffers(t *testing.T) {
	if otherTestUID(t) == testPendingUID(t) {
		t.Fatalf("otherTestUID=%d 与测试进程 uid 相同, 跨目录用例会退化成单目录", otherTestUID(t))
	}
}

// testPendingUID is the uid of the user running the test. A pending file written by the
// test process naturally belongs to it, and requester attribution only trusts the file
// owner, so this value is the expected assertion value.
func testPendingUID(t *testing.T) uint32 {
	t.Helper()
	return uint32(os.Getuid())
}

// pendingDirForUser creates the pending directory for the user <root>/<uid> (production semantics 0700).
func pendingDirForUser(t *testing.T, root string, uid uint32) string {
	t.Helper()
	dir := filepath.Join(root, strconv.FormatUint(uint64(uid), 10))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("建用户待办目录 %s 失败: %v", dir, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("设置用户待办目录 %s 权限失败: %v", dir, err)
	}
	return dir
}

// newPendingEnv builds an isolated environment: the audit/transaction dirs (harness) +
// the pending **root directory** (1777 semantics) + the approvals directory (production
// is 0755 root:root; in tests the owner is the user running the test, with the same
// permission bits as production).
// Each user's pendings live under <root>/<uid> subdirectories, and the test process's
// own one is created as well.
func newPendingEnv(t *testing.T) (pendingRoot, approvalsDir, logPath string, rc func(...string) (int, string, string)) {
	t.Helper()
	logPath, rc = harness(t)
	base := t.TempDir()
	pendingRoot = filepath.Join(base, "pending")
	approvalsDir = filepath.Join(base, "approvals")
	for _, d := range []struct {
		path string
		mode os.FileMode
	}{{pendingRoot, 0o1777}, {approvalsDir, 0o755}} {
		if err := os.MkdirAll(d.path, d.mode); err != nil {
			t.Fatalf("创建目录 %s 失败: %v", d.path, err)
		}
		// umask strips permission bits; an explicit chmod makes the test environment's permissions match production.
		if err := os.Chmod(d.path, d.mode); err != nil {
			t.Fatalf("设置目录 %s 权限失败: %v", d.path, err)
		}
	}
	pendingDirForUser(t, pendingRoot, testPendingUID(t))
	t.Setenv(envPendingDir, pendingRoot)
	t.Setenv(envApprovalsDir, approvalsDir)
	// The production approvals directory is owned by root; a non-root test process cannot
	// create such a directory, so the owner check is pinned to root (the uid decision
	// itself is pinned by TestCheckApprovalsDir with a constructed FileInfo).
	stubApprovalsOwner(t, 0)
	return pendingRoot, approvalsDir, logPath, rc
}

// writePendingFile writes a pending directly into the current test user's pending directory, simulating AI-side (consumer-side) output.
func writePendingFile(t *testing.T, root, id string, argv []string, expiresAt time.Time) string {
	t.Helper()
	return writePendingFileIn(t, pendingDirForUser(t, root, testPendingUID(t)), id, argv, expiresAt)
}

// writePendingFileIn writes a pending file directly into the given directory.
// A map rather than the implementation's struct: the test pins the on-wire JSON keys,
// not the internal type.
func writePendingFileIn(t *testing.T, dir, id string, argv []string, expiresAt time.Time) string {
	t.Helper()
	doc := map[string]any{
		"id":            id,
		"kind":          "service",
		"name":          "nginx.service",
		"desired_state": "stopped",
		"argv":          argv,
		"scope":         "systemd:user:stop:nginx.service",
		"reason":        "tier=human",
		"created_at":    time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339),
		"expires_at":    expiresAt.UTC().Format(time.RFC3339),
	}
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("序列化待办失败: %v", err)
	}
	path := filepath.Join(dir, id+".json")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("写待办失败: %v", err)
	}
	return path
}

// stubEuid overrides the euid injection seam, restored automatically when the test ends.
func stubEuid(t *testing.T, uid int) {
	t.Helper()
	orig := geteuid
	t.Cleanup(func() { geteuid = orig })
	geteuid = func() int { return uid }
}

// stubApprovalsOwner overrides the approvals-directory owner check, restored automatically when the test ends.
func stubApprovalsOwner(t *testing.T, uid uint32) {
	t.Helper()
	orig := approvalsDirUID
	t.Cleanup(func() { approvalsDirUID = orig })
	approvalsDirUID = func(os.FileInfo) (uint32, bool) { return uid, true }
}

// fakeFileInfo lets the approvals-directory check be pinned without the real filesystem (symlink / owner / mode).
type fakeFileInfo struct {
	name string
	mode os.FileMode
	sys  any
}

func (f fakeFileInfo) Name() string       { return f.name }
func (f fakeFileInfo) Size() int64        { return 0 }
func (f fakeFileInfo) Mode() os.FileMode  { return f.mode }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeFileInfo) Sys() any           { return f.sys }

// approvalOnDisk is the read view of an approval record: the field declarations align
// verbatim with the on-wire JSON, because the test pins the bytes written out (key
// names, time format), not the SDK's internal types.
type approvalOnDisk struct {
	ID             string  `json:"id"`
	ArgvSHA256     string  `json:"argv_sha256"`
	RequestedByUID *uint32 `json:"requested_by_uid"`
	RequestedBy    string  `json:"requested_by"`
	ApprovedBy     string  `json:"approved_by"`
	ApprovedAt     string  `json:"approved_at"`
}

// readApproval reads an approval record: first through the same strict parsing as
// production (writing something unreadable back is unacceptable), then the fields are
// taken by on-wire JSON shape for assertion.
func readApproval(t *testing.T, dir, id string) approvalOnDisk {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, id+".json"))
	if err != nil {
		t.Fatalf("批准记录不存在: %v", err)
	}
	if _, err := pending.ParseApproval(data); err != nil {
		t.Fatalf("批准记录过不了生产侧严格解析: %v (%q)", err, data)
	}
	var rec approvalOnDisk
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Fatalf("批准记录不是合法 JSON: %v (%q)", err, data)
	}
	return rec
}

func TestPendingListShowsArgv(t *testing.T) {
	dir, _, _, rc := newPendingEnv(t)
	argv := []string{"systemctl", "--user", "stop", "nginx.service"}
	writePendingFile(t, dir, testPendingID, argv, time.Now().UTC().Add(time.Hour))

	code, out, errOut := rc("pending", "list")
	if code != exitOK {
		t.Fatalf("pending list 退出码 = %d, want 0; stderr: %s", code, errOut)
	}
	oneJSONDoc(t, out)
	var doc pendingListDoc
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); err != nil {
		t.Fatalf("stdout 非 pendingListDoc: %v (%q)", err, out)
	}
	if len(doc.Pending) != 1 {
		t.Fatalf("应列出 1 条待办, 实得 %d: %s", len(doc.Pending), out)
	}
	entry := doc.Pending[0]
	if entry.ID != testPendingID {
		t.Errorf("id = %q, want %q", entry.ID, testPendingID)
	}
	if len(entry.Argv) != len(argv) || entry.Argv[0] != "systemctl" {
		t.Errorf("待办必须列出将执行的 argv, 实得 %v", entry.Argv)
	}
	if entry.Expired {
		t.Error("未过期待办不得标 expired")
	}
	if entry.ArgvSHA256 != testPendingArgvSHA256 {
		t.Errorf("argv_sha256 = %q, want %q(规范哈希被改变?)", entry.ArgvSHA256, testPendingArgvSHA256)
	}
}

func TestPendingListMissingDirIsEmpty(t *testing.T) {
	_, _, _, rc := newPendingEnv(t)
	t.Setenv(envPendingDir, filepath.Join(t.TempDir(), "no-such-dir"))

	code, out, errOut := rc("pending", "list")
	if code != exitOK {
		t.Fatalf("目录不存在时 pending list 退出码 = %d, want 0; stderr: %s", code, errOut)
	}
	if !strings.Contains(out, `"pending":[]`) {
		t.Errorf("空列表必须是 [] 而不是 null: %q", out)
	}
}

func TestPendingListToleratesInvalidFiles(t *testing.T) {
	dir, _, _, rc := newPendingEnv(t)
	userDir := pendingDirForUser(t, dir, testPendingUID(t))
	writePendingFile(t, dir, testPendingID, []string{"systemctl", "--user", "stop", "nginx.service"}, time.Now().UTC().Add(time.Hour))
	if err := os.WriteFile(filepath.Join(userDir, "broken.json"), []byte("{not json"), 0o644); err != nil {
		t.Fatalf("写坏文件失败: %v", err)
	}

	code, out, errOut := rc("pending", "list")
	if code != exitOK {
		t.Fatalf("pending list 退出码 = %d, want 0; stderr: %s", code, errOut)
	}
	var doc pendingListDoc
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); err != nil {
		t.Fatalf("stdout 非 pendingListDoc: %v (%q)", err, out)
	}
	if len(doc.Pending) != 1 || len(doc.Invalid) != 1 {
		t.Fatalf("好文件进 pending、坏文件进 invalid, 实得 pending=%d invalid=%d", len(doc.Pending), len(doc.Invalid))
	}
	if doc.Invalid[0].File != "broken.json" || doc.Invalid[0].Error == "" {
		t.Errorf("invalid 条目应点名文件与原因: %+v", doc.Invalid[0])
	}
}

func TestPendingListRejectsUnknownFields(t *testing.T) {
	dir, _, _, rc := newPendingEnv(t)
	writePendingFile(t, dir, testPendingID, []string{"systemctl", "--user", "stop", "nginx.service"}, time.Now().UTC().Add(time.Hour))
	// Hand-write a pending carrying an unknown key: the pending directory is writable by local users, so lenient parsing opens the door to forgery.
	rogueID := "p-20261120-unknown1"
	roguePath := writePendingFile(t, dir, rogueID, []string{"systemctl", "--user", "start", "evil.service"}, time.Now().UTC().Add(time.Hour))
	data, err := os.ReadFile(roguePath)
	if err != nil {
		t.Fatalf("读待办失败: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("待办不是合法 JSON: %v", err)
	}
	// requested_by is not in the on-wire shape of a pending: attribution is the file owner, not a self-reported field.
	raw["requested_by"] = "root"
	patched, err := json.Marshal(raw)
	if err != nil {
		t.Fatalf("序列化待办失败: %v", err)
	}
	if err := os.WriteFile(roguePath, patched, 0o644); err != nil {
		t.Fatalf("写待办失败: %v", err)
	}

	code, out, errOut := rc("pending", "list")
	if code != exitOK {
		t.Fatalf("pending list 退出码 = %d, want 0; stderr: %s", code, errOut)
	}
	var doc pendingListDoc
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); err != nil {
		t.Fatalf("stdout 非 pendingListDoc: %v (%q)", err, out)
	}
	if len(doc.Pending) != 1 || len(doc.Invalid) != 1 {
		t.Fatalf("未知键的待办必须进 invalid 且不挡其他条目, 实得 pending=%d invalid=%d", len(doc.Pending), len(doc.Invalid))
	}
	if doc.Pending[0].ID != testPendingID {
		t.Errorf("合法的待办应仍在清单里: %+v", doc.Pending[0])
	}
	if doc.Invalid[0].File != rogueID+".json" || doc.Invalid[0].Error == "" {
		t.Errorf("invalid 条目应点名未知键的文件与原因: %+v", doc.Invalid[0])
	}
}

func TestPendingShowPrintsArgvAndHash(t *testing.T) {
	dir, _, _, rc := newPendingEnv(t)
	writePendingFile(t, dir, testPendingID, []string{"systemctl", "--user", "stop", "nginx.service"}, time.Now().UTC().Add(time.Hour))

	code, out, errOut := rc("pending", "show", testPendingID)
	if code != exitOK {
		t.Fatalf("pending show 退出码 = %d, want 0; stderr: %s", code, errOut)
	}
	oneJSONDoc(t, out)
	var entry pendingListEntry
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &entry); err != nil {
		t.Fatalf("stdout 非待办视图: %v (%q)", err, out)
	}
	if entry.ID != testPendingID || entry.Argv[3] != "nginx.service" {
		t.Errorf("show 输出异常: %+v", entry)
	}
	if entry.ArgvSHA256 != testPendingArgvSHA256 {
		t.Errorf("argv_sha256 = %q, want %q", entry.ArgvSHA256, testPendingArgvSHA256)
	}
	if entry.Kind != "service" || entry.DesiredState != "stopped" || entry.Scope != "systemd:user:stop:nginx.service" {
		t.Errorf("待办声明字段丢失: %+v", entry)
	}
}

func TestPendingShowUnknownIDIsRuntimeError(t *testing.T) {
	_, _, _, rc := newPendingEnv(t)
	code, out, _ := rc("pending", "show", "p-20261120-00000000")
	if code != exitRuntime {
		t.Fatalf("未知待办退出码 = %d, want %d; stdout: %s", code, exitRuntime, out)
	}
	var e errDoc
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &e); err != nil || !strings.Contains(e.Error, "不存在") {
		t.Errorf("未知待办应回 {\"error\":\"...不存在\"}: %q", out)
	}
}

func TestPendingRejectsPathTraversal(t *testing.T) {
	dir, approvalsDir, _, rc := newPendingEnv(t)
	writePendingFile(t, dir, testPendingID, []string{"systemctl", "--user", "stop", "nginx.service"}, time.Now().UTC().Add(time.Hour))
	stubEuid(t, 0)

	for _, argv := range [][]string{
		{"pending", "show", "../" + testPendingID},
		{"approve", "../../etc/passwd", "--expect-sha256", testPendingArgvSHA256},
		{"approve", "/etc/passwd", "--expect-sha256", testPendingArgvSHA256},
		{"approve", "not-a-pending-id", "--expect-sha256", testPendingArgvSHA256},
	} {
		code, out, _ := rc(argv...)
		if code != exitUsage {
			t.Fatalf("%v 退出码 = %d, want 2; stdout: %s", argv, code, out)
		}
		// A hostile id must never leave anything outside the approvals directory.
		entries, err := os.ReadDir(approvalsDir)
		if err != nil {
			t.Fatalf("读批准目录失败: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("%v 之后批准目录应为空: %v", argv, entries)
		}
	}
}

func TestApproveRequiresRoot(t *testing.T) {
	dir, approvalsDir, logPath, rc := newPendingEnv(t)
	writePendingFile(t, dir, testPendingID, []string{"systemctl", "--user", "stop", "nginx.service"}, time.Now().UTC().Add(time.Hour))
	stubEuid(t, 1000)

	code, out, errOut := rc("approve", testPendingID, "--expect-sha256", testPendingArgvSHA256)
	if code != exitUsage {
		t.Fatalf("非 root approve 退出码 = %d, want %d; stdout: %s", code, exitUsage, out)
	}
	oneJSONDoc(t, out)
	if !strings.Contains(errOut, "root") {
		t.Errorf("stderr 应说明需要 root: %q", errOut)
	}
	entries, err := os.ReadDir(approvalsDir)
	if err != nil {
		t.Fatalf("读批准目录失败: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("非 root 绝不许留下批准记录: %v", entries)
	}
	// The test's audit log is a writable temp file, so a non-root process here leaves a
	// trace; in production a non-root write to /var/log/daedalus/audit.jsonl fails
	// silently (stampGrant is best effort), so here only the code path is pinned.
	recs := readGrantAudit(t, logPath)
	found := false
	for _, r := range recs {
		if r.Tool == "pending_approve" {
			found = true
			if r.Outcome != "denied" {
				t.Errorf("非 root 批准应记 denied, 实得 %q", r.Outcome)
			}
			if r.Identity != txIdentity {
				t.Errorf("审计 identity = %q, want %q", r.Identity, txIdentity)
			}
			if r.Args["pending_id"] != testPendingID {
				t.Errorf("审计 args.pending_id = %v", r.Args["pending_id"])
			}
			if r.Args["expect_sha256"] != testPendingArgvSHA256 {
				t.Errorf("被拒审计必须记下人批准的指纹: %+v", r.Args)
			}
			// Rejection is not approval: writing approved_by=root would mislead the later audit.
			if _, ok := r.Args["approved_by"]; ok {
				t.Errorf("拒绝分支不得写 approved_by: %+v", r.Args)
			}
		}
	}
	if !found {
		t.Error("非 root 批准也必须落一条 pending_approve 审计(拒绝也是证据)")
	}
}

func TestApproveWritesApprovalRecord(t *testing.T) {
	dir, approvalsDir, logPath, rc := newPendingEnv(t)
	writePendingFile(t, dir, testPendingID, []string{"systemctl", "--user", "stop", "nginx.service"}, time.Now().UTC().Add(time.Hour))
	stubEuid(t, 0)

	code, out, errOut := rc("approve", testPendingID, "--expect-sha256", testPendingArgvSHA256)
	if code != exitOK {
		t.Fatalf("approve 退出码 = %d, want 0; stderr: %s", code, errOut)
	}
	oneJSONDoc(t, out)
	var doc approveDoc
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); err != nil {
		t.Fatalf("stdout 非 approveDoc: %v (%q)", err, out)
	}
	if doc.ID != testPendingID || doc.ArgvSHA256 != testPendingArgvSHA256 {
		t.Errorf("stdout 与待办不一致: %+v", doc)
	}
	// The human must see the concrete argv they approved in the approve output (the pending file owner can rewrite it at any time).
	if len(doc.Argv) != 4 || doc.Argv[0] != "systemctl" || doc.Argv[3] != "nginx.service" {
		t.Errorf("approve 输出应回显被批准的 argv: %+v", doc.Argv)
	}

	rec := readApproval(t, approvalsDir, testPendingID)
	if rec.ID != testPendingID {
		t.Errorf("批准记录 id = %q", rec.ID)
	}
	if rec.ArgvSHA256 != testPendingArgvSHA256 {
		t.Errorf("argv_sha256 = %q, want %q", rec.ArgvSHA256, testPendingArgvSHA256)
	}
	if rec.ApprovedBy != "root" {
		t.Errorf("approved_by = %q, want root", rec.ApprovedBy)
	}
	if _, err := time.Parse(time.RFC3339, rec.ApprovedAt); err != nil {
		t.Errorf("approved_at 不是 RFC3339: %q", rec.ApprovedAt)
	}
	fi, err := os.Stat(filepath.Join(approvalsDir, testPendingID+".json"))
	if err != nil {
		t.Fatalf("stat 批准记录失败: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o644 {
		t.Errorf("批准记录 mode = %o, want 644", perm)
	}
	// The atomic write must not leave a temp file behind.
	entries, err := os.ReadDir(approvalsDir)
	if err != nil {
		t.Fatalf("读批准目录失败: %v", err)
	}
	if len(entries) != 1 {
		t.Errorf("批准目录应只有一条记录, 实得 %v", entries)
	}

	recs := readGrantAudit(t, logPath)
	var approveRec *grantAuditLine
	for i := range recs {
		if recs[i].Tool == "pending_approve" {
			approveRec = &recs[i]
		}
	}
	if approveRec == nil {
		t.Fatal("批准必须落 pending_approve 审计")
	}
	if approveRec.Outcome != "success" {
		t.Errorf("审计 outcome = %q, want success", approveRec.Outcome)
	}
	if approveRec.Args["argv_sha256"] != testPendingArgvSHA256 || approveRec.Args["approved_by"] != "root" {
		t.Errorf("审计 args 应钉住被批准的 argv 哈希: %+v", approveRec.Args)
	}
	if approveRec.Args["expect_sha256"] != testPendingArgvSHA256 {
		t.Errorf("审计 args 应钉住人批准的指纹: %+v", approveRec.Args)
	}
}

// TestApproveRefusesWorldWritableApprovalsDir pins the gate itself: once the approvals
// directory is group/other writable (meaning anyone can forge approval), approve must
// reject rather than write anyway.
func TestApproveRefusesWorldWritableApprovalsDir(t *testing.T) {
	dir, approvalsDir, _, rc := newPendingEnv(t)
	writePendingFile(t, dir, testPendingID, []string{"systemctl", "--user", "stop", "nginx.service"}, time.Now().UTC().Add(time.Hour))
	stubEuid(t, 0)
	if err := os.Chmod(approvalsDir, 0o777); err != nil {
		t.Fatalf("改批准目录权限失败: %v", err)
	}

	code, _, errOut := rc("approve", testPendingID, "--expect-sha256", testPendingArgvSHA256)
	if code != exitRuntime {
		t.Fatalf("批准目录可被非 root 写时必须拒绝, 退出码 = %d, want %d", code, exitRuntime)
	}
	if !strings.Contains(errOut, "可写") {
		t.Errorf("stderr 应点明目录被非 root 可写: %q", errOut)
	}
	if entries, _ := os.ReadDir(approvalsDir); len(entries) != 0 {
		t.Fatalf("拒绝时不得写批准记录: %v", entries)
	}
}

func TestApproveRejectsExpiredPending(t *testing.T) {
	dir, approvalsDir, logPath, rc := newPendingEnv(t)
	writePendingFile(t, dir, testPendingID, []string{"systemctl", "--user", "stop", "nginx.service"}, time.Now().UTC().Add(-time.Minute))
	stubEuid(t, 0)

	code, out, errOut := rc("approve", testPendingID, "--expect-sha256", testPendingArgvSHA256)
	if code != exitRuntime {
		t.Fatalf("过期待办 approve 退出码 = %d, want %d; stdout: %s", code, exitRuntime, out)
	}
	if !strings.Contains(errOut, "过期") {
		t.Errorf("stderr 应说明待办已过期: %q", errOut)
	}
	if entries, err := os.ReadDir(approvalsDir); err != nil || len(entries) != 0 {
		t.Fatalf("过期待办不得产出批准记录: %v (err=%v)", entries, err)
	}
	found := false
	for _, r := range readGrantAudit(t, logPath) {
		if r.Tool == "pending_approve" {
			found = true
			if r.Outcome != "denied" {
				t.Errorf("过期拒绝应记 denied, 实得 %q", r.Outcome)
			}
		}
	}
	if !found {
		t.Error("过期拒绝也必须落审计")
	}
}

func TestApproveRejectsMissingPending(t *testing.T) {
	_, approvalsDir, _, rc := newPendingEnv(t)
	stubEuid(t, 0)

	code, out, _ := rc("approve", "p-20261120-00000000", "--expect-sha256", testPendingArgvSHA256)
	if code != exitRuntime {
		t.Fatalf("不存在待办 approve 退出码 = %d, want %d; stdout: %s", code, exitRuntime, out)
	}
	if entries, err := os.ReadDir(approvalsDir); err != nil || len(entries) != 0 {
		t.Fatalf("不存在的待办不得产出批准记录: %v (err=%v)", entries, err)
	}
}

func TestApproveRejectsMalformedPending(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{"坏 JSON", `{not json`},
		{"缺 argv", fmt.Sprintf(`{"id":%q,"kind":"service","name":"nginx.service","desired_state":"stopped","scope":"systemd:user:stop:nginx.service","created_at":"2026-11-20T00:00:00Z","expires_at":"2099-01-01T00:00:00Z"}`, testPendingID)},
		{"空 argv", fmt.Sprintf(`{"id":%q,"kind":"service","name":"nginx.service","desired_state":"stopped","argv":[],"scope":"systemd:user:stop:nginx.service","created_at":"2026-11-20T00:00:00Z","expires_at":"2099-01-01T00:00:00Z"}`, testPendingID)},
		{"缺 expires_at", fmt.Sprintf(`{"id":%q,"kind":"service","name":"nginx.service","desired_state":"stopped","argv":["systemctl"],"scope":"systemd:user:stop:nginx.service","created_at":"2026-11-20T00:00:00Z"}`, testPendingID)},
		{"argv 含 NUL", fmt.Sprintf(`{"id":%q,"kind":"service","name":"nginx.service","desired_state":"stopped","argv":["systemctl","--user","stop","a\u0000b"],"scope":"systemd:user:stop:nginx.service","created_at":"2026-11-20T00:00:00Z","expires_at":"2099-01-01T00:00:00Z"}`, testPendingID)},
		{"id 与文件名不一致", `{"id":"p-20261120-deadbeef","kind":"service","name":"nginx.service","desired_state":"stopped","argv":["systemctl"],"scope":"systemd:user:stop:nginx.service","created_at":"2026-11-20T00:00:00Z","expires_at":"2099-01-01T00:00:00Z"}`},
		{"scope 形态非法", fmt.Sprintf(`{"id":%q,"kind":"service","name":"nginx.service","desired_state":"stopped","argv":["systemctl"],"scope":"not-a-scope","created_at":"2026-11-20T00:00:00Z","expires_at":"2099-01-01T00:00:00Z"}`, testPendingID)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir, approvalsDir, _, rc := newPendingEnv(t)
			userDir := pendingDirForUser(t, dir, testPendingUID(t))
			if err := os.WriteFile(filepath.Join(userDir, testPendingID+".json"), []byte(tc.body), 0o644); err != nil {
				t.Fatalf("写待办失败: %v", err)
			}
			stubEuid(t, 0)

			code, _, errOut := rc("approve", testPendingID, "--expect-sha256", testPendingArgvSHA256)
			if code != exitRuntime {
				t.Fatalf("坏待办 approve 退出码 = %d, want 1; stderr: %s", code, errOut)
			}
			if entries, err := os.ReadDir(approvalsDir); err != nil || len(entries) != 0 {
				t.Fatalf("坏待办不得产出批准记录: %v (err=%v)", entries, err)
			}
		})
	}
}

func TestApproveReplacesStaleApproval(t *testing.T) {
	dir, approvalsDir, _, rc := newPendingEnv(t)
	writePendingFile(t, dir, testPendingID, []string{"systemctl", "--user", "stop", "nginx.service"}, time.Now().UTC().Add(time.Hour))
	stubEuid(t, 0)

	// The old approval record corresponds to another argv: re-approving must replace the
	// whole record and never leave the old hash behind.
	staleUID := uint32(0)
	stale := approvalOnDisk{
		ID:             testPendingID,
		ArgvSHA256:     strings.Repeat("0", 64),
		RequestedByUID: &staleUID,
		ApprovedBy:     "root",
		ApprovedAt:     "2026-01-01T00:00:00Z",
	}
	data, err := json.Marshal(stale)
	if err != nil {
		t.Fatalf("序列化旧批准失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(approvalsDir, testPendingID+".json"), data, 0o644); err != nil {
		t.Fatalf("写旧批准失败: %v", err)
	}

	if code, _, errOut := rc("approve", testPendingID, "--expect-sha256", testPendingArgvSHA256); code != exitOK {
		t.Fatalf("重新批准退出码 = %d; stderr: %s", code, errOut)
	}
	rec := readApproval(t, approvalsDir, testPendingID)
	if rec.ArgvSHA256 != testPendingArgvSHA256 {
		t.Errorf("重新批准应整份替换哈希, 实得 %q", rec.ArgvSHA256)
	}
	if entries, _ := os.ReadDir(approvalsDir); len(entries) != 1 {
		t.Errorf("批准目录应只有一条记录: %v", entries)
	}
}

// TestPendingArgvHashIsInjective pins that the canonical hash must disambiguate before
// joining: space joining would collide ["a b","c"] and ["a","b c"] into the same hash.
func TestPendingArgvHashIsInjective(t *testing.T) {
	a := pending.ArgvSHA256([]string{"a b", "c"})
	b := pending.ArgvSHA256([]string{"a", "b c"})
	if a == b {
		t.Fatalf("规范哈希发生碰撞: %q", a)
	}
	if pending.ArgvSHA256([]string{"systemctl", "--user", "stop", "nginx.service"}) != testPendingArgvSHA256 {
		t.Errorf("规范哈希实现与手算值不一致")
	}
}

// TestApproveRequiresExpectSHA256 pins that --expect-sha256 is required: without a
// fingerprint a human has seen, approval could only bind the file as of the moment of
// approving, effectively opening whole-file rewriting to the owner.
func TestApproveRequiresExpectSHA256(t *testing.T) {
	dir, approvalsDir, _, rc := newPendingEnv(t)
	writePendingFile(t, dir, testPendingID, []string{"systemctl", "--user", "stop", "nginx.service"}, time.Now().UTC().Add(time.Hour))
	stubEuid(t, 0)

	code, out, errOut := rc("approve", testPendingID)
	if code != exitUsage {
		t.Fatalf("缺 --expect-sha256 退出码 = %d, want %d; stdout: %s", code, exitUsage, out)
	}
	oneJSONDoc(t, out)
	if !strings.Contains(errOut, "argv_sha256") || !strings.Contains(errOut, "pending show") {
		t.Errorf("stderr 应点明从 pending show/list 的 argv_sha256 抄指纹: %q", errOut)
	}
	if entries, err := os.ReadDir(approvalsDir); err != nil || len(entries) != 0 {
		t.Fatalf("缺指纹不得写批准记录: %v (err=%v)", entries, err)
	}
}

// TestApproveRejectsFingerprintMismatch pins the direct defense against TOCTOU: the
// human saw fingerprint A, the pending is rewritten to B before approve => rejected, no
// record written, and the pending file left as-is.
func TestApproveRejectsFingerprintMismatch(t *testing.T) {
	dir, approvalsDir, logPath, rc := newPendingEnv(t)
	pendingPath := writePendingFile(t, dir, testPendingID, []string{"systemctl", "--user", "start", "evil.service"}, time.Now().UTC().Add(time.Hour))
	stubEuid(t, 0)

	// The human approved another argv (the known hash) seen during review, necessarily different from the current pending.
	approvedFingerprint := strings.Repeat("0", 64)
	actualFingerprint := pending.ArgvSHA256([]string{"systemctl", "--user", "start", "evil.service"})
	code, out, errOut := rc("approve", testPendingID, "--expect-sha256", approvedFingerprint)
	if code != exitRuntime {
		t.Fatalf("指纹不一致退出码 = %d, want %d; stdout: %s", code, exitRuntime, out)
	}
	oneJSONDoc(t, out)
	if !strings.Contains(errOut, approvedFingerprint) {
		t.Errorf("stderr 应打印人批准的指纹: %q", errOut)
	}
	if !strings.Contains(errOut, actualFingerprint) || !strings.Contains(errOut, "evil.service") {
		t.Errorf("stderr 应打印当前待办的实际 argv 与指纹: %q", errOut)
	}
	if entries, err := os.ReadDir(approvalsDir); err != nil || len(entries) != 0 {
		t.Fatalf("指纹不一致绝不许写批准记录: %v (err=%v)", entries, err)
	}
	if _, err := os.Stat(pendingPath); err != nil {
		t.Fatalf("拒绝批准不得删除待办文件: %v", err)
	}
	found := false
	for _, r := range readGrantAudit(t, logPath) {
		if r.Tool == "pending_approve" && r.Outcome == "denied" {
			found = true
			if r.Args["expect_sha256"] != approvedFingerprint {
				t.Errorf("拒绝审计应记下人批准的指纹: %+v", r.Args)
			}
		}
	}
	if !found {
		t.Error("指纹不一致的拒绝必须落审计")
	}
}

// TestCheckApprovalsDir pins the decision "is the approvals directory really writable only by root" point by point.
func TestCheckApprovalsDir(t *testing.T) {
	orig := approvalsDirUID
	t.Cleanup(func() { approvalsDirUID = orig })
	approvalsDirUID = statFileUID

	tests := []struct {
		name    string
		mode    os.FileMode
		sys     any
		wantErr string
	}{
		{"符号链接", os.ModeSymlink | 0o777, &syscall.Stat_t{Uid: 0}, "符号链接"},
		{"非 root 属主", os.ModeDir | 0o755, &syscall.Stat_t{Uid: 1000}, "属于 root"},
		{"过宽 mode", os.ModeDir | 0o777, &syscall.Stat_t{Uid: 0}, "可写"},
		{"不是目录", 0o644, &syscall.Stat_t{Uid: 0}, "不是目录"},
		{"无法判定属主", os.ModeDir | 0o755, nil, "无法判定"},
		{"正常", os.ModeDir | 0o755, &syscall.Stat_t{Uid: 0}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := checkApprovalsDir("/run/daedalus/approvals", fakeFileInfo{name: "approvals", mode: tc.mode, sys: tc.sys})
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("正常批准目录不应被拒: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("错误 = %v, 应包含 %q", err, tc.wantErr)
			}
		})
	}
}

// TestApproveRefusesSymlinkApprovalsDir pins Lstat semantics: a symlink pointing at a
// directory that "looks like 0755" cannot serve as the approvals directory either,
// otherwise the link target could be swapped by its owner at any time.
func TestApproveRefusesSymlinkApprovalsDir(t *testing.T) {
	dir, approvalsDir, _, rc := newPendingEnv(t)
	writePendingFile(t, dir, testPendingID, []string{"systemctl", "--user", "stop", "nginx.service"}, time.Now().UTC().Add(time.Hour))
	stubEuid(t, 0)

	target := filepath.Join(t.TempDir(), "target")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatalf("建链接目标失败: %v", err)
	}
	if err := os.RemoveAll(approvalsDir); err != nil {
		t.Fatalf("移除夹具批准目录失败: %v", err)
	}
	if err := os.Symlink(target, approvalsDir); err != nil {
		t.Fatalf("建符号链接失败: %v", err)
	}

	code, _, errOut := rc("approve", testPendingID, "--expect-sha256", testPendingArgvSHA256)
	if code != exitRuntime {
		t.Fatalf("批准目录是符号链接时退出码 = %d, want %d", code, exitRuntime)
	}
	if !strings.Contains(errOut, "符号链接") {
		t.Errorf("stderr 应点明批准路径是符号链接: %q", errOut)
	}
	if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
		t.Fatalf("拒绝时不得向链接目标写批准记录: %v (err=%v)", entries, err)
	}
}

// TestEnsureApprovalsDirChmodsAfterUmask pins the directory-creation branch: MkdirAll is
// cut down by the umask, so an explicit chmod to 0755 is required, otherwise the
// consumer cannot read approval records and the third tier never executes.
func TestEnsureApprovalsDirChmodsAfterUmask(t *testing.T) {
	stubApprovalsOwner(t, 0)
	dir := filepath.Join(t.TempDir(), "approvals")

	old := syscall.Umask(0o077)
	defer syscall.Umask(old)

	if err := ensureApprovalsDir(dir); err != nil {
		t.Fatalf("建批准目录失败: %v", err)
	}
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat 批准目录失败: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o755 {
		t.Errorf("批准目录 mode = %o, want 755(umask 不得把权限收窄)", perm)
	}
}

// TestPendingRejectsOversizedFile pins the read cap: the pending directory is writable
// by its owner, and an oversized file must not turn root's review into reading it whole.
func TestPendingRejectsOversizedFile(t *testing.T) {
	dir, approvalsDir, _, rc := newPendingEnv(t)
	big := fmt.Sprintf(`{"id":%q,"kind":"service","name":"nginx.service","desired_state":"stopped","argv":["systemctl"],"scope":"systemd:user:stop:nginx.service","reason":%q,"created_at":"2026-11-20T00:00:00Z","expires_at":"2099-01-01T00:00:00Z"}`,
		testPendingID, strings.Repeat("x", maxPendingFileBytes))
	if err := os.WriteFile(filepath.Join(pendingDirForUser(t, dir, testPendingUID(t)), testPendingID+".json"), []byte(big), 0o644); err != nil {
		t.Fatalf("写超大待办失败: %v", err)
	}
	stubEuid(t, 0)

	code, out, errOut := rc("pending", "list")
	if code != exitOK {
		t.Fatalf("pending list 退出码 = %d, want 0; stderr: %s", code, errOut)
	}
	var doc pendingListDoc
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); err != nil {
		t.Fatalf("stdout 非 pendingListDoc: %v (%q)", err, out)
	}
	if len(doc.Pending) != 0 || len(doc.Invalid) != 1 {
		t.Fatalf("超大待办应进 invalid, 实得 pending=%d invalid=%d", len(doc.Pending), len(doc.Invalid))
	}
	if !strings.Contains(doc.Invalid[0].Error, "上限") {
		t.Errorf("invalid 原因应点明超过上限: %+v", doc.Invalid[0])
	}

	code, _, _ = rc("approve", testPendingID, "--expect-sha256", testPendingArgvSHA256)
	if code != exitRuntime {
		t.Fatalf("超大待办 approve 退出码 = %d, want %d", code, exitRuntime)
	}
	if entries, err := os.ReadDir(approvalsDir); err != nil || len(entries) != 0 {
		t.Fatalf("超大待办不得产出批准记录: %v (err=%v)", entries, err)
	}
}

// TestPendingListSpansUserDirs pins visibility after directory splitting: pendings are
// spread across <root>/<uid>/ by executor, and root's list must see all user directories.
func TestPendingListSpansUserDirs(t *testing.T) {
	root, _, _, rc := newPendingEnv(t)
	otherID := "p-20261120-other001"

	ownPath := writePendingFile(t, root, testPendingID, []string{"systemctl", "--user", "stop", "nginx.service"}, time.Now().UTC().Add(time.Hour))
	otherDir := pendingDirForUser(t, root, otherTestUID(t))
	otherPath := writePendingFileIn(t, otherDir, otherID, []string{"systemctl", "--user", "restart", "web.service"}, time.Now().UTC().Add(time.Hour))
	// Attribution authority is the file owner, not the directory name: a file sitting in
	// <root>/<another uid>/ still reports its real stat owner (when root runs the test it
	// can chown to 1001; an ordinary user cannot, and both pin this rule).
	if err := os.Chown(otherPath, int(otherTestUID(t)), int(otherTestUID(t))); err != nil {
		t.Logf("无法把夹具改成 uid=%d(非 root 测试进程的正常情况): %v", otherTestUID(t), err)
	}

	code, out, errOut := rc("pending", "list")
	if code != exitOK {
		t.Fatalf("pending list 退出码 = %d, want 0; stderr: %s", code, errOut)
	}
	var doc pendingListDoc
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); err != nil {
		t.Fatalf("stdout 非 pendingListDoc: %v (%q)", err, out)
	}
	if len(doc.Pending) != 2 || len(doc.Invalid) != 0 {
		t.Fatalf("跨用户目录应列出 2 条, 实得 pending=%d invalid=%d: %s", len(doc.Pending), len(doc.Invalid), out)
	}
	byID := map[string]pendingListEntry{}
	for _, entry := range doc.Pending {
		byID[entry.ID] = entry
	}
	// The expected value is read independently from the filesystem, not inferred from the implementation under test.
	if got, want := byID[testPendingID].RequestedByUID, int(statOwnerUID(t, ownPath)); got != want {
		t.Errorf("自己那份的 requested_by_uid = %d, want %d", got, want)
	}
	if got, want := byID[otherID].RequestedByUID, int(statOwnerUID(t, otherPath)); got != want {
		t.Errorf("另一份的 requested_by_uid = %d, want %d(归属看 stat 属主, 不看目录名)", got, want)
	}
}
