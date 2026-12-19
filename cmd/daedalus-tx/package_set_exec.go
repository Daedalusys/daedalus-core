package main

// package_set_exec.go -- process and file helper layer for package.set.
//
// package_set.go guards shapes and validation; this file only does mechanical
// work: direct dnf/rpm argv execution (with timeout/exit-code normalization),
// parsing and probing dnf history transaction IDs, and writing the dnf history
// id sidecar across steps. Normalization follows the systemctlUser convention
// in service_set_exec.go: exit code passed through; failed start -> 126;
// timeout -> 124. Commands always pass argv element by element, never through a
// command-line interpreter.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Daedalusys/daedalus-core/internal/tx"
	"github.com/Daedalusys/daedalus-sdk/dirs"
)

// Process helper paths and budgets: dnf syncs metadata and is slower than
// systemctl's 30s, so it gets its own 60s; sidecar permissions match tx journal privacy.
const (
	dnfBinary      = "/usr/bin/dnf"
	rpmBinary      = "/usr/bin/rpm"
	dnfExecTimeout = 60 * time.Second
	sidecarMode    = 0o600
)

// dnfHistoryIDPattern extracts the transaction ID from a `dnf history` table row (numeric ID column followed by a pipe).
var dnfHistoryIDPattern = regexp.MustCompile(`\s+(\d+)\s+\|`)

// bootcMarkerPath is the injection seam for detecting that this node is managed
// by bootc/ostree: production pins /run/ostree-booted and only stats it, never
// reads its contents. Tests point it at a fixture under t.TempDir() (same
// contract as podmanExecutable) so bootc semantics are testable on normal hosts.
var bootcMarkerPath = "/run/ostree-booted"

// runNormalized is the shared execution kernel for dnfExec/rpmQuery: exec
// `binary <args...>` directly and normalize into tx.OpResult -- rc=child exit
// code (passed through); failed start -> 126 (shellpolicy rejection
// convention); timeout -> 124 (same convention). Taking binary as a parameter
// lets the "start failure normalization" path be unit-tested even on machines
// with dnf installed (package constants cannot be overridden per test).
func runNormalized(ctx context.Context, timeout time.Duration, binary string, args ...string) tx.OpResult {
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(execCtx, binary, args...)
	var out, errBuf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errBuf
	err := cmd.Run()
	res := tx.OpResult{Stdout: strings.TrimSpace(out.String()), Stderr: strings.TrimSpace(errBuf.String())}
	switch {
	case errors.Is(execCtx.Err(), context.DeadlineExceeded):
		res.Returncode = 124
		res.Error = fmt.Sprintf("%s %s 超时(%s)", binary, strings.Join(args, " "), timeout)
	case err != nil:
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			res.Returncode = ee.ExitCode()
		} else {
			res.Returncode = 126
			res.Error = fmt.Sprintf("%s 启动失败: %v", binary, err)
		}
	}
	return res
}

// dnfExec execs `dnf <args...>` directly (binary path pinned to the dnfBinary constant, with no runtime override).
func dnfExec(ctx context.Context, args ...string) tx.OpResult {
	return runNormalized(ctx, dnfExecTimeout, dnfBinary, args...)
}

// rpmQuery queries whether a package is installed: first pass the
// sanitizePackageName name gate (single exit, which includes the
// pkgquery.IsValidPackageName charset check) -- invalid names return an error
// without exec; then fetch VERSION-RELEASE from `rpm -q`. Non-zero rpm exit is
// the conventional "not installed" signal -> (false, "", nil), not an error;
// only a process that never ran (start failure/timeout, Error non-empty) is
// fail-closed and raised -- "cannot query" is never reported as "not installed".
func rpmQuery(ctx context.Context, name string) (bool, string, error) {
	if err := sanitizePackageName(name); err != nil {
		return false, "", err
	}
	res := runNormalized(ctx, dnfExecTimeout, rpmBinary, "-q", "--queryformat", "%{VERSION}-%{RELEASE}\n", name)
	if res.Error != "" {
		return false, "", fmt.Errorf("rpm 查询执行失败: %s", res.Error)
	}
	if res.Returncode != 0 {
		return false, "", nil
	}
	return true, res.Stdout, nil
}

// parseDnfHistoryLastEntry parses the latest transaction's (ID, Command line)
// from `dnf history` output: dnf prints in chronological order, so the last
// entry is newest; scan backwards to skip trailing blank lines/header/separator
// noise. Command line is the second pipe-delimited column (fixed dnf column
// order: ID | Command line | Date and time | Action(s) | Altered). Pure
// function, no real dnf dependency -- the environment-free unit test anchor for
// readDnfHistoryID.
func parseDnfHistoryLastEntry(output string) (int64, string, error) {
	lines := strings.Split(output, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		m := dnfHistoryIDPattern.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		id, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			return 0, "", fmt.Errorf("dnf history 事务 ID 解析失败: %w", err)
		}
		cols := strings.Split(lines[i], "|")
		if len(cols) < 2 {
			return 0, "", fmt.Errorf("dnf history 事务行缺少 Command line 列: %s", strings.TrimSpace(lines[i]))
		}
		return id, strings.TrimSpace(cols[1]), nil
	}
	return 0, "", errors.New("dnf history 输出中无可解析的事务 ID 行")
}

// cmdlineMatches decides whether the last `dnf history` Command line belongs to
// this transaction: split on whitespace, requiring the first token == verb and
// some remaining token == name. A contiguous substring check would fail because
// Apply runs [verb, "-y", name] while dnf records "install -y htop", with -y
// between verb and name; token equality also avoids substring false positives
// (name=top does not match the htop token).
func cmdlineMatches(cmdline, verb, name string) bool {
	tokens := strings.Fields(cmdline)
	if len(tokens) == 0 || tokens[0] != verb {
		return false
	}
	for _, token := range tokens[1:] {
		if token == name {
			return true
		}
	}
	return false
}

// readDnfHistoryID captures the current latest dnf transaction ID (the sidecar
// source after Apply succeeds). A race window exists between dnf rc=0 and this
// capture: if another dnf transaction (dnf-automatic timer, etc.) commits in
// between, the last row is someone else's and rollback would undo the wrong
// transaction. So it verifies the last row's Command line verb and name match
// this apply, raising an error when they do not (Apply fails closed). The
// process call count is unchanged -- the correlation check only extracts one
// more column from the existing `dnf history` output.
func readDnfHistoryID(ctx context.Context, wantVerb, wantName string) (int64, error) {
	res := dnfExecFn(ctx, "history")
	if res.Returncode != 0 || res.Error != "" {
		return 0, fmt.Errorf("dnf history 执行失败: %s", firstNonEmpty(res.Error, res.Stderr))
	}
	id, cmdline, err := parseDnfHistoryLastEntry(res.Stdout)
	if err != nil {
		return 0, err
	}
	if !cmdlineMatches(cmdline, wantVerb, wantName) {
		return 0, fmt.Errorf("dnf history 末行 Command line %q 与本次事务命令不符(期望 %s %s), 捕获不可信", cmdline, wantVerb, wantName)
	}
	return id, nil
}

// dnfHistoryExists probes whether the transaction ID is still in dnf history:
// `dnf history info <id>` rc==0 -> exists; rc==1 -> purged (Rollback branches to
// best-effort); anything else (including normalized 124/126) -> error, since an
// unreliable probe yields no existence conclusion.
func dnfHistoryExists(ctx context.Context, id int64) (bool, error) {
	res := dnfExec(ctx, "history", "info", strconv.FormatInt(id, 10))
	switch res.Returncode {
	case 0:
		return true, nil
	case 1:
		return false, nil
	}
	return false, fmt.Errorf("dnf history info %d 异常退出: %s", id, firstNonEmpty(res.Error, res.Stderr))
}

// writeDnfHistorySidecar writes the dnf history id to
// `<txID>-<stepIndex>.dnf_history_id` under the tx root for Rollback to read.
// dirs.TxRoot() errors are wrapped and raised, never swallowed; the path uses
// filepath.Join; write failures return an error directly with no fallback --
// treated as Apply failure, preventing "success but not rollbackable".
func writeDnfHistorySidecar(txID string, stepIndex int, dnfHistoryID int64) error {
	root, err := dirs.TxRoot()
	if err != nil {
		return fmt.Errorf("tx root 不可用: %w", err)
	}
	path := filepath.Join(root, fmt.Sprintf("%s-%d.dnf_history_id", txID, stepIndex))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(strconv.FormatInt(dnfHistoryID, 10)), sidecarMode)
}

// readDnfHistorySidecar is the consumer counterpart of writeDnfHistorySidecar
// (arrow: Rollback locating rollback material): dirs.TxRoot() errors are wrapped
// and raised the same way, filepath.Join builds the agreed name, and the bare
// decimal id format is parsed here. Missing sidecar, read failure, or
// unparseable content all return an error -- no fallback, no guessing the id
// (fail-closed philosophy). No mock seam: this is pure file IO testable against
// a temp directory via env, closer to production.
func readDnfHistorySidecar(txID string, stepIndex int) (int64, error) {
	root, err := dirs.TxRoot()
	if err != nil {
		return 0, fmt.Errorf("tx root 不可用: %w", err)
	}
	path := filepath.Join(root, fmt.Sprintf("%s-%d.dnf_history_id", txID, stepIndex))
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("读取 sidecar 失败: %w", err)
	}
	id, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("sidecar 内容非十进制 dnf history id: %w", err)
	}
	return id, nil
}
