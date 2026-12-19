package patrol_test

// This file pins two aspects of checklist parsing: merge semantics (global baseline + node-specific
// section overlaid field by field) and fail-closed validation (unknown keys / invalid id / empty
// prompt / duplicate id / invalid severity / empty tool name all rejected). Fixtures live in
// testdata/, one bad shape per fixture, to make it easy to tell which rule fired.

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Daedalusys/daedalus-core/internal/patrol"
)

func TestLoadChecklist_GlobalPlusPerNode(t *testing.T) {
	c, err := patrol.LoadChecklist(filepath.Join("testdata", "checklist-full.toml"), "lab-a")
	if err != nil {
		t.Fatalf("LoadChecklist 失败: %v", err)
	}
	if len(c.Items) != 3 {
		t.Fatalf("合并后应有 3 项,实际 %d 项: %+v", len(c.Items), c.Items)
	}

	// Global item with the same id: position unchanged, overlaid field by field by the node section; fields the node did not declare (tools) keep the global value.
	got := c.Items[0]
	if got.ID != "disk-health" {
		t.Errorf("第 1 项 id = %q,期望 disk-health", got.ID)
	}
	if got.Prompt != "lab-a 的磁盘(含 KVM 阵列)有哪些健康问题迹象?" {
		t.Errorf("第 1 项 prompt 未被本机段覆盖: %q", got.Prompt)
	}
	if got.Severity != "critical" {
		t.Errorf("第 1 项 severity = %q,期望 critical(本机段覆盖)", got.Severity)
	}
	if !slices.Equal(got.Tools, []string{"shell_exec", "fs_read"}) {
		t.Errorf("第 1 项 tools = %v,期望沿用全局值 [shell_exec fs_read]", got.Tools)
	}
	if !got.Enabled {
		t.Error("第 1 项应默认启用")
	}

	// Global-only item: kept as is.
	if c.Items[1].ID != "journal-patterns" {
		t.Errorf("第 2 项 id = %q,期望 journal-patterns", c.Items[1].ID)
	}
	if c.Items[1].Severity != "warning" {
		t.Errorf("第 2 项 severity = %q,期望 warning", c.Items[1].Severity)
	}

	// Node-specific new item: appended at the end.
	if c.Items[2].ID != "kvm-storage" {
		t.Errorf("第 3 项 id = %q,期望 kvm-storage(本机新项应在末尾)", c.Items[2].ID)
	}
}

func TestLoadChecklist_UnknownNodeHasNoExtraItems(t *testing.T) {
	c, err := patrol.LoadChecklist(filepath.Join("testdata", "checklist-full.toml"), "lab-b")
	if err != nil {
		t.Fatalf("LoadChecklist 失败: %v", err)
	}
	if len(c.Items) != 2 {
		t.Fatalf("未知节点只应有全局 2 项,实际 %d 项: %+v", len(c.Items), c.Items)
	}
	if c.Items[0].Prompt == "lab-a 的磁盘(含 KVM 阵列)有哪些健康问题迹象?" {
		t.Error("lab-b 不该继承 lab-a 的覆盖值")
	}
	if c.Items[0].Severity != "warning" {
		t.Errorf("lab-b 的 severity = %q,期望全局值 warning", c.Items[0].Severity)
	}
}

func TestLoadChecklist_UnknownKeyRejected(t *testing.T) {
	_, err := patrol.LoadChecklist(filepath.Join("testdata", "checklist-unknown-key.toml"), "lab-a")
	if err == nil {
		t.Fatal("未知键必须拒绝")
	}
}

func TestLoadChecklist_EmptyPromptRejected(t *testing.T) {
	_, err := patrol.LoadChecklist(filepath.Join("testdata", "checklist-empty-prompt.toml"), "lab-a")
	if err == nil {
		t.Fatal("空 prompt 必须拒绝")
	}
}

func TestLoadChecklist_DuplicateIDRejected(t *testing.T) {
	_, err := patrol.LoadChecklist(filepath.Join("testdata", "checklist-dup-id.toml"), "lab-a")
	if err == nil {
		t.Fatal("合并后 id 重复必须拒绝")
	}
}

func TestLoadChecklist_NodeDuplicateIDRejected(t *testing.T) {
	_, err := patrol.LoadChecklist(filepath.Join("testdata", "checklist-node-dup-id.toml"), "lab-a")
	if err == nil {
		t.Fatal("节点段内 id 重复必须拒绝")
	}
}

func TestLoadChecklist_InvalidIDRejected(t *testing.T) {
	_, err := patrol.LoadChecklist(filepath.Join("testdata", "checklist-invalid-id.toml"), "lab-a")
	if err == nil {
		t.Fatal("非法 id 必须拒绝")
	}
}

func TestLoadChecklist_BadSeverityRejected(t *testing.T) {
	_, err := patrol.LoadChecklist(filepath.Join("testdata", "checklist-bad-severity.toml"), "lab-a")
	if err == nil {
		t.Fatal("表外 severity 必须拒绝")
	}
}

func TestLoadChecklist_EmptyToolRejected(t *testing.T) {
	_, err := patrol.LoadChecklist(filepath.Join("testdata", "checklist-empty-tool.toml"), "lab-a")
	if err == nil {
		t.Fatal("空工具名必须拒绝")
	}
}

// A checklist item that exists only in the node section (no same-named global item): severity is not inherited, so missing is invalid.
func TestLoadChecklist_NodeOnlyItemNeedsSeverity(t *testing.T) {
	_, err := patrol.LoadChecklist(filepath.Join("testdata", "checklist-node-missing-severity.toml"), "lab-a")
	if err == nil {
		t.Fatal("节点专属项缺 severity 必须拒绝")
	}
}

// Items explicitly disabled still enter the checklist (the checklist is config, and the switch is part of config);
// callers decide whether to run them — the patrol chain filters by enabled.
func TestLoadChecklist_DisabledItemKept(t *testing.T) {
	c, err := patrol.LoadChecklist(filepath.Join("testdata", "checklist-disabled.toml"), "lab-a")
	if err != nil {
		t.Fatalf("LoadChecklist 失败: %v", err)
	}
	if len(c.Items) != 1 {
		t.Fatalf("应有 1 项,实际 %d 项", len(c.Items))
	}
	if c.Items[0].Enabled {
		t.Error("enabled = false 的项不该是启用状态")
	}
}

func TestLoadChecklist_MissingFileRejected(t *testing.T) {
	_, err := patrol.LoadChecklist(filepath.Join("testdata", "no-such-file.toml"), "lab-a")
	if err == nil {
		t.Fatal("清单文件缺失必须报错(不能当成空清单静默跑一轮)")
	}
}

// The shipped default config must always parse: it is the legal "empty checklist" shape, not a bad file.
func TestLoadChecklist_ShippedDefaultParses(t *testing.T) {
	c, err := patrol.LoadChecklist(filepath.Join("..", "..", "files", "system", "etc", "daedalus", "patrol.toml"), "lab-a")
	if err != nil {
		t.Fatalf("出厂默认配置解析失败: %v", err)
	}
	if len(c.Items) != 0 {
		t.Errorf("出厂默认配置的清单应为空,实际 %d 项", len(c.Items))
	}
}

// Node ids get spliced into state file paths (/var/lib/daedalus-patrol/state/<node>.json) later, so shapes
// containing path separators or .. must be rejected as early as checklist load.
func TestLoadChecklist_NodeIDWhitelist(t *testing.T) {
	full := filepath.Join("testdata", "checklist-full.toml")
	good := []string{"", "lab-a", "lab.a_1-2", "LAB01"}
	for _, id := range good {
		if _, err := patrol.LoadChecklist(full, id); err != nil {
			t.Errorf("节点 id %q 应被接受,却报错: %v", id, err)
		}
	}
	bad := []string{"..", ".", "../etc", "a/b", "lab a", "lab-a\n", "lab/../a"}
	for _, id := range bad {
		if _, err := patrol.LoadChecklist(full, id); err == nil {
			t.Errorf("节点 id %q 必须拒绝", id)
		}
	}
}

// Node keys in the config file also get spliced into paths: an invalid key is rejected now, not only "when some future request happens to use it".
func TestLoadConfig_InvalidNodeKeyRejected(t *testing.T) {
	dir := t.TempDir()
	body := `[[node."../etc".checklist.item]]
id = "disk-health"
prompt = "磁盘健康?"
severity = "warning"
`
	path := filepath.Join(dir, "patrol.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := patrol.LoadConfig(path); err == nil {
		t.Fatal("非法节点键必须拒绝")
	}
}

// Config is a read-only snapshot: callers mutating the returned checklist must not write back into the next query.
func TestChecklistFor_ReturnsCopy(t *testing.T) {
	cfg, err := patrol.LoadConfig(filepath.Join("testdata", "checklist-full.toml"))
	if err != nil {
		t.Fatalf("LoadConfig 失败: %v", err)
	}
	mutated := cfg.ChecklistFor("lab-a")
	mutated.Items[0].Prompt = "被改坏"
	mutated.Items[0].Tools[0] = "evil_tool"

	again := cfg.ChecklistFor("lab-a")
	if again.Items[0].Prompt == "被改坏" {
		t.Error("调用方改到了 Config 内部的清单项")
	}
	if again.Items[0].Tools[0] == "evil_tool" {
		t.Error("调用方改到了 Config 内部的 tools 切片")
	}
}
