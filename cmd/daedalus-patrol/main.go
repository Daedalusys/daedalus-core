// Command daedalus-patrol is the oneshot patrol entry point: load the checklist,
// run one round, and hand changes to notifications.
//
//	daedalus-patrol run --node <id>          run one round
//	daedalus-patrol checklist [--node <id>]  print the merged checklist (debug view)
//	daedalus-patrol version                  print the version
//
// Exit codes match the daedalus CLI family: 0 success, 1 runtime failure, 2 usage;
// patrol only reports and never mutates.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	sdkversion "github.com/Daedalusys/daedalus-sdk/version"

	"github.com/Daedalusys/daedalus-core/internal/fleet"
	"github.com/Daedalusys/daedalus-core/internal/mailer"
	"github.com/Daedalusys/daedalus-core/internal/patrol"
)

// Exit codes (consistent with the daedalus-host / daedalus-tx family).
const (
	exitOK      = 0
	exitRuntime = 1
	exitUsage   = 2
)

const (
	// defaultConfigPath is the single source of truth for the checklist and run parameters in the image.
	defaultConfigPath = "/etc/daedalus/patrol.toml"
	// defaultStateDir / defaultRoundRoot share the root with the unit's StateDirectory.
	defaultStateDir  = "/var/lib/daedalus-patrol/state"
	defaultRoundRoot = "/var/lib/daedalus-patrol/round"
	// defaultNodeTimeout is the fallback execution limit for the AI client (excluding gateway start/stop and delivery).
	defaultNodeTimeout = 10 * time.Minute
	// unitStartTimeout matches TimeoutStartSec in daedalus-patrol.service.
	// systemd SIGTERMs the whole round on timeout, so node_timeout must leave wrap-up headroom.
	unitStartTimeout = 15 * time.Minute
	// SMTP credentials come from the systemd credentials dir; files may be empty (passwordless delivery is valid).
	credentialsDirEnv      = "CREDENTIALS_DIRECTORY"
	smtpUsernameCredential = "smtp-username"
	smtpPasswordCredential = "smtp-password"
)

// Compile-time pin for the wiring seam: fleet.ToolCaller satisfies patrol's node-call surface directly with no adapter.
var _ patrol.Fleet = (*fleet.ToolCaller)(nil)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run dispatches subcommands and returns the exit code. stdout/stderr are injected for table-driven tests.
func run(argv []string, stdout, stderr io.Writer) int {
	if len(argv) == 0 {
		fmt.Fprint(stderr, usage())
		return exitUsage
	}
	switch sub, args := argv[0], argv[1:]; sub {
	case "-h", "--help", "help":
		fmt.Fprint(stdout, usage())
		return exitOK
	case "run":
		return cmdRun(args, stdout, stderr)
	case "checklist":
		return cmdChecklist(args, stdout, stderr)
	case "version":
		fmt.Fprintf(stdout, "daedalus-patrol %s\n", sdkversion.Version)
		return exitOK
	default:
		fmt.Fprintf(stderr, "daedalus-patrol: 未知子命令: %s\n\n%s", sub, usage())
		return exitUsage
	}
}

// cmdRun runs one round: load config -> wire Runner -> run -> map result to an exit code.
//
// "Round failed" and "round succeeded with no changes" stay distinct: on failure the
// exit code is non-zero so systemd records a failed state; a successful no-change round
// is normal and exits 0.
func cmdRun(argv []string, stdout, stderr io.Writer) int {
	fs, config, node := newFlagSet("run")
	stateDir := fs.String("state-dir", defaultStateDir, "跨轮状态目录(每节点一个 <node>.json)")
	roundRoot := fs.String("round-root", defaultRoundRoot, "轮次目录根")
	if code, ok := parseFlags(fs, argv, stdout, stderr); !ok {
		return code
	}
	if code, ok := checkNodeID(*node, true, stderr); !ok {
		return code
	}

	cfg, err := patrol.LoadConfig(*config)
	if err != nil {
		fmt.Fprintf(stderr, "daedalus-patrol: 读取配置失败: %v\n", err)
		return exitRuntime
	}
	timeout, err := nodeTimeout(cfg.Patrol.NodeTimeout)
	if err != nil {
		fmt.Fprintf(stderr, "daedalus-patrol: %v\n", err)
		return exitRuntime
	}
	reg, err := fleet.OpenRegistry()
	if err != nil {
		fmt.Fprintf(stderr, "daedalus-patrol: 打开节点注册表失败: %v\n", err)
		return exitRuntime
	}

	runner := &patrol.Runner{
		Config: patrol.RunConfig{
			ChecklistPath: *config,
			StatePath:     filepath.Join(*stateDir, *node+".json"),
			RoundRoot:     *roundRoot,
			NodeID:        *node,
			AICommand:     cfg.Patrol.AIClient.Command,
			NodeTimeout:   timeout,
		},
		Fleet: fleet.NewToolCaller(reg),
		Mail:  &mailer.Sender{Config: smtpConfig(cfg.Patrol.SMTP)},
	}

	// Let a stopped oneshot unit wrap up the round quickly instead of waiting for the AI client timeout.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	fmt.Fprintf(stdout, "daedalus-patrol: 节点 %s 开始一轮巡检\n", *node)
	changes, err := runner.Run(ctx)
	printSummary(stdout, changes)
	if err != nil {
		fmt.Fprintf(stderr, "daedalus-patrol: 本轮巡检失败: %v\n", err)
		return exitRuntime
	}
	return exitOK
}

// cmdChecklist prints the merged checklist. Disabled items are printed too -- this
// subcommand exists for debugging configuration, and "why did this item not run"
// is usually because it is marked disabled here.
func cmdChecklist(argv []string, stdout, stderr io.Writer) int {
	fs, config, node := newFlagSet("checklist")
	if code, ok := parseFlags(fs, argv, stdout, stderr); !ok {
		return code
	}
	if code, ok := checkNodeID(*node, false, stderr); !ok {
		return code
	}

	cl, err := patrol.LoadChecklist(*config, *node)
	if err != nil {
		fmt.Fprintf(stderr, "daedalus-patrol: 读取清单失败: %v\n", err)
		return exitRuntime
	}

	scope := "全局"
	if *node != "" {
		scope = *node
	}
	fmt.Fprintf(stdout, "清单:%s(%d 项)\n", scope, len(cl.Items))
	if len(cl.Items) == 0 {
		fmt.Fprintln(stdout, "清单为空:巡检无事可做")
		return exitOK
	}
	for _, it := range cl.Items {
		state := "启用"
		if !it.Enabled {
			state = "停用"
		}
		tools := "全部可远程调用的工具"
		if it.Tools != nil {
			// Explicitly writing tools = [] differs from omitting it: the former means "no tools are suggested for this item".
			tools = fmt.Sprintf("%v", it.Tools)
		}
		fmt.Fprintf(stdout, "- %s [%s] %s\n    prompt: %s\n    建议工具: %s\n", it.ID, it.Severity, state, it.Prompt, tools)
	}
	return exitOK
}

// printSummary prints the round result as one line for journald cross-checking against the email.
func printSummary(stdout io.Writer, changes patrol.Changes) {
	fmt.Fprintf(stdout, "本轮变化:新增 %d · 恶化 %d · 恢复 %d · 持续 %d\n",
		len(changes.Added), len(changes.Worsened), len(changes.Recovered), len(changes.Ongoing))
}

// nodeTimeout parses [patrol].node_timeout; omitted uses the fallback, anything invalid is rejected.
func nodeTimeout(raw string) (time.Duration, error) {
	if strings.TrimSpace(raw) == "" {
		return defaultNodeTimeout, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("巡检配置的 node_timeout %q 非法: %w", raw, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("巡检配置的 node_timeout %q 必须为正", raw)
	}
	// Leave 3 minutes for gateway start/stop, sending mail, and persisting state: systemd's TimeoutStartSec is the hard boundary.
	if d > unitStartTimeout-3*time.Minute {
		return 0, fmt.Errorf(
			"巡检配置的 node_timeout %q 过大:单元的 TimeoutStartSec 是 %s,超时会被 systemd 提前终止本轮(要更长轮次请同时改单元)",
			raw, unitStartTimeout)
	}
	return d, nil
}

// smtpConfig combines the delivery config section with credentials from the credentials dir.
// Credentials never go into patrol.toml or unit files.
func smtpConfig(c patrol.SMTPConfig) mailer.Config {
	return mailer.Config{
		Host:     c.Host,
		Port:     c.Port,
		Username: readCredential(smtpUsernameCredential),
		Password: readCredential(smtpPasswordCredential),
		From:     c.From,
		To:       c.To,
		StartTLS: c.StartTLS,
	}
}

// readCredential reads one credential from the systemd credentials dir; an unset dir
// or missing file returns the empty string (passwordless delivery), and trailing
// newlines are stripped when present.
func readCredential(name string) string {
	dir := os.Getenv(credentialsDirEnv)
	if dir == "" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// newFlagSet builds the shared flag set for each subcommand. Output is discarded so
// usage errors use this file's wording instead of the flag package printing its own copy.
func newFlagSet(name string) (*flag.FlagSet, *string, *string) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	config := fs.String("config", defaultConfigPath, "清单与运行参数的文件路径")
	node := fs.String("node", "", "节点 id")
	return fs, config, node
}

// checkNodeID validates --node. run requires a node (without one the state file and
// local checklist cannot be located); checklist may omit it (meaning global baseline
// only). A non-empty value must be a valid node id -- it is joined into the state file
// path, so shapes containing path separators or .. are rejected as usage errors here.
func checkNodeID(node string, required bool, stderr io.Writer) (int, bool) {
	if node == "" {
		if required {
			fmt.Fprintf(stderr, "daedalus-patrol: run 需要 --node <节点 id>\n\n%s", usage())
			return exitUsage, false
		}
		return exitOK, true
	}
	if !patrol.ValidNodeID(node) {
		fmt.Fprintf(stderr, "daedalus-patrol: --node 非法:%q(只允许字母、数字与 . _ -)\n\n%s", node, usage())
		return exitUsage, false
	}
	return exitOK, true
}

// parseFlags parses flags and normalizes usage errors. -h/--help is a success path (print usage to stdout, exit 0).
func parseFlags(fs *flag.FlagSet, argv []string, stdout, stderr io.Writer) (int, bool) {
	if err := fs.Parse(argv); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, usage())
			return exitOK, false
		}
		fmt.Fprintf(stderr, "daedalus-patrol: %s 参数非法: %v\n\n%s", fs.Name(), err, usage())
		return exitUsage, false
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "daedalus-patrol: %s 不接受位置参数: %v\n\n%s", fs.Name(), fs.Args(), usage())
		return exitUsage, false
	}
	return exitOK, true
}

func usage() string {
	return "daedalus-patrol —— Daedalus 巡检 CLI (core " + sdkversion.Version + ")\n\n" +
		"用法:\n" +
		"  daedalus-patrol run --node <id> [--config <path>] [--state-dir <dir>] [--round-root <dir>]\n" +
		"      跑一轮巡检:起本轮 MCP 网关、拉起 AI 客户端、把发现变化发邮件。\n" +
		"  daedalus-patrol checklist [--node <id>] [--config <path>]\n" +
		"      打印合并后的清单(全局基线 + 节点专属段),含停用项。\n" +
		"  daedalus-patrol version\n" +
		"      打印版本。\n\n" +
		"旗标:\n" +
		"  --config <path> —— 清单与运行参数文件,默认 " + defaultConfigPath + "。\n" +
		"  --node <id> —— 节点 id;它决定叠哪一段节点专属清单,以及状态按哪个节点落盘。\n" +
		"  --state-dir <dir> —— 跨轮状态目录,默认 " + defaultStateDir + "。\n" +
		"  --round-root <dir> —— 轮次目录根,默认 " + defaultRoundRoot + "。\n"
}
