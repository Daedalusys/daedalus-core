// End-to-end tests for the daedalus-host CLI: call run() directly and assert exit
// codes and output. Fixtures go through the real install chain (source dir ->
// plugin.Pack -> plugin.ExtractZip to disk), isomorphic to how the image build
// installs .daedalus bundles into /opt/daedalus/plugins/<id>/.
package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/Daedalusys/daedalus-sdk/audit"
	"github.com/Daedalusys/daedalus-sdk/i18n"
	"github.com/Daedalusys/daedalus-sdk/plugin"
)

// TestMain locks the locale to en_US before all tests: prevents a developer's local
// zh environment from leaking into assertions (consistent with the existing precedent
// in tests/deno/main.test.ts). i18n.Init is idempotent and the package state is fixed
// once, so running first here applies to the whole test process. Individual
// locale-switch tests use t.Setenv + reset package state to take over.
func TestMain(m *testing.M) {
	os.Setenv("LC_ALL", "en_US.UTF-8")
	i18n.ResetForTest()
	i18n.Init()
	os.Exit(m.Run())
}

// switchLocaleForTest switches i18n to the given locale and registers restoration:
// reset package state first (t.Setenv restores env after the test, then state is
// restored), for locale-sensitive tests such as bilingual table header switching.
func switchLocaleForTest(t *testing.T, lcAll string) {
	t.Helper()
	t.Setenv("LC_ALL", lcAll)
	i18n.ResetForTest()
	t.Cleanup(func() {
		i18n.ResetForTest()
		i18n.Init() // back to the en_US baseline locked by TestMain
	})
	i18n.Init()
}

// writePluginSource builds a minimal native plugin source dir (manifest without
// checksums, injected by Pack) and returns the source dir path.
func writePluginSource(t *testing.T, m *plugin.Manifest) string {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "bin", "main"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, plugin.ManifestFileName), data, 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

// nativeManifest is the standard test manifest (with permissions/tools, covering inspect display).
func nativeManifest() *plugin.Manifest {
	return &plugin.Manifest{
		ID:          "daedalus.smoke",
		Name:        "Smoke Plugin",
		Version:     "0.1.0",
		Type:        plugin.TypeCapability,
		Runtime:     plugin.RuntimeNative,
		Executable:  "bin/main",
		Entrypoint:  []string{"--stdio"},
		APIVersion:  "0.1.0",
		License:     "MIT",
		Maintainer:  "team@daedalusys.io",
		Permissions: &plugin.Permissions{Read: []string{"/home"}, Write: []string{"/tmp"}, Run: []string{"/usr/bin/git"}},
		Tools:       []string{"smoke_ping", "smoke_echo"},
	}
}

// i18nManifest is a manifest variant with i18n declared (covers the list I18N column
// and inspect i18n section display).
func i18nManifest() *plugin.Manifest {
	m := *nativeManifest()
	m.ID = "daedalus.i18n"
	m.Name = "I18N Fixture"
	m.I18N = []string{"en_US", "zh_CN"}
	return &m
}

// installPlugin packs the source dir and extracts it into <pluginsRoot>/<id>/ (simulating image install).
func installPlugin(t *testing.T, pluginsRoot string, m *plugin.Manifest) string {
	t.Helper()
	src := writePluginSource(t, m)
	zipPath := filepath.Join(t.TempDir(), "plugin.daedalus")
	if _, err := plugin.Pack(src, zipPath); err != nil {
		t.Fatalf("Pack 失败: %v", err)
	}
	dest := filepath.Join(pluginsRoot, m.ID)
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := plugin.ExtractZip(zipPath, dest); err != nil {
		t.Fatalf("ExtractZip 失败: %v", err)
	}
	return dest
}

// runCapture runs the CLI and returns (exit code, stdout, stderr).
func runCapture(t *testing.T, argv ...string) (int, string, string) {
	t.Helper()
	var out, errBuf bytes.Buffer
	code := run(argv, &out, &errBuf)
	return code, out.String(), errBuf.String()
}

// ---------------------------------------------------------------- list ----

func TestList_MixedHealthyAndDegraded(t *testing.T) {
	// Given: one healthy plugin + a dir missing manifest + a tampered plugin + a dir with invalid name.
	root := t.TempDir()
	good := installPlugin(t, root, nativeManifest())

	tampered := *nativeManifest()
	tampered.ID = "daedalus.tampered"
	tamperedDir := installPlugin(t, root, &tampered)
	if err := os.Chmod(filepath.Join(tamperedDir, "bin", "main"), 0o644); err != nil {
		t.Fatal(err)
	} // remove executable bit -> verification fails

	if err := os.MkdirAll(filepath.Join(root, "daedalus.ghost"), 0o755); err != nil {
		t.Fatal(err)
	} // no manifest
	if err := os.MkdirAll(filepath.Join(root, "Bad Name"), 0o755); err != nil {
		t.Fatal(err)
	} // directory name violates grammar

	code, out, errOut := runCapture(t, "list", "-dir", root)

	// Then: overall success, corrupt entries marked degraded with reasons, healthy entries complete.
	if code != exitOK {
		t.Fatalf("list 退出码 = %d, want 0; stderr:\n%s", code, errOut)
	}
	// Table headers expected via i18n.T (same source as production); 7 columns including I18N.
	for _, want := range []string{
		i18n.T("host.table.id"), i18n.T("host.table.status"), i18n.T("host.table.i18n"),
		"daedalus.smoke", "Smoke Plugin", "0.1.0", "capability", "native",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("list 输出缺少 %q:\n%s", want, out)
		}
	}
	// Plugin without i18n declaration shows "-" in I18N column (whitespace-normalized match, immune to tabwriter padding).
	if !normalizeRow(out, "daedalus.smoke", "Smoke Plugin\t0.1.0\tcapability\tnative\t-\tok") {
		t.Errorf("smoke 行 I18N 列应为 -:\n%s", out)
	}
	if !strings.Contains(out, "daedalus.ghost") || !strings.Contains(out, "degraded") {
		t.Errorf("缺 manifest 目录应标 degraded:\n%s", out)
	}
	if !strings.Contains(out, "daedalus.tampered") {
		t.Errorf("篡改插件应出现在列表中:\n%s", out)
	}
	if !strings.Contains(out, "缺少可执行位") {
		t.Errorf("degraded 原因应含可执行位丢失:\n%s", out)
	}
	if !strings.Contains(out, "Bad Name") || !strings.Contains(out, "文法") {
		t.Errorf("非法目录名应 degraded 并给出文法原因:\n%s", out)
	}
	// Healthy row status must be ok (and the good path is indeed installed).
	if good == "" || !normalizeRow(out, "daedalus.smoke", "ok") {
		t.Error("健康插件状态列缺失")
	}
}

// normalizeRow asserts that stdout has a line starting with first and ending with the
// rest field sequence: any whitespace between fields (immune to tabwriter padding),
// other columns (such as I18N) do not participate in the match. \t in rest marks a
// field boundary; first anchors the line start (plugin id).
func normalizeRow(out, first, rest string) bool {
	parts := strings.Split(rest, "\t")
	quoted := make([]string, len(parts))
	for i, p := range parts {
		quoted[i] = regexp.QuoteMeta(p)
	}
	pattern := `(?m)^` + regexp.QuoteMeta(first) + `\s+.*` + strings.Join(quoted, `\s+`) + `\s*$`
	re, err := regexp.Compile(pattern)
	if err != nil {
		return false
	}
	return re.MatchString(out)
}

// TestList_I18NColumn lists locale list; plugins without declaration show "-".
func TestList_I18NColumn(t *testing.T) {
	// Given: one plugin with i18n declaration + one without.
	root := t.TempDir()
	installPlugin(t, root, i18nManifest())
	installPlugin(t, root, nativeManifest())

	code, out, errOut := runCapture(t, "list", "-dir", root)
	if code != exitOK {
		t.Fatalf("list 退出码 = %d, want 0; stderr: %s", code, errOut)
	}

	// Then: declared row shows comma list, undeclared row shows "-"; header column exists.
	if !strings.Contains(out, i18n.T("host.table.i18n")) {
		t.Errorf("表头缺少 I18N 列:\n%s", out)
	}
	if !normalizeRow(out, "daedalus.i18n", "I18N Fixture\t0.1.0\tcapability\tnative\ten_US, zh_CN\tok") {
		t.Errorf("i18n 插件行应显示 locale 列表:\n%s", out)
	}
	if !normalizeRow(out, "daedalus.smoke", "Smoke Plugin\t0.1.0\tcapability\tnative\t-\tok") {
		t.Errorf("无声明插件 I18N 列应为 -:\n%s", out)
	}
}

// TestList_LocaleSwitchHeader verifies headers follow the LC_ALL switch between Chinese and English.
func TestList_LocaleSwitchHeader(t *testing.T) {
	root := t.TempDir()
	installPlugin(t, root, nativeManifest())

	// zh_CN: headers use localized Chinese names (id/name/version/type/runtime/i18n/status).
	switchLocaleForTest(t, "zh_CN.UTF-8")
	code, out, errOut := runCapture(t, "list", "-dir", root)
	if code != exitOK {
		t.Fatalf("zh list 退出码 = %d; stderr: %s", code, errOut)
	}
	for _, want := range []string{"标识", "名称", "版本", "类型", "运行时", "多语言", "状态"} {
		if !strings.Contains(out, want) {
			t.Errorf("zh 表头缺少 %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "\nID\t") {
		t.Errorf("zh 表头不应再含英文列名:\n%s", out)
	}

	// en_US: headers use English column names.
	switchLocaleForTest(t, "en_US.UTF-8")
	code, out, _ = runCapture(t, "list", "-dir", root)
	if code != exitOK {
		t.Fatalf("en list 退出码 = %d", code)
	}
	for _, want := range []string{"ID", "NAME", "VERSION", "TYPE", "RUNTIME", "I18N", "STATUS"} {
		if !strings.Contains(out, want) {
			t.Errorf("en 表头缺少 %q:\n%s", want, out)
		}
	}
}

func TestList_DirMissingAndEnvOverride(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope")
	code, _, errOut := runCapture(t, "list", "-dir", missing)
	if code != exitRuntime || !strings.Contains(errOut, "不可读") {
		t.Fatalf("目录不存在应 exit 1 + 原因,得 %d / %q", code, errOut)
	}

	root := t.TempDir()
	installPlugin(t, root, nativeManifest())
	t.Setenv(EnvPluginDir, root)
	code2, out2, errOut2 := runCapture(t, "list")
	if code2 != exitOK || !strings.Contains(out2, "daedalus.smoke") {
		t.Fatalf("env 覆盖未生效: %d / %s / %s", code2, out2, errOut2)
	}

	// Then: -dir flag takes precedence over env (env points to valid dir, flag points to missing dir -> failure).
	code3, out3, _ := runCapture(t, "list", "-dir", missing)
	if code3 == exitOK || strings.Contains(out3, "daedalus.smoke") {
		t.Errorf("-dir 应压过环境变量: %d / %s", code3, out3)
	}
}

// ------------------------------------------------------------ inspect ----

func TestInspect_Details(t *testing.T) {
	root := t.TempDir()
	installPlugin(t, root, nativeManifest())

	code, out, errOut := runCapture(t, "inspect", "daedalus.smoke", "-dir", root)
	if code != exitOK {
		t.Fatalf("inspect 退出码 = %d, want 0; stderr: %s", code, errOut)
	}
	for _, want := range []string{
		i18n.T("host.inspect.id") + "          daedalus.smoke",
		i18n.T("host.inspect.name") + "        Smoke Plugin",
		i18n.T("host.inspect.version") + "     0.1.0",
		i18n.T("host.inspect.type") + "        capability",
		i18n.T("host.inspect.runtime") + "     native",
		i18n.T("host.inspect.executable") + "  bin/main",
		"smoke_ping", "read:", "/usr/bin/git", // tools + permissions
		i18n.T("host.inspect.checksums") + "   2 条", "sha256:",
		i18n.T("host.inspect.integrity"),
	} {
		if !strings.Contains(out, want) {
			t.Errorf("inspect 输出缺少 %q:\n%s", want, out)
		}
	}
}

// TestInspect_I18NSection: output i18n section when manifest declares i18n, omit the whole section when not.
func TestInspect_I18NSection(t *testing.T) {
	root := t.TempDir()
	installPlugin(t, root, i18nManifest())
	installPlugin(t, root, nativeManifest())

	// Declared: list supported locales.
	code, out, errOut := runCapture(t, "inspect", "daedalus.i18n", "-dir", root)
	if code != exitOK {
		t.Fatalf("inspect i18n 插件退出码 = %d; stderr: %s", code, errOut)
	}
	if !strings.Contains(out, "i18n:\n  supported:  en_US, zh_CN\n") {
		t.Errorf("应含 i18n 段与 supported 列表:\n%s", out)
	}

	// Undeclared: omit the whole section.
	code, out, errOut = runCapture(t, "inspect", "daedalus.smoke", "-dir", root)
	if code != exitOK {
		t.Fatalf("inspect smoke 退出码 = %d; stderr: %s", code, errOut)
	}
	if strings.Contains(out, "i18n:\n") {
		t.Errorf("无声明插件不应输出 i18n 段:\n%s", out)
	}
}

func TestInspect_DegradedExitsNonZero(t *testing.T) {
	// Given: a dir with manifest missing.
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "daedalus.ghost"), 0o755); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := runCapture(t, "inspect", "daedalus.ghost", "-dir", root)
	if code != exitRuntime || !strings.Contains(errOut, "daedalus.plugin.json") {
		t.Fatalf("degraded 插件 inspect 必须非零退出 + 原因,得 %d / %q", code, errOut)
	}
}

// -------------------------------------------------------------- verify ----

func TestVerify_Pass(t *testing.T) {
	root := t.TempDir()
	installPlugin(t, root, nativeManifest())

	code, out, errOut := runCapture(t, "verify", "daedalus.smoke", "-dir", root)
	if code != exitOK || !strings.Contains(out, i18n.T("host.verify.pass", "daedalus.smoke")) {
		t.Fatalf("verify 应通过: %d / %s / %s", code, out, errOut)
	}
}

func TestVerify_TamperedBinary(t *testing.T) {
	root := t.TempDir()
	dir := installPlugin(t, root, nativeManifest())
	payload, err := os.ReadFile(filepath.Join(dir, "bin", "main"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin", "main"), append(payload, []byte("#tamper\n")...), 0o755); err != nil {
		t.Fatal(err)
	}

	code, _, errOut := runCapture(t, "verify", "daedalus.smoke", "-dir", root)
	if code != exitRuntime {
		t.Fatalf("篡改后 verify 退出码 = %d, want 1", code)
	}
	if !strings.Contains(errOut, "checksum 不匹配") {
		t.Errorf("失败原因应含 checksum 不匹配: %q", errOut)
	}
}

func TestVerify_UnknownID(t *testing.T) {
	root := t.TempDir()
	code, _, errOut := runCapture(t, "verify", "daedalus.absent", "-dir", root)
	if code != exitRuntime || !strings.Contains(errOut, i18n.T("host.verify.fail", "")) {
		t.Fatalf("不存在的 id 应 exit 1 + 原因,得 %d / %q", code, errOut)
	}
}

// --------------------------------------------------------- run-plugin ----

func TestRunPlugin_NativePrintsOnly(t *testing.T) {
	root := t.TempDir()
	installPlugin(t, root, nativeManifest())

	code, out, errOut := runCapture(t, "run-plugin", "daedalus.smoke", "-dir", root, "--", "-v", "check disk")
	if code != exitOK {
		t.Fatalf("run-plugin 退出码 = %d, want 0; stderr: %s", code, errOut)
	}
	// stdout is a single plain command line: absolute executable path + entrypoint + extra args.
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 1 {
		t.Fatalf("stdout 应只有一行命令,得 %q", lines)
	}
	want := filepath.Join(root, "daedalus.smoke", "bin", "main") + " --stdio -v 'check disk'"
	if lines[0] != want {
		t.Errorf("启动命令 =\n%q\nwant\n%q", lines[0], want)
	}
	// Non-parent semantics must be stated on stderr.
	if !strings.Contains(errOut, i18n.T("host.run_plugin.note")) {
		t.Errorf("run-plugin 应声明宿主非父进程: %q", errOut)
	}
}

func TestRunPlugin_Deno(t *testing.T) {
	root := t.TempDir()
	m := &plugin.Manifest{
		ID:         "daedalus.copilot",
		Name:       "Copilot",
		Version:    "1.0.0",
		Type:       plugin.TypeCopilot,
		Runtime:    plugin.RuntimeDeno,
		Executable: "main.ts",
		Entrypoint: []string{"--allow-env", "--allow-read=/opt/daedalus,/home"},
		APIVersion: "0.1.0",
		License:    "MIT",
		Maintainer: "team@daedalusys.io",
	}
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "main.ts"), []byte("console.log(1)\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	data, _ := json.MarshalIndent(m, "", "  ")
	if err := os.WriteFile(filepath.Join(src, plugin.ManifestFileName), data, 0o644); err != nil {
		t.Fatal(err)
	}
	zipPath := filepath.Join(t.TempDir(), "copilot.daedalus")
	if _, err := plugin.Pack(src, zipPath); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(root, m.ID)
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := plugin.ExtractZip(zipPath, dest); err != nil {
		t.Fatal(err)
	}

	code, out, errOut := runCapture(t, "run-plugin", "daedalus.copilot", "-dir", root)
	if code != exitOK {
		t.Fatalf("deno run-plugin 退出码 = %d; stderr: %s", code, errOut)
	}
	want := denoBinary + " run --allow-env --allow-read=/opt/daedalus,/home " +
		filepath.Join(root, "daedalus.copilot", "main.ts")
	if strings.TrimSpace(out) != want {
		t.Errorf("deno 启动命令 =\n%q\nwant\n%q", strings.TrimSpace(out), want)
	}
}

func TestRunPlugin_RejectsDegraded(t *testing.T) {
	root := t.TempDir()
	dir := installPlugin(t, root, nativeManifest())
	if err := os.Chmod(filepath.Join(dir, "bin", "main"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := runCapture(t, "run-plugin", "daedalus.smoke", "-dir", root)
	if code != exitRuntime || strings.TrimSpace(out) != "" {
		t.Fatalf("degraded 插件不得产出启动命令: %d / %q", code, out)
	}
	if !strings.Contains(errOut, "degraded") {
		t.Errorf("拒绝原因应写明 degraded: %q", errOut)
	}
	// Rejection wording comes from i18n.T (same source as production).
	if !strings.Contains(errOut, i18n.T("host.verify.degraded_run_plugin")) {
		t.Errorf("拒绝原因应含 degraded 文案: %q", errOut)
	}
}

// -------------------------------------------------------- render-unit ----

func TestRenderUnit_ExecStartShape(t *testing.T) {
	root := t.TempDir()
	installPlugin(t, root, nativeManifest())

	code, out, errOut := runCapture(t, "render-unit", "daedalus.smoke", "-dir", root)
	if code != exitOK {
		t.Fatalf("render-unit 退出码 = %d; stderr: %s", code, errOut)
	}
	wantExec := "ExecStart=" + filepath.Join(root, "daedalus.smoke", "bin", "main") + " --stdio"
	if !strings.Contains(out, "[Service]") || !strings.Contains(out, wantExec) {
		t.Errorf("单元片段应含 [Service] 与正确 ExecStart 行:\n%s", out)
	}
	if !strings.Contains(out, "不是进程父") {
		t.Errorf("片段注释应声明宿主非父进程:\n%s", out)
	}
	// Comment lines and systemd protocol lines come from i18n.T (same source as production); ExecStart line stays pure protocol text.
	if !strings.Contains(out, i18n.T("host.render_unit.note2")) {
		t.Errorf("片段注释应含 render_unit.note2:\n%s", out)
	}
}

// ------------------------------------------------------------- Audit ----

// readAuditLines reads all audit log lines (requiring an exact count).
func readAuditLines(t *testing.T, path string, want int) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读审计日志失败: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != want {
		t.Fatalf("审计行数 = %d, want %d:\n%s", len(lines), want, data)
	}
	var out []map[string]any
	for _, l := range lines {
		var rec map[string]any
		if err := json.Unmarshal([]byte(l), &rec); err != nil {
			t.Fatalf("审计行非法 JSON: %v", err)
		}
		out = append(out, rec)
	}
	return out
}

func TestAudit_EverySubcommand(t *testing.T) {
	root := t.TempDir()
	installPlugin(t, root, nativeManifest())
	logPath := filepath.Join(t.TempDir(), "audit.jsonl")
	t.Setenv(audit.EnvLogPath, logPath)

	for _, argv := range [][]string{
		{"list", "-dir", root},
		{"inspect", "daedalus.smoke", "-dir", root},
		{"verify", "daedalus.smoke", "-dir", root},
		{"run-plugin", "daedalus.smoke", "-dir", root},
		{"render-unit", "daedalus.smoke", "-dir", root},
		{"verify", "daedalus.absent", "-dir", root}, // failure paths must also land in audit (outcome=error)
	} {
		runCapture(t, argv...)
	}

	recs := readAuditLines(t, logPath, 6)
	wantTools := []string{"host_list", "host_inspect", "host_verify", "host_run_plugin", "host_render_unit", "host_verify"}
	wantOutcomes := []string{"success", "success", "success", "success", "success", "error"}
	for i, rec := range recs {
		if rec["identity"] != hostIdentity {
			t.Errorf("记录 %d identity = %v, want daedalus-host", i, rec["identity"])
		}
		if rec["tool"] != wantTools[i] {
			t.Errorf("记录 %d tool = %v, want %s", i, rec["tool"], wantTools[i])
		}
		if rec["outcome"] != wantOutcomes[i] {
			t.Errorf("记录 %d outcome = %v, want %s", i, rec["outcome"], wantOutcomes[i])
		}
	}
	// The hash chain must be intact (host-appended entries also keep the chain).
	if n, err := audit.Verify(logPath); err != nil || n != 6 {
		t.Fatalf("审计链校验失败: %d %v", n, err)
	}
}

func TestAudit_MissingIDIsAudited(t *testing.T) {
	// Given: subcommand missing the <id> positional arg (empty-id branch).
	root := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "audit.jsonl")
	t.Setenv(audit.EnvLogPath, logPath)

	// When: run each of the four id-type subcommands once without an id.
	for _, cmd := range []string{"inspect", "verify", "run-plugin", "render-unit"} {
		code, _, _ := runCapture(t, cmd, "-dir", root)
		if code != exitUsage {
			t.Fatalf("%s 缺 id 退出码 = %d, want 2", cmd, code)
		}
	}

	// Then: an empty id is also a denied call and must write a denied audit entry
	// each time (before the fix this branch returned exit 2 silently with no record --
	// a denial with no trace is a missed evidence-boundary record).
	recs := readAuditLines(t, logPath, 4)
	wantTools := []string{"host_inspect", "host_verify", "host_run_plugin", "host_render_unit"}
	for i, rec := range recs {
		if rec["tool"] != wantTools[i] || rec["outcome"] != "denied" {
			t.Errorf("记录 %d = %v/%v, want %s/denied", i, rec["tool"], rec["outcome"], wantTools[i])
		}
	}
}

func TestAudit_BrokenLogPathIsSilent(t *testing.T) {
	// Given: audit log path that cannot possibly succeed (parent component is an existing regular file).
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(audit.EnvLogPath, filepath.Join(blocker, "audit.jsonl"))

	root := t.TempDir()
	installPlugin(t, root, nativeManifest())
	code, out, errOut := runCapture(t, "list", "-dir", root)

	// Then: audit write failure is silent; subcommand output and exit code are unaffected.
	if code != exitOK || !strings.Contains(out, "daedalus.smoke") || strings.Contains(errOut, "audit") {
		t.Fatalf("审计失败不得影响 list: %d / %q / %q", code, out, errOut)
	}
}

// --------------------------------------------------------- Malformed input ----

func TestMalformed_InvalidIDsAndArgs(t *testing.T) {
	root := t.TempDir()
	installPlugin(t, root, nativeManifest())
	logPath := filepath.Join(t.TempDir(), "audit.jsonl")
	t.Setenv(audit.EnvLogPath, logPath)

	cases := []struct {
		name string
		argv []string
	}{
		{"路径穿越 id", []string{"verify", "../../etc/passwd", "-dir", root}},
		{"绝对路径 id", []string{"inspect", "/etc", "-dir", root}},
		{"空段 id", []string{"run-plugin", "a..b", "-dir", root}},
		{"大写 id", []string{"render-unit", "Daedalus", "-dir", root}},
		{"缺 id", []string{"verify", "-dir", root}},
		{"未知子命令", []string{"frobnicate"}},
		{"追加参数越权", []string{"inspect", "daedalus.smoke", "extra", "-dir", root}},
		{"--dir 缺值", []string{"list", "-dir"}},
	}
	for _, tc := range cases {
		code, _, errOut := runCapture(t, tc.argv...)
		if code != exitUsage {
			t.Errorf("%s: 退出码 = %d, want 2; stderr: %s", tc.name, code, errOut)
		}
	}

	// Then: normal audit behavior works as usual, and no directory path is built from
	// malformed ids to read disk (../etc etc. are blocked by grammar, producing no access
	// outside root).
	if _, err := os.Stat(filepath.Join(root, "etc")); !os.IsNotExist(err) {
		t.Fatal("宿主不应因 '../' 注入而在插件目录外解析路径")
	}
}

func TestHelp_ListsAllSubcommands(t *testing.T) {
	for _, flagName := range []string{"-h", "--help", "help"} {
		code, out, _ := runCapture(t, flagName)
		if code != exitOK {
			t.Fatalf("%s 退出码 = %d, want 0", flagName, code)
		}
		for _, want := range []string{"list", "inspect", "verify", "run-plugin", "render-unit", "不是任何 MCP 服务器的父进程", "systemd"} {
			if !strings.Contains(out, want) {
				t.Errorf("%s 帮助缺少 %q", flagName, want)
			}
		}
	}
	// No args -> usage error but still prints help.
	code, _, errOut := runCapture(t)
	if code != exitUsage || !strings.Contains(errOut, "Commands:") {
		t.Fatalf("无参数应 exit 2 + 帮助: %d / %s", code, errOut)
	}
}

// ------------------------------------------------------- plan / node wiring ----

// TestUsage_ListsPlanAndNodeSubcommands pins that help text lists control-plane
// plan/node subcommands (command syntax is identical across both locales, so the
// assertion is locale-independent).
func TestUsage_ListsPlanAndNodeSubcommands(t *testing.T) {
	code, out, _ := runCapture(t, "help")
	if code != exitOK {
		t.Fatalf("help 退出码 = %d, want 0", code)
	}
	for _, want := range []string{"plan submit", "plan status", "plan advance", "node list", "node add"} {
		if !strings.Contains(out, want) {
			t.Errorf("帮助缺少 %q", want)
		}
	}
}

// TestUnknownPlanSubcommandIsUsageError proves an unknown plan subcommand is a usage error (2).
func TestUnknownPlanSubcommandIsUsageError(t *testing.T) {
	code, _, errOut := runCapture(t, "plan", "bogus")
	if code != exitUsage {
		t.Errorf("退出码 = %d, want %d", code, exitUsage)
	}
	if !strings.Contains(errOut, "bogus") {
		t.Errorf("stderr 应点名未知子命令: %s", errOut)
	}
}

// TestNodeListNeedsSubcommand proves node without a subcommand is a usage error (2) and prints usage.
func TestNodeListNeedsSubcommand(t *testing.T) {
	code, _, errOut := runCapture(t, "node")
	if code != exitUsage {
		t.Errorf("退出码 = %d, want %d", code, exitUsage)
	}
	if !strings.Contains(errOut, "node list") {
		t.Errorf("stderr 应给出用法: %s", errOut)
	}
}
