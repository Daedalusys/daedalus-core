// toolcall.go is the control plane's read-only tool-call surface toward nodes
// (ListTools / CallTool).
//
// Contract between the two ends: the control plane reports only and never acts —
// this file provides no remediation and no retries; allow decisions all live on
// the node side (remote-call allowlist ∩ plugin-reported ReadOnlyHint), and the
// control plane only passes arguments through verbatim and classifies the
// outcome. See the fleet control-plane design §4.4 for the transport contract.
package fleet

import (
	"context"
	"time"

	agentv1 "github.com/Daedalusys/daedalus-sdk/proto/agent/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ToolCallOutcome is the outcome of one tool call: the patrol uses it to decide
// whether this is "normal / denied / node unreachable / tool failed", and the
// four outcomes differ in email wording and follow-up handling.
type ToolCallOutcome int

const (
	// ToolCallOK: the node returned normal tool output.
	ToolCallOK ToolCallOutcome = iota
	// ToolCallDenied: the node's read-only gate rejected it (not allowlisted / plugin reported non-read-only / remote surface disabled).
	ToolCallDenied
	// ToolCallNodeUnreachable: node-side problem — unregistered, unreachable, or timed out.
	ToolCallNodeUnreachable
	// ToolCallToolFailed: the tool itself failed (plugin business error, or RPC returned an off-table code).
	ToolCallToolFailed
)

// String returns the stable outcome vocabulary (consumed directly by patrol round records and emails).
func (o ToolCallOutcome) String() string {
	switch o {
	case ToolCallOK:
		return "ok"
	case ToolCallDenied:
		return "denied"
	case ToolCallNodeUnreachable:
		return "node_unreachable"
	case ToolCallToolFailed:
		return "tool_failed"
	}
	return "unknown"
}

// ClassifyToolCall maps one CallTool result into the four outcomes. Pure
// function: no network.
//
// Error-code groups align with real node-side semantics: node rejection
// (allowlist / non-read-only / remote surface unconfigured) returns
// PermissionDenied or FailedPrecondition; node offline returns Unavailable, and
// caller timeout returns DeadlineExceeded; off-table codes (plugin process
// crash, etc.) count as tool failure.
func ClassifyToolCall(resp *agentv1.CallToolResponse, err error) ToolCallOutcome {
	if err != nil {
		switch status.Code(err) {
		case codes.PermissionDenied, codes.FailedPrecondition:
			return ToolCallDenied
		case codes.Unavailable, codes.DeadlineExceeded:
			return ToolCallNodeUnreachable
		default:
			return ToolCallToolFailed
		}
	}
	// Neither response nor error is a protocol anomaly: never count it as success — patrol would treat empty content as evidence.
	if resp == nil {
		return ToolCallToolFailed
	}
	if resp.GetIsError() {
		return ToolCallToolFailed
	}
	return ToolCallOK
}

// ToolCaller is the only tool-call surface the control plane touches in the
// patrol chain.
//
// Every call re-runs Registry.Get → Dial → RPC → close: a node may have just
// re-registered with a new address, which a long-lived connection would hide;
// read-only calls are infrequent, so connection cost does not matter.
type ToolCaller struct {
	// Registry is the node registry; the target address comes from the node row.
	Registry *Registry
	// Dial is the connection injection seam: production uses the mTLS Dial
	// assembled from DialConfigFromEnv(), tests use a bufconn fake server.
	Dial func(ctx context.Context, addr string) (agentv1.AgentServiceClient, func() error, error)
	// CallTimeout is the per-RPC timeout; zero falls back to defaultCallTimeout (same rule as work RPCs).
	CallTimeout time.Duration
}

// NewToolCaller assembles the production form: credential paths come from the
// environment and the address is overridden per node row.
func NewToolCaller(r *Registry) *ToolCaller {
	return &ToolCaller{
		Registry: r,
		Dial: func(ctx context.Context, addr string) (agentv1.AgentServiceClient, func() error, error) {
			cfg := DialConfigFromEnv()
			cfg.Addr = addr
			return Dial(ctx, cfg)
		},
	}
}

// ListTools returns the tools the node allows remote calls to. Filtering
// (allowlist ∩ plugin-reported read-only) happens on the node side and the
// control plane returns it verbatim — re-checking here would create a second
// policy source of truth.
func (c *ToolCaller) ListTools(ctx context.Context, nodeID string) ([]agentv1.ToolDescriptor, error) {
	client, closer, err := c.connect(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = closer() }()

	callCtx, cancel := c.callContext(ctx)
	defer cancel()

	resp, err := client.ListTools(callCtx, &agentv1.ListToolsRequest{})
	if err != nil {
		return nil, err
	}
	// Proto's repeated message is a pointer slice; the outward shape uses a
	// value slice so downstream (gateway) holds descriptors by value without nil
	// checks everywhere; nil elements are dropped (not valid tool descriptors).
	//
	// Construct field by field instead of dereference-copying: proto messages
	// contain a mutex, so a value copy copies the lock too (go vet copylocks)
	// and the copy's internal proto state diverges from the original.
	raw := resp.GetTools()
	tools := make([]agentv1.ToolDescriptor, 0, len(raw))
	for _, d := range raw {
		if d == nil {
			continue
		}
		tools = append(tools, agentv1.ToolDescriptor{
			PluginId:        d.GetPluginId(),
			ToolName:        d.GetToolName(),
			Description:     d.GetDescription(),
			InputSchemaJson: d.GetInputSchemaJson(),
			ReadOnly:        d.GetReadOnly(),
		})
	}
	return tools, nil
}

// CallTool calls a read-only tool once; argumentsJSON is passed through
// verbatim and the node side decides by the plugin's own policy.
//
// (response, nil) means the RPC succeeded — plugin business errors live in the
// response's IsError, not in error; (nil, err) means no response, and err's code
// keeps node semantics for ClassifyToolCall to classify.
func (c *ToolCaller) CallTool(ctx context.Context, nodeID, pluginID, toolName, argumentsJSON string) (*agentv1.CallToolResponse, error) {
	client, closer, err := c.connect(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = closer() }()

	callCtx, cancel := c.callContext(ctx)
	defer cancel()

	return client.CallTool(callCtx, &agentv1.CallToolRequest{
		PluginId:      pluginID,
		ToolName:      toolName,
		ArgumentsJson: argumentsJSON,
	})
}

// connect is the shared prefix of ListTools / CallTool: get node → connect.
// Node-side problems (unregistered / no address / unreachable) carry
// Unavailable semantics with the underlying cause in the message for operators
// (certificate, port, or address); wiring misuse reports Internal.
func (c *ToolCaller) connect(ctx context.Context, nodeID string) (agentv1.AgentServiceClient, func() error, error) {
	if c == nil || c.Registry == nil {
		return nil, nil, status.Error(codes.Internal, "fleet: ToolCaller 未装配 Registry")
	}
	node, ok, err := c.Registry.Get(nodeID)
	if err != nil {
		return nil, nil, status.Errorf(codes.Unavailable, "fleet: 读取节点 %s 失败: %v", nodeID, err)
	}
	if !ok {
		return nil, nil, status.Errorf(codes.Unavailable, "fleet: 节点 %s 未注册", nodeID)
	}
	if node.Addr == "" {
		return nil, nil, status.Errorf(codes.Unavailable, "fleet: 节点 %s 没有地址,无法建连", nodeID)
	}
	if c.Dial == nil {
		return nil, nil, status.Error(codes.Internal, "fleet: ToolCaller 未装配 Dial")
	}

	client, closer, err := c.Dial(ctx, node.Addr)
	if err != nil {
		return nil, nil, status.Errorf(codes.Unavailable, "fleet: 连接节点 %s(%s)失败: %v", nodeID, node.Addr, err)
	}
	if client == nil {
		// When Dial returns a non-nil closer it must be closed: the connection was established and unused, so leaving it leaks.
		if closer != nil {
			_ = closer()
		}
		return nil, nil, status.Errorf(codes.Internal, "fleet: 连接节点 %s 未产出客户端", nodeID)
	}
	if closer == nil {
		closer = func() error { return nil }
	}
	return client, closer, nil
}

// callContext bounds one RPC with a timeout (zero falls back to defaultCallTimeout).
func (c *ToolCaller) callContext(ctx context.Context) (context.Context, context.CancelFunc) {
	timeout := c.CallTimeout
	if timeout <= 0 {
		timeout = defaultCallTimeout
	}
	return context.WithTimeout(ctx, timeout)
}
