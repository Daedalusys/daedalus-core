package main

// grant_test.go -- full CLI loop tests for grant add/list/revoke.
//
// Contracts pinned on the issuance surface: file-owner identity (SUDO_USER preferred), a
// global hard ceiling, the issuance-side Authorize self-check (scope / dangerous target
// list), the revoke owner gate, the audit entry, and one stdout document.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Daedalusys/daedalus-sdk/autonomy"
	"github.com/Daedalusys/daedalus-sdk/grant"
)

const testGrantScope = "systemd:user:restart:nginx.service"

// grantIDPattern is the id shape the issuance command generates: g-<UTC date>-<8 random hex>.
// Production code does not consume it (revoke finds grants by file, so the shape
// cannot be hard-enforced); it pins the issuance surface's output contract here.
var grantIDPattern = regexp.MustCompile(`^g-[0-9]{8}-[0-9a-f]{8}$`)

// newGrantEnv builds an isolated environment: the audit/transaction dirs (harness) + the
// grants dir + a tier table that does not exist by default.
// The tier table path must point at a non-existent location, otherwise the test would read
// the host's real config under /etc.
func newGrantEnv(t *testing.T) (grantsDir, logPath string, rc func(...string) (int, string, string)) {
	t.Helper()
	logPath, rc = harness(t)
	t.Setenv("SUDO_USER", "")
	grantsDir = t.TempDir()
	t.Setenv(envGrantsDir, grantsDir)
	t.Setenv(autonomy.EnvPath, filepath.Join(t.TempDir(), "agent-autonomy.toml"))
	return grantsDir, logPath, rc
}

// writeAutonomy writes the tier table to a temp file and points at it.
func writeAutonomy(t *testing.T, body string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "agent-autonomy.toml")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatalf("写档位表失败: %v", err)
	}
	t.Setenv(autonomy.EnvPath, p)
}

// signerContext configures the minimal tier table allowing "the real issuer of this process" to sign.
// root can always sign and needs no tier table (SUDO_USER cleared => current uid 0); non-root
// goes through SUDO_USER=current user, and chowning to one's own uid needs no privilege.
func signerContext(t *testing.T) (name string, uid uint32) {
	t.Helper()
	u, err := user.Current()
	if err != nil {
		t.Fatalf("取当前用户失败: %v", err)
	}
	parsed, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		t.Fatalf("解析当前 uid 失败: %v", err)
	}
	if parsed == 0 {
		return u.Username, 0
	}
	t.Setenv("SUDO_USER", u.Username)
	writeAutonomy(t, fmt.Sprintf("[[signer]]\nuser = %q\nmax_scope = [\"systemd:user:restart:*\", \"systemd:user:start:*\"]\nmax_ttl = \"2h\"\nmax_uses = 5\n", u.Username))
	return u.Username, uint32(parsed)
}

// nonRootUser finds a non-root account (the tests must bypass root's unconditional pass).
func nonRootUser(t *testing.T) *user.User {
	t.Helper()
	if u, err := user.Current(); err == nil && u.Uid != "0" {
		return u
	}
	for _, name := range []string{"nobody", "daemon", "games", "bin"} {
		if u, err := user.Lookup(name); err == nil && u.Uid != "0" {
			return u
		}
	}
	t.Skip("找不到可用的非 root 测试账号")
	return nil
}

// otherNonRootUser finds a non-root account whose uid differs from excludeUID.
func otherNonRootUser(t *testing.T, excludeUID string) *user.User {
	t.Helper()
	for _, name := range []string{"daemon", "nobody", "games", "bin", "lp"} {
		if u, err := user.Lookup(name); err == nil && u.Uid != "0" && u.Uid != excludeUID {
			return u
		}
	}
	t.Skip("找不到与当前用户不同的非 root 测试账号")
	return nil
}

// writeTestGrant writes a grant file directly (for the list/revoke tests; the add write path is tested separately).
func writeTestGrant(t *testing.T, dir string, g *grant.Grant) string {
	t.Helper()
	data, err := json.Marshal(g)
	if err != nil {
		t.Fatalf("序列化条子失败: %v", err)
	}
	path := filepath.Join(dir, g.ID+".json")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("写条子失败: %v", err)
	}
	return path
}

// oneJSONDoc asserts that stdout holds exactly one JSON document.
func oneJSONDoc(t *testing.T, out string) {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(out))
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		t.Fatalf("stdout 不是 JSON: %v (%q)", err, out)
	}
	if err := dec.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		t.Fatalf("stdout 不止一份 JSON 文档: %q", out)
	}
}

// grantAuditLine is the minimal view needed to assert on the issuance-side audit entries.
type grantAuditLine struct {
	Identity string         `json:"identity"`
	Tool     string         `json:"tool"`
	Outcome  string         `json:"outcome"`
	Args     map[string]any `json:"args"`
}

func readGrantAudit(t *testing.T, path string) []grantAuditLine {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读审计日志失败: %v", err)
	}
	var recs []grantAuditLine
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var r grantAuditLine
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("审计行非法 JSON: %v (%q)", err, line)
		}
		recs = append(recs, r)
	}
	return recs
}

func TestGrantAddWritesFileOwnedByRealIssuer(t *testing.T) {
	dir, _, rc := newGrantEnv(t)
	name, uid := signerContext(t)

	code, out, errOut := rc("grant", "add",
		"--scope", testGrantScope,
		"--scope", "systemd:user:start:web.service",
		"--ttl", "30m", "--count", "2", "--note", "半夜 nginx 挂了就重启")
	if code != exitOK {
		t.Fatalf("grant add 退出码 = %d, want 0; stderr: %s", code, errOut)
	}
	oneJSONDoc(t, out)

	var doc grantAddDoc
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); err != nil {
		t.Fatalf("stdout 非 grantAddDoc: %v (%q)", err, out)
	}
	if !grantIDPattern.MatchString(doc.ID) {
		t.Fatalf("条子 id 形状非法: %q", doc.ID)
	}
	if doc.IssuedBy != name {
		t.Errorf("stdout issued_by = %q, want %q", doc.IssuedBy, name)
	}

	path := filepath.Join(dir, doc.ID+".json")
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("条子文件不存在: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o644 {
		t.Errorf("条子文件 mode = %o, want 644", perm)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("无法读取文件属主: %T", fi.Sys())
	}
	if st.Uid != uid {
		t.Errorf("条子文件属主 uid = %d, want %d", st.Uid, uid)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读条子失败: %v", err)
	}
	g, err := grant.Parse(data)
	if err != nil {
		t.Fatalf("写出的条子过不了 grant.Parse: %v", err)
	}
	if g.IssuedBy != name || g.MaxUses != 2 || g.Note != "半夜 nginx 挂了就重启" {
		t.Errorf("条子字段异常: %+v", g)
	}
	if len(g.Scope) != 2 || g.Scope[0] != testGrantScope || g.Scope[1] != "systemd:user:start:web.service" {
		t.Errorf("条子范围 = %v", g.Scope)
	}
	if got := g.ExpiresAt.Sub(g.IssuedAt); got != 30*time.Minute {
		t.Errorf("条子有效期 = %s, want 30m", got)
	}
}

func TestGrantAddRejectsUnknownSudoUser(t *testing.T) {
	dir, _, rc := newGrantEnv(t)
	t.Setenv("SUDO_USER", "no-such-user-daedalus-test")

	code, out, errOut := rc("grant", "add", "--scope", testGrantScope)
	if code != exitRuntime {
		t.Fatalf("退出码 = %d, want %d; stdout: %s", code, exitRuntime, out)
	}
	if !strings.Contains(errOut, "SUDO_USER") {
		t.Errorf("stderr 应点名 SUDO_USER: %q", errOut)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读条子目录失败: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("拒绝签发后目录应为空, 实际: %v", entries)
	}
}

func TestGrantAddRejectsBeyondGlobalCaps(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"ttl 超 24h", []string{"--scope", testGrantScope, "--ttl", "25h"}, "24h"},
		{"次数超 10", []string{"--scope", testGrantScope, "--count", "11"}, "10"},
		{"ttl 非正", []string{"--scope", testGrantScope, "--ttl", "0s"}, "--ttl"},
		{"次数非正", []string{"--scope", testGrantScope, "--count", "0"}, "--count"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir, _, rc := newGrantEnv(t)
			code, out, errOut := rc(append([]string{"grant", "add"}, tc.args...)...)
			if code != exitUsage {
				t.Fatalf("退出码 = %d, want %d; stdout: %s", code, exitUsage, out)
			}
			if !strings.Contains(errOut, tc.want) {
				t.Errorf("stderr 应含 %q: %q", tc.want, errOut)
			}
			oneJSONDoc(t, out)
			if entries, _ := os.ReadDir(dir); len(entries) != 0 {
				t.Errorf("拒绝后目录应为空: %v", entries)
			}
		})
	}
}

func TestGrantAddUsageErrors(t *testing.T) {
	tests := []struct {
		name string
		argv []string
	}{
		{"缺 scope", []string{"grant", "add"}},
		{"非法 scope", []string{"grant", "add", "--scope", "not-a-scope"}},
		{"未知旗标", []string{"grant", "add", "--scope", testGrantScope, "--bogus", "x"}},
		{"旗标缺值", []string{"grant", "add", "--scope", testGrantScope, "--ttl"}},
		{"未知子命令", []string{"grant", "bogus"}},
		{"grant 无子命令", []string{"grant"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir, _, rc := newGrantEnv(t)
			code, out, _ := rc(tc.argv...)
			if code != exitUsage {
				t.Fatalf("退出码 = %d, want %d; stdout: %s", code, exitUsage, out)
			}
			oneJSONDoc(t, out)
			if entries, _ := os.ReadDir(dir); len(entries) != 0 {
				t.Errorf("用法错误后目录应为空: %v", entries)
			}
		})
	}
}

func TestGrantAddRejectsScopeBeyondSignerLimit(t *testing.T) {
	_, _, rc := newGrantEnv(t)
	u := nonRootUser(t)
	t.Setenv("SUDO_USER", u.Username)
	writeAutonomy(t, fmt.Sprintf(
		"[[signer]]\nuser = %q\nmax_scope = [\"systemd:user:restart:*\"]\nmax_ttl = \"2h\"\nmax_uses = 5\n",
		u.Username))

	code, out, errOut := rc("grant", "add", "--scope", "systemd:user:stop:nginx.service")
	if code != exitRuntime {
		t.Fatalf("退出码 = %d, want %d; stdout: %s", code, exitRuntime, out)
	}
	if !strings.Contains(errOut, "超出授权范围") {
		t.Errorf("stderr 应说明范围越界: %q", errOut)
	}
}

func TestGrantAddRejectsDangerousScope(t *testing.T) {
	_, _, rc := newGrantEnv(t)
	u := nonRootUser(t)
	t.Setenv("SUDO_USER", u.Username)
	writeAutonomy(t, fmt.Sprintf(
		"deny = [\"systemd:user:restart:db-*\"]\n\n[[signer]]\nuser = %q\nmax_scope = [\"systemd:user:restart:*\"]\nmax_ttl = \"2h\"\nmax_uses = 5\n",
		u.Username))

	code, out, errOut := rc("grant", "add", "--scope", "systemd:user:restart:db-1.service")
	if code != exitRuntime {
		t.Fatalf("退出码 = %d, want %d; stdout: %s", code, exitRuntime, out)
	}
	if !strings.Contains(errOut, "危险名单") {
		t.Errorf("stderr 应说明命中危险名单: %q", errOut)
	}
}

func TestGrantAddNonRootWithoutAutonomyConfig(t *testing.T) {
	_, _, rc := newGrantEnv(t)
	u := nonRootUser(t)
	t.Setenv("SUDO_USER", u.Username)

	code, out, errOut := rc("grant", "add", "--scope", testGrantScope)
	if code != exitRuntime {
		t.Fatalf("退出码 = %d, want %d; stdout: %s", code, exitRuntime, out)
	}
	if !strings.Contains(errOut, "档位表") {
		t.Errorf("stderr 应是可读的「还没有档位表」提示: %q", errOut)
	}
}

func TestGrantAddWritesAuditEntry(t *testing.T) {
	_, logPath, rc := newGrantEnv(t)
	name, _ := signerContext(t)

	code, out, errOut := rc("grant", "add", "--scope", testGrantScope, "--ttl", "15m", "--count", "3")
	if code != exitOK {
		t.Fatalf("grant add 退出码 = %d; stderr: %s", code, errOut)
	}
	var doc grantAddDoc
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); err != nil {
		t.Fatalf("stdout 非 grantAddDoc: %v", err)
	}

	var found bool
	for _, rec := range readGrantAudit(t, logPath) {
		if rec.Tool != "grant_issue" {
			continue
		}
		found = true
		if rec.Identity != txIdentity {
			t.Errorf("审计 identity = %q, want %q", rec.Identity, txIdentity)
		}
		if rec.Outcome != "success" {
			t.Errorf("审计 outcome = %q, want success", rec.Outcome)
		}
		for _, key := range []string{"grant_id", "scope", "ttl_seconds", "max_uses", "issued_by", "for_user"} {
			if _, ok := rec.Args[key]; !ok {
				t.Errorf("审计 args 缺 %q: %+v", key, rec.Args)
			}
		}
		if rec.Args["for_user"] != "" {
			t.Errorf("未绑定条子的审计 for_user = %v, want 空串", rec.Args["for_user"])
		}
		if _, ok := rec.Args["for_uid"]; ok {
			t.Errorf("未绑定条子的审计不得写 for_uid: %+v", rec.Args)
		}
		if rec.Args["grant_id"] != doc.ID {
			t.Errorf("审计 grant_id = %v, want %s", rec.Args["grant_id"], doc.ID)
		}
		if rec.Args["issued_by"] != name {
			t.Errorf("审计 issued_by = %v, want %s", rec.Args["issued_by"], name)
		}
		if rec.Args["ttl_seconds"] != float64(900) {
			t.Errorf("审计 ttl_seconds = %v, want 900", rec.Args["ttl_seconds"])
		}
	}
	if !found {
		t.Fatalf("审计日志里没有 grant_issue 条目: %+v", readGrantAudit(t, logPath))
	}
}

func TestGrantListShowsGrantsAndUsage(t *testing.T) {
	dir, _, rc := newGrantEnv(t)
	txDir := t.TempDir()
	t.Setenv("DAEDALUS_TX_DIR", txDir)

	now := time.Now().UTC()
	live := &grant.Grant{
		ID: "g-20261120-aaaaaaaa", Scope: []string{testGrantScope}, IssuedBy: "alice",
		IssuedAt: now, ExpiresAt: now.Add(time.Hour), MaxUses: 3, Note: "live",
	}
	dead := &grant.Grant{
		ID: "g-20261120-bbbbbbbb", Scope: []string{"systemd:user:start:web.service"}, IssuedBy: "bob",
		IssuedAt: now.Add(-2 * time.Hour), ExpiresAt: now.Add(-time.Minute), MaxUses: 1,
	}
	writeTestGrant(t, dir, live)
	writeTestGrant(t, dir, dead)

	me, err := user.Current()
	if err != nil {
		t.Fatalf("取当前用户失败: %v", err)
	}
	wantUID, err := strconv.Atoi(me.Uid)
	if err != nil {
		t.Fatalf("解析当前 uid 失败: %v", err)
	}
	// The grant owner is the test process itself and no executor is bound => the unique
	// legal executor is the owner, and the ledger is split per that uid.
	usagePath, err := grant.UsageLogPathFor(uint32(wantUID))
	if err != nil {
		t.Fatalf("解析用量日志路径失败: %v", err)
	}
	if err := grant.RecordUse(usagePath, live.ID, now); err != nil {
		t.Fatalf("写用量记账失败: %v", err)
	}

	code, out, errOut := rc("grant", "list")
	if code != exitOK {
		t.Fatalf("grant list 退出码 = %d; stderr: %s", code, errOut)
	}
	oneJSONDoc(t, out)
	var doc grantListDoc
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); err != nil {
		t.Fatalf("stdout 非 grantListDoc: %v (%q)", err, out)
	}
	if len(doc.Grants) != 2 {
		t.Fatalf("条子数 = %d, want 2: %+v", len(doc.Grants), doc.Grants)
	}
	if doc.Grants[0].ID != live.ID || doc.Grants[1].ID != dead.ID {
		t.Errorf("列表应按 id 升序: %+v", doc.Grants)
	}
	if doc.Grants[0].Used != 1 || doc.Grants[0].Expired {
		t.Errorf("live 条子 used=%d expired=%v, want 1/false", doc.Grants[0].Used, doc.Grants[0].Expired)
	}
	if !doc.Grants[0].UsageKnown {
		t.Errorf("属主自己的账本读得到, usage_known 应为 true: %+v", doc.Grants[0])
	}
	if doc.Grants[0].IssuedBy != "alice" || doc.Grants[0].MaxUses != 3 {
		t.Errorf("live 条子字段异常: %+v", doc.Grants[0])
	}
	if doc.Grants[0].OwnerUID != wantUID || doc.Grants[1].OwnerUID != wantUID {
		t.Errorf("owner_uid = %d/%d, want %d(文件属主是唯一可信身份)",
			doc.Grants[0].OwnerUID, doc.Grants[1].OwnerUID, wantUID)
	}
	if doc.Grants[0].Owner != me.Username {
		t.Errorf("owner = %q, want %q(由 stat uid 反查, 不用自报 issued_by)", doc.Grants[0].Owner, me.Username)
	}
	if doc.Grants[0].ForUID != nil || doc.Grants[0].ForUser != "" {
		t.Errorf("未绑定条子不得带 for_uid/for_user: %+v", doc.Grants[0])
	}
	if !doc.Grants[1].Expired {
		t.Errorf("dead 条子应标记 expired: %+v", doc.Grants[1])
	}
}

func TestGrantListEmptyWhenDirMissing(t *testing.T) {
	dir, _, rc := newGrantEnv(t)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatalf("删条子目录失败: %v", err)
	}

	code, out, errOut := rc("grant", "list")
	if code != exitOK {
		t.Fatalf("grant list 退出码 = %d; stderr: %s", code, errOut)
	}
	var doc grantListDoc
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); err != nil {
		t.Fatalf("stdout 非 grantListDoc: %v (%q)", err, out)
	}
	if len(doc.Grants) != 0 || len(doc.Invalid) != 0 {
		t.Errorf("目录缺失应给出空列表: %+v", doc)
	}
}

func TestGrantListReportsInvalidFiles(t *testing.T) {
	dir, _, rc := newGrantEnv(t)
	if err := os.WriteFile(filepath.Join(dir, "bad.json"), []byte("{oops"), 0o644); err != nil {
		t.Fatalf("写坏条子失败: %v", err)
	}

	code, out, errOut := rc("grant", "list")
	if code != exitOK {
		t.Fatalf("grant list 退出码 = %d; stderr: %s", code, errOut)
	}
	var doc grantListDoc
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); err != nil {
		t.Fatalf("stdout 非 grantListDoc: %v", err)
	}
	if len(doc.Invalid) != 1 || doc.Invalid[0].File != "bad.json" || doc.Invalid[0].Error == "" {
		t.Errorf("坏条子应单独列出: %+v", doc.Invalid)
	}
}

func TestGrantAddRefusesForeignSudoUserAsNonRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 能 chown 到任何用户, 本用例只测非 root 的属主门")
	}
	dir, _, rc := newGrantEnv(t)
	own, err := user.Current()
	if err != nil {
		t.Fatalf("取当前用户失败: %v", err)
	}
	other := otherNonRootUser(t, own.Uid)
	// A forged SUDO_USER is useless: a non-root chown to another uid necessarily fails,
	// so the issuance is rejected as a whole.
	t.Setenv("SUDO_USER", other.Username)
	writeAutonomy(t, fmt.Sprintf(
		"[[signer]]\nuser = %q\nmax_scope = [\"systemd:user:restart:*\"]\nmax_ttl = \"2h\"\nmax_uses = 5\n",
		other.Username))

	code, out, errOut := rc("grant", "add", "--scope", testGrantScope)
	if code != exitRuntime {
		t.Fatalf("退出码 = %d, want %d; stdout: %s", code, exitRuntime, out)
	}
	if !strings.Contains(errOut, "属主") {
		t.Errorf("stderr 应说明属主无法改成真实发起人: %q", errOut)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读条子目录失败: %v", err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") {
			t.Fatalf("拒绝签发后不应留下条子文件: %s", e.Name())
		}
	}
}

func TestGrantRevokeRemovesOwnGrant(t *testing.T) {
	dir, logPath, rc := newGrantEnv(t)
	u, err := user.Current()
	if err != nil {
		t.Fatalf("取当前用户失败: %v", err)
	}
	t.Setenv("SUDO_USER", u.Username)
	now := time.Now().UTC()
	g := &grant.Grant{
		ID: "g-20261120-cccccccc", Scope: []string{testGrantScope}, IssuedBy: u.Username,
		IssuedAt: now, ExpiresAt: now.Add(time.Hour), MaxUses: 1,
	}
	path := writeTestGrant(t, dir, g)
	ownUID, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		t.Fatalf("解析当前 uid 失败: %v", err)
	}

	code, out, errOut := rc("grant", "revoke", g.ID)
	if code != exitOK {
		t.Fatalf("grant revoke 退出码 = %d; stderr: %s", code, errOut)
	}
	oneJSONDoc(t, out)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("条子文件应已被删除, stat err = %v", err)
	}

	var found bool
	for _, rec := range readGrantAudit(t, logPath) {
		if rec.Tool != "grant_revoke" {
			continue
		}
		found = true
		if rec.Identity != txIdentity || rec.Outcome != "success" {
			t.Errorf("revoke 审计异常: %+v", rec)
		}
		if rec.Args["grant_id"] != g.ID {
			t.Errorf("revoke 审计 grant_id = %v, want %s", rec.Args["grant_id"], g.ID)
		}
		if rec.Args["owner_uid"] != float64(ownUID) {
			t.Errorf("revoke 审计 owner_uid = %v, want %d(身份以文件属主为准)", rec.Args["owner_uid"], ownUID)
		}
	}
	if !found {
		t.Fatalf("审计日志里没有 grant_revoke 条目")
	}
}

func TestGrantRevokeRefusesOtherOwner(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 允许撤销任何人的条子, 本用例只测非 root 的属主门")
	}
	dir, _, rc := newGrantEnv(t)
	own, err := user.Current()
	if err != nil {
		t.Fatalf("取当前用户失败: %v", err)
	}
	other := otherNonRootUser(t, own.Uid)
	t.Setenv("SUDO_USER", other.Username)

	now := time.Now().UTC()
	g := &grant.Grant{
		ID: "g-20261120-dddddddd", Scope: []string{testGrantScope}, IssuedBy: own.Username,
		IssuedAt: now, ExpiresAt: now.Add(time.Hour), MaxUses: 1,
	}
	path := writeTestGrant(t, dir, g)

	code, out, errOut := rc("grant", "revoke", g.ID)
	if code != exitRuntime {
		t.Fatalf("退出码 = %d, want %d; stdout: %s", code, exitRuntime, out)
	}
	if !strings.Contains(errOut, "root") {
		t.Errorf("stderr 应提示需要 root: %q", errOut)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("拒绝后条子文件必须仍在: %v", err)
	}
}

func TestGrantRevokeUnsafeIDAndMissing(t *testing.T) {
	t.Run("路径逃逸的 id", func(t *testing.T) {
		_, _, rc := newGrantEnv(t)
		code, out, _ := rc("grant", "revoke", "../evil")
		if code != exitUsage {
			t.Fatalf("退出码 = %d, want %d; stdout: %s", code, exitUsage, out)
		}
	})
	t.Run("条子不存在", func(t *testing.T) {
		_, _, rc := newGrantEnv(t)
		code, out, errOut := rc("grant", "revoke", "g-20260101-deadbeef")
		if code != exitRuntime {
			t.Fatalf("退出码 = %d, want %d; stdout: %s", code, exitRuntime, out)
		}
		if !strings.Contains(errOut, "不存在") {
			t.Errorf("stderr 应说明条子不存在: %q", errOut)
		}
	})
}

func TestGrantUsageMentionsSubcommands(t *testing.T) {
	var buf bytes.Buffer
	text := usage()
	buf.WriteString(text)
	for _, want := range []string{"grant add", "grant list", "grant revoke", "--scope", "--ttl", "--count", "--for"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("usage 缺 %q", want)
		}
	}
}

// TestCanRevoke pins the "file owner != oneself" gate directly: as non-root one cannot create
// a file owned by somebody else, so the decision itself is unit-tested.
func TestCanRevoke(t *testing.T) {
	tests := []struct {
		name      string
		fileUID   int
		issuerUID int
		euid      int
		wantErr   bool
	}{
		{name: "非 root 且属主不同 ⇒ 拒", fileUID: 1001, issuerUID: 1000, euid: 1000, wantErr: true},
		{name: "非 root 且属主相同 ⇒ 过", fileUID: 1000, issuerUID: 1000, euid: 1000},
		{name: "root 且属主不同 ⇒ 过", fileUID: 1001, issuerUID: 1000, euid: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := canRevoke(tc.fileUID, tc.issuerUID, tc.euid)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("canRevoke(%d, %d, %d) = nil, want 拒", tc.fileUID, tc.issuerUID, tc.euid)
				}
				if !strings.Contains(err.Error(), "root") {
					t.Errorf("拒绝原因应点明需要 root: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("canRevoke(%d, %d, %d) = %v, want 放行", tc.fileUID, tc.issuerUID, tc.euid, err)
			}
		})
	}
}

// TestIssuerIdentity pins the proxy-signing semantics: ownership and signing permission
// both follow the real issuer (SUDO_USER preferred).
func TestIssuerIdentity(t *testing.T) {
	lookupUsers := func(users map[string]*user.User) func(string) (*user.User, error) {
		return func(name string) (*user.User, error) {
			if u, ok := users[name]; ok {
				return u, nil
			}
			return nil, fmt.Errorf("user: unknown user %s", name)
		}
	}

	t.Run("非 root + SUDO_USER=alice", func(t *testing.T) {
		uid, name, err := issuerIdentity(1000, "alice",
			lookupUsers(map[string]*user.User{"alice": {Uid: "1001", Username: "alice"}}))
		if err != nil {
			t.Fatalf("issuerIdentity 失败: %v", err)
		}
		if uid != 1001 || name != "alice" {
			t.Errorf("issuerIdentity = (%d, %q), want (1001, \"alice\")", uid, name)
		}
	})

	t.Run("root + SUDO_USER=alice ⇒ 属主仍是调用者", func(t *testing.T) {
		uid, name, err := issuerIdentity(0, "alice",
			lookupUsers(map[string]*user.User{"alice": {Uid: "1001", Username: "alice"}}))
		if err != nil {
			t.Fatalf("issuerIdentity 失败: %v", err)
		}
		if uid != 1001 || name != "alice" {
			t.Errorf("issuerIdentity = (%d, %q), want (1001, \"alice\")", uid, name)
		}
	})

	t.Run("非 root + SUDO_USER 查不到 ⇒ 拒", func(t *testing.T) {
		_, _, err := issuerIdentity(1000, "no-such-user", lookupUsers(nil))
		if err == nil {
			t.Fatal("SUDO_USER 查不到用户时必须拒绝签发")
		}
		if !strings.Contains(err.Error(), "SUDO_USER") {
			t.Errorf("错误应点名 SUDO_USER: %v", err)
		}
	})

	t.Run("root + 无 SUDO_USER ⇒ root", func(t *testing.T) {
		uid, name, err := issuerIdentity(0, "", lookupNameOrUID)
		if err != nil {
			t.Fatalf("issuerIdentity 失败: %v", err)
		}
		if uid != 0 || name != "root" {
			t.Errorf("issuerIdentity = (%d, %q), want (0, \"root\")", uid, name)
		}
	})

	t.Run("名字取 NSS 规范化结果", func(t *testing.T) {
		uid, name, err := issuerIdentity(1000, "alice-alias",
			lookupUsers(map[string]*user.User{"alice-alias": {Uid: "1001", Username: "alice"}}))
		if err != nil {
			t.Fatalf("issuerIdentity 失败: %v", err)
		}
		if uid != 1001 || name != "alice" {
			t.Errorf("issuerIdentity = (%d, %q), want (1001, \"alice\")", uid, name)
		}
	})
}

// TestGrantAddChownsToIssuer pins the positive chown: it asserts (path, uid) verbatim.
func TestGrantAddChownsToIssuer(t *testing.T) {
	dir, _, rc := newGrantEnv(t)
	_, uid := signerContext(t)

	type chownCall struct {
		path string
		uid  int
		gid  int
	}
	var calls []chownCall
	orig := chownFile
	chownFile = func(path string, uid, gid int) error {
		calls = append(calls, chownCall{path: path, uid: uid, gid: gid})
		return nil
	}
	t.Cleanup(func() { chownFile = orig })

	code, out, errOut := rc("grant", "add", "--scope", testGrantScope)
	if code != exitOK {
		t.Fatalf("grant add 退出码 = %d; stderr: %s", code, errOut)
	}
	var doc grantAddDoc
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); err != nil {
		t.Fatalf("stdout 非 grantAddDoc: %v", err)
	}

	if len(calls) != 1 {
		t.Fatalf("chown 调用次数 = %d, want 1(chown 是身份生效的唯一落点): %+v", len(calls), calls)
	}
	got := calls[0]
	if got.uid != int(uid) {
		t.Errorf("chown uid = %d, want %d", got.uid, uid)
	}
	if got.gid != -1 {
		t.Errorf("chown gid = %d, want -1(只改属主)", got.gid)
	}
	if filepath.Dir(got.path) != dir {
		t.Errorf("chown 路径目录 = %q, want %q", filepath.Dir(got.path), dir)
	}
	base := filepath.Base(got.path)
	if !strings.HasPrefix(base, ".grant-") || !strings.HasSuffix(base, ".tmp") {
		t.Errorf("chown 应作用于同目录临时文件, 实际 %q", base)
	}
	if _, err := os.Stat(filepath.Join(dir, doc.ID+".json")); err != nil {
		t.Errorf("条子最终文件不存在: %v", err)
	}
}

// TestGrantAddFailsAfterIDCollisions pins that three collisions must never silently overwrite.
func TestGrantAddFailsAfterIDCollisions(t *testing.T) {
	dir, _, rc := newGrantEnv(t)
	signerContext(t)

	const fixed = "g-20261120-ffffffff"
	existing := filepath.Join(dir, fixed+".json")
	if err := os.WriteFile(existing, []byte("{}"), 0o644); err != nil {
		t.Fatalf("预置条子失败: %v", err)
	}
	orig := newGrantID
	newGrantID = func(time.Time) (string, error) { return fixed, nil }
	t.Cleanup(func() { newGrantID = orig })

	code, out, errOut := rc("grant", "add", "--scope", testGrantScope)
	if code != exitRuntime {
		t.Fatalf("退出码 = %d, want %d; stdout: %s", code, exitRuntime, out)
	}
	if !strings.Contains(errOut, "唯一 id") {
		t.Errorf("stderr 应说明生成唯一 id 失败: %q", errOut)
	}
	oneJSONDoc(t, out)
	data, err := os.ReadFile(existing)
	if err != nil {
		t.Fatalf("既有条子不应被删: %v", err)
	}
	if string(data) != "{}" {
		t.Errorf("既有条子被覆盖: %q", data)
	}
}

// TestGrantDirRejectsRelativePath pins that DAEDALUS_GRANTS_DIR must be an absolute path.
func TestGrantDirRejectsRelativePath(t *testing.T) {
	tests := []struct {
		name string
		argv []string
	}{
		{"add", []string{"grant", "add", "--scope", testGrantScope}},
		{"list", []string{"grant", "list"}},
		{"revoke", []string{"grant", "revoke", "g-20260101-deadbeef"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, _, rc := newGrantEnv(t)
			signerContext(t)
			const rel = "daedalus-rel-grants-test"
			t.Cleanup(func() { _ = os.RemoveAll(rel) })
			t.Setenv(envGrantsDir, rel)

			code, out, errOut := rc(tc.argv...)
			if code != exitRuntime {
				t.Fatalf("退出码 = %d, want %d; stdout: %s", code, exitRuntime, out)
			}
			if !strings.Contains(errOut, "绝对路径") {
				t.Errorf("stderr 应点明必须是绝对路径: %q", errOut)
			}
			oneJSONDoc(t, out)
			if _, err := os.Stat(rel); err == nil {
				t.Errorf("相对路径不得被创建: %s", rel)
			}
		})
	}
}

// TestGrantListKeysIDByFileName pins "a listed id can always be revoked": a hand-written file
// carrying a different id only reaches invalid[].
func TestGrantListKeysIDByFileName(t *testing.T) {
	dir, _, rc := newGrantEnv(t)
	now := time.Now().UTC()
	g := &grant.Grant{
		ID: "g-20261120-abcdef01", Scope: []string{testGrantScope}, IssuedBy: "alice",
		IssuedAt: now, ExpiresAt: now.Add(time.Hour), MaxUses: 1,
	}
	data, err := json.Marshal(g)
	if err != nil {
		t.Fatalf("序列化条子失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "renamed.json"), data, 0o644); err != nil {
		t.Fatalf("写条子失败: %v", err)
	}

	code, out, errOut := rc("grant", "list")
	if code != exitOK {
		t.Fatalf("grant list 退出码 = %d; stderr: %s", code, errOut)
	}
	var doc grantListDoc
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); err != nil {
		t.Fatalf("stdout 非 grantListDoc: %v", err)
	}
	if len(doc.Grants) != 0 {
		t.Errorf("文件名与 id 不一致的条子不得列出: %+v", doc.Grants)
	}
	if len(doc.Invalid) != 1 || doc.Invalid[0].File != "renamed.json" {
		t.Errorf("文件名与 id 不一致的条子应进 invalid[]: %+v", doc.Invalid)
	}

	// Counter-proof: that id could not be revoked anyway, so listing it would only mislead.
	code, _, errOut = rc("grant", "revoke", g.ID)
	if code != exitRuntime || !strings.Contains(errOut, "不存在") {
		t.Errorf("按文件里自报的 id 撤销应失败: code=%d stderr=%q", code, errOut)
	}
}

// TestGrantHelpExitsOK pins that help is a success path, not a usage error.
func TestGrantHelpExitsOK(t *testing.T) {
	for _, argv := range [][]string{
		{"grant", "-h"},
		{"grant", "--help"},
		{"grant", "help"},
		{"grant", "add", "--help"},
		{"grant", "add", "help"},
		{"grant", "list", "--help"},
		{"grant", "revoke", "-h"},
	} {
		t.Run(strings.Join(argv, " "), func(t *testing.T) {
			_, _, rc := newGrantEnv(t)
			code, out, _ := rc(argv...)
			if code != exitOK {
				t.Fatalf("退出码 = %d, want %d; stdout: %s", code, exitOK, out)
			}
			if !strings.Contains(out, "grant add") || !strings.Contains(out, "用法") {
				t.Errorf("应输出 usage: %q", out)
			}
		})
	}
}

// TestGrantAddNoteValues pins that an empty --note is legal while a value starting with --
// counts as a missing value.
func TestGrantAddNoteValues(t *testing.T) {
	t.Run("空备注合法", func(t *testing.T) {
		dir, _, rc := newGrantEnv(t)
		signerContext(t)

		code, out, errOut := rc("grant", "add", "--scope", testGrantScope, "--note", "")
		if code != exitOK {
			t.Fatalf("退出码 = %d; stderr: %s", code, errOut)
		}
		var doc grantAddDoc
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); err != nil {
			t.Fatalf("stdout 非 grantAddDoc: %v", err)
		}
		data, err := os.ReadFile(filepath.Join(dir, doc.ID+".json"))
		if err != nil {
			t.Fatalf("读条子失败: %v", err)
		}
		g, err := grant.Parse(data)
		if err != nil {
			t.Fatalf("条子过不了 grant.Parse: %v", err)
		}
		if g.Note != "" {
			t.Errorf("空备注应原样保留为空, 实际 %q", g.Note)
		}
	})

	t.Run("以 -- 开头的值视为缺值", func(t *testing.T) {
		_, _, rc := newGrantEnv(t)
		code, out, _ := rc("grant", "add", "--scope", testGrantScope, "--note", "--ttl", "30m")
		if code != exitUsage {
			t.Fatalf("退出码 = %d, want %d; stdout: %s", code, exitUsage, out)
		}
		oneJSONDoc(t, out)
	})

	t.Run("--note 后无值", func(t *testing.T) {
		_, _, rc := newGrantEnv(t)
		code, out, _ := rc("grant", "add", "--scope", testGrantScope, "--note")
		if code != exitUsage {
			t.Fatalf("退出码 = %d, want %d; stdout: %s", code, exitUsage, out)
		}
		oneJSONDoc(t, out)
	})
}

// TestGrantAddDistinguishesBrokenAutonomyConfig pins the two distinct messages for
// "no tier table" and "tier table invalid".
func TestGrantAddDistinguishesBrokenAutonomyConfig(t *testing.T) {
	_, _, rc := newGrantEnv(t)
	if os.Geteuid() != 0 {
		t.Setenv("SUDO_USER", nonRootUser(t).Username)
	}
	writeAutonomy(t, "[[signer]\nuser = \"alice\"\n")

	code, out, errOut := rc("grant", "add", "--scope", testGrantScope)
	if code != exitRuntime {
		t.Fatalf("退出码 = %d, want %d; stdout: %s", code, exitRuntime, out)
	}
	if !strings.Contains(errOut, "不可用") {
		t.Errorf("stderr 应说明档位表存在但不可用: %q", errOut)
	}
	if strings.Contains(errOut, "还没有档位表") {
		t.Errorf("档位表非法时不得误报「没有档位表」: %q", errOut)
	}
	oneJSONDoc(t, out)
}
