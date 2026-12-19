// discover.go: plugin directory scanning and the list/inspect subcommands.
//
// Directory contract (built at image build): <pluginDir>/<id>/daedalus.plugin.json,
// one-level scan, id = directory name. Scanning is idempotent and one corrupt plugin
// never takes down the whole: any directory with a missing manifest / parse failure /
// id-directory mismatch / sha256 failure is marked degraded with a reason, while
// remaining entries are still output.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/Daedalusys/daedalus-sdk/i18n"
	"github.com/Daedalusys/daedalus-sdk/plugin"
)

// Plugin status enum (the STATUS column of list).
const (
	statusOK       = "ok"
	statusDegraded = "degraded"
)

// pluginState is the discovery result for one installed plugin directory.
type pluginState struct {
	id       string           // directory name (= expected plugin id)
	dir      string           // absolute plugin directory path
	manifest *plugin.Manifest // nil means manifest missing or unparseable
	status   string           // statusOK / statusDegraded
	reason   string           // specific degraded reason (empty when ok)
}

// scanPlugins scans one level of subdirectories under root and evaluates each.
// It returns an error only when root itself is unreadable (missing/not a dir);
// a single corrupt plugin is not an error, just marked degraded.
func scanPlugins(root string) ([]pluginState, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("%s", i18n.T("host.error.list_failed", err))
	}
	var out []pluginState
	for _, e := range entries {
		if !e.IsDir() {
			continue // stray file is not a plugin; ignore.
		}
		out = append(out, loadPlugin(root, e.Name()))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	return out, nil
}

// loadPlugin evaluates one plugin directory: dir name grammar -> manifest
// present/parseable/fields valid -> manifest id matches dir name -> sha256 integrity
// (reuses plugin.VerifyDir without relaxation).
func loadPlugin(root, dirName string) pluginState {
	st := pluginState{id: dirName, dir: filepath.Join(root, dirName), status: statusDegraded}
	if !plugin.ValidID(dirName) {
		st.reason = fmt.Sprintf("目录名 %q 不匹配插件 id 文法", dirName)
		return st
	}
	m, err := plugin.LoadManifestFile(filepath.Join(st.dir, plugin.ManifestFileName))
	if err != nil {
		st.reason = err.Error()
		return st
	}
	if err := m.Validate(); err != nil {
		st.reason = fmt.Sprintf("manifest 校验失败: %v", err)
		return st
	}
	if m.ID != dirName {
		st.reason = fmt.Sprintf("manifest id %q 与目录名 %q 不一致", m.ID, dirName)
		return st
	}
	st.manifest = m // field display does not depend on digest verification: show manifest columns even when degraded.
	if _, err := plugin.VerifyDir(st.dir); err != nil {
		st.reason = err.Error()
		return st
	}
	st.status = statusOK
	st.reason = ""
	return st
}

// cmdList prints id/name/version/type/runtime + status column for all plugins.
// Header + one row per plugin; full degraded reasons are listed separately after
// the table (long inline text breaks tabwriter alignment, so they are not mixed in).
func cmdList(stdout, stderr io.Writer, root string) int {
	states, err := scanPlugins(root)
	if err != nil {
		fmt.Fprintf(stderr, "daedalus-host: list: %v\n", err)
		return exitRuntime
	}
	var reasons []string
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	// 7 header columns come from i18n.T (en_US English / zh_CN Chinese).
	fmt.Fprintln(tw, strings.Join([]string{
		i18n.T("host.table.id"), i18n.T("host.table.name"), i18n.T("host.table.version"),
		i18n.T("host.table.type"), i18n.T("host.table.runtime"), i18n.T("host.table.i18n"),
		i18n.T("host.table.status"),
	}, "\t"))
	for _, st := range states {
		name, ver, typ, rt, i18nCol := "-", "-", "-", "-", "-"
		if st.manifest != nil {
			name, ver, typ, rt = st.manifest.Name, st.manifest.Version, st.manifest.Type, st.manifest.Runtime.String()
			i18nCol = i18nColumn(st)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", st.id, name, ver, typ, rt, i18nCol, st.status)
		if st.status == statusDegraded {
			reasons = append(reasons, fmt.Sprintf("  %s: %s", st.id, st.reason))
		}
	}
	if err := tw.Flush(); err != nil {
		fmt.Fprintf(stderr, "daedalus-host: %s\n", i18n.T("host.error.write_failed", err))
		return exitRuntime
	}
	if len(reasons) > 0 {
		fmt.Fprintf(stdout, "%s%s\n", i18n.T("host.list.degraded_details"), strings.Join(reasons, "\n"))
	}
	return exitOK
}

// i18nColumn computes the I18N column of the list table: missing manifest or no
// declared i18n field returns "-", otherwise a comma-separated list of supported
// locales (e.g. "en_US, zh_CN").
func i18nColumn(st pluginState) string {
	if st.manifest == nil || len(st.manifest.I18N) == 0 {
		return "-"
	}
	return strings.Join(st.manifest.I18N, ", ")
}

// cmdInspect prints one plugin's manifest details (checksums digest, tools,
// permissions) and integrity conclusion. Unreadable manifest or integrity failure
// exits 1 -- inspect exit 0 must mean "this plugin currently passes verification",
// with no misleading success.
func cmdInspect(stdout, stderr io.Writer, st pluginState) int {
	if st.manifest == nil {
		fmt.Fprintf(stderr, "daedalus-host: inspect: %s: %s\n", st.id, inspectNoManifestReason(st))
		return exitRuntime
	}
	m := st.manifest
	// Section header labels go through i18n.T; labels include a colon and alignment spaces, and en_US keeps the original fixed widths.
	fmt.Fprintf(stdout, "%s          %s\n", i18n.T("host.inspect.id"), m.ID)
	fmt.Fprintf(stdout, "%s        %s\n", i18n.T("host.inspect.name"), m.Name)
	fmt.Fprintf(stdout, "%s     %s\n", i18n.T("host.inspect.version"), m.Version)
	fmt.Fprintf(stdout, "%s        %s\n", i18n.T("host.inspect.type"), m.Type)
	fmt.Fprintf(stdout, "%s     %s\n", i18n.T("host.inspect.runtime"), m.Runtime)
	fmt.Fprintf(stdout, "%s  %s\n", i18n.T("host.inspect.executable"), m.Executable)
	fmt.Fprintf(stdout, "%s         %s\n", i18n.T("host.inspect.dir"), st.dir)
	fmt.Fprintf(stdout, "%s  %s\n", i18n.T("host.inspect.entrypoint"), joinOrNone(m.Entrypoint))
	fmt.Fprintf(stdout, "%s       %s\n", i18n.T("host.inspect.tools"), joinOrNone(m.Tools))
	fmt.Fprint(stdout, renderPermissions(m.Permissions))
	fmt.Fprintf(stdout, "%s   %d 条\n", i18n.T("host.inspect.checksums"), len(m.Checksums))
	for _, name := range sortedKeys(m.Checksums) {
		fmt.Fprintf(stdout, "  %s  %s\n", name, m.Checksums[name])
	}
	// i18n section: when the manifest declares multilingual support, list supported locales; omit the whole section when empty.
	if len(m.I18N) > 0 {
		fmt.Fprintf(stdout, "i18n:\n")
		fmt.Fprintf(stdout, "  %s  %s\n", i18n.T("host.inspect.i18n_supported"), strings.Join(m.I18N, ", "))
	}
	if st.status != statusOK {
		fmt.Fprintf(stderr, "daedalus-host: inspect: %s %s: %s\n", st.id, i18n.T("host.inspect.integrity_degraded"), st.reason)
		return exitRuntime
	}
	fmt.Fprint(stdout, i18n.T("host.inspect.integrity"))
	return exitOK
}

// inspectNoManifestReason gives a readable reason why the manifest could not be obtained.
func inspectNoManifestReason(st pluginState) string {
	if st.reason != "" {
		return st.reason
	}
	return i18n.T("host.error.manifest_unavailable")
}

// renderPermissions renders declarative permissions as a readable block (nil = undeclared).
func renderPermissions(p *plugin.Permissions) string {
	if p == nil {
		return "permissions: (未声明)\n"
	}
	var sb strings.Builder
	sb.WriteString("permissions:\n")
	fmt.Fprintf(&sb, "  read:  %s\n", joinOrNone(p.Read))
	fmt.Fprintf(&sb, "  write: %s\n", joinOrNone(p.Write))
	fmt.Fprintf(&sb, "  run:   %s\n", joinOrNone(p.Run))
	return sb.String()
}

func joinOrNone(list []string) string {
	if len(list) == 0 {
		return "(无)"
	}
	return strings.Join(list, " ")
}

// sortedKeys returns an ascending slice of map keys (consistent with Python sort_keys display habit).
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// marshalArgs serializes the audit args payload to JSON text (key order deterministic thanks to Go map sorting).
func marshalArgs(fields map[string]string) json.RawMessage {
	data, err := json.Marshal(fields)
	if err != nil { // map[string]string cannot fail; fall back to an empty object.
		return json.RawMessage("{}")
	}
	return data
}
