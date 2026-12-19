package main

// container_set_exec.go -- process and helper layer for container.set.
//
// container_set.go orchestrates and validates the three lifecycle stages; this
// file only does the mechanical work: direct podman argv execution, inspect
// parsing, and the name gate. It reuses firstNonEmpty from service_set_exec.go
// (same package, unchanged). The process helpers are separate from the systemd
// helpers because podman is not systemctl.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/Daedalusys/daedalus-core/internal/tx"
)

// podmanExecutable is the v1 executable injection seam: production pins
// /usr/bin/podman with direct argv execution and no $PATH lookup; tests point
// it at a shell fixture under t.TempDir() (same contract as systemctlUserBinary).
var podmanExecutable = "/usr/bin/podman"

// podmanTimeout is the fallback timeout for a single podman call (30s, same as systemctlUserTimeout).
const podmanTimeout = 30 * time.Second

// podmanNamePattern matches the whole container name (same idea as
// unitNamePattern, but without its [suffix rules]):
//   - character class = alphanumerics + _ + @ + . + - (systemd unit instance
//     references are compatible; podman allows . and @ in container names)
//   - /  \  NUL  space  |  $  ( )  quotes are all excluded by the class
//   - the first character deliberately excludes - / . (avoids argv injection
//     and hidden-file semantics)
var podmanNamePattern = regexp.MustCompile(`^[A-Za-z0-9_@][A-Za-z0-9_.@-]*$`)

// podmanNameGate is the sole name gate: empty string or a class mismatch is
// rejected; the error string is pinned verbatim (tests and AGENTS.md reference it).
func podmanNameGate(name string) error {
	if name == "" || !podmanNamePattern.MatchString(name) {
		return fmt.Errorf("invalid container name: %q (仅允许容器名字符集)", name)
	}
	return nil
}

// podmanExec execs `podman <args...>` directly (never through sh -c).
// Normalized to tx.OpResult: rc=child exit code; failed start -> 126; timeout -> 124.
func podmanExec(ctx context.Context, subArgs ...string) tx.OpResult {
	execCtx, cancel := context.WithTimeout(ctx, podmanTimeout)
	defer cancel()
	cmd := exec.CommandContext(execCtx, podmanExecutable, subArgs...)
	var out, errBuf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errBuf
	err := cmd.Run()
	res := tx.OpResult{Stdout: strings.TrimSpace(out.String()), Stderr: strings.TrimSpace(errBuf.String())}
	switch {
	case errors.Is(execCtx.Err(), context.DeadlineExceeded):
		res.Returncode = 124
		res.Error = fmt.Sprintf("podman %s 超时(%s)", strings.Join(subArgs, " "), podmanTimeout)
	case err != nil:
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			res.Returncode = ee.ExitCode()
		} else {
			res.Returncode = 126
			res.Error = fmt.Sprintf("podman 启动失败: %v", err)
		}
	}
	return res
}

// observeContainerState runs `podman inspect --type container --format json <name>`
// and parses the first entry's (Running bool, Id string, Image string,
// Status string, exists bool).
// exists semantics:
//   - rc=0 + valid non-empty JSON -> exists=true with fields populated.
//   - rc=0 + empty JSON array -> exists=false.
//   - rc!=0 + stderr contains "no such" / "not found" -> exists=false
//     (podman reports the container missing).
//   - rc!=0 + anything else (socket / namespace / daemon failure, etc.) ->
//     return the error (A3: never falsely report absent). Returning an error
//     instead of exists=false prevents a down podman daemon from being
//     misclassified as "container does not exist".
func observeContainerState(ctx context.Context, name string) (running bool, id, image, status string, exists bool, err error) {
	res := podmanExec(ctx, "inspect", "--type", "container", "--format", "json", name)
	if res.Error != "" {
		// Process cannot start or timed out (res.Error already populated by podmanExec).
		return false, "", "", "", false, fmt.Errorf("podman inspect 失败: %s", firstNonEmpty(res.Error, res.Stderr))
	}
	if res.Returncode != 0 {
		// rc != 0: distinguish podman's normal "not found" from connection failures etc.
		stderr := strings.ToLower(res.Stderr)
		if strings.Contains(stderr, "no such") || strings.Contains(stderr, "not found") {
			return false, "", "", "", false, nil
		}
		return false, "", "", "", false, fmt.Errorf("podman inspect 失败 (rc=%d, stderr=%q)", res.Returncode, res.Stderr)
	}
	var arr []map[string]any
	if err := json.Unmarshal([]byte(res.Stdout), &arr); err != nil {
		return false, "", "", "", false, fmt.Errorf("podman inspect JSON 解析失败: %w (stdout=%s)", err, res.Stdout)
	}
	if len(arr) == 0 {
		return false, "", "", "", false, nil
	}
	state, _ := arr[0]["State"].(map[string]any)
	runningB, _ := state["Running"].(bool)
	id, _ = arr[0]["Id"].(string)
	image, _ = arr[0]["Image"].(string)
	status, _ = arr[0]["Status"].(string)
	return runningB, id, image, status, true, nil
}
