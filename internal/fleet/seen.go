// seen.go is the observation sidecar for node last_seen (seen.log).
//
// last_seen is a pure observation (no decision anywhere reads it), so it moved
// out of the identity table: markSeen appends one line to this append-only file,
// independent of the atomic whole-table replacement of nodes.jsonl. The read
// side folds the sidecar onto the identity table (last line per node wins);
// Put/Delete fold it into the identity table and clear the sidecar; when the
// line count crosses the threshold it compacts atomically.
//
// Durability is deliberately downgraded: appends do NOT fsync. A crash loses only
// recent last_seen increments and never node identity — do not add Sync here, as
// that would drag every dispatch back to waiting on disk. The read side tolerates
// only a trailing partial line (the sole product of not fsyncing); a corrupt
// middle line fails closed as real corruption.
package fleet

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	// seenFileName is the filename of the last_seen observation sidecar.
	seenFileName = "seen.log"
	// seenCompactFactor / seenCompactFloor define the compaction threshold:
	// compact only when line count exceeds max(factor×nodes, floor). The floor
	// absorbs flapping cost in small clusters — otherwise a few machines
	// dispatching back and forth would turn compaction (read + rewrite) into a
	// new hot path.
	seenCompactFactor = 4
	seenCompactFloor  = 1024
)

// seenEntry is one sidecar line: identity key and observed value only, never duplicating identity-table fields.
type seenEntry struct {
	NodeID       string `json:"node_id"`
	LastSeenUnix int64  `json:"last_seen_unix"`
}

// seenPath returns the observation sidecar file path.
func (r *Registry) seenPath() string {
	return filepath.Join(r.root, seenFileName)
}

// appendSeen appends one observation. One Write writes the whole line
// (including newline) without Sync: a partial line can only come from a crash
// and is tolerated by the read side at EOF.
func (r *Registry) appendSeen(nodeID string, unix int64) error {
	b, err := json.Marshal(seenEntry{NodeID: nodeID, LastSeenUnix: unix})
	if err != nil {
		return fmt.Errorf("fleet: 序列化 last_seen 失败: %w", err)
	}
	f, err := os.OpenFile(r.seenPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("fleet: 打开观测侧车 %s 失败: %w", r.seenPath(), err)
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		f.Close()
		return fmt.Errorf("fleet: 追加 last_seen 失败: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("fleet: 关闭观测侧车失败: %w", err)
	}
	return nil
}

// loadSeen scans the sidecar and returns node_id → last observed value. Later
// writes override earlier ones for the same node (take the last, not the max:
// under clock rollback the "last observation" is the truth).
func (r *Registry) loadSeen() (map[string]int64, error) {
	raw, err := os.ReadFile(r.seenPath())
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]int64{}, nil
		}
		return nil, fmt.Errorf("fleet: 读取观测侧车 %s 失败: %w", r.seenPath(), err)
	}

	seen := make(map[string]int64)
	lines := strings.Split(string(raw), "\n")
	for i, line := range lines {
		raw := strings.TrimSpace(line)
		if raw == "" {
			continue
		}
		var e seenEntry
		if err := json.Unmarshal([]byte(raw), &e); err != nil {
			// A trailing partial line can only be an incomplete write from a crash
			// and is skipped; content after it means middle-line corruption, which
			// must be reported rather than excused as "another crash".
			if onlyBlank(lines[i+1:]) {
				break
			}
			return nil, fmt.Errorf("fleet: 观测侧车 %s 第 %d 行非法: %w", r.seenPath(), i+1, err)
		}
		seen[e.NodeID] = e.LastSeenUnix
	}
	return seen, nil
}

// onlyBlank reports whether all remaining lines are blank (used to detect a trailing partial line).
func onlyBlank(lines []string) bool {
	for _, line := range lines {
		if strings.TrimSpace(line) != "" {
			return false
		}
	}
	return true
}

// foldSeen folds the sidecar onto the identity table (mutating LastSeenUnix in
// place). Only nodes already in the identity table are updated: stale deleted
// node_ids left in the sidecar must never resurrect a node.
func (r *Registry) foldSeen(nodes []Node) ([]Node, error) {
	seen, err := r.loadSeen()
	if err != nil {
		return nil, err
	}
	if len(seen) == 0 {
		return nodes, nil
	}
	for i := range nodes {
		if v, ok := seen[nodes[i].NodeID]; ok {
			nodes[i].LastSeenUnix = v
		}
	}
	return nodes, nil
}

// seenCompactThreshold returns the compaction threshold for the current node count.
func (r *Registry) seenCompactThreshold(nodes int) int {
	threshold := nodes * seenCompactFactor
	if threshold < seenCompactFloor {
		threshold = seenCompactFloor
	}
	return threshold
}

// countSeenLines counts lines only (no parsing): the compaction decision sits on
// markSeen's hot path and need not deserialize the whole sidecar. A trailing
// partial line without newline counts as one line (conservative; early
// compaction is harmless).
func (r *Registry) countSeenLines() (int, error) {
	raw, err := os.ReadFile(r.seenPath())
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("fleet: 读取观测侧车 %s 失败: %w", r.seenPath(), err)
	}
	n := bytes.Count(raw, []byte("\n"))
	if len(raw) > 0 && raw[len(raw)-1] != '\n' {
		n++
	}
	return n, nil
}

// compactSeen shrinks the sidecar to one line per observed node when the line
// count crosses the threshold. Compaction itself must also replace atomically
// (temp file → fsync → rename): a partial sidecar is treated as corruption by
// the read side.
func (r *Registry) compactSeen(nodes []Node) error {
	lines, err := r.countSeenLines()
	if err != nil {
		return err
	}
	if lines <= r.seenCompactThreshold(len(nodes)) {
		return nil
	}
	seen, err := r.loadSeen()
	if err != nil {
		return err
	}

	tmp, err := os.CreateTemp(r.root, ".seen-*.tmp")
	if err != nil {
		return fmt.Errorf("fleet: 建侧车临时文件失败: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after a successful rename

	w := bufio.NewWriter(tmp)
	for i := range nodes {
		v, ok := seen[nodes[i].NodeID]
		if !ok {
			continue
		}
		b, err := json.Marshal(seenEntry{NodeID: nodes[i].NodeID, LastSeenUnix: v})
		if err != nil {
			tmp.Close()
			return fmt.Errorf("fleet: 序列化 last_seen %s 失败: %w", nodes[i].NodeID, err)
		}
		if _, err := w.Write(append(b, '\n')); err != nil {
			tmp.Close()
			return fmt.Errorf("fleet: 写观测侧车失败: %w", err)
		}
	}
	if err := w.Flush(); err != nil {
		tmp.Close()
		return fmt.Errorf("fleet: 刷观测侧车失败: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("fleet: 同步观测侧车失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("fleet: 关闭侧车临时文件失败: %w", err)
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return fmt.Errorf("fleet: 设置观测侧车权限失败: %w", err)
	}
	if err := os.Rename(tmpName, r.seenPath()); err != nil {
		return fmt.Errorf("fleet: 原子替换观测侧车失败: %w", err)
	}
	return nil
}

// resetSeen clears the sidecar: the caller (Put/Delete) already folded
// observations into the identity table, so removing the file suffices.
func (r *Registry) resetSeen() error {
	if err := os.Remove(r.seenPath()); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("fleet: 清空观测侧车失败: %w", err)
	}
	return nil
}
