package main

// commands.go -- orchestration of the six subcommands.
//
// Split of responsibility: this file only runs "parse -> call internal/tx and
// adapters -> stamp -> print"; lifecycle/log/rollback plans live in internal/tx,
// audit seeding in the SDK audit package, and the stamp chain in stamp.go.
// Every side effect is preceded by the id shape gate (wantIDArgs), so an
// invalid id never touches the log path.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/Daedalusys/daedalus-core/internal/tx"
)

// cmdBegin creates a new transaction (random id + proposed log), stamps the step-0 genesis begin audit, and prints tx_id.
func cmdBegin(stdout, stderr io.Writer) int {
	t, err := tx.Begin()
	if err != nil {
		return failRuntime(stdout, stderr, fmt.Sprintf("创建事务失败: %v", err))
	}
	// begin step 0: pass an empty prevHash; the SDK audit package seeds it under flock from the latest non-tx record hash.
	stampTx("begin", t.ID, 0, "", "success", nil)
	printJSON(stdout, beginDoc{TxID: t.ID})
	return exitOK
}

// cmdPropose appends one adapter step to a proposed transaction (snapshot only, no side effects) and stamps an outer audit entry with an empty TxID.
func cmdPropose(args []string, stdout, stderr io.Writer) int {
	args, unitDir, ok := extractUnitDir(args, stdout, stderr)
	if !ok {
		return exitUsage
	}
	args, policyDir, okp := extractPolicyDir(args, stdout, stderr)
	if !okp {
		return exitUsage
	}
	if len(args) != 3 {
		fmt.Fprint(stderr, usage())
		return exitUsage
	}
	id := args[0]
	if !txIDPattern.MatchString(id) {
		return failUsage(stdout, stderr, fmt.Sprintf("事务 ID 非法: %q (需匹配 ^[a-f0-9]{16}$)", id))
	}
	adapterName, rawArgs := args[1], args[2]

	var stepArgs json.RawMessage
	if !json.Valid([]byte(rawArgs)) {
		return failUsage(stdout, stderr, "args-json 不是合法 JSON")
	}
	stepArgs = json.RawMessage(rawArgs)

	a, ok2 := lookupAdapter(adapterName)
	if !ok2 {
		return failRuntime(stdout, stderr, fmt.Sprintf("未知适配器: %s", adapterName))
	}
	t, code, ok3 := mustLoad(id, stdout, stderr)
	if !ok3 {
		return code
	}
	ctx := withUnitDir(context.Background(), unitDir)
	ctx = withPolicyDir(ctx, policyDir)
	before, after, perr := a.Propose(ctx, stepArgs)
	if perr != nil {
		stampPlain("propose", id, "error")
		return failRuntime(stdout, stderr, fmt.Sprintf("propose 失败: %v", perr))
	}
	if err := t.Append(tx.Step{Adapter: adapterName, Args: stepArgs, BeforeState: before, AfterState: after}); err != nil {
		stampPlain("propose", id, "error")
		return failRuntime(stdout, stderr, fmt.Sprintf("追加步骤失败: %v", err))
	}
	stampPlain("propose", id, "success")
	printJSON(stdout, t)
	return exitOK
}

// cmdApply executes steps in order (proposed->applying->applied), stamping an
// ascending tx_apply transaction entry per step; any failure marks the tx
// failed, skips remaining steps, and exits 1. On success the rollback plan is
// persisted in the log.
func cmdApply(args []string, stdout, stderr io.Writer) int {
	args, unitDir, okf := extractUnitDir(args, stdout, stderr)
	if !okf {
		return exitUsage
	}
	args, policyDir, okp := extractPolicyDir(args, stdout, stderr)
	if !okp {
		return exitUsage
	}
	ctx := withUnitDir(context.Background(), unitDir)
	ctx = withPolicyDir(ctx, policyDir)
	id, code, ok := wantIDArgs(args, stdout, stderr)
	if !ok {
		return code
	}
	ctx = withTxID(ctx, id) // package.set Apply needs tx-id for sidecar addressing (transparent to service.set)
	t, code, ok := mustLoad(id, stdout, stderr)
	if !ok {
		return code
	}
	// Zero steps means propose never succeeded (begin creates proposed with
	// empty steps). Without this gate the loop would do nothing and MarkApplied
	// would disguise an empty transaction as a successful apply.
	if len(t.Steps) == 0 {
		return failRuntime(stdout, stderr,
			fmt.Sprintf("事务 %s 无步骤(propose 未成功), 拒绝 apply", id))
	}
	tail := scanTxTail(id)
	prev, nextStep := tail.prevHash, tail.maxStep+1

	if err := t.MarkApplying(); err != nil {
		return failRuntime(stdout, stderr, fmt.Sprintf("无法进入 applying: %v", err))
	}
	for i := range t.Steps {
		step := t.Steps[i]
		res := applyStep(ctx, step)
		t.Steps[i].OpResult = res
		failed := res.Returncode != 0 || res.Error != ""
		outcome := "success"
		if failed {
			outcome = "error"
		}
		h := stampTx("apply", id, nextStep, prev, outcome,
			map[string]any{"step": nextStep, "adapter": step.Adapter})
		if h != "" {
			prev = h // advance the chain tail only on successful write; after a lost write the next step links from the last written hash (step numbers may skip, the chain does not break)
		}
		nextStep++
		if failed {
			if err := t.MarkFailed(); err != nil {
				return failRuntime(stdout, stderr, fmt.Sprintf("标记 failed 失败: %v", err))
			}
			reason := res.Error
			if reason == "" {
				reason = fmt.Sprintf("步骤 %d(%s) returncode=%d", step.Index, step.Adapter, res.Returncode)
			}
			return failRuntime(stdout, stderr, fmt.Sprintf("步骤 %d(%s) 失败: %s", step.Index, step.Adapter, reason))
		}
	}
	if err := t.MarkApplied(); err != nil {
		return failRuntime(stdout, stderr, fmt.Sprintf("标记 applied 失败: %v", err))
	}
	printJSON(stdout, t)
	return exitOK
}

// cmdRollback applies rollback in reverse order, stamping a continuing
// tx_rollback entry per step.
//   - applied -> use the rollback plan in the log, then mark rolled_back;
//   - failed -> roll back only the successfully applied prefix (partial); the
//     failed state has no legal outgoing edge, so it stays failed;
//   - proposed -> exit 1 "nothing to rollback" (never applied).
func cmdRollback(args []string, stdout, stderr io.Writer) int {
	args, unitDir, okf := extractUnitDir(args, stdout, stderr)
	if !okf {
		return exitUsage
	}
	args, policyDir, okp := extractPolicyDir(args, stdout, stderr)
	if !okp {
		return exitUsage
	}
	ctx := withUnitDir(context.Background(), unitDir)
	ctx = withPolicyDir(ctx, policyDir)
	id, code, ok := wantIDArgs(args, stdout, stderr)
	if !ok {
		return code
	}
	ctx = withTxID(ctx, id) // same injection point as cmdApply (Rollback names the sidecar via the same channel)
	t, code, ok := mustLoad(id, stdout, stderr)
	if !ok {
		return code
	}
	var plan []tx.Step
	switch t.Status {
	case tx.StatusApplied:
		plan = t.RollbackPlan.Steps
	case tx.StatusFailed:
		if i := firstFailed(t.Steps); i >= 0 {
			plan = tx.BuildRollbackPlan(t.Steps[:i]).Steps
		}
	case tx.StatusProposed:
		return failRuntime(stdout, stderr, "nothing to rollback")
	case tx.StatusRolledBack:
		return failRuntime(stdout, stderr, "事务已回滚")
	default: // applying: mid-flight; refuse concurrent rollback (after a crash, resolve to failed first, then roll back)
		return failRuntime(stdout, stderr,
			"事务正在应用中, 无法回滚(若施加进程已崩溃, 用 daedalus-tx resolve <tx-id> 判定为 failed)")
	}

	tail := scanTxTail(id)
	prev, nextStep := tail.prevHash, tail.maxStep+1
	for _, step := range plan {
		res := rollbackStep(ctx, step)
		outcome := "success"
		if res.Returncode != 0 || res.Error != "" {
			outcome = "error"
		}
		h := stampTx("rollback", id, nextStep, prev, outcome,
			map[string]any{"step": nextStep, "adapter": step.Adapter})
		if h != "" {
			prev = h
		}
		nextStep++
	}
	if t.Status == tx.StatusApplied {
		if err := t.MarkRolledBack(); err != nil {
			return failRuntime(stdout, stderr, fmt.Sprintf("标记 rolled_back 失败: %v", err))
		}
	}
	printJSON(stdout, t)
	return exitOK
}

// cmdResolve is the crash-recovery path: if apply is hard-killed or loses power
// after MarkApplying but before MarkApplied/MarkFailed, the log stays in
// applying while the applying process is gone, and the state machine rejects
// re-applying (applying->applying is illegal) and rollback (applying has no edge
// to rolled_back). applying->failed is the only legal outgoing edge, and this
// command only performs that transition without rolling back: after a crash the
// per-step OpResult was never persisted (only updated in memory), so there is
// no way to tell which steps actually applied; the real execution trace exists
// only in the audit chain (tx_apply entries), and operators use status plus
// rollback (only the provable prefix) or start a new transaction.
//
// Race note: if the applying process is actually still alive, both processes
// hold a Load snapshot; the later writer hits a baseline mismatch
// (ErrConcurrentModify) under lock and exits 1 -- fail-closed: better a mutual
// error than letting a later writer overwrite an earlier writer at unknown
// progress.
// Stamps an outer audit entry with an empty TxID (resolve has no step semantics, like propose/status).
func cmdResolve(args []string, stdout, stderr io.Writer) int {
	id, code, ok := wantIDArgs(args, stdout, stderr)
	if !ok {
		return code
	}
	t, code, ok := mustLoad(id, stdout, stderr)
	if !ok {
		return code
	}
	if t.Status != tx.StatusApplying {
		stampPlain("resolve", id, "error")
		return failRuntime(stdout, stderr,
			fmt.Sprintf("resolve 仅适用于卡在 applying 的事务(当前 %s)", t.Status))
	}
	if err := t.MarkFailed(); err != nil {
		stampPlain("resolve", id, "error")
		return failRuntime(stdout, stderr, fmt.Sprintf("判定 failed 失败: %v", err))
	}
	stampPlain("resolve", id, "success")
	printJSON(stdout, t)
	return exitOK
}

// cmdStatus prints the full transaction log and stamps an outer status audit entry with an empty TxID.
func cmdStatus(args []string, stdout, stderr io.Writer) int {
	id, code, ok := wantIDArgs(args, stdout, stderr)
	if !ok {
		return code
	}
	t, code, ok := mustLoad(id, stdout, stderr)
	if !ok {
		return code
	}
	stampPlain("status", id, "success")
	printJSON(stdout, t)
	return exitOK
}

// mustLoad loads the log by id; not found -> "transaction <id> not found" (exit 1); other errors exit 1.
func mustLoad(id string, stdout, stderr io.Writer) (*tx.Transaction, int, bool) {
	t, err := tx.Load(id)
	if err != nil {
		if errors.Is(err, tx.ErrNotFound) {
			return nil, failRuntime(stdout, stderr, fmt.Sprintf("transaction %s not found", id)), false
		}
		return nil, failRuntime(stdout, stderr, fmt.Sprintf("载入事务 %s 失败: %v", id, err)), false
	}
	return t, exitOK, true
}

// firstFailed returns the index of the first failed step (with a BeforeState snapshot), or -1 if none (no step applied).
func firstFailed(steps []tx.Step) int {
	for i, s := range steps {
		if s.OpResult.Returncode != 0 || s.OpResult.Error != "" {
			return i
		}
	}
	return -1
}

// applyStep / rollbackStep are the narrow dispatch seams to adapters: a missing
// adapter is treated as a failed step (unknown adapter), so apply can honestly
// mark the transaction failed rather than panic. ctx carries the --unit-dir
// override (only service.set resolves paths from it; other adapters ignore it).
func applyStep(ctx context.Context, step tx.Step) tx.OpResult {
	a, ok := lookupAdapter(step.Adapter)
	if !ok {
		return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("未知适配器: %s", step.Adapter)}
	}
	return a.Apply(ctx, step)
}

func rollbackStep(ctx context.Context, step tx.Step) tx.OpResult {
	a, ok := lookupAdapter(step.Adapter)
	if !ok {
		return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("未知适配器: %s", step.Adapter)}
	}
	return a.Rollback(ctx, step)
}

// extractFlag extracts `--<flag> <value>` from propose/apply/rollback positional
// args: at most once, with a required non-empty following value, or a usage
// error (exit 2). Returns (remaining positional args, override value or "").
// When ok=false an error document has already been printed. name is the flag
// name including the -- prefix; missingMsg is the missing-value error message.
func extractFlag(args []string, name, missingMsg string, stdout, stderr io.Writer) ([]string, string, bool) {
	rest := make([]string, 0, len(args))
	val := ""
	for i := 0; i < len(args); i++ {
		if args[i] != name {
			rest = append(rest, args[i])
			continue
		}
		if val != "" {
			failUsage(stdout, stderr, name+" 至多出现一次")
			return nil, "", false
		}
		if i+1 >= len(args) || args[i+1] == "" {
			failUsage(stdout, stderr, missingMsg)
			return nil, "", false
		}
		val = args[i+1]
		i++
	}
	return rest, val, true
}

// extractUnitDir extracts `--unit-dir <path>` from propose/apply/rollback positional args (service.set resolution-dir override; other adapters ignore it).
func extractUnitDir(args []string, stdout, stderr io.Writer) ([]string, string, bool) {
	return extractFlag(args, "--unit-dir", "--unit-dir 需要跟随非空 <path> 参数", stdout, stderr)
}

// extractPolicyDir extracts `--policy-dir <path>` from propose/apply/rollback positional args (policy.set resolution-dir override; other adapters ignore it).
func extractPolicyDir(args []string, stdout, stderr io.Writer) ([]string, string, bool) {
	return extractFlag(args, "--policy-dir", "--policy-dir 需要跟随非空 <path> 参数", stdout, stderr)
}
