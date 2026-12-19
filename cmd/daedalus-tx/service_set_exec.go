package main

// service_set_exec.go -- process and file helper layer for service.set.
//
// service_set.go orchestrates and validates the three lifecycle stages; this
// file only does two mechanical jobs: direct systemctl argv execution (with
// timeout/exit-code normalization) and verbatim unit file snapshot/restore.
// Guards and parsing live in unitguard.go -- the three files keep separate
// responsibilities.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/Daedalusys/daedalus-core/internal/tx"
	"os"
	"os/exec"
	"strings"
)

// readUnitFileSnapshot reads the unit file verbatim: missing -> (nil, nil) (snapshot key omitted); other read errors propagate.
func readUnitFileSnapshot(path string) (*string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取单元文件失败: %w", err)
	}
	s := string(data)
	return &s, nil
}

// restoreUnitFile is the restore kernel: current content == snapshot -> no-op
// and false; different or missing -> write verbatim and return true (WriteFile
// preserves permission bits for existing files).
func restoreUnitFile(path, want string) (bool, error) {
	cur, err := os.ReadFile(path)
	switch {
	case err == nil && string(cur) == want:
		return false, nil
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return false, fmt.Errorf("读取单元文件失败: %w", err)
	}
	if err := os.WriteFile(path, []byte(want), 0o644); err != nil {
		return false, fmt.Errorf("恢复单元文件写入失败: %w", err)
	}
	return true, nil
}

// observeActiveState runs `systemctl --user show <unit> --property=ActiveState`
// via direct argv and parses KEY=VALUE; execution failure or missing key ->
// error (Propose exits 1).
func observeActiveState(ctx context.Context, unit string) (string, error) {
	res := systemctlUser(ctx, "show", unit, "--property=ActiveState")
	if res.Returncode != 0 || res.Error != "" {
		return "", fmt.Errorf("ActiveState 观测失败: %s", firstNonEmpty(res.Error, res.Stderr))
	}
	for _, line := range strings.Split(res.Stdout, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "ActiveState="); ok {
			return v, nil
		}
	}
	return "", errors.New("ActiveState 观测失败: systemctl 输出缺 ActiveState 字段")
}

// systemctlUser execs `systemctl --user <args...>` directly (never through sh -c).
// Normalized to tx.OpResult: rc=child exit code; failed start -> 126 (shellpolicy
// rejection convention); timeout -> 124 (same convention).
func systemctlUser(ctx context.Context, subArgs ...string) tx.OpResult {
	execCtx, cancel := context.WithTimeout(ctx, systemctlUserTimeout)
	defer cancel()
	cmd := exec.CommandContext(execCtx, systemctlUserBinary, append([]string{"--user"}, subArgs...)...)
	var out, errBuf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errBuf
	err := cmd.Run()
	res := tx.OpResult{Stdout: strings.TrimSpace(out.String()), Stderr: strings.TrimSpace(errBuf.String())}
	switch {
	case errors.Is(execCtx.Err(), context.DeadlineExceeded):
		res.Returncode = 124
		res.Error = fmt.Sprintf("systemctl --user %s 超时(%s)", strings.Join(subArgs, " "), systemctlUserTimeout)
	case err != nil:
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			res.Returncode = ee.ExitCode()
		} else {
			res.Returncode = 126
			res.Error = fmt.Sprintf("systemctl 启动失败: %v", err)
		}
	}
	return res
}

// firstNonEmpty returns the first non-empty string, or a generic fallback message when all are empty.
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return "未知失败(无 stderr 输出)"
}
