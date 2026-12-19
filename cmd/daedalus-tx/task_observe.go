package main

// task_observe.go -- the `task-observe` subcommand: read-only observation of
// user-scope .timer unit state.
//
// Why it exists: when the tx MCP layer classifies a kind's tier, task and
// container attributes are always unknown (known=false), hit the unknown-
// attribute gate, and fall into the strictest tier (human), requiring approval
// on every change. This subcommand turns "cannot look up" into "can look up":
// a successful observation yields known=true.
//
// What it does not do: zero side effects -- no transaction, no mutating verb, no
// disk writes, no audit chain entry (evidence belongs to the consumer); it reads
// systemctl is-enabled only and never goes through sh -c.
// Exit-code split (unit unavailable 0 + known=false / process failure 1 /
// usage error 2) is in usage().
//
// The observe command never appends a suffix implicitly: it accepts .timer only,
// and observe / propose / apply must see the same string, or one could observe A
// and mutate B.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// taskObserveDoc is the stdout contract of task-observe (exactly one single-line
// JSON object with five keys). The key names are the wire contract; even
// known=false documents are complete and omit nothing.
type taskObserveDoc struct {
	Timer          string `json:"timer"`
	EnabledState   string `json:"enabled_state"`
	UnitFileExists bool   `json:"unit_file_exists"`
	Enabled        bool   `json:"enabled"`
	Known          bool   `json:"known"`
}

// parseObserveTimer validates --name: the charset reuses unitNamePattern (same
// name gate as task.set, rejecting injected characters/path separators before
// argv assembly) but **only accepts the .timer suffix**. The observe side never
// appends a suffix or renames -- otherwise callers think they observe A while B
// is queried. Hence normalizeTimerName is not called here (its implicit .timer
// semantics belong to task.set's write side).
func parseObserveTimer(name string) (string, error) {
	if name == "" || !unitNamePattern.MatchString(name) {
		return "", fmt.Errorf("invalid timer name: %q (仅允许单元名字符集)", name)
	}
	if !strings.HasSuffix(name, ".timer") {
		return "", fmt.Errorf("task-observe 只观测 .timer 单元, 收到 %q", name)
	}
	return name, nil // echoed verbatim: valid .timer unit names are never rewritten
}

// cmdTaskObserve parses --name and optional --unit-dir, gets the enabled dimension via one is-enabled call, stats the unit file for unit_file_exists, and prints the observation document.
func cmdTaskObserve(args []string, stdout, stderr io.Writer) int {
	rest, nameArg, ok := extractFlag(args, "--name", "--name 需要跟随非空 <timer> 参数", stdout, stderr)
	if !ok {
		return exitUsage
	}
	rest, unitDir, ok := extractUnitDir(rest, stdout, stderr)
	if !ok {
		return exitUsage
	}
	timer, err := parseObserveTimer(nameArg)
	if err != nil {
		return failUsage(stdout, stderr, err.Error())
	}
	if len(rest) != 0 {
		return failUsage(stdout, stderr,
			fmt.Sprintf("task-observe 不接受位置参数: %s", strings.Join(rest, " ")))
	}

	ctx := withUnitDir(context.Background(), unitDir)

	doc := taskObserveDoc{Timer: timer, EnabledState: serviceObserveUnknown}
	// State dimension: separate "process-level failure" (exit 1, fail-closed; a
	// partial observation is more dangerous than none) from "unit unavailable"
	// (a valid observation result: exit 0 + known=false, so callers use the
	// strictest tier).
	stateKnown := false
	state, procFailed, err := observeUnitEnabledStateForObserve(ctx, timer)
	switch {
	case procFailed:
		return failRuntime(stdout, stderr,
			fmt.Sprintf("task-observe 观测失败: %s", err))
	case err != nil:
		fmt.Fprintf(stderr, "daedalus-tx: task-observe: %v, 按查不到处理\n", err)
	default:
		doc.EnabledState = state
		// Reuse serviceObserveEnabledStates for the enabled definition (same systemd vocabulary), no third definition.
		doc.Enabled = serviceObserveEnabledStates[state]
		stateKnown = true
	}

	// Unit file dimension: stat existence. Missing is a valid fact (exists=false)
	// and does not affect known; failure to stat (permission/IO error) is an
	// observation failure -> known=false.
	statFailed := false
	path, err := resolveUnitFile(ctx, timer)
	if err != nil {
		fmt.Fprintf(stderr, "daedalus-tx: task-observe: 解析单元文件失败: %v, 按查不到处理\n", err)
		statFailed = true
	} else if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			doc.UnitFileExists = false
		} else {
			fmt.Fprintf(stderr, "daedalus-tx: task-observe: 读取单元文件失败: %v, 按查不到处理\n", err)
			statFailed = true
		}
	} else {
		doc.UnitFileExists = true
	}
	doc.Known = stateKnown && !statFailed

	printJSON(stdout, doc)
	return exitOK
}
