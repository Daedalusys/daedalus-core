package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestRescue_NotOnHeadlessVariant: running rescue on a non-headless image must
// exit non-zero and mention "headless" on stderr. CI / dev machines / most hosts
// do not carry the VARIANT=headless marker; this assertion keeps the rescue
// subcommand confined to the daedalus-atomic headless variant.
//
// Here cmdRescue is called with the ["status"] subcommand: empty args are caught by
// usage first (stderr would not contain "headless"), and only non-empty args reach
// the IsHeadless gate, which prints "rescue: only on daedalus-atomic headless
// variant" to stderr -> satisfying the assertion.
func TestRescue_NotOnHeadlessVariant(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := cmdRescue(&stdout, &stderr, []string{"status"})
	if code == 0 {
		t.Fatalf("expected non-zero on non-headless host, got 0; stderr=%s", stderr.String())
	}
	if !strings.Contains(stderr.String(), "headless") {
		t.Fatalf("expected stderr to mention headless; got %s", stderr.String())
	}
}

// TestRescue_Status_Structure: documents the minimal data-structure contract needed
// by status output. detectRescueState must at least return an XrdpUnitState string --
// even on a non-headless host (systemctl unreachable / xrdp not installed) it must be
// non-empty ("unknown" fallback), which is the stable prerequisite of the status output format.
func TestRescue_Status_Structure(t *testing.T) {
	s := detectRescueState()
	if s.XrdpUnitState == "" {
		t.Fatalf("expected XrdpUnitState non-empty, got %+v", s)
	}
}

// ============================================================================
// 2026-10-22 real-machine regression: table-driven + flow tests for three defects
//
// Trigger scenario: running the three rescue subcommands on a real daedalus-atomic
// headless image. Per files/scripts/77-xrdp.sh the headless image **ships without
// xrdp**, while the rescue implementation at the time assumed xrdp was present
// throughout. Real-machine output for the three commands is in each test comment.
// ============================================================================

// stubExec replaces execOut with a fake that records calls; the out/err returned to
// the caller is decided by fn. t.Cleanup restores automatically, avoiding pollution of
// other tests.
func stubExec(t *testing.T, fn func(name string, args ...string) (string, error)) *[]string {
	t.Helper()
	orig := execOut
	var calls []string
	execOut = func(name string, args ...string) (string, error) {
		calls = append(calls, strings.TrimSpace(name+" "+strings.Join(args, " ")))
		return fn(name, args...)
	}
	t.Cleanup(func() { execOut = orig })
	return &calls
}

// stubPaths points the three read/written file paths at a temp dir. Production values
// are literals; here they become t.TempDir() so tests never touch /etc/xrdp or
// /etc/yum.repos.d.
func stubPaths(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	origStartwm, origSesman, origCopr := startwmPath, sesmanIniPath, coprRepoPath
	startwmPath = filepath.Join(dir, "startwm.sh")
	sesmanIniPath = filepath.Join(dir, "sesman.ini")
	coprRepoPath = filepath.Join(dir, "_daedalus-xrdp.repo")
	t.Cleanup(func() {
		startwmPath, sesmanIniPath, coprRepoPath = origStartwm, origSesman, origCopr
	})
	return dir
}

// TestMapXrdpUnitState: state mapping table-driven.
//
// The regression point is the not-found row: on a real machine `systemctl show xrdp`
// when the unit is missing **still exits 0** and prints LoadState=not-found /
// ActiveState=inactive / SubState=dead. Original code mapped not-found to "disabled",
// so `rescue status` reported `xrdp: disabled`, steering troubleshooting toward
// "go enable it" -- when it was actually not installed.
func TestMapXrdpUnitState(t *testing.T) {
	cases := []struct {
		name           string
		load, sub, act string
		want           string
		wantOK         bool
	}{
		{"unit 不存在(headless 默认)", "not-found", "dead", "inactive", "not-installed", true},
		{"被 mask(装过但禁)", "masked", "dead", "inactive", "masked", true},
		{"已 enable 且在跑", "loaded", "running", "active", "running", true},
		{"已 enable 未跑", "loaded", "dead", "active", "enabled", true},
		{"其它 load 值原样透传", "loaded", "dead", "failed", "loaded", true},
		{"全空 → unknown", "", "", "", "unknown", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := mapXrdpUnitState(tc.load, tc.sub, tc.act)
			if got != tc.want || ok != tc.wantOK {
				t.Errorf("mapXrdpUnitState(%q,%q,%q) = (%q,%v), want (%q,%v)",
					tc.load, tc.sub, tc.act, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

// TestUnitMissing: systemctl "unit does not exist" wording detection. Recognizes only
// three high-frequency phrases and returns false when unsure (prefer over-reporting an
// error over swallowing a real one).
func TestUnitMissing(t *testing.T) {
	cases := []struct {
		out  string
		want bool
	}{
		{"Failed to disable unit: Unit xrdp.service does not exist", true},
		{"Unit xrdp.service could not be found.", true},
		{"xrdp.service not loaded.", true},
		{"Failed to start xrdp.service: Unit xrdp.service is masked.", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := unitMissing(tc.out); got != tc.want {
			t.Errorf("unitMissing(%q) = %v, want %v", tc.out, got, tc.want)
		}
	}
}

// TestRescue_DisableVnc_IdempotentWhenNotInstalled: regression -- on a real machine
// that never enabled VNC, `daedalus-host rescue disable-vnc` produced:
//
//	Failed to disable unit: Unit xrdp.service does not exist
//	rescue: systemctl disable --now failed: exit status 1
//	EXIT=1
//
// But "never enabled" is exactly the state disable wants, so non-zero exit is
// self-contradictory (and misleads automation scripts). Pin: missing unit -> still
// exitOK, with an explanation on stderr.
func TestRescue_DisableVnc_IdempotentWhenNotInstalled(t *testing.T) {
	stubPaths(t)
	stubExec(t, func(name string, args ...string) (string, error) {
		if name == "systemctl" && len(args) > 0 && args[0] == "disable" {
			return "Failed to disable unit: Unit xrdp.service does not exist",
				errors.New("exit status 1")
		}
		return "", nil // allow mask / firewall unconditionally
	})

	var stdout, stderr bytes.Buffer
	if code := rescueDisableVnc(&stdout, &stderr, rescueState{XrdpUnitState: "not-installed"}); code != 0 {
		t.Fatalf("disable-vnc on a machine where VNC was never enabled: exit %d, want 0; stderr=%s",
			code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "本就未启用") {
		t.Errorf("stderr 应说明为何跳过 disable, got %s", stderr.String())
	}
	if !strings.Contains(stdout.String(), "xrdp: masked") {
		t.Errorf("stdout 应报最终状态 masked, got %s", stdout.String())
	}
}

// TestRescue_DisableVnc_RealFailureStillFails: idempotence must not swallow real
// errors -- when the message is masked rather than does not exist, it must still exit
// non-zero as before.
func TestRescue_DisableVnc_RealFailureStillFails(t *testing.T) {
	stubPaths(t)
	stubExec(t, func(name string, args ...string) (string, error) {
		if name == "systemctl" && len(args) > 0 && args[0] == "disable" {
			return "Failed to start xrdp.service: Job failed.", errors.New("exit status 1")
		}
		return "", nil
	})

	var stdout, stderr bytes.Buffer
	if code := rescueDisableVnc(&stdout, &stderr, rescueState{XrdpUnitState: "running"}); code == 0 {
		t.Fatalf("disable-vnc 真失败时应非零退出,got 0; stdout=%s", stdout.String())
	}
}

// TestRescue_EnableVnc_InstallsXrdpWhenNotInstalled: regression -- on a real machine
// running `daedalus-host rescue enable-vnc` on the headless image produced:
//
//	rescue: failed to write startwm.sh: open /etc/xrdp/startwm.sh: no such file or directory
//	EXIT=1
//
// Root cause: the /etc/xrdp directory is created by the xrdp package, and the
// headless image does not install xrdp. Pin: when state is not-installed, dnf package
// install must run **before** writing startwm.sh, following the existing EPEL -> COPR
// order; final exitOK and startwm.sh really lands on disk.
func TestRescue_EnableVnc_InstallsXrdpWhenNotInstalled(t *testing.T) {
	dir := stubPaths(t)
	// Normal for EL10: EPEL cannot install xrdp -> code must write the COPR repo and retry, succeeding the second time.
	var xrdpInstalls int
	calls := stubExec(t, func(name string, args ...string) (string, error) {
		if name == "dnf" && len(args) >= 3 && args[0] == "install" &&
			args[len(args)-1] == "xrdp" && !slices.Contains(args, "epel-release") {
			xrdpInstalls++
			if xrdpInstalls == 1 {
				return "No match for argument: xrdp", errors.New("exit status 1")
			}
			return "", nil // installs after the COPR repo is written
		}
		return "", nil
	})

	// Prepare sesman.ini first so hardenSesmanDepth has work to do
	sesman := "[Globals]\nini_version=1\n\n[Xvnc]\nparam=Xvnc\nport=5900\n"
	if err := os.WriteFile(sesmanIniPath, []byte(sesman), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := rescueEnableVnc(&stdout, &stderr, rescueState{XrdpUnitState: "not-installed"})
	if code != 0 {
		t.Fatalf("enable-vnc 应成功,exit %d; stderr=%s", code, stderr.String())
	}

	// startwm.sh lands (content is the xterm stub)
	got, err := os.ReadFile(filepath.Join(dir, "startwm.sh"))
	if err != nil {
		t.Fatalf("startwm.sh 未落盘: %v", err)
	}
	if !strings.Contains(string(got), "exec xterm") {
		t.Errorf("startwm.sh 应写 xterm 兜底 stub,got %q", string(got))
	}

	// COPR repo file is written and $releasever stays literal for dnf to expand
	repo, err := os.ReadFile(coprRepoPath)
	if err != nil {
		t.Fatalf("COPR repo 文件未写出: %v", err)
	}
	if !strings.Contains(string(repo), "rhel+epel-$releasever-x86_64") {
		t.Errorf("COPR baseurl 必须保留字面量 $releasever 交 dnf 展开,got %q", string(repo))
	}

	// Order: the first dnf install must precede the startwm write, and the startwm write precedes unmask
	assertOrder(t, *calls,
		"dnf install -y epel-release",
		"systemctl unmask xrdp xrdp-sesman",
	)
}

// TestRescue_EnableVnc_SkipsInstallWhenPresent: when xrdp is already installed
// (non-headless or rescued once before), dnf must not be touched -- avoid needless network access.
func TestRescue_EnableVnc_SkipsInstallWhenPresent(t *testing.T) {
	stubPaths(t)
	// The binary must also be planted: the criterion is file existence, not unit state
	// (the converse of TestRescue_EnableVnc_InstallsWhenMaskedButAbsent).
	stubXrdpBinary(t, true)
	calls := stubExec(t, func(name string, args ...string) (string, error) { return "", nil })

	var stdout, stderr bytes.Buffer
	if code := rescueEnableVnc(&stdout, &stderr, rescueState{XrdpUnitState: "masked"}); code != 0 {
		t.Fatalf("enable-vnc 应成功,exit %d; stderr=%s", code, stderr.String())
	}
	for _, c := range *calls {
		if strings.HasPrefix(c, "dnf ") {
			t.Errorf("xrdp 已装时不应跑 dnf,却跑了: %q", c)
		}
	}
}

// TestRescue_EnableVnc_InstallFailureFallsBackToConsoleHint: when install fails (typical
// scenario: the machine is bricked because it has no network), it must exit non-zero
// and point at the two xrdp-independent fallback paths, serial console / sshd, instead
// of leaving an unintelligible message.
func TestRescue_EnableVnc_InstallFailureFallsBackToConsoleHint(t *testing.T) {
	stubPaths(t)
	stubExec(t, func(name string, args ...string) (string, error) {
		if name == "dnf" {
			return "Could not resolve host: download.fedorainfracloud.org",
				errors.New("exit status 1")
		}
		return "", nil
	})

	var stdout, stderr bytes.Buffer
	code := rescueEnableVnc(&stdout, &stderr, rescueState{XrdpUnitState: "not-installed"})
	if code == 0 {
		t.Fatalf("dnf 全失败时 enable-vnc 应非零退出,got 0")
	}
	if !strings.Contains(stderr.String(), "串口") || !strings.Contains(stderr.String(), "sshd") {
		t.Errorf("装包失败应提示串口/sshd 备选路径,stderr=%s", stderr.String())
	}
}

// TestRescueStatus_HintsWhenNotInstalled: status adds a hint line when reporting
// not-installed. The first two lines keep their fixed structure (existing contract);
// the third line is purely additive.
func TestRescueStatus_HintsWhenNotInstalled(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := rescueStatus(&stdout, &stderr, rescueState{XrdpUnitState: "not-installed"}); code != 0 {
		t.Fatalf("status 应 exit 0,got %d", code)
	}
	lines := strings.Split(strings.TrimRight(stdout.String(), "\n"), "\n")
	if len(lines) < 2 {
		t.Fatalf("status 至少两行,got %d: %q", len(lines), stdout.String())
	}
	if lines[0] != "xrdp: not-installed" {
		t.Errorf("首行 = %q, want %q", lines[0], "xrdp: not-installed")
	}
	if lines[1] != "3389/tcp: closed" {
		t.Errorf("第二行 = %q, want %q", lines[1], "3389/tcp: closed")
	}
	if !strings.Contains(stdout.String(), "enable-vnc") {
		t.Errorf("not-installed 时应提示 enable-vnc,got %q", stdout.String())
	}
}

// TestHardenSesmanDepth: inserts depth=24 after the [Xvnc] section (TigerVNC 1.15
// does not support 32bpp; without this VNC is black), and stays idempotent when it
// already exists.
func TestHardenSesmanDepth(t *testing.T) {
	cases := []struct {
		name     string
		in       string
		wantHas  bool
		wantOnce int
	}{
		{"缺 depth 时插入", "[Globals]\nini_version=1\n\n[Xvnc]\nparam=Xvnc\nport=5900\n", true, 1},
		{"已有 depth 时不动", "[Xvnc]\nparam=Xvnc\nparam=-depth\nparam=24\n", true, 1},
		{"无 [Xvnc] 段时报错不改", "[Globals]\nini_version=1\n", false, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := stubPaths(t)
			if err := os.WriteFile(sesmanIniPath, []byte(tc.in), 0o644); err != nil {
				t.Fatal(err)
			}
			err := hardenSesmanDepth(nil)
			if tc.wantHas && err != nil {
				t.Fatalf("应成功,got %v", err)
			}
			if !tc.wantHas && err == nil {
				t.Fatalf("应报错,got nil")
			}
			out, _ := os.ReadFile(filepath.Join(dir, "sesman.ini"))
			n := strings.Count(string(out), "param=-depth")
			if n != tc.wantOnce {
				t.Errorf("param=-depth 出现 %d 次, want %d; 内容=%q", n, tc.wantOnce, string(out))
			}
			if tc.wantOnce == 1 && !strings.Contains(string(out), "param=24") {
				t.Errorf("应同时写入 param=24,内容=%q", string(out))
			}
		})
	}
}

// assertOrder: asserts needles appear in calls in the given order (not necessarily adjacent).
func assertOrder(t *testing.T, calls []string, needles ...string) {
	t.Helper()
	pos := -1
	for _, n := range needles {
		found := -1
		for i, c := range calls {
			if strings.HasPrefix(c, n) && i > pos {
				found = i
				break
			}
		}
		if found < 0 {
			t.Fatalf("调用序列里找不到 %q;实际序列=%v", n, calls)
		}
		pos = found
	}
}

// TestRescue_EnableVnc_InstallsWhenMaskedButAbsent: second real-machine regression.
//
// Scenario: run disable-vnc first (it runs `systemctl mask xrdp`, even if the package
// is not installed at all -- mask semantics is "always block regardless of unit
// existence"), then run enable-vnc.
//
// Trap hit before: the first fix used state.XrdpUnitState == "not-installed" to decide
// whether to install. But after disable-vnc, `systemctl show xrdp` reports **masked**,
// not not-found, so enable-vnc thought "already installed, skip install" and the next
// write to /etc/xrdp/startwm.sh still hit ENOENT. Real-machine output:
//
//	rescue: WARN sesman.ini depth not adjusted: open /etc/xrdp/sesman.ini: no such file or directory
//	rescue: failed to write startwm.sh: open /etc/xrdp/startwm.sh: no such file or directory
//	EXIT=1
//
// Pin: whether installed is judged only by files the package drops; unit state never counts.
func TestRescue_EnableVnc_InstallsWhenMaskedButAbsent(t *testing.T) {
	stubPaths(t)
	stubXrdpBinary(t, false) // package absent even though unit state is masked

	var xrdpInstalls int
	stubExec(t, func(name string, args ...string) (string, error) {
		if name == "dnf" && len(args) >= 3 && args[0] == "install" &&
			args[len(args)-1] == "xrdp" && !slices.Contains(args, "epel-release") {
			xrdpInstalls++
			if xrdpInstalls == 1 {
				return "No match for argument: xrdp", errors.New("exit status 1")
			}
			return "", nil
		}
		return "", nil
	})

	var stdout, stderr bytes.Buffer
	code := rescueEnableVnc(&stdout, &stderr, rescueState{XrdpUnitState: "masked"})
	if code != 0 {
		t.Fatalf("unit 报 masked 但包不存在时也应装包并成功,exit %d; stderr=%s", code, stderr.String())
	}
	if xrdpInstalls < 1 {
		t.Errorf("应至少尝试一次 dnf install xrdp,实际 %d 次", xrdpInstalls)
	}
	if _, err := os.Stat(startwmPath); err != nil {
		t.Errorf("startwm.sh 应落盘: %v", err)
	}
}

// TestRescue_EnableVnc_SkipsInstallWhenBinaryPresent: if the binary is present, dnf
// must not run. Paired with the test above, this pins the install criterion to file existence.
func TestRescue_EnableVnc_SkipsInstallWhenBinaryPresent(t *testing.T) {
	stubPaths(t)
	stubXrdpBinary(t, true)
	calls := stubExec(t, func(name string, args ...string) (string, error) { return "", nil })

	var stdout, stderr bytes.Buffer
	if code := rescueEnableVnc(&stdout, &stderr, rescueState{XrdpUnitState: "not-installed"}); code != 0 {
		t.Fatalf("exit %d; stderr=%s", code, stderr.String())
	}
	for _, c := range *calls {
		if strings.HasPrefix(c, "dnf install") && slices.Contains(strings.Fields(c), "xrdp") {
			t.Errorf("二进制已存在时不应装包,却跑了: %q", c)
		}
	}
}

// stubXrdpBinary: points xrdpBinPath at a file under temp, creating it based on present.
func stubXrdpBinary(t *testing.T, present bool) {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "xrdp")
	if present {
		if err := os.WriteFile(p, []byte("#!/bin/false\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	orig := xrdpBinPath
	xrdpBinPath = p
	t.Cleanup(func() { xrdpBinPath = orig })
}
