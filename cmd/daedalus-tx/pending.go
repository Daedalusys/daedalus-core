package main

// pending.go -- the third-tier human gate: pending requests + approval.
//
// Contract lives in the SDK pending package; this file handles core-side
// usage. Approval binds to a concrete argv because the pending file's owner
// can rewrite it after review; requester authority is the file's stat owner.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/Daedalusys/daedalus-sdk/pending"
)

const (
	// defaultPendingDir is the production pending location: tmpfs means pending entries do not survive reboot.
	defaultPendingDir = "/run/daedalus/pending"
	// defaultApprovalsDir is the production approvals location: 0755 root:root, non-root cannot write.
	defaultApprovalsDir = "/run/daedalus/approvals"
	// envPendingDir / envApprovalsDir override the directories (for test isolation); empty means unset.
	envPendingDir    = "DAEDALUS_PENDING_DIR"
	envApprovalsDir  = "DAEDALUS_APPROVALS_DIR"
	approverIdentity = "root"
	// maxPendingFileBytes caps pending files so huge JSON cannot pressure root during review; oversized files are rejected.
	maxPendingFileBytes = 64 << 10
)

type pendingListEntry struct {
	ID           string   `json:"id"`
	Kind         string   `json:"kind"`
	Name         string   `json:"name"`
	DesiredState string   `json:"desired_state"`
	Argv         []string `json:"argv"`
	ArgvSHA256   string   `json:"argv_sha256"`
	Scope        string   `json:"scope"`
	Reason       string   `json:"reason,omitempty"`
	CreatedAt    string   `json:"created_at"`
	ExpiresAt    string   `json:"expires_at"`
	Expired      bool     `json:"expired"`
	// RequestedByUID is the stat owner (-1 untrusted, 0 root); RequestedBy is display-only.
	RequestedByUID int    `json:"requested_by_uid"`
	RequestedBy    string `json:"requested_by"`
}

// pendingOwner is the requester; the file stat owner is authoritative (JSON fields are self-reported).
type pendingOwner struct {
	// known=false means untrusted owner; the view uses -1 (0 would mean root).
	known bool
	uid   uint32
	name  string
	path  string
}

type pendingInvalidEntry struct {
	File  string `json:"file"`
	Error string `json:"error"`
}

type pendingListDoc struct {
	Pending []pendingListEntry    `json:"pending"`
	Invalid []pendingInvalidEntry `json:"invalid"`
}

// approveDoc is the stdout document; argv echoes the exact approved argv because the pending file can be rewritten.
type approveDoc struct {
	ID         string   `json:"id"`
	Path       string   `json:"path"`
	Argv       []string `json:"argv"`
	ArgvSHA256 string   `json:"argv_sha256"`
	ApprovedBy string   `json:"approved_by"`
	ApprovedAt string   `json:"approved_at"`
}

// cmdPending dispatches the pending subcommands.
func cmdPending(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return failUsage(stdout, stderr, "pending 需要子命令: list / show(见 --help)")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		if len(rest) != 0 {
			return failUsage(stdout, stderr, "pending list 不接受参数")
		}
		return cmdPendingList(stdout, stderr)
	case "show":
		return cmdPendingShow(rest, stdout, stderr)
	default:
		return failUsage(stdout, stderr, fmt.Sprintf("未知 pending 子命令: %s", sub))
	}
}

// cmdPendingList lists all users' pending entries (showing requester ownership); bad files are listed separately so one bad file does not block viewing others.
func cmdPendingList(stdout, stderr io.Writer) int {
	root := pendingRoot()
	dirs, err := pendingUserDirs(root)
	if err != nil {
		return failRuntime(stdout, stderr, fmt.Sprintf("读待办根目录 %s 失败: %v", root, err))
	}
	doc := pendingListDoc{Pending: []pendingListEntry{}, Invalid: []pendingInvalidEntry{}}
	now := time.Now().UTC()
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return failRuntime(stdout, stderr, fmt.Sprintf("读待办目录 %s 失败: %v", dir, err))
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
				continue
			}
			id := strings.TrimSuffix(entry.Name(), ".json")
			pend, owner, err := readPendingWithOwner(dir, id)
			if err != nil {
				doc.Invalid = append(doc.Invalid, pendingInvalidEntry{File: entry.Name(), Error: err.Error()})
				continue
			}
			doc.Pending = append(doc.Pending, pendingEntry(pend, owner, now))
		}
	}
	sort.Slice(doc.Pending, func(i, j int) bool { return doc.Pending[i].ID < doc.Pending[j].ID })
	sort.Slice(doc.Invalid, func(i, j int) bool { return doc.Invalid[i].File < doc.Invalid[j].File })
	printJSON(stdout, doc)
	return exitOK
}

// cmdPendingShow shows one pending entry's argv, requester, and fingerprint to approve.
func cmdPendingShow(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		return failUsage(stdout, stderr, "pending show 需要恰好一个 <id> 参数")
	}
	id := args[0]
	if err := pending.ValidateID(id); err != nil {
		return failUsage(stdout, stderr, err.Error())
	}
	pend, owner, err := readPendingByID(id)
	if err != nil {
		return failRuntime(stdout, stderr, err.Error())
	}
	printJSON(stdout, pendingEntry(pend, owner, time.Now().UTC()))
	return exitOK
}

// approveOptions is the flag set for approve.
type approveOptions struct {
	id        string
	expectSHA string
}

// parseApproveArgs parses approve's <pending-id> and --expect-sha256; any shape error is a usage error. --expect-sha256 is required: without the anchor of the fingerprint the human saw, approval could bind only to the file at approve time.
func parseApproveArgs(args []string, stdout, stderr io.Writer) (approveOptions, bool) {
	var opts approveOptions
	var positional []string
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; arg {
		case "--expect-sha256":
			if i+1 >= len(args) || args[i+1] == "" {
				failUsage(stdout, stderr, "--expect-sha256 需要跟随非空 <hash> 参数")
				return opts, false
			}
			if opts.expectSHA != "" {
				failUsage(stdout, stderr, "--expect-sha256 至多出现一次")
				return opts, false
			}
			opts.expectSHA = args[i+1]
			i++
		default:
			if strings.HasPrefix(arg, "--") {
				failUsage(stdout, stderr, fmt.Sprintf("未知参数: %q", arg))
				return opts, false
			}
			positional = append(positional, arg)
		}
	}
	if len(positional) != 1 {
		failUsage(stdout, stderr, "approve 需要恰好一个 <pending-id> 参数")
		return opts, false
	}
	opts.id = positional[0]
	if err := pending.ValidateID(opts.id); err != nil {
		failUsage(stdout, stderr, err.Error())
		return opts, false
	}
	if opts.expectSHA == "" {
		failUsage(stdout, stderr,
			"approve 必须带 --expect-sha256 <hash>: 从 pending show/list 输出的 argv_sha256 抄过来, 批准才会绑定你看过的那一份 argv")
		return opts, false
	}
	return opts, true
}

// cmdApprove lets root approve a pending entry: check existence/not expired/fingerprint match, then write a non-transferable record in the approvals directory.
func cmdApprove(args []string, stdout, stderr io.Writer) int {
	opts, ok := parseApproveArgs(args, stdout, stderr)
	if !ok {
		return exitUsage
	}
	id := opts.id
	// The approvals directory permissions block non-root; this explicit check only makes the rejection reason readable.
	if geteuid() != 0 {
		auditApproveDenied(id, opts.expectSHA, "非 root 不得批准(批准目录 0755 root:root)")
		return failUsage(stdout, stderr, fmt.Sprintf(
			"批准待办 %q 需要 root(sudo daedalus-tx approve %s --expect-sha256 %s); /run/daedalus/approvals 只有 root 能写",
			id, id, opts.expectSHA))
	}

	pend, owner, err := readPendingByID(id)
	if err != nil {
		auditApproveDenied(id, opts.expectSHA, err.Error())
		return failRuntime(stdout, stderr, err.Error())
	}
	now := time.Now().UTC()
	// Expiry is exact (including exactly at expires_at): an expired pending entry cannot be revived by a late approval.
	if !now.Before(pend.ExpiresAt) {
		msg := fmt.Sprintf("待办 %q 已过期(expires_at=%s), 需要重新申请",
			id, pend.ExpiresAt.UTC().Format(time.RFC3339))
		auditApproveDenied(id, opts.expectSHA, msg)
		return failRuntime(stdout, stderr, msg)
	}

	// Approval must bind to the argv the human reviewed: the pending file owner
	// can rewrite it after review, and a changed fingerprint means the approved A
	// is no longer the executable B -- reject and never write an approval record.
	actualSHA := pending.ArgvSHA256(pend.Argv)
	if opts.expectSHA != actualSHA {
		msg := fmt.Sprintf(
			"待办 %q 的 argv 与你批准的指纹不一致: 你批准的指纹=%s; 当前待办实际 argv=%q 指纹=%s; 已拒绝批准(待办文件可能在审查之后被改写)",
			id, opts.expectSHA, pend.Argv, actualSHA)
		auditApproveDenied(id, opts.expectSHA, msg)
		return failRuntime(stdout, stderr, msg)
	}

	// The requester comes from the pending file's stat owner, not any field in
	// the content (which the writer can forge). uid 0 must be written explicitly
	// as 0 -- a missing field and "root requested it" are opposite verdicts.
	ownerUID := owner.uid
	rec := pending.Approval{
		ID:             pend.ID,
		ArgvSHA256:     actualSHA,
		RequestedByUID: &ownerUID,
		RequestedBy:    owner.name,
		ApprovedBy:     approverIdentity,
		ApprovedAt:     now,
	}
	path, err := writeApproval(approvalsDir(), rec)
	if err != nil {
		stampGrant("pending_approve", approveAuditArgs(pend, rec, opts.expectSHA, err.Error()), "error")
		return failRuntime(stdout, stderr, err.Error())
	}
	stampGrant("pending_approve", approveAuditArgs(pend, rec, opts.expectSHA, ""), "success")
	printJSON(stdout, approveDoc{
		ID:         rec.ID,
		Path:       path,
		Argv:       pend.Argv,
		ArgvSHA256: rec.ArgvSHA256,
		ApprovedBy: rec.ApprovedBy,
		ApprovedAt: rec.ApprovedAt.UTC().Format(time.RFC3339),
	})
	return exitOK
}

// pendingEntry projects a pending entry into the view; times use wire RFC3339,
// the same convention as file I/O. Ownership uses the stat owner: known=false
// yields -1 rather than 0, because 0 means root itself requested it.
func pendingEntry(pend *pending.Pending, owner pendingOwner, now time.Time) pendingListEntry {
	entry := pendingListEntry{
		ID:             pend.ID,
		Kind:           pend.Kind,
		Name:           pend.Name,
		DesiredState:   pend.DesiredState,
		Argv:           pend.Argv,
		ArgvSHA256:     pending.ArgvSHA256(pend.Argv),
		Scope:          pend.Scope,
		Reason:         pend.Reason,
		CreatedAt:      pend.CreatedAt.UTC().Format(time.RFC3339),
		ExpiresAt:      pend.ExpiresAt.UTC().Format(time.RFC3339),
		Expired:        !now.Before(pend.ExpiresAt),
		RequestedByUID: -1,
	}
	if owner.known {
		entry.RequestedByUID = int(owner.uid)
		entry.RequestedBy = owner.name
	}
	return entry
}

// readCappedFile reads a file but rejects content over the limit: the pending
// directory is user-writable, and without a cap root review would read an
// attacker-chosen size whole. Reading one extra byte detects "over limit".
func readCappedFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxPendingFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxPendingFileBytes {
		return nil, fmt.Errorf("文件超过 %d 字节上限, 拒绝解析", maxPendingFileBytes)
	}
	return data, nil
}

// fileOwnerUID gets the file's stat owner using Lstat: symlinks and non-regular
// files are rejected -- ownership is the requester's sole authority, and
// allowing indirection would allow forgery.
func fileOwnerUID(path string) (uint32, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return 0, err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return 0, fmt.Errorf("%s 是符号链接, 拒绝采用其属主", path)
	}
	if !fi.Mode().IsRegular() {
		return 0, fmt.Errorf("%s 不是普通文件, 拒绝采用其属主", path)
	}
	uid, ok := statFileUID(fi)
	if !ok {
		return 0, fmt.Errorf("无法判定 %s 的属主", path)
	}
	return uid, nil
}

// errPendingNotFound lets cross-directory lookup distinguish "not in this
// directory" from "this file is corrupt": the former continues to the next user,
// the latter fails immediately (bad files must not be skipped).
var errPendingNotFound = errors.New("待办不存在")

// readPendingWithOwner reads and strictly parses one pending entry and returns
// the file's stat owner (the requester). The filename and content id must
// match: the path determines which pending entry this file represents; content
// is only self-description.
func readPendingWithOwner(dir, id string) (*pending.Pending, pendingOwner, error) {
	path, err := pendingFilePath(dir, id)
	if err != nil {
		return nil, pendingOwner{}, err
	}
	data, err := readCappedFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, pendingOwner{}, fmt.Errorf("%w: 待办 %q 不存在(%s)", errPendingNotFound, id, path)
		}
		return nil, pendingOwner{}, fmt.Errorf("读取待办 %q 失败: %v", id, err)
	}
	pend, err := pending.ParsePending(data)
	if err != nil {
		return nil, pendingOwner{}, fmt.Errorf("待办 %q 非法: %v", id, err)
	}
	if pend.ID != id {
		return nil, pendingOwner{}, fmt.Errorf("待办 %q 的文件内容 id=%q 与文件名不一致", id, pend.ID)
	}
	ownerUID, err := fileOwnerUID(path)
	if err != nil {
		return nil, pendingOwner{}, fmt.Errorf("待办 %q 的属主无法采信: %v", id, err)
	}
	return pend, pendingOwner{
		known: true, uid: ownerUID, name: grantOwnerName(int(ownerUID)), path: path,
	}, nil
}

// readPendingByID finds one pending entry across all user directories: deriving
// uid from the id would hand ownership interpretation to the id's spelling, so
// it iterates. The id embeds the executor uid and is globally unique, so the
// same id in two user directories can only be forgery: trust neither rather
// than picking one.
func readPendingByID(id string) (*pending.Pending, pendingOwner, error) {
	if err := pending.ValidateID(id); err != nil {
		return nil, pendingOwner{}, err
	}
	root := pendingRoot()
	dirs, err := pendingUserDirs(root)
	if err != nil {
		return nil, pendingOwner{}, fmt.Errorf("读待办根目录 %s 失败: %v", root, err)
	}
	var (
		foundPending *pending.Pending
		foundOwner   pendingOwner
	)
	for _, dir := range dirs {
		pend, owner, err := readPendingWithOwner(dir, id)
		if errors.Is(err, errPendingNotFound) {
			continue
		}
		if err != nil {
			return nil, pendingOwner{}, err
		}
		if foundPending != nil {
			return nil, pendingOwner{}, fmt.Errorf(
				"待办 %q 同时出现在 %s 与 %s: id 含执行者 uid 因而全局唯一, 重复即伪造, 两份都不采信",
				id, foundOwner.path, owner.path)
		}
		foundPending, foundOwner = pend, owner
	}
	if foundPending == nil {
		return nil, pendingOwner{}, fmt.Errorf("%w: 待办 %q 不存在(已遍历 %s 下所有用户目录)", errPendingNotFound, id, root)
	}
	return foundPending, foundOwner, nil
}

// pendingRoot resolves the pending **root**: each user's pending entries live
// in <root>/<uid>/ (0700), making cross-user reads impossible at the filesystem
// layer. Env override wins, else the production location.
func pendingRoot() string {
	if v := os.Getenv(envPendingDir); v != "" {
		return v
	}
	return defaultPendingDir
}

// pendingUserDirs lists user subdirectories under the root. A missing root
// means nobody has filed a pending entry yet, not an error; non-directory
// entries (files dropped into the root) are skipped.
func pendingUserDirs(root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	dirs := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			dirs = append(dirs, filepath.Join(root, entry.Name()))
		}
	}
	return dirs, nil
}

// approvalsDir resolves the approvals directory: env override wins, else the production location (0755 root:root, only root can write).
func approvalsDir() string {
	if v := os.Getenv(envApprovalsDir); v != "" {
		return v
	}
	return defaultApprovalsDir
}

// pendingFilePath builds the pending file path and rechecks containment: id comes from the CLI and must never escape the directory.
func pendingFilePath(dir, id string) (string, error) {
	if err := pending.ValidateID(id); err != nil {
		return "", err
	}
	path := filepath.Join(dir, id+".json")
	if filepath.Dir(path) != filepath.Clean(dir) {
		return "", fmt.Errorf("待办 id %q 非法(解析后逃出待办目录)", id)
	}
	return path, nil
}

// approvalsDirUID reads a directory's owner uid; a separate var lets tests pin
// the "non-root owner" branch (a non-root test process cannot create a root-owned
// directory). ok=false means undeterminable -> fail-closed.
var approvalsDirUID = statFileUID

// statFileUID extracts the owner uid from Lstat's FileInfo.
func statFileUID(fi os.FileInfo) (uint32, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return st.Uid, true
}

// checkApprovalsDir is the pure approvals-directory check: it must be a real
// directory (not a symlink), owned by root, and not group/other writable. If any
// fails, "only root can write" is merely a slogan, so approval is rejected.
func checkApprovalsDir(path string, fi os.FileInfo) error {
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("批准路径 %s 是符号链接, 拒绝批准(批准目录必须是真实的 0755 root:root 目录)", path)
	}
	if !fi.IsDir() {
		return fmt.Errorf("批准路径 %s 不是目录", path)
	}
	uid, ok := approvalsDirUID(fi)
	if !ok {
		return fmt.Errorf("无法判定批准目录 %s 的属主, 拒绝批准", path)
	}
	if uid != 0 {
		return fmt.Errorf("批准目录 %s 的属主是 uid=%d, 不是 root; 批准目录必须属于 root(否则属主自己能伪造批准记录)", path, uid)
	}
	if perm := fi.Mode().Perm(); perm&0o022 != 0 {
		return fmt.Errorf("批准目录 %s 对其他用户可写(mode=%o), 闸门形同虚设; 请修正为 0755 root:root", path, perm)
	}
	return nil
}

// ensureApprovalsDir confirms the approvals directory is usable: create it with
// production permissions if missing; if present, require a real root-owned
// directory -- once non-root can write/own it, the gate does not exist.
func ensureApprovalsDir(dir string) error {
	fi, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("创建批准目录 %s 失败: %v", dir, err)
		}
		// MkdirAll's mode is reduced by umask: root with umask 077 creates 0700,
		// the consumer cannot read approval records, and "approved but never
		// executed" results. Explicit chmod, rejecting on failure.
		if err := os.Chmod(dir, 0o755); err != nil {
			return fmt.Errorf("设置批准目录 %s 权限失败: %v", dir, err)
		}
		fi, err = os.Lstat(dir)
	}
	if err != nil {
		return fmt.Errorf("读取批准目录 %s 失败: %v", dir, err)
	}
	return checkApprovalsDir(dir, fi)
}

// writeApproval atomically writes an approval record (temp file -> fsync ->
// rename) so a partial record is never read by the consumer. The owner is
// naturally the caller (root) -- non-root cannot even write into the directory.
func writeApproval(dir string, rec pending.Approval) (string, error) {
	if err := ensureApprovalsDir(dir); err != nil {
		return "", err
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return "", fmt.Errorf("序列化批准记录失败: %v", err)
	}
	tmp, err := os.CreateTemp(dir, ".approval-*.tmp")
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
		return "", fmt.Errorf("写批准记录失败: %v", err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("设置批准记录权限失败: %v", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("flush 批准记录失败: %v", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("关闭批准记录临时文件失败: %v", err)
	}
	final := filepath.Join(dir, rec.ID+".json")
	if err := os.Rename(tmpPath, final); err != nil {
		return "", fmt.Errorf("落位批准记录 %s 失败: %v", final, err)
	}
	renamed = true
	return final, nil
}

// approveAuditArgs is the minimal audit args: the approved action, both fingerprints, and the requester must be traceable.
func approveAuditArgs(pend *pending.Pending, rec pending.Approval, expectSHA, errMsg string) map[string]any {
	args := map[string]any{
		"pending_id":    pend.ID,
		"kind":          pend.Kind,
		"name":          pend.Name,
		"desired_state": pend.DesiredState,
		"scope":         pend.Scope,
		"argv_sha256":   rec.ArgvSHA256,
		"expect_sha256": expectSHA,
		"approved_by":   rec.ApprovedBy,
	}
	if rec.RequestedByUID != nil {
		args["requested_by_uid"] = *rec.RequestedByUID
	}
	if errMsg != "" {
		args["error"] = errMsg
	}
	return args
}

// auditApproveDenied records denial evidence: a rejected approval is a fact of
// how the gate ran and must be logged. It omits approved_by -- denial is not
// approval, and writing it would make later audits think root approved.
func auditApproveDenied(id, expectSHA, msg string) {
	args := map[string]any{
		"pending_id": id,
		"error":      msg,
	}
	if expectSHA != "" {
		args["expect_sha256"] = expectSHA
	}
	stampGrant("pending_approve", args, "denied")
}
