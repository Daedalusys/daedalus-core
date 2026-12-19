package main

// cmdBootc implements the bootc deployment management subcommands for daedalus itself:
//
//	daedalus-host bootc status [--json]                      read-only, JSON passthrough
//	daedalus-host bootc switch <imgref> --digest sha256:<hex> [--yes]
//	daedalus-host bootc rollback [--yes]
//
// Write operations have a double gate: --yes is required to act, otherwise only
// `would run: …` is printed and the command ends with a usage error (exit 2);
// switch must also provide `--digest sha256:<64 lowercase hex>`, pinning the image
// to a specific digest -- a tag-only switch means "you inspected A, installed B",
// since tags drift. `--yes` only skips the "print plan" step and never skips
// digest validation or the timeout.
//
// Privileged gating matches rescue: the operation runs directly in the host binary,
// guarded by root + the unit sandbox, not confirm_token (that channel is for AI
// proposals). v1 has no agent channel: no new objectmodel Kind, no SDK change,
// no fleet change.
//
// Timeouts: read-only probes 60s, write operations (may pull images) 900s, always
// via exec.CommandContext.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// bootcStatusTimeout / bootcWriteTimeout are variables only so tests can shorten
// them (timeouts are a real defense, not decoration); production values are fixed
// defaults and accept no external override.
var (
	bootcStatusTimeout = 60 * time.Second
	bootcWriteTimeout  = 900 * time.Second
)

// bootcSubcommands is the subcommand list shared by help text and dispatch (tests pin it against drift).
var bootcSubcommands = []string{"status", "switch", "rollback"}

// digestPattern is the only digest shape switch accepts. Uppercase hex is rejected
// too: bootc is case-sensitive, and relaxing this only defers the problem to runtime.
var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// bootcUsage is the help text for the bootc subfamily (deliberately outside i18n
// locales: host.usage.body belongs to the SDK repo, and this change stays in-repo).
func bootcUsage() string {
	return "usage: daedalus-host bootc {" + strings.Join(bootcSubcommands, "|") + "}\n\n" +
		"  status [--json]                                  只读:打印 bootc status --json 原文\n" +
		"  switch <imgref> --digest sha256:<64 hex> [--yes] 切换部署;**必须**带 --digest\n" +
		"  rollback [--yes]                                 回滚到上一个部署\n\n" +
		"写操作不加 --yes 时只打印 `would run: …` 并以退出码 2 结束,不改系统。\n" +
		"digest 从 `bootc status --json` 或镜像仓库查询;\n" +
		"非 root 时 status 可能报权限错误,用 `sudo daedalus-host bootc status`。\n"
}

// cmdBootc dispatches status / switch / rollback. Signature follows cmdRescue's style.
func cmdBootc(stdout, stderr io.Writer, args []string) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, bootcUsage())
		return exitUsage
	}
	switch args[0] {
	case "-h", "--help", "help":
		fmt.Fprint(stdout, bootcUsage())
		return exitOK
	case "status":
		return bootcStatus(stdout, stderr, args[1:])
	case "switch":
		return bootcSwitch(stdout, stderr, args[1:])
	case "rollback":
		return bootcRollback(stdout, stderr, args[1:])
	default:
		fmt.Fprintf(stderr, "bootc: 未知子命令 %q\n\n", args[0])
		fmt.Fprint(stderr, bootcUsage())
		return exitUsage
	}
}

// bootcAuditTarget puts the subcommand name into the audit args id field (bootc
// has no plugin id; recording which privileged action happened allows later tracing).
func bootcAuditTarget(args []string) string {
	if len(args) == 0 {
		return ""
	}
	return args[0]
}

// bootcStatus is read-only and writes `bootc status --json` stdout verbatim.
// v1 supports json only (output format does not drift with bootc versions); on
// insufficient permission it gives a sudo hint without swallowing stderr or
// silently degrading to an "empty result".
func bootcStatus(stdout, stderr io.Writer, args []string) int {
	for _, a := range args {
		if a != "--json" {
			fmt.Fprintf(stderr, "bootc status: 未知参数 %q(v1 只输出 JSON)\n", a)
			return exitUsage
		}
	}
	out, errOut, err := runBootc(bootcStatusTimeout, "status", "--json")
	io.WriteString(stdout, out)
	io.WriteString(stderr, errOut)
	if err != nil {
		reportBootcFailure(stderr, err, bootcStatusTimeout, "status --json")
		if needsRootHint(errOut) {
			fmt.Fprintln(stderr, "hint: 权限不足,请用 sudo 重跑: sudo daedalus-host bootc status")
		}
		return bootcExitCode(err)
	}
	return exitOK
}

// errBootcTimeout is the timeout sentinel: message and detection share one source, avoiding string matching to detect timeouts.
var errBootcTimeout = errors.New("bootc 调用超时")

// runBootc is the sole execution exit for bootc subcommands: exec.CommandContext
// + timeout. It returns raw stdout/stderr and the subprocess error (timeout, missing
// binary, non-zero exit all count as errors; the caller decides wording and exit
// code). `args` are all constructed in this file, with no external concatenation surface.
func runBootc(timeout time.Duration, args ...string) (stdout, stderr string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var outBuf, errBuf bytes.Buffer
	cmd := exec.CommandContext(ctx, "bootc", args...)
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err = cmd.Run()
	if err != nil && ctx.Err() == context.DeadlineExceeded {
		err = fmt.Errorf("%w(%s): %v", errBootcTimeout, timeout, err)
	}
	return outBuf.String(), errBuf.String(), err
}

// bootcExitCode maps subprocess errors to host exit codes: positive codes from the
// subprocess pass through verbatim (scripts can distinguish usage errors from runtime
// failures); everything else (binary not found / killed by timeout) maps to 1.
func bootcExitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if c := ee.ExitCode(); c > 0 {
			return c
		}
	}
	return exitRuntime
}

// reportBootcFailure prints the failure reason and actionable hints for two frequent causes.
func reportBootcFailure(stderr io.Writer, err error, timeout time.Duration, what string) {
	fmt.Fprintf(stderr, "bootc %s: %v\n", what, err)
	switch {
	case errors.Is(err, exec.ErrNotFound):
		fmt.Fprintln(stderr, "hint: 本机没有 bootc 可执行文件(不是 bootc 部署系统?),该子命令只在 bootc 机器上有意义")
	case errors.Is(err, errBootcTimeout):
		fmt.Fprintf(stderr, "hint: 已按 %s 超时强杀;确认网络与镜像仓库可达后重试\n", timeout)
	}
}

// needsRootHint: give a sudo hint when bootc reports permission-class errors. bootc
// wording changes across versions; match only three high-frequency keywords, preferring
// a missed hint (the user still sees raw stderr) over a false positive.
func needsRootHint(stderrText string) bool {
	low := strings.ToLower(stderrText)
	for _, s := range []string{"root", "permission denied", "not permitted", "operation not permitted"} {
		if strings.Contains(low, s) {
			return true
		}
	}
	return false
}

// extractBootedDeployment takes only stable fields: the id with booted=true in
// deployments, falling back to status.booted.image. Returns empty string when
// unparseable (caller turns that into a manual confirmation prompt); never used for
// business decisions.
func extractBootedDeployment(raw []byte) string {
	var doc struct {
		Deployments []struct {
			ID     string `json:"id"`
			Booted bool   `json:"booted"`
		} `json:"deployments"`
		Status struct {
			Booted struct {
				Image string `json:"image"`
			} `json:"booted"`
		} `json:"status"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return ""
	}
	for _, d := range doc.Deployments {
		if d.Booted && d.ID != "" {
			return d.ID
		}
	}
	return doc.Status.Booted.Image
}

// bootcSwitch implements `switch <imgref> --digest sha256:<hex> [--yes]`.
//
// Gate order is deliberately fixed: parameter/digest validation first, then --yes --
// `--yes` only skips "print plan" and is never allowed to skip validation or timeout too.
func bootcSwitch(stdout, stderr io.Writer, args []string) int {
	var (
		ref    string
		digest string
		yes    bool
	)
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--yes":
			yes = true
		case a == "--digest":
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "bootc switch: --digest 需要 sha256:<64 位小写 hex> 参数")
				return exitUsage
			}
			digest = args[i+1]
			i++
		case strings.HasPrefix(a, "--digest="):
			digest = strings.TrimPrefix(a, "--digest=")
		case strings.HasPrefix(a, "-"):
			fmt.Fprintf(stderr, "bootc switch: 未知参数 %q\n", a)
			return exitUsage
		default:
			if ref != "" {
				fmt.Fprintf(stderr, "bootc switch: 多余的参数 %q(只接受一个 <imgref>)\n", a)
				return exitUsage
			}
			ref = a
		}
	}
	if ref == "" {
		fmt.Fprintln(stderr, "bootc switch: 缺少 <imgref>")
		return exitUsage
	}
	if strings.Contains(ref, "@") {
		fmt.Fprintln(stderr, "bootc switch: <imgref> 不要自带 @digest;请拆成 <imgref> + --digest sha256:<hex>")
		return exitUsage
	}
	if digest == "" {
		fmt.Fprintln(stderr, "bootc switch: 必须带 --digest sha256:<64 位小写 hex>(只给 tag 的切换不安全:tag 会漂)")
		fmt.Fprintln(stderr, "hint: 先 `bootc status --json` 或到镜像仓库查该 tag 的 digest")
		return exitUsage
	}
	if !digestPattern.MatchString(digest) {
		fmt.Fprintf(stderr, "bootc switch: --digest 格式不合法 %q,只接受 sha256:<64 位小写 hex>\n", digest)
		fmt.Fprintln(stderr, "hint: 先 `bootc status --json` 或到镜像仓库查该 tag 的 digest")
		return exitUsage
	}

	target := ref + "@" + digest
	if !yes {
		fmt.Fprintf(stderr, "would run: bootc switch %s\n", target)
		fmt.Fprintln(stderr, "(未执行:写操作必须加 --yes)")
		return exitUsage
	}

	out, errOut, err := runBootc(bootcWriteTimeout, "switch", target)
	io.WriteString(stdout, out)
	io.WriteString(stderr, errOut)
	if err != nil {
		reportBootcFailure(stderr, err, bootcWriteTimeout, "switch")
		return bootcExitCode(err)
	}
	return reportBootedDeployment(stdout, stderr)
}

// bootcRollback implements `rollback [--yes]`. Without --yes it only prints the plan.
func bootcRollback(stdout, stderr io.Writer, args []string) int {
	yes := false
	for _, a := range args {
		if a == "--yes" {
			yes = true
			continue
		}
		fmt.Fprintf(stderr, "bootc rollback: 未知参数 %q\n", a)
		return exitUsage
	}
	if !yes {
		fmt.Fprintln(stderr, "would run: bootc rollback")
		fmt.Fprintln(stderr, "(未执行:写操作必须加 --yes)")
		return exitUsage
	}

	out, errOut, err := runBootc(bootcWriteTimeout, "rollback")
	io.WriteString(stdout, out)
	io.WriteString(stderr, errOut)
	if err != nil {
		reportBootcFailure(stderr, err, bootcWriteTimeout, "rollback")
		return bootcExitCode(err)
	}
	return reportBootedDeployment(stdout, stderr)
}

// reportBootedDeployment is self-evidence after a write: fetch status again and
// print the current deployment id. Without it, a user cannot distinguish "switch/
// rollback really took effect" from "command returned 0 but changed nothing".
// A read failure does not count as a write failure (system state already landed), but
// must explicitly say "cannot read deployment, manual confirmation recommended".
func reportBootedDeployment(stdout, stderr io.Writer) int {
	out, errOut, err := runBootc(bootcStatusTimeout, "status", "--json")
	if err != nil {
		fmt.Fprintf(stderr, "bootc: 写操作已返回成功,但读不到部署(%v);建议人工确认: sudo daedalus-host bootc status\n", err)
		return exitOK
	}
	io.WriteString(stdout, errOut) // bootc status warnings passed through verbatim
	id := extractBootedDeployment([]byte(out))
	if id == "" {
		fmt.Fprintln(stderr, "bootc: 写操作已返回成功,但读不到部署 id;建议人工确认: sudo daedalus-host bootc status")
		return exitOK
	}
	fmt.Fprintf(stdout, "bootc: 当前部署 = %s\n", id)
	return exitOK
}
