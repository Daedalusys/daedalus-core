// start.go: verify / run-plugin / render-unit subcommands and launch command construction.
//
// Security boundary: the host is not the parent of any MCP server.
// run-plugin and render-unit only **print** command text and never spawn/exec;
// the real parent is systemd, which executes the server directly via the ExecStart
// rendered from the manifest, keeping each service's DynamicUser/Landlock/seccomp
// drop-in sandbox semantics.
package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/Daedalusys/daedalus-sdk/i18n"
	"github.com/Daedalusys/daedalus-sdk/plugin"
)

// cmdVerify reuses the plugin package's installed-directory verification core
// (same rules as zip verification: checksums bi-directional set equality + per-entry
// sha256 + canonical manifest self-digest + executable bit). Pass exits 0; failure
// exits 1 with the reason on stderr.
func cmdVerify(stdout, stderr io.Writer, st pluginState) int {
	if st.status == statusOK {
		fmt.Fprintf(stdout, "%s\n", i18n.T("host.verify.pass", st.id))
		return exitOK
	}
	fmt.Fprintf(stderr, "daedalus-host: verify: %s %s\n", st.id, i18n.T("host.verify.fail", st.reason))
	return exitRuntime
}

// cmdRunPlugin only prints the sample launch command (extra args appended), never
// spawns. A broken plugin only outputs its manifest without runnability promises,
// so degraded plugins are refused (exit 1).
func cmdRunPlugin(stdout, stderr io.Writer, st pluginState, extra []string) int {
	if st.manifest == nil || st.status != statusOK {
		reason := st.reason
		if reason == "" {
			reason = i18n.T("host.error.manifest_unavailable")
		}
		fmt.Fprintf(stderr, "daedalus-host: run-plugin: %s %s: %s\n", st.id, i18n.T("host.verify.degraded_run_plugin"), reason)
		return exitRuntime
	}
	tokens := buildStartTokens(st.dir, st.manifest)
	tokens = append(tokens, extra...)
	// stdout contains only plain command-line text (consumed by wrappers etc.);
	// the non-parent semantics live in the stderr note and help, not in command output.
	fmt.Fprintln(stdout, shellJoin(tokens))
	fmt.Fprint(stderr, i18n.T("host.run_plugin.note"))
	return exitOK
}

// cmdRenderUnit outputs a systemd unit fragment ([Service] + ExecStart=) for
// build-time 76-daedalus-plugin-gen.sh to splice into daedalus-<cap>.service.
// Same precondition as run-plugin: a degraded plugin produces no writable ExecStart.
func cmdRenderUnit(stdout, stderr io.Writer, st pluginState) int {
	if st.manifest == nil || st.status != statusOK {
		reason := st.reason
		if reason == "" {
			reason = i18n.T("host.error.manifest_unavailable")
		}
		fmt.Fprintf(stderr, "daedalus-host: render-unit: %s %s: %s\n", st.id, i18n.T("host.verify.degraded_render_unit"), reason)
		return exitRuntime
	}
	tokens := buildStartTokens(st.dir, st.manifest)
	// The two comment lines go through i18n.T (76 only consumes ExecStart= lines, so
	// comment language changes have no effect); [Service] and ExecStart= lines are
	// protocol text consumed by systemd and are never translated.
	fmt.Fprint(stdout, i18n.T("host.render_unit.note1"))
	fmt.Fprint(stdout, i18n.T("host.render_unit.note2"))
	fmt.Fprintf(stdout, "[Service]\n")
	fmt.Fprintf(stdout, "ExecStart=%s\n", systemdJoin(tokens))
	return exitOK
}

// buildStartTokens constructs argv from the manifest's runtime/executable/entrypoint:
//   - native: [<plugin dir>/<executable>, entrypoint...] (Go static binary executed directly);
//   - deno  : [<deno>, "run", entrypoint..., <plugin dir>/<executable>]
//     (entrypoint carries --allow-* permission flags; executable is the script path, placed last).
//
// Demo builds (-tags demo, devMode==true) additionally rewrite image paths
// /opt/daedalus and /usr/local/bin inside entrypoint strings to the corresponding
// paths under devPrefix (native occasionally carries image paths too, so always run
// rewriteEntry regardless of runtime); prod builds have devMode==false as a
// compile-time constant, so the rewrite branch is entirely constant-folded away and
// behavior is byte-identical to historical releases. When devPrefix is empty the
// rewrite is an identity, so existing prod assertions (denoBinary + " run
// --allow-read=/opt/daedalus,/home …") hold under both tags.
func buildStartTokens(pluginDir string, m *plugin.Manifest) []string {
	// rewriteEntry applies dev path rewriting to one entrypoint string;
	// when !devMode it returns unchanged, and the whole branch is folded at compile time in prod.
	rewriteEntry := func(s string) string {
		if !devMode {
			return s
		}
		s = strings.ReplaceAll(s, "/opt/daedalus", devPrefix+"/opt/daedalus")
		return strings.ReplaceAll(s, "/usr/local/bin", devPrefix+"/usr/local/bin")
	}
	entry := make([]string, len(m.Entrypoint))
	for i, e := range m.Entrypoint {
		entry[i] = rewriteEntry(e)
	}
	absExec := pluginDir + "/" + m.Executable // executable has already been validated by the manifest as a safe relative path
	switch m.Runtime {
	case plugin.RuntimeDeno:
		return append(append([]string{denoBinary, "run"}, entry...), absExec)
	case plugin.RuntimeNative:
		return append([]string{absExec}, entry...)
	default:
		// Manifest.Validate already excludes this branch; defensive return avoids rendering a partial command.
		return []string{absExec}
	}
}

// shellQuote wraps tokens containing whitespace or shell metacharacters in POSIX single quotes.
func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if strings.IndexFunc(s, func(r rune) bool {
		return !isSafeShellRune(r)
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// isSafeShellRune is the stable character set that needs no quoting in shell (shared with the systemd side).
func isSafeShellRune(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return true
	case strings.ContainsRune(`@%+=:,./-_`, r):
		return true
	}
	return false
}

func shellJoin(tokens []string) string {
	parts := make([]string, len(tokens))
	for i, t := range tokens {
		parts[i] = shellQuote(t)
	}
	return strings.Join(parts, " ")
}

// systemdQuote wraps unstable tokens in C-style double quotes per systemd ExecStart
// lexing. systemd does no shell expansion, so only '"' and '\' need escaping inside double quotes.
func systemdQuote(s string) string {
	if s == "" {
		return `""`
	}
	if strings.IndexFunc(s, func(r rune) bool { return !isSafeShellRune(r) }) < 0 {
		return s
	}
	escaped := strings.ReplaceAll(s, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	return `"` + escaped + `"`
}

func systemdJoin(tokens []string) string {
	parts := make([]string, len(tokens))
	for i, t := range tokens {
		parts[i] = systemdQuote(t)
	}
	return strings.Join(parts, " ")
}
