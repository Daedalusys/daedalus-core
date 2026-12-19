package main

// package_set.go -- package.set transaction adapter: snapshot types, boundary
// parsing, Propose snapshot reads, and Apply/Rollback paths (process helpers in
// package_set_exec.go, registration in adapter.go).
//
// Key invariants: desired_state is frozen to three values present|absent|latest
// (anything else rejected); the dnf history id does **not** live in
// packageSetBefore and crosses steps via sidecar (missing/read-failure/
// unparseable all fail closed without guessing the id); production call sites
// must go through the package-level function vars (dnfExecFn/readDnfHistoryIDFn/
// writeDnfHistorySidecarFn/rpmQueryFn/geteuid) rather than calling originals
// directly -- call sites use the var names from the start so test overrides
// take effect.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/Daedalusys/daedalus-core/internal/tx"
	"github.com/Daedalusys/daedalus-sdk/pkgquery"
)

// packageSetVerbs explicitly defines the frozen desired_state -> dnf subcommand
// mapping; desiredStateOK rejects missing keys.
var packageSetVerbs = map[string]string{
	"present": "install",
	"absent":  "remove",
	"latest":  "upgrade",
}

// The following function vars are mock injection seams: production calls them
// through the var names, and tests override them in _test.go then restore via
// defer/t.Cleanup.
var (
	dnfExecFn                = dnfExec
	readDnfHistoryIDFn       = readDnfHistoryID
	writeDnfHistorySidecarFn = writeDnfHistorySidecar
	rpmQueryFn               = rpmQuery
	dnfHistoryExistsFn       = dnfHistoryExists
)

// geteuid is the package-level var seam for os.Geteuid (a function cannot be
// mocked directly). The root gate always calls this var, never os.Geteuid.
var geteuid = os.Geteuid

// txIDCtxKey mirrors unitguard.go's unitDirCtxKey convention: a private empty
// struct key type (never a built-in type, preventing cross-package collisions).
// The Adapter interface and tx.Step six-key wire contract stay unchanged; tx-id
// reaches Apply/Rollback via ctx.
type txIDCtxKey struct{}

// withTxID attaches the transaction id to ctx. The only writers are
// cmdApply/cmdRollback in commands.go; an empty string returns ctx unchanged
// (same defense as withUnitDir -- callers never pass empty semantically, and an
// empty value counts as not passed, fail-closed on the read side).
func withTxID(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, txIDCtxKey{}, id)
}

// txIDFromCtx reads the transaction id passed through ctx; unset/empty ->
// ok=false. Apply's fail-closed gate (before any dnf side effect) and Rollback's
// sidecar lookup share this seam: if unreadable, never write a sidecar named by
// an empty txID and never run dnf first.
func txIDFromCtx(ctx context.Context) (string, bool) {
	id, ok := ctx.Value(txIDCtxKey{}).(string)
	if !ok || id == "" {
		return "", false
	}
	return id, true
}

// packageSetArgs is the wire shape of step args (v1 two-key schema, unknown keys rejected).
type packageSetArgs struct {
	Name         string `json:"name"`
	DesiredState string `json:"desired_state"`
}

// packageSetBefore is the Propose-time snapshot: installed is always present;
// version is empty and omitted (omitempty) when not installed. The obsolete dnf
// history id field must never live here -- the adapter cannot write back to
// step.BeforeState, and dnf history id crosses steps via the sidecar file.
type packageSetBefore struct {
	Name      string `json:"name"`
	Installed bool   `json:"installed"`
	Version   string `json:"version,omitempty"`
}

// packageSetAfter is the proposed target-state view: verb is the mapped dnf
// subcommand (install|remove|upgrade); guards reject off-table desired_state
// first, omitempty is only defensive.
type packageSetAfter struct {
	Name         string `json:"name"`
	DesiredState string `json:"desired_state"`
	Verb         string `json:"verb,omitempty"`
}

// packageSetAdapter is a stateless shell; all three lifecycle stages (Propose,
// Apply, Rollback) are implemented here.
type packageSetAdapter struct{}

// desiredStateOK reports whether state belongs to the v1 package.set desired_state set (membership check on packageSetVerbs; the set evolves only with the mapping table).
func desiredStateOK(state string) bool {
	_, ok := packageSetVerbs[state]
	return ok
}

// immutableNodeRejectMsg is the verbatim rejection string for immutable (bootc)
// nodes, shared by all three stages. The wording must name both why it is
// unavailable and the right channel -- acceptance probes check these words for
// a clear fail-closed rather than a traceback.
const immutableNodeRejectMsg = "package.set 在 immutable(bootc)节点上不可用:atomic 节点的包变更走 bootc upgrade(新部署 + bootc rollback);package kind 仅适用于 daedalus-agent 节点"

// immutableNode reports whether this node is managed by bootc/ostree: only the
// marker's existence matters, contents are not read. The path comes from
// bootcMarkerPath, never hardcoded here.
func immutableNode() bool {
	_, err := os.Stat(bootcMarkerPath)
	return err == nil
}

// rejectImmutableNode is the fail-closed gate shared by all three package.set
// stages: persistent dnf changes on an immutable node are meaningless (replaced
// by the next deployment); the right path is bootc upgrade + bootc rollback.
// Rejection must happen before any dnf/rpm side effect.
func rejectImmutableNode() error {
	if immutableNode() {
		return errors.New(immutableNodeRejectMsg)
	}
	return nil
}

// parsePackageSetArgs parses the boundary strictly (mirroring parseServiceSetArgs in service_set.go; DisallowUnknownFields rejects injected extra keys).
func parsePackageSetArgs(raw json.RawMessage) (packageSetArgs, error) {
	var in packageSetArgs
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return in, fmt.Errorf("invalid package.set args: %w", err)
	}
	if dec.More() {
		return in, errors.New(`invalid package.set args: JSON 文档后有尾随数据`)
	}
	// An empty name is **not** rejected here (sanitizePackageName rejects it as
	// "Invalid package name or pattern" -- the name gate has a single exit used
	// by apply/rollback too).
	if in.DesiredState == "" {
		return in, errors.New(`invalid package.set args: 缺 "desired_state" 字段`)
	}
	return in, nil
}

// sanitizePackageName is the sole package name gate: (1) charset validation
// uses pkgquery.IsValidPackageName (single source of truth, never an inlined
// allowlist regex copy); (2) post-checks are required -- the allowlist class
// permits `.`, so regex alone cannot block "a..b" path backtracking or ".hidden"
// file semantics; `/` and `\` are already outside the class, but ContainsAny
// still pins the path separator contract against future class loosening;
// (3) the set domain rejects wildcard * beyond the allowlist (see the in-function
// comment). Error strings match pkgquery.sanitizeQuery verbatim.
func sanitizePackageName(name string) error {
	if !pkgquery.IsValidPackageName(name) {
		return fmt.Errorf("Invalid package name or pattern: %s", name)
	}
	if strings.Contains(name, "..") || strings.HasPrefix(name, ".") || strings.ContainsAny(name, `/\`) {
		return fmt.Errorf("Invalid package name or pattern: %s", name)
	}
	// The query domain's charset includes wildcard * for dnf_query patterns;
	// package.set targets an exact package, and glob expansion means bulk
	// changes (violating v1 single-target semantics and trustworthy preview
	// sizing), so the set domain rejects * beyond the allowlist. Plus and colon
	// have no dnf expansion semantics and stay allowed.
	if strings.Contains(name, "*") {
		return fmt.Errorf("Invalid package name or pattern: %s", name)
	}
	return nil
}

// Propose (mirrors serviceSetAdapter.Propose): parse -> name gate ->
// desired_state gate -> rpm status query -> serialize both snapshots. Key
// difference from service.set: off-table desired_state is rejected during
// Propose (service.set accepts it and rejects in Apply) -- the package domain's
// v1 three values are closed, with no "propose then reject" interim semantics.
// Zero side effects throughout: no dnf, no file writes, no dnf history query, no
// root gate (that is Apply's job); all rejections happen before the rpm query,
// and an rpm query failure is raised truthfully rather than misreporting state.
func (packageSetAdapter) Propose(ctx context.Context, args json.RawMessage) (json.RawMessage, json.RawMessage, error) {
	in, err := parsePackageSetArgs(args)
	if err != nil {
		return nil, nil, err
	}
	if err := sanitizePackageName(in.Name); err != nil {
		return nil, nil, err
	}
	if !desiredStateOK(in.DesiredState) {
		return nil, nil, fmt.Errorf(`unknown desired_state %q (v1 支持 present|absent|latest)`, in.DesiredState)
	}
	// Immutable nodes are rejected already in Propose: the package kind targets
	// regular distributions, atomic package lifecycle belongs to bootc upgrade,
	// and the Propose rpm query should not run either.
	if err := rejectImmutableNode(); err != nil {
		return nil, nil, err
	}
	installed, version, err := rpmQueryFn(ctx, in.Name)
	if err != nil {
		return nil, nil, err
	}
	// before: version is empty when not installed and omitted via omitempty (the obsolete dnf history id never enters here; it crosses steps via the sidecar file).
	before, err := json.Marshal(packageSetBefore{Name: in.Name, Installed: installed, Version: version})
	if err != nil {
		return nil, nil, fmt.Errorf("序列化 before_state 失败: %w", err)
	}
	after, err := json.Marshal(packageSetAfter{Name: in.Name, DesiredState: in.DesiredState, Verb: packageSetVerbs[in.DesiredState]})
	if err != nil {
		return nil, nil, fmt.Errorf("序列化 after_state 失败: %w", err)
	}
	return before, after, nil
}

// Apply: re-validate all three (args/name/desired_state, defense in depth
// against a hand-edited log, each run independently) -> root gate -> txID pass-
// through gate (after euid, before direct dnf, so dnf never runs without txID)
// -> verb mapping -> direct dnf -> any failure capturing history or writing the
// sidecar fails Apply as a whole, preventing "Apply succeeded but Rollback
// unavailable". The two "rollback unavailable" error prefixes are pinned
// verbatim for the gate. A dnf failure passes through its OpResult unchanged
// (rc/Stdout/Stderr/Error) and never touches the sidecar path; on success
// Stdout/Stderr carry dnf output (same convention as service.set Apply).
func (packageSetAdapter) Apply(ctx context.Context, step tx.Step) tx.OpResult {
	in, err := parsePackageSetArgs(step.Args)
	if err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	if err := sanitizePackageName(in.Name); err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	if !desiredStateOK(in.DesiredState) {
		return tx.OpResult{Returncode: 1, Error: fmt.Sprintf(`unknown desired_state %q (v1 支持 present|absent|latest)`, in.DesiredState)}
	}
	// Defense in depth: a hand-edited journal can bypass Propose, so Apply
	// rechecks the immutable node before any dnf side effect.
	if err := rejectImmutableNode(); err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	// Root gate: dnf install/remove/upgrade are system-domain writes; v1 allows
	// only root via sudo through this channel, checked via the geteuid var
	// (injection contract for tests).
	if geteuid() != 0 {
		return tx.OpResult{Returncode: 1, Error: "package.set requires root (euid=0); re-run via sudo"}
	}
	// txID pass-through gate: the sidecar is named txID+step.Index; without it
	// rollback material has nowhere to go -- fail-closed before any dnf side
	// effect, error string pinned verbatim.
	txID, ok := txIDFromCtx(ctx)
	if !ok {
		return tx.OpResult{Returncode: 1, Error: "rollback unavailable: tx id 未透传"}
	}
	// The third re-validation (desiredStateOK) already rejected off-table values
	// above; this map lookup is defensive backup.
	verb, ok := packageSetVerbs[in.DesiredState]
	if !ok {
		return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("unknown desired_state %q", in.DesiredState)}
	}
	res := dnfExecFn(ctx, verb, "-y", in.Name)
	if res.Returncode != 0 {
		return res
	}
	// Pass the actual verb and package name: history capture correlates the last
	// Command line column to confirm it is our transaction; another transaction
	// committed in the race window is judged untrusted and fails closed.
	historyID, err := readDnfHistoryIDFn(ctx, verb, in.Name)
	if err != nil {
		res.Returncode = 1
		res.Error = fmt.Sprintf("rollback unavailable: dnf history cannot be captured: %v", err)
		return res
	}
	// Writing the sidecar is required for Apply success: a write failure must
	// never be swallowed into success -- Rollback locates history solely via this file.
	if err := writeDnfHistorySidecarFn(txID, step.Index, historyID); err != nil {
		res.Returncode = 1
		res.Error = fmt.Sprintf("rollback unavailable: dnf history sidecar write failed: %v", err)
		return res
	}
	return res
}

// Rollback: re-validate all three -> root gate -> txID pass-through gate (same
// verbatim string as Apply) -> sidecar read gate -> dnf history probe branch.
// Missing/unreadable sidecar is strict fail-closed: no probe, no fallback, never
// guess the history id; when history was purged, branch best-effort by
// desired_state: present/latest -> remove fallback; absent -> **strict error
// with zero dnf calls** (dnf remove on an absent package is a no-op and would
// falsely report success, while dnf install needs version info), forcing manual
// handling.
// Pure consumer contract: no sidecar writes, no BeforeState write-back, no
// history rebuilds; undo/fallback dnf results pass through unchanged (rc!=0 is
// failure, never swallowed). The sidecar read gate must precede probing (order
// is contract). Diagnostics go to OpResult.Stderr; Error stays verbatim.
func (packageSetAdapter) Rollback(ctx context.Context, step tx.Step) tx.OpResult {
	in, err := parsePackageSetArgs(step.Args)
	if err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	if err := sanitizePackageName(in.Name); err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	if !desiredStateOK(in.DesiredState) {
		return tx.OpResult{Returncode: 1, Error: fmt.Sprintf(`unknown desired_state %q (v1 支持 present|absent|latest)`, in.DesiredState)}
	}
	// Same defense in depth as Apply: dnf history undo cannot alter a bootc
	// deployment either, so no dnf action may occur.
	if err := rejectImmutableNode(); err != nil {
		return tx.OpResult{Returncode: 1, Error: err.Error()}
	}
	if geteuid() != 0 {
		return tx.OpResult{Returncode: 1, Error: "package.set requires root (euid=0); re-run via sudo"}
	}
	txID, ok := txIDFromCtx(ctx)
	if !ok {
		return tx.OpResult{Returncode: 1, Error: "rollback unavailable: tx id 未透传"}
	}
	// Sidecar read gate: this file is a required artifact of successful Apply;
	// missing means no rollback material -- stop here, no dnf action may follow.
	historyID, err := readDnfHistorySidecar(txID, step.Index)
	if err != nil {
		return tx.OpResult{Returncode: 1, Error: "rollback 缺少 dnf history id（sidecar 不存在或不可读）", Stderr: err.Error()}
	}
	exists, err := dnfHistoryExistsFn(ctx, historyID)
	if err != nil {
		// Unreliable probe: existence unknown, so do not touch dnf; fail-closed raise.
		return tx.OpResult{Returncode: 1, Error: fmt.Sprintf("回滚前置探测失败（dnf history 状态未知）: %v", err)}
	}
	if exists {
		return dnfExecFn(ctx, "history", "undo", "-y", strconv.FormatInt(historyID, 10))
	}
	switch in.DesiredState {
	case "present", "latest":
		// install/upgrade path fallback: remove what was installed to return to absent.
		res := dnfExecFn(ctx, "remove", "-y", in.Name)
		if res.Returncode != 0 {
			res.Error = fmt.Sprintf("rollback 依赖的 dnf history 已清理（id=%d），且 remove 兜底失败：%s", historyID, firstNonEmpty(res.Stderr, res.Error))
		}
		return res
	default:
		// absent (and any theoretical off-table value; desiredStateOK already
		// blocks it, but the double guard still fails closed): strict irreversible
		// error with zero dnf calls.
		return tx.OpResult{Returncode: 1, Error: "rollback 不可逆：desired_state=absent 的 rollback 在 dnf history 清理后无可靠回滚手段（dnf remove 对已 absent 包是空操作会误报 success，dnf install 又需要版本信息；强制要求人工处理）"}
	}
}
