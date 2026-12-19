// Package integration_test fleet scale leg (issue #156): turns spec G1's
// "P0.5 control-plane scale verification of 200 nodes" from a doc promise into repeatable evidence.
//
// Construction: start 200 in-process loopback listeners + real mutual-TLS gRPC stubs sharing one server
// cert (no per-machine certs -- this measures control-plane scale behavior, not per-machine identity); node rows are
// seeded directly with reg.Put instead of RegisterNode (which needs a live agent).
//
// Zero production code changes: fleet.NewScheduler(reg, pol).Run is already the whole required
// interface; this file only observes its behavior.
package integration_test

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	agentv1 "github.com/Daedalusys/daedalus-sdk/proto/agent/v1"

	"github.com/Daedalusys/daedalus-core/internal/fleet"
	"github.com/Daedalusys/daedalus-sdk/objectmodel"
	"github.com/Daedalusys/daedalus-sdk/policy"
)

// TestFleetScale_200Nodes_AllSucceed is the #156 trunk: 200 fake agents, 1 low-risk
// package.set, count size=50 -> 4 batches -> all land.
//
// Assertions in three layers: correct results (200 entries, each with tx_id, status=complete),
// actually sent (each machine exactly 1 ApplyIntent), and quantifiable numbers (elapsed time and JSON bytes logged).
func TestFleetScale_200Nodes_AllSucceed(t *testing.T) {
	n := scaleN(t)
	pki := newScalePKI(t)
	reg, err := fleet.OpenRegistry()
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}

	agents, addrs := startScaleAgents(t, pki, n)
	registerScaleNodes(t, reg, addrs)

	plan := scalePlan(t, n, objectmodel.BatchingCount, 50, objectmodel.KindPackage, objectmodel.RiskClassLow)
	start := time.Now()
	run, err := fleet.NewScheduler(reg, policy.Default()).Run(context.Background(), plan)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if run.Status != objectmodel.PlanStatusComplete {
		t.Fatalf("status = %v, want complete", run.Status)
	}
	if len(run.Results) != n {
		t.Fatalf("results = %d, want %d", len(run.Results), n)
	}
	for _, r := range run.Results {
		if r.TxID == "" {
			t.Fatalf("结果缺 tx_id: %+v", r)
		}
	}
	wantBatches := (n + 49) / 50
	if len(run.Batches) != wantBatches {
		t.Fatalf("batches = %d, want %d", len(run.Batches), wantBatches)
	}
	// The "order" meaning of count strategy is **preserve machine order** (unlike importance's regrouped ordering):
	// batch 0 must be the first 50 machines of the table (all of them when fewer than 50), in original order.
	wantFirst := 50
	if n < wantFirst {
		wantFirst = n
	}
	for i, id := range run.Batches[0].NodeIDs {
		if want := machineID(i); id != want {
			t.Fatalf("count 批序被打乱:批 0 第 %d 项 = %s, want %s", i, id, want)
		}
	}
	if got := len(run.Batches[0].NodeIDs); got != wantFirst {
		t.Fatalf("批 0 = %d 台, want %d", got, wantFirst)
	}
	for i, ag := range agents {
		if got := ag.calls.Load(); got != 1 {
			t.Fatalf("第 %d 台收到 %d 次 ApplyIntent, want 1", i, got)
		}
	}
	js, err := json.Marshal(run)
	if err != nil {
		t.Fatalf("序列化 PlanRun: %v", err)
	}
	t.Logf("SCALE %d 节点:耗时 %s,返回 JSON %d 字节,批次 %d,结果 %d 条",
		n, elapsed.Round(time.Millisecond), len(js), len(run.Batches), len(run.Results))
}

// TestFleetScale_ImportanceOrdering pins batch order: under importance strategy, supported machines
// must come before experimental -- the control plane does "what it is confident about first", landing the smaller-failure batch first.
//
// The machine table deliberately puts experimental in the **first half**, so "batch[0] all supported" cannot hold
// by luck of source order: only real regrouping by support_level passes.
func TestFleetScale_ImportanceOrdering(t *testing.T) {
	n := scaleN(t)
	if n < 4 {
		t.Skipf("importance 用例需要至少 4 台机器,当前 DAEDALUS_SCALE_N=%d", n)
	}
	pki := newScalePKI(t)
	reg, err := fleet.OpenRegistry()
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	agents, addrs := startScaleAgents(t, pki, n)
	registerScaleNodes(t, reg, addrs)

	plan := scalePlan(t, n, objectmodel.BatchingImportance, 0, objectmodel.KindPackage, objectmodel.RiskClassLow)
	half := n / 2
	for i := range plan.Machines {
		if i < half {
			plan.Machines[i].SupportLevel = objectmodel.SupportLevelExperimental
		}
	}
	if err := plan.Validate(); err != nil {
		t.Fatalf("改完 support_level 后 Plan 未通过校验: %v", err)
	}

	run, err := fleet.NewScheduler(reg, policy.Default()).Run(context.Background(), plan)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if run.Status != objectmodel.PlanStatusComplete {
		t.Fatalf("status = %v, want complete", run.Status)
	}
	if len(run.Batches) != 2 {
		t.Fatalf("batches = %d, want 2(supported 一批 + experimental 一批)", len(run.Batches))
	}

	// Compute each machine's support_level from the Plan table, then check batch membership.
	levels := make(map[string]objectmodel.SupportLevel, n)
	for _, m := range plan.Machines {
		levels[m.MachineID] = m.SupportLevel
	}
	for _, id := range run.Batches[0].NodeIDs {
		if levels[id] != objectmodel.SupportLevelSupported {
			t.Fatalf("第 0 批出现了 %s(support_level=%s):supported 必须先跑", id, levels[id])
		}
	}
	for _, id := range run.Batches[1].NodeIDs {
		if levels[id] != objectmodel.SupportLevelExperimental {
			t.Fatalf("第 1 批出现了 %s(support_level=%s):experimental 只能在后", id, levels[id])
		}
	}
	if got := len(run.Batches[0].NodeIDs) + len(run.Batches[1].NodeIDs); got != n {
		t.Fatalf("两批合计 %d 台, want %d(每台必须恰好出现一次)", got, n)
	}

	// Both batches were really dispatched: batch order is not an illusion of running only one tier.
	for i, ag := range agents {
		if got := ag.calls.Load(); got != 1 {
			t.Fatalf("第 %d 台收到 %d 次 ApplyIntent, want 1", i, got)
		}
	}
	t.Logf("IMPORTANCE %d 节点:批 0(supported)=%d 台,批 1(experimental)=%d 台",
		n, len(run.Batches[0].NodeIDs), len(run.Batches[1].NodeIDs))
}

// TestFleetScale_UnreachableNodeDirtiesAndStops pins "stop": machine 60 is unreachable
// (count size=50 -> it is in batch 2).
//
//   - the first two batches run (each machine before it gets 1 call);
//   - that batch turns entirely dirty, status dirty, StoppedAt points at the next batch;
//   - **no machine after it runs**: call counts stay 0 for the rest of that batch and later batches
//     -- this is the "stop" criterion; asserting StoppedAt non-nil proves nothing.
func TestFleetScale_UnreachableNodeDirtiesAndStops(t *testing.T) {
	n := scaleN(t)
	pki := newScalePKI(t)
	reg, err := fleet.OpenRegistry()
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	agents, addrs := startScaleAgents(t, pki, n)
	deadIdx := scaleIndex(n, 60)
	if deadIdx+1 >= n {
		t.Skipf("需要死节点之后还有机器,当前 DAEDALUS_SCALE_N=%d", n)
	}
	// Start all agents first, then take the dead port: no new listener allocations/releases happen after this.
	addrs[deadIdx] = deadAddr(t)
	registerScaleNodes(t, reg, addrs)

	plan := scalePlan(t, n, objectmodel.BatchingCount, 50, objectmodel.KindPackage, objectmodel.RiskClassLow)
	start := time.Now()
	run, err := fleet.NewScheduler(reg, policy.Default()).Run(context.Background(), plan)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if run.Status != objectmodel.PlanStatusDirty {
		t.Fatalf("status = %v, want dirty", run.Status)
	}
	if run.StoppedAt == nil {
		t.Fatal("StoppedAt 为空:整批 dirty 时必须指向没跑的那一批")
	}

	// Before the dead node: exactly 1 call each (low-risk retry targets the dead node itself, never its neighbors).
	for i := 0; i < deadIdx; i++ {
		if got := agents[i].calls.Load(); got != 1 {
			t.Fatalf("第 %d 台收到 %d 次 ApplyIntent, want 1", i, got)
		}
	}
	// After the dead node (rest of batch + later batches): not called once.
	for i := deadIdx + 1; i < n; i++ {
		if got := agents[i].calls.Load(); got != 0 {
			t.Fatalf("第 %d 台在脏批之后仍收到 %d 次 ApplyIntent, want 0(停手不彻底)", i, got)
		}
	}
	// Results should only contain the dead node and everything before it.
	if got, want := len(run.Results), deadIdx+1; got != want {
		t.Fatalf("results = %d, want %d(只跑到死节点为止)", got, want)
	}
	res, ok := resultFor(run, machineID(deadIdx))
	if !ok {
		t.Fatalf("结果里没有死节点 %s 的记录", machineID(deadIdx))
	}
	if res.Outcome.String() != "persistent" {
		t.Fatalf("死节点 outcome = %s, want persistent", res.Outcome)
	}
	if res.Message == "" {
		t.Fatal("死节点的结果没有失败原因")
	}

	t.Logf("UNREACHABLE %d 节点:第 %d 台不可达,耗时 %s,已跑 %d 台,停在第 %d 批",
		n, deadIdx, elapsed.Round(time.Millisecond), len(run.Results), run.StoppedAt.Index)
}

// TestFleetScale_TransientRetryOnlyFailedMachine is the literal criterion for spec G9 "only transient
// failures of low-risk operations may auto-retry": machine 137 returns Unavailable twice, succeeds the third time.
//
// The criterion must be **counts**: it receives 3 ApplyIntent calls, the other 199 get 1 each. Checking only final
// status=complete would hide both "everything retried" and "the wrong machine retried" defects.
func TestFleetScale_TransientRetryOnlyFailedMachine(t *testing.T) {
	n := scaleN(t)
	pki := newScalePKI(t)
	reg, err := fleet.OpenRegistry()
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	agents, addrs := startScaleAgents(t, pki, n)
	retryIdx := scaleIndex(n, 137)
	if n < 2 {
		t.Skipf("需要至少 2 台机器,当前 DAEDALUS_SCALE_N=%d", n)
	}
	// First two calls fail transiently, third succeeds: retry budget (policy transient_retry_max=3) is enough.
	agents[retryIdx].failFirstN.Store(2)
	registerScaleNodes(t, reg, addrs)

	plan := scalePlan(t, n, objectmodel.BatchingCount, 50, objectmodel.KindPackage, objectmodel.RiskClassLow)
	start := time.Now()
	run, err := fleet.NewScheduler(reg, policy.Default()).Run(context.Background(), plan)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if run.Status != objectmodel.PlanStatusComplete {
		t.Fatalf("status = %v, want complete", run.Status)
	}
	if got := len(run.Results); got != n {
		t.Fatalf("results = %d, want %d", got, n)
	}
	// Core assertion: only that machine retried, and exactly 2 retries (3 calls total).
	if got := agents[retryIdx].calls.Load(); got != 3 {
		t.Fatalf("第 %d 台收到 %d 次 ApplyIntent, want 3(1 次首发 + 2 次重试)", retryIdx, got)
	}
	for i, ag := range agents {
		if i == retryIdx {
			continue
		}
		if got := ag.calls.Load(); got != 1 {
			t.Fatalf("第 %d 台收到 %d 次 ApplyIntent, want 1(不许被连坐重试)", i, got)
		}
	}
	res, ok := resultFor(run, machineID(retryIdx))
	if !ok {
		t.Fatalf("结果里没有第 %d 台的记录", retryIdx)
	}
	if res.Outcome.String() != "success" {
		t.Fatalf("第 %d 台 outcome = %s, want success", retryIdx, res.Outcome)
	}
	if res.TxID == "" {
		t.Fatalf("重试成功后仍须带 tx_id: %+v", res)
	}

	t.Logf("RETRY %d 节点:第 %d 台 %d 次 ApplyIntent,其余各 1 次,耗时 %s",
		n, retryIdx, agents[retryIdx].calls.Load(), elapsed.Round(time.Millisecond))
}

// TestFleetScale_HighRiskZeroRPC pins review focus #2: a high-risk intent on an atomic node
// **without a rollback point** is rejected by the control plane **before** sending any RPC.
//
// The criterion must count ApplyIntent calls as 0 -- a message naming "no rollback point" only proves
// the control plane wrote a sentence, not that it withheld the RPC; the agent rejecting it itself is another possibility (two different paths).
func TestFleetScale_HighRiskZeroRPC(t *testing.T) {
	n := scaleN(t)
	pki := newScalePKI(t)
	reg, err := fleet.OpenRegistry()
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	agents, addrs := startScaleAgents(t, pki, n)
	atomicIdx := scaleIndex(n, 60)
	if atomicIdx+1 >= n {
		t.Skipf("需要无回滚点节点之后还有机器,当前 DAEDALUS_SCALE_N=%d", n)
	}
	registerScaleNodesWith(t, reg, addrs, func(i int, node *fleet.Node) {
		if i != atomicIdx {
			return
		}
		node.Kind = objectmodel.MachineKindAtomic
		node.SnapshotCap = "SNAPSHOT_CAPABILITY_NONE"
		node.SupportLevel = objectmodel.SupportLevelSupported
	})

	plan := scalePlan(t, n, objectmodel.BatchingCount, 50, objectmodel.KindPackage, objectmodel.RiskClassHigh)
	plan.Machines[atomicIdx].Kind = objectmodel.MachineKindAtomic
	if err := plan.Validate(); err != nil {
		t.Fatalf("把第 %d 台改成 atomic 后 Plan 未通过校验: %v", atomicIdx, err)
	}

	start := time.Now()
	run, err := fleet.NewScheduler(reg, policy.Default()).Run(context.Background(), plan)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Core assertion: zero RPCs.
	if got := agents[atomicIdx].calls.Load(); got != 0 {
		t.Fatalf("无回滚点的 atomic 节点收到 %d 次 ApplyIntent, want 0(高危必须在下发前拒)", got)
	}
	if run.Status != objectmodel.PlanStatusDirty {
		t.Fatalf("status = %v, want dirty", run.Status)
	}
	if run.StoppedAt == nil {
		t.Fatal("StoppedAt 为空:整批 dirty 时必须指向没跑的那一批")
	}
	res, ok := resultFor(run, machineID(atomicIdx))
	if !ok {
		t.Fatalf("结果里没有第 %d 台的拒绝记录", atomicIdx)
	}
	if !strings.Contains(res.Message, "无回滚点") {
		t.Fatalf("拒绝文案应点名「无回滚点」, got %q", res.Message)
	}
	if res.Outcome.String() != "persistent" {
		t.Fatalf("拒绝记录 outcome = %s, want persistent", res.Outcome)
	}

	for i := 0; i < atomicIdx; i++ {
		if got := agents[i].calls.Load(); got != 1 {
			t.Fatalf("第 %d 台收到 %d 次 ApplyIntent, want 1", i, got)
		}
	}
	for i := atomicIdx + 1; i < n; i++ {
		if got := agents[i].calls.Load(); got != 0 {
			t.Fatalf("第 %d 台在脏批之后仍收到 %d 次 ApplyIntent, want 0", i, got)
		}
	}

	t.Logf("HIGHRISK %d 节点:第 %d 台无回滚点,ApplyIntent 0 次,耗时 %s,文案=%q",
		n, atomicIdx, elapsed.Round(time.Millisecond), res.Message)
}

// TestFleetScale_MarkSeenDoesNotRewriteRegistry pins the **structural** criterion of this change:
// in one 200-machine Plan markSeen is called 400 times (once before and after each dispatch), and neither the
// content sha256 nor the mtime of the identity table nodes.jsonl may change -- last_seen goes to append-only
// seen.log, and whole-table rewrite count drops from ~400 to 0.
//
// Assertions in three layers: identity table untouched, observation sidecar grows per call, and "behavior unchanged" (200 success results).
func TestFleetScale_MarkSeenDoesNotRewriteRegistry(t *testing.T) {
	n := scaleN(t)
	pki := newScalePKI(t)
	reg, err := fleet.OpenRegistry()
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	agents, addrs := startScaleAgents(t, pki, n)
	registerScaleNodes(t, reg, addrs)

	identity := filepath.Join(reg.Root(), "nodes.jsonl")
	seenLog := filepath.Join(reg.Root(), "seen.log")
	before := scaleFileSnapshot(t, identity)

	plan := scalePlan(t, n, objectmodel.BatchingCount, 50, objectmodel.KindPackage, objectmodel.RiskClassLow)
	run, err := fleet.NewScheduler(reg, policy.Default()).Run(context.Background(), plan)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	// a) The identity table changed not one byte and was not rewritten (mtime is the rewrite criterion).
	after := scaleFileSnapshot(t, identity)
	if before.sum != after.sum {
		t.Fatalf("nodes.jsonl 被重写:内容 sha256 %x → %x", before.sum, after.sum)
	}
	if !before.mod.Equal(after.mod) {
		t.Fatalf("nodes.jsonl 被重写:mtime %s → %s", before.mod, after.mod)
	}

	// b) Observation sidecar grows per call: one entry before and after each dispatch, at least n entries.
	if got := scaleLineCount(t, seenLog); got < n {
		t.Fatalf("seen.log 行数 = %d, want >= %d(每台下发前后各记一次)", got, n)
	}

	// c) Behavior unchanged: 200 N1 entries, status complete, each machine 1 ApplyIntent.
	if run.Status != objectmodel.PlanStatusComplete {
		t.Fatalf("status = %v, want complete", run.Status)
	}
	if got := len(run.Results); got != n {
		t.Fatalf("results = %d, want %d", got, n)
	}
	for _, r := range run.Results {
		if r.Outcome.String() != "success" {
			t.Fatalf("结果分桶 = %s, want success: %+v", r.Outcome, r)
		}
	}
	for i, ag := range agents {
		if got := ag.calls.Load(); got != 1 {
			t.Fatalf("第 %d 台收到 %d 次 ApplyIntent, want 1", i, got)
		}
	}

	t.Logf("LASTSEEN %d 节点:nodes.jsonl sha256=%x(未变), mtime=%s(未变), seen.log %d 行",
		n, before.sum, before.mod, scaleLineCount(t, seenLog))
}

// ---------------- helpers ----------------

// scaleN is the node count for these scale measurements: default 200 (the spec G1 number),
// DAEDALUS_SCALE_N can override (escape hatch for slow machines); skipped entirely under -short.
func scaleN(t *testing.T) int {
	t.Helper()
	if testing.Short() {
		t.Skip("scale 测量在 -short 下跳过(200 个 loopback 监听太重)")
	}
	n := 200
	if v := os.Getenv("DAEDALUS_SCALE_N"); v != "" {
		parsed, err := strconv.Atoi(v)
		if err != nil || parsed <= 0 {
			t.Fatalf("DAEDALUS_SCALE_N=%q 非法:必须是正整数", v)
		}
		n = parsed
	}
	return n
}

// scalePKI is the credential set for this layer's scale measurement: one shared server cert (shared by 200 nodes),
// one client cert, one CA. Signing 200 per-machine certs is meaningless for this measurement -- what is measured is
// control-plane scale behavior, not per-machine identity.
type scalePKI struct {
	caCert         *x509.Certificate
	serverCert     tls.Certificate
	clientCertPath string
	clientKeyPath  string
	caPath         string
}

// newScalePKI signs one CA + two certs and points the control-plane credential env vars at them.
// The fleet root dir is also set once here (t.Setenv only works inside a test).
func newScalePKI(t *testing.T) *scalePKI {
	t.Helper()
	dir := t.TempDir()
	caCert, caKey := newCA(t, dir)
	serverCert, _, _ := issueCert(t, dir, caCert, caKey, "scale-server", []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")})
	_, clientCertPath, clientKeyPath := issueCert(t, dir, caCert, caKey, "scale-client", nil, nil)
	caPath := filepath.Join(dir, "ca.pem")

	t.Setenv(fleet.EnvClientCert, clientCertPath)
	t.Setenv(fleet.EnvClientKey, clientKeyPath)
	t.Setenv(fleet.EnvCA, caPath)
	t.Setenv(fleet.FleetDirEnv, t.TempDir())

	return &scalePKI{
		caCert:         caCert,
		serverCert:     serverCert,
		clientCertPath: clientCertPath,
		clientKeyPath:  clientKeyPath,
		caPath:         caPath,
	}
}

// scaleAgent is an agent stub implementing only Register and ApplyIntent. Counts use sync/atomic
// (the existing fakeAgent.applied is a bare slice; once the scheduler runs concurrently it would race -- this layer cannot copy it).
type scaleAgent struct {
	agentv1.UnimplementedAgentServiceServer
	calls      atomic.Int64
	failFirstN atomic.Int32
}

// Register returns a registration response with node_id equal to agent_id (same convention as fakeAgent).
func (a *scaleAgent) Register(_ context.Context, req *agentv1.RegisterRequest) (*agentv1.RegisterResponse, error) {
	return &agentv1.RegisterResponse{
		NodeId:             req.GetAgentId(),
		SnapshotCapability: agentv1.SnapshotCapability_SNAPSHOT_CAPABILITY_BTRFS_SUBVOLUME,
	}, nil
}

// Heartbeat returns Ack=true: the scheduler probes liveness before dispatch, so a healthy node must answer.
func (a *scaleAgent) Heartbeat(_ context.Context, _ *agentv1.HeartbeatRequest) (*agentv1.HeartbeatResponse, error) {
	return &agentv1.HeartbeatResponse{Ack: true}, nil
}

// ApplyIntent counts a call; the first failFirstN calls return Unavailable (transient failure), then succeed.
func (a *scaleAgent) ApplyIntent(_ context.Context, req *agentv1.ApplyIntentRequest) (*agentv1.ApplyIntentResponse, error) {
	a.calls.Add(1)
	for {
		left := a.failFirstN.Load()
		if left <= 0 {
			break
		}
		if a.failFirstN.CompareAndSwap(left, left-1) {
			return nil, status.Error(codes.Unavailable, "模拟瞬时不可用")
		}
	}
	return &agentv1.ApplyIntentResponse{
		Result: agentv1.ApplyIntentResult_APPLY_INTENT_RESULT_SUCCESS,
		TxId:   "tx-" + req.GetTarget(),
	}, nil
}

// startScaleAgents starts n loopback agent stubs and returns stub handles and listen addresses (index-aligned).
func startScaleAgents(t *testing.T, pki *scalePKI, n int) ([]*scaleAgent, []string) {
	t.Helper()
	agents := make([]*scaleAgent, n)
	addrs := make([]string, n)
	for i := 0; i < n; i++ {
		agents[i] = &scaleAgent{}
		addrs[i] = startScaleAgent(t, pki, agents[i])
	}
	return agents, addrs
}

// startScaleAgent starts a mutual-TLS agent stub on loopback and returns the listen address.
func startScaleAgent(t *testing.T, pki *scalePKI, ag *scaleAgent) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听 loopback: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(pki.caCert)
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{pki.serverCert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
		MinVersion:   tls.VersionTLS12,
	})))
	agentv1.RegisterAgentServiceServer(srv, ag)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return lis.Addr().String()
}

// machineID is the stable identity of machine i (registry unique key + intent_id component).
func machineID(i int) string {
	return fmt.Sprintf("m%03d", i)
}

// scalePlan builds a legal Plan: 1 intent, n agent nodes, support_level all
// supported. Blast radius is computed by rule (count = machine count, max_risk = max risk of intents),
// never hardcoded constants -- otherwise Plan.Validate() rejects it outright.
func scalePlan(t *testing.T, n int, strategy objectmodel.BatchingStrategy, size int, kind objectmodel.Kind, risk objectmodel.RiskClass) objectmodel.Plan {
	t.Helper()
	machines := make([]objectmodel.Machine, n)
	for i := range machines {
		machines[i] = objectmodel.Machine{
			MachineID:    machineID(i),
			Kind:         objectmodel.MachineKindAgent,
			SupportLevel: objectmodel.SupportLevelSupported,
		}
	}
	plan := objectmodel.Plan{
		ID:       fmt.Sprintf("scale-%d-%d", n, time.Now().UnixNano()),
		Intents:  []objectmodel.Intent{{Kind: kind, Target: "nginx", RiskClass: risk}},
		Machines: machines,
		Batching: objectmodel.Batching{Strategy: strategy, Size: size},
		BlastRadius: objectmodel.BlastRadius{
			Count:         n,
			KindBreakdown: map[string]int{string(kind): 1},
			MaxDowntime:   30 * time.Second,
			MaxRisk:       risk,
		},
	}
	if err := plan.Validate(); err != nil {
		t.Fatalf("构造的 Plan 未通过校验: %v", err)
	}
	return plan
}

// scaleIndex clamps the machine index wanted by a case into [0, n-1]: returned as-is for the default 200,
// so shrinking DAEDALUS_SCALE_N does not go out of bounds.
func scaleIndex(n, want int) int {
	if want >= n {
		return n - 1
	}
	return want
}

// deadAddr picks a loopback address that "really cannot connect": bind a port then close it immediately.
// (Leaving a silent listener would make the RPC hang until the 60s timeout, which is another path.)
func deadAddr(t *testing.T) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("绑定临时端口: %v", err)
	}
	addr := lis.Addr().String()
	if err := lis.Close(); err != nil {
		t.Fatalf("关闭临时端口: %v", err)
	}
	return addr
}

// resultFor finds the result record for a given machine.
func resultFor(run *fleet.PlanRun, nodeID string) (fleet.StepResult, bool) {
	for _, r := range run.Results {
		if r.NodeID == nodeID {
			return r, true
		}
	}
	return fleet.StepResult{}, false
}

// registerScaleNodes seeds n fake agents directly into the registry (without RegisterNode --
// that needs a live agent). mutate lets individual cases change node shape (e.g. atomic nodes).
func registerScaleNodes(t *testing.T, reg *fleet.Registry, addrs []string) []fleet.Node {
	t.Helper()
	return registerScaleNodesWith(t, reg, addrs, nil)
}

// registerScaleNodesWith is the mutable form of registerScaleNodes: mutate can edit each node row.
func registerScaleNodesWith(t *testing.T, reg *fleet.Registry, addrs []string, mutate func(i int, n *fleet.Node)) []fleet.Node {
	t.Helper()
	nodes := make([]fleet.Node, len(addrs))
	for i, addr := range addrs {
		node := fleet.Node{
			NodeID:           machineID(i),
			AgentID:          machineID(i),
			Kind:             objectmodel.MachineKindAgent,
			Addr:             addr,
			Distro:           "ubuntu",
			DistroVersion:    "24.04",
			SnapshotCap:      "SNAPSHOT_CAPABILITY_BTRFS_SUBVOLUME",
			SupportLevel:     objectmodel.SupportLevelSupported,
			RegisteredAtUnix: time.Now().Unix(),
		}
		if mutate != nil {
			mutate(i, &node)
		}
		if err := reg.Put(node); err != nil {
			t.Fatalf("Put %s: %v", node.NodeID, err)
		}
		nodes[i] = node
	}
	return nodes
}

// scaleFileSnapshot is a "content sha256 + mtime" snapshot: a rewritten file (even with identical content)
// changes mtime, so both fields are compared.
type scaleFileState struct {
	sum [sha256.Size]byte
	mod time.Time
}

// scaleFileSnapshot takes one file snapshot.
func scaleFileSnapshot(t *testing.T, path string) scaleFileState {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat %s: %v", path, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 %s: %v", path, err)
	}
	return scaleFileState{sum: sha256.Sum256(raw), mod: info.ModTime()}
}

// scaleLineCount counts non-empty lines in a file; a missing file counts as 0 lines.
func scaleLineCount(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatalf("读 %s: %v", path, err)
	}
	n := 0
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}
