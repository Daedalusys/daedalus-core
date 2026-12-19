package main

// policy_set_exec.go -- file I/O and path-resolution helper layer for policy.set.
//
// policy_set.go orchestrates the three lifecycle stages; this file does the
// mechanical work: the policyFilePath seam, atomic writes (so "written but not
// effective" cannot happen), ref path resolution, and sha256 verification. The
// cross-repo SDK policy.DisabledSentinel is the single source of truth for
// sentinel bytes (avoiding literal drift across repos).

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Daedalusys/daedalus-sdk/policy"
)

// policyFilePath is policy.set's read/write target. Production is
// `/opt/daedalus/shared/policy.toml`; tests override and restore via t.Cleanup
// (same contract as systemctlUserBinary / podmanExecutable). It is a var to
// allow test injection, with a default equal to the SDK's policy.ProductionPath.
var policyFilePath = policy.ProductionPath

// policyScopeRejectMsg is the euid!=0 rejection shared by all three stages (pinned verbatim; tests and AGENTS.md reference it).
const policyScopeRejectMsg = "policy.set requires root (euid=0) to write /opt/daedalus/shared/policy.toml"

// policyImmutableNodeRejectMsg is the verbatim rejection for policy.set on
// immutable (bootc) nodes, shared by all three stages. The wording names both
// why it is unavailable and the right channel -- real-machine probes check words
// like immutable / bootc upgrade for a clear fail-closed rather than a traceback.
const policyImmutableNodeRejectMsg = "policy.set 在 immutable(bootc)节点上不可用:atomic 节点的 / 是 composefs 只读,策略真源在镜像内(只读副本);改策略走镜像重建 + bootc upgrade(新部署 + bootc rollback)"

// rejectPolicyImmutableNode is the fail-closed gate shared by all three policy.set
// stages, isomorphic to package.set's rejectImmutableNode: on bootc/atomic nodes
// / is a read-only composefs mount, policy.toml cannot be written, and policy
// changes require an image rebuild + bootc upgrade. Rejection must happen before
// any snapshot / ref resolution / disk write.
func rejectPolicyImmutableNode() error {
	if immutableNode() {
		return errors.New(policyImmutableNodeRejectMsg)
	}
	return nil
}

// readPolicyFileBytes reads the whole file; missing -> (nil, nil) (not an error:
// Propose uses it only for loaded, absent does not care about content). Other
// read errors propagate.
func readPolicyFileBytes(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取 %s 失败: %w", path, err)
	}
	return data, nil
}

// writePolicyFileAtomic does write + read-back sha256 verification in two steps:
//  1. write `<path>.tmp.<rand>` -> Sync -> Rename -> parent dir Sync (atomic on one fs);
//  2. read back and compute sha256, which must equal sha256Hex(content).
//     Any failure returns an error so the caller sets OpResult.Returncode=1.
func writePolicyFileAtomic(path string, content []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp.*")
	if err != nil {
		return fmt.Errorf("创建临时文件失败: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() {
		// Clean up leftover tmp on failure (after successful Rename the path is gone, so cleanup is a no-op)
		_ = os.Remove(tmpPath)
	}()
	if _, err := tmp.Write(content); err != nil {
		tmp.Close()
		return fmt.Errorf("写临时文件失败: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("临时文件 fsync 失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("关闭临时文件失败: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename 失败: %w", err)
	}
	// fsync the parent directory (required for rename durability on ext4/xfs)
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
	// Read-back sha256 verification (guards against "written but not effective")
	got, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("读回校验失败: %w", err)
	}
	if sha256Hex(got) != sha256Hex(content) {
		return fmt.Errorf("write verify failed: sha256 mismatch (expected %s, got %s)",
			sha256Hex(content), sha256Hex(got))
	}
	return nil
}

// policyPathResolve resolves ref (relative to baseDir) into a cleaned absolute
// path, **rejecting**:
//   - absolute paths (starting with /)
//   - any `..` backtracking segment
//   - results outside baseDir
//
// Symlinks are not resolved (deferred to v2; v1 assumes ref paths live in the
// same repo dir as the trusted manifest).
func policyPathResolve(ref, baseDir string) (string, error) {
	if filepath.IsAbs(ref) {
		return "", fmt.Errorf("content_ref must be a relative path, got absolute %q", ref)
	}
	if strings.Contains(ref, "..") {
		return "", fmt.Errorf("content_ref must not contain '..': %q", ref)
	}
	base, err := filepath.Abs(baseDir)
	if err != nil {
		return "", fmt.Errorf("解析 base dir 失败: %w", err)
	}
	abs := filepath.Clean(filepath.Join(base, ref))
	rel, err := filepath.Rel(base, abs)
	if err != nil {
		return "", fmt.Errorf("ref 路径解析失败: %w", err)
	}
	if strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == ".." {
		return "", fmt.Errorf("content_ref escapes base dir: %q", ref)
	}
	return abs, nil
}

// sha256Hex computes the sha256 hex digest (lowercase, no 0x prefix).
func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// detectSentinel strictly prefix-matches the SDK DisabledSentinel (blocks wrapped-sentinel bypasses).
func detectSentinel(data []byte) bool {
	return bytes.HasPrefix(data, []byte(policy.DisabledSentinel))
}
