// Command daedalus-host is Daedalus's plugin host CLI: discover/inspect/verify/audit.
//
// Security boundary: the host is not the parent of any MCP server.
// run-plugin / render-unit only **print** the launch command / systemd ExecStart
// fragment constructed from the manifest; the real parent is systemd, which
// executes the server binary directly via the rendered ExecStart and preserves
// each service's DynamicUser/Landlock/seccomp/LoadCredential drop-in sandbox
// semantics. The host process itself never spawns child processes.
//
// Usage:
//
//	daedalus-host list [-dir <plugin dir>]
//	daedalus-host inspect <id> [-dir <plugin dir>]
//	daedalus-host verify <id> [-dir <plugin dir>]
//	daedalus-host run-plugin <id> [-dir <plugin dir>] [-- extra args...]
//	daedalus-host render-unit <id> [-dir <plugin dir>]
//	daedalus-host bootc {status|switch <imgref> --digest sha256:<hex>|rollback} [--yes]
//
// The plugin dir defaults to /opt/daedalus/plugins (built into the image at build
// time) and can be overridden by DAEDALUS_PLUGIN_DIR or the -dir flag (flag wins).
// Exit codes: 0 success, 1 runtime/verification failure, 2 usage error.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Daedalusys/daedalus-sdk/audit"
	"github.com/Daedalusys/daedalus-sdk/i18n"
	"github.com/Daedalusys/daedalus-sdk/plugin"
	"github.com/Daedalusys/daedalus-sdk/version"
)

// Exit codes match the daedalus CLI family: 0 success, 1 runtime, 2 usage error.
const (
	exitOK      = 0
	exitRuntime = 1
	exitUsage   = 2
)

// DefaultPluginDir is the in-image plugin root (built at image build, no runtime install).
const DefaultPluginDir = "/opt/daedalus/plugins"

// EnvPluginDir overrides the default plugin dir (for dev); the -dir flag takes precedence over the env var.
const EnvPluginDir = "DAEDALUS_PLUGIN_DIR"

// hostIdentity is the caller identity written to the audit log.
const hostIdentity = "daedalus-host"

// usage returns the help text printed for -h/--help and usage errors (lists all
// subcommands, including the non-parent statement). Text comes from i18n.T per
// locale, bilingual en_US/zh_CN; {0} is filled with the version.
// i18n keys: host.usage.prefix / host.usage.body (locale json is the single source of truth).
func usage() string {
	return i18n.T("host.usage.prefix") + i18n.T("host.usage.body", version.Version)
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run parses global flags, dispatches subcommands, and returns the exit code. stdout/stderr are injected for test capture.
func run(argv []string, stdout, stderr io.Writer) int {
	i18n.Init() // i18n.Init() fixes the locale once (LC_ALL > LANG > en_US); all user-visible text goes through i18n.T.
	rest, dirFlag, err := splitDirFlag(argv)
	if err != nil {
		fmt.Fprintf(stderr, "daedalus-host: %v\n", err)
		return exitUsage
	}
	if len(rest) == 0 {
		fmt.Fprint(stderr, usage())
		return exitUsage
	}
	cmd, args := rest[0], rest[1:]
	if cmd == "-h" || cmd == "--help" || cmd == "help" {
		fmt.Fprint(stdout, usage())
		return exitOK
	}
	pluginDir := resolvePluginDir(dirFlag)

	switch cmd {
	case "list":
		code := cmdList(stdout, stderr, pluginDir)
		hostAudit("host_list", pluginDir, "", code)
		return code
	case "drift":
		return cmdDrift(stdout, stderr, args)
	case "ownership":
		return cmdOwnership(stdout, stderr, args)
	case "controller":
		return cmdController(stdout, stderr, args)
	case "rescue":
		code := cmdRescue(stdout, stderr, args)
		hostAudit("host_rescue_vnc", pluginDir, "", code)
		return code
	case "node":
		// Control-plane managed node list (audit is written inside the subcommand per list/add).
		return cmdNode(stdout, stderr, args)
	case "plan":
		// Cross-machine Plan submit/query/human-in-loop recovery (audit likewise per subcommand).
		return cmdPlan(stdout, stderr, args)
	case "bootc":
		// Local bootc deployment management (read-only status / switch / rollback); writes
		// require --yes, semantics in bootc.go. Privileged actions follow the same discipline
		// as rescue: do them directly, but always audit (denials also leave a trace).
		code := cmdBootc(stdout, stderr, args)
		hostAudit("host_bootc", pluginDir, bootcAuditTarget(args), code)
		return code
	case "mcp-config":
		// Generate external AI client MCP config from the local plugin dir (read-only; no spawn, no files written).
		code := cmdMcpConfig(stdout, stderr, args, pluginDir)
		hostAudit("host_mcp_config", pluginDir, "", code)
		return code
	case "inspect", "verify", "run-plugin", "render-unit":
		id, tail, err := parseIDArgs(args)
		if err != nil {
			fmt.Fprintf(stderr, "daedalus-host: %s: %v\n", cmd, err)
			hostAudit("host_"+auditSlug(cmd), pluginDir, "", exitUsage)
			return exitUsage
		}
		if id == "" {
			fmt.Fprintf(stderr, "daedalus-host: %s: %s\n", cmd, i18n.T("host.error.missing_id"))
			// An empty id is also a denied call: same discipline as parse failure/invalid id/
			// extra args rejection branches, a denied audit must be written before exiting
			// (the evidence boundary must not miss records).
			hostAudit("host_"+auditSlug(cmd), pluginDir, "", exitUsage)
			return exitUsage
		}
		tool := "host_" + auditSlug(cmd)
		// Only run-plugin accepts trailing args after `--`; other subcommands given tail args return a usage error.
		if len(tail) > 0 && cmd != "run-plugin" {
			fmt.Fprintf(stderr, "daedalus-host: %s: %s\n", cmd, i18n.T("host.error.extra_args"))
			hostAudit(tool, pluginDir, id, exitUsage)
			return exitUsage
		}
		// id injection defense: invalid grammar such as '../' is always rejected and never used to build paths.
		if !plugin.ValidID(id) {
			fmt.Fprintf(stderr, "daedalus-host: %s: %s\n", cmd, i18n.T("host.error.invalid_id", id))
			hostAudit(tool, pluginDir, id, exitUsage)
			return exitUsage
		}
		st := loadPlugin(pluginDir, id)
		var code int
		switch cmd {
		case "inspect":
			code = cmdInspect(stdout, stderr, st)
		case "verify":
			code = cmdVerify(stdout, stderr, st)
		case "run-plugin":
			code = cmdRunPlugin(stdout, stderr, st, tail)
		case "render-unit":
			code = cmdRenderUnit(stdout, stderr, st)
		}
		hostAudit(tool, pluginDir, id, code)
		return code
	default:
		fmt.Fprintf(stderr, "daedalus-host: %s\n\n", i18n.T("host.error.unknown_cmd", cmd))
		fmt.Fprint(stderr, usage())
		return exitUsage
	}
}

// splitDirFlag extracts -dir/--dir <value> from any position (flags after the subcommand are also accepted).
func splitDirFlag(argv []string) (rest []string, dir string, err error) {
	rest = make([]string, 0, len(argv))
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		if a == "-dir" || a == "--dir" {
			if i+1 >= len(argv) {
				return nil, "", errors.New(i18n.T("host.error.dir_needs_value"))
			}
			dir = argv[i+1]
			i++
			continue
		}
		rest = append(rest, a)
	}
	return rest, dir, nil
}

// parseIDArgs extracts the <id> positional arg and supports trailing args in the form `-- extra...` (run-plugin).
func parseIDArgs(args []string) (id string, tail []string, err error) {
	for i, a := range args {
		if a == "--" {
			if i != 1 {
				return "", nil, errors.New(i18n.T("host.error.tail_position"))
			}
			return args[0], args[2:], nil
		}
	}
	if len(args) > 1 {
		return "", nil, fmt.Errorf("%s", i18n.T("host.error.too_many_args", args[1:]))
	}
	if len(args) == 0 {
		return "", nil, nil
	}
	return args[0], nil, nil
}

// resolvePluginDir applies priority flag > env var > image default.
func resolvePluginDir(flagVal string) string {
	if flagVal != "" {
		return flagVal
	}
	if v := os.Getenv(EnvPluginDir); v != "" {
		return v
	}
	return DefaultPluginDir
}

// auditSlug maps a subcommand name to the audit tool-name suffix (run-plugin -> run_plugin).
func auditSlug(cmd string) string {
	return strings.ReplaceAll(cmd, "-", "_")
}

// hostAudit appends a hash-chain audit entry best-effort: identity=daedalus-host,
// tool=host_<command>, args records the plugin dir and id, outcome maps the exit
// code (0->success, 1->error, 2->denied). Any write failure is silently ignored --
// audit is best-effort and must never take down host subcommands.
func hostAudit(tool, pluginDir, id string, code int) {
	outcome := "success"
	switch code {
	case exitRuntime:
		outcome = "error"
	case exitUsage:
		outcome = "denied"
	}
	argsJSON := marshalArgs(map[string]string{"dir": pluginDir, "id": id})
	v, err := audit.ParseValue(string(argsJSON))
	if err != nil { // map[string]string serialization is always valid JSON; fall back to raw string.
		v = audit.NewString(string(argsJSON))
	}
	_, _ = audit.LogAudit(audit.Entry{ // errors are silently dropped (best-effort).
		Identity: hostIdentity,
		Tool:     tool,
		Args:     v,
		Outcome:  outcome,
	})
}
