package main

// container_observe_test.go —— container-observe 子命令的契约测试。
//
// podman 一律经包级注入缝 podmanExecutable 指向 t.TempDir() 下的 shell 夹具
// (复用 container_set_test.go 的 installFakePodman), 绝不触碰宿主真实 podman。
// 承重断言: stdout 恰一份 JSON 且恰六键、容器不存在与进程级故障分开(前者
// exit 0 + known=true, 后者 exit 1)、名称门复用 podmanNameGate、只读承诺
// (只发 inspect, 不出现 rm/start/stop)。

import (
	"encoding/json"
	"os"
	"sort"
	"strings"
	"testing"
)

// containerObserveResult 是测试侧镜像 containerObserveDoc 的期望视图(独立定义:
// 测试在实现落地前即可编译, 红灯落在行为上而非编译期)。
type containerObserveResult struct {
	Container    string `json:"container"`
	Exists       bool   `json:"exists"`
	StateRunning bool   `json:"state_running"`
	Image        string `json:"image"`
	Status       string `json:"status"`
	Known        bool   `json:"known"`
}

// parseContainerObserve 解析 container-observe stdout 为契约文档, 并断言键集合
// 恰为六键(不多不少)且只有一份单行文档。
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
	// 空 JSON 数组: podman 正常回答「没有这个容器」⇒ 合法观测结果(exists=false),
	// 不是观测失败 ⇒ known 仍为 true。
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
	// inspect 退 125 且 stderr 不含 no such / not found(podman socket 连不上):
	// 这是进程级故障, 不是「容器不存在」⇒ exit 1。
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
	// 拒绝发生在拼 argv 之前: 假 podman 一次都没被调起。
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
	// 只发只读子命令: argv 里只有 inspect 一条调用(不出现 rm / start / stop)。
	wantCalls := []string{"inspect --type container --format json web"}
	if got := captureCalls(t, capture); strings.Join(got, "|") != strings.Join(wantCalls, "|") {
		t.Fatalf("argv = %v, want %v(只读子命令)", got, wantCalls)
	}
	// 不写审计(证据层归消费侧): 审计日志文件根本不该被创建。
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("container-observe 不得写审计日志: stat err=%v", err)
	}
	// 不建事务: DAEDALUS_TX_DIR 目录从未被创建。
	if _, err := os.Stat(os.Getenv("DAEDALUS_TX_DIR")); !os.IsNotExist(err) {
		t.Fatalf("container-observe 不得创建事务目录: stat err=%v", err)
	}
}
