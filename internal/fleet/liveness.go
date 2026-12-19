// liveness.go is the liveness pre-check before dispatching work.
//
// The heartbeat budget (policy [fleet].heartbeat_timeout_seconds) answers only
// "is this machine still alive": its timeout applies to a single Heartbeat
// round trip and must NEVER be applied to ApplyIntent — installing a kernel
// package can legitimately take minutes, so using the heartbeat budget for work
// RPCs would kill real installs (the work RPC fallback remains
// defaultCallTimeout).
//
// The pre-check targets "reachable but not responding" failures (stuck process,
// GC pause, hung disk, network black hole); a refused connection already returns
// immediately and does not need a heartbeat to catch.
package fleet

import (
	"context"
	"fmt"
	"time"

	agentv1 "github.com/Daedalusys/daedalus-sdk/proto/agent/v1"
)

// heartbeatTimeout returns this pre-check's timeout. Policy validation forces
// the key positive; the fallback here only guards a zero value from directly
// constructing &Scheduler{...} (WithTimeout(0) would expire the probe instantly).
func (s *Scheduler) heartbeatTimeout() time.Duration {
	if s.HeartbeatTimeout > 0 {
		return s.HeartbeatTimeout
	}
	return defaultCallTimeout
}

// dialHeartbeat is the production pre-check: dial and call Heartbeat once
// within the heartbeat timeout.
//
// Decision rule: the node is alive only if the RPC succeeds AND Ack=true.
// Ack=false means the agent itself says "I should not take work now" (e.g.
// shutting down) and counts as failure — checking only err==nil would treat
// such a node as alive.
//
// The pre-check result is valid for this call only and does not write the
// registry's last_seen — that is markSeen's job; letting a probe rewrite
// observed facts would conflate "agent reported alive" with "control-plane
// probe succeeded".
func (s *Scheduler) dialHeartbeat(ctx context.Context, t DispatchTarget) error {
	timeout := s.heartbeatTimeout()

	cfg := s.dial
	cfg.Addr = t.Node.Addr
	cfg.CallTimeout = timeout

	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client, closer, err := Dial(callCtx, cfg)
	if err != nil {
		return fmt.Errorf("节点 %s 建连失败(心跳时限 %s): %w", t.Node.NodeID, timeout, err)
	}
	defer func() { _ = closer() }()

	resp, err := client.Heartbeat(callCtx, &agentv1.HeartbeatRequest{NodeId: t.Node.NodeID})
	if err != nil {
		return fmt.Errorf("节点 %s 未在 %s 内回心跳: %w", t.Node.NodeID, timeout, err)
	}
	if !resp.GetAck() {
		return fmt.Errorf("节点 %s 回 ack=false(心跳时限 %s):agent 自认不该接活", t.Node.NodeID, timeout)
	}
	return nil
}
