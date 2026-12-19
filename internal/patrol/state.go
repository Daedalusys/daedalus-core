// state.go defines reading and writing cross-round state: the state file (one file per node)
// and this round's findings file (JSONL).
//
// Writes always do "temp file → fsync → rename" whole replacement: readers see either the old
// version or the new version, never a partial file.
package patrol

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// LoadState reads the previous round's active findings. State files are stored per node,
// keyed by item_id. A missing file means "first round, no state yet" and is not an error;
// a corrupt file always errors, and the caller decides whether to abort or preserve evidence
// and restart (round.go picks the latter: back up the original, continue without a baseline,
// never silently clear).
func LoadState(path string) (map[string]Finding, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]Finding{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取巡检状态 %s 失败: %w", path, err)
	}
	// Zero bytes or whitespace-only is the most likely truncation shape: treat it as a corrupt
	// file, not empty state — silently clearing state would make the next round report all old
	// problems as added.
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("巡检状态 %s 为空:疑似截断,不能当成没有状态", path)
	}
	var st map[string]Finding
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("解析巡检状态 %s 失败: %w", path, err)
	}
	if st == nil {
		st = map[string]Finding{}
	}
	// Keys must match each entry's self-reported item_id: a hand-edited or partially written file is not carried into the next round.
	for id, f := range st {
		if f.ItemID != id {
			return nil, fmt.Errorf("巡检状态 %s 的键 %q 与条目 item_id %q 不一致", path, id, f.ItemID)
		}
	}
	return st, nil
}

// quarantineState renames a corrupt state file to preserve evidence and returns the backup path.
// Rename rather than delete: the bad file itself is an investigation clue, and someone might
// want to restore last round's active items by hand. The backup name carries a timestamp; a
// repeat corruption in the same second overwrites the earlier bad file — both are corrupt, so
// no extra retention.
func quarantineState(path string, now time.Time) (string, error) {
	backup := fmt.Sprintf("%s.corrupt-%d", path, now.Unix())
	if err := os.Rename(path, backup); err != nil {
		return "", fmt.Errorf("备份损坏的巡检状态 %s 失败: %w", path, err)
	}
	return backup, nil
}

// SaveState replaces the state file as a whole. Keys from the previous round do not linger —
// state is a snapshot of "this round's active items", not a round-by-round append log. The
// write side checks the invariant the read side relies on: keys must equal each entry's
// self-reported item_id.
func SaveState(path string, st map[string]Finding) error {
	if st == nil {
		// Serializing a nil map yields null, too vague: write {} so it maps one-to-one to "no active items this round".
		st = map[string]Finding{}
	}
	for id, f := range st {
		if f.ItemID != id {
			return fmt.Errorf("巡检状态键 %q 与条目 item_id %q 不一致", id, f.ItemID)
		}
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化巡检状态失败: %w", err)
	}
	return writeFileAtomic(path, append(data, '\n'))
}

// ReadFindings reads one round's findings (JSONL, one per line). A missing file means
// "no findings this round"; any bad line errors — silently skipping would swallow findings.
//
// This file holds one **single node's** findings for a round, so the dedup key is only
// item_id (not (node, item_id)): each machine writes its own file, so nodes never collide
// in the same file.
func ReadFindings(path string) ([]Finding, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取发现文件 %s 失败: %w", path, err)
	}
	var out []Finding
	seen := make(map[string]struct{})
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var f Finding
		if err := json.Unmarshal([]byte(line), &f); err != nil {
			return nil, fmt.Errorf("解析发现文件 %s 第 %d 行失败: %w", path, i+1, err)
		}
		// A finding without an identity cannot participate in cross-round dedup; reject it outright.
		if f.ItemID == "" {
			return nil, fmt.Errorf("发现文件 %s 第 %d 行缺 item_id", path, i+1)
		}
		// One checklist item may have only one finding per round. Duplicates would make four-way
		// classification count the same item as both recovered and ongoing (or as two added items),
		// yielding a self-contradictory email; the model calling report_finding twice hits this.
		if _, dup := seen[f.ItemID]; dup {
			return nil, fmt.Errorf("发现文件 %s 第 %d 行的 item_id %q 重复:同一项一轮只能有一条发现", path, i+1, f.ItemID)
		}
		seen[f.ItemID] = struct{}{}
		out = append(out, f)
	}
	return out, nil
}

// WriteFindings writes one round's findings (JSONL, one per line) with atomic whole-file
// replacement. The write side checks the invariant the read side relies on: item_id must be
// non-empty and unique — otherwise the file could not be read back by ReadFindings next round
// and the whole patrol round would fail.
func WriteFindings(path string, findings []Finding) error {
	var buf bytes.Buffer
	seen := make(map[string]struct{}, len(findings))
	for i, f := range findings {
		if f.ItemID == "" {
			return fmt.Errorf("第 %d 条发现缺 item_id,不能落盘", i+1)
		}
		if _, dup := seen[f.ItemID]; dup {
			return fmt.Errorf("第 %d 条发现的 item_id %q 重复:同一项一轮只能有一条发现", i+1, f.ItemID)
		}
		seen[f.ItemID] = struct{}{}
		line, err := json.Marshal(f)
		if err != nil {
			return fmt.Errorf("序列化发现失败: %w", err)
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return writeFileAtomic(path, buf.Bytes())
}

// writeFileAtomic writes a complete file: temp file in the same directory → fsync → rename.
// Parent directories are created too, so callers need not mkdir first.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("创建目录 %s 失败: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("在 %s 创建临时文件失败: %w", dir, err)
	}
	tmpName := tmp.Name()
	// After a successful rename this Remove silently fails; on failure paths it cleans up the leftover temp file.
	defer func() { _ = os.Remove(tmpName) }()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("写入 %s 失败: %w", tmpName, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("同步 %s 失败: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("关闭 %s 失败: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("替换 %s 失败: %w", path, err)
	}
	return nil
}
