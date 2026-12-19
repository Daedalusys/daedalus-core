// Command daedalus-tx is Daedalus's transaction-primitive CLI (AIOS object model C3).
//
//	Subcommands:
//
//	daedalus-tx begin
//	daedalus-tx propose  <tx-id> <adapter> <args-json> [--unit-dir <path>]
//	daedalus-tx apply    <tx-id> [--unit-dir <path>]
//	daedalus-tx rollback <tx-id> [--unit-dir <path>]
//	daedalus-tx resolve  <tx-id>
//	daedalus-tx status   <tx-id>
//	daedalus-tx service-observe --unit <name>
//	daedalus-tx task-observe --name <timer> [--unit-dir <path>]
//	daedalus-tx container-observe --name <name>
//	daedalus-tx grant add --scope <scope> [--ttl <dur>] [--count N] [--note <text>] [--for <user>]
//	daedalus-tx grant list
//	daedalus-tx grant revoke <id>
//	daedalus-tx pending list
//	daedalus-tx pending show <pending-id>
//	daedalus-tx approve  <pending-id> --expect-sha256 <hash>
//
// stdout contract (each subcommand prints **exactly one** machine-readable JSON
// document; the copilot layer parses CLI stdout, not JSON-RPC):
//   - begin   -> {"tx_id":"<16hex>"}
//   - propose/apply/rollback/resolve/status -> full transaction log (id/created_at/status/steps/rollback_plan)
//   - service-observe -> {"unit","active_state","unit_file_state","enabled","running","known"} (exactly six keys)
//   - task-observe -> {"timer","enabled_state","unit_file_exists","enabled","known"} (exactly five keys)
//   - container-observe -> {"container","exists","state_running","image","status","known"} (exactly six keys)
//   - grant add/list/revoke -> grant document / grant list / {"revoked":"<id>"}
//   - pending list -> {"pending":[...],"invalid":[...]}; pending show -> pending view
//     (both carry requested_by / requested_by_uid from the pending file's stat owner)
//   - approve -> approval record document (including the approved argv echo);
//     --expect-sha256 is required and must match the current pending entry;
//     non-root is always rejected (exit 2)
//   - any error -> {"error":"..."} with a non-zero exit code
//
// Exit codes align with the daedalus CLI family (mirroring cmd/daedalus-host/main.go):
// 0 success, 1 runtime, 2 usage error. See usage() for the service-observe split
// (a unit-level "not found" is an observation result -> 0 with known=false; only
// process-level failure is 1).
//
// v1 execution model: daedalus-tx is **the calling user's own process**, with no
// systemd unit; user-scope limits are enforced unconditionally by adapter path
// guards. This binary **may spawn** subprocesses (backup/rollback); the host's
// no-spawn rule belongs to a different binary.
//
// Audit stamping rules (load-bearing): only begin (step 0), apply (steps 1..N
// ascending), and rollback (steps N+1..) transaction entries carry
// Entry.TxID/TxStep; propose, status, and resolve emit **empty-TxID** entries
// (tx-id only in args). identity=daedalus-tx, tool=daedalus_tx_<sub>. begin's
// tx_prev_hash is seeded under the SDK audit package's flock (see
// audit.LogAudit); apply/rollback step chains are explicitly linked across
// processes by this CLI scanning the audit log for the transaction's previous
// in-tx entry_hash.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/Daedalusys/daedalus-sdk/version"
)

// Exit codes (consistent with the daedalus-host/daedalus-audit family).
const (
	exitOK      = 0
	exitRuntime = 1
	exitUsage   = 2
)

// txIdentity is the caller identity written to the audit log.
const txIdentity = "daedalus-tx"

// txIDPattern matches the internal/tx shape gate: 8 crypto/rand bytes as lowercase hex.
// The CLI validates positional args before touching any log/disk (CLI-side
// defense in depth alongside tx.Load).
var txIDPattern = regexp.MustCompile(`^[a-f0-9]{16}$`)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run dispatches subcommands and returns the exit code. stdout/stderr are injected for tests (mirroring host).
func run(argv []string, stdout, stderr io.Writer) int {
	if len(argv) == 0 {
		fmt.Fprint(stderr, usage())
		return exitUsage
	}
	sub, args := argv[0], argv[1:]
	switch sub {
	case "-h", "--help", "help":
		fmt.Fprint(stdout, usage())
		return exitOK
	case "begin":
		if len(args) != 0 {
			return failUsage(stdout, stderr, "begin 不接受参数")
		}
		return cmdBegin(stdout, stderr)
	case "propose":
		return cmdPropose(args, stdout, stderr)
	case "apply":
		return cmdApply(args, stdout, stderr)
	case "rollback":
		return cmdRollback(args, stdout, stderr)
	case "resolve":
		return cmdResolve(args, stdout, stderr)
	case "status":
		return cmdStatus(args, stdout, stderr)
	case "service-observe":
		return cmdServiceObserve(args, stdout, stderr)
	case "task-observe":
		return cmdTaskObserve(args, stdout, stderr)
	case "container-observe":
		return cmdContainerObserve(args, stdout, stderr)
	case "grant":
		return cmdGrant(args, stdout, stderr)
	case "pending":
		return cmdPending(args, stdout, stderr)
	case "approve":
		return cmdApprove(args, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "daedalus-tx: 未知子命令: %s\n\n", sub)
		fmt.Fprint(stderr, usage())
		return exitUsage
	}
}

// wantIDArgs validates positional args for id-taking subcommands: exactly one,
// matching the tx-id shape. Returns (id, exitCode, ok). On ok=false exitCode is
// exitUsage; an invalid shape is rejected **before touching the log path** (an
// invalid id never takes part in path building or disk writes).
func wantIDArgs(args []string, stdout, stderr io.Writer) (string, int, bool) {
	if len(args) != 1 {
		fmt.Fprint(stderr, usage())
		return "", exitUsage, false
	}
	id := args[0]
	if !txIDPattern.MatchString(id) {
		return "", failUsage(stdout, stderr,
			fmt.Sprintf("事务 ID 非法: %q (需匹配 ^[a-f0-9]{16}$)", id)), false
	}
	return id, exitOK, true
}

// failUsage prints {"error":...} to stdout (keeping the stdout JSON contract)
// and echoes it to stderr; returns exitUsage. Used for argument-level usage
// errors (arity/shape).
func failUsage(stdout, stderr io.Writer, msg string) int {
	printError(stdout, msg)
	fmt.Fprintf(stderr, "daedalus-tx: %s\n", msg)
	return exitUsage
}

// failRuntime prints {"error":...} to stdout (errors are machine-readable JSON
// too) and echoes to stderr; returns exitRuntime. Runtime errors (not found /
// illegal transition / adapter failure) all use this exit.
func failRuntime(stdout, stderr io.Writer, msg string) int {
	printError(stdout, msg)
	fmt.Fprintf(stderr, "daedalus-tx: %s\n", msg)
	return exitRuntime
}

// errDoc is the error document (error shape of the stdout JSON contract).
type errDoc struct {
	Error string `json:"error"`
}

// beginDoc is the stdout shape of begin.
type beginDoc struct {
	TxID string `json:"tx_id"`
}

// printJSON serializes v as **single-line compact** JSON into w with a trailing newline (exactly one document).
func printJSON(w io.Writer, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		fmt.Fprintf(os.Stderr, "daedalus-tx: 序列化输出失败: %v\n", err)
		return
	}
	_, _ = w.Write(append(data, '\n'))
}

// printError writes the {"error":...} error document.
func printError(w io.Writer, msg string) { printJSON(w, errDoc{Error: msg}) }

// usage returns the help text for -h/--help and usage errors (lists all subcommands and the stdout contract).
func usage() string {
	return "daedalus-tx —— Daedalus 事务原语 CLI (core " + version.Version + ")\n\n" +
		"用法:\n" +
		"  daedalus-tx begin\n" +
		"  daedalus-tx propose  <tx-id> <adapter> <args-json> [--unit-dir <path>]\n" +
		"  daedalus-tx apply    <tx-id> [--unit-dir <path>]\n" +
		"  daedalus-tx rollback <tx-id> [--unit-dir <path>]\n" +
		"  daedalus-tx resolve   <tx-id>\n" +
		"  daedalus-tx status   <tx-id>\n" +
		"  daedalus-tx service-observe --unit <name>\n" +
		"  daedalus-tx task-observe --name <timer> [--unit-dir <path>]\n" +
		"  daedalus-tx container-observe --name <name>\n" +
		"  daedalus-tx grant add    --scope <scope> [--scope <scope>...] [--ttl <dur>] [--count N] [--note <text>] [--for <user>]\n" +
		"  daedalus-tx grant list\n" +
		"  daedalus-tx grant revoke <id>\n" +
		"  daedalus-tx pending list\n" +
		"  daedalus-tx pending show <pending-id>\n" +
		"  daedalus-tx approve  <pending-id> --expect-sha256 <hash>   (仅 root)\n\n" +
		"旗标:\n" +
		"  --unit-dir <path> —— service.set 单元文件解析目录覆写(集成测试逃生舱;\n" +
		"      不给时按 $HOME/.config/systemd/user 解析; 只影响解析目录, 守卫恒生效)。\n" +
		"  --unit <name> —— service-observe 观测的 user 域单元名; 必须带 .service 后缀\n" +
		"      (观测侧绝不隐式补后缀或改名: 防「以为观测 A、实际查 B」)。\n" +
		"  --name <name> —— task-observe / container-observe 观测的名字; task 侧必须带\n" +
		"      .timer 后缀(绝不隐式补后缀或改名), container 侧必须过容器名称门。\n" +
		"  --scope <scope> —— grant add 覆盖的作用域, 可重复; 严格形态\n" +
		"      systemd:user:<action>:<target> 或 <runtime>:<action>:<target>。\n" +
		"  --ttl <dur> —— grant add 的有效期(默认 30m), 全局上限 24h。\n" +
		"  --count N —— grant add 的可用次数(默认 1), 全局上限 10。\n" +
		"  --note <text> —— 条子备注(只作线索, 不参与判定)。\n" +
		"  --for <user> —— grant add 把条子绑定给该用户(执行者); 只有 root 能用;\n" +
		"      root 签发必须写明给谁(未写明的 root 条子谁都用不了)。\n" +
		"  grant 条子目录默认 /run/daedalus/grants, 可用 DAEDALUS_GRANTS_DIR 覆盖;\n" +
		"      签发身份 = 文件属主 uid(SUDO_USER 优先, 否则当前用户), 撤销别人的条子需要 root。\n" +
		"  待办根目录默认 /run/daedalus/pending(1777 粘滞位), 可用 DAEDALUS_PENDING_DIR 覆盖;\n" +
		"      每个用户的待办落在 <根目录>/<uid>/(0700), 请求者归属按文件属主判定;\n" +
		"      pending list 列出所有用户的待办(按请求者归属显示), pending show 跨所有用户目录查找。\n" +
		"      批准目录默认 /run/daedalus/approvals(0755 root:root), 可用 DAEDALUS_APPROVALS_DIR 覆盖。\n" +
		"  approve 只绑定 argv_sha256 = sha256(NUL 连接的 argv), 参数一变就是新动作;\n" +
		"      --expect-sha256 必填, 从 pending show/list 的 argv_sha256 抄过来;\n" +
		"      当前待办的指纹与它不一致 ⇒ 拒绝批准(退出码 1)且不写批准记录。\n" +
		"      待办过期即作废, 非 root 一律拒绝(退出码 2)。\n" +
		"输出: 每条子命令向 stdout 打印恰一份机器可读 JSON 文档;\n" +
		"      begin → {\"tx_id\":\"<16hex>\"}; propose/apply/rollback/resolve/status → 事务日志全文;\n" +
		"      service-observe → {\"unit\",\"active_state\",\"unit_file_state\",\"enabled\",\"running\",\"known\"}(恰六键);\n" +
		"      task-observe → {\"timer\",\"enabled_state\",\"unit_file_exists\",\"enabled\",\"known\"}(恰五键);\n" +
		"      container-observe → {\"container\",\"exists\",\"state_running\",\"image\",\"status\",\"known\"}(恰六键);\n" +
		"      grant add → 条子文档; grant list → {\"grants\":[...],\"invalid\":[...]}; grant revoke → {\"revoked\":\"<id>\"};\n" +
		"      pending list → {\"pending\":[...],\"invalid\":[...]}; pending show → 待办视图;\n" +
		"      approve → 批准记录文档(含被批准的 argv 回显); 错误 → {\"error\":\"...\"}。\n" +
		"可用 adapter: " + strings.Join(registeredAdapterNames(), ", ") + "\n" +
		"退出码: 0 成功 / 1 运行期 / 2 用法错误。\n" +
		"      service-observe 细分: 单元级失败(单元不存在/属性取不到)⇒ 0 且 known=false;\n" +
		"      systemctl 进程级故障(起不来 126 / 超时 124)⇒ 1; 用法错(含非 .service 单元)⇒ 2。\n" +
		"      task-observe / container-observe 同款三分: 单元/容器查不到是合法结果 ⇒ 0\n" +
		"      (task 侧 known=false, container 侧 known=true + exists=false); 进程级故障 ⇒ 1;\n" +
		"      用法错(含无 .timer 后缀 / 非法容器名)⇒ 2。\n" +
		"      known=false 时 stderr 会给出原因, 故「stderr 非空」不等于失败。\n"
}

// registeredAdapterNames lists registered adapter names from the registry (so
// propose --help shows available adapters) in ascending order for deterministic
// help text (map iteration order is random).
func registeredAdapterNames() []string {
	names := make([]string, 0, len(registry))
	for name := range registry {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
