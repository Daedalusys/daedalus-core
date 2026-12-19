package main

// cmdRescue implements the "one-click rescue" subcommand for the daedalus-atomic
// headless image (enable-vnc | disable-vnc | status).
//
// Boundary: runs only inside the headless variant (VARIANT=headless marker present).
// Missing marker -> non-zero exit + stderr error; prevents accidentally unmasking
// xrdp and exposing 3389 to production networks on a regular AlmaLinux host.
//
// startwm.sh fallback: T1 writes /etc/xrdp/startwm.sh as
// `exec dbus-launch --exit-with-session startplasma-x11`, but the headless image per
// spec §4.5 does not install plasma. enable-vnc must first overwrite startwm.sh with a
// minimal usable WM (xterm -- always installed in the xorg-x11-xinit / xrdp package
// group, no new dependency), otherwise sesman launches Xorg -> startwm.sh runs
// startplasma-x11: command not found -> X session failed -> 3389 stays open but VNC is
// unusable, breaking rescue. disable-vnc chooses to keep the xterm fallback stub: it is
// harmless and prevents a later KDE-style startwm.sh from returning and causing the
// same failure.
//
// xrdp is installed on demand (real-machine fix, measured 2026-10-22): the headless
// image **does not install xrdp at all** (files/scripts/77-xrdp.sh exits 0 on its
// first line when VARIANT=headless), and the original implementation directly ran
// `unmask xrdp` + wrote /etc/xrdp/startwm.sh -- on a real machine this inevitably
// failed with `open /etc/xrdp/startwm.sh: no such file or directory` and exited 1,
// breaking the rescue path. Now enable-vnc first calls ensureXrdpInstalled() to install
// on demand (EPEL -> COPR mlampe/xrdp, same repo sources and fallback order as
// 77-xrdp.sh), then runs the original unmask/enable flow.

import (
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"time"
)

// rescueState is the output contract of the status subcommand + the return type of
// detectRescueState; field names are fixed (tests assert literally).
type rescueState struct {
	// XrdpUnitState takes: "masked" | "disabled" | "enabled" | "running" |
	// "not-installed" | "unknown".
	//
	// "not-installed" was added by the 2026-10-22 real-machine fix: the headless image
	// ships without xrdp, and `systemctl show xrdp` still returns LoadState=not-found (the
	// command itself succeeds). Original code mapped that to "disabled" -- troubleshooting
	// misjudged "installed but not enabled" when it was actually not installed.
	XrdpUnitState string
	Port3389Open  bool // whether 3389/tcp is listening (local 127.0.0.1)
	IsHeadless    bool // /etc/os-release contains VARIANT=headless
}

// The four path variables in this file (startwmPath / sesmanIniPath /
// coprRepoPath / xrdpBinPath) are vars rather than consts only so tests can point
// them at t.TempDir(). Production values are literal constants and accept no external
// input, so there is no path traversal surface; if paths ever need injection from
// config or args, they must pass whitelist validation first.
const osReleasePath = "/etc/os-release"

// startwmPath is the default xrdp startwm.sh path. enable-vnc must overwrite it.
var startwmPath = "/etc/xrdp/startwm.sh"

// startwmStub is the minimal usable xterm-only startwm.sh template; enable-vnc
// writes it to startwmPath.
const startwmStub = `#!/bin/sh
[ -r /etc/profile.d/lang.sh ] && . /etc/profile.d/lang.sh
exec xterm
`

// detectRescueState centralizes state probing for cmdRescue and tests.
//   - IsHeadless: scan /etc/os-release for VARIANT=headless;
//   - XrdpUnitState: parse `systemctl show xrdp -p LoadState,SubState,ActiveState`;
//     fallback "unknown" on failure so the field stays non-empty;
//   - Port3389Open: TCP dial to 127.0.0.1:3389 (local view, firewalld not involved).
func detectRescueState() rescueState {
	st := rescueState{XrdpUnitState: "unknown"}
	st.IsHeadless = isHeadlessVariant(osReleasePath)
	if u, ok := probeXrdpUnitState(); ok {
		st.XrdpUnitState = u
	}
	st.Port3389Open = probePort3389()
	return st
}

// isHeadlessVariant reads /etc/os-release and searches line by line for
// `VARIANT=headless`. Missing file or key -> false; exact hit -> true.
func isHeadlessVariant(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "VARIANT=headless" {
			return true
		}
	}
	return false
}

// mapXrdpUnitState: (LoadState, SubState, ActiveState) triple -> single state string.
// Extracted as a pure function so table-driven tests run directly on CI without systemd --
// on a real machine these three come from probeXrdpUnitState parsing `systemctl show`.
func mapXrdpUnitState(load, sub, act string) (string, bool) {
	switch {
	case load == "not-found":
		return "not-installed", true
	case load == "masked":
		return "masked", true
	case act == "active" && sub == "running":
		return "running", true
	case act == "active":
		return "enabled", true
	default:
		if load != "" {
			return load, true
		}
		return "unknown", false
	}
}

// probeXrdpUnitState: combines
// `systemctl show xrdp -p LoadState -p SubState -p ActiveState` into one final state string.
//
// Important fact (real-machine calibration 2026-10-22): when the unit file is missing,
// `systemctl show` **still exits 0** and prints LoadState=not-found / ActiveState=inactive /
// SubState=dead. So "xrdp not installed" never reaches the err != nil branch and must be
// mapped separately in mapXrdpUnitState; original code treated it as "disabled" and
// contradicted the old comment at the top of this function ("unit missing -> unknown"),
// misleading troubleshooting on real machines (making people think it was installed but
// not enabled). True unknown is reserved for missing systemctl / show failure.
func probeXrdpUnitState() (string, bool) {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return "unknown", false
	}
	out, err := exec.Command("systemctl", "show", "xrdp",
		"-p", "LoadState", "-p", "SubState", "-p", "ActiveState").CombinedOutput()
	if err != nil {
		return "unknown", false
	}
	fields := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if eq := strings.IndexByte(line, '='); eq > 0 {
			fields[line[:eq]] = line[eq+1:]
		}
	}
	return mapXrdpUnitState(fields["LoadState"], fields["SubState"], fields["ActiveState"])
}

// probePort3389: TCP dial to 127.0.0.1:3389 with a 300ms timeout; listening means open=true.
func probePort3389() bool {
	c, err := net.DialTimeout("tcp", "127.0.0.1:3389", 300*time.Millisecond)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// cmdRescue dispatches to enable-vnc / disable-vnc / status.
// The IsHeadless gate runs before dispatch: non-headless exits non-zero with a stderr
// error (same source for tests and prod).
func cmdRescue(stdout, stderr io.Writer, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: daedalus-host rescue {enable-vnc|disable-vnc|status}")
		return exitUsage
	}
	state := detectRescueState()
	if !state.IsHeadless {
		fmt.Fprintln(stderr, "rescue: only on daedalus-atomic headless variant")
		return exitRuntime
	}
	switch args[0] {
	case "enable-vnc":
		return rescueEnableVnc(stdout, stderr, state)
	case "disable-vnc":
		return rescueDisableVnc(stdout, stderr, state)
	case "status":
		return rescueStatus(stdout, stderr, state)
	default:
		fmt.Fprintln(stderr, "rescue: unknown subcommand:", args[0])
		return exitUsage
	}
}

// rescueEnableVnc: install xrdp on demand -> write startwm.sh fallback stub -> unmask
// -> running, write firewall rule, report final state. Any step failure reports the reason
// on stderr and returns exitRuntime; all succeed -> exitOK.
//
// Order matters: package install must come before writing startwm.sh / unmask -- the
// /etc/xrdp directory is created by the xrdp package, so writing the file without the
// package inevitably hits ENOENT (the original real-machine failure).
func rescueEnableVnc(stdout, stderr io.Writer, state rescueState) int {
	// Deliberately **not** using state.XrdpUnitState to decide whether to install
	// (burned on a real machine): after disable-vnc runs mask once, `systemctl show xrdp`
	// reports masked -- even if the package is not installed at all (mask semantics is
	// "always block regardless of whether the unit exists"). Using unit state as an install
	// flag yields "already installed, skip install" -> the next write to
	// /etc/xrdp/startwm.sh still hits ENOENT. Installation is judged only by files the
	// package drops, see xrdpInstalled.
	if !xrdpInstalled() {
		fmt.Fprintln(stderr, "rescue: xrdp 未安装(headless 镜像不含 RDP 包),正在按需安装 …")
		if err := ensureXrdpInstalled(stderr); err != nil {
			fmt.Fprintln(stderr, "rescue: xrdp 安装失败:", err)
			fmt.Fprintln(stderr, "rescue: 备选路径 = 串口控制台 / sshd(两者不依赖 xrdp)")
			return exitRuntime
		}
	}
	if err := hardenSesmanDepth(stderr); err != nil {
		// Non-fatal: a freshly installed xrdp package's sesman.ini already carries depth by default; failure to adjust it must not block rescue.
		fmt.Fprintln(stderr, "rescue: WARN sesman.ini depth 未调整:", err)
	}
	if err := writeStartwmStub(startwmPath); err != nil {
		fmt.Fprintln(stderr, "rescue: 写 startwm.sh 失败:", err)
		return exitRuntime
	}
	if err := runSystemctl(stderr, "unmask", "xrdp", "xrdp-sesman"); err != nil {
		fmt.Fprintln(stderr, "rescue: systemctl unmask 失败:", err)
		return exitRuntime
	}
	if err := runSystemctl(stderr, "enable", "--now", "xrdp", "xrdp-sesman"); err != nil {
		fmt.Fprintln(stderr, "rescue: systemctl enable --now 失败:", err)
		return exitRuntime
	}
	if err := openFirewallPort(stderr, "3389/tcp"); err != nil {
		// Firewall failure is non-fatal (dev / off-line images may lack firewalld): warn on
		// stderr without blocking the rescue flow, so already-started xrdp is not rolled back.
		fmt.Fprintln(stderr, "rescue: WARN firewall 端口未开:", err)
	}
	fmt.Fprintln(stdout, "xrdp: enabled")
	fmt.Fprintln(stdout, "3389/tcp: open (firewall 已尝试)")
	return exitOK
}

// rescueDisableVnc: stop + re-mask xrdp and remove the firewall port. startwm.sh keeps
// the xterm stub (harmless and prevents a KDE-style startwm.sh from returning and
// causing the same failure).
//
// Idempotent (real-machine fix 2026-10-22): when VNC was never enabled on this
// machine, `systemctl disable --now xrdp` errors with `Failed to disable unit: Unit
// xrdp.service does not exist` and exits 1 -- yet "never enabled" is exactly the state
// disable-vnc wants, so the error is self-contradictory. Degrade it to a notice in that case.
func rescueDisableVnc(stdout, stderr io.Writer, _ rescueState) int {
	out, err := execOut("systemctl", "disable", "--now", "xrdp", "xrdp-sesman")
	if err != nil {
		if unitMissing(out) {
			fmt.Fprintln(stderr, "rescue: xrdp 本就未启用,跳过 disable")
		} else {
			fmt.Fprintf(stderr, "rescue: systemctl disable --now 失败: %v\n%s\n", err, out)
			return exitRuntime
		}
	}
	if err := runSystemctl(stderr, "mask", "xrdp", "xrdp-sesman"); err != nil {
		fmt.Fprintln(stderr, "rescue: systemctl mask 失败:", err)
		return exitRuntime
	}
	if err := closeFirewallPort(stderr, "3389/tcp"); err != nil {
		fmt.Fprintln(stderr, "rescue: WARN firewall 端口未撤:", err)
	}
	fmt.Fprintln(stdout, "xrdp: masked")
	fmt.Fprintln(stdout, "3389/tcp: closed (firewall 已尝试)")
	return exitOK
}

// rescueStatus prints xrdp unit state + 3389 port status. The first two lines have a
// fixed structure: first "xrdp: <state>", second "3389/tcp: open|closed".
// When not-installed, add a hint line -- the one most needed for troubleshooting
// (original implementation misreported disabled, steering people toward "go enable it").
func rescueStatus(stdout, _ io.Writer, state rescueState) int {
	port := "closed"
	if state.Port3389Open {
		port = "open"
	}
	fmt.Fprintf(stdout, "xrdp: %s\n", state.XrdpUnitState)
	fmt.Fprintf(stdout, "3389/tcp: %s\n", port)
	if state.XrdpUnitState == "not-installed" {
		fmt.Fprintln(stdout, "hint: headless 镜像不含 xrdp;需要 VNC 救砖跑 `daedalus-host rescue enable-vnc`(会按需装包)")
	}
	return exitOK
}

// writeStartwmStub writes startwm.sh with the stub and chmods it to 0755. Failure is
// reported on stderr and the caller decides whether to roll back rescue.
func writeStartwmStub(path string) error {
	if err := os.WriteFile(path, []byte(startwmStub), 0o755); err != nil {
		return err
	}
	return os.Chmod(path, 0o755)
}

// --- On-demand xrdp install (added by 2026-10-22 real-machine fix) -------------
//
// Repo source and fallback order match files/scripts/77-xrdp.sh (the only verified
// build-time xrdp install path): EPEL -> COPR mlampe/xrdp -> error on failure.
// **No third source is introduced**, avoiding three sets of repo configs for ops to remember.

// coprRepoPath is the COPR repo file written by rescue. Same name/path style as
// _copr_mlampe-xrdp.repo in 77-xrdp.sh (underscore prefix marks a local addition).
var coprRepoPath = "/etc/yum.repos.d/_daedalus-xrdp.repo"

// coprRepoBody must keep $releasever **verbatim** -- dnf expands it. Earlier
// 77-xrdp.sh used a quoted heredoc ('REPO') to avoid shell expansion, and the Go side
// likewise must not build this with fmt.Sprintf. The chroot name is rhel+epel-10-x86_64
// (not epel-10-x86_64): the actual naming of that COPR project.
const coprRepoBody = `[mlampe-xrdp]
name=Copr repo for xrdp owned by mlampe
baseurl=https://download.copr.fedorainfracloud.org/results/mlampe/xrdp/rhel+epel-$releasever-x86_64/
type=rpm-md
skip_if_unavailable=True
gpgcheck=1
gpgkey=https://download.copr.fedorainfracloud.org/results/mlampe/xrdp/pubkey.gpg
repo_gpgcheck=0
enabled=1
enabled_metadata=1
`

// ensureXrdpInstalled: the headless image does not ship xrdp; enable-vnc installs it first.
//
// Three steps: (1) enable EPEL (failure non-fatal, EPEL10 not carrying xrdp is normal)
// -> try installing xrdp; (2) if that misses, write the COPR repo file by hand ->
// makecache -> try again; (3) still missing -> error. xrdp-selinux is only attempted after
// xrdp itself installs (failure does not block).
//
// The cost must be explicit: package install needs network. If the machine is bricked
// **because of no network**, VNC rescue fails too; then only serial console and sshd
// remain -- which is why callers must hint at that on failure.
func ensureXrdpInstalled(stderr io.Writer) error {
	// Step 1: EPEL
	if _, err := execOut("dnf", "install", "-y", "epel-release"); err != nil {
		fmt.Fprintln(stderr, "rescue: EPEL 启用失败(EL10 未收录 xrdp,属预期),继续走 COPR")
	}
	if _, err := execOut("dnf", "makecache"); err != nil {
		fmt.Fprintln(stderr, "rescue: dnf makecache 失败,继续")
	}
	if _, err := execOut("dnf", "install", "-y", "xrdp"); err == nil {
		fmt.Fprintln(stderr, "rescue: xrdp 已从 EPEL 装上")
		installXrdpSelinux(stderr)
		return nil
	}
	fmt.Fprintln(stderr, "rescue: EPEL 无 xrdp,改走 COPR mlampe/xrdp")
	// Step 2: COPR
	if err := os.WriteFile(coprRepoPath, []byte(coprRepoBody), 0o644); err != nil {
		return fmt.Errorf("写 COPR repo 文件 %s 失败: %w", coprRepoPath, err)
	}
	if _, err := execOut("dnf", "makecache"); err != nil {
		return fmt.Errorf("dnf makecache 失败(COPR repo 刚写入,可能被拒): %w", err)
	}
	if _, err := execOut("dnf", "install", "-y", "xrdp"); err != nil {
		return fmt.Errorf("EPEL 与 COPR 均未提供 xrdp: %w", err)
	}
	fmt.Fprintln(stderr, "rescue: xrdp 已从 COPR 装上")
	installXrdpSelinux(stderr)
	return nil
}

// installXrdpSelinux: optional SELinux policy package; failure does not block
// (environments without SELinux do not need it anyway).
func installXrdpSelinux(stderr io.Writer) {
	if _, err := execOut("dnf", "install", "-y", "xrdp-selinux"); err != nil {
		fmt.Fprintln(stderr, "rescue: WARN xrdp-selinux 未装(非致命)")
	}
}

// sesmanIniPath is the xrdp session manager config.
var sesmanIniPath = "/etc/xrdp/sesman.ini"

// hardenSesmanDepth: append `param=-depth` / `param=24` after the [Xvnc] section.
//
// Why: TigerVNC 1.15's Xvnc does not support depth 32, while RDP clients default to
// 32bpp, which gets spliced into the Xvnc command line -> Xvnc exits at startup -> waitforx
// timeout -> "X server failed to start" -> VNC black / disconnects instantly. 77-xrdp.sh
// already hit this at build time and hardcoded it; the on-demand install path must apply
// the same handling, otherwise rescue's VNC is black.
//
// Idempotent: if the [Xvnc] section already has -depth, return unchanged.
func hardenSesmanDepth(_ io.Writer) error {
	raw, err := os.ReadFile(sesmanIniPath)
	if err != nil {
		return err
	}
	lines := strings.Split(string(raw), "\n")
	out := make([]string, 0, len(lines)+2)
	patched := false
	inXvnc := false
	for _, ln := range lines {
		out = append(out, ln)
		trimmed := strings.TrimSpace(ln)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			inXvnc = strings.EqualFold(trimmed, "[Xvnc]")
			continue
		}
		if inXvnc && strings.Contains(ln, "-depth") {
			patched = true // section already has -depth; do not insert again
		}
		if inXvnc && !patched && strings.TrimSpace(ln) == "" {
			// Insert before the first blank line after [Xvnc] (i.e. right after the header line)
			out = append(out[:len(out)-1], "param=-depth", "param=24", ln)
			patched = true
		}
	}
	if !patched {
		return fmt.Errorf("sesman.ini 未找到 [Xvnc] 段或段内已有 -depth,未改动")
	}
	return os.WriteFile(sesmanIniPath, []byte(strings.Join(out, "\n")), 0o644)
}

// xrdpBinPath is the main binary installed by the xrdp package. Whether installed is
// judged only by its presence -- not systemctl's LoadState (reason in rescueEnableVnc's
// opening comment).
var xrdpBinPath = "/usr/sbin/xrdp"

// xrdpInstalled reports whether the xrdp package is really installed. Pure stat, no spawn, testable.
func xrdpInstalled() bool {
	_, err := os.Stat(xrdpBinPath)
	return err == nil
}

// unitMissing: match systemctl's "unit does not exist" wording. systemctl wording has
// changed across versions; recognize only three high-frequency forms, preferring a missed
// match (take the error branch) over a false match (swallowing real errors).
func unitMissing(out string) bool {
	for _, s := range []string{
		"does not exist",
		"could not be found",
		"not loaded",
	} {
		if strings.Contains(out, s) {
			return true
		}
	}
	return false
}

// execOut is the sole exit for all external commands (dnf / systemctl) in this file.
// Returns combined stdout+stderr -- callers rely on it to judge error semantics (e.g.
// systemctl unit missing).
//
// Call-site contract (security boundary): `name` is a literal at **all** call sites
// ("dnf" / "systemctl" / "firewall-cmd"), and args are all constants too. This file
// accepts no strings from flags / env / network, so exec.Command has no injection
// surface. If a future call site introduces variable concatenation, first converge name
// back to whitelist constants -- this is the file's sole exec exit, auditing here suffices.
//
// Tests replace this package-level variable to drive the full enable/disable flow on CI
// **without systemctl / dnf installed**, no real machine needed.
var execOut = func(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	return string(out), err
}

// runSystemctl execs one systemctl command and returns combined stderr on failure; the
// caller maps failure to exitRuntime.
func runSystemctl(stderr io.Writer, args ...string) error {
	out, err := execOut("systemctl", args...)
	if err != nil {
		fmt.Fprintf(stderr, "systemctl %s: %v\n%s\n", strings.Join(args, " "), err, out)
		return err
	}
	return nil
}

// openFirewallPort: try firewall-cmd online + firewall-offline-cmd (the latter for
// initramfs / chroot). Both unavailable -> return sentinel error for the caller to WARN
// and skip.
func openFirewallPort(stderr io.Writer, spec string) error {
	if err := tryFirewallCmd(stderr, "--add-port="+spec); err == nil {
		return nil
	}
	if err := tryFirewallCmd(stderr, "--add-port="+spec, "--runtime-to-permanent"); err == nil {
		return nil
	}
	if _, err := execOut("firewall-offline-cmd", "--add-port="+spec); err == nil {
		return nil
	}
	return fmt.Errorf("firewall-cmd / firewall-offline-cmd 不可用或失败")
}

// closeFirewallPort: symmetrical port removal.
func closeFirewallPort(stderr io.Writer, spec string) error {
	if err := tryFirewallCmd(stderr, "--remove-port="+spec); err == nil {
		return nil
	}
	if err := tryFirewallCmd(stderr, "--remove-port="+spec, "--runtime-to-permanent"); err == nil {
		return nil
	}
	if _, err := execOut("firewall-offline-cmd", "--remove-port="+spec); err == nil {
		return nil
	}
	return fmt.Errorf("firewall-cmd / firewall-offline-cmd 不可用或失败")
}

// tryFirewallCmd: exec one firewall-cmd command. Failure only WARNs on stderr (to avoid
// noisy enable/disable when firewall is absent). Missing command -> return sentinel error.
func tryFirewallCmd(stderr io.Writer, args ...string) error {
	// Goes through the single execOut exit: when the command is missing, exec.Command itself
	// reports exec.ErrNotFound, equivalent to the old LookPath precheck but letting tests
	// replace the whole thing (firewall is the only call that would really change system
	// state on a dev machine, so it must not sit outside the mock).
	out, err := execOut("firewall-cmd", args...)
	if err != nil {
		fmt.Fprintf(stderr, "firewall-cmd %s: %v\n%s\n", strings.Join(args, " "), err, out)
		return err
	}
	return nil
}
