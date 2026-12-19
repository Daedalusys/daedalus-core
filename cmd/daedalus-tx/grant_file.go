package main

// grant_file.go generates grant IDs, resolves the grants dir, writes grant files atomically, and records grant audits.

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Daedalusys/daedalus-sdk/audit"
	"github.com/Daedalusys/daedalus-sdk/grant"
)

// newGrantID generates a grant id: g-<UTC date>-<8 random hex chars>, with the
// random part from crypto/rand. It is a variable so the rare repeated-collision
// branch can be exercised directly in tests.
var newGrantID = func(now time.Time) (string, error) {
	var raw [4]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("生成条子 id 失败: %v", err)
	}
	return fmt.Sprintf("g-%s-%s", now.UTC().Format("20060102"), hex.EncodeToString(raw[:])), nil
}

// grantsDir resolves the grants directory: DAEDALUS_GRANTS_DIR overrides, else
// the production location. The override must be absolute -- a relative path
// would write grants into the caller's working directory, violating the
// runtime directory convention.
func grantsDir() (string, error) {
	v := os.Getenv(envGrantsDir)
	if v == "" {
		return defaultGrantsDir, nil
	}
	if !filepath.IsAbs(v) {
		return "", fmt.Errorf("%s=%q 非法: 必须是绝对路径(否则条子会落到当前工作目录)", envGrantsDir, v)
	}
	return v, nil
}

// grantPath builds the grant file path and checks containment: id comes from
// the command line and must never escape the grants directory.
func grantPath(dir, id string) (string, error) {
	if id == "" {
		return "", fmt.Errorf("条子 id 不能为空")
	}
	if id == "." || id == ".." || strings.ContainsAny(id, "/\\\x00") {
		return "", fmt.Errorf("条子 id %q 非法(不得含路径分隔符或取值为 . / ..)", id)
	}
	for _, r := range id {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("条子 id %q 非法(不得含控制字符)", id)
		}
	}
	path := filepath.Join(dir, id+".json")
	if filepath.Dir(path) != filepath.Clean(dir) {
		return "", fmt.Errorf("条子 id %q 非法(解析后逃出条子目录)", id)
	}
	return path, nil
}

// chownFile is the single point that sets the grant owner to the real issuer.
// It is a package-level variable so tests can assert (path, uid) verbatim:
// non-root chown to self is a no-op, so otherwise the load-bearing guard could
// only be tested on the rejection side.
var chownFile = os.Chown

// writeGrantFile atomically writes the grant file and sets its owner to the
// real issuer. Before writing it runs the consumer's Parse: an issued file must
// read back.
func writeGrantFile(dir string, g *grant.Grant, ownerUID uint32) (string, error) {
	data, err := json.Marshal(g)
	if err != nil {
		return "", fmt.Errorf("序列化条子失败: %v", err)
	}
	if _, err := grant.Parse(data); err != nil {
		return "", fmt.Errorf("生成的条子未通过严格解析: %v", err)
	}
	// Production creates the directory via tmpfiles with group daedalus-signers; MkdirAll only covers absence.
	if err := os.MkdirAll(dir, 0o775); err != nil {
		return "", fmt.Errorf("创建条子目录 %s 失败: %v", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".grant-*.tmp")
	if err != nil {
		return "", fmt.Errorf("在 %s 建临时文件失败: %v", dir, err)
	}
	tmpPath := tmp.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("写条子失败: %v", err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("设置条子权限失败: %v", err)
	}
	// Any chown failure fails the whole write: otherwise the grant would be issued owned by the current euid (often root), faking identity.
	if err := chownFile(tmpPath, int(ownerUID), -1); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("把条子属主改成 uid=%d 失败(身份=文件属主, 不能退化成签发进程的 uid): %v", ownerUID, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("flush 条子失败: %v", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("关闭条子临时文件失败: %v", err)
	}
	final := filepath.Join(dir, g.ID+".json")
	if err := os.Rename(tmpPath, final); err != nil {
		return "", fmt.Errorf("落位条子 %s 失败: %v", final, err)
	}
	renamed = true
	return final, nil
}

// grantAuditArgs is the minimal audit args set for issue/revoke (keys match the
// design). for_user is always written (empty when unbound), while for_uid is
// written only when bound: the audit chain must answer who the grant is for,
// which issued_by alone cannot do.
func grantAuditArgs(g *grant.Grant) map[string]any {
	args := map[string]any{
		"grant_id":    g.ID,
		"scope":       g.Scope,
		"ttl_seconds": int64(g.ExpiresAt.Sub(g.IssuedAt) / time.Second),
		"max_uses":    g.MaxUses,
		"issued_by":   g.IssuedBy,
		"for_user":    g.ForUser,
	}
	if g.ForUID != nil {
		args["for_uid"] = *g.ForUID
	}
	return args
}

// stampGrant records a grant audit entry (best effort: write failures are silent, same discipline as transaction audit).
func stampGrant(tool string, args map[string]any, outcome string) {
	_, _ = audit.LogAudit(audit.Entry{ //nolint:errcheck // 尽力而为, 不拖垮签发本体
		Identity: txIdentity,
		Tool:     tool,
		Args:     argsVal(args),
		Outcome:  outcome,
	})
}
