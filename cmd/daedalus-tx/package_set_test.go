package main

// package_set_test.go -- pure-function boundary tests for the package.set adapter.
//
// Three layers covered: boundary parsing (the unknown-key/trailing-data/missing-field
// gates of parsePackageSetArgs), the name and desired_state guards (tested via the
// parseAndGuard pipeline helper, mirroring Propose's guard order verbatim: parse ->
// name gate -> triple gate -- in production parsePackageSetArgs itself does not call
// the latter two gates, and that shape difference is recorded in learnings), and the
// adapter registry (package.set registered + service.set zero regression).
//
// Zero process calls throughout: no dnf/rpm touched and no mock var overridden (that
// belongs to the Propose/Apply/Rollback behavior test section later in this file).

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// parseAndGuard composes the pipeline: parsePackageSetArgs -> sanitizePackageName ->
// desiredStateOK. The guard order matches packageSetAdapter.Propose verbatim
// (package_set.go), so the name-gate/triple-gate rejection shapes can be asserted at
// the pure-function layer without ever reaching the rpm query.
func parseAndGuard(raw string) error {
	in, err := parsePackageSetArgs(json.RawMessage(raw))
	if err != nil {
		return err
	}
	if err := sanitizePackageName(in.Name); err != nil {
		return err
	}
	if !desiredStateOK(in.DesiredState) {
		return fmt.Errorf(`unknown desired_state %q (v1 支持 present|absent|latest)`, in.DesiredState)
	}
	return nil
}

// TestParsePackageSetArgs_Happy pins the parse result for a legal triple value and a
// legal name verbatim (including the mid-string `.` form allowed by the allowlist
// character class, proving post-checks do not harm legal package names).
func TestParsePackageSetArgs_Happy(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want packageSetArgs
	}{
		{"present", `{"name":"htop","desired_state":"present"}`, packageSetArgs{Name: "htop", DesiredState: "present"}},
		{"absent", `{"name":"htop","desired_state":"absent"}`, packageSetArgs{Name: "htop", DesiredState: "absent"}},
		{"latest", `{"name":"htop","desired_state":"latest"}`, packageSetArgs{Name: "htop", DesiredState: "latest"}},
		// A period is inside the character class: a single mid-string dot is a legal package name form (e.g. version-stream suffixes).
		{"dotted_name", `{"name":"python3.11","desired_state":"present"}`, packageSetArgs{Name: "python3.11", DesiredState: "present"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parsePackageSetArgs(json.RawMessage(tc.raw))
			if err != nil {
				t.Fatalf("合法 args 意外被拒: %v (raw=%s)", err, tc.raw)
			}
			if got != tc.want {
				t.Errorf("解析结果 = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestParsePackageSetArgs_RejectsUnknownFields pins the DisallowUnknownFields gate:
// any extra key outside the schema is rejected (blocking hand-edited log injection of
// extra fields).
func TestParsePackageSetArgs_RejectsUnknownFields(t *testing.T) {
	_, err := parsePackageSetArgs(json.RawMessage(`{"name":"htop","desired_state":"present","extra":"x"}`))
	if err == nil {
		t.Fatal("含未知键 extra 的 args 必须被拒")
	}
	// The prefix is pinned verbatim; the stdlib unknown-field message is an implementation detail, so Contains pins semantics only.
	if !strings.HasPrefix(err.Error(), "invalid package.set args: ") {
		t.Errorf("错误串前缀 = %q, want 以 %q 开头", err.Error(), "invalid package.set args: ")
	}
	if !strings.Contains(err.Error(), `unknown field "extra"`) {
		t.Errorf("错误串应点名未知字段 extra(Contains 理由: stdlib 消息格式非本项目契约): %q", err.Error())
	}
}

// TestParsePackageSetArgs_RejectsTrailingData pins the dec.More() gate: two
// concatenated JSON documents must be rejected as a whole, never silently taking the
// first one.
func TestParsePackageSetArgs_RejectsTrailingData(t *testing.T) {
	raw := `{"name":"htop","desired_state":"present"}{"name":"nginx","desired_state":"absent"}`
	_, err := parsePackageSetArgs(json.RawMessage(raw))
	if err == nil {
		t.Fatal("尾随第二个 JSON 文档必须被拒")
	}
	// This error string is constructed literally by this project (no %w wrapping), so the assertion is full equality.
	if want := "invalid package.set args: JSON 文档后有尾随数据"; err.Error() != want {
		t.Errorf("错误串 = %q, want %q", err.Error(), want)
	}
}

// TestParsePackageSetArgs_RejectsMissingDesiredState pins that both the missing-key
// and empty-string shapes are rejected at the parse layer (empty string and absence are
// equivalent on the wire).
func TestParsePackageSetArgs_RejectsMissingDesiredState(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"missing_key", `{"name":"htop"}`},
		{"empty_string", `{"name":"htop","desired_state":""}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parsePackageSetArgs(json.RawMessage(tc.raw))
			if err == nil {
				t.Fatalf("缺 desired_state(%s) 必须被拒: raw=%s", tc.name, tc.raw)
			}
			// This error string is constructed literally by this project, so the assertion is full equality.
			if want := `invalid package.set args: 缺 "desired_state" 字段`; err.Error() != want {
				t.Errorf("错误串 = %q, want %q", err.Error(), want)
			}
		})
	}
}

// TestParsePackageSetArgs_RejectsBadName pins every rejection exit of the name gate
// (through the parseAndGuard pipeline, guard order same as Propose). Each sub-test
// isolates one defense line:
//   - charset gate: `;`/space/`@`/NUL/empty name/path separators fall outside the allowlist character class;
//   - prefix gate: a lone `.` or `.hidden` is rejected only by HasPrefix(".");
//   - double-dot gate: `foo..bar` is the only shape rejected solely by Contains("..") (a
//     measured lesson: a bare `..` is doubly covered by the prefix gate, so removing the
//     double-dot check would still pass through the prefix gate and the regression would
//     go undetected);
//   - glob gate: the wildcard asterisk falls inside the allowlist character class, so it
//     is rejected only by the set-domain-specific asterisk Contains check -- `*` and
//     `bash*` pin the bulk-change amplification surface.
func TestParsePackageSetArgs_RejectsBadName(t *testing.T) {
	cases := []struct {
		name string
		bad  string
	}{
		{"semicolon_and_space", "htop; rm -rf /"},
		{"bare_dotdot", ".."},
		{"hidden_prefix", ".hidden"},
		{"separator", "foo/bar"},
		{"backslash", `foo\bar`},
		{"at_sign", "foo@bar"},
		{"null_byte", "foo\x00bar"},
		{"empty", ""},
		{"isolating_dotdot", "foo..bar"},
		{"glob_star", "*"},
		{"glob_suffix", "bash*"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(packageSetArgs{Name: tc.bad, DesiredState: "present"})
			if err != nil {
				t.Fatalf("构造测试输入失败: %v", err)
			}
			err = parseAndGuard(string(raw))
			if err == nil {
				t.Fatalf("非法包名 %q 必须被拒", tc.bad)
			}
			// The name-gate error string is constructed literally by this project, so the assertion is full equality.
			if want := fmt.Sprintf("Invalid package name or pattern: %s", tc.bad); err.Error() != want {
				t.Errorf("错误串 = %q, want %q", err.Error(), want)
			}
		})
	}
}

// TestParsePackageSetArgs_RejectsBadDesiredState pins the triple gate: `"weird"` passes
// parsing (non-empty) but is rejected at desiredStateOK, with the error string
// containing the v1 supported set verbatim.
func TestParsePackageSetArgs_RejectsBadDesiredState(t *testing.T) {
	err := parseAndGuard(`{"name":"htop","desired_state":"weird"}`)
	if err == nil {
		t.Fatal(`表外 desired_state "weird" 必须被拒`)
	}
	// This error string is constructed literally by this project (the fmt template mirrors the Propose guard verbatim), so full equality is asserted.
	if want := `unknown desired_state "weird" (v1 支持 present|absent|latest)`; err.Error() != want {
		t.Errorf("错误串 = %q, want %q", err.Error(), want)
	}
}

// TestPackageSet_DesiredStateVerbMap pins the frozen packageSetVerbs mapping: exactly
// 3 keys, present->install/absent->remove/latest->upgrade verbatim, guarding against
// extra keys or changed values.
func TestPackageSet_DesiredStateVerbMap(t *testing.T) {
	want := map[string]string{
		"present": "install",
		"absent":  "remove",
		"latest":  "upgrade",
	}
	if len(packageSetVerbs) != len(want) {
		t.Fatalf("packageSetVerbs 键数 = %d, want %d (表: %v)", len(packageSetVerbs), len(want), packageSetVerbs)
	}
	for state, verb := range want {
		t.Run(state, func(t *testing.T) {
			got, ok := packageSetVerbs[state]
			if !ok {
				t.Fatalf("缺键 %q", state)
			}
			if got != verb {
				t.Errorf("packageSetVerbs[%q] = %q, want %q", state, got, verb)
			}
		})
	}
	// Reverse scan: any extra key (not in the frozen table) counts as drift.
	for state := range packageSetVerbs {
		if _, ok := want[state]; !ok {
			t.Errorf("packageSetVerbs 多出表外键 %q", state)
		}
	}
}

// TestAdapterRegistry_PackageSet pins the registration contract: package.set is in the
// registry with the right type; it also pins zero regression for service.set registration.
func TestAdapterRegistry_PackageSet(t *testing.T) {
	a, ok := lookupAdapter("package.set")
	if !ok {
		t.Fatal(`lookupAdapter("package.set") 未命中 —— 注册缺失`)
	}
	if _, isPkg := a.(packageSetAdapter); !isPkg {
		t.Errorf(`package.set 适配器类型 = %T, want packageSetAdapter`, a)
	}

	s, ok := lookupAdapter("service.set")
	if !ok {
		t.Fatal(`lookupAdapter("service.set") 未命中 —— package.set 注册引入回归`)
	}
	if _, isSvc := s.(serviceSetAdapter); !isSvc {
		t.Errorf(`service.set 适配器类型 = %T, want serviceSetAdapter`, s)
	}
}
