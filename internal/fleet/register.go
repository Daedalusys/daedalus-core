// register.go has the control plane initiate Register toward the agent and
// assemble the result into a node row.
//
// The control plane dials outbound and the agent stays listening (spec §4.4):
// registration is initiated by the control plane so the managed side opens no
// second entry point. support_level is derived from the distro/version the
// agent reports; missing or off-matrix reports are always experimental —
// grading honesty: when in doubt, do not mark supported.
package fleet

import (
	"context"
	"fmt"
	"time"

	agentv1 "github.com/Daedalusys/daedalus-sdk/proto/agent/v1"

	"github.com/Daedalusys/daedalus-sdk/objectmodel"
)

// RegisterOptions holds the fields the control plane records when registering a node.
//
// ★ proto seam: RegisterResponse returns only node_id and snapshot_capability and
// does NOT return OS info (OsInfo exists only on RegisterRequest). So distro /
// version / hostname can only come from the operator via the CLI; when missing,
// support_level is experimental (grading honesty: when in doubt, do not mark
// supported), never fabricated. Learning OS info automatically on the control
// plane requires adding response-side proto fields (tracked in sdk#28).
type RegisterOptions struct {
	AgentID       string
	Kind          objectmodel.MachineKind
	Distro        string
	DistroVersion string
	Hostname      string
}

// RegisterNode sends Register to the agent at cfg.Addr and assembles a Node row.
// The caller bounds the timeout via ctx or cfg.CallTimeout.
func RegisterNode(ctx context.Context, cfg DialConfig, opts RegisterOptions) (Node, error) {
	if !opts.Kind.Valid() {
		return Node{}, fmt.Errorf("fleet: 节点形态 %q 非法(只接受 atomic|agent)", opts.Kind)
	}
	if opts.AgentID == "" {
		return Node{}, fmt.Errorf("fleet: agent_id 必填")
	}
	client, closer, err := Dial(ctx, cfg)
	if err != nil {
		return Node{}, err
	}
	defer func() { _ = closer() }()

	resp, err := client.Register(ctx, &agentv1.RegisterRequest{AgentId: opts.AgentID})
	if err != nil {
		return Node{}, fmt.Errorf("fleet: Register %s 失败: %w", cfg.Addr, err)
	}
	if resp.GetNodeId() == "" {
		return Node{}, fmt.Errorf("fleet: agent %s 未返回 node_id(注册未完成)", cfg.Addr)
	}

	level, err := SupportLevelFor(opts.Distro, opts.DistroVersion)
	if err != nil {
		// Missing distro/version from the operator is "insufficient information",
		// not misuse: record experimental and never mark supported out of ignorance.
		level = objectmodel.SupportLevelExperimental
	}

	now := time.Now().Unix()
	return Node{
		NodeID:           resp.GetNodeId(),
		AgentID:          opts.AgentID,
		Kind:             opts.Kind,
		Addr:             cfg.Addr,
		Distro:           opts.Distro,
		DistroVersion:    opts.DistroVersion,
		Hostname:         opts.Hostname,
		SnapshotCap:      normalizeSnapshotCap(resp.GetSnapshotCapability()),
		SupportLevel:     level,
		RegisteredAtUnix: now,
		LastSeenUnix:     now,
	}, nil
}
