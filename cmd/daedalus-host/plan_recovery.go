// plan_recovery.go renders the local recovery hints for a dirty plan.
// The control plane never executes remote rollbacks; see plan.go for the entrypoint.
package main

import (
	"strings"

	"github.com/Daedalusys/daedalus-core/internal/fleet"
	"github.com/Daedalusys/daedalus-sdk/objectmodel"
)

// recoveryFor returns local recovery hints only for dirty plans that already have
// nodes with landed changes -- the control plane never executes remote rollbacks
// (proto v1 has no rollback RPC; rollback is local).
//
// Hints branch by **node shape**: daedalus-tx is installed only in atomic images,
// so giving that command to an agent node points at a tool it does not have. Old
// run records have no node_kind (read as empty string) and are treated as atomic,
// keeping the existing command byte-identical.
func recoveryFor(status string, results []planResult) []planRecovery {
	out := []planRecovery{}
	if status != string(objectmodel.PlanStatusDirty) {
		return out
	}
	for _, r := range results {
		if r.Outcome != fleet.OutcomeN1.String() || r.TxID == "" {
			continue
		}
		cmd := "daedalus-tx rollback " + r.TxID
		if r.NodeKind == string(objectmodel.MachineKindAgent) {
			cmd = agentRecoveryCommand(r.IntentKind)
		}
		out = append(out, planRecovery{
			NodeID:  r.NodeID,
			TxID:    r.TxID,
			Command: cmd,
		})
	}
	return out
}

// agentRecoveryCommand gives a manual recovery hint for a **landed** change on an
// agent node. The agent side defines rollback points by kind: file has a single-file
// snapshot to restore; package / service have no automatic restore (spec §2) and
// can only point back at the package/service manager.
func agentRecoveryCommand(intentKind string) string {
	switch intentKind {
	case string(objectmodel.KindPackage):
		return "在目标机上用包管理器回退(dnf history undo <id> 或 apt-get -f install),细节见 agent 审计日志"
	case string(objectmodel.KindService):
		return "在目标机上用 systemctl 停掉对应单元,细节见 agent 审计日志"
	case string(objectmodel.KindFile):
		// This hint only appears when this node already landed successfully and the Plan
		// turned dirty because of another node, so it must not say "restored" -- the agent
		// did not roll back after the change succeeded, it only kept a single-file snapshot
		// before apply. What a human needs to know is how to copy it back.
		return "该文件在 apply 前已由 agent 快照(路径见 agent 审计日志),需回退时在目标机上把快照拷回原路径"
	}
	return "该变更在 agent 上没有自动还原手段,细节见 agent 审计日志"
}

// protoResultWord normalizes proto enum names into the SDK's frozen lowercase
// vocabulary (APPLY_INTENT_RESULT_SUCCESS -> success), sharing the cross-language
// contract with objectmodel.
func protoResultWord(name interface{ String() string }) string {
	return strings.ToLower(strings.TrimPrefix(name.String(), "APPLY_INTENT_RESULT_"))
}
