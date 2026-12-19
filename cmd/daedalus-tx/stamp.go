package main

// stamp.go -- transaction audit stamping + cross-process transaction chaining.
//
// Stamping rules:
//   - Only begin (step 0), apply (steps 1..N ascending), and rollback (steps
//     N+1..) carry Entry.TxID/TxStep;
//   - propose, status, and resolve emit **empty-TxID** entries (tx-id only in the args object);
//   - identity=daedalus-tx, tool=daedalus_tx_<sub>; fired best-effort (write
//     failures are silent and never fail the subcommand), mirroring hostAudit
//     in daedalus-host/main.go.
//
// Cross-process chaining: begin/apply/rollback are **different processes**, so a
// transaction step's tx_prev_hash must point at the entry_hash of this
// transaction's previous in-tx record. At apply/rollback start this CLI **scans
// once** over the audit log tail for the transaction's max tx_step and its
// entry_hash (prevHash), then links subsequent in-process steps locally with the
// rec.EntryHash returned by LogAudit (no rescanning). begin's genesis
// tx_prev_hash is seeded inside the SDK audit package's flock (LogAudit:
// TxID!=""&&TxPrevHash=="" -> lastNonTxRecord).

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/Daedalusys/daedalus-sdk/audit"
)

// argsVal serializes a map into audit args as *audit.Value, falling back to the raw string on encoding failure (should not happen).
func argsVal(m map[string]any) *audit.Value {
	data, err := json.Marshal(m)
	if err != nil {
		return audit.NewString(fmt.Sprint(m))
	}
	v, err := audit.ParseValue(string(data))
	if err != nil {
		return audit.NewString(string(data))
	}
	return v
}

// stampPlain emits an **empty-TxID** outer transaction audit entry (propose/status/resolve): tx-id only in args. Best-effort: write failures are silently ignored ("" means not persisted, callers ignore it).
func stampPlain(sub, id, outcome string) {
	_, _ = audit.LogAudit(audit.Entry{ //nolint:errcheck // 尽力而为, 与 hostAudit 同纪律
		Identity: txIdentity,
		Tool:     "daedalus_tx_" + sub,
		Args:     argsVal(map[string]any{"tx_id": id}),
		Outcome:  outcome,
	})
}

// stampTx emits a **stamped** transaction entry (begin/apply/rollback) carrying
// TxID/TxStep/TxPrevHash. When prevHash is empty and step==0 (begin), LogAudit
// seeds genesis; apply/rollback pass an explicit prevHash. Returns the persisted
// record's entry_hash (for local chaining to the next step); write failure
// returns "" (the chain breaks here and later steps degrade to genesis seeding,
// consistent with best-effort audit; primary side effects still apply).
func stampTx(sub, id string, step int, prevHash, outcome string, extra map[string]any) string {
	m := map[string]any{"tx_id": id}
	for k, v := range extra {
		m[k] = v
	}
	rec, err := audit.LogAudit(audit.Entry{
		Identity:   txIdentity,
		Tool:       "daedalus_tx_" + sub,
		Args:       argsVal(m),
		Outcome:    outcome,
		TxID:       id,
		TxStep:     step,
		TxPrevHash: prevHash,
	})
	if err != nil || rec == nil {
		return ""
	}
	return rec.EntryHash
}

// txTail is the transaction audit chain tail: the previous in-tx record's entry_hash and its tx_step.
type txTail struct {
	prevHash string
	maxStep  int
}

// scanTxTail scans the audit log (**across active + archived segments**,
// newest-first) and returns this tx-id's **max step** and its entry_hash. It
// uses OpenLog(NewestFirst) to hit the active/latest segment first, so normal
// transactions short-circuit there. No match (or missing log) -> zero txTail
// (empty prevHash, maxStep 0), so callers start the next entry at step 1 with
// empty genesis (seeded by LogAudit). Non-EOF read errors are tolerated and
// skipped (consistent with best-effort posture).
func scanTxTail(txID string) txTail {
	r, err := audit.OpenLog(audit.DefaultLogPath(), audit.NewestFirst)
	if err != nil {
		return txTail{}
	}
	defer r.Close()
	tail := txTail{maxStep: 0}
	for {
		rec, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			continue
		}
		if rec.TxID != txID {
			continue
		}
		if rec.TxStep >= tail.maxStep {
			tail.maxStep, tail.prevHash = rec.TxStep, rec.EntryHash
		}
	}
	return tail
}
