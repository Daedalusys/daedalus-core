package main

// task_set_exec.go -- process and file helper layer for task.set.
//
// task_set.go orchestrates and validates the three lifecycle stages; this file
// only does timer unit name normalization and is-enabled observation; direct
// systemctl execution and file I/O reuse existing helpers from
// service_set_exec.go (readUnitFileSnapshot / restoreUnitFile / systemctlUser /
// firstNonEmpty) -- guards and parsing stay in unitguard.go. The three files
// keep separate responsibilities.

import (
	"context"
	"fmt"
	"strings"
)

// normalizeTimerName is the name gate (reusing unitNamePattern from
// unitguard.go, same charset) plus the implicit .timer suffix (not doubled when
// already present). service.set's normalizeUnitName defaults to .service; this
// mirrors its structure and is task.set's sole name gate exit.
func normalizeTimerName(name string) (string, error) {
	if name == "" || !unitNamePattern.MatchString(name) {
		return "", fmt.Errorf("invalid unit name: %q (仅允许单元名字符集)", name)
	}
	if strings.HasSuffix(name, ".timer") {
		return name, nil
	}
	return name + ".timer", nil
}

// observeUnitEnabledState execs `systemctl --user is-enabled <unit>` directly and
// parses the first output line. Shared by service.set and task.set: both
// adapters use it to obtain the rollback target for the enabled dimension.
//
// rc is **not** the criterion: `is-enabled` returns non-zero with a single-line
// stdout for valid states like disabled (measured on a real machine: rc=1) and
// masked. Only missing stdout (unit missing / process cannot start / timeout)
// counts as observation failure.
func observeUnitEnabledState(ctx context.Context, unit string) (string, error) {
	res := systemctlUser(ctx, "is-enabled", unit)
	s := strings.TrimSpace(res.Stdout)
	if s == "" {
		return "", fmt.Errorf("is-enabled 观测失败: %s", firstNonEmpty(res.Error, res.Stderr))
	}
	// `is-enabled` prints one line; take the first line and trim trailing whitespace.
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s, nil
}

// observeUnitEnabledStateForObserve is the observation-side variant of
// observeUnitEnabledState: it separates process-level failure (caller fails
// closed with non-zero) from "unit unavailable" (a valid observation result:
// known=false + rc=0). The write side (task.set / service.set) still uses
// observeUnitEnabledState, where both errors count as failure.
func observeUnitEnabledStateForObserve(ctx context.Context, unit string) (state string, procFailed bool, err error) {
	res := systemctlUser(ctx, "is-enabled", unit)
	if res.Error != "" {
		return "", true, fmt.Errorf("is-enabled 观测失败: %s", res.Error)
	}
	s := strings.TrimSpace(res.Stdout)
	if s == "" {
		return "", false, fmt.Errorf("is-enabled 无输出(查不到该单元)")
	}
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s, false, nil
}
