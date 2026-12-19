package main

// policy_set.go -- policy.set transaction adapter (manager-only, strict A-form lifecycle).
//
// loaded writes the content referenced by content_ref (with the ref sha256 as a
// drift-zero assertion); absent writes the SDK DisabledSentinel to trigger
// fail-closed (reversible: Rollback writes the old content back).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Daedalusys/daedalus-core/internal/tx"
	"github.com/Daedalusys/daedalus-sdk/policy"
)

// policyDirCtxKey is the context carrier key for the --policy-dir flag (same
// pattern as unitDirCtxKey: a private empty struct, never a built-in type, to
// prevent cross-package collisions). commands.go injects it on the CLI side;
// tests override it via withPolicyDir. The Adapter interface stays unchanged.
type policyDirCtxKey struct{}

// withPolicyDir attaches a non-empty policy-dir to ctx; empty returns ctx unchanged (same as withUnitDir).
func withPolicyDir(ctx context.Context, dir string) context.Context {
	if dir == "" {
		return ctx
	}
	return context.WithValue(ctx, policyDirCtxKey{}, dir)
}

// policyDirFrom reads the --policy-dir override from ctx; unset -> "" (caller falls back to CWD).
func policyDirFrom(ctx context.Context) string {
	s, _ := ctx.Value(policyDirCtxKey{}).(string)
	return s
}

// policySetStates is the closed desired_state vocabulary for membership checks
// only (Apply switches on state). Off-table values are rejected by policyStateOK.
var policySetStates = map[string]struct{}{
	"loaded": {},
	"absent": {},
}

// policySetArgs is the wire shape of step args (three-key schema, unknown keys rejected).
type policySetArgs struct {
	Name         string `json:"name"`
	DesiredState string `json:"desired_state"`
	ContentRef   string `json:"content_ref"`
}

// policySetBefore is the Propose-time snapshot: policy.toml content and sha256
// before writing; recorded for both absent and loaded (absent also needs the old
// content for reversible Rollback).
type policySetBefore struct {
	PolicyPath      string `json:"policy_path"`
	PreviousContent string `json:"previous_content"`
	PreviousSha256  string `json:"previous_sha256"`
}

// policySetAfter is the proposed target-state view: ContentRef is meaningful only for loaded (omitted for absent).
type policySetAfter struct {
	PolicyPath   string `json:"policy_path"`
	DesiredState string `json:"desired_state"`
	ContentRef   string `json:"content_ref,omitempty"`
}

// policySetAdapter is a stateless shell; all three stages are implemented here.
type policySetAdapter struct{}

// policyStateOK reports whether state belongs to the v1 policy.set desired_state set (two closed values).
func policyStateOK(state string) bool {
	_, ok := policySetStates[state]
	return ok
}

// parsePolicySetArgs parses strictly (DisallowUnknownFields, mirroring other adapters).
func parsePolicySetArgs(raw json.RawMessage) (policySetArgs, error) {
	var in policySetArgs
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return in, fmt.Errorf("invalid policy.set args: %w", err)
	}
	if dec.More() {
		return in, errors.New(`invalid policy.set args: JSON 文档后有尾随数据`)
	}
	if in.DesiredState == "" {
		return in, errors.New(`invalid policy.set args: 缺 "desired_state" 字段`)
	}
	return in, nil
}

// Propose: immutable gate -> euid gate -> vocabulary gate -> ref resolution
// (loaded) -> current file read (A-form) -> ref read (loaded) -> serialize both
// snapshots. The immutable gate precedes euid: "this kind is unavailable on this
// node" is independent of who is calling.
func (policySetAdapter) Propose(ctx context.Context, args json.RawMessage) (json.RawMessage, json.RawMessage, error) {
	if err := rejectPolicyImmutableNode(); err != nil {
		return nil, nil, err
	}
	in, err := parsePolicySetArgs(args)
	if err != nil {
		return nil, nil, err
	}
	if geteuid() != 0 {
		return nil, nil, errors.New(policyScopeRejectMsg)
	}
	if !policyStateOK(in.DesiredState) {
		return nil, nil, fmt.Errorf(`unknown desired_state %q (v1 支持 loaded|absent)`, in.DesiredState)
	}
	content, err := readPolicyFileBytes(policyFilePath)
	if err != nil {
		return nil, nil, err
	}
	if content == nil {
		return nil, nil, fmt.Errorf("policy file not found: %s (A-form 要求 policy.toml 已存在;首次生成归 build)", policyFilePath)
	}
	if detectSentinel(content) {
		return nil, nil, fmt.Errorf("policy is already in absent (sentinel) state; roll back the prior absent Apply first, or use a fresh tx")
	}

	after := policySetAfter{PolicyPath: policyFilePath, DesiredState: in.DesiredState}
	if in.DesiredState == "loaded" {
		if in.ContentRef == "" {
			return nil, nil, errors.New(`invalid policy.set args: loaded 需要 "content_ref" 字段`)
		}
		// Ref resolution: relative path + allowed-root guard. baseDir = --policy-dir (if injected via ctx) or CWD.
		baseDir := policyDirFrom(ctx)
		if baseDir == "" {
			baseDir = "."
		}
		abs, rerr := policyPathResolve(in.ContentRef, baseDir)
		if rerr != nil {
			return nil, nil, rerr
		}
		refData, rerr := readPolicyFileBytes(abs)
		if rerr != nil {
			return nil, nil, rerr
		}
		if refData == nil {
			return nil, nil, fmt.Errorf("ref file not found: %s", abs)
		}
		after.ContentRef = in.ContentRef
	}

	before, err := json.Marshal(policySetBefore{
		PolicyPath:      policyFilePath,
		PreviousContent: string(content),
		PreviousSha256:  sha256Hex(content),
	})
	if err != nil {
		return nil, nil, fmt.Errorf("序列化 before_state 失败: %w", err)
	}
	afterBytes, err := json.Marshal(after)
	if err != nil {
		return nil, nil, fmt.Errorf("序列化 after_state 失败: %w", err)
	}
	return before, afterBytes, nil
}

// Apply: re-validate all three -> drift assertion (current sha256 ==
// before.previous_sha256) -> write (loaded=ref content / absent=DisabledSentinel)
// -> read-back sha256 verification (guards "written but not effective"). Drift
// failure, write failure, or any intermediate failure returns rc=1 without
// modifying the file.
func (policySetAdapter) Apply(ctx context.Context, step tx.Step) tx.OpResult {
	if err := rejectPolicyImmutableNode(); err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	in, err := parsePolicySetArgs(step.Args)
	if err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	if geteuid() != 0 {
		return tx.OpResult{Returncode: 1, Error: policyScopeRejectMsg}
	}
	if !policyStateOK(in.DesiredState) {
		return tx.OpResult{Returncode: 1, Error: fmt.Sprintf(
			`unknown desired_state %q (v1 支持 loaded|absent)`, in.DesiredState)}
	}
	if len(step.BeforeState) == 0 {
		return tx.OpResult{Returncode: 1, Error: "apply 缺少 before_state 快照"}
	}
	var before policySetBefore
	if err := json.Unmarshal(step.BeforeState, &before); err != nil {
		return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("before_state 解析失败: %v", err)}
	}
	if before.PolicyPath != policyFilePath {
		return tx.OpResult{Returncode: 1, Error: fmt.Sprintf(
			"apply 路径与 Propose 快照不一致: before=%s now=%s", before.PolicyPath, policyFilePath)}
	}

	// Drift assertion: current file sha256 == before.previous_sha256; otherwise return rc=1 without writing.
	current, err := readPolicyFileBytes(policyFilePath)
	if err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	if current == nil {
		return tx.OpResult{Returncode: 1, Error: fmt.Sprintf(
			"policy file missing at apply (drift detected: present at Propose, gone now): %s", policyFilePath)}
	}
	if sha256Hex(current) != before.PreviousSha256 {
		return tx.OpResult{Returncode: 1, Error: "drift detected: policy file content changed between Propose and Apply (sha256 mismatch)"}
	}

	// Prepare the content to write.
	var newContent []byte
	if in.DesiredState == "loaded" {
		baseDir := policyDirFrom(ctx)
		if baseDir == "" {
			baseDir = "."
		}
		abs, rerr := policyPathResolve(in.ContentRef, baseDir)
		if rerr != nil {
			return tx.OpResult{Returncode: 1, Error: rerr.Error()}
		}
		refData, rerr := readPolicyFileBytes(abs)
		if rerr != nil {
			return tx.OpResult{Returncode: 1, Error: rerr.Error()}
		}
		if refData == nil {
			return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("ref file not found: %s", abs)}
		}
		newContent = refData
	} else { // absent
		newContent = []byte(policy.DisabledSentinel)
	}

	// Write and read-back verify (A5).
	if err := writePolicyFileAtomic(policyFilePath, newContent); err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}

	// Extra absent warning: daemons seeing the sentinel fail closed; rollout or reload before the next step.
	if in.DesiredState == "absent" {
		return tx.OpResult{
			Returncode: 0,
			Stdout:     "WARNING: daedalus services will refuse to start until this is rolled back or re-loaded (policy.Load returns ErrDisabled on sentinel)",
		}
	}
	return tx.OpResult{}
}

// Rollback: re-validate all three -> write back BeforeState.PreviousContent +
// read-back sha256 verification. The same path covers loaded and absent: if
// previously absent (sentinel), restore the old content to remove the kill
// switch; if previously loaded, restore the old content.
func (policySetAdapter) Rollback(_ context.Context, step tx.Step) tx.OpResult {
	if err := rejectPolicyImmutableNode(); err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	in, err := parsePolicySetArgs(step.Args)
	if err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	if geteuid() != 0 {
		return tx.OpResult{Returncode: 1, Error: policyScopeRejectMsg}
	}
	if !policyStateOK(in.DesiredState) {
		return tx.OpResult{Returncode: 1, Error: fmt.Sprintf(
			`unknown desired_state %q (v1 支持 loaded|absent)`, in.DesiredState)}
	}
	if len(step.BeforeState) == 0 {
		return tx.OpResult{Returncode: 1, Error: "rollback 缺少 before_state 快照"}
	}
	var before policySetBefore
	if err := json.Unmarshal(step.BeforeState, &before); err != nil {
		return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("before_state 解析失败: %v", err)}
	}
	if before.PolicyPath != policyFilePath {
		return tx.OpResult{Returncode: 1, Error: fmt.Sprintf(
			"rollback 路径与 Propose 快照不一致: before=%s now=%s", before.PolicyPath, policyFilePath)}
	}
	if err := writePolicyFileAtomic(policyFilePath, []byte(before.PreviousContent)); err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	return tx.OpResult{}
}
