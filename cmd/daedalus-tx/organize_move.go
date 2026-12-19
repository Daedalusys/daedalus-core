package main

// organize_move.go -- organize.move transaction adapter (write channel of the
// daedalus.organize plugin).
//
// Three lifecycle stages (matching the Adapter contract in adapter.go):
//   - Propose: parse args -> validate each move's from (source, must exist) and
//     the deepest existing ancestor of to via pathguard.ValidateWritePath (so
//     writes cannot escape the allowlist or hit read-only system dirs); snapshot
//     from's {mode/size/sha256}; zero side effects.
//   - Apply: re-validate (defense in depth) -> MkdirAll(to's parent, idempotent)
//     -> os.Rename; any rename failure returns Returncode=1 with the failed target.
//   - Rollback: reverse-order os.Rename(to -> from), provided from's parent is
//     still within the allowlist and creatable; deleted subdirectory trees are
//     not restored (mkdir is not undone, matching issue #3 scope).
//
// Security constraints:
//   - Tier-2 write validation runs before any side effect, fail-closed;
//   - direct argv, no shell spawn;
//   - confirm_token validation happens in the plugin before spawning this
//     adapter; the tx layer does not see tokens.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Daedalusys/daedalus-core/internal/tx"
	"github.com/Daedalusys/daedalus-sdk/pathguard"
)

// organizeMoveArgs is the wire shape of step args (v1 single-level schema, unknown keys rejected).
type organizeMoveArgs struct {
	PlanID string              `json:"plan_id"`
	Moves  []organizeMoveEntry `json:"moves"`
}

// organizeMoveEntry is the input shape of one move. size_bytes/rule are audit context only and do not affect validation or side effects.
type organizeMoveEntry struct {
	From      string `json:"from"`
	To        string `json:"to"`
	SizeBytes int64  `json:"size_bytes"`
	Rule      string `json:"rule"`
}

// organizeSnapshot is the Propose-time snapshot of from for one move. sha256 is
// for drift detection/audit trails, not content restoration in Rollback (issue #3 scope).
type organizeSnapshot struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Mode   uint32 `json:"mode"`
	Size   int64  `json:"size_bytes"`
	SHA256 string `json:"sha256,omitempty"`
}

// organizeMoveBefore is the Propose-time snapshot collection (rollback basis:
// knowing from/to lets reverse os.Rename(to->from) restore the file layout).
type organizeMoveBefore struct {
	Snapshots []organizeSnapshot `json:"snapshots"`
}

// organizeMoveAfter is the proposed target-state view: the list of moves to apply.
type organizeMoveAfter struct {
	Moves []organizeMoveRecord `json:"moves"`
}

// organizeMoveRecord is the minimal after shape: only from/to, no size/hash redundancy.
type organizeMoveRecord struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// organizeMoveAdapter is a stateless shell; all three lifecycle stages are implemented here.
type organizeMoveAdapter struct{}

// parseOrganizeMoveArgs parses the boundary strictly (DisallowUnknownFields rejects injected extra keys).
func parseOrganizeMoveArgs(raw json.RawMessage) (organizeMoveArgs, error) {
	var in organizeMoveArgs
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return in, fmt.Errorf("invalid organize.move args: %w", err)
	}
	if dec.More() {
		return in, errors.New("invalid organize.move args: JSON 文档后有尾随数据")
	}
	if len(in.Moves) == 0 {
		return in, errors.New("organize.move requires at least one move")
	}
	for i, m := range in.Moves {
		if m.From == "" || m.To == "" {
			return in, fmt.Errorf("organize.move move[%d] 缺 from/to", i)
		}
		if m.From == m.To {
			return in, fmt.Errorf("organize.move move[%d] from == to %q 无效", i, m.From)
		}
	}
	return in, nil
}

// Propose validates and snapshots each from path with zero side effects (to is
// only created during Apply). to is validated via "deepest existing ancestor +
// ValidateWritePath": to may not exist yet (os.Rename creates it), but its
// parent must really exist and lie within the allowlist.
func (organizeMoveAdapter) Propose(_ context.Context, args json.RawMessage) (json.RawMessage, json.RawMessage, error) {
	in, err := parseOrganizeMoveArgs(args)
	if err != nil {
		return nil, nil, err
	}

	before := organizeMoveBefore{Snapshots: make([]organizeSnapshot, 0, len(in.Moves))}
	after := organizeMoveAfter{Moves: make([]organizeMoveRecord, 0, len(in.Moves))}
	for i, m := range in.Moves {
		fromSafe, err := pathguard.ValidateWritePath(m.From)
		if err != nil {
			return nil, nil, fmt.Errorf("organize.move move[%d] from 写二档拒绝 %q: %w", i, m.From, err)
		}
		canonicalTo, err := canonicalizeDest(m.To)
		if err != nil {
			return nil, nil, fmt.Errorf("organize.move move[%d] to 写二档拒绝 %q: %w", i, m.To, err)
		}
		// Defense in depth: if canonicalTo really exists, the upstream strategy
		// did not handle a conflict; reject (the strategy already handles
		// rename/skip/abort, so hitting this means drift).
		if _, err := os.Lstat(canonicalTo); err == nil {
			return nil, nil, fmt.Errorf("organize.move move[%d] to %q 已存在, 冲突未被前置 strategy 处理", i, canonicalTo)
		}
		info, err := os.Lstat(fromSafe)
		if err != nil {
			return nil, nil, fmt.Errorf("organize.move move[%d] from 不可读 %q: %w", i, fromSafe, err)
		}
		snap := organizeSnapshot{
			From: fromSafe,
			To:   canonicalTo,
			Mode: uint32(info.Mode().Perm()),
			Size: info.Size(),
		}
		if info.Mode().IsRegular() {
			sum, err := organizeSha256File(fromSafe)
			if err != nil {
				return nil, nil, fmt.Errorf("organize.move move[%d] 计算 sha256 失败 %q: %w", i, fromSafe, err)
			}
			snap.SHA256 = sum
		}
		before.Snapshots = append(before.Snapshots, snap)
		after.Moves = append(after.Moves, organizeMoveRecord{From: fromSafe, To: m.To})
	}

	beforeJSON, err := json.Marshal(before)
	if err != nil {
		return nil, nil, fmt.Errorf("organize.move 序列化 before 失败: %w", err)
	}
	afterJSON, err := json.Marshal(after)
	if err != nil {
		return nil, nil, fmt.Errorf("organize.move 序列化 after 失败: %w", err)
	}
	return beforeJSON, afterJSON, nil
}

// canonicalizeDest resolves to into an absolute path made of the real ancestor
// via EvalSymlinks plus the lexical tail. Purpose: block tricks like
// `link/../etc/x` that escape the allowlist through an intermediate symlink.
// Lexically, filepath.Dir(to) folds .., but that holds only for purely lexical
// paths; when an intermediate component is a symlink, the kernel interprets ..
// relative to the link target's parent, so lexical cleaning and kernel
// resolution diverge. Pinning the deepest existing ancestor with EvalSymlinks
// and reattaching the tail via filepath.Rel + Join ensures the kernel's parent
// is the same one validated. It also rejects relative paths, null bytes, and
// tails containing .. segments as layered defenses.
func canonicalizeDest(to string) (string, error) {
	if to == "" {
		return "", fmt.Errorf("dest must be non-empty")
	}
	if strings.ContainsRune(to, 0) {
		return "", fmt.Errorf("dest contains null byte")
	}
	if !strings.HasPrefix(to, "/") {
		return "", fmt.Errorf("dest must be absolute path: %q", to)
	}
	p := to
	for {
		parent := filepath.Dir(p)
		if parent == p {
			// Reached /, which always exists, but root is usually not in AllowedDirs, so reject.
			_, err := pathguard.ValidateWritePath(parent)
			return "", err
		}
		if _, err := os.Lstat(parent); err == nil {
			resolved, err := filepath.EvalSymlinks(parent)
			if err != nil {
				return "", fmt.Errorf("dest 父目录 %q 无法解析: %w", parent, err)
			}
			rel, err := filepath.Rel(parent, to)
			if err != nil {
				return "", fmt.Errorf("dest 尾段计算失败: %w", err)
			}
			if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return "", fmt.Errorf("dest %q 含 .. 段, 拒绝", to)
			}
			canonical := filepath.Join(resolved, rel)
			if _, err := pathguard.ValidateWritePath(resolved); err != nil {
				return "", err
			}
			return canonical, nil
		}
		p = parent
	}
}

// Apply re-validates, MkdirAll's the parent, then os.Rename.
func (organizeMoveAdapter) Apply(_ context.Context, step tx.Step) tx.OpResult {
	var before organizeMoveBefore
	if err := json.Unmarshal(step.BeforeState, &before); err != nil {
		return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("organize.move 解析 before 失败: %v", err)}
	}
	for _, snap := range before.Snapshots {
		// Defense in depth: re-validate from in case BeforeState was tampered with.
		if _, err := pathguard.ValidateWritePath(snap.From); err != nil {
			return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("organize.move Apply 写二档拒绝 from %q: %v", snap.From, err)}
		}
		// Re-canonicalize to in case BeforeState.To was tampered with or a link chain was swapped.
		canonicalTo, err := canonicalizeDest(snap.To)
		if err != nil {
			return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("organize.move Apply 写二档拒绝 to %q: %v", snap.To, err)}
		}
		if err := os.MkdirAll(filepath.Dir(canonicalTo), 0755); err != nil {
			return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("organize.move Apply 创建 to 父目录 %q 失败: %v", filepath.Dir(canonicalTo), err)}
		}
		if err := os.Rename(snap.From, canonicalTo); err != nil {
			return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("organize.move Apply rename %q → %q 失败: %v", snap.From, canonicalTo, err)}
		}
	}
	return tx.OpResult{Returncode: 0}
}

// Rollback renames in reverse order (to -> from) to rebuild the original layout;
// from's parent already existed at Propose time (the source file existed, so its
// parent did), and MkdirAll here is only idempotent insurance.
func (organizeMoveAdapter) Rollback(_ context.Context, step tx.Step) tx.OpResult {
	var before organizeMoveBefore
	if err := json.Unmarshal(step.BeforeState, &before); err != nil {
		return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("organize.move 解析 before 失败: %v", err)}
	}
	for i := len(before.Snapshots) - 1; i >= 0; i-- {
		snap := before.Snapshots[i]
		// from no longer exists after Apply; canonicalize and validate its deepest existing ancestor.
		canonicalFrom, err := canonicalizeDest(snap.From)
		if err != nil {
			return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("organize.move Rollback 写二档拒绝 from %q: %v", snap.From, err)}
		}
		if err := os.MkdirAll(filepath.Dir(canonicalFrom), 0755); err != nil {
			return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("organize.move Rollback 创建 from 父目录 %q 失败: %v", filepath.Dir(canonicalFrom), err)}
		}
		// If canonicalFrom already exists (extreme concurrency/manual intervention), stop without overwriting.
		if _, err := os.Lstat(canonicalFrom); err == nil {
			return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("organize.move Rollback from %q 已存在, 无法还原", canonicalFrom)}
		}
		if err := os.Rename(snap.To, canonicalFrom); err != nil {
			return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("organize.move Rollback rename %q → %q 失败: %v", snap.To, canonicalFrom, err)}
		}
	}
	return tx.OpResult{Returncode: 0}
}

// organizeSha256File streams the file digest (for drift detection/audit trails, not content backup).
func organizeSha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}
