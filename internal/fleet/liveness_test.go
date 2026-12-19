package fleet

// This file pins the heartbeat pre-check's three decision rules: alive only when
// Ack=true; Ack=false means the agent says it should not take work (treated as
// failure; not merely err==nil); and the timeout comes from the heartbeat budget
// rather than the work RPC's 60s fallback — which would leave a hung node hanging
// for minutes.
// The bufconn + self-signed CA setup reuses client_test.go instead of recreating
// PKI helpers here.

import (
	"context"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/Daedalusys/daedalus-sdk/proto/agent/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/test/bufconn"
)

// ackStub is an agent stub returning ack on demand and recording the received
// node_id (proves the pre-check reports the target node).
type ackStub struct {
	agentv1.UnimplementedAgentServiceServer
	ack       bool
	seenNode  string
	respondTo chan struct{} // when non-nil: block until closed before replying, simulating "reachable but silent"
}

func (s *ackStub) Heartbeat(_ context.Context, req *agentv1.HeartbeatRequest) (*agentv1.HeartbeatResponse, error) {
	s.seenNode = req.GetNodeId()
	if s.respondTo != nil {
		<-s.respondTo
	}
	return &agentv1.HeartbeatResponse{Ack: s.ack, NextHeartbeatSeconds: 30}, nil
}

// bufconnScheduler starts a mutual-TLS stub on bufconn and returns a scheduler
// pointing at it. Same setup as client_test.go's
// TestDial_SucceedsOverBufconnWithMutualTLS.
func bufconnScheduler(t *testing.T, stub agentv1.AgentServiceServer, timeout time.Duration) *Scheduler {
	t.Helper()
	pki := newTestPKI(t)
	lis := bufconn.Listen(1024 * 1024)
	t.Cleanup(func() { _ = lis.Close() })
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(tlsServerConfig(pki, certPoolForTest(t, pki.caPath)))))
	agentv1.RegisterAgentServiceServer(srv, stub)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	t.Cleanup(overrideDialForBufconn(t, lis))

	return &Scheduler{
		HeartbeatTimeout: timeout,
		dial: DialConfig{
			Addr:       "passthrough:///bufnet",
			ServerName: pki.serverName,
			CAPath:     pki.caPath,
			CertPath:   pki.clientCertPath,
			KeyPath:    pki.clientKeyPath,
		},
	}
}

// heartbeatTarget builds a dispatch target pointing at bufconn.
func heartbeatTarget(nodeID string) DispatchTarget {
	n := testNode(nodeID)
	n.Addr = "passthrough:///bufnet"
	return DispatchTarget{Node: n}
}

// TestDialHeartbeat_AckTrueReturnsNil is the positive control: a node with Ack=true passes the pre-check.
func TestDialHeartbeat_AckTrueReturnsNil(t *testing.T) {
	stub := &ackStub{ack: true}
	s := bufconnScheduler(t, stub, 5*time.Second)

	if err := s.dialHeartbeat(context.Background(), heartbeatTarget("n1")); err != nil {
		t.Fatalf("Ack=true 的心跳预检必须通过, got %v", err)
	}
	if stub.seenNode != "n1" {
		t.Errorf("心跳报的 node_id = %q, want %q(预检必须报目标节点)", stub.seenNode, "n1")
	}
}

// TestDialHeartbeat_AckFalseIsFailure pins the rule: Ack=false means the agent
// says it should not take work (e.g. shutting down). Checking only err==nil
// would let such a node pass as alive.
func TestDialHeartbeat_AckFalseIsFailure(t *testing.T) {
	stub := &ackStub{ack: false}
	s := bufconnScheduler(t, stub, 5*time.Second)

	err := s.dialHeartbeat(context.Background(), heartbeatTarget("n1"))
	if err == nil {
		t.Fatal("Ack=false 必须判预检失败")
	}
	if !strings.Contains(err.Error(), "n1") {
		t.Errorf("错误文案必须点名节点 id, got %q", err.Error())
	}
	if !strings.Contains(err.Error(), "ack=false") {
		t.Errorf("错误文案应讲清 ack=false 这条事实, got %q", err.Error())
	}
}

// TestDialHeartbeat_UsesHeartbeatTimeoutNotCallTimeout pins that the heartbeat
// budget really applies: a node reachable but silent (stuck process / hung disk)
// must be abandoned within the heartbeat timeout, not left to the work RPC's 60s
// fallback.
func TestDialHeartbeat_UsesHeartbeatTimeoutNotCallTimeout(t *testing.T) {
	stub := &ackStub{ack: true, respondTo: make(chan struct{})}
	s := bufconnScheduler(t, stub, 150*time.Millisecond)

	start := time.Now()
	err := s.dialHeartbeat(context.Background(), heartbeatTarget("n1"))
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("对不回的节点,心跳预检必须超时失败")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("预检耗时 %s:时限没走心跳口径(150ms),退回了工作 RPC 的兜底", elapsed)
	}
	if !strings.Contains(err.Error(), "n1") {
		t.Errorf("错误文案必须点名节点 id, got %q", err.Error())
	}
}
