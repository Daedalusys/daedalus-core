// Package integration_test is the issue #37 end-to-end integration test: in one process it exercises SDK
// rotation/archival/cross-archive verification + core tx across rotation + state cross-generation reads,
// proving the spec §7 acceptance mapping is observable.
package integration_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Daedalusys/daedalus-sdk/audit"
	"github.com/Daedalusys/daedalus-sdk/state"
)

// noopAttrs avoids needing root to inject the attrs required by audit rotation.
type noopAttrs struct{}

func (noopAttrs) HasAppend(string) (bool, error) { return false, nil }
func (noopAttrs) ClearAppend(string) error       { return nil }
func (noopAttrs) SetAppend(string) error         { return nil }

// TestE2E_AuditChainIntactAcrossRotation: write -> force rotation -> write -> verify across archives,
// expecting the full-chain count to be right and prev_hash to continue.
func TestE2E_AuditChainIntactAcrossRotation(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "audit.jsonl")
	archiveDir := filepath.Join(dir, "archive")
	orig := audit.CurrentAppendOnlyOps()
	audit.SetAppendOnlyOps(noopAttrs{})
	t.Cleanup(func() { audit.SetAppendOnlyOps(orig) })

	var last string
	for i := 0; i < 50; i++ {
		rec, err := audit.LogAudit(audit.Entry{Tool: "t", LogPath: logPath})
		if err != nil {
			t.Fatal(err)
		}
		last = rec.EntryHash
	}
	if _, err := audit.Rotate(audit.RotateOptions{LogPath: logPath, ArchiveDir: archiveDir, Force: true}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		rec, err := audit.LogAudit(audit.Entry{Tool: "t", LogPath: logPath})
		if err != nil {
			t.Fatal(err)
		}
		if rec.PrevHash != last {
			t.Fatalf("断链: prev=%s want %s", rec.PrevHash, last)
		}
		last = rec.EntryHash
	}
	n, err := audit.VerifyChain(logPath, archiveDir)
	if err != nil {
		t.Fatalf("VerifyChain: %v", err)
	}
	if n != 100 {
		t.Fatalf("want 100, got %d", n)
	}
}

// TestE2E_TxChainCrossesRotation: a transaction crosses rotation (begin archived, apply active);
// daedalus-tx via audit.OpenLog still links the chain correctly; the prev_hash obtained by the simulated scan
// must be begin's entry_hash, not GenesisHash.
func TestE2E_TxChainCrossesRotation(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "audit.jsonl")
	archiveDir := filepath.Join(dir, "archive")
	orig := audit.CurrentAppendOnlyOps()
	audit.SetAppendOnlyOps(noopAttrs{})
	t.Cleanup(func() { audit.SetAppendOnlyOps(orig) })

	txID := "0a1b2c3d4e5f6071"
	beginRec, err := audit.LogAudit(audit.Entry{
		Identity: "daedalus-tx", Tool: "daedalus_tx_begin",
		TxID: txID, TxStep: 0, LogPath: logPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := audit.Rotate(audit.RotateOptions{LogPath: logPath, ArchiveDir: archiveDir, Force: true}); err != nil {
		t.Fatal(err)
	}
	r, err := audit.OpenLog(logPath, audit.NewestFirst)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var maxStep int
	var prevHash string
	for {
		rec, err := r.Next()
		if err != nil {
			break
		}
		if rec.TxID == txID && rec.TxStep >= maxStep {
			maxStep, prevHash = rec.TxStep, rec.EntryHash
		}
	}
	if maxStep != 0 {
		t.Fatalf("begin 应在归档里, maxStep=0, got %d", maxStep)
	}
	if prevHash != beginRec.EntryHash {
		t.Fatalf("跨归档应找到 begin 尾哈希, got %s want %s", prevHash, beginRec.EntryHash)
	}
	// Write apply using this tail hash: if archiving is missed, apply's tx_prev_hash links a non-tx record
	// and Verify breaks the chain.
	applyRec, err := audit.LogAudit(audit.Entry{
		Identity: "daedalus-tx", Tool: "daedalus_tx_apply",
		TxID: txID, TxStep: 1, TxPrevHash: prevHash, LogPath: logPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := audit.VerifyChain(logPath, archiveDir); err != nil {
		t.Fatalf("tx 跨轮转后整链应过 VerifyChain, got %v", err)
	}
	_ = applyRec
}

// TestE2E_StateCrossGeneration: write 5 entries with a large threshold, SetMaxSizeBytes(1) triggers one
// rotation, then write 1 more; Read across .1 + active should return 6 entries (no drift false-positive window).
func TestE2E_StateCrossGeneration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.jsonl")
	t.Setenv("DAEDALUS_STATE_PATH", path)
	state.SetMaxSizeBytes(0) // default large threshold
	t.Cleanup(func() { state.SetMaxSizeBytes(0) })
	for i := 0; i < 5; i++ {
		if err := state.Log(state.StateEntry{
			Kind: "k", Name: nameN(i), ObservedAt: time.Now(),
			Payload: json.RawMessage(`{"x":"y"}`),
		}); err != nil {
			t.Fatal(err)
		}
	}
	state.SetMaxSizeBytes(1) // next write triggers rotation
	if err := state.Log(state.StateEntry{
		Kind: "k", Name: nameN(5), ObservedAt: time.Now(),
		Payload: json.RawMessage(`{"x":"y"}`),
	}); err != nil {
		t.Fatal(err)
	}
	entries, err := state.Read(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 6 {
		t.Fatalf("want 6 跨代, got %d", len(entries))
	}
}

func nameN(i int) string { return "n" + itoa(i) }
func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	s := ""
	for i > 0 {
		s = string(rune('0'+i%10)) + s
		i /= 10
	}
	return s
}

// Ensure the state path ownership before triggering SetMaxSizeBytes tests (avoid cross-talk with other package tests).
func TestMain(m *testing.M) {
	os.Exit(m.Run())
}
