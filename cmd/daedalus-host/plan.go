// cmdPlan implements plan submit / plan status / plan advance -- the control plane's only cross-machine entry point.
//
// Exit codes: 0 submitted and execution finished (state is in the JSON; complete/dirty both count as "submitted"),
// 1 runtime failure, 2 usage error.
//
// Recovery boundary: proto v1 has only five RPCs and **no** rollback RPC; rollback is local
// (spec §7.3 C1). So of the three post-pause human-review paths, skip / force are implemented
// by the control plane, while roll back only **renders** each successful node's local
// `daedalus-tx rollback <tx_id>` command for a human to run -- the control plane never
// executes remote rollbacks.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Daedalusys/daedalus-core/internal/fleet"
	"github.com/Daedalusys/daedalus-sdk/audit"
	"github.com/Daedalusys/daedalus-sdk/objectmodel"
	"github.com/Daedalusys/daedalus-sdk/policy"
)

const (
	// planRecordFile is the run record filename (same root as nodes.jsonl, append-only).
	planRecordFile = "plans.jsonl"
	// planRunTimeout is the fallback timeout for overall submit/advance execution.
	planRunTimeout = 10 * time.Minute
	// planUsage is the usage text for the plan subcommand.
	planUsage = "usage: daedalus-host plan submit <plan.json> [--max-downtime <dur>]\n" +
		"       daedalus-host plan status <plan-id>\n" +
		"       daedalus-host plan advance <plan-id> (--skip <node-id> | --force)"
)

// planStatusOutput is the stdout contract for plan submit/status/advance (single-line
// JSON; field names are the wire shape consumers parse literally).
type planStatusOutput struct {
	PlanID   string         `json:"plan_id"`
	Status   string         `json:"status"`
	MaxRisk  string         `json:"max_risk"`
	Batches  []fleet.Batch  `json:"batches"`
	Results  []planResult   `json:"results"`
	Recovery []planRecovery `json:"recovery"`
}

// planResult is the landing record for one (intent, node). NodeKind / IntentKind are
// the basis for recovery hints: node shape decides the restore method (agent side has
// no daedalus-tx), intent kind decides which recovery action to give. Old records
// missing these two fields read as empty values and recovery hints fall back to the
// previous behavior.
type planResult struct {
	NodeID     string `json:"node_id"`
	IntentID   string `json:"intent_id"`
	NodeKind   string `json:"node_kind"`
	IntentKind string `json:"intent_kind"`
	Outcome    string `json:"outcome"`
	Result     string `json:"result"`
	TxID       string `json:"tx_id"`
	Message    string `json:"message"`
}

// planRecovery is a local recovery hint when dirty (the control plane does not execute it).
type planRecovery struct {
	NodeID  string `json:"node_id"`
	TxID    string `json:"tx_id"`
	Command string `json:"command"`
}

// planRecord is one line of plans.jsonl: full Plan (needed for continuation) + the outward shape of that run.
type planRecord struct {
	Plan objectmodel.Plan `json:"plan"`
	Run  planStatusOutput `json:"run"`
}

// fleetFlags is the minimal flag-parse result for control-plane subcommands.
type fleetFlags struct {
	strs  map[string]string
	bools map[string]bool
	rest  []string
}

// parseFleetFlags parses control-plane subcommand args: supports `--name value` and
// `--name=value` appearing **before or after positional args** (usage pins shapes like
// `<addr> --agent-id <id>`, and the standard library flag stops at the first positional,
// so it cannot be used). Unknown flags are always rejected.
func parseFleetFlags(args []string, strNames, boolNames []string) (fleetFlags, error) {
	isStr := make(map[string]bool, len(strNames))
	for _, n := range strNames {
		isStr[n] = true
	}
	isBool := make(map[string]bool, len(boolNames))
	for _, n := range boolNames {
		isBool[n] = true
	}

	f := fleetFlags{strs: map[string]string{}, bools: map[string]bool{}}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "--") {
			f.rest = append(f.rest, arg)
			continue
		}
		name, val, hasVal := strings.TrimPrefix(arg, "--"), "", false
		if k, v, ok := strings.Cut(name, "="); ok {
			name, val, hasVal = k, v, true
		}
		switch {
		case isBool[name]:
			if hasVal {
				return f, fmt.Errorf("--%s 不接受取值", name)
			}
			f.bools[name] = true
		case isStr[name]:
			if !hasVal {
				if i+1 >= len(args) {
					return f, fmt.Errorf("--%s 需要取值", name)
				}
				i++
				val = args[i]
			}
			f.strs[name] = val
		default:
			return f, fmt.Errorf("未知旗标 %q", arg)
		}
	}
	return f, nil
}

// cmdPlan dispatches plan subcommands.
func cmdPlan(stdout, stderr io.Writer, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, planUsage)
		return exitUsage
	}
	switch args[0] {
	case "submit":
		return cmdPlanSubmit(stdout, stderr, args[1:])
	case "status":
		return cmdPlanStatus(stdout, stderr, args[1:])
	case "advance":
		return cmdPlanAdvance(stdout, stderr, args[1:])
	default:
		fmt.Fprintf(stderr, "daedalus-host plan: 未知子命令 %q\n\n", args[0])
		fmt.Fprintln(stderr, planUsage)
		return exitUsage
	}
}

// cmdPlanSubmit reads Plan JSON -> validates -> executes -> persists run record -> prints status shape.
func cmdPlanSubmit(stdout, stderr io.Writer, args []string) int {
	f, err := parseFleetFlags(args, []string{"max-downtime"}, nil)
	if err != nil {
		fmt.Fprintf(stderr, "daedalus-host plan submit: %v\n", err)
		return exitUsage
	}
	if len(f.rest) != 1 {
		fmt.Fprintln(stderr, "usage: daedalus-host plan submit <plan.json> [--max-downtime <dur>]")
		return exitUsage
	}
	path := f.rest[0]
	var maxDowntime time.Duration
	if raw, ok := f.strs["max-downtime"]; ok {
		d, err := time.ParseDuration(raw)
		if err != nil {
			fmt.Fprintf(stderr, "daedalus-host plan submit: --max-downtime %q 不是合法时长: %v\n", raw, err)
			return exitUsage
		}
		maxDowntime = d
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(stderr, "daedalus-host plan submit: 读取 %s 失败: %v\n", path, err)
		return exitUsage
	}
	var plan objectmodel.Plan
	if err := json.Unmarshal(raw, &plan); err != nil {
		fmt.Fprintf(stderr, "daedalus-host plan submit: %s 不是合法 Plan JSON: %v\n", path, err)
		return exitUsage
	}
	if maxDowntime > 0 {
		plan.BlastRadius.MaxDowntime = maxDowntime
	}
	if err := plan.Validate(); err != nil {
		fmt.Fprintf(stderr, "daedalus-host plan submit: %v\n", err)
		return exitUsage
	}

	reg, err := fleet.OpenRegistry()
	if err != nil {
		fmt.Fprintln(stderr, "plan submit:", err)
		return exitRuntime
	}
	pol, err := policy.LoadOrDefault()
	if err != nil {
		fmt.Fprintln(stderr, "plan submit:", err)
		return exitRuntime
	}
	ctx, cancel := planCtx()
	defer cancel()
	run, err := fleet.NewScheduler(reg, pol).Run(ctx, plan)
	if err != nil {
		fmt.Fprintln(stderr, "plan submit:", err)
		return exitRuntime
	}
	out := renderRun(run)
	if err := appendPlanRecord(reg.Root(), planRecord{Plan: plan, Run: out}); err != nil {
		fmt.Fprintln(stderr, "plan submit: 落运行记录失败:", err)
		return exitRuntime
	}
	fmt.Fprintln(stdout, mustJSON(out))
	controlPlaneAudit("host_plan_submit", map[string]string{"plan_id": plan.ID, "status": out.Status}, exitOK)
	return exitOK
}

// cmdPlanStatus prints the latest run for this plan-id (append-only: the last line is the latest state).
func cmdPlanStatus(stdout, stderr io.Writer, args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, "usage: daedalus-host plan status <plan-id>")
		return exitUsage
	}
	planID := args[0]
	reg, err := fleet.OpenRegistry()
	if err != nil {
		fmt.Fprintln(stderr, "plan status:", err)
		return exitRuntime
	}
	rec, found, err := lastPlanRecord(reg.Root(), planID)
	if err != nil {
		fmt.Fprintln(stderr, "plan status:", err)
		return exitRuntime
	}
	if !found {
		// Unknown plan-id is a runtime failure (1), not a usage error (2).
		fmt.Fprintf(stderr, "daedalus-host plan status: 未知 plan-id %s\n", planID)
		controlPlaneAudit("host_plan_status", map[string]string{"plan_id": planID}, exitRuntime)
		return exitRuntime
	}
	// recovery is a derived field: recomputed on read so whichever side wrote the record yields the same contract.
	rec.Run.Recovery = recoveryFor(rec.Run.Status, rec.Run.Results)
	rec.Run.normalize()
	fmt.Fprintln(stdout, mustJSON(rec.Run))
	controlPlaneAudit("host_plan_status", map[string]string{"plan_id": planID, "status": rec.Run.Status}, exitOK)
	return exitOK
}

// cmdPlanAdvance is the spec §4.3 human-in-the-loop recovery: --skip accepts a node's
// persistent failure and removes it from pending batches; --force removes no node and
// forces continuation. Both are valid only for dirty/paused plans.
func cmdPlanAdvance(stdout, stderr io.Writer, args []string) int {
	f, err := parseFleetFlags(args, []string{"skip"}, []string{"force"})
	if err != nil {
		fmt.Fprintf(stderr, "daedalus-host plan advance: %v\n", err)
		return exitUsage
	}
	skip, force := f.strs["skip"], f.bools["force"]
	if len(f.rest) != 1 || ((skip == "") == !force) {
		fmt.Fprintln(stderr, "usage: daedalus-host plan advance <plan-id> (--skip <node-id> | --force)")
		return exitUsage
	}
	planID := f.rest[0]

	reg, err := fleet.OpenRegistry()
	if err != nil {
		fmt.Fprintln(stderr, "plan advance:", err)
		return exitRuntime
	}
	prev, found, err := lastPlanRecord(reg.Root(), planID)
	if err != nil {
		fmt.Fprintln(stderr, "plan advance:", err)
		return exitRuntime
	}
	if !found {
		fmt.Fprintf(stderr, "daedalus-host plan advance: 未知 plan-id %s\n", planID)
		return exitRuntime
	}
	if prev.Run.Status != string(objectmodel.PlanStatusDirty) && prev.Run.Status != string(objectmodel.PlanStatusPaused) {
		// A non-dirty/paused Plan needs no human intervention: reject instead of "just run it again".
		fmt.Fprintf(stderr, "daedalus-host plan advance: plan %s 当前 status=%s,只有 dirty/paused 才需要人介入\n",
			planID, prev.Run.Status)
		controlPlaneAudit("host_plan_advance", map[string]string{"plan_id": planID, "status": prev.Run.Status}, exitUsage)
		return exitUsage
	}

	merged := prev.Run
	if skip != "" {
		if !isPlanMachine(prev.Plan, skip) {
			fmt.Fprintf(stderr, "daedalus-host plan advance: --skip %s 不在该 Plan 的目标机里\n", skip)
			return exitUsage
		}
	}
	merged.Results = markSkippedResults(merged.Results, skip)

	pending := planPendingMachines(prev.Plan, merged.Results)
	if skip != "" {
		pending = removeMachine(pending, skip)
	}

	if len(pending) == 0 {
		if planAllSettled(prev.Plan, merged.Results) {
			merged.Status = string(objectmodel.PlanStatusComplete)
		}
		merged.Batches = []fleet.Batch{}
		merged.Recovery = recoveryFor(merged.Status, merged.Results)
	} else {
		next := prev.Plan
		next.Machines = pending
		next.BlastRadius = fleet.ComputeBlastRadius(next.Intents, pending)
		next.BlastRadius.MaxDowntime = prev.Plan.BlastRadius.MaxDowntime
		next.Status = ""
		if err := next.Validate(); err != nil {
			fmt.Fprintf(stderr, "daedalus-host plan advance: 续跑子 Plan 不合法: %v\n", err)
			return exitUsage
		}
		pol, err := policy.LoadOrDefault()
		if err != nil {
			fmt.Fprintln(stderr, "plan advance:", err)
			return exitRuntime
		}
		ctx, cancel := planCtx()
		defer cancel()
		run, err := fleet.NewScheduler(reg, pol).Run(ctx, next)
		if err != nil {
			fmt.Fprintln(stderr, "plan advance:", err)
			return exitRuntime
		}
		nextOut := renderRun(run)
		// Only when the sub-run is clean and the whole Plan has settled does it count as complete; machines still partial/unrun keep it dirty.
		if nextOut.Status == string(objectmodel.PlanStatusComplete) && planAllSettled(prev.Plan, append(merged.Results, nextOut.Results...)) {
			merged.Status = string(objectmodel.PlanStatusComplete)
		} else {
			merged.Status = string(objectmodel.PlanStatusDirty)
		}
		merged.Batches = nextOut.Batches
		merged.Results = append(merged.Results, nextOut.Results...)
		merged.Recovery = recoveryFor(merged.Status, merged.Results)
	}

	if err := appendPlanRecord(reg.Root(), planRecord{Plan: prev.Plan, Run: merged}); err != nil {
		fmt.Fprintln(stderr, "plan advance: 落运行记录失败:", err)
		return exitRuntime
	}
	merged.Recovery = recoveryFor(merged.Status, merged.Results)
	merged.normalize()
	fmt.Fprintln(stdout, mustJSON(merged))
	controlPlaneAudit("host_plan_advance", map[string]string{"plan_id": planID, "status": merged.Status}, exitOK)
	return exitOK
}

// renderRun renders one run into the stdout contract; empty sets are always [] rather than null (downstream consumes arrays).
func renderRun(run *fleet.PlanRun) planStatusOutput {
	out := planStatusOutput{
		PlanID:  run.Plan.ID,
		Status:  string(run.Status),
		MaxRisk: string(run.Plan.MaxRisk()),
		Batches: run.Batches,
		Results: []planResult{},
	}
	if out.Batches == nil {
		out.Batches = []fleet.Batch{}
	}
	for _, res := range run.Results {
		out.Results = append(out.Results, planResult{
			NodeID:     res.NodeID,
			IntentID:   res.IntentID,
			NodeKind:   string(res.NodeKind),
			IntentKind: res.IntentKind,
			Outcome:    res.Outcome.String(),
			Result:     protoResultWord(res.Result),
			TxID:       res.TxID,
			Message:    res.Message,
		})
	}
	out.Recovery = recoveryFor(out.Status, out.Results)
	out.normalize()
	return out
}

// normalize normalizes empty collections to [] (downstream consumes arrays: null breaks jq and shell scripts).
func (o *planStatusOutput) normalize() {
	if o.Batches == nil {
		o.Batches = []fleet.Batch{}
	}
	if o.Results == nil {
		o.Results = []planResult{}
	}
	if o.Recovery == nil {
		o.Recovery = []planRecovery{}
	}
}

// markSkippedResults marks all results under that node as accepted by a human.
func markSkippedResults(results []planResult, nodeID string) []planResult {
	if nodeID == "" {
		return results
	}
	out := make([]planResult, 0, len(results))
	for _, r := range results {
		if r.NodeID == nodeID && !strings.HasPrefix(r.Message, "skipped-by-human:") {
			r.Message = "skipped-by-human: " + r.Message
		}
		out = append(out, r)
	}
	return out
}

// machineOfIntentID extracts the machine segment from intent_id (<plan_id>/<machine_id>/<intent index>).
// It uses intent_id rather than the result's node_id because node_id rotates after re-register,
// while machine_id in intent_id is always the original value from the Plan.
func machineOfIntentID(intentID string) string {
	parts := strings.Split(intentID, "/")
	if len(parts) < 3 {
		return ""
	}
	return parts[len(parts)-2]
}

// planPendingMachines returns target machines with **no successful landing yet** (preserving Plan order).
//
// Partially successful machines **do not enter** the pending set: objectmodel.Plan's intents apply to
// all target machines and cannot rerun just one, so rerunning the whole machine reapplies already
// successful intents (duplicate side effects + duplicate intent_id). Such machines must be finished
// by an explicit human skip or local rollback.
func planPendingMachines(plan objectmodel.Plan, results []planResult) []objectmodel.Machine {
	successBy := make(map[string]int, len(plan.Machines))
	for _, r := range results {
		if r.Outcome == fleet.OutcomeN1.String() {
			successBy[machineOfIntentID(r.IntentID)]++
		}
	}
	out := []objectmodel.Machine{}
	for _, m := range plan.Machines {
		if successBy[m.MachineID] == 0 {
			out = append(out, m)
		}
	}
	return out
}

// planAllSettled reports every target machine is "settled": all intents succeeded, or that
// machine's results were explicitly accepted by a human (skipped-by-human). Any machine neither
// finished nor accepted -> not settled.
func planAllSettled(plan objectmodel.Plan, results []planResult) bool {
	successes := make(map[string]int, len(plan.Machines))
	accepted := make(map[string]bool, len(plan.Machines))
	for _, r := range results {
		machine := machineOfIntentID(r.IntentID)
		if r.Outcome == fleet.OutcomeN1.String() {
			successes[machine]++
		}
		if strings.HasPrefix(r.Message, "skipped-by-human:") {
			accepted[machine] = true
		}
	}
	for _, m := range plan.Machines {
		if successes[m.MachineID] >= len(plan.Intents) || accepted[m.MachineID] {
			continue
		}
		return false
	}
	return true
}

// removeMachine removes one machine from the list (unchanged when absent).
func removeMachine(machines []objectmodel.Machine, nodeID string) []objectmodel.Machine {
	out := make([]objectmodel.Machine, 0, len(machines))
	for _, m := range machines {
		if m.MachineID == nodeID {
			continue
		}
		out = append(out, m)
	}
	return out
}

// isPlanMachine reports whether node_id is one of the Plan's target machines.
func isPlanMachine(plan objectmodel.Plan, nodeID string) bool {
	for _, m := range plan.Machines {
		if m.MachineID == nodeID {
			return true
		}
	}
	return false
}

// planCtx applies a fallback timeout to one Plan execution; callers must defer cancel.
func planCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), planRunTimeout)
}

// appendPlanRecord appends one run record line (append-only: each human intervention leaves one line).
func appendPlanRecord(root string, rec planRecord) error {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(root, planRecordFile), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		return err
	}
	return f.Sync()
}

// lastPlanRecord takes the last line for this plan-id (latest state); a missing file means "never submitted".
func lastPlanRecord(root, planID string) (planRecord, bool, error) {
	f, err := os.Open(filepath.Join(root, planRecordFile))
	if err != nil {
		if os.IsNotExist(err) {
			return planRecord{}, false, nil
		}
		return planRecord{}, false, err
	}
	defer f.Close()

	var last planRecord
	found := false
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec planRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			// A corrupted run record is fail-closed: a partial record must not be treated as the latest state.
			return planRecord{}, false, fmt.Errorf("运行记录行损坏: %w", err)
		}
		if rec.Plan.ID == planID {
			last = rec
			found = true
		}
	}
	if err := sc.Err(); err != nil {
		return planRecord{}, false, err
	}
	return last, found, nil
}

// mustJSON renders single-line JSON (all fields are serializable; failure is an impossible programming error).
func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf(`{"error":%q}`, err.Error())
	}
	return string(b)
}

// controlPlaneAudit writes one control-plane audit entry: same hash chain as hostAudit,
// with args using plan/node semantic keys (dir/id is the plugin-host shape and does not
// apply to the control plane).
func controlPlaneAudit(tool string, fields map[string]string, code int) {
	outcome := "success"
	switch code {
	case exitRuntime:
		outcome = "error"
	case exitUsage:
		outcome = "denied"
	}
	argsJSON := marshalArgs(fields)
	v, err := audit.ParseValue(string(argsJSON))
	if err != nil {
		v = audit.NewString(string(argsJSON))
	}
	_, _ = audit.LogAudit(audit.Entry{
		Identity: hostIdentity,
		Tool:     tool,
		Args:     v,
		Outcome:  outcome,
	})
}
