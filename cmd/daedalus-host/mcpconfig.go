// mcpconfig.go: the mcp-config subcommand -- generate MCP config for external AI
// clients from the local plugin directory.
//
// Why this command exists (instead of a hand-copied sample):
//   - paths drift: each capability plugin's executable install path on the host is
//     variable (in-image /opt/daedalus/plugins, arbitrary dirs in dev), so a
//     hand-copied sample inevitably mismatches;
//   - hand-copying ALLOW_COMMANDS is more dangerous: policy.toml's ALLOW_COMMANDS
//     has **whole-set replacement** semantics (REPLACE, not union), so hardcoding
//     one in a sample lets users copy a config that overwrites the production
//     allowlist, and the sample goes stale as soon as policy upgrades. This command
//     therefore **does not output allowlist-style env**.
//
// The only env emitted is DAEDALUS_AUDIT_LOG_PATH: capability server audit goes
// through SDK audit.LogAudit, which only knows the system path and has no $HOME
// fallback, so when a client connects directly with an unprivileged account every
// tool call fails to write the hash chain (see the mcpAuditEnv comment and measured
// evidence). When the system chain is writable, no env is emitted.
//
// Discipline matches the host's other subcommands: only reads manifests and dirs,
// no spawn, no config changes; the caller redirects/merges the generated config
// (the host never edits client config). The only write is the probe file for
// "is the audit dir writable" (removed right after) and necessary mkdirs.
//
// Output is machine-facing: on success stdout is a config fragment (JSON or TOML);
// on failure stderr is a stable error code (unknown_client / unknown_flag /
// unexpected_arg / no_capability_plugin / unreadable_plugin_dir) with no natural-
// language sentence -- adding a new i18n key requires an SDK release + cross-repo
// pinned version bump, disproportionate to the benefit here;
// if natural-language messages are wanted later, add them with the SDK locale table.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Daedalusys/daedalus-sdk/audit"
	"github.com/Daedalusys/daedalus-sdk/plugin"
)

// Supported client config shapes. The three differ only in the "shell"; server entries are isomorphic.
const (
	mcpClientClaudeCode = "claude-code" // generic mcpServers JSON (same shape as Claude Code's .mcp.json)
	mcpClientOpencode   = "opencode"    // opencode.json's mcp.servers.{type:local,command:[...]}
	mcpClientCodex      = "codex"       // config.toml's [mcp_servers.<name>]
)

// mcpClientList is the legal client names listed in error messages (stable order).
var mcpClientList = []string{mcpClientClaudeCode, mcpClientCodex, mcpClientOpencode}

// mcpServerEntry is the final shape of one MCP server when generating config.
type mcpServerEntry struct {
	Name string   // server name in the client: '.' in the plugin id becomes '-' (daedalus.fs -> daedalus-fs)
	Cmd  string   // absolute executable path
	Args []string // launch args (manifest entrypoint; usually empty for native plugins)
}

// cmdMcpConfig parses --client and outputs config. Unknown flag/client -> exitUsage;
// unreadable plugin dir / no capability plugin -> exitRuntime.
func cmdMcpConfig(stdout, stderr io.Writer, args []string, root string) int {
	client, err := parseMcpConfigArgs(args)
	if err != nil {
		fmt.Fprintf(stderr, "daedalus-host: mcp-config: %v\n", err)
		return exitUsage
	}
	entries, skipped, err := collectMcpServers(root)
	if err != nil {
		fmt.Fprintf(stderr, "daedalus-host: mcp-config: %v\n", err)
		return exitRuntime
	}
	if len(entries) == 0 {
		fmt.Fprintf(stderr, "daedalus-host: mcp-config: no_capability_plugin: %s\n", root)
		return exitRuntime
	}
	// degraded plugins stay out of the config (pointing at an unrunnable binary is worse than omitting it), but they are named on stderr.
	for _, id := range skipped {
		fmt.Fprintf(stderr, "daedalus-host: mcp-config: skip_degraded: %s\n", id)
	}
	text, err := renderMcpConfig(client, entries, mcpAuditEnv(audit.DefaultLogPath()))
	if err != nil {
		fmt.Fprintf(stderr, "daedalus-host: mcp-config: %v\n", err)
		return exitRuntime
	}
	fmt.Fprint(stdout, text)
	return exitOK
}

// mcpAuditEnv decides whether to configure DAEDALUS_AUDIT_LOG_PATH for each server.
//
// Why it is required: capability server audit goes through SDK audit.LogAudit, which
// **only knows the system path** (/var/log/daedalus/audit.jsonl) and has no $HOME
// fallback -- that fallback exists only in the copilot plugin (copilot#189). When a
// client connects directly with its own unprivileged account, the system dir is not
// writable and every tool call logs an audit-write-failure permission denied line to
// stderr, with **nothing landing in the chain** (measured in-container on 2026-12-14:
// root run landed 1 entry, a regular user 0). Semantics align with copilot's
// resolveAuditPath: system chain not writable -> fall back to the current user's
// ~/.local/share/daedalus/audit.jsonl.
//
// When the caller already explicitly set DAEDALUS_AUDIT_LOG_PATH, inherit it as-is
// without overriding its intent. An empty map means "use the system chain", so no
// env appears in the config.
func mcpAuditEnv(systemPath string) map[string]string {
	if os.Getenv(audit.EnvLogPath) != "" {
		return nil
	}
	if dirWritable(filepath.Dir(systemPath)) {
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	return map[string]string{authEnvLogPath: filepath.Join(home, ".local", "share", "daedalus", "audit.jsonl")}
}

// authEnvLogPath is the SDK audit path override variable name (same-value constant
// as audit.EnvLogPath, listed separately for test injection; drift is pinned by unit tests).
const authEnvLogPath = "DAEDALUS_AUDIT_LOG_PATH"

// dirWritable checks directory writability by "write a probe file and delete it"
// (same technique as copilot's directoryWritable; probe name includes pid + nanosecond
// timestamp to avoid concurrent collisions). If the dir is missing, create it using
// the same technique as SDK LogAudit -- the audit dir is created by the **writer**
// (root on first audit write), so the criterion must match actual writes, otherwise
// "root can write" would be misjudged as "not writable" and wrongly fall back to $HOME.
func dirWritable(dir string) bool {
	if dir == "" {
		return false
	}
	_ = os.MkdirAll(dir, 0o755)
	probe := filepath.Join(dir, fmt.Sprintf(".daedalus-host-probe-%d-%d", os.Getpid(), time.Now().UnixNano()))
	if err := os.WriteFile(probe, nil, 0o644); err != nil {
		return false
	}
	_ = os.Remove(probe)
	return true
}

// parseMcpConfigArgs parses --client <name> (default claude-code). Unknown flag,
// unknown client, and extra positional args are all rejected: input ambiguity in a
// config generator turns directly into wrong client config, costlier than an error.
func parseMcpConfigArgs(args []string) (string, error) {
	client := mcpClientClaudeCode
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--client", "-client":
			if i+1 >= len(args) {
				return "", fmt.Errorf("unknown_flag: %s (needs a value)", args[i])
			}
			client = args[i+1]
			i++
		default:
			if strings.HasPrefix(args[i], "-") {
				return "", fmt.Errorf("unknown_flag: %s", args[i])
			}
			return "", fmt.Errorf("unexpected_arg: %s", args[i])
		}
	}
	for _, c := range mcpClientList {
		if c == client {
			return client, nil
		}
	}
	return "", fmt.Errorf("unknown_client: %s (want %s)", client, strings.Join(mcpClientList, "|"))
}

// collectMcpServers scans the plugin directory and picks usable capability plugins
// (MCP servers). copilot is not an MCP server (it is a CLI), and the controller type
// is not a stdio capability server; both are excluded. Paths come from buildStartTokens
// (same construction as run-plugin / render-unit), guaranteeing generated commands are
// byte-identical to the host's printed launch command.
func collectMcpServers(root string) ([]mcpServerEntry, []string, error) {
	states, err := scanPlugins(root)
	if err != nil {
		return nil, nil, fmt.Errorf("unreadable_plugin_dir: %s", root)
	}
	var entries []mcpServerEntry
	var skipped []string
	for _, st := range states {
		if st.manifest == nil || st.status != statusOK {
			skipped = append(skipped, st.id)
			continue
		}
		if st.manifest.Type != plugin.TypeCapability {
			continue
		}
		tokens := buildStartTokens(st.dir, st.manifest)
		if len(tokens) == 0 {
			skipped = append(skipped, st.id)
			continue
		}
		cmd, err := filepath.Abs(tokens[0])
		if err != nil {
			return nil, nil, fmt.Errorf("path_unresolvable: %s", st.id)
		}
		entries = append(entries, mcpServerEntry{
			Name: strings.ReplaceAll(st.id, ".", "-"),
			Cmd:  cmd,
			Args: append([]string{}, tokens[1:]...),
		})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	return entries, skipped, nil
}

// renderMcpConfig renders config per client shape. JSON uses maps (key order
// deterministic thanks to encoding/json sorting); TOML hand-writes a minimal subset
// (command/args) without adding a TOML dependency. When auditEnv is non-empty, every
// server carries this set of env vars (see mcpAuditEnv).
func renderMcpConfig(client string, entries []mcpServerEntry, auditEnv map[string]string) (string, error) {
	switch client {
	case mcpClientClaudeCode:
		servers := map[string]any{}
		for _, e := range entries {
			srv := map[string]any{
				"command": e.Cmd,
				"args":    nonNilArgs(e.Args),
			}
			if len(auditEnv) > 0 {
				srv["env"] = auditEnv
			}
			servers[e.Name] = srv
		}
		return marshalJSON(map[string]any{"mcpServers": servers})
	case mcpClientOpencode:
		servers := map[string]any{}
		for _, e := range entries {
			cmd := append([]string{e.Cmd}, e.Args...)
			srv := map[string]any{
				"type":    "local",
				"command": cmd,
			}
			if len(auditEnv) > 0 {
				srv["environment"] = auditEnv
			}
			servers[e.Name] = srv
		}
		return marshalJSON(map[string]any{
			"$schema": "https://opencode.ai/config.json",
			"mcp":     map[string]any{"servers": servers},
		})
	case mcpClientCodex:
		var sb strings.Builder
		for _, e := range entries {
			fmt.Fprintf(&sb, "[mcp_servers.%s]\n", e.Name)
			fmt.Fprintf(&sb, "command = %s\n", strconv.Quote(e.Cmd))
			if len(e.Args) > 0 {
				quoted := make([]string, 0, len(e.Args))
				for _, a := range e.Args {
					quoted = append(quoted, strconv.Quote(a))
				}
				fmt.Fprintf(&sb, "args = [%s]\n", strings.Join(quoted, ", "))
			}
			if len(auditEnv) > 0 {
				fmt.Fprintf(&sb, "env = { %s }\n", tomlInlineTable(auditEnv))
			}
			sb.WriteString("\n")
		}
		return sb.String(), nil
	default:
		return "", fmt.Errorf("unknown_client: %s", client)
	}
}

// tomlInlineTable renders a TOML inline table (keys lexicographic for stable output).
func tomlInlineTable(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s = %s", k, strconv.Quote(m[k])))
	}
	return strings.Join(parts, ", ")
}

// marshalJSON renders stable indented JSON (map key order deterministic thanks to encoding/json sorting).
func marshalJSON(v any) (string, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "", fmt.Errorf("json_encode_failed")
	}
	return string(data) + "\n", nil
}

// nonNilArgs renders an empty arg list as [] rather than null (client schemas accept
// both, but [] is closer to the docs of each client).
func nonNilArgs(args []string) []string {
	if args == nil {
		return []string{}
	}
	return args
}
