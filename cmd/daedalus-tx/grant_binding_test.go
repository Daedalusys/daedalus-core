package main

// grant_binding_test.go covers grant issuer planning and binding/usage fields.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Daedalusys/daedalus-sdk/grant"
)

// fakeGrantLookup is the user table for the pure-function tests: it looks up by
// account name as well as by numeric uid, matching the two resolution shapes of
// lookupNameOrUID.
func fakeGrantLookup(users ...*user.User) func(string) (*user.User, error) {
	return func(key string) (*user.User, error) {
		for _, u := range users {
			if u.Username == key || u.Uid == key {
				return u, nil
			}
		}
		return nil, fmt.Errorf("user: unknown user %s", key)
	}
}

// TestPlanGrantIssue covers the root branch: the test process is non-root and cannot
// reach the euid 0 entry point, so identity resolution is extracted into a pure
// function that is fed euid/SUDO_USER directly.
func TestPlanGrantIssue(t *testing.T) {
	alice := &user.User{Uid: "1001", Username: "alice"}
	rootUser := &user.User{Uid: "0", Username: "root"}
	bob := &user.User{Uid: "1000", Username: "bob"}
	lookup := fakeGrantLookup(alice, rootUser, bob)

	t.Run("非 root + --for ⇒ 用法错", func(t *testing.T) {
		_, err := planGrantIssue(1000, "", "alice", lookup)
		if err == nil {
			t.Fatal("非 root 指定 --for 必须拒绝")
		}
		if !strings.Contains(err.Error(), "--for") || !strings.Contains(err.Error(), "root") {
			t.Errorf("错误应点明只有 root 能用 --for: %v", err)
		}
		var usageErr grantIssueUsageError
		if !errors.As(err, &usageErr) {
			t.Errorf("这类错应归为用法错(退出码 2): %v", err)
		}
	})

	t.Run("root + 无 --for ⇒ 用法错", func(t *testing.T) {
		_, err := planGrantIssue(0, "", "", lookup)
		if err == nil {
			t.Fatal("root 不写明给谁必须拒绝(未绑定 root 条子谁都用不了)")
		}
		if !strings.Contains(err.Error(), "必须写明给谁") {
			t.Errorf("错误应点明 root 必须写明给谁: %v", err)
		}
		var usageErr grantIssueUsageError
		if !errors.As(err, &usageErr) {
			t.Errorf("这类错应归为用法错(退出码 2): %v", err)
		}
	})

	t.Run("root + --for 存在的用户 ⇒ 属主 root 且绑定目标", func(t *testing.T) {
		plan, err := planGrantIssue(0, "", "alice", lookup)
		if err != nil {
			t.Fatalf("planGrantIssue 失败: %v", err)
		}
		if plan.issuer.uid != 0 || plan.issuer.name != "root" {
			t.Errorf("issuer = (%d, %q), want (0, \"root\")", plan.issuer.uid, plan.issuer.name)
		}
		if plan.forUID == nil || *plan.forUID != 1001 {
			t.Errorf("forUID = %v, want 1001", plan.forUID)
		}
		if plan.forUser != "alice" {
			t.Errorf("forUser = %q, want \"alice\"", plan.forUser)
		}
	})

	t.Run("root + --for 时忽略 SUDO_USER", func(t *testing.T) {
		plan, err := planGrantIssue(0, "bob", "alice", lookup)
		if err != nil {
			t.Fatalf("planGrantIssue 失败: %v", err)
		}
		if plan.issuer.uid != 0 || plan.issuer.name != "root" {
			t.Errorf("写明给谁时署名必须是 root, 实得 (%d, %q)", plan.issuer.uid, plan.issuer.name)
		}
	})

	t.Run("root + --for 不存在的用户 ⇒ 错", func(t *testing.T) {
		_, err := planGrantIssue(0, "", "no-such-user", lookup)
		if err == nil {
			t.Fatal("目标用户不存在必须拒绝")
		}
		if !strings.Contains(err.Error(), "不存在") {
			t.Errorf("错误应点明用户不存在: %v", err)
		}
	})

	t.Run("非 root + 无 --for ⇒ 签给自己且不绑定", func(t *testing.T) {
		plan, err := planGrantIssue(1000, "", "", lookup)
		if err != nil {
			t.Fatalf("planGrantIssue 失败: %v", err)
		}
		if plan.issuer.uid != 1000 || plan.issuer.name != "bob" {
			t.Errorf("issuer = (%d, %q), want (1000, \"bob\")", plan.issuer.uid, plan.issuer.name)
		}
		if plan.forUID != nil {
			t.Errorf("非 root 签给自己的条子不得绑定执行者: %v", *plan.forUID)
		}
		if plan.forUser != "" {
			t.Errorf("未绑定时 forUser 必须为空, 实得 %q", plan.forUser)
		}
	})

	t.Run("root + SUDO_USER=普通用户 + 无 --for ⇒ 属主是调用者", func(t *testing.T) {
		plan, err := planGrantIssue(0, "alice", "", lookup)
		if err != nil {
			t.Fatalf("planGrantIssue 失败: %v", err)
		}
		if plan.issuer.uid != 1001 || plan.issuer.name != "alice" {
			t.Errorf("issuer = (%d, %q), want (1001, \"alice\")", plan.issuer.uid, plan.issuer.name)
		}
		if plan.forUID != nil {
			t.Errorf("未绑定条子不得带 forUID: %v", *plan.forUID)
		}
	})

	t.Run("root + SUDO_USER=root + 无 --for ⇒ 错(不变量兜住)", func(t *testing.T) {
		_, err := planGrantIssue(0, "root", "", lookup)
		if err == nil {
			t.Fatal("SUDO_USER=root 且无 --for 必须拒绝")
		}
		if !strings.Contains(err.Error(), "必须写明给谁") {
			t.Errorf("错误应由 root 未绑定不变量给出: %v", err)
		}
	})

	t.Run("root + --for root ⇒ forUID 指向 0 而不是 nil", func(t *testing.T) {
		plan, err := planGrantIssue(0, "", "root", lookup)
		if err != nil {
			t.Fatalf("planGrantIssue 失败: %v", err)
		}
		if plan.forUID == nil {
			t.Fatal("--for root 必须绑定到 uid 0, 不能用 nil 冒充")
		}
		if *plan.forUID != 0 {
			t.Errorf("forUID = %d, want 0", *plan.forUID)
		}
		if plan.forUser != "root" {
			t.Errorf("forUser = %q, want \"root\"", plan.forUser)
		}
	})
}

// TestGrantAddWithoutForLeavesUnbound pins the ordinary non-root issuance without
// --for: the grant owner is oneself and the file carries no for_uid key (unbound is
// not "bound to 0").
func TestGrantAddWithoutForLeavesUnbound(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 不写 --for 按设计被拒, 本用例只测非 root 的未绑定签发")
	}
	dir, _, rc := newGrantEnv(t)
	_, uid := signerContext(t)

	code, out, errOut := rc("grant", "add", "--scope", testGrantScope)
	if code != exitOK {
		t.Fatalf("退出码 = %d, want 0; stderr: %s", code, errOut)
	}
	var doc grantAddDoc
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); err != nil {
		t.Fatalf("stdout 非 grantAddDoc: %v", err)
	}
	if doc.ForUID != nil || doc.ForUser != "" {
		t.Errorf("未绑定签发的输出不得带 for_uid/for_user: %+v", doc)
	}
	path := filepath.Join(dir, doc.ID+".json")
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("条子文件不存在: %v", err)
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
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("条子不是 JSON 对象: %v", err)
	}
	if _, ok := raw["for_uid"]; ok {
		t.Errorf("未绑定条子的 JSON 不得出现 for_uid 键: %s", data)
	}
	if _, ok := raw["for_user"]; ok {
		t.Errorf("未绑定条子的 JSON 不得出现 for_user 键: %s", data)
	}
}

// TestGrantAddWithForRefusedForNonRoot pins that --for is root-only: using it as non-root is a usage error (exit code 2).
func TestGrantAddWithForRefusedForNonRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 用 --for 是合法路径, 本用例只测非 root 的拒绝")
	}
	dir, _, rc := newGrantEnv(t)
	u, err := user.Current()
	if err != nil {
		t.Fatalf("取当前用户失败: %v", err)
	}

	code, out, errOut := rc("grant", "add", "--scope", testGrantScope, "--for", u.Username)
	if code != exitUsage {
		t.Fatalf("退出码 = %d, want %d; stdout: %s", code, exitUsage, out)
	}
	if !strings.Contains(errOut, "--for") || !strings.Contains(errOut, "root") {
		t.Errorf("stderr 应点明只有 root 能用 --for: %q", errOut)
	}
	oneJSONDoc(t, out)
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("拒绝后目录应为空: %v", entries)
	}
}

// TestGrantListShowsBindingFields pins the owner / for_uid / for_user / usage_known shape of grant list.
func TestGrantListShowsBindingFields(t *testing.T) {
	dir, _, rc := newGrantEnv(t)
	me, err := user.Current()
	if err != nil {
		t.Fatalf("取当前用户失败: %v", err)
	}
	now := time.Now().UTC()
	unbound := &grant.Grant{
		ID: "g-20261120-11111111", Scope: []string{testGrantScope}, IssuedBy: "self",
		IssuedAt: now, ExpiresAt: now.Add(time.Hour), MaxUses: 1,
	}
	boundUID := uint32(1001)
	declared := &grant.Grant{
		ID: "g-20261120-22222222", Scope: []string{testGrantScope}, IssuedBy: "self",
		IssuedAt: now, ExpiresAt: now.Add(time.Hour), MaxUses: 1,
		ForUID: &boundUID, ForUser: "alice",
	}
	writeTestGrant(t, dir, unbound)
	writeTestGrant(t, dir, declared)

	code, out, errOut := rc("grant", "list")
	if code != exitOK {
		t.Fatalf("grant list 退出码 = %d; stderr: %s", code, errOut)
	}
	var doc grantListDoc
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); err != nil {
		t.Fatalf("stdout 非 grantListDoc: %v (%q)", err, out)
	}
	if len(doc.Grants) != 2 {
		t.Fatalf("条子数 = %d, want 2: %+v", len(doc.Grants), doc.Grants)
	}
	var raw struct {
		Grants []map[string]json.RawMessage `json:"grants"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &raw); err != nil {
		t.Fatalf("stdout 非 grantListDoc: %v", err)
	}
	for _, key := range []string{"owner", "usage_known"} {
		if _, ok := raw.Grants[0][key]; !ok {
			t.Errorf("grant list 缺 %q 键: %s", key, out)
		}
	}
	if _, ok := raw.Grants[0]["for_uid"]; ok {
		t.Errorf("未绑定条子不得出现 for_uid 键: %s", out)
	}
	if _, ok := raw.Grants[1]["for_uid"]; !ok {
		t.Errorf("绑定条子必须出现 for_uid 键: %s", out)
	}
	if doc.Grants[0].Owner != me.Username {
		t.Errorf("owner = %q, want %q(由 stat uid 反查, 不用自报 issued_by)", doc.Grants[0].Owner, me.Username)
	}
	if doc.Grants[0].ForUID != nil || doc.Grants[0].ForUser != "" {
		t.Errorf("未绑定条子不得带 for_uid/for_user: %+v", doc.Grants[0])
	}
	if doc.Grants[1].ForUID == nil || *doc.Grants[1].ForUID != boundUID || doc.Grants[1].ForUser != "alice" {
		t.Errorf("绑定条子字段异常: %+v", doc.Grants[1])
	}
	// A non-root owner that declares for_uid => this grant has no legal executor, so used is only a placeholder.
	if doc.Grants[1].UsageKnown {
		t.Errorf("非 root 属主声明 for_uid 时 usage_known 必须为 false: %+v", doc.Grants[1])
	}
	// The owner's own unbound grant: no ledger exists => a real zero count.
	if !doc.Grants[0].UsageKnown || doc.Grants[0].Used != 0 {
		t.Errorf("空账本应给出 used=0 且 usage_known=true: %+v", doc.Grants[0])
	}
}

// TestGrantListUsageFromBoundExecutorLedger pins that usage is read from the ledger of
// the **unique legal executor**: the grant issued by the test process is owned by
// oneself, so the ledger lands in usage-<own uid>.jsonl.
func TestGrantListUsageFromBoundExecutorLedger(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 未绑定条子按设计被拒, 本用例依赖非 root 自签")
	}
	_, _, rc := newGrantEnv(t)
	_, uid := signerContext(t)

	code, out, errOut := rc("grant", "add", "--scope", testGrantScope)
	if code != exitOK {
		t.Fatalf("grant add 退出码 = %d; stderr: %s", code, errOut)
	}
	var added grantAddDoc
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &added); err != nil {
		t.Fatalf("stdout 非 grantAddDoc: %v", err)
	}
	usagePath, err := grant.UsageLogPathFor(uid)
	if err != nil {
		t.Fatalf("解析用量日志路径失败: %v", err)
	}
	if err := grant.RecordUse(usagePath, added.ID, time.Now().UTC()); err != nil {
		t.Fatalf("写用量记账失败: %v", err)
	}

	code, out, errOut = rc("grant", "list")
	if code != exitOK {
		t.Fatalf("grant list 退出码 = %d; stderr: %s", code, errOut)
	}
	var doc grantListDoc
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); err != nil {
		t.Fatalf("stdout 非 grantListDoc: %v", err)
	}
	if len(doc.Grants) != 1 {
		t.Fatalf("条子数 = %d, want 1: %+v", len(doc.Grants), doc.Grants)
	}
	if doc.Grants[0].Used != 1 {
		t.Errorf("used = %d, want 1(账本按执行者分文件)", doc.Grants[0].Used)
	}
	if !doc.Grants[0].UsageKnown {
		t.Errorf("账本读得到时 usage_known 必须为 true: %+v", doc.Grants[0])
	}
}

// TestGrantListMissingLedgerIsKnownZero pins that "ledger absent" is a real zero count, not an untrusted count.
func TestGrantListMissingLedgerIsKnownZero(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 未绑定条子按设计被拒, 本用例依赖非 root 自签")
	}
	_, _, rc := newGrantEnv(t)
	signerContext(t)

	code, out, errOut := rc("grant", "add", "--scope", testGrantScope)
	if code != exitOK {
		t.Fatalf("grant add 退出码 = %d; stderr: %s", code, errOut)
	}
	var added grantAddDoc
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &added); err != nil {
		t.Fatalf("stdout 非 grantAddDoc: %v", err)
	}

	code, out, errOut = rc("grant", "list")
	if code != exitOK {
		t.Fatalf("grant list 退出码 = %d; stderr: %s", code, errOut)
	}
	var doc grantListDoc
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); err != nil {
		t.Fatalf("stdout 非 grantListDoc: %v", err)
	}
	if len(doc.Grants) != 1 {
		t.Fatalf("条子数 = %d, want 1: %+v", len(doc.Grants), doc.Grants)
	}
	if doc.Grants[0].Used != 0 {
		t.Errorf("空账本 used = %d, want 0", doc.Grants[0].Used)
	}
	if !doc.Grants[0].UsageKnown {
		t.Errorf("账本不存在是真实的 0 次, usage_known 应为 true: %+v", doc.Grants[0])
	}
}
