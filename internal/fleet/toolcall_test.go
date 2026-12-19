package fleet_test

// This file pins two contracts of the control plane's read-only tool-call
// surface: outcome classification (ClassifyToolCall) and the single path get node
// → connect → call RPC → close (ToolCaller). Connect goes through the injection
// seam to a bufconn fake server, same technique as client_test.go, using no real port.

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	agentv1 "github.com/Daedalusys/daedalus-sdk/proto/agent/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"

	"github.com/Daedalusys/daedalus-core/internal/fleet"
)

// TestClassifyToolCall pins the decision rules for the four outcomes: node
// rejection (codes.PermissionDenied / codes.FailedPrecondition), node unreachable
// (codes.Unavailable / codes.DeadlineExceeded), tool failure (plugin-reported
// IsError or other codes). Neither response nor error is not success.
func TestClassifyToolCall(t *testing.T) {
	cases := []struct {
		name string
		resp *agentv1.CallToolResponse
		err  error
		want fleet.ToolCallOutcome
	}{
		{"成功", &agentv1.CallToolResponse{IsError: false}, nil, fleet.ToolCallOK},
		{"插件自报错误", &agentv1.CallToolResponse{IsError: true, ErrorMessage: "越界"}, nil, fleet.ToolCallToolFailed},
		{"节点拒了", nil, status.Error(codes.PermissionDenied, "不在白名单"), fleet.ToolCallDenied},
		{"节点没配置", nil, status.Error(codes.FailedPrecondition, "未配置"), fleet.ToolCallDenied},
		{"节点不可达", nil, status.Error(codes.Unavailable, "连接被拒"), fleet.ToolCallNodeUnreachable},
		{"节点超时", nil, status.Error(codes.DeadlineExceeded, "调用超时"), fleet.ToolCallNodeUnreachable},
		{"其它错误码", nil, status.Error(codes.Internal, "插件进程崩溃"), fleet.ToolCallToolFailed},
		{"既无响应也无错误", nil, nil, fleet.ToolCallToolFailed},
	}
	for _, c := range cases {
		if got := fleet.ClassifyToolCall(c.resp, c.err); got != c.want {
			t.Errorf("%s: ClassifyToolCall = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestToolCaller_ListTools pins "return whatever the node reports": filtering the
// tool list (allowlist ∩ plugin-reported read-only) is the node side's job and the
// control plane does not re-decide.
func TestToolCaller_ListTools(t *testing.T) {
	want := []agentv1.ToolDescriptor{
		{PluginId: "daedalus.shell", ToolName: "shell_exec", Description: "受控命令执行", InputSchemaJson: `{"type":"object"}`, ReadOnly: true},
		{PluginId: "daedalus.svc", ToolName: "service_query", Description: "只读服务状态查询", InputSchemaJson: `{"type":"object","properties":{"name":{"type":"string"}}}`, ReadOnly: true},
	}
	stub := &toolStub{tools: []*agentv1.ToolDescriptor{&want[0], &want[1]}}
	reg := newToolTestRegistry(t, "lab-a", "passthrough:///bufnet")
	caller := &fleet.ToolCaller{Registry: reg, Dial: bufconnDial(t, stub)}

	got, err := caller.ListTools(context.Background(), "lab-a")
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("工具数 = %d, want %d", len(got), len(want))
	}
	for i := range want {
		// Whole-structure equality (proto.Equal): the implementation copies fields by
		// hand, so a missed field must be caught here — comparing selected fields
		// would miss Description / InputSchemaJson.
		if !proto.Equal(&got[i], &want[i]) {
			t.Errorf("第 %d 个工具 = %s/%s/%s/%s(只读=%v), want %s/%s/%s/%s(只读=%v)", i,
				got[i].GetPluginId(), got[i].GetToolName(), got[i].GetDescription(), got[i].GetInputSchemaJson(), got[i].GetReadOnly(),
				want[i].GetPluginId(), want[i].GetToolName(), want[i].GetDescription(), want[i].GetInputSchemaJson(), want[i].GetReadOnly())
		}
	}
}

// TestToolCaller_CallTool_PassesArgumentsVerbatim pins argument passthrough: the
// gateway/patrol does not parse or rewrite arguments, so the node gets the raw JSON.
func TestToolCaller_CallTool_PassesArgumentsVerbatim(t *testing.T) {
	stub := &toolStub{}
	reg := newToolTestRegistry(t, "lab-a", "passthrough:///bufnet")
	caller := &fleet.ToolCaller{Registry: reg, Dial: bufconnDial(t, stub)}

	const args = `{"command":"systemctl","args":["--failed","--no-pager"]}`
	resp, err := caller.CallTool(context.Background(), "lab-a", "daedalus.shell", "shell_exec", args)
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if got := fleet.ClassifyToolCall(resp, err); got != fleet.ToolCallOK {
		t.Fatalf("ClassifyToolCall = %v, want %v", got, fleet.ToolCallOK)
	}
	if stub.callReq.GetArgumentsJson() != args {
		t.Errorf("服务端收到的 arguments_json = %q, want %q", stub.callReq.GetArgumentsJson(), args)
	}
	if stub.callReq.GetPluginId() != "daedalus.shell" || stub.callReq.GetToolName() != "shell_exec" {
		t.Errorf("服务端收到的定位 = %s/%s", stub.callReq.GetPluginId(), stub.callReq.GetToolName())
	}
}

// TestToolCaller_CallTool_PluginSelfReportedError pins "plugin error is not node
// rejection": RPC success with IsError=true must classify as tool failure, not
// denied / unreachable.
func TestToolCaller_CallTool_PluginSelfReportedError(t *testing.T) {
	stub := &toolStub{callResp: &agentv1.CallToolResponse{IsError: true, ErrorMessage: "路径越界"}}
	reg := newToolTestRegistry(t, "lab-a", "passthrough:///bufnet")
	caller := &fleet.ToolCaller{Registry: reg, Dial: bufconnDial(t, stub)}

	resp, err := caller.CallTool(context.Background(), "lab-a", "daedalus.fs", "read_file", `{"path":"/etc/shadow"}`)
	if err != nil {
		t.Fatalf("CallTool 不应把插件业务错误包成 RPC 错误: %v", err)
	}
	if got := fleet.ClassifyToolCall(resp, err); got != fleet.ToolCallToolFailed {
		t.Errorf("ClassifyToolCall = %v, want %v", got, fleet.ToolCallToolFailed)
	}
}

// TestToolCaller_CallTool_DeniedByNode pins denial classification: the error code
// passes through verbatim and ClassifyToolCall maps it to denied (not unreachable,
// not tool failure).
func TestToolCaller_CallTool_DeniedByNode(t *testing.T) {
	stub := &toolStub{callErr: status.Error(codes.PermissionDenied, "工具不在远程调用白名单")}
	reg := newToolTestRegistry(t, "lab-a", "passthrough:///bufnet")
	caller := &fleet.ToolCaller{Registry: reg, Dial: bufconnDial(t, stub)}

	resp, err := caller.CallTool(context.Background(), "lab-a", "daedalus.fs", "write_file", `{}`)
	if got := fleet.ClassifyToolCall(resp, err); got != fleet.ToolCallDenied {
		t.Errorf("ClassifyToolCall = %v, want %v(err=%v)", got, fleet.ToolCallDenied, err)
	}
}

// TestToolCaller_UnregisteredNodeIsUnreachable pins a registry miss: a missing
// node dials nothing and sends no RPC, and the error carries Unavailable
// semantics so callers classify it as "node unreachable".
func TestToolCaller_UnregisteredNodeIsUnreachable(t *testing.T) {
	reg := newToolTestRegistry(t, "lab-a", "passthrough:///bufnet")
	dialed := false
	caller := &fleet.ToolCaller{
		Registry: reg,
		Dial: func(context.Context, string) (agentv1.AgentServiceClient, func() error, error) {
			dialed = true
			return nil, nil, errors.New("不该被调用")
		},
	}

	resp, err := caller.CallTool(context.Background(), "lab-b", "daedalus.fs", "read_file", `{}`)
	if dialed {
		t.Error("节点未注册时不得建连")
	}
	if got := fleet.ClassifyToolCall(resp, err); got != fleet.ToolCallNodeUnreachable {
		t.Errorf("ClassifyToolCall = %v, want %v(err=%v)", got, fleet.ToolCallNodeUnreachable, err)
	}
}

// TestToolCaller_DialFailureIsUnreachable pins dial-failure semantics: the
// underlying error text is preserved (operators need to see whether it is cert or
// port) while classification is "node unreachable".
func TestToolCaller_DialFailureIsUnreachable(t *testing.T) {
	reg := newToolTestRegistry(t, "lab-a", "10.0.0.5:9443")
	caller := &fleet.ToolCaller{
		Registry: reg,
		Dial: func(context.Context, string) (agentv1.AgentServiceClient, func() error, error) {
			return nil, nil, errors.New("fleet: CAPath 为空:拒绝无 CA 连接(fail-closed)")
		},
	}

	resp, err := caller.CallTool(context.Background(), "lab-a", "daedalus.fs", "read_file", `{}`)
	if err == nil {
		t.Fatal("建连失败必须返回错误")
	}
	if got := fleet.ClassifyToolCall(resp, err); got != fleet.ToolCallNodeUnreachable {
		t.Errorf("ClassifyToolCall = %v, want %v", got, fleet.ToolCallNodeUnreachable)
	}
}

// TestToolCaller_CallTimeoutBounded pins the per-call timeout: a hung node must
// not drag the whole patrol round to the caller's own timeout; CallTimeout must
// actually apply to the RPC.
func TestToolCaller_CallTimeoutBounded(t *testing.T) {
	stub := &blockingToolStub{release: make(chan struct{})}
	defer close(stub.release)
	reg := newToolTestRegistry(t, "lab-a", "passthrough:///bufnet")
	caller := &fleet.ToolCaller{Registry: reg, Dial: bufconnDial(t, stub), CallTimeout: 50 * time.Millisecond}

	start := time.Now()
	_, err := caller.CallTool(context.Background(), "lab-a", "daedalus.shell", "shell_exec", `{}`)
	if err == nil {
		t.Fatal("节点卡住必须超时返回错误")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("超时没生效:耗时 %v", elapsed)
	}
	if got := fleet.ClassifyToolCall(nil, err); got != fleet.ToolCallNodeUnreachable {
		t.Errorf("ClassifyToolCall = %v, want %v(err=%v)", got, fleet.ToolCallNodeUnreachable, err)
	}
}

// TestToolCaller_NodeWithoutAddressIsUnreachable pins the "node row has no
// address" branch: no dial, and the error carries Unavailable semantics (a
// node-side problem), not misuse.
func TestToolCaller_NodeWithoutAddressIsUnreachable(t *testing.T) {
	reg := newToolTestRegistry(t, "lab-a", "")
	dialed := false
	caller := &fleet.ToolCaller{
		Registry: reg,
		Dial: func(context.Context, string) (agentv1.AgentServiceClient, func() error, error) {
			dialed = true
			return nil, nil, errors.New("不该被调用")
		},
	}

	resp, err := caller.CallTool(context.Background(), "lab-a", "daedalus.fs", "read_file", `{}`)
	if dialed {
		t.Error("节点没有地址时不得建连")
	}
	if code := status.Code(err); code != codes.Unavailable {
		t.Errorf("错误码 = %v, want %v(err=%v)", code, codes.Unavailable, err)
	}
	if got := fleet.ClassifyToolCall(resp, err); got != fleet.ToolCallNodeUnreachable {
		t.Errorf("ClassifyToolCall = %v, want %v(err=%v)", got, fleet.ToolCallNodeUnreachable, err)
	}
}

// TestToolCaller_NilRegistryIsInternal pins the missing-wiring branch: an unset
// Registry is misuse and reports Internal (not node unreachable — that would
// report a config error as a machine outage).
func TestToolCaller_NilRegistryIsInternal(t *testing.T) {
	caller := &fleet.ToolCaller{}

	_, err := caller.CallTool(context.Background(), "lab-a", "daedalus.fs", "read_file", `{}`)
	if err == nil {
		t.Fatal("Registry 没装必须报错")
	}
	if code := status.Code(err); code != codes.Internal {
		t.Errorf("错误码 = %v, want %v(err=%v)", code, codes.Internal, err)
	}
}

// TestToolCaller_NilDialIsInternal pins the missing-dial-seam branch: also reports Internal.
func TestToolCaller_NilDialIsInternal(t *testing.T) {
	reg := newToolTestRegistry(t, "lab-a", "passthrough:///bufnet")
	caller := &fleet.ToolCaller{Registry: reg}

	_, err := caller.CallTool(context.Background(), "lab-a", "daedalus.fs", "read_file", `{}`)
	if err == nil {
		t.Fatal("Dial 没装必须报错")
	}
	if code := status.Code(err); code != codes.Internal {
		t.Errorf("错误码 = %v, want %v(err=%v)", code, codes.Internal, err)
	}
}

// ---------------- test fixtures ----------------

// toolStub is a fake agent implementing only the tool-call surface; other RPCs are Unimplemented.
type toolStub struct {
	agentv1.UnimplementedAgentServiceServer
	tools    []*agentv1.ToolDescriptor
	callReq  *agentv1.CallToolRequest
	callResp *agentv1.CallToolResponse
	callErr  error
}

func (s *toolStub) ListTools(context.Context, *agentv1.ListToolsRequest) (*agentv1.ListToolsResponse, error) {
	return &agentv1.ListToolsResponse{Tools: s.tools, AuditSeq: 7}, nil
}

func (s *toolStub) CallTool(_ context.Context, req *agentv1.CallToolRequest) (*agentv1.CallToolResponse, error) {
	s.callReq = req
	if s.callErr != nil {
		return nil, s.callErr
	}
	if s.callResp != nil {
		return s.callResp, nil
	}
	return &agentv1.CallToolResponse{ContentJson: `{"ok":true}`, AuditSeq: 8}, nil
}

// blockingToolStub's CallTool blocks until release is closed (or the request ctx
// ends), proving the caller's timeout really applies to the RPC.
type blockingToolStub struct {
	agentv1.UnimplementedAgentServiceServer
	release chan struct{}
}

func (*blockingToolStub) ListTools(context.Context, *agentv1.ListToolsRequest) (*agentv1.ListToolsResponse, error) {
	return &agentv1.ListToolsResponse{}, nil
}

func (s *blockingToolStub) CallTool(ctx context.Context, _ *agentv1.CallToolRequest) (*agentv1.CallToolResponse, error) {
	select {
	case <-s.release:
		return &agentv1.CallToolResponse{}, nil
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	}
}

// bufconnDial starts a bufconn fake server and returns ToolCaller's dial injection seam.
func bufconnDial(t *testing.T, agent agentv1.AgentServiceServer) func(context.Context, string) (agentv1.AgentServiceClient, func() error, error) {
	t.Helper()
	lis := bufconn.Listen(1024 * 1024)
	srv := grpc.NewServer()
	agentv1.RegisterAgentServiceServer(srv, agent)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() {
		srv.Stop()
		_ = lis.Close()
	})
	return func(ctx context.Context, _ string) (agentv1.AgentServiceClient, func() error, error) {
		conn, err := grpc.DialContext(ctx, "passthrough:///bufnet",
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
				return lis.DialContext(ctx)
			}))
		if err != nil {
			return nil, nil, err
		}
		return agentv1.NewAgentServiceClient(conn), conn.Close, nil
	}
}

// newToolTestRegistry builds a registry containing a single node (caller supplies nodeID's address).
func newToolTestRegistry(t *testing.T, nodeID, addr string) *fleet.Registry {
	t.Helper()
	t.Setenv(fleet.FleetDirEnv, t.TempDir())
	reg, err := fleet.OpenRegistry()
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	if err := reg.Put(fleet.Node{NodeID: nodeID, AgentID: nodeID, Addr: addr}); err != nil {
		t.Fatalf("Put %s: %v", nodeID, err)
	}
	return reg
}
