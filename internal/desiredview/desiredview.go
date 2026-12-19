// Package desiredview projects the tx journal into the Current Desired View.
//
// The single source of truth for semantics is docs/desired-state-projection.md
// (daedalus-sdk#4 ruling):
//   - replay order = tx.List()'s total order over created_at/id, later writes win;
//   - the only commit point is applied: proposed/applying/failed/rolled_back contribute nothing;
//   - adapter→kind is a closed mapping table: out-of-table adapters are ignored, and
//     an in-table parse failure fails the whole projection (fail-closed);
//   - the view is a derived cache that can be deleted and rebuilt; rebuilding is a
//     full replay (no incremental watermark).
//
// The consumer is the future daedalus-controller; this package is side-effect-free
// and writes no files.
package desiredview

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/Daedalusys/daedalus-sdk/objectmodel"

	"github.com/Daedalusys/daedalus-core/internal/tx"
)

// adapterKinds is the closed adapter → resource kind mapping (kept in sync with
// the cmd/daedalus-tx registry; register new transactable kinds here and update
// the projection doc).
var adapterKinds = map[string]objectmodel.Kind{
	"service.set": objectmodel.KindService,
	"package.set": objectmodel.KindPackage,
}

// stepArgs is the minimal projection-side shape of known adapter args (two keys;
// unknown keys are rejected, matching each adapter's parse*Args injection guard).
// DesiredState is a pointer to distinguish missing from empty string: a missing
// key is corruption and must not project as an empty desired state.
type stepArgs struct {
	Name         string  `json:"name"`
	DesiredState *string `json:"desired_state"`
}

// Entry is one desired-view row: a resource's current desired state plus the ID
// of the last transaction that contributed it. SourceTx is the first real consumer
// of generation semantics.
type Entry struct {
	Kind         objectmodel.Kind `json:"kind"`
	Name         string           `json:"name"`
	DesiredState string           `json:"desired_state"`
	SourceTx     string           `json:"source_tx"`
}

type key struct{ kind, name string }

// View is the Current Desired View: a derived cache holding the read-only projection result.
type View struct{ m map[key]Entry }

// Get returns the current desired state for a resource; ok=false means no applied
// transaction has ever declared it.
func (v *View) Get(kind objectmodel.Kind, name string) (Entry, bool) {
	e, ok := v.m[key{string(kind), name}]
	return e, ok
}

// Entries returns all rows in ascending (kind, name) order (deterministic output
// for event/diff consumers).
func (v *View) Entries() []Entry {
	out := make([]Entry, 0, len(v.m))
	for _, e := range v.m {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// Project is a pure function that projects a transaction list (must already be
// in replay order) into a view. Out-of-table adapters are ignored (not object-model
// resources); in-table args parse failure fails the whole projection — never
// silently drop a desired state.
func Project(txs []*tx.Transaction) (*View, error) {
	v := &View{m: map[key]Entry{}}
	for _, t := range txs {
		if t == nil || t.Status != tx.StatusApplied {
			continue
		}
		for i, s := range t.Steps {
			kind, ok := adapterKinds[s.Adapter]
			if !ok {
				continue
			}
			a, err := parseArgs(s.Args)
			if err != nil {
				return nil, fmt.Errorf("desiredview: 事务 %s 第 %d 步(%s)args 损坏: %w", t.ID, i, s.Adapter, err)
			}
			v.m[key{string(kind), a.Name}] = Entry{
				Kind: kind, Name: a.Name, DesiredState: *a.DesiredState, SourceTx: t.ID,
			}
		}
	}
	return v, nil
}

// Load fully replays from dirs.TxRoot() (a corrupt journal fails; upper bound =
// number of transaction files).
func Load() (*View, error) {
	txs, err := tx.List()
	if err != nil {
		return nil, err
	}
	return Project(txs)
}

// ViewWithForTest is for tests only — production code must not call it.
// It builds a View directly from Entry rows, bypassing desiredview.Load's journal
// dependency. The "ViewWithForTest" prefix is the convention; review must reject
// any production caller.
func ViewWithForTest(entries []Entry) *View {
	m := make(map[key]Entry, len(entries))
	for _, e := range entries {
		m[key{string(e.Kind), e.Name}] = e
	}
	return &View{m: m}
}

func parseArgs(raw json.RawMessage) (stepArgs, error) {
	if len(raw) == 0 {
		return stepArgs{}, errors.New("args 为空")
	}
	var a stepArgs
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return stepArgs{}, err
	}
	if a.Name == "" {
		return stepArgs{}, errors.New("name 为空")
	}
	if a.DesiredState == nil {
		return stepArgs{}, errors.New("desired_state 缺失")
	}
	return a, nil
}
