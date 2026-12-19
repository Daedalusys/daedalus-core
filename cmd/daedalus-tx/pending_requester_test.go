package main

// pending_requester_test.go covers pending requester ownership and cross-dir listing.

import (
	"encoding/json"
	"os"
	"os/user"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// statOwnerUID reads the owner uid independently from the filesystem: the expected value in an assertion must not come from the implementation under test.
func statOwnerUID(t *testing.T, path string) uint32 {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("stat %s 失败: %v", path, err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("%s 的 FileInfo 不含 Stat_t", path)
	}
	return st.Uid
}

// TestPendingListShowsRequesterName pins that the approver can see "who asked for this":
// the account name is looked up from the stat owner, and stays an empty string when the
// lookup fails (uid is the decision basis).
func TestPendingListShowsRequesterName(t *testing.T) {
	root, _, _, rc := newPendingEnv(t)
	writePendingFile(t, root, testPendingID, []string{"systemctl", "--user", "stop", "nginx.service"}, time.Now().UTC().Add(time.Hour))
	uid := testPendingUID(t)
	u, err := user.LookupId(strconv.FormatUint(uint64(uid), 10))
	if err != nil {
		t.Skipf("本机无法由 uid=%d 反查账号名: %v", uid, err)
	}

	code, out, errOut := rc("pending", "list")
	if code != exitOK {
		t.Fatalf("pending list 退出码 = %d, want 0; stderr: %s", code, errOut)
	}
	var doc pendingListDoc
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); err != nil {
		t.Fatalf("stdout 非 pendingListDoc: %v (%q)", err, out)
	}
	if len(doc.Pending) != 1 {
		t.Fatalf("应列出 1 条待办, 实得 %d: %s", len(doc.Pending), out)
	}
	if doc.Pending[0].RequestedBy != u.Username {
		t.Errorf("requested_by = %q, want %q", doc.Pending[0].RequestedBy, u.Username)
	}
	if doc.Pending[0].RequestedByUID != int(uid) {
		t.Errorf("requested_by_uid = %d, want %d", doc.Pending[0].RequestedByUID, uid)
	}
}

// TestPendingShowFindsAcrossUserDirs pins show's cross-directory search: the uid cannot
// be derived back from the id, so it must walk the directories; once found, the
// attribution still reports the real owner.
func TestPendingShowFindsAcrossUserDirs(t *testing.T) {
	root, _, _, rc := newPendingEnv(t)
	id := "p-20261120-othershow"
	otherPath := writePendingFileIn(t, pendingDirForUser(t, root, otherTestUID(t)), id,
		[]string{"systemctl", "--user", "stop", "nginx.service"}, time.Now().UTC().Add(time.Hour))

	code, out, errOut := rc("pending", "show", id)
	if code != exitOK {
		t.Fatalf("pending show 退出码 = %d, want 0; stderr: %s", code, errOut)
	}
	var entry pendingListEntry
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &entry); err != nil {
		t.Fatalf("stdout 非待办视图: %v (%q)", err, out)
	}
	if entry.ID != id {
		t.Errorf("show 找到的 id = %q, want %q", entry.ID, id)
	}
	if entry.ArgvSHA256 != testPendingArgvSHA256 {
		t.Errorf("argv_sha256 = %q, want %q", entry.ArgvSHA256, testPendingArgvSHA256)
	}
	// Expected value is read independently from the filesystem, not inferred from the
	// implementation under test -- the file sits in <root>/<another uid>/ and the reported
	// owner must be its real stat owner; who wrote it matters, not what the directory is named.
	if got, want := entry.RequestedByUID, int(statOwnerUID(t, otherPath)); got != want {
		t.Errorf("requested_by_uid = %d, want %d(属主不是目录名)", got, want)
	}
}

// TestPendingShowRejectsSameIDInTwoUserDirs pins the "id is globally unique" premise: the
// id embeds the executor uid, so the same id appearing in two user directories can only
// be forged -- neither copy is trusted, rather than picking one as genuine.
func TestPendingShowRejectsSameIDInTwoUserDirs(t *testing.T) {
	root, _, _, rc := newPendingEnv(t)
	writePendingFile(t, root, testPendingID, []string{"systemctl", "--user", "stop", "nginx.service"}, time.Now().UTC().Add(time.Hour))
	writePendingFileIn(t, pendingDirForUser(t, root, otherTestUID(t)), testPendingID,
		[]string{"systemctl", "--user", "start", "evil.service"}, time.Now().UTC().Add(time.Hour))

	code, _, errOut := rc("pending", "show", testPendingID)
	if code != exitRuntime {
		t.Fatalf("同一 id 出现在两个用户目录时 show 退出码 = %d, want %d; stderr: %s", code, exitRuntime, errOut)
	}
	if !strings.Contains(errOut, "重复即伪造") {
		t.Errorf("stderr 应点明 id 重复即伪造: %q", errOut)
	}
}

// TestApproveRecordsRequesterFromFileOwner pins the requester source of the approval
// record: the authority is the stat owner of the pending file, not any field in the
// pending JSON (anyone can write such a field).
func TestApproveRecordsRequesterFromFileOwner(t *testing.T) {
	root, approvalsDir, _, rc := newPendingEnv(t)
	pendingPath := writePendingFile(t, root, testPendingID, []string{"systemctl", "--user", "stop", "nginx.service"}, time.Now().UTC().Add(time.Hour))
	stubEuid(t, 0)

	code, out, errOut := rc("approve", testPendingID, "--expect-sha256", testPendingArgvSHA256)
	if code != exitOK {
		t.Fatalf("approve 退出码 = %d, want 0; stderr: %s", code, errOut)
	}
	oneJSONDoc(t, out)

	rec := readApproval(t, approvalsDir, testPendingID)
	uid := statOwnerUID(t, pendingPath)
	if rec.RequestedByUID == nil {
		t.Fatal("批准记录必须写 requested_by_uid: 省略等于没写请求者")
	}
	if *rec.RequestedByUID != uid {
		t.Errorf("requested_by_uid = %d, want %d(待办文件的 stat 属主)", *rec.RequestedByUID, uid)
	}
	if u, err := user.LookupId(strconv.FormatUint(uint64(uid), 10)); err == nil {
		if rec.RequestedBy != u.Username {
			t.Errorf("requested_by = %q, want %q", rec.RequestedBy, u.Username)
		}
	}
}

// TestPendingListKeepsNineFieldPendings pins compatibility: adding requester attribution
// must not change the on-wire shape of pendings, and the 9-field pendings emitted in
// the previous round must read back unchanged.
func TestPendingListKeepsNineFieldPendings(t *testing.T) {
	root, _, _, rc := newPendingEnv(t)
	path := writePendingFile(t, root, testPendingID, []string{"systemctl", "--user", "stop", "nginx.service"}, time.Now().UTC().Add(time.Hour))

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读待办失败: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("待办不是合法 JSON: %v", err)
	}
	wantKeys := []string{"id", "kind", "name", "desired_state", "argv", "scope", "reason", "created_at", "expires_at"}
	if len(raw) != len(wantKeys) {
		t.Fatalf("待办的线上形状应仍是 %d 个键, 实得 %d: %s", len(wantKeys), len(raw), data)
	}
	for _, key := range wantKeys {
		if _, ok := raw[key]; !ok {
			t.Fatalf("待办缺少线上键 %q: %s", key, data)
		}
	}

	code, out, errOut := rc("pending", "list")
	if code != exitOK {
		t.Fatalf("pending list 退出码 = %d, want 0; stderr: %s", code, errOut)
	}
	var doc pendingListDoc
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); err != nil {
		t.Fatalf("stdout 非 pendingListDoc: %v (%q)", err, out)
	}
	if len(doc.Pending) != 1 || len(doc.Invalid) != 0 {
		t.Fatalf("9 字段待办必须读得出来, 实得 pending=%d invalid=%d: %s", len(doc.Pending), len(doc.Invalid), out)
	}
	if doc.Pending[0].Kind != "service" || doc.Pending[0].Scope != "systemd:user:stop:nginx.service" {
		t.Errorf("待办声明字段丢失: %+v", doc.Pending[0])
	}
}
