package main

// disk_clean.go -- disk.clean transaction adapter (write channel of the
// daedalus.diskclean plugin).
//
// Three lifecycle stages (matching the Adapter contract in adapter.go):
//   - Propose: parse {paths []string} -> validate each path with tier-2
//     pathguard.ValidateWritePath (rejects read-only system dirs and sensitive
//     files, enforces full realpath) -> snapshot {path, mode, size, sha256} per
//     target (stat plus read for sha256 only, zero side effects).
//   - Apply: re-validate (defense in depth) -> os.Remove (files) or RemoveAll
//     (dirs) per path and return OpResult.
//   - Rollback: rebuild the inode from step.BeforeState (touch + restore mode);
//     contents are not restored (issue #1 excludes content restoration); rebuild
//     failure returns OpResult.Returncode=1.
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

	"github.com/Daedalusys/daedalus-core/internal/tx"
	"github.com/Daedalusys/daedalus-sdk/pathguard"
)

// diskCleanArgs is the wire shape of step args (v1 single-key schema, unknown keys rejected).
type diskCleanArgs struct {
	Paths []string `json:"paths"`
}

// diskSnapshot is the Propose-time snapshot of one target. Contents are not
// stored (SHA-256 is for drift detection, not content restoration). IsDir
// records the type bit (directory vs regular file) so Rollback rebuilds the
// correct inode type; recording only perm bits would downgrade directories to
// empty files.
type diskSnapshot struct {
	Path   string `json:"path"`
	Mode   uint32 `json:"mode"`
	Size   int64  `json:"size"`
	IsDir  bool   `json:"is_dir,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
}

// diskCleanBefore is the Propose-time snapshot collection (rollback basis).
type diskCleanBefore struct {
	Snapshots []diskSnapshot `json:"snapshots"`
}

// diskCleanAfter is the proposed target-state view: the list of deleted paths.
type diskCleanAfter struct {
	Deleted []string `json:"deleted"`
}

// diskCleanAdapter is a stateless shell; all three lifecycle stages are implemented here.
type diskCleanAdapter struct{}

// parseDiskCleanArgs parses the boundary strictly (DisallowUnknownFields rejects injected extra keys).
func parseDiskCleanArgs(raw json.RawMessage) (diskCleanArgs, error) {
	var in diskCleanArgs
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return in, fmt.Errorf("invalid disk.clean args: %w", err)
	}
	if dec.More() {
		return in, errors.New("invalid disk.clean args: JSON 文档后有尾随数据")
	}
	if len(in.Paths) == 0 {
		return in, errors.New("disk.clean requires at least one path")
	}
	return in, nil
}

// Propose validates and snapshots the target paths with zero side effects.
func (diskCleanAdapter) Propose(_ context.Context, args json.RawMessage) (json.RawMessage, json.RawMessage, error) {
	in, err := parseDiskCleanArgs(args)
	if err != nil {
		return nil, nil, err
	}

	before := diskCleanBefore{Snapshots: make([]diskSnapshot, 0, len(in.Paths))}
	after := diskCleanAfter{Deleted: make([]string, 0, len(in.Paths))}
	for _, p := range in.Paths {
		safe, err := pathguard.ValidateWritePath(p)
		if err != nil {
			return nil, nil, fmt.Errorf("disk.clean 写二档拒绝 %q: %w", p, err)
		}
		info, err := os.Lstat(safe)
		if err != nil {
			return nil, nil, fmt.Errorf("disk.clean 目标不可读 %q: %w", safe, err)
		}
		snap := diskSnapshot{
			Path:  safe,
			Mode:  uint32(info.Mode().Perm()),
			Size:  info.Size(),
			IsDir: info.IsDir(),
		}
		if info.Mode().IsRegular() {
			sum, err := sha256File(safe)
			if err != nil {
				return nil, nil, fmt.Errorf("disk.clean 计算 sha256 失败 %q: %w", safe, err)
			}
			snap.SHA256 = sum
		}
		before.Snapshots = append(before.Snapshots, snap)
		after.Deleted = append(after.Deleted, safe)
	}

	beforeJSON, err := json.Marshal(before)
	if err != nil {
		return nil, nil, fmt.Errorf("disk.clean 序列化 before 失败: %w", err)
	}
	afterJSON, err := json.Marshal(after)
	if err != nil {
		return nil, nil, fmt.Errorf("disk.clean 序列化 after 失败: %w", err)
	}
	return beforeJSON, afterJSON, nil
}

// Apply deletes targets (os.Remove for files; os.RemoveAll for directories) after re-validating tier-2 write rules.
func (diskCleanAdapter) Apply(_ context.Context, step tx.Step) tx.OpResult {
	var before diskCleanBefore
	if err := json.Unmarshal(step.BeforeState, &before); err != nil {
		return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("disk.clean 解析 before 失败: %v", err)}
	}
	for _, snap := range before.Snapshots {
		// Defense in depth: re-validate in Apply in case BeforeState was tampered with.
		if _, err := pathguard.ValidateWritePath(snap.Path); err != nil {
			return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("disk.clean Apply 写二档拒绝 %q: %v", snap.Path, err)}
		}
		if err := os.RemoveAll(snap.Path); err != nil {
			return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("disk.clean 删除 %q 失败: %v", snap.Path, err)}
		}
	}
	return tx.OpResult{Returncode: 0}
}

// Rollback rebuilds the inode (MkdirAll for dirs / OpenFile for files) and
// restores mode. Contents are not restored (see the file header). IsDir true
// rebuilds a directory, otherwise an empty file.
func (diskCleanAdapter) Rollback(_ context.Context, step tx.Step) tx.OpResult {
	var before diskCleanBefore
	if err := json.Unmarshal(step.BeforeState, &before); err != nil {
		return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("disk.clean 解析 before 失败: %v", err)}
	}
	for _, snap := range before.Snapshots {
		if snap.IsDir {
			if err := os.MkdirAll(snap.Path, os.FileMode(snap.Mode)); err != nil {
				return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("disk.clean 回滚重建目录 %q 失败: %v", snap.Path, err)}
			}
			if err := os.Chmod(snap.Path, os.FileMode(snap.Mode)); err != nil {
				return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("disk.clean 回滚恢复 mode %q 失败: %v", snap.Path, err)}
			}
			continue
		}
		f, err := os.OpenFile(snap.Path, os.O_CREATE|os.O_WRONLY, os.FileMode(snap.Mode))
		if err != nil {
			return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("disk.clean 回滚重建 %q 失败: %v", snap.Path, err)}
		}
		_ = f.Close()
		if err := os.Chmod(snap.Path, os.FileMode(snap.Mode)); err != nil {
			return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("disk.clean 回滚恢复 mode %q 失败: %v", snap.Path, err)}
		}
	}
	return tx.OpResult{Returncode: 0}
}

// sha256File streams the file digest (for snapshot drift detection, not content backup).
func sha256File(path string) (string, error) {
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
