// Package integration_test fleet leg: Plan C end-to-end (control-plane side).
//
// This file really runs the two Plans in tests/fleet/fixtures/ -- not mock Dispatch,
// but a **real mTLS fake agent** (loopback TCP + mutual certs), driving the control plane through
// fleet.NewScheduler over the full path: Register fills registry -> ApplyIntent -> bucketing.
// This makes the 5/6/7 verdict classes (low-risk completes / high-risk dirty on a node without a rollback point /
// message names the snapshot capability) repeatable criteria in CI without real machines.
package integration_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/Daedalusys/daedalus-sdk/proto/agent/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/Daedalusys/daedalus-core/internal/fleet"
	"github.com/Daedalusys/daedalus-sdk/objectmodel"
	"github.com/Daedalusys/daedalus-sdk/policy"
)

// fixturePath returns the fixture path under tests/fleet/fixtures
// (go test's CWD is the package dir tests/integration).
func fixturePath(t *testing.T, name string) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("..", "fleet", "fixtures", name))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("夹具不存在: %v", err)
	}
	return p
}

// loadFixture decodes the fixture into objectmodel.Plan and validates it (the fixture itself must be legal).
func loadFixture(t *testing.T, name string) objectmodel.Plan {
	t.Helper()
	raw, err := os.ReadFile(fixturePath(t, name))
	if err != nil {
		t.Fatal(err)
	}
	var plan objectmodel.Plan
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatalf("%s 不是合法 Plan JSON: %v", name, err)
	}
	if err := plan.Validate(); err != nil {
		t.Fatalf("%s 未通过 Plan 校验: %v", name, err)
	}
	return plan
}

// fakeAgent is an agent stub implementing only Register / ApplyIntent: snapshot capability is decided by agent_id
// (a machine whose name contains "no-snapshot" deliberately returns NONE, reproducing the RF1 scenario).
type fakeAgent struct {
	agentv1.UnimplementedAgentServiceServer
	applied []string
}

func (a *fakeAgent) Register(_ context.Context, req *agentv1.RegisterRequest) (*agentv1.RegisterResponse, error) {
	cap := agentv1.SnapshotCapability_SNAPSHOT_CAPABILITY_BTRFS_SUBVOLUME
	if strings.Contains(req.GetAgentId(), "no-snapshot") {
		cap = agentv1.SnapshotCapability_SNAPSHOT_CAPABILITY_NONE
	}
	// node_id is supplied by the control plane in the response: this stub makes it equal agent_id (= fixture machine_id),
	// so the Plan's machine_id can reference it directly.
	return &agentv1.RegisterResponse{
		NodeId:             req.GetAgentId(),
		SnapshotCapability: cap,
	}, nil
}

// Heartbeat returns Ack=true: the scheduler probes liveness before dispatch, so a healthy node must answer.
func (a *fakeAgent) Heartbeat(_ context.Context, _ *agentv1.HeartbeatRequest) (*agentv1.HeartbeatResponse, error) {
	return &agentv1.HeartbeatResponse{Ack: true}, nil
}

func (a *fakeAgent) ApplyIntent(_ context.Context, req *agentv1.ApplyIntentRequest) (*agentv1.ApplyIntentResponse, error) {
	a.applied = append(a.applied, req.GetIntentId())
	return &agentv1.ApplyIntentResponse{
		Result: agentv1.ApplyIntentResult_APPLY_INTENT_RESULT_SUCCESS,
		TxId:   "tx-" + req.GetTarget(),
	}, nil
}

// toolFakeAgent implements the read-only tool-call surface on top of fakeAgent: the tool list is given by the case,
// and call responses can be switched to "plugin self-reported error" (the RPC still succeeds).
type toolFakeAgent struct {
	fakeAgent
	tools   []*agentv1.ToolDescriptor
	isError bool
	calls   []*agentv1.CallToolRequest
}

func (a *toolFakeAgent) ListTools(context.Context, *agentv1.ListToolsRequest) (*agentv1.ListToolsResponse, error) {
	return &agentv1.ListToolsResponse{Tools: a.tools, AuditSeq: 11}, nil
}

func (a *toolFakeAgent) CallTool(_ context.Context, req *agentv1.CallToolRequest) (*agentv1.CallToolResponse, error) {
	a.calls = append(a.calls, req)
	resp := &agentv1.CallToolResponse{ContentJson: `{"stdout":"io error, dev vdb\n"}`, AuditSeq: 12}
	if a.isError {
		resp.IsError = true
		resp.ErrorMessage = "插件拒绝:路径越界"
	}
	return resp, nil
}

// startFakeAgent starts a mutual-TLS agent stub on loopback, points the control plane's credential
// env vars at it, and returns the listen address.
func startFakeAgent(t *testing.T, agent agentv1.AgentServiceServer) string {
	t.Helper()
	dir := t.TempDir()
	caCert, caKey := newCA(t, dir)
	serverCert, _, _ := issueCert(t, dir, caCert, caKey, "server", []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")})
	_, clientCertPath, clientKeyPath := issueCert(t, dir, caCert, caKey, "client", nil, nil)

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听 loopback: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{serverCert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
		MinVersion:   tls.VersionTLS12,
	})))
	agentv1.RegisterAgentServiceServer(srv, agent)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	t.Setenv(fleet.EnvClientCert, clientCertPath)
	t.Setenv(fleet.EnvClientKey, clientKeyPath)
	t.Setenv(fleet.EnvCA, filepath.Join(dir, "ca.pem"))
	t.Setenv(fleet.FleetDirEnv, t.TempDir())
	return lis.Addr().String()
}

// TestFleetE2E_LowRiskPlanCompletes is the spec §5.3 low-risk leg: 3 machines, 1
// package.set nginx (low), count size=2 -> all land, status=complete,
// every result carries tx_id (a rollback point exists).
func TestFleetE2E_LowRiskPlanCompletes(t *testing.T) {
	agent := &fakeAgent{}
	addr := startFakeAgent(t, agent)
	plan := loadFixture(t, "plan-low-nginx.json")
	reg := registerFixtureMachines(t, addr, plan)

	run, err := fleet.NewScheduler(reg, policy.Default()).Run(context.Background(), plan)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if run.Status != objectmodel.PlanStatusComplete {
		t.Fatalf("status = %q, want complete(%+v)", run.Status, run.Results)
	}
	if len(run.Results) != len(plan.Machines) {
		t.Fatalf("结果数 = %d, want %d", len(run.Results), len(plan.Machines))
	}
	for _, res := range run.Results {
		if res.TxID == "" {
			t.Errorf("节点 %s 的结果没有 tx_id(成功落地必须有): %+v", res.NodeID, res)
		}
	}
	if len(agent.applied) != len(plan.Machines) {
		t.Errorf("agent 实际收到 %d 条 intent, want %d", len(agent.applied), len(plan.Machines))
	}
}

// TestFleetE2E_HighRiskPlanStopsOnNodeWithoutSnapshot is RF1: when this kind has neither a built-in
// rollback point nor an executor that can produce rollback credentials (container), the high-risk intent is rejected **before dispatch**,
// the message names the snapshot capability, and the whole batch turns dirty with zero RPCs sent.
//
// 2026-11-15: after admission aligned with the exec side (objectmodel.AdmitsHighRisk), "no restore
// means" is no longer decided by the node's self-reported snapshot capability but by kind -- so this case switched to
// the container fixture: package / service have executor credentials and should be dispatched (see next test).
func TestFleetE2E_HighRiskPlanStopsOnNodeWithoutSnapshot(t *testing.T) {
	agent := &fakeAgent{}
	addr := startFakeAgent(t, agent)
	plan := loadFixture(t, "plan-high-container.json")
	reg := registerFixtureMachines(t, addr, plan)

	run, err := fleet.NewScheduler(reg, policy.Default()).Run(context.Background(), plan)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if run.Status != objectmodel.PlanStatusDirty {
		t.Fatalf("status = %q, want dirty(%+v)", run.Status, run.Results)
	}
	if len(run.Results) == 0 {
		t.Fatal("至少应有一条被拒的记录")
	}
	first := run.Results[0]
	if !strings.Contains(strings.ToLower(first.Message), "snapshot") {
		t.Errorf("拒绝文案应点名 snapshot 能力, got %q", first.Message)
	}
	if len(agent.applied) != 0 {
		t.Errorf("无还原手段的 kind 不得收到 RPC, agent 却收到 %d 条", len(agent.applied))
	}
}

// TestFleetE2E_HighRiskPackageAdmittedOnAgentNodes pins the 2026-11-15 ruling:
// high-risk package **must** be dispatched on agent nodes -- the executor restores via dnf/apt rollback credentials,
// and the node's self-reported host snapshot capability (BTRFS/LVM/rsync/NONE) does not participate in this decision.
//
// Counter-example rationale: before the change the control plane decided by kind==file, so high-risk package was always rejected on agent nodes
// even though agents can accept it -- one contract with two criteria, exactly what real-machine acceptance hit.
func TestFleetE2E_HighRiskPackageAdmittedOnAgentNodes(t *testing.T) {
	agent := &fakeAgent{}
	addr := startFakeAgent(t, agent)
	plan := loadFixture(t, "plan-high-kernel.json")
	reg := registerFixtureMachines(t, addr, plan)

	run, err := fleet.NewScheduler(reg, policy.Default()).Run(context.Background(), plan)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if run.Status != objectmodel.PlanStatusComplete {
		t.Fatalf("status = %q, want complete(%+v)", run.Status, run.Results)
	}
	if len(agent.applied) != len(plan.Machines) {
		t.Errorf("package 高危应下发到每台,agent 收到 %d 条, want %d", len(agent.applied), len(plan.Machines))
	}
}

// TestFleetE2E_ToolCallerReadOnlySurface walks the verification tool surface over real mTLS:
// the tool list matches what the node reported, call arguments reach the node verbatim, and plugin self-reported errors map to "tool failed"
// (neither "rejected" nor "node unreachable").
func TestFleetE2E_ToolCallerReadOnlySurface(t *testing.T) {
	want := []*agentv1.ToolDescriptor{
		{PluginId: "daedalus.shell", ToolName: "shell_exec", Description: "受控命令执行", ReadOnly: true},
		{PluginId: "daedalus.fs", ToolName: "read_file", ReadOnly: true},
	}
	agent := &toolFakeAgent{tools: want, isError: true}
	addr := startFakeAgent(t, agent)

	cfg := fleet.DialConfigFromEnv()
	cfg.Addr = addr
	node, err := fleet.RegisterNode(context.Background(), cfg, fleet.RegisterOptions{
		AgentID: "lab-a",
		Kind:    objectmodel.MachineKindAgent,
	})
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}
	reg, err := fleet.OpenRegistry()
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	if err := reg.Put(node); err != nil {
		t.Fatalf("Put: %v", err)
	}

	caller := &fleet.ToolCaller{
		Registry: reg,
		Dial: func(ctx context.Context, addr string) (agentv1.AgentServiceClient, func() error, error) {
			c := fleet.DialConfigFromEnv()
			c.Addr = addr
			return fleet.Dial(ctx, c)
		},
	}

	tools, err := caller.ListTools(context.Background(), node.NodeID)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(tools) != len(want) {
		t.Fatalf("工具数 = %d, want %d", len(tools), len(want))
	}
	for i := range want {
		if tools[i].GetPluginId() != want[i].GetPluginId() ||
			tools[i].GetToolName() != want[i].GetToolName() ||
			tools[i].GetReadOnly() != want[i].GetReadOnly() {
			t.Errorf("第 %d 个工具 = %s/%s(只读=%v), want %s/%s(只读=%v)", i,
				tools[i].GetPluginId(), tools[i].GetToolName(), tools[i].GetReadOnly(),
				want[i].GetPluginId(), want[i].GetToolName(), want[i].GetReadOnly())
		}
	}

	const args = `{"path":"/var/log/messages","max_bytes":4096}`
	resp, err := caller.CallTool(context.Background(), node.NodeID, "daedalus.fs", "read_file", args)
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if len(agent.calls) != 1 {
		t.Fatalf("节点收到 %d 次调用, want 1", len(agent.calls))
	}
	if got := agent.calls[0].GetArgumentsJson(); got != args {
		t.Errorf("节点收到的 arguments_json = %q, want %q", got, args)
	}
	if got := fleet.ClassifyToolCall(resp, err); got != fleet.ToolCallToolFailed {
		t.Errorf("插件自报错误应归到 %v, got %v", fleet.ToolCallToolFailed, got)
	}
}

// registerFixtureMachines registers the Plan's target machines into the registry via real Register
// (agent_id = machine_id so the fake agent can decide snapshot capability by name).
func registerFixtureMachines(t *testing.T, addr string, plan objectmodel.Plan) *fleet.Registry {
	t.Helper()
	reg, err := fleet.OpenRegistry()
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	cfg := fleet.DialConfigFromEnv()
	cfg.Addr = addr
	for _, m := range plan.Machines {
		node, err := fleet.RegisterNode(context.Background(), cfg, fleet.RegisterOptions{
			AgentID: m.MachineID,
			Kind:    m.Kind,
			Distro:  "ubuntu",
			// Version deliberately outside the matrix -> support_level exercises graded honesty (matching the fixture's
			// experimental machine; the supported one does not participate in assertions here).
			DistroVersion: "99.99",
		})
		if err != nil {
			t.Fatalf("RegisterNode %s: %v", m.MachineID, err)
		}
		if err := reg.Put(node); err != nil {
			t.Fatalf("Put %s: %v", node.NodeID, err)
		}
	}
	return reg
}

// ---------------- test-only PKI (used only in this file; isomorphic to internal/fleet test fixtures) ----

// newCA generates a self-signed CA and writes ca.pem, returning the certificate and private key.
func newCA(t *testing.T, dir string) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "daedalus-e2e-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	writePEM(t, filepath.Join(dir, "ca.pem"), "CERTIFICATE", der)
	return cert, key
}

// issueCert has the CA issue one certificate and returns the loaded tls.Certificate plus cert/key paths.
func issueCert(t *testing.T, dir string, ca *x509.Certificate, caKey *ecdsa.PrivateKey, name string, dns []string, ips []net.IP) (tls.Certificate, string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: name},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:     dns,
		IPAddresses:  ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	certPath := filepath.Join(dir, name+".crt")
	keyPath := filepath.Join(dir, name+".key")
	writePEM(t, certPath, "CERTIFICATE", der)
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	writePEM(t, keyPath, "EC PRIVATE KEY", keyDER)
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	return cert, certPath, keyPath
}

// writePEM writes one PEM block.
func writePEM(t *testing.T, path, blockType string, der []byte) {
	t.Helper()
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
}
