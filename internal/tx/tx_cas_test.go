// CAS (compare-and-swap) regression tests: prove that "two processes each holding a
// log snapshot" can no longer overwrite each other. Before CAS these cases were a
// **false green** — flock only serialized the write instant, so the later writer
// silently overwrote the earlier one (read-modify-write lost update); the state
// machine appeared to advance while authority on disk was already lost.
// All isolated via t.Setenv("DAEDALUS_TX_DIR", t.TempDir()); real system paths are never touched.
package tx

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// TestTx_CAS_StaleTerminalWriteRejected reproduces the reported sequence:
// after the apply process MarkApplying, the resolve process marks failed, and the
// apply process's MarkApplied must be rejected (the old implementation returned nil
// and rewrote the on-disk terminal state back to applied).
func TestTx_CAS_StaleTerminalWriteRejected(t *testing.T) {
	dir := useTxDir(t)
	tx := mustBegin(t)

	applier, err := Load(tx.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := applier.MarkApplying(); err != nil {
		t.Fatal(err)
	}

	resolver, err := Load(tx.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := resolver.MarkFailed(); err != nil {
		t.Fatalf("resolve 侧 applying→failed 应合法: %v", err)
	}

	if err := applier.MarkApplied(); !errors.Is(err, ErrConcurrentModify) {
		t.Fatalf("迟到的 applied 写回必须撞 ErrConcurrentModify,实得: %v", err)
	}
	// Then: the on-disk terminal state is still failed and the in-memory state rolled back (no divergence).
	if got := journalStatus(t, dir, tx.ID); got != string(StatusFailed) {
		t.Fatalf("盘上终态被覆盖: %s(want %s)", got, StatusFailed)
	}
	if applier.Status != StatusApplying {
		t.Fatalf("失败的 mark 必须回退内存态: %s", applier.Status)
	}
}

// TestTx_CAS_ExactlyOneWinnerPerBaseline advances two snapshots of the same baseline
// concurrently: exactly one write-back succeeds; losers get ErrConcurrentModify instead
// of silently losing writes.
func TestTx_CAS_ExactlyOneWinnerPerBaseline(t *testing.T) {
	useTxDir(t)
	tx := mustBegin(t)

	const n = 6
	docs := make([]*Transaction, n)
	for i := range docs {
		loaded, err := Load(tx.ID)
		if err != nil {
			t.Fatal(err)
		}
		docs[i] = loaded
	}
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range docs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errs[i] = docs[i].MarkApplying()
		}(i)
	}
	close(start)
	wg.Wait()

	winners := 0
	for i, err := range errs {
		switch {
		case err == nil:
			winners++
		case errors.Is(err, ErrConcurrentModify):
		default:
			t.Fatalf("败者[%d] 必须是 ErrConcurrentModify,实得: %v", i, err)
		}
	}
	if winners != 1 {
		t.Fatalf("同一基线必须恰有 1 个写回成功,实得 %d", winners)
	}
}

// TestTx_Save_DetectsExternalTampering: while a snapshot is held, the log is rewritten
// externally (valid new content, torn JSON, or truncated) — all three must refuse to
// overwrite, and refusal happens before truncation.
func TestTx_Save_DetectsExternalTampering(t *testing.T) {
	dir := useTxDir(t)
	path := func(id string) string { return filepath.Join(dir, id+".json") }

	t.Run("外部合法改写", func(t *testing.T) {
		tx := mustBegin(t)
		loaded, err := Load(tx.ID)
		if err != nil {
			t.Fatal(err)
		}
		other, err := Load(tx.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := other.Append(Step{Adapter: "service.set"}); err != nil {
			t.Fatal(err)
		}
		if err := loaded.Append(Step{Adapter: "pkg.set"}); !errors.Is(err, ErrConcurrentModify) {
			t.Fatalf("基线已分歧的追加必须被拒,实得: %v", err)
		}
		final, err := Load(tx.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(final.Steps) != 1 || final.Steps[0].Adapter != "service.set" {
			t.Fatalf("胜者步骤被覆盖: %+v", final.Steps)
		}
	})

	t.Run("外部损坏", func(t *testing.T) {
		tx := mustBegin(t)
		loaded, err := Load(tx.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path(tx.ID), []byte(`{"id":`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := loaded.MarkApplying(); !errors.Is(err, ErrJournalCorrupt) {
			t.Fatalf("半截 JSON 必须命中 ErrJournalCorrupt,实得: %v", err)
		}
	})

	t.Run("外部清空", func(t *testing.T) {
		tx := mustBegin(t)
		loaded, err := Load(tx.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path(tx.ID), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := loaded.MarkApplying(); !errors.Is(err, ErrJournalCorrupt) {
			t.Fatalf("空日志必须命中 ErrJournalCorrupt,实得: %v", err)
		}
		// Refusal must not leave in-memory state out of sync with disk.
		if loaded.Status != StatusProposed {
			t.Fatalf("写失败后内存态未回退: %s", loaded.Status)
		}
	})
}

// TestTx_Save_RequiresBaseline: an in-memory transaction without a baseline (not
// obtained via Begin/Load) must never overwrite an existing on-disk log — without
// this gate a bare constructed Transaction would be a CAS-bypass backdoor.
func TestTx_Save_RequiresBaseline(t *testing.T) {
	dir := useTxDir(t)
	tx := mustBegin(t)
	if err := tx.MarkApplying(); err != nil {
		t.Fatal(err)
	}
	bare := &Transaction{ID: tx.ID, CreatedAt: tx.CreatedAt, Status: StatusApplied, journalPath: filepath.Join(dir, tx.ID+".json")}
	err := bare.save()
	if !errors.Is(err, ErrConcurrentModify) {
		t.Fatalf("无基线写盘必须被拒,实得: %v", err)
	}
	if got := journalStatus(t, dir, tx.ID); got != string(StatusApplying) {
		t.Fatalf("盘上状态被裸事务覆盖: %s", got)
	}
}

// TestTx_CAS_ReloadResumesWrite: CAS refuses rather than deadlocks — reloading gets a
// fresh baseline and writes can resume.
func TestTx_CAS_ReloadResumesWrite(t *testing.T) {
	dir := useTxDir(t)
	tx := mustBegin(t)
	stale, err := Load(tx.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Append(Step{Adapter: "service.set"}); err != nil {
		t.Fatal(err)
	}
	if err := stale.Append(Step{Adapter: "pkg.set"}); !errors.Is(err, ErrConcurrentModify) {
		t.Fatalf("过期快照追加必须被拒,实得: %v", err)
	}

	fresh, err := Load(tx.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := fresh.Append(Step{Adapter: "pkg.set"}); err != nil {
		t.Fatalf("重新载入后应可续写: %v", err)
	}
	var doc struct {
		Steps []Step `json:"steps"`
	}
	if err := json.Unmarshal(readJournalRaw(t, dir, tx.ID), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Steps) != 2 || doc.Steps[1].Adapter != "pkg.set" || doc.Steps[1].Index != 1 {
		t.Fatalf("续写后的步骤序列不符: %+v", doc.Steps)
	}
}
