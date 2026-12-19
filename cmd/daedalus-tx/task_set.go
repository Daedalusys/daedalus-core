package main

// task_set.go -- task.set transaction adapter (user-scope systemd timer lifecycle).
//
// desired_state is frozen to three values enabled|disabled|absent. The first two
// map to systemctl --user enable|disable; absent uses the composite path
// observe -> disable if needed -> rm -> daemon-reload. A missing file is always
// rejected in Propose (enabled/disabled would fail, and absent needs a
// reversible snapshot). Inverse verb mapping restores from before.enabled_state;
// off-table values emit no verb (best-effort restore).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/Daedalusys/daedalus-core/internal/tx"
)

// taskSetVerbs is the frozen desired_state -> systemd --user verb mapping.
// Off-table values are rejected by taskStateOK before taskSetArgs parsing and
// early in Propose, same as package.set.
var taskSetVerbs = map[string]string{
	"enabled":  "enable",
	"disabled": "disable",
	"absent":   "remove",
}

// taskSetInverseVerbs (restore semantics): enabled->enable / disabled->disable.
// Off-table states (static/linked/masked/empty/unknown) emit no verb and log the
// reason on stdout -- a single verb cannot reliably restore intermediate states.
var taskSetInverseVerbs = map[string]string{
	"enabled":  "enable",
	"disabled": "disable",
}

// taskFileMissingMsg is the unified rejection when the file is missing in Propose (all three states reject alike; pinned verbatim, consumers compare it verbatim in tests).
const taskFileMissingMsg = "task file not found: %s (task.set 只管理已存在的 timer;创建走 cron 替代 plan)"

// taskSetArgs is the wire shape of step args (locked two-key schema, unknown keys rejected).
type taskSetArgs struct {
	Name         string `json:"name"`
	DesiredState string `json:"desired_state"`
}

// taskSetBefore is the Propose-time snapshot: timer_name and unit_file are always
// present; file_content is omitted when the file is missing (*string + omitempty);
// enabled_state is always present (Propose already read systemd).
type taskSetBefore struct {
	TimerName    string  `json:"timer_name"`
	UnitFile     string  `json:"unit_file"`
	FileContent  *string `json:"file_content,omitempty"`
	EnabledState string  `json:"enabled_state"`
}

// taskSetAfter is the proposed target-state view: verb is the mapped systemd verb
// (enabled|disabled|absent); enabled|disabled map to enable/disable while absent
// uses "remove" to mark the different semantics (Apply then runs the
// observe+disable+rm+daemon-reload composite flow).
type taskSetAfter struct {
	Timer        string `json:"timer"`
	DesiredState string `json:"desired_state"`
	Verb         string `json:"verb,omitempty"`
}

// taskSetAdapter is a stateless shell; all three lifecycle stages are implemented here.
type taskSetAdapter struct{}

// taskStateOK reports whether state belongs to the v1 task.set desired_state set (three closed values).
func taskStateOK(state string) bool {
	_, ok := taskSetVerbs[state]
	return ok
}

// parseTaskSetArgs parses strictly (DisallowUnknownFields, mirroring service_set.go).
func parseTaskSetArgs(raw json.RawMessage) (taskSetArgs, error) {
	var in taskSetArgs
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return in, fmt.Errorf("invalid task.set args: %w", err)
	}
	if dec.More() {
		return in, errors.New(`invalid task.set args: JSON 文档后有尾随数据`)
	}
	if in.DesiredState == "" {
		return in, errors.New(`invalid task.set args: 缺 "desired_state" 字段`)
	}
	return in, nil
}

// Propose: parse -> vocabulary gate -> name gate (implicit .timer suffix) ->
// resolveUnitFile + guardUnitPath -> file snapshot -> all-state existence gate
// -> enabled_state observation -> serialize both snapshots.
func (taskSetAdapter) Propose(ctx context.Context, args json.RawMessage) (json.RawMessage, json.RawMessage, error) {
	in, err := parseTaskSetArgs(args)
	if err != nil {
		return nil, nil, err
	}
	if !taskStateOK(in.DesiredState) {
		return nil, nil, fmt.Errorf(`unknown desired_state %q (v1 支持 enabled|disabled|absent)`, in.DesiredState)
	}
	timer, err := normalizeTimerName(in.Name)
	if err != nil {
		return nil, nil, err
	}
	target, err := resolveUnitFile(ctx, timer)
	if err != nil {
		return nil, nil, err
	}
	if err := guardUnitPath(ctx, target); err != nil {
		return nil, nil, err
	}
	content, err := readUnitFileSnapshot(target)
	if err != nil {
		return nil, nil, err
	}
	if content == nil {
		// All-state fail-closed: enable fails without a file; disable also fails
		// because the unit does not exist; absent has no side effect but Propose
		// needs a reversible snapshot to build a rollback plan.
		return nil, nil, fmt.Errorf(taskFileMissingMsg, target)
	}
	enabled, err := observeUnitEnabledState(ctx, timer)
	if err != nil {
		return nil, nil, err
	}
	before, err := json.Marshal(taskSetBefore{
		TimerName:    timer,
		UnitFile:     target,
		FileContent:  content,
		EnabledState: enabled,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("序列化 before_state 失败: %w", err)
	}
	after, err := json.Marshal(taskSetAfter{Timer: timer, DesiredState: in.DesiredState, Verb: taskSetVerbs[in.DesiredState]})
	if err != nil {
		return nil, nil, fmt.Errorf("序列化 after_state 失败: %w", err)
	}
	return before, after, nil
}

// Apply: re-validate all three -> verb mapping -> direct systemd -> absent uses
// the composite flow. A failed disable fails the whole step, and the subsequent
// rm does **not** run.
func (taskSetAdapter) Apply(ctx context.Context, step tx.Step) tx.OpResult {
	in, err := parseTaskSetArgs(step.Args)
	if err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	if !taskStateOK(in.DesiredState) {
		return tx.OpResult{Returncode: 1, Error: fmt.Sprintf(
			`unknown desired_state %q (v1 支持 enabled|disabled|absent)`, in.DesiredState)}
	}
	timer, err := normalizeTimerName(in.Name)
	if err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	target, err := resolveUnitFile(ctx, timer)
	if err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	if err := guardUnitPath(ctx, target); err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	verb, ok := taskSetVerbs[in.DesiredState]
	if !ok {
		return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("unknown desired_state %q", in.DesiredState)}
	}

	switch in.DesiredState {
	case "enabled", "disabled":
		res := systemctlUser(ctx, verb, timer)
		if res.Returncode != 0 && res.Error == "" {
			res.Error = fmt.Sprintf("systemctl --user %s %s 失败: rc=%d %s", verb, timer, res.Returncode, res.Stderr)
		}
		return res

	case "absent":
		// Composite flow: observe -> disable if needed -> rm -> daemon-reload.
		// Any failure fails the whole step; rm does **not** continue.
		var agg tx.OpResult
		currentEnabled, err := observeUnitEnabledState(ctx, timer)
		if err != nil {
			agg.Returncode = 1
			agg.Error = fmt.Sprintf("absent 前置观测失败: %v", err)
			return agg
		}
		agg.Stdout += fmt.Sprintf("[is-enabled %s] %s\n", timer, currentEnabled)
		if currentEnabled == "enabled" {
			dr := systemctlUser(ctx, "disable", timer)
			agg.Stdout += fmt.Sprintf("[systemctl --user disable %s] rc=%d\n", timer, dr.Returncode)
			if dr.Returncode != 0 || dr.Error != "" {
				agg.Returncode = 1
				agg.Error = fmt.Sprintf("absent 的 disable 失败, 未继续 rm: %s",
					firstNonEmpty(dr.Error, dr.Stderr))
				agg.Stderr = dr.Stderr
				return agg
			}
		}
		if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
			agg.Returncode = 1
			agg.Error = fmt.Sprintf("absent 删除 timer 文件失败: %v", err)
			return agg
		}
		rl := systemctlUser(ctx, "daemon-reload")
		agg.Stdout += fmt.Sprintf("[systemctl --user daemon-reload] rc=%d\n", rl.Returncode)
		if rl.Returncode != 0 || rl.Error != "" {
			agg.Returncode = 1
			agg.Error = fmt.Sprintf("daemon-reload 失败: %s", firstNonEmpty(rl.Error, rl.Stderr))
			agg.Stderr = rl.Stderr
			return agg
		}
		return agg
	}
	// unreachable due to the taskStateOK guard
	return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("unknown desired_state %q", in.DesiredState)}
}

// Rollback: re-validate all three + guard the snapshot unit_file -> restore
// drifted file_content (daemon-reload after write) -> restore enabled_state
// (off-table values emit no verb).
func (taskSetAdapter) Rollback(ctx context.Context, step tx.Step) tx.OpResult {
	in, err := parseTaskSetArgs(step.Args)
	if err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	if !taskStateOK(in.DesiredState) {
		return tx.OpResult{Returncode: 1, Error: fmt.Sprintf(
			`unknown desired_state %q (v1 支持 enabled|disabled|absent)`, in.DesiredState)}
	}
	timer, err := normalizeTimerName(in.Name)
	if err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	target, err := resolveUnitFile(ctx, timer)
	if err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	if err := guardUnitPath(ctx, target); err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	if len(step.BeforeState) == 0 {
		return tx.OpResult{Returncode: 1, Error: "rollback 缺少 before_state 快照"}
	}
	var before taskSetBefore
	if err := json.Unmarshal(step.BeforeState, &before); err != nil {
		return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("before_state 解析失败: %v", err)}
	}
	if before.UnitFile == "" || !strings.HasPrefix(before.UnitFile, "/") {
		return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("before_state.unit_file 非绝对路径: %q", before.UnitFile)}
	}
	if err := guardUnitPath(ctx, before.UnitFile); err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}

	var agg tx.OpResult

	// Restore the file (only on drift): file_content non-nil and current content
	// != snapshot -> restoreUnitFile; if file_content is nil (absent at Propose)
	// and a file exists now, **do not delete** it (A3: not created by this
	// adapter; log the reason on stdout).
	if before.FileContent != nil {
		cur, rerr := readUnitFileSnapshot(before.UnitFile)
		if rerr != nil {
			return tx.OpResult{Returncode: 1, Error: rerr.Error()}
		}
		if cur == nil || *cur != *before.FileContent {
			if _, werr := restoreUnitFile(before.UnitFile, *before.FileContent); werr != nil {
				return tx.OpResult{Returncode: 1, Error: werr.Error()}
			}
			dr := systemctlUser(ctx, "daemon-reload")
			agg.Stdout += fmt.Sprintf("[systemctl --user daemon-reload] rc=%d\n", dr.Returncode)
			if dr.Returncode != 0 || dr.Error != "" {
				agg.Returncode = 1
				agg.Error = fmt.Sprintf("daemon-reload 失败, 未施加恢复动词: %s",
					firstNonEmpty(dr.Error, dr.Stderr))
				agg.Stderr = dr.Stderr
				return agg
			}
		}
	} else {
		// file_content is nil and a file exists now -> do not delete (not created by this adapter; prevents accidental deletion).
		if cur, rerr := readUnitFileSnapshot(before.UnitFile); rerr == nil && cur != nil {
			agg.Stdout += fmt.Sprintf(
				"file_content 在提议时为 nil(snapshot 记录无原文件), 当前文件存在 %s, 跳过删除(非适配器所建)\n",
				before.UnitFile)
		}
	}

	verb, ok := taskSetInverseVerbs[before.EnabledState]
	if !ok {
		agg.Stdout += fmt.Sprintf(
			"enabled_state=%q 无恢复动词映射, 跳过 systemctl 动作(尽力恢复语义)\n",
			before.EnabledState)
		return agg
	}
	vr := systemctlUser(ctx, verb, timer)
	agg.Stdout += fmt.Sprintf("[systemctl --user %s %s] rc=%d\n", verb, timer, vr.Returncode)
	if vr.Stderr != "" {
		agg.Stderr += vr.Stderr + "\n"
	}
	if vr.Returncode != 0 || vr.Error != "" {
		agg.Returncode = 1
		agg.Error = fmt.Sprintf("恢复动词 %s 失败: %s", verb, firstNonEmpty(vr.Error, vr.Stderr))
	}
	return agg
}
