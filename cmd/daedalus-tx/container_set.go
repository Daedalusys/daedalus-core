package main

// container_set.go -- container.set transaction adapter (rootless podman lifecycle).
//
// desired_state is frozen to present|absent|started|stopped; present/started/
// stopped require the container to exist (absent allows it to be missing and is
// idempotent). For absent: rm --force when present; when absent, Apply treats
// the target state as already reached and returns no-op rc=0 (idempotent;
// fixed 2026-12-18: unconditional rm failed with rc!=0 when the container was
// gone, after human approval had already been consumed). absent is not
// reversible (no run-spec remains after podman rm to recreate it). euid==0 is
// rejected: only the current user's rootless domain is managed. Shared /
// rootful containers use quadlet + service.set, not this adapter.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Daedalusys/daedalus-core/internal/tx"
)

// containerScopeRejectMsg is the euid==0 rejection shared by all three stages;
// strings are pinned verbatim (tests and AGENTS.md reference the quadlet +
// service.set path for shared containers).
const containerScopeRejectMsg = "container.set requires rootless (euid=0 indicates rootful path; use quadlet + service.set for rootful containers)"

// containerSetVerbs is the frozen A-form mapping from desired_state to podman
// subcommand: present maps to an empty verb (no-op), absent=rm, started=start,
// stopped=stop. Values outside the table are rejected by containerStateOK
// before containerSetArgs parsing and early in Propose, same as package.set /
// task.set.
var containerSetVerbs = map[string]string{
	"present": "",
	"absent":  "rm",
	"started": "start",
	"stopped": "stop",
}

// containerSetInverseVerbs defines restore semantics: before.StateRunning=true
// (string "true") -> start; =false ("false") -> stop; missing -> no-op with a
// stdout reason (mirrors task.set).
var containerSetInverseVerbs = map[string]string{
	"true":  "start",
	"false": "stop",
}

// containerSetArgs is the wire shape of step args (two-key schema, unknown fields rejected).
type containerSetArgs struct {
	Name         string `json:"name"`
	DesiredState string `json:"desired_state"`
}

// containerSetBefore is the before-snapshot taken in Propose:
//   - ContainerName is always present;
//   - ContainerID / StateRunning / Image / Status are all omitted on the
//     idempotent absent path (omitempty);
//   - all fields are populated when the container exists.
type containerSetBefore struct {
	ContainerName string `json:"container_name"`
	ContainerID   string `json:"container_id,omitempty"`
	StateRunning  *bool  `json:"state_running,omitempty"`
	Image         string `json:"image,omitempty"`
	Status        string `json:"status,omitempty"`
}

// containerSetAfter is the proposed target-state view: verb is the podman subcommand or empty (present).
type containerSetAfter struct {
	Container    string `json:"container"`
	DesiredState string `json:"desired_state"`
	Verb         string `json:"verb,omitempty"`
}

// containerSetAdapter is a stateless shell (all three stages live in this file).
type containerSetAdapter struct{}

// containerStateOK reports whether state belongs to the v1 container.set desired_state set (four closed A-form values).
func containerStateOK(state string) bool {
	_, ok := containerSetVerbs[state]
	return ok
}

// parseContainerSetArgs parses strictly (DisallowUnknownFields, mirroring parseServiceSetArgs).
func parseContainerSetArgs(raw json.RawMessage) (containerSetArgs, error) {
	var in containerSetArgs
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return in, fmt.Errorf("invalid container.set args: %w", err)
	}
	if dec.More() {
		return in, errors.New(`invalid container.set args: JSON 文档后有尾随数据`)
	}
	if in.DesiredState == "" {
		return in, errors.New(`invalid container.set args: 缺 "desired_state" 字段`)
	}
	return in, nil
}

// Propose (stages a-c): triple re-validation -> euid gate -> verb table gate ->
// name gate -> observeContainerState -> fail-closed branch on existence x
// desired_state -> serialize both snapshots.
func (containerSetAdapter) Propose(ctx context.Context, args json.RawMessage) (json.RawMessage, json.RawMessage, error) {
	in, err := parseContainerSetArgs(args)
	if err != nil {
		return nil, nil, err
	}
	// euid gate (euid==0 means rootful; this kind is rootless-only).
	if geteuid() == 0 {
		return nil, nil, errors.New(containerScopeRejectMsg)
	}
	if !containerStateOK(in.DesiredState) {
		return nil, nil, fmt.Errorf(`unknown desired_state %q (v1 支持 present|absent|started|stopped)`, in.DesiredState)
	}
	if err := podmanNameGate(in.Name); err != nil {
		return nil, nil, err
	}
	running, id, image, status, exists, err := observeContainerState(ctx, in.Name)
	if err != nil {
		return nil, nil, err
	}
	if !exists {
		if in.DesiredState != "absent" {
			// present/started/stopped reject a missing container (A-form strict).
			return nil, nil, fmt.Errorf("container %q not found; create out of v1 scope", in.Name)
		}
		// absent + missing -> idempotent (snapshot has only the name).
		before, _ := json.Marshal(containerSetBefore{ContainerName: in.Name})
		after, _ := json.Marshal(containerSetAfter{
			Container:    in.Name,
			DesiredState: in.DesiredState,
			Verb:         containerSetVerbs[in.DesiredState],
		})
		return before, after, nil
	}
	// When present, all four states pass Propose; StateRunning records true/false via pointer.
	before, err := json.Marshal(containerSetBefore{
		ContainerName: in.Name,
		ContainerID:   id,
		StateRunning:  &running,
		Image:         image,
		Status:        status,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("序列化 before_state 失败: %w", err)
	}
	after, err := json.Marshal(containerSetAfter{
		Container:    in.Name,
		DesiredState: in.DesiredState,
		Verb:         containerSetVerbs[in.DesiredState],
	})
	if err != nil {
		return nil, nil, fmt.Errorf("序列化 after_state 失败: %w", err)
	}
	return before, after, nil
}

// Apply re-validates args / name / euid / verb table, then routes on desired_state:
//   - present: second inspect confirms it still exists (defense in depth);
//     present -> rc=0 no-op; missing -> rc=1.
//   - absent: second inspect decides existence; missing -> rc=0 no-op;
//     present -> podman rm --force with rc passed through.
//   - started: if before.StateRunning==false -> podman start; already running -> no-op.
//   - stopped: if before.StateRunning==true -> podman stop; already stopped -> no-op.
//
// default is unreachable (the verb table gate already rejected it); fallback returns rc=1.
func (containerSetAdapter) Apply(ctx context.Context, step tx.Step) tx.OpResult {
	in, err := parseContainerSetArgs(step.Args)
	if err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	if geteuid() == 0 {
		return tx.OpResult{Returncode: 1, Error: containerScopeRejectMsg}
	}
	if !containerStateOK(in.DesiredState) {
		return tx.OpResult{Returncode: 1, Error: fmt.Sprintf(
			`unknown desired_state %q (v1 支持 present|absent|started|stopped)`, in.DesiredState)}
	}
	if err := podmanNameGate(in.Name); err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}

	switch in.DesiredState {
	case "present":
		_, _, _, _, exists, err := observeContainerState(ctx, in.Name)
		if err != nil {
			return tx.OpResult{Returncode: 1, Error: err.Error()}
		}
		if !exists {
			return tx.OpResult{Returncode: 1, Error: fmt.Sprintf(
				"container %q not found at apply (present assert)", in.Name)}
		}
		return tx.OpResult{}

	case "absent":
		// Idempotent fulfillment: missing container means the target state is
		// already reached, so make no change and return rc=0. Observe at Apply
		// time, not the Propose snapshot: the container may have been removed
		// (rm would fail) or created (must be removed) in between. Same
		// observation rule as the present branch (defense in depth).
		_, _, _, _, exists, err := observeContainerState(ctx, in.Name)
		if err != nil {
			// Broken podman is not a missing container: fail-closed, allow no removal.
			return tx.OpResult{Returncode: 1, Error: err.Error()}
		}
		if !exists {
			return tx.OpResult{} // no-op: target state already reached
		}
		res := podmanExec(ctx, "rm", "--force", in.Name)
		if res.Returncode != 0 && res.Error == "" {
			res.Error = fmt.Sprintf("podman rm --force %s 失败: rc=%d %s", in.Name, res.Returncode, res.Stderr)
		}
		return res

	case "started", "stopped":
		// started/stopped need before.StateRunning to decide whether this is a no-op.
		var before containerSetBefore
		if len(step.BeforeState) == 0 {
			return tx.OpResult{Returncode: 1, Error: "apply 缺少 before_state 快照"}
		}
		if err := json.Unmarshal(step.BeforeState, &before); err != nil {
			return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("before_state 解析失败: %v", err)}
		}
		if before.StateRunning == nil {
			return tx.OpResult{Returncode: 1, Error: fmt.Sprintf(
				"apply %s 需要 before.state_running, 但快照未记录", in.DesiredState)}
		}
		wantRunning := in.DesiredState == "started"
		if *before.StateRunning == wantRunning {
			return tx.OpResult{} // already in target state, no-op
		}
		verb := containerSetVerbs[in.DesiredState]
		res := podmanExec(ctx, verb, in.Name)
		if res.Returncode != 0 && res.Error == "" {
			res.Error = fmt.Sprintf("podman %s %s 失败: rc=%d %s", verb, in.Name, res.Returncode, res.Stderr)
		}
		return res
	}
	return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("unknown desired_state %q", in.DesiredState)}
}

// Rollback re-validates all three checks, parses the snapshot, handles the G8
// one-way absent branch, then restores running state:
//   - absent path (ContainerID empty in snapshot, meaning absent at Propose):
//     returns rc=0 with a stdout note and does not invoke podman (one-way
//     irreversible; only B-form can recreate).
//   - before.StateRunning == nil: returns rc=0 with a stdout reason
//     ("state unknown, skip restore verb").
//   - before.StateRunning known: mapped to start/stop by
//     containerSetInverseVerbs, invokes podman, and passes rc through.
func (containerSetAdapter) Rollback(ctx context.Context, step tx.Step) tx.OpResult {
	in, err := parseContainerSetArgs(step.Args)
	if err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	if geteuid() == 0 {
		return tx.OpResult{Returncode: 1, Error: containerScopeRejectMsg}
	}
	if !containerStateOK(in.DesiredState) {
		return tx.OpResult{Returncode: 1, Error: fmt.Sprintf(
			`unknown desired_state %q (v1 支持 present|absent|started|stopped)`, in.DesiredState)}
	}
	if err := podmanNameGate(in.Name); err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	if len(step.BeforeState) == 0 {
		return tx.OpResult{Returncode: 1, Error: "rollback 缺少 before_state 快照"}
	}
	var before containerSetBefore
	if err := json.Unmarshal(step.BeforeState, &before); err != nil {
		return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("before_state 解析失败: %v", err)}
	}

	// (G8) absent path is one-way irreversible regardless of before details.
	// After Apply's rm --force the container is gone from Daedalus's view;
	// recreation needs a run-spec, which is out of v1 scope (B-form plan).
	// Return rc=0 with a stdout note and do not invoke podman. Idempotent absent
	// (container missing at Propose) also takes this path (empty snapshot
	// fields, no distinction needed).
	if in.DesiredState == "absent" {
		return tx.OpResult{Returncode: 0, Stdout: fmt.Sprintf(
			"container %q was removed; recreation requires run-spec not in v1 scope",
			in.Name)}
	}
	// Missing before.StateRunning (should not happen; defensive): skip the verb.
	if before.StateRunning == nil {
		return tx.OpResult{Returncode: 0, Stdout: fmt.Sprintf(
			"container %q present state unknown (no StateRunning snapshot); skip restore verb",
			in.Name)}
	}
	key := fmt.Sprintf("%t", *before.StateRunning)
	verb, ok := containerSetInverseVerbs[key]
	if !ok {
		return tx.OpResult{Returncode: 1, Error: fmt.Sprintf(
			"unexpected StateRunning 序列化值 %q, 不在 inverse 词表", key)}
	}
	res := podmanExec(ctx, verb, in.Name)
	if res.Returncode != 0 && res.Error == "" {
		res.Error = fmt.Sprintf("podman %s %s 失败: rc=%d %s", verb, in.Name, res.Returncode, res.Stderr)
	}
	return res
}
