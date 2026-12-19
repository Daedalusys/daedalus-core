package main

// package_set_test.go —— package.set 适配器的纯函数边界测试。
//
// 覆盖三层: 边界解析(parsePackageSetArgs 的未知键/尾随数据/缺字段门)、
// 名称与 desired_state 守卫(经 parseAndGuard 管线 helper 测, 逐字镜像 Propose
// 的守卫次序: 解析 → 名称门 → 三元组门 —— 生产里 parsePackageSetArgs 本身不
// 调后两道门, 该形态差已记入 learnings)、适配器注册表(package.set 注册 +
// service.set 零回归)。
//
// 全程零进程调用: 不碰 dnf/rpm, 不覆写任何 mock var(那是本文件后段的
// Propose/Apply/Rollback 行为测试区)。

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// parseAndGuard 组合管线: parsePackageSetArgs → sanitizePackageName → desiredStateOK。
// 守卫次序与 packageSetAdapter.Propose 逐字一致(package_set.go), 让名称门/三元组门
// 的拒绝形态在纯函数层即可断言, 无需触达 rpm 查询。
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

// TestParsePackageSetArgs_Happy 钉三元组合法值 + 合法名称的解析结果逐字
// (含白名单字符类允许的 `.` 中段形态, 证明 post-checks 不误伤合法包名)。
func TestParsePackageSetArgs_Happy(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want packageSetArgs
	}{
		{"present", `{"name":"htop","desired_state":"present"}`, packageSetArgs{Name: "htop", DesiredState: "present"}},
		{"absent", `{"name":"htop","desired_state":"absent"}`, packageSetArgs{Name: "htop", DesiredState: "absent"}},
		{"latest", `{"name":"htop","desired_state":"latest"}`, packageSetArgs{Name: "htop", DesiredState: "latest"}},
		// 点号在字符类内: 中段单点是合法包名形态(如带版本流的后缀)。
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

// TestParsePackageSetArgs_RejectsUnknownFields 钉 DisallowUnknownFields 守门:
// schema 之外的多余键即拒(防手改日志注入附加字段)。
func TestParsePackageSetArgs_RejectsUnknownFields(t *testing.T) {
	_, err := parsePackageSetArgs(json.RawMessage(`{"name":"htop","desired_state":"present","extra":"x"}`))
	if err == nil {
		t.Fatal("含未知键 extra 的 args 必须被拒")
	}
	// 前缀逐字钉; stdlib 的 unknown field 消息属实现细节, 只用 Contains 钉语义。
	if !strings.HasPrefix(err.Error(), "invalid package.set args: ") {
		t.Errorf("错误串前缀 = %q, want 以 %q 开头", err.Error(), "invalid package.set args: ")
	}
	if !strings.Contains(err.Error(), `unknown field "extra"`) {
		t.Errorf("错误串应点名未知字段 extra(Contains 理由: stdlib 消息格式非本项目契约): %q", err.Error())
	}
}

// TestParsePackageSetArgs_RejectsTrailingData 钉 dec.More() 守门: 两个 JSON
// 文档拼接必须整体拒绝, 绝不静默取第一个。
func TestParsePackageSetArgs_RejectsTrailingData(t *testing.T) {
	raw := `{"name":"htop","desired_state":"present"}{"name":"nginx","desired_state":"absent"}`
	_, err := parsePackageSetArgs(json.RawMessage(raw))
	if err == nil {
		t.Fatal("尾随第二个 JSON 文档必须被拒")
	}
	// 该错误串由本项目字面构造(无 %w 包装), 逐字全等断言。
	if want := "invalid package.set args: JSON 文档后有尾随数据"; err.Error() != want {
		t.Errorf("错误串 = %q, want %q", err.Error(), want)
	}
}

// TestParsePackageSetArgs_RejectsMissingDesiredState 钉缺键与空串两形态都在
// 解析层拒绝(空串与缺席在线上等价为同一形态)。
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
			// 该错误串由本项目字面构造, 逐字全等断言。
			if want := `invalid package.set args: 缺 "desired_state" 字段`; err.Error() != want {
				t.Errorf("错误串 = %q, want %q", err.Error(), want)
			}
		})
	}
}

// TestParsePackageSetArgs_RejectsBadName 钉名称门的全部拒绝出口(经 parseAndGuard
// 管线, 守卫次序同 Propose)。每个 sub-test 隔离一道防线:
//   - 字符集门: `;`/空格/`@`/空字节/空名/路径分隔符落在白名单字符类之外;
//   - 前缀门: 单独 `.` 或 `.hidden` 只被 HasPrefix(".") 拒;
//   - 双点门: `foo..bar` 是唯一只被 Contains("..") 拒的形态(task-6 实测教训:
//     裸 `..` 被前缀门双覆盖, 摘掉双点检查后仍挂前缀门就测不出回归);
//   - glob 门: 通配星号落在白名单字符类内, 只被 set 域专属的
//     Contains 星号检查拒——`*` 与 `bash*` 锁定批量变更放大面。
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
			// 名称门错误串由本项目字面构造, 逐字全等断言。
			if want := fmt.Sprintf("Invalid package name or pattern: %s", tc.bad); err.Error() != want {
				t.Errorf("错误串 = %q, want %q", err.Error(), want)
			}
		})
	}
}

// TestParsePackageSetArgs_RejectsBadDesiredState 钉三元组门: `"weird"` 能通过
// 解析(非空)但在 desiredStateOK 处被拒, 错误串逐字含 v1 支持集合说明。
func TestParsePackageSetArgs_RejectsBadDesiredState(t *testing.T) {
	err := parseAndGuard(`{"name":"htop","desired_state":"weird"}`)
	if err == nil {
		t.Fatal(`表外 desired_state "weird" 必须被拒`)
	}
	// 该错误串由本项目字面构造(fmt 模板逐字对照 Propose 守卫), 全等断言。
	if want := `unknown desired_state "weird" (v1 支持 present|absent|latest)`; err.Error() != want {
		t.Errorf("错误串 = %q, want %q", err.Error(), want)
	}
}

// TestPackageSet_DesiredStateVerbMap 钉 packageSetVerbs 冻结映射: 恰 3 键、
// present→install/absent→remove/latest→upgrade 逐字, 防多塞键或改值。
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
	// 反向扫: 任何多余键(不在冻结表内)都属漂移。
	for state := range packageSetVerbs {
		if _, ok := want[state]; !ok {
			t.Errorf("packageSetVerbs 多出表外键 %q", state)
		}
	}
}

// TestAdapterRegistry_PackageSet 钉注册契约: package.set 在 registry 且
// 类型正确; 顺带钉 service.set 注册零回归。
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
