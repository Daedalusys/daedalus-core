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

// newGrantID 生成条子 id: g-<UTC 日期>-<8 位随机 hex>, 随机段用 crypto/rand。
// 做成变量是为了让「连续撞车」这条罕见分支能在测试里被直接走到。
var newGrantID = func(now time.Time) (string, error) {
	var raw [4]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("生成条子 id 失败: %v", err)
	}
	return fmt.Sprintf("g-%s-%s", now.UTC().Format("20060102"), hex.EncodeToString(raw[:])), nil
}

// grantsDir 解析条子目录: DAEDALUS_GRANTS_DIR 覆盖, 否则生产位置。
// 覆盖值必须是绝对路径 —— 相对路径会把条子写到调用者的工作目录, 与运行时目录约定不符。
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

// grantPath 拼出条子文件路径并做目录包含校验: id 来自命令行, 绝不许逃出条子目录。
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

// chownFile 是「把条子属主改成真实发起人」的唯一落点。抽成包级变量是为了让测试能
// 逐字断言 (path, uid): 非 root 下 chown 到自己本来就是 no-op, 否则这条承重门只测得到拒绝方向。
var chownFile = os.Chown

// writeGrantFile 原子写入条子文件并把属主改成真实发起人。
// 写入前先过消费侧同一个 Parse: 签发出去的文件必须能读回来。
func writeGrantFile(dir string, g *grant.Grant, ownerUID uint32) (string, error) {
	data, err := json.Marshal(g)
	if err != nil {
		return "", fmt.Errorf("序列化条子失败: %v", err)
	}
	if _, err := grant.Parse(data); err != nil {
		return "", fmt.Errorf("生成的条子未通过严格解析: %v", err)
	}
	// 生产目录由 tmpfiles 建好并 chgrp daedalus-signers; 这里只兜底不存在的情况。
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
	// chown 失败即整体失败: 否则条子会以当前 euid(常是 root)的属主签出, 身份就成了假的。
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

// grantAuditArgs 是签发/撤销审计的 args 最小集(与设计约定的键一致)。
// for_user 恒写(未绑定为空串), for_uid 只在有绑定时写: 审计链要能回答
// 「这张条子是给谁的」, 只记 issued_by 回答不了。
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

// stampGrant 发一条条子审计(尽力而为: 写失败静默, 与事务审计同纪律)。
func stampGrant(tool string, args map[string]any, outcome string) {
	_, _ = audit.LogAudit(audit.Entry{ //nolint:errcheck // 尽力而为, 不拖垮签发本体
		Identity: txIdentity,
		Tool:     tool,
		Args:     argsVal(args),
		Outcome:  outcome,
	})
}
