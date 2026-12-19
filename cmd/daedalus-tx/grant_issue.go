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

// grantAddOptions is the flag set for grant add.
type grantAddOptions struct {
	scopes  []string
	ttl     time.Duration
	count   int
	note    string
	forUser string
}

// parseGrantAddArgs parses add flags and checks global hard limits; any shape error is a usage error (exit 2).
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
		// A value starting with -- is the next flag, not a value: swallowing it
		// would let misspelled commands pass oddly. --note is the exception and
		// allows an empty string, which is valid input.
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
	// Reuse the SDK's single source of truth for hard limits instead of duplicating 24h/10 in the CLI.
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

// issuer is the grant's real issuer: name goes into issued_by, uid determines file ownership and signing permission.
type issuer struct {
	name string
	uid  uint32
}

// issuerIdentity resolves the real issuer: SUDO_USER takes priority (sudo's
// original caller); if the user cannot be resolved, fail-closed -- better no
// grant than signing as root. The name uses NSS-normalized u.Username so
// aliases/case differences do not misjudge a listed signer as unauthorized.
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
	// Sign even when the name is unavailable: the name is a hint; uid is authoritative.
	return euid, fmt.Sprintf("uid-%d", euid), nil
}

// grantIssuePlan is the identity trio for one issue: file owner (issuer) and bound executor.
type grantIssuePlan struct {
	issuer issuer
	// forUID == nil means no bound executor (a non-root user issuing to itself).
	forUID  *uint32
	forUser string
}

// grantIssueUsageError marks errors where the invocation itself is invalid
// (non-root using --for, root omitting the target, missing target user): these
// are usage errors (exit 2), not runtime failures.
type grantIssueUsageError struct{ msg string }

func (e grantIssueUsageError) Error() string { return e.msg }

func grantIssueUsagef(format string, args ...any) error {
	return grantIssueUsageError{msg: fmt.Sprintf(format, args...)}
}

// planGrantIssue decides who signs, who owns the file, and what for_uid/for_user
// contain.
//
// When targeting a user, the signer must be root itself and SUDO_USER is
// ignored: it says who asked root to sign, not who signed. Using it in place of
// root would chown the file to non-root, and for_uid is trusted only on
// root-owned files, voiding the binding immediately.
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
		// Keep the file owned by root: only root-owned files are untamperable, which makes for_uid trustworthy.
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
	// A root-owned unbound grant is unusable (the SDK does not allow root
	// itself), so it would be garbage. This also covers euid==0 without
	// SUDO_USER and SUDO_USER=root.
	if plan.issuer.uid == 0 {
		return grantIssuePlan{}, grantIssueUsagef("root 签发必须写明给谁(--for <user>)")
	}
	return plan, nil
}

// lookupNameOrUID lets issuerIdentity's single lookup seam cover both: SUDO_USER
// is a name, while the fallback has only the numeric euid.
func lookupNameOrUID(key string) (*user.User, error) {
	if u, err := user.Lookup(key); err == nil {
		return u, nil
	}
	return user.LookupId(key)
}

// resolveIssuer passes the current process euid and SUDO_USER to issuerIdentity.
func resolveIssuer() (issuer, error) {
	uid, name, err := issuerIdentity(os.Geteuid(), os.Getenv("SUDO_USER"), lookupNameOrUID)
	if err != nil {
		return issuer{}, err
	}
	return issuer{name: name, uid: uint32(uid)}, nil
}

// parseUserUID parses user.User's numeric uid into uint32.
func parseUserUID(u *user.User) (uint32, error) {
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("用户 %q 的 uid %q 非法: %v", u.Username, u.Uid, err)
	}
	return uint32(uid), nil
}
