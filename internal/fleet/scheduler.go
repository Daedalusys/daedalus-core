// scheduler.go dispatches cross-machine Plans.
//
// Dispatch is batch → machine → intent, bucketed by risk_class × N1/N2/N3:
// low-risk transient failures retry up to the policy limit; ANY high-risk
// failure pauses the whole batch immediately; any persistent failure marks the
// batch dirty and stops further progress. When a target node has no rollback
// point (snapshot capability NONE), high-risk intents are refused BEFORE dispatch.
package fleet

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/Daedalusys/daedalus-sdk/policy"
	agentv1 "github.com/Daedalusys/daedalus-sdk/proto/agent/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Daedalusys/daedalus-sdk/objectmodel"
)

const (
	// EnvClientCert / EnvClientKey / EnvCA are the path sources for control-plane
	// mTLS client credentials (the private key is only read from a path and is
	// never written into the registry).
	EnvClientCert = "DAEDALUS_FLEET_CLIENT_CERT"
	EnvClientKey  = "DAEDALUS_FLEET_CLIENT_KEY"
	EnvCA         = "DAEDALUS_FLEET_CA"

	// defaultCallTimeout is the fallback timeout for a single RPC.
	defaultCallTimeout = 60 * time.Second
	// snapshotCapNone is the proto enum name for "no rollback point" (stored as a string in node rows).
	snapshotCapNone = "SNAPSHOT_CAPABILITY_NONE"
	// snapshotCapUnspecified is the proto3 zero value. The proto explicitly
	// requires receivers to treat UNSPECIFIED as none.
	snapshotCapUnspecified = "SNAPSHOT_CAPABILITY_UNSPECIFIED"
)

// nodeHasRollbackPoint reports whether the node is CONFIRMED to have a rollback
// point. Only an explicit enum counts; empty / UNSPECIFIED / NONE are none —
// "unknown" must be treated as none, or the RF1 pre-dispatch refusal could be
// bypassed by missing information (the opposite of fail-closed).
func nodeHasRollbackPoint(n Node) bool {
	switch n.SnapshotCap {
	case "", snapshotCapNone, snapshotCapUnspecified:
		return false
	}
	return true
}

// intentHasRollbackPoint reports whether this intent has a committable restore
// path on this node.
//
// Agent nodes decide by kind using the same table as the agent's own admission
// (objectmodel.AdmitsHighRisk): file has a built-in single-file/directory copy
// independent of the host; package / service get rollback credentials the
// executor writes into the transaction AFTER apply (dnf history undo / apt
// before-state / unit snapshots), independent of host snapshot capability; other
// kinds have neither, so high-risk is not dispatched.
//
// Host snapshot capability (SnapshotCapability) does not participate in agent
// admission: it answers "how to restore files/volumes", not "can we undo a
// package install". Counting it would wrongly admit btrfs/LVM nodes and wrongly
// reject nodes with an intact credential mechanism — observed on a real machine
// (high-risk package always refused on agent nodes though the agent can accept it).
//
// Atomic nodes keep the host-snapshot decision; daedalus-tx handles their rollback.
func intentHasRollbackPoint(n Node, kind objectmodel.Kind) bool {
	if n.Kind == objectmodel.MachineKindAgent {
		return objectmodel.AdmitsHighRisk(kind)
	}
	return nodeHasRollbackPoint(n)
}

// normalizeSnapshotCap normalizes the proto enum into the control-plane string:
// UNSPECIFIED is stored as NONE (an explicit proto requirement), so "not
// probed" is never mistaken for "has a rollback point".
func normalizeSnapshotCap(cap agentv1.SnapshotCapability) string {
	if cap == agentv1.SnapshotCapability_SNAPSHOT_CAPABILITY_UNSPECIFIED {
		return snapshotCapNone
	}
	return cap.String()
}

// Outcome is the outcome bucket for one intent: N1 success / N2 transient failure / N3 persistent failure.
type Outcome int

const (
	OutcomeN1 Outcome = iota
	OutcomeN2
	OutcomeN3
	// OutcomeReRegister is a sentinel: the agent returned FailedPrecondition
	// (node_id rotation). It is neither transient (no blind retry) nor persistent
	// (should not immediately mark dirty).
	OutcomeReRegister Outcome = 3
)

// String returns the stable bucket vocabulary (for the stdout JSON contract).
func (o Outcome) String() string {
	switch o {
	case OutcomeN1:
		return "success"
	case OutcomeN2:
		return "transient"
	case OutcomeN3:
		return "persistent"
	case OutcomeReRegister:
		return "re_register"
	}
	return "unknown"
}

// ClassifyApply maps an ApplyIntent result into the three buckets. Pure
// function: no network, no logging. A missing result (neither response nor
// error) is never retried and always becomes N3.
func ClassifyApply(resp *agentv1.ApplyIntentResponse, err error) Outcome {
	if err != nil {
		switch status.Code(err) {
		case codes.Unavailable, codes.DeadlineExceeded, codes.Aborted:
			return OutcomeN2
		case codes.FailedPrecondition:
			return OutcomeReRegister
		default:
			return OutcomeN3
		}
	}
	if resp == nil {
		return OutcomeN3
	}
	switch resp.GetResult() {
	case agentv1.ApplyIntentResult_APPLY_INTENT_RESULT_SUCCESS:
		return OutcomeN1
	case agentv1.ApplyIntentResult_APPLY_INTENT_RESULT_TRANSIENT_FAILURE:
		return OutcomeN2
	default:
		// Refusals (no rollback point / policy denial), persistent failures, and UNSPECIFIED all map to N3.
		return OutcomeN3
	}
}

// StepResult is the landing record for one (intent, node). NodeKind / IntentKind
// are persisted with the record: the control plane recomputes recovery clues
// from node shape + intent kind, and the read side must not guess from tx_id alone.
type StepResult struct {
	NodeID     string
	IntentID   string
	NodeKind   objectmodel.MachineKind
	IntentKind string
	Outcome    Outcome
	Result     agentv1.ApplyIntentResult
	TxID       string
	Message    string
}

// PlanRun is the complete record of one Plan execution.
type PlanRun struct {
	Plan      objectmodel.Plan
	Batches   []Batch
	Results   []StepResult
	Status    objectmodel.PlanStatus
	StoppedAt *Batch
}

// DispatchTarget is the full context of one dispatch.
type DispatchTarget struct {
	Plan    objectmodel.Plan
	Machine objectmodel.Machine
	Node    Node
	Intent  objectmodel.Intent
	Index   int
}

// Scheduler drives one Plan. Dispatch / Register / Now are injection seams:
// production uses the real mTLS client and system clock; tests inject fakes to
// assert "how many dispatches" or even "none".
type Scheduler struct {
	Registry    *Registry
	RetryMax    int
	CallTimeout time.Duration
	Now         func() time.Time
	Dispatch    func(ctx context.Context, t DispatchTarget) (StepResult, error)
	// Register fetches the authoritative node row after rotation and refreshes the
	// registry; nil means "no re-register channel", so rotation is a persistent failure.
	Register func(ctx context.Context, t DispatchTarget) (Node, error)

	// HeartbeatTimeout is the liveness pre-check timeout, taken from
	// policy.toml [fleet].heartbeat_timeout_seconds. It applies only to one
	// Heartbeat round trip and never to work RPCs: installing a kernel package can
	// legitimately take minutes, so using the heartbeat budget for ApplyIntent
	// would kill real installs (the work RPC fallback remains CallTimeout).
	HeartbeatTimeout time.Duration
	// Probe is a liveness pre-check before dispatch (production: dialHeartbeat).
	// nil means "no probe channel, skip the pre-check" — callers constructing
	// &Scheduler{...} directly (existing tests) keep old behavior without changing
	// assertions.
	Probe func(ctx context.Context, t DispatchTarget) error

	// Policy is the risk decision table source (the stricter of the decision and the intent declaration wins).
	Policy *policy.Policy
	// dial is the base credential config for production dispatch; Addr is overridden per target node.
	dial DialConfig
}

// NewScheduler assembles the production scheduler: the retry limit and risk
// decision table come from pol, credential paths from the environment
// (DAEDALUS_FLEET_CLIENT_CERT / _KEY / DAEDALUS_FLEET_CA).
func NewScheduler(r *Registry, pol *policy.Policy) *Scheduler {
	s := &Scheduler{
		Registry:         r,
		RetryMax:         RetryMax(pol),
		CallTimeout:      defaultCallTimeout,
		HeartbeatTimeout: heartbeatTimeoutFromPolicy(pol),
		Now:              time.Now,
		Policy:           pol,
		dial:             DialConfigFromEnv(),
	}
	s.Dispatch = s.dialDispatch
	s.Register = s.dialRegister
	s.Probe = s.dialHeartbeat
	return s
}

// heartbeatTimeoutFromPolicy takes [fleet].heartbeat_timeout_seconds as the
// liveness pre-check timeout. Policy validation forces the key positive; the
// defaultCallTimeout fallback only guards a directly constructed &Scheduler{...}
// (zero value / nil policy), not production semantics.
func heartbeatTimeoutFromPolicy(pol *policy.Policy) time.Duration {
	if pol == nil || pol.Fleet.HeartbeatTimeoutSeconds <= 0 {
		return defaultCallTimeout
	}
	return time.Duration(pol.Fleet.HeartbeatTimeoutSeconds) * time.Second
}

// DialConfigFromEnv assembles a base DialConfig from environment variables
// (the caller overrides Addr per node).
func DialConfigFromEnv() DialConfig {
	return DialConfig{
		CertPath:    os.Getenv(EnvClientCert),
		KeyPath:     os.Getenv(EnvClientKey),
		CAPath:      os.Getenv(EnvCA),
		CallTimeout: defaultCallTimeout,
	}
}

// Run executes one Plan. Any parameter/precondition failure (Plan validation,
// nodes registered, blast-radius conservation) returns an error directly — no
// machine has been touched yet and no dirty state exists.
func (s *Scheduler) Run(ctx context.Context, plan objectmodel.Plan) (*PlanRun, error) {
	if err := plan.Validate(); err != nil {
		return nil, fmt.Errorf("fleet: Plan 未通过校验,整批不启动: %w", err)
	}

	// Read the registry once for the whole batch: a single List (whole-table read +
	// fold observation sidecar), instead of one read per machine — in a 200-machine
	// batch that would be 200 full table reads.
	machines := make(map[string]objectmodel.Machine, len(plan.Machines))
	nodes := make(map[string]Node, len(plan.Machines))
	all, err := s.Registry.List()
	if err != nil {
		return nil, fmt.Errorf("fleet: 读取注册表失败: %w", err)
	}
	byID := make(map[string]Node, len(all))
	for _, n := range all {
		byID[n.NodeID] = n
	}
	for _, m := range plan.Machines {
		n, ok := byID[m.MachineID]
		if !ok {
			return nil, fmt.Errorf("fleet: 节点 %s 未注册", m.MachineID)
		}
		machines[m.MachineID] = m
		nodes[m.MachineID] = n
	}

	// Blast-radius conservation: the recomputed value must match the human-reviewed
	// declaration, otherwise the machine set was altered.
	computed := ComputeBlastRadius(plan.Intents, plan.Machines)
	if computed.Count != plan.BlastRadius.Count {
		return nil, fmt.Errorf("fleet: blast_radius.count 与目标机数不一致(got %d, want %d),拒绝整批", plan.BlastRadius.Count, computed.Count)
	}
	if computed.MaxRisk != plan.BlastRadius.MaxRisk {
		return nil, fmt.Errorf("fleet: blast_radius.max_risk 与 intents 实际最大风险不一致(got %q, want %q),拒绝整批", plan.BlastRadius.MaxRisk, computed.MaxRisk)
	}

	batches, err := SplitBatches(plan.Machines, plan.Batching)
	if err != nil {
		return nil, err
	}

	run := &PlanRun{Plan: plan, Batches: batches}
	for bi := range batches {
		batch := batches[bi]
		dirty := false
		for _, nodeID := range batch.NodeIDs {
			for i, intent := range plan.Intents {
				res := s.runOne(ctx, DispatchTarget{
					Plan:    plan,
					Machine: machines[nodeID],
					Node:    nodes[nodeID],
					Intent:  intent,
					Index:   i,
				}, all)
				run.Results = append(run.Results, res)
				if res.Outcome == OutcomeN3 {
					dirty = true
					break
				}
			}
			if dirty {
				break
			}
		}
		if dirty {
			run.Status = objectmodel.PlanStatusDirty
			if bi+1 < len(batches) {
				next := batches[bi+1]
				run.StoppedAt = &next
			}
			return run, nil
		}
	}
	run.Status = objectmodel.PlanStatusComplete
	return run, nil
}

// refusalMessage explains why this high-risk intent is not dispatched, stating
// only facts the node actually has — the old output always prefixed the constant
// snapshotCapNone to the self-reported value ("capability=NONE/\"RSYNC_TARGET\""
// in one sentence), making readers think there was no rollback point when the
// real reason is that this kind has no restore path (daedalus-core#131).
func refusalMessage(n Node, kind objectmodel.Kind) string {
	if n.Kind == objectmodel.MachineKindAgent {
		return fmt.Sprintf("节点 %s 无回滚点(agent 节点:%s 类变更既无内建回滚点、执行器也不产回滚凭据;自报 snapshot capability=%q):high-risk intent 拒绝下发——无回滚点 ≠ 可继续",
			n.NodeID, kind, n.SnapshotCap)
	}
	return fmt.Sprintf("节点 %s 无回滚点(未确证宿主快照能力,自报 snapshot capability=%q):high-risk intent 拒绝下发——无回滚点 ≠ 可继续",
		n.NodeID, n.SnapshotCap)
}

// runOne dispatches one intent and decides retry/pause by bucket; it always
// returns a StepResult. all is the pre-batch identity-table snapshot Run read
// (observation sidecar not yet folded): hot-path last_seen refreshes use it
// instead of replaying the whole identity table each time.
func (s *Scheduler) runOne(ctx context.Context, t DispatchTarget, all []Node) StepResult {
	risk := s.effectiveRisk(t.Intent)

	// High-risk intent targeting a node with no (or unconfirmed) rollback point: not even an RPC is sent.
	if risk == objectmodel.RiskClassHigh && !intentHasRollbackPoint(t.Node, t.Intent.Kind) {
		return s.fill(t, StepResult{
			Outcome: OutcomeN3,
			Result:  agentv1.ApplyIntentResult_APPLY_INTENT_RESULT_REFUSED_SNAPSHOT_CAPABILITY_NONE,
			Message: refusalMessage(t.Node, t.Intent.Kind),
		})
	}

	// Liveness pre-check: dead / hung nodes are classified persistent failure by the
	// heartbeat budget before any work RPC, instead of waiting on the work RPC
	// fallback timeout. This must stay AFTER the refusal check above — high-risk
	// intents without a rollback point send no RPC at all, so if the probe ran
	// first a dead node would spend a heartbeat timeout being probed and then be
	// judged "no rollback point", masking the real error reason.
	// Probe==nil means no probe channel (callers constructing &Scheduler{...} directly); skip.
	if s.Probe != nil {
		if err := s.Probe(ctx, t); err != nil {
			return s.fill(t, StepResult{
				Outcome: OutcomeN3,
				Result:  agentv1.ApplyIntentResult_APPLY_INTENT_RESULT_PERSISTENT_FAILURE,
				Message: fmt.Sprintf("fleet: 节点 %s 心跳预检失败(时限 %s):判持久失败,未下发工作 RPC: %v",
					t.Node.NodeID, s.heartbeatTimeout(), err),
			})
		}
	}

	// Only low-risk intents auto-retry (any high-risk failure pauses immediately).
	retriesLeft := 0
	if risk == objectmodel.RiskClassLow {
		retriesLeft = s.RetryMax
	}
	reRegistered := false

	for {
		_ = s.markSeenKnown(t.Node.NodeID, all)
		res, err := s.Dispatch(ctx, t)
		_ = s.markSeenKnown(t.Node.NodeID, all)
		if err != nil {
			return s.fill(t, StepResult{Outcome: OutcomeN3, Message: fmt.Sprintf("fleet: 下发失败: %v", err)})
		}
		res = s.fill(t, res)

		switch res.Outcome {
		case OutcomeN1:
			return res
		case OutcomeReRegister:
			if reRegistered {
				res.Outcome = OutcomeN3
				res.Message = "fleet: re-register 后 node_id 仍不匹配,判持久失败"
				return res
			}
			// Retry once only, and do not consume the RetryMax retry budget.
			reRegistered = true
			fresh, rerr := s.reRegister(ctx, t)
			if rerr != nil {
				res.Outcome = OutcomeN3
				res.Message = fmt.Sprintf("fleet: re-register 失败,判持久失败: %v", rerr)
				return res
			}
			t.Node = fresh
			// The rotated new id is not yet in the batch-start snapshot: append it so
			// compaction does not drop the observation just written for it (the
			// observation value itself may be lost; identity is unaffected).
			all = append(append([]Node(nil), all...), fresh)
		case OutcomeN2:
			if retriesLeft > 0 {
				retriesLeft--
				continue
			}
			// Retries exhausted (or high-risk not allowed to retry) → promote to persistent failure.
			res.Outcome = OutcomeN3
			return res
		default:
			return res
		}
	}
}

// reRegister handles node_id rotation: fetch the authoritative node row, remove
// the old row, and write the new one.
func (s *Scheduler) reRegister(ctx context.Context, t DispatchTarget) (Node, error) {
	if s.Register == nil {
		return Node{}, fmt.Errorf("fleet: 未装配 re-register 通道")
	}
	fresh, err := s.Register(ctx, t)
	if err != nil {
		return Node{}, err
	}
	if fresh.NodeID == "" {
		return Node{}, fmt.Errorf("fleet: re-register 返回空 node_id")
	}
	if fresh.NodeID != t.Node.NodeID {
		if err := s.Registry.Delete(t.Node.NodeID); err != nil {
			return Node{}, err
		}
	}
	if err := s.Registry.Put(fresh); err != nil {
		return Node{}, err
	}
	return fresh, nil
}

// effectiveRisk is the intent's effective risk: the stricter of the policy
// table and the intent declaration — human review may mark low explicitly high,
// but a table high cannot be downgraded by declaration.
func (s *Scheduler) effectiveRisk(in objectmodel.Intent) objectmodel.RiskClass {
	if in.RiskClass == objectmodel.RiskClassHigh {
		return objectmodel.RiskClassHigh
	}
	if ClassifyIntent(s.Policy, adapterKind(in.Kind), in.Target) == objectmodel.RiskClassHigh {
		return objectmodel.RiskClassHigh
	}
	return objectmodel.RiskClassLow
}

// adapterKind maps a resource kind to its daedalus-tx adapter name for risk-table
// matching; other kinds pass through and fail closed to high in ClassifyIntent.
func adapterKind(k objectmodel.Kind) string {
	switch k {
	case objectmodel.KindPackage, objectmodel.KindService, objectmodel.KindFile:
		return string(k) + ".set"
	}
	return string(k)
}

// fill populates StepResult identity fields: NodeID is the current node (possibly
// rotated by re-register), IntentID is always <plan_id>/<machine_id>/<intent
// index>. NodeKind comes from the registry's node shape (target declaration is
// untrusted) and IntentKind is the raw wire value (same as agent-side dispatch).
func (s *Scheduler) fill(t DispatchTarget, res StepResult) StepResult {
	res.NodeID = t.Node.NodeID
	res.IntentID = intentID(t)
	res.NodeKind = t.Node.Kind
	res.IntentKind = string(t.Intent.Kind)
	return res
}

// intentID is the stable intent identifier: the agent writes it back into audit
// verbatim, so it must be reproducible.
func intentID(t DispatchTarget) string {
	return fmt.Sprintf("%s/%s/%d", t.Plan.ID, t.Machine.MachineID, t.Index)
}

// markSeenKnown refreshes the node's last_seen. Observation is best-effort:
// refresh failure does not block dispatch. The caller (Run) already read the
// whole identity table during validation and confirmed the target is registered,
// so this appends the observation only without replaying the whole table
// (otherwise one Plan does 2n full table reads, quadratic — issue #184).
func (s *Scheduler) markSeenKnown(nodeID string, all []Node) error {
	now := s.Now
	if now == nil {
		now = time.Now
	}
	return s.Registry.markSeenKnown(nodeID, now().Unix(), all)
}

// callContext bounds one RPC with a timeout.
func (s *Scheduler) callContext(ctx context.Context) (context.Context, context.CancelFunc) {
	timeout := s.CallTimeout
	if timeout <= 0 {
		timeout = defaultCallTimeout
	}
	return context.WithTimeout(ctx, timeout)
}

// dialDispatch is the production dispatch: Dial → ApplyIntent → bucket. One RPC
// carries one intent only (the agent transaction channel has a single entry).
func (s *Scheduler) dialDispatch(ctx context.Context, t DispatchTarget) (StepResult, error) {
	cfg := s.dial
	cfg.Addr = t.Node.Addr
	cfg.CallTimeout = s.CallTimeout

	client, closer, err := Dial(ctx, cfg)
	if err != nil {
		return StepResult{}, err
	}
	defer func() { _ = closer() }()

	callCtx, cancel := s.callContext(ctx)
	defer cancel()

	resp, err := client.ApplyIntent(callCtx, &agentv1.ApplyIntentRequest{
		IntentId:  intentID(t),
		Kind:      string(t.Intent.Kind),
		Target:    t.Intent.Target,
		SpecJson:  string(t.Intent.Spec),
		RiskClass: riskClassToProto(s.effectiveRisk(t.Intent)),
	})
	out := ClassifyApply(resp, err)

	res := StepResult{Outcome: out}
	switch {
	case resp != nil:
		res.Result = resp.GetResult()
		res.TxID = resp.GetTxId()
		res.Message = resp.GetErrorMessage()
	case err != nil:
		res.Message = err.Error()
	}
	return res, nil
}

// dialRegister is the production re-register: re-handshake for the authoritative
// node row, keeping local self-reported fields (agent_id / address / distro…) and
// accepting only control-plane-authoritative node_id and snapshot capability.
func (s *Scheduler) dialRegister(ctx context.Context, t DispatchTarget) (Node, error) {
	cfg := s.dial
	cfg.Addr = t.Node.Addr
	cfg.CallTimeout = s.CallTimeout

	client, closer, err := Dial(ctx, cfg)
	if err != nil {
		return Node{}, err
	}
	defer func() { _ = closer() }()

	callCtx, cancel := s.callContext(ctx)
	defer cancel()

	resp, err := client.Register(callCtx, &agentv1.RegisterRequest{
		AgentId:         t.Node.AgentID,
		AgentVersion:    t.Node.AgentVersion,
		CertFingerprint: t.Node.CertFingerprint,
	})
	if err != nil {
		return Node{}, err
	}
	if resp.GetNodeId() == "" {
		return Node{}, fmt.Errorf("fleet: Register 未返回 node_id")
	}

	fresh := t.Node
	fresh.NodeID = resp.GetNodeId()
	// Capability comes from THIS response only (no optimistic stale value): absent → UNSPECIFIED → stored as NONE.
	fresh.SnapshotCap = normalizeSnapshotCap(resp.GetSnapshotCapability())
	return fresh, nil
}

// riskClassToProto maps the risk vocabulary to the proto enum (off-table values
// fall to UNSPECIFIED, handled by the agent side using policy defaults).
func riskClassToProto(r objectmodel.RiskClass) agentv1.RiskClass {
	switch r {
	case objectmodel.RiskClassLow:
		return agentv1.RiskClass_RISK_CLASS_LOW
	case objectmodel.RiskClassHigh:
		return agentv1.RiskClass_RISK_CLASS_HIGH
	}
	return agentv1.RiskClass_RISK_CLASS_UNSPECIFIED
}
