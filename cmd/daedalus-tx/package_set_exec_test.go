package main

// package_set_exec_test.go -- the minimal no-dnf test subset for the process helpers.
//
// Principle: pure functions (sidecar persistence / history parsing) are pinned
// directly; the process path only pins the injectable normalization kernel
// runNormalized and the "name gate does not exec" boundary -- unit tests never
// genuinely spawn dnf/rpm (slow and machine-state dependent; end-to-end assertions
// belong to the build machine).

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Daedalusys/daedalus-core/internal/tx"
)

// TestWriteDnfHistorySidecar_Happy: Given the tx root dir pointed at a temp dir via
// env, When writing the (txID, stepIndex, historyID) triple, Then the persisted path
// is `<txID>-<stepIndex>.dnf_history_id`, the content is the decimal ID, and the
// permission bits == 0o600.
func TestWriteDnfHistorySidecar_Happy(t *testing.T) {
	root := t.TempDir()
	t.Setenv("DAEDALUS_TX_DIR", root)

	const (
		txID  = "0123456789abcdef"
		step  = 3
		hisID = int64(42)
	)
	if err := writeDnfHistorySidecar(txID, step, hisID); err != nil {
		t.Fatalf("writeDnfHistorySidecar 返回错误: %v", err)
	}

	path := filepath.Join(root, "0123456789abcdef-3.dnf_history_id")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("sidecar 文件应存在: %v", err)
	}
	if got, want := string(data), strconv.FormatInt(hisID, 10); got != want {
		t.Errorf("sidecar 内容 = %q, 期望 %q", got, want)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat sidecar: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		// Assert a literal rather than the sidecarMode constant: if the constant were injected around, both sides would drift together and the test would stay green.
		t.Errorf("sidecar 权限位 = %o, 期望 0o600", perm)
	}
}

// TestWriteDnfHistorySidecar_TxRootErrorPropagates: gate --
// when dirs.TxRoot errors (env gave a relative path, fail-closed refuse without
// fallback), the error must propagate to the caller and never silently fall back to
// writing elsewhere.
func TestWriteDnfHistorySidecar_TxRootErrorPropagates(t *testing.T) {
	t.Setenv("DAEDALUS_TX_DIR", "relative/not/allowed")

	if err := writeDnfHistorySidecar("0123456789abcdef", 0, 1); err == nil {
		t.Fatal("dirs.TxRoot 错误必须传播, 实际返回 nil(静默兜底)")
	} else if !strings.Contains(err.Error(), "tx root 不可用") {
		t.Errorf("错误应包装为 tx root 不可用形态, 实际: %v", err)
	}
}

// TestDnfExec_StartFailure_Normalized: the normalization kernel of dnfExec normalizes a
// binary that cannot start to rc=126 + an Error explanation (same as systemctlUser),
// without panicking. The host has a real dnf installed and dnfBinary is a package
// constant that cannot be overridden, so the binary parameter of runNormalized is
// injected with a nonexistent path to pin this failure path.
func TestDnfExec_StartFailure_Normalized(t *testing.T) {
	res := runNormalized(context.Background(), dnfExecTimeout, "/nonexistent/daedalus-missing-binary", "history")
	if res.Returncode != 126 {
		t.Errorf("启动失败 rc = %d, 期望归一化 126", res.Returncode)
	}
	if res.Error == "" {
		t.Error("启动失败必须携带 Error 说明")
	}
}

// TestRunNormalized_ExitCodePassthrough: the kernel passes through the subprocess
// exit code (0 and non-zero), and normal execution sets no Error.
func TestRunNormalized_ExitCodePassthrough(t *testing.T) {
	if res := runNormalized(context.Background(), dnfExecTimeout, "/usr/bin/true"); res.Returncode != 0 || res.Error != "" {
		t.Errorf("true 应 rc=0 无 Error, 实际 %+v", res)
	}
	if res := runNormalized(context.Background(), dnfExecTimeout, "/usr/bin/false"); res.Returncode != 1 || res.Error != "" {
		t.Errorf("false 应 rc=1 透传且无 Error, 实际 %+v", res)
	}
}

// TestRpmQuery_RejectsBadName: the name gate rejects an invalid name (including
// injection separators) before exec, returning a zero result + error -- an invalid
// name never reaches the point of spawning the rpm process.
func TestRpmQuery_RejectsBadName(t *testing.T) {
	installed, version, err := rpmQuery(context.Background(), "htop; rm -rf /")
	if err == nil {
		t.Fatal("非法包名必须被名称门拒绝")
	}
	if !strings.Contains(err.Error(), "Invalid package name or pattern") {
		t.Errorf("错误应为名称门统一形态, 实际: %v", err)
	}
	if installed || version != "" {
		t.Errorf("名称门拒绝时应返回零值, 实际 installed=%v version=%q", installed, version)
	}
}

//
// Unit tests for the real readDnfHistoryID without dnf: dnfExecFn is itself an
// injection seam, so stubbing it to fabricate
// `dnf history` table output pins the three branches of the last-row Command line
// relevance check (matched capture / mismatch fail-closed / upgrade verb).
// End-to-end verification of real dnf output shapes is left to the build machine;
// here only the shape contract of parsing and decision is pinned.

// stubDnfHistoryTable overrides the dnfExecFn seam, fabricating the given
// `dnf history` table output; it also pins that readDnfHistoryID only ever issues
// the history subcommand argv (existing contract unchanged).
func stubDnfHistoryTable(t *testing.T, table string) {
	t.Helper()
	orig := dnfExecFn
	t.Cleanup(func() { dnfExecFn = orig })
	dnfExecFn = func(_ context.Context, args ...string) tx.OpResult {
		if len(args) != 1 || args[0] != "history" {
			t.Errorf("捕获只应实发 [history], got argv=%q", args)
		}
		return tx.OpResult{Stdout: table}
	}
}

// dnfHistoryTableWith fabricates a two-row table of "header + separator + one wget
// history transaction + the given last row" (the last row is the newest transaction
// and the relevance-decision target of each test).
func dnfHistoryTableWith(lastCmdline string, lastID int) string {
	return fmt.Sprintf(
		"    ID  | Command line             | Date and time    | Action(s)      | Altered\n"+
			"-------------------------------------------------------------------------------\n"+
			"     3 | install -y wget              | 2026-09-10 08:00 | Install        |    1\n"+
			"    %2d | %-26s | 2026-09-15 10:15 | Install        |    1\n",
		lastID, lastCmdline)
}

// TestReadDnfHistoryID_CaptureOnMatchedInstall: Given the last row's Command line is
// the Apply-issued shape "install -y htop", When readDnfHistoryID(install, htop),
// Then the last row's id 42 is returned (the intermediate -y token must not break
// the verb/name relevance check).
func TestReadDnfHistoryID_CaptureOnMatchedInstall(t *testing.T) {
	stubDnfHistoryTable(t, dnfHistoryTableWith("install -y htop", 42))

	id, err := readDnfHistoryID(context.Background(), "install", "htop")
	if err != nil {
		t.Fatalf("末行与本次事务相符必须捕获成功, got err=%v", err)
	}
	if id != 42 {
		t.Errorf("捕获 id = %d, want 42", id)
	}
}

// TestReadDnfHistoryID_FailClosedOnMismatch: Given a concurrency window -- the
// second-to-last row is this install htop, while the last row is "remove -y vim"
// committed by someone else's transaction; When readDnfHistoryID(install, htop), Then
// the error conveys "mismatch with this transaction command" and the id is 0 -- never
// return the id of the second-to-last or last row (fail-closed; Apply judges failure).
func TestReadDnfHistoryID_FailClosedOnMismatch(t *testing.T) {
	const table = "    ID  | Command line             | Date and time    | Action(s)      | Altered\n" +
		"-------------------------------------------------------------------------------\n" +
		"    42 | install -y htop              | 2026-09-15 10:00 | Install        |    1\n" +
		"    43 | remove -y vim                | 2026-09-15 10:01 | Removed        |    1\n"
	stubDnfHistoryTable(t, table)

	id, err := readDnfHistoryID(context.Background(), "install", "htop")
	if err == nil {
		t.Fatalf("末行属他人事务必须判捕获不可信, got id=%d err=nil", id)
	}
	if !strings.Contains(err.Error(), "与本次事务命令不符") {
		t.Errorf("错误串必须含不符语义, got %q", err.Error())
	}
	if id != 0 {
		t.Errorf("不符时必须返零值 id, got %d", id)
	}
}

// TestReadDnfHistoryID_CaptureOnMatchedUpgrade: Given the last row "upgrade -y kernel-core",
// When readDnfHistoryID(upgrade, kernel-core), Then the last row's id is captured --
// pinning that the relevance check holds for all three verbs (a name containing a
// hyphen does not affect token equality).
func TestReadDnfHistoryID_CaptureOnMatchedUpgrade(t *testing.T) {
	stubDnfHistoryTable(t, dnfHistoryTableWith("upgrade -y kernel-core", 7))

	id, err := readDnfHistoryID(context.Background(), "upgrade", "kernel-core")
	if err != nil {
		t.Fatalf("upgrade 相关性匹配必须捕获成功, got err=%v", err)
	}
	if id != 7 {
		t.Errorf("捕获 id = %d, want 7", id)
	}
}

// TestCmdlineMatches_TokenBoundaries: pure-function table-driven -- the first token
// must equal verb verbatim (prefix/substring do not count), name must be a standalone
// token (top must not match htop), intermediate tokens like -y are tolerated, and an
// empty Command line is always false.
func TestCmdlineMatches_TokenBoundaries(t *testing.T) {
	cases := []struct {
		name    string
		cmdline string
		verb    string
		pkg     string
		want    bool
	}{
		{"实发形态含-y", "install -y htop", "install", "htop", true},
		{"无-y 形态仍匹配", "install htop", "install", "htop", true},
		{"verb 不符拒", "remove -y vim", "install", "vim", false},
		{"verb 前缀不误伤", "reinstall -y htop", "install", "htop", false},
		{"name 子串不误伤: top 不匹配 htop token", "install -y htop", "install", "top", false},
		{"name 缺失拒", "install -y", "install", "htop", false},
		{"仅 verb 拒", "install", "install", "htop", false},
		{"空 Command line 拒", "", "install", "htop", false},
		{"verb 出现在非首位不算", "history undo -y install", "install", "htop", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := cmdlineMatches(tc.cmdline, tc.verb, tc.pkg); got != tc.want {
				t.Errorf("cmdlineMatches(%q, %q, %q) = %v, want %v", tc.cmdline, tc.verb, tc.pkg, got, tc.want)
			}
		})
	}
}
