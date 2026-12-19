package main

// service_set.go -- service.set transaction adapter.
//
// Three lifecycle stages (matching the Adapter contract in adapter.go):
//   - Propose: resolve the unit file path (inside the calling user's process,
//     **not** via daedalus-service -- that is a system-domain DynamicUser
//     service and cannot read user-private unit files) -> UNCONDITIONAL guard ->
//     snapshot file content + ActiveState (direct `systemctl --user show`), zero
//     side effects.
//   - Apply: re-parse and re-guard (defense in depth against a hand-edited log)
//     -> desired_state verb mapping -> `systemctl --user <verb> <unit>`. v1
//     lifecycle verbs **never modify unit files**.
//   - Rollback: re-parse and re-guard (including the snapshot unit_file) ->
//     restore the file only when snapshot content differs from reality (after a
//     restore write, daemon-reload must run before inverse verbs) -> restore the
//     enabled dimension from BeforeState.enabled_state -> restore running state
//     from BeforeState.active_state. The two dimensions are orthogonal:
//     `enabled`/`disabled` affect only enabled; `started`/`stopped`/`restarted`
//     affect only running state.
//
// desired_state semantics:
//   - v1 verb set is started|stopped|restarted|enabled|disabled (see serviceSetVerbs);
//   - "reload" is rejected verbatim in Propose with "desired_state reload not
//     supported in v1" (reload is a danger-class operation; this adapter only
//     refuses it);
//   - other unknown values are accepted by Propose (snapshot proceeds) and
//     rejected by Apply -> apply exits 1 with the reason in that step's OpResult.
//
// Inverse verb semantics: mapping "active->stop, inactive->start" would push
// state to the opposite value, never satisfying "ActiveState must be restored".
// This implementation therefore uses **restore semantics: active->start /
// inactive->stop / no verb otherwise**, matching the gate test assertions.
//
// The enabled dimension is analogous: the rollback target is the Propose-time
// `is-enabled` observation, with restore semantics enabled->enable /
// disabled->disable. An older implementation emitted only active_state inverse
// verbs -- an apply with `desired_state=enabled` created the enable symlink, but
// rollback only ran stop, leaving the symlink while reporting rolled_back (false
// success, #195).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Daedalusys/daedalus-core/internal/tx"
)

// systemctlUserBinary is the absolute-path injection seam for `systemctl --user`
// (same family pattern as systemctlBinary in cmd/daedalus-service): production
// pins /usr/bin/systemctl with direct argv and no $PATH lookup; tests override
// it to point at a shell fixture under t.TempDir().
var systemctlUserBinary = "/usr/bin/systemctl"

// systemctlUserTimeout is the fallback timeout for one systemctl call (30s, same as shellpolicy/service).
const systemctlUserTimeout = 30 * time.Second

// serviceSetVerbs is the frozen desired_state -> systemctl --user verb mapping.
var serviceSetVerbs = map[string]string{
	"started":   "start",
	"stopped":   "stop",
	"restarted": "restart",
	"enabled":   "enable",
	"disabled":  "disable",
}

// serviceSetInverseActiveVerbs (restore semantics, see the file-header "inverse
// verb semantics"): rollback verbs restore the unit to the observed
// BeforeState.active_state; off-table states (activating/deactivating/failed/
// empty) emit no verb -- a single verb cannot reliably restore intermediate states.
var serviceSetInverseActiveVerbs = map[string]string{
	"active":   "start",
	"inactive": "stop",
}

// serviceSetInverseEnabledVerbs is the enabled-dimension restore table
// (orthogonal to running state): enabled->enable / disabled->disable, restoring
// BeforeState.enabled_state. Off-table values (static/linked/masked/indirect/
// generated/transient/empty) emit no verb -- static units have no [Install]
// section, so enable/disable does not apply (measured on a real machine:
// `systemctl --user disable` on a static unit returns rc=0, but that is a notice
// rather than an action).
var serviceSetInverseEnabledVerbs = map[string]string{
	"enabled":  "enable",
	"disabled": "disable",
}

// serviceSetArgs is the wire shape of step args (locked two-key schema, unknown keys rejected).
type serviceSetArgs struct {
	Name         string `json:"name"`
	DesiredState string `json:"desired_state"`
}

// serviceSetBefore is the snapshot: unit_file is always present; file_content is
// omitted when the unit is missing (*string + omitempty, distinguishable from
// "exists but empty"); active_state is always present; enabled_state is present
// when is-enabled was observable and omitted otherwise (older logs also omit it
// -- rollback skips that dimension and records why in OpResult instead of
// pretending it rolled back).
type serviceSetBefore struct {
	UnitFile     string  `json:"unit_file"`
	FileContent  *string `json:"file_content,omitempty"`
	ActiveState  string  `json:"active_state"`
	EnabledState string  `json:"enabled_state,omitempty"`
}

// serviceSetAfter is the proposed target-state view (verb omitted when desired_state is unknown).
type serviceSetAfter struct {
	Unit         string `json:"unit"`
	DesiredState string `json:"desired_state"`
	Verb         string `json:"verb,omitempty"`
}

// serviceSetAdapter is stateless: every lifecycle stage re-derives everything
// from step.Args/BeforeState + ctx (the log can be hand-edited, so guards and
// validation run independently every time).
type serviceSetAdapter struct{}

// parseServiceSetArgs parses the boundary strictly (DisallowUnknownFields rejects injected extra keys).
func parseServiceSetArgs(raw json.RawMessage) (serviceSetArgs, error) {
	var in serviceSetArgs
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return in, fmt.Errorf("invalid service.set args: %w", err)
	}
	if dec.More() {
		return in, errors.New(`invalid service.set args: JSON 文档后有尾随数据`)
	}
	// An empty name is **not** rejected here (normalizeUnitName rejects it as
	// "invalid unit name" -- the name gate has a single exit used by
	// apply/rollback too).
	if in.DesiredState == "" {
		return in, errors.New(`invalid service.set args: 缺 "desired_state" 字段`)
	}
	return in, nil
}

// Propose: validate -> guard -> file snapshot -> ActiveState observation ->
// serialize both snapshots. All rejections happen before reading the file or
// running systemctl.
func (serviceSetAdapter) Propose(ctx context.Context, args json.RawMessage) (json.RawMessage, json.RawMessage, error) {
	in, err := parseServiceSetArgs(args)
	if err != nil {
		return nil, nil, err
	}
	if in.DesiredState == "reload" {
		return nil, nil, errors.New("desired_state reload not supported in v1")
	}
	unit, err := normalizeUnitName(in.Name)
	if err != nil {
		return nil, nil, err
	}
	target, err := resolveUnitFile(ctx, unit)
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
	active, err := observeActiveState(ctx, unit)
	if err != nil {
		return nil, nil, err
	}
	// Snapshot the enabled dimension best-effort (do not block Propose):
	// `is-enabled` yields nothing only when the unit is missing or there is no
	// user manager -- in both cases apply's enable/disable cannot succeed either,
	// so do not fail closed here (unlike package.set, where apply could succeed
	// with rollback unavailable and must be rejected upfront). Unobservable ->
	// key omitted -> Rollback explicitly records the skip.
	enabled, _ := observeUnitEnabledState(ctx, unit)
	before, err := json.Marshal(serviceSetBefore{
		UnitFile:     target,
		FileContent:  content,
		ActiveState:  active,
		EnabledState: enabled,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("序列化 before_state 失败: %w", err)
	}
	after, err := json.Marshal(serviceSetAfter{Unit: unit, DesiredState: in.DesiredState, Verb: serviceSetVerbs[in.DesiredState]})
	if err != nil {
		return nil, nil, fmt.Errorf("序列化 after_state 失败: %w", err)
	}
	return before, after, nil
}

// Apply: re-validate args/name/path (guards run before verb mapping and
// execution) -> exec the verb directly. v1 lifecycle verbs never touch unit
// files -- apply has no write site.
func (serviceSetAdapter) Apply(ctx context.Context, step tx.Step) tx.OpResult {
	in, err := parseServiceSetArgs(step.Args)
	if err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	unit, err := normalizeUnitName(in.Name)
	if err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	target, err := resolveUnitFile(ctx, unit)
	if err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	if err := guardUnitPath(ctx, target); err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	verb, ok := serviceSetVerbs[in.DesiredState]
	if !ok {
		return tx.OpResult{Returncode: 1, Error: fmt.Sprintf(
			"unknown desired_state %q (v1 支持 started|stopped|restarted|enabled|disabled, reload 拒绝)", in.DesiredState)}
	}
	res := systemctlUser(ctx, verb, unit)
	if res.Returncode != 0 && res.Error == "" {
		res.Error = fmt.Sprintf("systemctl --user %s %s 失败: rc=%d %s", verb, unit, res.Returncode, res.Stderr)
	}
	return res
}

// Rollback: re-validate all three + guard the snapshot unit_file -> drift
// restore (with daemon-reload after a write) -> restore enabled from
// before.enabled_state -> restore running state from before.active_state. A
// restore write happens only when the snapshot has content and the current file
// differs or is missing; if the snapshot is empty (the file did not exist at
// Propose) and a file exists now, do not delete a file this adapter did not create.
func (serviceSetAdapter) Rollback(ctx context.Context, step tx.Step) tx.OpResult {
	in, err := parseServiceSetArgs(step.Args)
	if err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	unit, err := normalizeUnitName(in.Name)
	if err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	target, err := resolveUnitFile(ctx, unit)
	if err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	if err := guardUnitPath(ctx, target); err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	if len(step.BeforeState) == 0 {
		return tx.OpResult{Returncode: 1, Error: "rollback 缺少 before_state 快照"}
	}
	var before serviceSetBefore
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
	// Restore mechanism (v1's only write site): snapshot has content and current state drifted -> write back verbatim.
	if before.FileContent != nil {
		cur, rerr := readUnitFileSnapshot(before.UnitFile)
		if rerr != nil {
			return tx.OpResult{Returncode: 1, Error: rerr.Error()}
		}
		if cur == nil || *cur != *before.FileContent {
			if _, werr := restoreUnitFile(before.UnitFile, *before.FileContent); werr != nil {
				return tx.OpResult{Returncode: 1, Error: werr.Error()}
			}
			// After a restore write, systemd's cache is stale; daemon-reload must precede verbs.
			dr := systemctlUser(ctx, "daemon-reload")
			agg.Stdout += fmt.Sprintf("[systemctl --user daemon-reload] rc=%d\n", dr.Returncode)
			if dr.Returncode != 0 || dr.Error != "" {
				agg.Returncode = 1
				agg.Error = fmt.Sprintf("daemon-reload 失败, 未施加恢复动词: %s", firstNonEmpty(dr.Error, dr.Stderr))
				agg.Stderr = dr.Stderr
				return agg
			}
		}
	}
	// Restore the enabled dimension (orthogonal to running state): target is the
	// Propose-time is-enabled observation. This is the #195 fix -- the older
	// implementation emitted inverse verbs only from active_state, so an
	// `desired_state=enabled` apply left the enable symlink while the
	// transaction still reported rolled_back.
	if ev, ok := serviceSetInverseEnabledVerbs[before.EnabledState]; ok {
		er := systemctlUser(ctx, ev, unit)
		agg.Stdout += fmt.Sprintf("[systemctl --user %s %s] rc=%d\n", ev, unit, er.Returncode)
		if er.Stderr != "" {
			agg.Stderr += er.Stderr + "\n"
		}
		if er.Returncode != 0 || er.Error != "" {
			// Do not return here: running state is an orthogonal restore action
			// that should still be attempted; failures in both dimensions stay in
			// OpResult (non-zero rc fails the whole step).
			agg.Returncode = 1
			agg.Error = fmt.Sprintf("恢复 enabled 维度失败(%s): %s", ev, firstNonEmpty(er.Error, er.Stderr))
		}
	} else {
		// Off-table value (including empty = unobserved/old log): emit no verb,
		// but record why -- silently skipping repeats #195's "reported rolled_back
		// without actually rolling back".
		agg.Stdout += fmt.Sprintf("enabled_state=%q 无恢复动词映射, 跳过 enabled 维度(尽力恢复语义)\n", before.EnabledState)
	}
	// Restore verb (running-state dimension): off-table states emit no verb, and the reason goes to OpResult.Stdout (best-effort restore).
	verb, ok := serviceSetInverseActiveVerbs[before.ActiveState]
	if !ok {
		agg.Stdout += fmt.Sprintf("active_state=%q 无恢复动词映射, 跳过 systemctl 动作(尽力恢复语义)", before.ActiveState)
		return agg
	}
	vr := systemctlUser(ctx, verb, unit)
	agg.Stdout += fmt.Sprintf("[systemctl --user %s %s] rc=%d\n", verb, unit, vr.Returncode)
	if vr.Stderr != "" {
		agg.Stderr += vr.Stderr + "\n"
	}
	if vr.Returncode != 0 || vr.Error != "" {
		agg.Returncode = 1
		msg := fmt.Sprintf("恢复动词 %s 失败: %s", verb, firstNonEmpty(vr.Error, vr.Stderr))
		if agg.Error != "" {
			agg.Error += "; " + msg
		} else {
			agg.Error = msg
		}
	}
	return agg
}
