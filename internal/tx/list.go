// list.go — full journal enumeration, the read base for desired view projection (desiredview).
//
// Sort order is the projection replay order: ascending created_at, ties by ascending
// id (total order, deterministic replay). Entries whose file names fail the tx-id
// shape gate (stray files) are skipped without error; shape-valid entries that cannot
// be read/parsed mean a corrupt journal and are reported as errors (fail-closed, never
// silently drop a desired state).
package tx

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/Daedalusys/daedalus-sdk/dirs"
)

// List enumerates all transactions under root in replay order (reusing Load's read
// discipline: LOCK_SH, content id vs file-name consistency, full status-set validation).
func List() ([]*Transaction, error) {
	root, err := dirs.TxRoot()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("tx: 枚举日志根失败: %w", err)
	}
	var txs []*Transaction
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".json")
		if !txIDPattern.MatchString(id) {
			continue // a stray file is not a journal and does not participate in projection
		}
		t, err := Load(id)
		if err != nil {
			return nil, err
		}
		txs = append(txs, t)
	}
	sort.Slice(txs, func(i, j int) bool {
		if !txs[i].CreatedAt.Equal(txs[j].CreatedAt) {
			return txs[i].CreatedAt.Before(txs[j].CreatedAt)
		}
		return txs[i].ID < txs[j].ID
	})
	return txs, nil
}
