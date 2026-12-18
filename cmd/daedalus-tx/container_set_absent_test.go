package main

// container_set_absent_test.go —— container.set absent 的幂等行为测试(#259)。
//
// 夹具复刻真机:inspect 回显空数组(= 容器不存在, observeContainerState 的
// exists=false 语义);rm --force 对不存在的容器回 "no such container" 并退 125
// —— #259 的现场正是这条(Apply 失败 rc≠0,人工批准已被消费)。
// 既有 installFakePodman 把所有子命令绑同一个退出码,表达不了这个组合,
// 故本文件自带夹具。

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/Daedalusys/daedalus-core/internal/tx"
)

// installFakePodmanAbsentGone 装「容器已不存在」的 podman 夹具,返回 argv capture 路径。
func installFakePodmanAbsentGone(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	capture := filepath.Join(dir, "argv.txt")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + strconv.Quote(capture) + "\n"
	script += "if [ \"$1\" = inspect ] && [ \"$2\" = --type ] && [ \"$3\" = container ]; then\n"
	script += "  printf '[]\\n'\n  exit 0\nfi\n"
	script += "if [ \"$1\" = rm ]; then\n"
	script += "  printf 'Error: no such container\\n' >&2\n  exit 125\nfi\n"
	script += "exit 0\n"
	path := filepath.Join(dir, "podman")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("写入假 podman 失败: %v", err)
	}
	orig := podmanExecutable
	podmanExecutable = path
	t.Cleanup(func() { podmanExecutable = orig })
	return capture
}

// installFakePodmanInspectBroken 装「podman 本身坏了」的夹具:inspect 非零退出且
// stderr 不含 no such / not found(真机:podman socket 连不上)。
func installFakePodmanInspectBroken(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	capture := filepath.Join(dir, "argv.txt")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + strconv.Quote(capture) + "\n"
	script += "if [ \"$1\" = inspect ]; then\n"
	script += "  printf 'Error: cannot connect to podman socket\\n' >&2\n  exit 125\nfi\n"
	script += "exit 0\n"
	path := filepath.Join(dir, "podman")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("写入假 podman 失败: %v", err)
	}
	orig := podmanExecutable
	podmanExecutable = path
	t.Cleanup(func() { podmanExecutable = orig })
	return capture
}

// installFakePodmanRmFails 装「容器存在但 rm 失败」的夹具:inspect 回存在容器,
// rm 退 125 且 stderr 指向运行中容器(真机:非 --force 才该失败,这里模拟 rm 自身故障)。
func installFakePodmanRmFails(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	capture := filepath.Join(dir, "argv.txt")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + strconv.Quote(capture) + "\n"
	script += "if [ \"$1\" = inspect ] && [ \"$2\" = --type ] && [ \"$3\" = container ]; then\n"
	script += "  printf '%s\\n' " + strconv.Quote(`[{"Id":"abc123","State":{"Running":true},"Image":"nginx:latest","Status":"Up"}]`) + "\n"
	script += "  exit 0\nfi\n"
	script += "if [ \"$1\" = rm ]; then\n"
	script += "  printf 'Error: removing container web: container is running\\n' >&2\n  exit 125\nfi\n"
	script += "exit 0\n"
	path := filepath.Join(dir, "podman")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("写入假 podman 失败: %v", err)
	}
	orig := podmanExecutable
	podmanExecutable = path
	t.Cleanup(func() { podmanExecutable = orig })
	return capture
}

func TestContainerSet_Apply_Absent_NoOpWhenContainerGone(t *testing.T) {
	withNonRootEuid(t)
	capture := installFakePodmanAbsentGone(t)

	a := containerSetAdapter{}
	res := a.Apply(context.Background(), tx.Step{
		Args:        json.RawMessage(`{"name":"web","desired_state":"absent"}`),
		BeforeState: absentBefore(t, "web"),
	})
	if res.Returncode != 0 {
		t.Fatalf("容器已不存在时 absent 应 rc=0 no-op, got %+v", res)
	}
	for _, c := range readPodmanCalls(t, capture) {
		if strings.HasPrefix(c, "rm ") {
			t.Errorf("容器不存在时不应发 rm, podman 调用序列 got %v", readPodmanCalls(t, capture))
		}
	}
}

// TestContainerSet_Apply_Absent_RemovesWhenContainerExists 锁 absent 的正向面:
// 容器存在 ⇒ 必须真删。Propose 期判过幂等不代表 Apply 期可 no-op —— 容器可能
// 在两阶段之间被别人建起来。
func TestContainerSet_Apply_Absent_RemovesWhenContainerExists(t *testing.T) {
	withNonRootEuid(t)
	capture := installFakePodman(t,
		`[{"Id":"abc123","State":{"Running":true},"Image":"nginx:latest","Status":"Up"}]`, 0)

	a := containerSetAdapter{}
	res := a.Apply(context.Background(), tx.Step{
		Args:        json.RawMessage(`{"name":"web","desired_state":"absent"}`),
		BeforeState: mustBuildContainerSetBefore(t, "web", "abc123", true, "nginx:latest", "Up"),
	})
	if res.Returncode != 0 {
		t.Fatalf("容器存在时 absent 应 rc=0, got %+v", res)
	}
	want := []string{"inspect --type container --format json web", "rm --force web"}
	if got := readPodmanCalls(t, capture); !reflect.DeepEqual(got, want) {
		t.Errorf("podman 调用序列 got %v want %v", got, want)
	}
}

// TestContainerSet_Apply_Absent_FailsClosedWhenPodmanBroken 锁 fail-closed:
// podman 本身起不来 ≠ 容器不存在,不得当成「已在目标态」放行,更不得发出 rm。
func TestContainerSet_Apply_Absent_FailsClosedWhenPodmanBroken(t *testing.T) {
	withNonRootEuid(t)
	capture := installFakePodmanInspectBroken(t)

	a := containerSetAdapter{}
	res := a.Apply(context.Background(), tx.Step{
		Args:        json.RawMessage(`{"name":"web","desired_state":"absent"}`),
		BeforeState: absentBefore(t, "web"),
	})
	if res.Returncode == 0 {
		t.Fatalf("podman 故障时 absent 必须 fail-closed(rc≠0), got %+v", res)
	}
	for _, c := range readPodmanCalls(t, capture) {
		if strings.HasPrefix(c, "rm ") {
			t.Errorf("podman 故障时不应发 rm, podman 调用序列 got %v", readPodmanCalls(t, capture))
		}
	}
}

// TestContainerSet_Apply_Absent_RmFailurePassesThrough 锁 rm 自身失败不被幂等
// 分支吞掉:rc 原值透传 + 错误串点名 rm 失败。
func TestContainerSet_Apply_Absent_RmFailurePassesThrough(t *testing.T) {
	withNonRootEuid(t)
	installFakePodmanRmFails(t)

	a := containerSetAdapter{}
	res := a.Apply(context.Background(), tx.Step{
		Args:        json.RawMessage(`{"name":"web","desired_state":"absent"}`),
		BeforeState: mustBuildContainerSetBefore(t, "web", "abc123", true, "nginx:latest", "Up"),
	})
	if res.Returncode == 0 {
		t.Fatalf("rm 失败必须 rc≠0, got %+v", res)
	}
	if !strings.Contains(res.Error, "podman rm --force web 失败: rc=125") {
		t.Errorf("错误串应点名 rm 失败, got %q", res.Error)
	}
}

// TestContainerSet_Apply_Absent_GatesRunBeforeObservation 锁门的次序:euid 门在
// 观测之前 —— 门拒时 podman 一次都不能被调用。
func TestContainerSet_Apply_Absent_GatesRunBeforeObservation(t *testing.T) {
	orig := geteuid
	geteuid = func() int { return 0 }
	t.Cleanup(func() { geteuid = orig })

	capture := installFakePodmanAbsentGone(t)

	a := containerSetAdapter{}
	res := a.Apply(context.Background(), tx.Step{
		Args:        json.RawMessage(`{"name":"web","desired_state":"absent"}`),
		BeforeState: absentBefore(t, "web"),
	})
	if res.Returncode == 0 {
		t.Fatalf("euid==0 必须拒绝, got %+v", res)
	}
	if !strings.Contains(res.Error, containerScopeRejectMsg) {
		t.Errorf("拒串漂移: got %q want substring %q", res.Error, containerScopeRejectMsg)
	}
	if calls := readPodmanCalls(t, capture); len(calls) != 0 {
		t.Errorf("门拒时 podman 不应被调用, got %v", calls)
	}
}
