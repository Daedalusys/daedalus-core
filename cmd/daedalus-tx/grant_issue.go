package main

// grant_issue.go parses grant add flags and plans issuer identity.

import (
	"fmt"
	"io"
	"os"
	"os/user"
	"strconv"
	"strings"
	"time"

	"github.com/Daedalusys/daedalus-sdk/autonomy"
	"github.com/Daedalusys/daedalus-sdk/grant"
)

// grantAddOptions 是 grant add 的旗标集合。
type grantAddOptions struct {
	scopes  []string
	ttl     time.Duration
	count   int
	note    string
	forUser string
}

// parseGrantAddArgs 解析 add 的旗标并复核全局硬上限; 任何形状错都是用法错误(exit 2)。
func parseGrantAddArgs(args []string, stdout, stderr io.Writer) (grantAddOptions, bool) {
	opts := grantAddOptions{ttl: defaultGrantTTL, count: 1}
	seen := make(map[string]bool, 3)
	for i := 0; i < len(args); i++ {
		name := args[i]
		switch name {
		case "--scope", "--ttl", "--count", "--note", "--for":
		default:
			failUsage(stdout, stderr, fmt.Sprintf("未知参数: %q", name))
			return opts, false
		}
		if i+1 >= len(args) {
			failUsage(stdout, stderr, name+" 需要跟随 <值> 参数")
			return opts, false
		}
		value := args[i+1]
		// 以 -- 开头的是下一个旗标而不是值: 把它当值吞掉会让拼错的命令以怪方式通过。
		// --note 例外地允许空串 —— 空备注是合法输入。
		if strings.HasPrefix(value, "--") || (value == "" && name != "--note") {
			failUsage(stdout, stderr, name+" 需要跟随 <值> 参数")
			return opts, false
		}
		i++
		if name != "--scope" {
			if seen[name] {
				failUsage(stdout, stderr, name+" 至多出现一次")
				return opts, false
			}
			seen[name] = true
		}
		switch name {
		case "--scope":
			if _, err := autonomy.ParseScope(value); err != nil {
				failUsage(stdout, stderr, fmt.Sprintf("--scope %q 非法: %v", value, err))
				return opts, false
			}
			opts.scopes = append(opts.scopes, value)
		case "--ttl":
			d, err := time.ParseDuration(value)
			if err != nil {
				failUsage(stdout, stderr, fmt.Sprintf("--ttl %q 不是合法时长(如 30m、2h): %v", value, err))
				return opts, false
			}
			opts.ttl = d
		case "--count":
			n, err := strconv.Atoi(value)
			if err != nil {
				failUsage(stdout, stderr, fmt.Sprintf("--count %q 不是整数: %v", value, err))
				return opts, false
			}
			opts.count = n
		case "--note":
			opts.note = value
		case "--for":
			opts.forUser = value
		}
	}
	if len(opts.scopes) == 0 {
		failUsage(stdout, stderr, "grant add 至少需要一个 --scope")
		return opts, false
	}
	if opts.ttl <= 0 {
		failUsage(stdout, stderr, fmt.Sprintf("--ttl 必须为正时长, 得到 %s", opts.ttl))
		return opts, false
	}
	// 硬上限常量复用 SDK 的单一事实源, 不在 CLI 再写一份 24h/10。
	if opts.ttl > grant.GlobalMaxTTL {
		failUsage(stdout, stderr, fmt.Sprintf("--ttl %s 超过全局上限 %s", opts.ttl, grant.GlobalMaxTTL))
		return opts, false
	}
	if opts.count <= 0 {
		failUsage(stdout, stderr, fmt.Sprintf("--count 必须为正整数, 得到 %d", opts.count))
		return opts, false
	}
	if opts.count > grant.GlobalMaxUses {
		failUsage(stdout, stderr, fmt.Sprintf("--count %d 超过全局上限 %d", opts.count, grant.GlobalMaxUses))
		return opts, false
	}
	return opts, true
}

// issuer 是条子的真实发起人: 名字进 issued_by, uid 决定文件属主与签发权限。
type issuer struct {
	name string
	uid  uint32
}

// issuerIdentity 解析真实发起人: SUDO_USER 优先(它是 sudo 记录的原始调用者),
// 解析不出用户则 fail-closed 拒绝 —— 宁可不签, 也不把条子签成 root。
// 名字取 NSS 规范化后的 u.Username: 别名/大小写差异不该让名单里的用户被误判无权。
func issuerIdentity(euid int, sudoUser string, lookup func(string) (*user.User, error)) (int, string, error) {
	if sudoUser != "" {
		u, err := lookup(sudoUser)
		if err != nil {
			return 0, "", fmt.Errorf("SUDO_USER=%q 查不到对应用户, 拒绝签发: %v", sudoUser, err)
		}
		uid, err := parseUserUID(u)
		if err != nil {
			return 0, "", err
		}
		return int(uid), u.Username, nil
	}
	if u, err := lookup(strconv.Itoa(euid)); err == nil {
		return euid, u.Username, nil
	}
	// 查不到名字也照签: 名字只作线索, 权威是 uid。
	return euid, fmt.Sprintf("uid-%d", euid), nil
}

// grantIssuePlan 是一次签发的三方身份: 文件属主(签发者)与绑定的执行者。
type grantIssuePlan struct {
	issuer issuer
	// forUID 为 nil 表示不绑定执行者(非 root 用户签给自己的条子)。
	forUID  *uint32
	forUser string
}

// grantIssueUsageError 标记「这次调用本身不成立」的错误(非 root 用 --for、
// root 没写明给谁、目标用户不存在): 它们该回用法错(退出码 2), 而不是运行期故障。
type grantIssueUsageError struct{ msg string }

func (e grantIssueUsageError) Error() string { return e.msg }

func grantIssueUsagef(format string, args ...any) error {
	return grantIssueUsageError{msg: fmt.Sprintf(format, args...)}
}

// planGrantIssue 决定这次签发是谁签的、文件属主是谁、for_uid/for_user 写什么。
//
// 写明给谁时署名必须是 root 本身, 且**忽略 SUDO_USER**: 它只说明「谁请求 root
// 签的」, 不是署名者。若拿它顶替 root, chown 会把文件属主改成非 root, 而
// for_uid 只在 root 拥有的文件上可信, 于是这张条子的绑定立刻作废。
func planGrantIssue(euid int, sudoUser, forUser string, lookup func(string) (*user.User, error)) (grantIssuePlan, error) {
	if forUser != "" {
		if euid != 0 {
			return grantIssuePlan{}, grantIssueUsagef("只有 root 能指定给谁(--for <user>)")
		}
		u, err := lookup(forUser)
		if err != nil {
			return grantIssuePlan{}, grantIssueUsagef("用户 %q 不存在: %v", forUser, err)
		}
		uid, err := parseUserUID(u)
		if err != nil {
			return grantIssuePlan{}, err
		}
		// 文件属主保持 root: root 拥有的文件别人改不动, for_uid 才可信。
		return grantIssuePlan{
			issuer:  issuer{name: "root", uid: 0},
			forUID:  &uid,
			forUser: u.Username,
		}, nil
	}
	uid, name, err := issuerIdentity(euid, sudoUser, lookup)
	if err != nil {
		return grantIssuePlan{}, err
	}
	plan := grantIssuePlan{issuer: issuer{name: name, uid: uint32(uid)}}
	// 属主是 root 的未绑定条子谁都用不了(SDK 对 root 自己也不放行), 签出来只是垃圾。
	// 这一条同时兜住 euid==0 且无 SUDO_USER 与 SUDO_USER=root 两种入口。
	if plan.issuer.uid == 0 {
		return grantIssuePlan{}, grantIssueUsagef("root 签发必须写明给谁(--for <user>)")
	}
	return plan, nil
}

// lookupNameOrUID 让 issuerIdentity 的单一 lookup 缝同时覆盖两种解析:
// SUDO_USER 是名字, 而回退路径手里只有 euid 这个数字 id。
func lookupNameOrUID(key string) (*user.User, error) {
	if u, err := user.Lookup(key); err == nil {
		return u, nil
	}
	return user.LookupId(key)
}

// resolveIssuer 把当前进程的 euid 与 SUDO_USER 交给 issuerIdentity。
func resolveIssuer() (issuer, error) {
	uid, name, err := issuerIdentity(os.Geteuid(), os.Getenv("SUDO_USER"), lookupNameOrUID)
	if err != nil {
		return issuer{}, err
	}
	return issuer{name: name, uid: uint32(uid)}, nil
}

// parseUserUID 把 user.User 的数字 uid 解析成 uint32。
func parseUserUID(u *user.User) (uint32, error) {
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("用户 %q 的 uid %q 非法: %v", u.Username, u.Uid, err)
	}
	return uint32(uid), nil
}
