package main

// grant.go —— 条子(grant)的签发面: add / list / revoke。
//
// 权威身份是文件属主 uid(SUDO_USER 优先), 不是 JSON 里自报的 issued_by;
// 签发前用消费侧同一个 grant.Authorize 自检, 越界条子当场拒, 不等消费侧兜。
// 条子目录默认 /run/daedalus/grants(tmpfs, 重启即清), DAEDALUS_GRANTS_DIR 可覆盖。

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
	// defaultGrantsDir 是条子目录的生产位置: tmpfs 意味着条子不跨重启存活。
	defaultGrantsDir = "/run/daedalus/grants"
	// envGrantsDir 覆盖条子目录(测试隔离用); 空值视为未设置。
	envGrantsDir = "DAEDALUS_GRANTS_DIR"
	// defaultGrantTTL 是未给 --ttl 时的有效期: 取短值, 签长条子必须显式写。
	defaultGrantTTL = 30 * time.Minute
)

// grantAddDoc 是 grant add 的 stdout 文档。
type grantAddDoc struct {
	ID        string   `json:"id"`
	Path      string   `json:"path"`
	Scope     []string `json:"scope"`
	IssuedBy  string   `json:"issued_by"`
	IssuedAt  string   `json:"issued_at"`
	ExpiresAt string   `json:"expires_at"`
	MaxUses   int      `json:"max_uses"`
	Note      string   `json:"note,omitempty"`
	// for_uid / for_user 回显「这张条子给谁用」: 人签完当场就能核对绑定有没有写错,
	// 而不是等到 agent 用不了才回头翻 grant list。
	ForUID  *uint32 `json:"for_uid,omitempty"`
	ForUser string  `json:"for_user,omitempty"`
}

// grantListEntry 是 grant list 里一张条子的只读视图(used 来自用量记账)。
type grantListEntry struct {
	ID    string   `json:"id"`
	Scope []string `json:"scope"`
	// issued_by 是条子文件里的自报字段, 不可信, 只作线索; 身份以 owner_uid 为准。
	IssuedBy string `json:"issued_by"`
	// owner_uid 是文件属主, 唯一可信的身份来源; -1 表示取不到属主。
	OwnerUID int `json:"owner_uid"`
	// owner 是 owner_uid 反查出的账号名, 只为人读方便; 反查失败时留空。
	// 不能用 issued_by 顶替: 那是 JSON 自报字段, 谁都能写成任意名字。
	Owner     string  `json:"owner"`
	ForUID    *uint32 `json:"for_uid,omitempty"`
	ForUser   string  `json:"for_user,omitempty"`
	IssuedAt  string  `json:"issued_at"`
	ExpiresAt string  `json:"expires_at"`
	MaxUses   int     `json:"max_uses"`
	Used      int     `json:"used"`
	Expired   bool    `json:"expired"`
	// usage_known 说明 used 是不是可信计数: 读不到账本(无权看)或这张条子没有
	// 合法执行者时 used 只是 0 的占位, 不代表真的没用过。
	UsageKnown bool `json:"usage_known"`
}

// grantInvalidEntry 是目录里过不了严格解析的文件: 列出来比整条命令失败更有用,
// 消费侧本来也会拒这些文件。
type grantInvalidEntry struct {
	File  string `json:"file"`
	Error string `json:"error"`
}

// grantListDoc 是 grant list 的 stdout 文档。
type grantListDoc struct {
	Grants  []grantListEntry    `json:"grants"`
	Invalid []grantInvalidEntry `json:"invalid,omitempty"`
}

// grantUsageLedger 是一次账本读取的结果; 同一 uid 在一条 list 命令里只读一次,
// 避免为每张条子重读同一个文件。
type grantUsageLedger struct {
	counts map[string]int
	// known=false 表示 counts 不可信(无权读别人的账本), 此时 used 只能是占位 0。
	known bool
	// err 是「账本存在但读坏了」: 这类错误必须整条命令失败, 与无权读区分开。
	err error
}

// grantRevokeDoc 是 grant revoke 的 stdout 文档。
type grantRevokeDoc struct {
	Revoked string `json:"revoked"`
}

// grantOwnerName 由 stat 的 uid 反查账号名, 只为人读方便; 反查失败留空。
// 身份判定仍以 uid 为准: 账号名会改、会被复用。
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

// cmdGrant 分派 grant 子命令。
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

// isHelpArg 认 -h/--help/help: 子命令自己的帮助是成功路径, 不该被当成用法错。
func isHelpArg(a string) bool { return a == "-h" || a == "--help" || a == "help" }

// cmdGrantAdd 签发一张条子: 解析旗标 → 定身份 → 载档位表 → 自检 → 落盘(chown) → 审计。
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
		// 用法错与运行时故障要分开: 前者是这次调用本身不成立(退出码 2),
		// 后者是环境/身份解析失败(退出码 1), 混成一种会让人修错方向。
		var usageErr grantIssueUsageError
		if errors.As(err, &usageErr) {
			return failUsage(stdout, stderr, err.Error())
		}
		return failRuntime(stdout, stderr, err.Error())
	}
	iss := plan.issuer
	cfg, err := autonomy.LoadConfigured()
	if err != nil {
		// 档位表「不存在」与「存在但不合法」是两种处境: 前者只是还没配置(除 root 外
		// 无人可签), 后者是配置坏了, 混成一句会让人照着错误的方向去修。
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
	// 同一天内随机段仍可能撞: 撞了就重生成, 绝不用 rename 悄悄盖掉既有条子。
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
		// 只有「不存在」才放行; 权限之类的错误不能被当成撞车无限重试。
		if !errors.Is(err, fs.ErrNotExist) {
			return failRuntime(stdout, stderr, fmt.Sprintf("检查条子 id %q 是否已存在失败: %v", id, err))
		}
		break
	}
	// 三次都撞车时循环不会给出可用 id; 复核一次, 绝不让后面的 rename 覆盖既有条子。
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
	// 签发侧自检与消费侧同一函数: 范围/时长/次数/危险对象在签发当场就拒。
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

// cmdGrantList 列出条子及用量: 坏文件单列, 用量记账坏行直接失败(少计等于放宽上限)。
func cmdGrantList(stdout, stderr io.Writer) int {
	dir, err := grantsDir()
	if err != nil {
		return failRuntime(stdout, stderr, err.Error())
	}
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return failRuntime(stdout, stderr, fmt.Sprintf("读条子目录 %s 失败: %v", dir, err))
	}
	// 用量账本按执行者分文件, 每张条子的用量只记在它唯一合法执行者的账本里。
	// 读账本经 grant.UsageLogPathFor → dirs.TxRoot 探测目录, 可能建出
	// $HOME/.local/share/daedalus/tx。这点副作用换的是「已用次数不许撒谎」:
	// 要做到零写需 SDK 提供「只解析不探测」的入口, 不值得为它放宽用量判定。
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
			// 别人的账本打不开不是账本损坏, 是「你无权看」: 整条 list 失败会把
			// 一次普通的列举变成需要 root 的操作, 而 used=0 也不该被当成真的 0 次。
			if errors.Is(err, fs.ErrPermission) {
				l = grantUsageLedger{known: false}
			} else {
				// 坏行仍要整条失败: 少计等于悄悄放宽上限。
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
		// revoke 按 <id>.json 找文件, 所以列出来的 id 必须等于文件名; 手写文件里另写
		// 一个 id 只会造出「列得出来却撤不掉」的假条目, 归入 invalid[] 而不是放行。
		if entry.Name() != g.ID+".json" {
			doc.Invalid = append(doc.Invalid, grantInvalidEntry{
				File:  entry.Name(),
				Error: fmt.Sprintf("文件名与条子 id %q 不一致(id 以文件名为准才能撤销)", g.ID),
			})
			continue
		}
		// 取不到属主时用 -1 而不是 0: 0 是 root 的合法 uid, 不能拿来冒充「未知」。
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
		// 只有存在唯一合法执行者时才有账本可读; 没有执行者(root 没写明给谁,
		// 或非 root 属主却声明了 for_uid)意味着这张条子不可能再产生新用量,
		// used=0 是事实而不是「没读到」, 但仍标 usage_known=false 以示未核对账本。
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

// cmdGrantRevoke 撤销一张条子: 属主门(非 root 只能删自己的) → 删文件 → 审计。
// 属主门只约束 CLI 路径: 文件系统层的删除权由条子目录的权限(sticky bit)决定。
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
		// 非 root 时只认真实 uid: SUDO_USER 是普通环境变量, 信它等于把身份判定
		// 交给调用方; 与 add 不同, 这里没有 chown 失败兜底。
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
	// 撤销坏条子也必须能成: 解析只用来补审计字段, 失败不阻止删除。
	auditArgs := map[string]any{"grant_id": id}
	if data, err := os.ReadFile(path); err == nil {
		if g, err := grant.Parse(data); err == nil {
			auditArgs = grantAuditArgs(g)
		}
	}
	// 身份以文件属主为准: JSON 里的 issued_by 是自报字段, 只作线索;
	// grant_id 用命令行给的 id, 文件里自报的 id 可能与文件名不一致。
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

// canRevoke 判断调用者能否撤销这条条子。抽成纯函数是为了让「属主门」能被直接单测:
// 靠造「别人拥有的文件」来测在非 root 下根本做不到, 那道门就会长期无人看守。
func canRevoke(fileUID, issuerUID, euid int) error {
	if euid == 0 {
		return nil
	}
	if fileUID != issuerUID {
		return fmt.Errorf("条子属主 uid=%d 不是发起人 uid=%d; 撤销别人的条子需要 root", fileUID, issuerUID)
	}
	return nil
}
