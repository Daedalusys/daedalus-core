package main

// service_observe.go -- the `service-observe` subcommand: read-only
// observation of user-scope .service unit state.
//
// Gives the upper-layer tier classifier machine-observable attributes
// (enabled / running / observability) with zero side effects: systemctl reads
// only, no transaction, no unit file changes, no mutating verb, no audit entry
// (evidence belongs to the consumer).
// Exit-code split (unit-level failure 0 + known=false / process failure 1 /
// usage error 2) is in usage(). argv is exec'd directly by systemctlUser in
// service_set_exec.go, never through sh -c.

import (
	"context"
	"fmt"
	"io"
	"strings"
)

// serviceObserveDoc is the stdout contract of service-observe (exactly one
// single-line JSON object with six keys). The key names are the wire contract;
// even known=false documents are complete and omit nothing.
type serviceObserveDoc struct {
	Unit          string `json:"unit"`
	ActiveState   string `json:"active_state"`
	UnitFileState string `json:"unit_file_state"`
	Enabled       bool   `json:"enabled"`
	Running       bool   `json:"running"`
	Known         bool   `json:"known"`
}

// serviceObserveUnknown is the contract value for "dimension unavailable" (same source as the closed active_state enum).
const serviceObserveUnknown = "unknown"

// serviceObserveActiveStates is the closed active_state enum: intermediate
// states (activating/deactivating/reloading/...) are meaningless for tier
// classification and fold to unknown -- the contract is a closed enum, not a
// verbatim passthrough.
var serviceObserveActiveStates = map[string]bool{
	"active":   true,
	"inactive": true,
	"failed":   true,
}

// serviceObserveEnabledStates defines enabled=true: these UnitFileStates all
// mean "the unit is supposed to be present" (static/indirect/generated have no
// enableable [Install] section but are not disabled), clearly distinct from
// disabled/masked/linked/bad. The set is systemd's UnitFileState vocabulary,
// same source and words as the is-enabled snapshots in service.set/task.set
// (systemd's two equivalent expressions); do not invent a third definition when
// adding a kind.
var serviceObserveEnabledStates = map[string]bool{
	"enabled":         true,
	"enabled-runtime": true,
	"static":          true,
	"indirect":        true,
	"generated":       true,
}

// parseObserveUnit validates --unit: the charset reuses unitNamePattern (same
// name gate as service.set, rejecting injected characters/path separators before
// argv assembly) but **only accepts the .service suffix**. The observe command
// never silently appends a suffix or renames -- otherwise callers would think
// they observe A while B is queried. Hence normalizeUnitName is not called here
// (its implicit .service semantics belong to service.set's write side).
func parseObserveUnit(name string) (string, error) {
	if name == "" || !unitNamePattern.MatchString(name) {
		return "", fmt.Errorf("invalid unit name: %q (仅允许单元名字符集)", name)
	}
	if !strings.HasSuffix(name, ".service") {
		return "", fmt.Errorf("service-observe 只观测 .service 单元, 收到 %q", name)
	}
	return name, nil // echoed verbatim: valid .service unit names are never rewritten
}

// cmdServiceObserve parses --unit, retrieves both properties in one systemctl call, and prints the observation document.
func cmdServiceObserve(args []string, stdout, stderr io.Writer) int {
	rest, unitArg, ok := extractFlag(args, "--unit", "--unit 需要跟随非空 <name> 参数", stdout, stderr)
	if !ok {
		return exitUsage
	}
	if len(rest) != 0 {
		return failUsage(stdout, stderr,
			fmt.Sprintf("service-observe 不接受位置参数: %s", strings.Join(rest, " ")))
	}
	unit, err := parseObserveUnit(unitArg)
	if err != nil {
		return failUsage(stdout, stderr, err.Error())
	}

	res := systemctlUser(context.Background(), "show", unit, "--property=ActiveState,UnitFileState")
	if res.Error != "" {
		// Process-level failure (cannot start 126 / timeout 124): this is not an answer about the unit, so exit 1.
		return failRuntime(stdout, stderr,
			fmt.Sprintf("service-observe 观测失败: %s", res.Error))
	}
	doc := serviceObserveDoc{
		Unit:          unit,
		ActiveState:   serviceObserveUnknown,
		UnitFileState: serviceObserveUnknown,
	}
	active, unitFile, complete := parseSystemctlShowProps(res.Stdout)
	if active != "" {
		v := active
		if !serviceObserveActiveStates[v] {
			v = serviceObserveUnknown
		}
		doc.ActiveState = v
		doc.Running = active == "active"
	}
	if unitFile != "" {
		doc.UnitFileState = unitFile
		doc.Enabled = serviceObserveEnabledStates[unitFile]
	}

	// A unit-level failure (non-zero rc or missing properties) is not an error:
	// known=false with exit 0, letting callers fail closed to the strictest tier.
	// A partial observation is more dangerous than none (it would read
	// "not enabled" as "not observed"), so known requires both dimensions.
	switch {
	case res.Returncode != 0:
		fmt.Fprintf(stderr, "daedalus-tx: service-observe: systemctl rc=%d: %s\n",
			res.Returncode, firstNonEmpty(res.Stderr, "无 stderr 输出"))
	case !complete:
		fmt.Fprintf(stderr, "daedalus-tx: service-observe: systemctl 输出缺 ActiveState/UnitFileState 字段, 按查不到处理\n")
	default:
		doc.Known = true
	}

	printJSON(stdout, doc)
	return exitOK
}

// parseSystemctlShowProps parses KEY=VALUE lines of `systemctl show --property=...`.
// complete requires both keys present with non-empty values: an empty value
// (a transient unit's UnitFileState) counts as unavailable.
func parseSystemctlShowProps(out string) (active, unitFile string, complete bool) {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "ActiveState="); ok {
			active = v
			continue
		}
		if v, ok := strings.CutPrefix(line, "UnitFileState="); ok {
			unitFile = v
		}
	}
	return active, unitFile, active != "" && unitFile != ""
}
