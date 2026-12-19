package main

// container_set_absent_test.go -- idempotence behaviour tests for container.set absent (#259).
//
// The fixture reproduces the real machine: inspect echoes an empty array (the
// container does not exist, i.e. observeContainerState's exists=false semantics),
// while rm --force on a missing container answers "no such container" and exits
// 125 -- exactly the #259 field case (Apply failed with rc!=0 and the human
// approval had already been consumed). The existing installFakePodman binds every
// subcommand to one exit code and cannot express that combination, so this file
// ships its own fixture.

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

// installFakePodmanAbsentGone installs a podman fixture where the container is already gone, and returns the argv capture path.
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

// installFakePodmanInspectBroken installs a fixture where podman itself is broken: inspect exits non-zero and
// stderr contains no "no such"/"not found" (real machine: podman socket unreachable).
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

// installFakePodmanRmFails installs a fixture where the container exists but rm fails: inspect echoes an existing
// container, rm exits 125 and stderr points at a running container (real machine: only
// a missing --force should fail; here rm itself is broken).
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

// TestContainerSet_Apply_Absent_RemovesWhenContainerExists pins the positive side of
// absent: the container exists => it must really be removed. Passing the idempotence
// check at Propose time does not mean Apply may no-op -- someone else may have
// created the container between the two phases.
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

// TestContainerSet_Apply_Absent_FailsClosedWhenPodmanBroken pins fail-closed:
// podman itself failing to start != the container being absent, so it must not pass
// as "already in the target state", and no rm may be issued.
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

// TestContainerSet_Apply_Absent_RmFailurePassesThrough pins that an rm failure is not swallowed by the
// idempotence branch: the rc passes through unchanged and the error names the rm failure.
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

// TestContainerSet_Apply_Absent_GatesRunBeforeObservation pins the gate order: the euid gate runs
// before observation -- when the gate rejects, podman must not be called at all.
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
