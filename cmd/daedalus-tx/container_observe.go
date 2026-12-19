package main

// container_observe.go -- the `container-observe` subcommand: read-only
// container state observation.
//
// Why it exists: when the tx MCP layer classifies a kind's tier, task and
// container attributes are always unknown (known=false), hit the unknown-
// attribute gate, and fall into the strictest tier (human), requiring approval
// on every change. This subcommand turns "cannot look up" into "can look up":
// a successful observation yields known=true.
//
// What it does not do: zero side effects -- no transaction, no mutating verb
// (inspect only), no disk writes, no audit chain entry (evidence belongs to the
// consumer); podman argv is exec'd directly, never through sh -c.
// Exit-code split (absent container is 0 with known=true / process failure 1 /
// usage error 2) is documented in usage().
//
// The observed name is never rewritten implicitly: the container name is passed
// verbatim to podman so observe / propose / apply see the same string; otherwise
// one could observe A and mutate B.

import (
	"context"
	"fmt"
	"io"
	"strings"
)

// containerObserveDoc is the stdout contract of container-observe (exactly one
// single-line JSON object with six keys). The key names are the wire contract;
// even known=false documents are complete and omit nothing.
type containerObserveDoc struct {
	Container    string `json:"container"`
	Exists       bool   `json:"exists"`
	StateRunning bool   `json:"state_running"`
	Image        string `json:"image"`
	Status       string `json:"status"`
	Known        bool   `json:"known"`
}

// cmdContainerObserve parses --name, runs a single podman inspect to collect
// existence/running state/image/status, and prints the observation document.
func cmdContainerObserve(args []string, stdout, stderr io.Writer) int {
	rest, nameArg, ok := extractFlag(args, "--name", "--name 需要跟随非空 <name> 参数", stdout, stderr)
	if !ok {
		return exitUsage
	}
	if len(rest) != 0 {
		return failUsage(stdout, stderr,
			fmt.Sprintf("container-observe 不接受位置参数: %s", strings.Join(rest, " ")))
	}
	// Reuse the write side's podmanNameGate verbatim (same error string):
	// observe and write paths must accept the same name set, or one could
	// observe A and mutate B.
	if err := podmanNameGate(nameArg); err != nil {
		return failUsage(stdout, stderr, err.Error())
	}

	running, _, image, status, exists, err := observeContainerState(context.Background(), nameArg)
	if err != nil {
		// Process-level failure (podman cannot start / socket unreachable): this
		// is not an answer about the container, so exit 1.
		return failRuntime(stdout, stderr,
			fmt.Sprintf("container-observe 观测失败: %s", err))
	}

	doc := containerObserveDoc{
		Container: nameArg,
		Exists:    exists,
		// A missing container is a valid fact, not an observation failure: known
		// stays true so callers know the container is absent rather than unknown.
		Known: true,
	}
	if exists {
		doc.StateRunning = running
		doc.Image = image
		doc.Status = status
	}

	printJSON(stdout, doc)
	return exitOK
}
