package main

// container_observe_test.go -- contract tests for the container-observe subcommand.
//
// podman always goes through the package-level injection seam podmanExecutable,
// pointing at a shell fixture under t.TempDir() (reusing installFakePodman from
// container_set_test.go), so the host's real podman is never touched.
// Load-bearing assertions: stdout is exactly one JSON document with exactly six
// keys; "container absent" is distinct from a process-level failure (former exit
// 0 + known=true, latter exit 1); the name gate reuses podmanNameGate; the
// read-only promise (only inspect is issued, no rm/start/stop).

import (
	"encoding/json"
	"os"
	"sort"
	"strings"
	"testing"
)

// containerObserveResult is the test-side mirror of containerObserveDoc (defined
// independently so tests compile before the implementation lands, red landing on
// behavior rather than compile time).
type containerObserveResult struct {
	Container    string `json:"container"`
	Exists       bool   `json:"exists"`
	StateRunning bool   `json:"state_running"`
	Image        string `json:"image"`
	Status       string `json:"status"`
	Known        bool   `json:"known"`
}

// parseContainerObserve decodes container-observe stdout into the contract
// document, asserting the key set is exactly six keys (no more, no less) and
// there is exactly one single-line document.
func parseContainerObserve(t *testing.T, out string) containerObserveResult {
	t.Helper()
	trimmed := strings.TrimSpace(out)
	if strings.Contains(trimmed, "\n") {
		t.Fatalf("container-observe stdout 应是单行 JSON: %q", out)
	}
	var doc containerObserveResult
	if err := json.Unmarshal([]byte(trimmed), &doc); err != nil {
		t.Fatalf("container-observe stdout 非法 JSON: %v (%q)", err, out)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(trimmed), &m); err != nil {
		t.Fatalf("container-observe stdout 非法 JSON: %v (%q)", err, out)
	}
	want := []string{"container", "exists", "image", "known", "state_running", "status"}
	got := make([]string, 0, len(m))
	for k := range m {
		got = append(got, k)
	}
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("stdout 键集合 = %v, want 恰六键 %v", got, want)
	}
	return doc
}

func TestContainerObserve_Exists(t *testing.T) {
	_, rc := harness(t)
	installFakePodman(t, `[{"Id":"abc123","State":{"Running":true},"Image":"nginx:latest","Status":"Up 5 minutes"}]`, 0)

	code, out, errOut := rc("container-observe", "--name", "web")
	if code != exitOK {
		t.Fatalf("退出码 = %d, want 0; stderr: %s", code, errOut)
	}
	want := containerObserveResult{
		Container:    "web",
		Exists:       true,
		StateRunning: true,
		Image:        "nginx:latest",
		Status:       "Up 5 minutes",
		Known:        true,
	}
	if got := parseContainerObserve(t, out); got != want {
		t.Fatalf("观测文档 = %+v, want %+v", got, want)
	}
}

func TestContainerObserve_NotFound_KnownTrue(t *testing.T) {
	_, rc := harness(t)
	// Empty JSON array: podman legitimately answers "no such container" => a valid
	// observation (exists=false), not an observation failure => known stays true.
	installFakePodman(t, "[]", 0)

	code, out, errOut := rc("container-observe", "--name", "ghost")
	if code != exitOK {
		t.Fatalf("容器不存在不应是用法/运行期错, 退出码 = %d; stderr: %s", code, errOut)
	}
	want := containerObserveResult{
		Container:    "ghost",
		Exists:       false,
		StateRunning: false,
		Image:        "",
		Status:       "",
		Known:        true,
	}
	if got := parseContainerObserve(t, out); got != want {
		t.Fatalf("观测文档 = %+v, want %+v", got, want)
	}
}

func TestContainerObserve_ProcFailure_ExitOne(t *testing.T) {
	_, rc := harness(t)
	// inspect exits 125 with stderr containing no "no such"/"not found" (podman
	// socket unreachable): a process-level failure, not "container absent" => exit 1.
	installFakePodman(t, "[]", 125)

	code, out, errOut := rc("container-observe", "--name", "web")
	if code != exitRuntime {
		t.Fatalf("进程级故障退出码 = %d, want 1; out=%s", code, out)
	}
	var e errDoc
	if json.Unmarshal([]byte(strings.TrimSpace(out)), &e) != nil || e.Error == "" {
		t.Fatalf("进程级故障应回 {\"error\":...}, 不是成功文档: %q", out)
	}
	if !strings.Contains(errOut, "观测失败") {
		t.Fatalf("stderr 应含观测失败说明: %q", errOut)
	}
}

func TestContainerObserve_RejectsInvalidName(t *testing.T) {
	_, rc := harness(t)
	capture := installFakePodman(t, "[]", 0)

	code, out, errOut := rc("container-observe", "--name", "a b")
	if code != exitUsage {
		t.Fatalf("非法容器名退出码 = %d, want 2; out=%s", code, out)
	}
	if !strings.Contains(errOut, "invalid container name:") {
		t.Fatalf("stderr 应含名称门错误串: %q", errOut)
	}
	var e errDoc
	if json.Unmarshal([]byte(strings.TrimSpace(out)), &e) != nil || e.Error == "" {
		t.Fatalf("用法错误应回 {\"error\":...}: %q", out)
	}
	// The rejection happens before argv assembly: the fake podman is never invoked.
	if got := captureCalls(t, capture); len(got) != 0 {
		t.Fatalf("非法容器名应在拼 argv 之前被拒, 实得调用 %v", got)
	}
}

func TestContainerObserve_ZeroSideEffect(t *testing.T) {
	logPath, rc := harness(t)
	capture := installFakePodman(t, `[{"Id":"abc123","State":{"Running":true},"Image":"nginx:latest","Status":"Up 5 minutes"}]`, 0)

	if code, out, errOut := rc("container-observe", "--name", "web"); code != exitOK {
		t.Fatalf("退出码 = %d, want 0; out=%s; stderr: %s", code, out, errOut)
	}
	// Only a read-only subcommand is issued: inspect is the sole argv call (no rm/start/stop).
	wantCalls := []string{"inspect --type container --format json web"}
	if got := captureCalls(t, capture); strings.Join(got, "|") != strings.Join(wantCalls, "|") {
		t.Fatalf("argv = %v, want %v(只读子命令)", got, wantCalls)
	}
	// No audit write (the evidence layer belongs to the consumer): the audit log file must not even be created.
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("container-observe 不得写审计日志: stat err=%v", err)
	}
	// No transaction is created: the DAEDALUS_TX_DIR directory is never created.
	if _, err := os.Stat(os.Getenv("DAEDALUS_TX_DIR")); !os.IsNotExist(err) {
		t.Fatalf("container-observe 不得创建事务目录: stat err=%v", err)
	}
}
