package main

// grant.go -- grant issuance surface: add / list / revoke.
//
// The authoritative identity is the file owner uid (SUDO_USER preferred), not
// the self-reported issued_by in JSON; issuance self-checks with the consumer's
// grant.Authorize, rejecting out-of-bounds grants immediately instead of
// relying on the consumer. The grants directory defaults to /run/daedalus/grants
// (tmpfs, cleared on reboot) and can be overridden by DAEDALUS_GRANTS_DIR.

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Daedalusys/daedalus-sdk/autonomy"
	"github.com/Daedalusys/daedalus-sdk/grant"
)

const (
	// defaultGrantsDir is the production grants directory; tmpfs means grants do not survive reboot.
	defaultGrantsDir = "/run/daedalus/grants"
	// envGrantsDir overrides the grants directory (for test isolation); empty means unset.
	envGrantsDir = "DAEDALUS_GRANTS_DIR"
	// defaultGrantTTL is the TTL when --ttl is omitted: short by default; longer grants must be explicit.
	defaultGrantTTL = 30 * time.Minute
)

// grantAddDoc is the stdout document of grant add.
type grantAddDoc struct {
	ID        string   `json:"id"`
	Path      string   `json:"path"`
	Scope     []string `json:"scope"`
	IssuedBy  string   `json:"issued_by"`
	IssuedAt  string   `json:"issued_at"`
	ExpiresAt string   `json:"expires_at"`
	MaxUses   int      `json:"max_uses"`
	Note      string   `json:"note,omitempty"`
	// for_uid / for_user echo who the grant is for, so the signer can verify the
	// binding immediately instead of discovering it later via grant list.
	ForUID  *uint32 `json:"for_uid,omitempty"`
	ForUser string  `json:"for_user,omitempty"`
}

// grantListEntry is the read-only view of one grant in grant list (used comes from the usage ledger).
type grantListEntry struct {
	ID    string   `json:"id"`
	Scope []string `json:"scope"`
	// issued_by is self-reported in the grant file, untrusted, and a hint only; identity is owner_uid.
	IssuedBy string `json:"issued_by"`
	// owner_uid is the file owner, the only trusted identity source; -1 means unavailable.
	OwnerUID int `json:"owner_uid"`
	// owner is the account name looked up from owner_uid for human readability;
	// empty on lookup failure. Never substitute issued_by: it is self-reported.
	Owner     string  `json:"owner"`
	ForUID    *uint32 `json:"for_uid,omitempty"`
	ForUser   string  `json:"for_user,omitempty"`
	IssuedAt  string  `json:"issued_at"`
	ExpiresAt string  `json:"expires_at"`
	MaxUses   int     `json:"max_uses"`
	Used      int     `json:"used"`
	Expired   bool    `json:"expired"`
	// usage_known says whether used is a trusted count: if the ledger is
	// unreadable (no permission) or the grant has no legal executor, used is only
	// a placeholder 0 and does not mean unused.
	UsageKnown bool `json:"usage_known"`
}

// grantInvalidEntry is a file in the directory failing strict parsing: listing
// it is more useful than failing the whole command, and consumers reject these
// files anyway.
type grantInvalidEntry struct {
	File  string `json:"file"`
	Error string `json:"error"`
}

// grantListDoc is the stdout document of grant list.
type grantListDoc struct {
	Grants  []grantListEntry    `json:"grants"`
	Invalid []grantInvalidEntry `json:"invalid,omitempty"`
}

// grantUsageLedger is one ledger read result; the same uid is read only once per
// list command to avoid re-reading the file for each grant.
type grantUsageLedger struct {
	counts map[string]int
	// known=false means counts is untrusted (no permission to read another user's ledger); used must stay placeholder 0.
	known bool
	// err means the ledger exists but is corrupt: such errors must fail the whole command, distinct from no permission.
	err error
}

// grantRevokeDoc is the stdout document of grant revoke.
type grantRevokeDoc struct {
	Revoked string `json:"revoked"`
}

// grantOwnerName looks up the account name from a stat uid for human
// readability; empty on failure. Identity decisions still use uid: names change
// and get reused.
func grantOwnerName(uid int) string {
	if uid < 0 {
		return ""
	}
	u, err := user.LookupId(strconv.Itoa(uid))
	if err != nil {
		return ""
	}
	return u.Username
}

// cmdGrant dispatches the grant subcommands.
func cmdGrant(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return failUsage(stdout, stderr, "grant 需要子命令: add / list / revoke(见 daedalus-tx --help)")
	}
	sub, rest := args[0], args[1:]
	if isHelpArg(sub) {
		fmt.Fprint(stdout, usage())
		return exitOK
	}
	switch sub {
	case "add":
		return cmdGrantAdd(rest, stdout, stderr)
	case "list":
		if len(rest) == 1 && isHelpArg(rest[0]) {
			fmt.Fprint(stdout, usage())
			return exitOK
		}
		if len(rest) != 0 {
			return failUsage(stdout, stderr, "grant list 不接受参数")
		}
		return cmdGrantList(stdout, stderr)
	case "revoke":
		return cmdGrantRevoke(rest, stdout, stderr)
	default:
		return failUsage(stdout, stderr, fmt.Sprintf("未知 grant 子命令: %s", sub))
	}
}

// isHelpArg recognizes -h/--help/help: a subcommand's own help is a success path, not a usage error.
func isHelpArg(a string) bool { return a == "-h" || a == "--help" || a == "help" }

// cmdGrantAdd issues a grant: parse flags -> resolve identity -> load tier table -> self-check -> write (chown) -> audit.
func cmdGrantAdd(args []string, stdout, stderr io.Writer) int {
	if len(args) == 1 && isHelpArg(args[0]) {
		fmt.Fprint(stdout, usage())
		return exitOK
	}
	opts, ok := parseGrantAddArgs(args, stdout, stderr)
	if !ok {
		return exitUsage
	}
	plan, err := planGrantIssue(os.Geteuid(), os.Getenv("SUDO_USER"), opts.forUser, lookupNameOrUID)
	if err != nil {
		// Keep usage errors (this invocation is invalid, exit 2) separate from
		// runtime failures (environment/identity resolution failed, exit 1);
		// conflating them sends users down the wrong fix path.
		var usageErr grantIssueUsageError
		if errors.As(err, &usageErr) {
			return failUsage(stdout, stderr, err.Error())
		}
		return failRuntime(stdout, stderr, err.Error())
	}
	iss := plan.issuer
	cfg, err := autonomy.LoadConfigured()
	if err != nil {
		// "Tier table absent" vs "present but invalid" are distinct: the first
		// is simply unconfigured (only root can sign), the second is corrupt
		// config; conflating them misdirects the fix.
		if !errors.Is(err, autonomy.ErrNotFound) {
			return failRuntime(stdout, stderr, fmt.Sprintf("加载档位表失败(档位表存在但不可用, 请检查格式与 [[signer]] 条目): %v", err))
		}
		if iss.uid != 0 {
			return failRuntime(stdout, stderr, fmt.Sprintf("还没有档位表, 除 root 外无人可签发(请先配置 [[signer]]): %v", err))
		}
		cfg = nil
	}

	dir, err := grantsDir()
	if err != nil {
		return failRuntime(stdout, stderr, err.Error())
	}
	now := time.Now().UTC()
	// The random part can still collide within a day: regenerate on collision and never silently overwrite an existing grant via rename.
	var id string
	for attempt := 0; attempt < 3; attempt++ {
		candidate, err := newGrantID(now)
		if err != nil {
			return failRuntime(stdout, stderr, err.Error())
		}
		id = candidate
		_, err = os.Lstat(filepath.Join(dir, id+".json"))
		if err == nil {
			continue
		}
		// Only "not exist" proceeds; permission etc. errors must not be treated as collisions and retried forever.
		if !errors.Is(err, fs.ErrNotExist) {
			return failRuntime(stdout, stderr, fmt.Sprintf("检查条子 id %q 是否已存在失败: %v", id, err))
		}
		break
	}
	// After three collisions no usable id exists; recheck so the later rename never overwrites an existing grant.
	if _, err := os.Lstat(filepath.Join(dir, id+".json")); err == nil {
		return failRuntime(stdout, stderr, fmt.Sprintf("生成唯一 id 失败: %q 连续三次撞车, 请重试", id))
	} else if !errors.Is(err, fs.ErrNotExist) {
		return failRuntime(stdout, stderr, fmt.Sprintf("检查条子 id %q 是否已存在失败: %v", id, err))
	}
	g := &grant.Grant{
		ID:        id,
		Scope:     opts.scopes,
		IssuedBy:  iss.name,
		IssuedAt:  now,
		ExpiresAt: now.Add(opts.ttl),
		MaxUses:   opts.count,
		Note:      opts.note,
		ForUID:    plan.forUID,
		ForUser:   plan.forUser,
	}
	// Issuance self-check uses the same function as the consumer: scope/TTL/count/dangerous targets are rejected at issue time.
	if err := grant.Authorize(cfg, g, iss.uid, iss.name, now); err != nil {
		args := grantAuditArgs(g)
		args["error"] = err.Error()
		stampGrant("grant_issue", args, "denied")
		return failRuntime(stdout, stderr, err.Error())
	}

	path, err := writeGrantFile(dir, g, iss.uid)
	if err != nil {
		args := grantAuditArgs(g)
		args["error"] = err.Error()
		stampGrant("grant_issue", args, "error")
		return failRuntime(stdout, stderr, err.Error())
	}
	stampGrant("grant_issue", grantAuditArgs(g), "success")
	printJSON(stdout, grantAddDoc{
		ID:        g.ID,
		Path:      path,
		Scope:     g.Scope,
		IssuedBy:  g.IssuedBy,
		IssuedAt:  g.IssuedAt.Format(time.RFC3339),
		ExpiresAt: g.ExpiresAt.Format(time.RFC3339),
		MaxUses:   g.MaxUses,
		Note:      g.Note,
		ForUID:    g.ForUID,
		ForUser:   g.ForUser,
	})
	return exitOK
}

// cmdGrantList lists grants and usage: bad files are listed separately, and corrupt usage-ledger lines fail the command (undercounting would relax limits).
func cmdGrantList(stdout, stderr io.Writer) int {
	dir, err := grantsDir()
	if err != nil {
		return failRuntime(stdout, stderr, err.Error())
	}
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return failRuntime(stdout, stderr, fmt.Sprintf("读条子目录 %s 失败: %v", dir, err))
	}
	// Usage ledgers are per executor; a grant's usage lives only in its unique
	// legal executor's ledger. Reading via grant.UsageLogPathFor -> dirs.TxRoot
	// probes the directory and may create $HOME/.local/share/daedalus/tx. That
	// side effect buys honest used counts; zero-write would need a parse-only SDK
	// entry point and is not worth weakening usage accounting.
	ledgers := make(map[uint32]grantUsageLedger)
	readLedger := func(uid uint32) (grantUsageLedger, error) {
		if l, ok := ledgers[uid]; ok {
			return l, nil
		}
		path, err := grant.UsageLogPathFor(uid)
		if err != nil {
			return grantUsageLedger{}, err
		}
		counts, err := grant.UsedCounts(path)
		l := grantUsageLedger{counts: counts, known: true}
		if err != nil {
			// Not being able to open another user's ledger is "no permission", not
			// corruption: failing list would make an ordinary listing require root,
			// and used=0 must not be treated as truly zero uses.
			if errors.Is(err, fs.ErrPermission) {
				l = grantUsageLedger{known: false}
			} else {
				// Corrupt lines still fail the whole command: undercounting silently relaxes limits.
				l = grantUsageLedger{err: err}
			}
		}
		ledgers[uid] = l
		return l, nil
	}

	doc := grantListDoc{Grants: []grantListEntry{}, Invalid: []grantInvalidEntry{}}
	now := time.Now().UTC()
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			doc.Invalid = append(doc.Invalid, grantInvalidEntry{File: entry.Name(), Error: err.Error()})
			continue
		}
		g, err := grant.Parse(data)
		if err != nil {
			doc.Invalid = append(doc.Invalid, grantInvalidEntry{File: entry.Name(), Error: err.Error()})
			continue
		}
		// revoke finds files by <id>.json, so the listed id must match the
		// filename; a hand-written different id would be listable but not
		// revocable, so it goes to invalid[] instead of being accepted.
		if entry.Name() != g.ID+".json" {
			doc.Invalid = append(doc.Invalid, grantInvalidEntry{
				File:  entry.Name(),
				Error: fmt.Sprintf("文件名与条子 id %q 不一致(id 以文件名为准才能撤销)", g.ID),
			})
			continue
		}
		// Use -1 rather than 0 when the owner is unavailable: 0 is root's valid uid and cannot mean unknown.
		ownerUID := -1
		if fi, err := entry.Info(); err == nil {
			if st, ok := fi.Sys().(*syscall.Stat_t); ok {
				ownerUID = int(st.Uid)
			}
		}
		row := grantListEntry{
			ID:        g.ID,
			Scope:     g.Scope,
			IssuedBy:  g.IssuedBy,
			OwnerUID:  ownerUID,
			Owner:     grantOwnerName(ownerUID),
			ForUID:    g.ForUID,
			ForUser:   g.ForUser,
			IssuedAt:  g.IssuedAt.Format(time.RFC3339),
			ExpiresAt: g.ExpiresAt.Format(time.RFC3339),
			MaxUses:   g.MaxUses,
			Expired:   g.Expired(now),
		}
		// A ledger is readable only with a unique legal executor; no executor
		// (root grant without for, or non-root owner declaring for_uid) means the
		// grant cannot accrue new usage, so used=0 is factual rather than
		// unread, but usage_known stays false to signal the ledger was not checked.
		if ownerUID >= 0 {
			if boundUID, bound := grant.BoundExecutorUID(g, uint32(ownerUID)); bound {
				l, err := readLedger(boundUID)
				if err != nil {
					return failRuntime(stdout, stderr, err.Error())
				}
				if l.err != nil {
					return failRuntime(stdout, stderr, fmt.Sprintf("读用量记账失败(坏行不得静默少计): %v", l.err))
				}
				if l.known {
					row.Used = l.counts[g.ID]
					row.UsageKnown = true
				}
			}
		}
		doc.Grants = append(doc.Grants, row)
	}
	sort.Slice(doc.Grants, func(i, j int) bool { return doc.Grants[i].ID < doc.Grants[j].ID })
	sort.Slice(doc.Invalid, func(i, j int) bool { return doc.Invalid[i].File < doc.Invalid[j].File })
	printJSON(stdout, doc)
	return exitOK
}

// cmdGrantRevoke revokes a grant: owner gate (non-root may delete only its own)
// -> delete file -> audit. The owner gate only constrains the CLI path; actual
// filesystem delete permission is decided by the grants directory (sticky bit).
func cmdGrantRevoke(args []string, stdout, stderr io.Writer) int {
	if len(args) == 1 && isHelpArg(args[0]) {
		fmt.Fprint(stdout, usage())
		return exitOK
	}
	if len(args) != 1 {
		return failUsage(stdout, stderr, "grant revoke 需要恰好一个 <id> 参数")
	}
	id := args[0]
	dir, err := grantsDir()
	if err != nil {
		return failRuntime(stdout, stderr, err.Error())
	}
	path, err := grantPath(dir, id)
	if err != nil {
		return failUsage(stdout, stderr, err.Error())
	}
	iss, err := resolveIssuer()
	if err != nil {
		return failRuntime(stdout, stderr, err.Error())
	}
	fi, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return failRuntime(stdout, stderr, fmt.Sprintf("条子 %q 不存在(%s)", id, path))
		}
		return failRuntime(stdout, stderr, fmt.Sprintf("读取条子 %q 失败: %v", id, err))
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return failRuntime(stdout, stderr, fmt.Sprintf("无法读取条子 %q 的属主", id))
	}
	if os.Geteuid() != 0 {
		// Non-root trusts only the real uid: SUDO_USER is an ordinary env var, and
		// trusting it hands identity decisions to the caller; unlike add, there
		// is no chown-failure fallback.
		if iss.uid != uint32(os.Getuid()) {
			args := map[string]any{
				"grant_id":  id,
				"owner_uid": int(st.Uid),
				"issued_by": iss.name,
				"error":     "非 root 时 SUDO_USER 与真实 uid 不一致",
			}
			stampGrant("grant_revoke", args, "denied")
			return failRuntime(stdout, stderr, fmt.Sprintf(
				"非 root 时不能以 %q(uid=%d)的身份撤销条子(SUDO_USER 可被任意设置); 需要 root 才能以他人身份操作",
				iss.name, iss.uid))
		}
		if err := canRevoke(int(st.Uid), int(iss.uid), os.Geteuid()); err != nil {
			args := map[string]any{
				"grant_id":  id,
				"owner_uid": int(st.Uid),
				"issued_by": iss.name,
				"error":     err.Error(),
			}
			stampGrant("grant_revoke", args, "denied")
			return failRuntime(stdout, stderr, fmt.Sprintf("无法撤销条子 %q(发起人 %q uid=%d): %v", id, iss.name, iss.uid, err))
		}
	}
	// Revoking a corrupt grant must still succeed: parsing only fills audit fields and must not block deletion.
	auditArgs := map[string]any{"grant_id": id}
	if data, err := os.ReadFile(path); err == nil {
		if g, err := grant.Parse(data); err == nil {
			auditArgs = grantAuditArgs(g)
		}
	}
	// Identity uses the file owner: issued_by in JSON is self-reported, a hint
	// only; grant_id uses the command-line id since the self-reported id may
	// disagree with the filename.
	auditArgs["grant_id"] = id
	auditArgs["owner_uid"] = int(st.Uid)
	if err := os.Remove(path); err != nil {
		auditArgs["error"] = err.Error()
		stampGrant("grant_revoke", auditArgs, "error")
		return failRuntime(stdout, stderr, fmt.Sprintf("删除条子 %q 失败: %v", id, err))
	}
	stampGrant("grant_revoke", auditArgs, "success")
	printJSON(stdout, grantRevokeDoc{Revoked: id})
	return exitOK
}

// canRevoke decides whether the caller may revoke the grant. It is a pure
// function so the owner gate can be unit-tested directly: creating a file
// owned by someone else is impossible as non-root, leaving the gate untested.
func canRevoke(fileUID, issuerUID, euid int) error {
	if euid == 0 {
		return nil
	}
	if fileUID != issuerUID {
		return fmt.Errorf("条子属主 uid=%d 不是发起人 uid=%d; 撤销别人的条子需要 root", fileUID, issuerUID)
	}
	return nil
}
