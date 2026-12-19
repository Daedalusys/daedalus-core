package fleet

// This file starts an in-memory agent stub on bufconn to verify RegisterNode's
// assembly and support_level decision (grading honesty: operator gave no distro →
// experimental, never supported).

import (
	"context"
	"testing"

	agentv1 "github.com/Daedalusys/daedalus-sdk/proto/agent/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/Daedalusys/daedalus-sdk/objectmodel"
)

// registerStub is an agent stub implementing only Register.
type registerStub struct {
	agentv1.UnimplementedAgentServiceServer
	nodeID   string
	snapshot agentv1.SnapshotCapability
}

func (s registerStub) Register(_ context.Context, req *agentv1.RegisterRequest) (*agentv1.RegisterResponse, error) {
	if req.GetAgentId() == "" {
		return nil, status.Error(codes.InvalidArgument, "agent_id 必填")
	}
	return &agentv1.RegisterResponse{NodeId: s.nodeID, SnapshotCapability: s.snapshot}, nil
}

// TestRegisterNode_AssemblesNodeAndSupportLevel proves RegisterNode assembles
// control-plane-authoritative fields (node_id / snapshot capability) with
// operator-supplied OS facts into one node row and grades by the support_level
// matrix; missing distro records experimental.
func TestRegisterNode_AssemblesNodeAndSupportLevel(t *testing.T) {
	cases := []struct {
		name         string
		distro       string
		version      string
		wantSupport  objectmodel.SupportLevel
		wantHostname string
	}{
		{"矩阵内发行版", "ubuntu", "24.04", objectmodel.SupportLevelSupported, "host-a"},
		{"矩阵内 distro 的矩阵外版本", "debian", "13", objectmodel.SupportLevelExperimental, "host-a"},
		{"矩阵外发行版", "fedora", "42", objectmodel.SupportLevelExperimental, "host-a"},
		{"操作者未给发行版", "", "", objectmodel.SupportLevelExperimental, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pki := newTestPKI(t)
			lis := bufconn.Listen(1024 * 1024)
			defer lis.Close()
			srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(tlsServerConfig(pki, certPoolForTest(t, pki.caPath)))))
			agentv1.RegisterAgentServiceServer(srv, registerStub{
				nodeID:   "node-authoritative",
				snapshot: agentv1.SnapshotCapability_SNAPSHOT_CAPABILITY_BTRFS_SUBVOLUME,
			})
			go func() { _ = srv.Serve(lis) }()
			defer srv.Stop()

			restore := overrideDialForBufconn(t, lis)
			defer restore()

			node, err := RegisterNode(context.Background(), DialConfig{
				Addr:       "passthrough:///bufnet",
				ServerName: pki.serverName,
				CAPath:     pki.caPath,
				CertPath:   pki.clientCertPath,
				KeyPath:    pki.clientKeyPath,
			}, RegisterOptions{
				AgentID:       "a1",
				Kind:          objectmodel.MachineKindAgent,
				Distro:        tc.distro,
				DistroVersion: tc.version,
				Hostname:      tc.wantHostname,
			})
			if err != nil {
				t.Fatalf("RegisterNode: %v", err)
			}
			if node.NodeID != "node-authoritative" {
				t.Errorf("NodeID = %q, want 控制面权威值 node-authoritative", node.NodeID)
			}
			if node.SnapshotCap != "SNAPSHOT_CAPABILITY_BTRFS_SUBVOLUME" {
				t.Errorf("SnapshotCap = %q, want BTRFS_SUBVOLUME", node.SnapshotCap)
			}
			if node.SupportLevel != tc.wantSupport {
				t.Errorf("SupportLevel = %q, want %q", node.SupportLevel, tc.wantSupport)
			}
			if node.AgentID != "a1" || node.Kind != objectmodel.MachineKindAgent {
				t.Errorf("自报字段错: agent_id=%q kind=%q", node.AgentID, node.Kind)
			}
			if node.RegisteredAtUnix == 0 || node.LastSeenUnix == 0 {
				t.Errorf("时间戳必须落库: registered=%d last_seen=%d", node.RegisteredAtUnix, node.LastSeenUnix)
			}
		})
	}
}

// TestRegisterNode_RejectsBadKind proves an invalid node kind sends no RPC at all.
func TestRegisterNode_RejectsBadKind(t *testing.T) {
	if _, err := RegisterNode(context.Background(), DialConfig{}, RegisterOptions{
		AgentID: "a1",
		Kind:    objectmodel.MachineKind("bogus"),
	}); err == nil {
		t.Fatal("非法节点形态必须被拒")
	}
	if _, err := RegisterNode(context.Background(), DialConfig{}, RegisterOptions{
		Kind: objectmodel.MachineKindAgent,
	}); err == nil {
		t.Fatal("空 agent_id 必须被拒")
	}
}

// TestRegisterNode_NormalizesUnspecifiedSnapshotCapability pins the explicit
// proto rule: an absent snapshot capability in RegisterResponse (UNSPECIFIED) is
// stored as NONE — leaving UNSPECIFIED would break the scheduler's RF1
// pre-dispatch refusal ("not probed" treated as "has a rollback point").
func TestRegisterNode_NormalizesUnspecifiedSnapshotCapability(t *testing.T) {
	pki := newTestPKI(t)
	lis := bufconn.Listen(1024 * 1024)
	defer lis.Close()
	// Zero value = UNSPECIFIED: the agent did not set this field.
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(tlsServerConfig(pki, certPoolForTest(t, pki.caPath)))))
	agentv1.RegisterAgentServiceServer(srv, registerStub{nodeID: "n1"})
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()

	defer overrideDialForBufconn(t, lis)()

	node, err := RegisterNode(context.Background(), DialConfig{
		Addr:       "passthrough:///bufnet",
		ServerName: pki.serverName,
		CAPath:     pki.caPath,
		CertPath:   pki.clientCertPath,
		KeyPath:    pki.clientKeyPath,
	}, RegisterOptions{AgentID: "a1", Kind: objectmodel.MachineKindAgent})
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}
	if node.SnapshotCap != "SNAPSHOT_CAPABILITY_NONE" {
		t.Errorf("SnapshotCap = %q, want SNAPSHOT_CAPABILITY_NONE(proto 要求 UNSPECIFIED 按 none 处理)", node.SnapshotCap)
	}
}
