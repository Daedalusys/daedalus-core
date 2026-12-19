// gateway.go: MCP gateway for one patrol round of one machine.
//
// The gateway forwards the node's read-only tool surface verbatim to the AI client and accepts only
// one built-in tool, report_finding; the three hard finding checks (item_id in checklist, valid
// severity, evidence a verbatim substring of tool output) live here because the model is the only
// party able to fabricate conclusions. Handler() returns an http.Handler callers can wrap with
// middleware.
package patrol

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	agentv1 "github.com/Daedalusys/daedalus-sdk/proto/agent/v1"
	sdkversion "github.com/Daedalusys/daedalus-sdk/version"
)

const (
	// gatewayName is the implementation name reported in the MCP handshake so clients can identify it.
	gatewayName = "daedalus-patrol-gateway"
	// reportFindingTool is the gateway's only built-in tool: the model submits findings only through it.
	reportFindingTool = "report_finding"
	// maxToolNameLen is the MCP tool name limit; node ids and tool names are external input and cannot be assumed short.
	maxToolNameLen = 128
	// maxToolNameSuffix is the dedup sequence cap (2..max-1): a node exposing thousands of same-named tools is unrealistic.
	maxToolNameSuffix = 1000
)

// objectSchema is the fallback when the node gives no schema or a bad one: accept any arguments and let the plugin validate.
const objectSchema = `{"type":"object"}`

// falseHint gives an address to ToolAnnotations' *bool fields (the SDK exports no address helper).
var falseHint = false

// ErrNoRemoteTools means the node is reachable but exposes no remotely callable read-only tool:
// the policy allowlist is empty, or plugins do not advertise ReadOnlyHint. Such a node cannot check
// anything this round and must fail — reporting ok against an empty tool surface writes "not checked" as "healthy".
var ErrNoRemoteTools = errors.New("节点没有暴露任何可远程调用的只读工具")

// Fleet is the node call surface used by the gateway; fleet.ToolCaller satisfies it directly.
// Allow decisions (remote allowlist ∩ plugin-declared read-only) were already made on the node side.
type Fleet interface {
	ListTools(ctx context.Context, nodeID string) ([]agentv1.ToolDescriptor, error)
	CallTool(ctx context.Context, nodeID, pluginID, toolName, argumentsJSON string) (*agentv1.CallToolResponse, error)
}

// FindingSink collects this round's findings. Whether and how they are persisted is up to the caller.
//
// Concurrency contract: the gateway serializes Append calls (one write at a time), so implementations
// need no locking; but one sink cannot be shared across gateways — serialization holds only within one gateway.
type FindingSink interface {
	Append(finding Finding) error
}

// Gateway is the MCP service a patrol round exposes for one machine.
// Lifecycle: NewGateway → (SetToken) → Handler → Close; the evidence pool is in memory only.
type Gateway struct {
	nodeID string
	items  map[string]struct{}
	fleet  Fleet
	sink   FindingSink

	// token is set by SetToken before Handler; empty string means no check.
	token string

	mu       sync.Mutex
	records  []callRecord
	reported map[string]struct{}
	closed   bool

	// sinkMu guards only sink.Append: the evidence pool and dedup set use mu, and the two locks never nest.
	sinkMu sync.Mutex

	once     sync.Once
	server   *mcp.Server
	declared []agentv1.ToolDescriptor
	toolErr  error
	// exposed is the number of node tools actually exposed this round. It is the sole criterion for "is there an
	// observation surface": declared tools all filtered out (non-read-only, duplicate name, empty name) also mean zero tools.
	exposed int
}

// callRecord is one raw tool output the gateway handed to the client; evidence can only be a substring of one such record.
type callRecord struct {
	tool   string
	output string
	// ok means this call actually got a node response. Failed calls still enter the evidence pool
	// (the model may cite "tool failed"), but do not count as "observed this round" — zero successes means conclusions are fabricated.
	ok bool
}

// NewGateway assembles the gateway with this round's checklist: the checklist only validates item_id, not a tool allowlist.
func NewGateway(nodeID string, items []Item, fleet Fleet, sink FindingSink) *Gateway {
	ids := make(map[string]struct{}, len(items))
	for _, it := range items {
		ids[it.ID] = struct{}{}
	}
	return &Gateway{
		nodeID:   nodeID,
		items:    ids,
		fleet:    fleet,
		sink:     sink,
		reported: make(map[string]struct{}, len(items)),
	}
}

// SetToken sets this round's token and must be called before Handler. Empty string means no check and
// should only appear in tests or single-machine drills — the production listen surface belongs to the patrol binary.
func (g *Gateway) SetToken(token string) { g.token = token }

// CallCount returns the number of **successful** node tool calls this round. Zero successes means no
// observation: those "ok" conclusions are fabricated. Failed calls do not count — all tools broken
// or rejected means "called" is not "seen".
func (g *Gateway) CallCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, r := range g.records {
		if r.ok {
			n++
		}
	}
	return n
}

// RecordCall records a tool output for evidence verification: it must be the verbatim output the client saw.
func (g *Gateway) RecordCall(tool, output string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return
	}
	g.records = append(g.records, callRecord{tool: tool, output: output, ok: true})
}

// RecordFailure records a failed node call: its text enters the evidence pool but counts as no successful call.
func (g *Gateway) RecordFailure(tool, output string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return
	}
	g.records = append(g.records, callRecord{tool: tool, output: output})
}

// Prepare fetches the node tool list once (idempotent) and returns failure causes — an unreachable
// node is itself a finding; starting empty-handed would hide "this machine was not checked this round".
func (g *Gateway) Prepare() error {
	g.ensureServer()
	if g.toolErr != nil {
		return g.toolErr
	}
	if g.exposed == 0 {
		return fmt.Errorf("%w:节点 %s(策略白名单为空,或插件都没自报只读)",
			ErrNoRemoteTools, g.nodeID)
	}
	return nil
}

// Handler returns this round's MCP endpoint, wrapped in token middleware when a token is set.
func (g *Gateway) Handler() http.Handler {
	srv := g.ensureServer()
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	if g.token == "" {
		return h
	}
	return TokenAuth(h, g.token)
}

// Close seals the round (later calls error); listen surface and sessions belong to the caller's http.Server.
func (g *Gateway) Close() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.closed = true
	g.records = nil
	return nil
}

// TokenAuth requires this round's token on requests (X-Patrol-Token or Authorization: Bearer).
// Standalone middleware the patrol binary wraps when listening; tests can bypass it and hit Handler directly.
func TokenAuth(h http.Handler, token string) http.Handler {
	if token == "" {
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hasToken(r, token) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "missing or invalid patrol token", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func hasToken(r *http.Request, token string) bool {
	got := r.Header.Get("X-Patrol-Token")
	if got == "" {
		if v, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
			got = v
		}
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(token)) == 1
}

// reportInput is report_finding's input. The node is not an input: the gateway stamps the machine.
type reportInput struct {
	ItemID   string          `json:"item_id" jsonschema:"id of the checklist item this finding is about"`
	Status   string          `json:"status" jsonschema:"problem when something is wrong, ok when the item was checked and is fine"`
	Severity string          `json:"severity" jsonschema:"one of info, warning, critical"`
	Summary  string          `json:"summary" jsonschema:"one-line summary for the operator"`
	Evidence []evidenceInput `json:"evidence,omitempty" jsonschema:"tool outputs backing this finding"`
}

type evidenceInput struct {
	Tool       string `json:"tool" jsonschema:"tool name as exposed to you"`
	Input      string `json:"input,omitempty" jsonschema:"arguments you passed, as JSON text"`
	Output     string `json:"output" jsonschema:"verbatim substring of a tool output from this round"`
	ReturnCode int    `json:"returncode,omitempty" jsonschema:"tool return code if it reports one"`
}

// ensureServer builds the MCP server once: tool list, tool table and evidence pool share one lifecycle
// across mid-round client reconnects.
func (g *Gateway) ensureServer() *mcp.Server {
	g.once.Do(func() { g.server = g.buildServer() })
	return g.server
}

func (g *Gateway) buildServer() *mcp.Server {
	switch {
	case g.fleet == nil:
		g.toolErr = errors.New("网关未装配 Fleet,本轮没有节点工具")
	default:
		tools, err := g.fleet.ListTools(context.Background(), g.nodeID)
		switch {
		case err != nil:
			g.toolErr = fmt.Errorf("拉取节点 %s 的工具清单失败: %w", g.nodeID, err)
		case len(tools) == 0:
			g.toolErr = fmt.Errorf("%w:节点 %s(策略白名单为空,或插件都没自报只读)",
				ErrNoRemoteTools, g.nodeID)
		default:
			g.declared = tools
		}
	}

	srv := mcp.NewServer(&mcp.Implementation{Name: gatewayName, Version: sdkversion.Version}, nil)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        reportFindingTool,
		Description: "Report the finding for exactly one checklist item. Every evidence output must be a verbatim substring of a tool output returned in this round.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: &falseHint, OpenWorldHint: &falseHint},
	}, g.reportFinding)

	used := map[string]struct{}{reportFindingTool: {}}
	// Take an address by index, not the range value: proto messages hold mutexes (vet copylocks).
	for i := range g.declared {
		d := &g.declared[i]
		if d.ToolName == "" {
			continue
		}
		// Read-only was decided on the node side; but "ListTools returns only read-only tools" must hold
		// at the transport contract — if the node side regresses, core must not endorse write tools.
		// Self-check only, not a second source of truth: skipped tools could not be called anyway.
		if !d.ReadOnly {
			continue
		}
		exposed := uniqueToolName(g.toolPrefix(), d.PluginId, d.ToolName, used)
		if exposed == "" {
			continue
		}
		used[exposed] = struct{}{}
		g.exposed++
		srv.AddTool(&mcp.Tool{
			Name:        exposed,
			Description: fmt.Sprintf("Read-only tool %s.%s on node %s. %s", d.PluginId, d.ToolName, g.nodeID, d.Description),
			InputSchema: nodeInputSchema(d.InputSchemaJson),
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, DestructiveHint: &falseHint, OpenWorldHint: &falseHint},
		}, g.nodeToolHandler(exposed, d))
	}
	return srv
}

// reportFinding is the only write entry: invalid findings never reach the sink and the reason goes back to the model.
func (g *Gateway) reportFinding(_ context.Context, _ *mcp.CallToolRequest, in reportInput) (*mcp.CallToolResult, any, error) {
	if g.isClosed() {
		return errorResult("本轮巡检已结束,不再接收发现"), nil, nil
	}
	f := Finding{
		Node:     g.nodeID,
		ItemID:   in.ItemID,
		Status:   in.Status,
		Severity: in.Severity,
		// Summary enters an email bullet: multi-line text would split one finding into two. Flatten here
		// at the single write entry rather than only on the patrol-level finding path.
		Summary: oneLine(in.Summary),
	}
	for _, e := range in.Evidence {
		f.Evidence = append(f.Evidence, Evidence{Tool: e.Tool, Input: e.Input, Output: e.Output, ReturnCode: e.ReturnCode})
	}
	if err := g.checkFinding(f); err != nil {
		return errorResult(err.Error()), nil, nil
	}
	if err := g.commit(f); err != nil {
		return errorResult(err.Error()), nil, nil
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf("发现已记录: %s/%s", g.nodeID, f.ItemID)}},
	}, nil, nil
}

// checkFinding is the single implementation of the three hard checks, in fixed order: identity,
// severity, evidence. status has no allowlist: downstream treats every non-ok as "problem", so empty
// fail-closes to the alert side; a vocabulary here would force a choice when there is no conclusion.
func (g *Gateway) checkFinding(f Finding) error {
	if _, ok := g.items[f.ItemID]; !ok {
		return fmt.Errorf("item_id %q 不在本轮清单里(可选: %s)", f.ItemID, strings.Join(g.sortedItemIDs(), ", "))
	}
	if !validSeverity(f.Severity) {
		return fmt.Errorf("severity %q 不在 {%s, %s, %s} 里", f.Severity, SeverityInfo, SeverityWarning, SeverityCritical)
	}
	// "Problem" must carry evidence: an empty array is not "no objection", it abandons the burden of proof.
	// ok items may have zero evidence — they say "checked, no problem", there is no abnormal output to paste.
	if f.Status != StatusOK && len(f.Evidence) == 0 {
		return fmt.Errorf("status %q 的发现必须至少带一条 evidence:结论要有工具返回原文撑着", f.Status)
	}
	for i, ev := range f.Evidence {
		// A whitespace-only string is a substring of any text: not rejecting it separately makes "zero evidence can pass".
		if strings.TrimSpace(ev.Output) == "" {
			return fmt.Errorf("evidence[%d].output 为空:证据必须是工具返回的原文", i)
		}
		tools, names := g.recordedTools()
		if _, ok := tools[ev.Tool]; !ok {
			return fmt.Errorf("evidence[%d].tool %q 不是本轮调用过的工具(本轮记录过: %s)",
				i, ev.Tool, toolNames(names))
		}
		if !g.recorded(ev.Output) {
			return fmt.Errorf("evidence[%d].output 不是本轮任何一次工具返回的子串(本轮记录过: %s)",
				i, toolNames(names))
		}
	}
	return nil
}

// commit stores one finding per item per round, satisfying the downstream uniqueness invariant.
func (g *Gateway) commit(f Finding) error {
	if g.sink == nil {
		return errors.New("网关未装配发现收集器")
	}
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return errors.New("本轮巡检已结束,不再接收发现")
	}
	if _, dup := g.reported[f.ItemID]; dup {
		g.mu.Unlock()
		return fmt.Errorf("item_id %q 本轮已经报过:同一项一轮只能有一条发现", f.ItemID)
	}
	g.reported[f.ItemID] = struct{}{}
	g.mu.Unlock()

	// Serialization covers only Append: callers (whole-file read-modify-write) need no own lock,
	// and validation/dedup need not queue behind disk I/O.
	g.sinkMu.Lock()
	err := g.sink.Append(f)
	g.sinkMu.Unlock()
	if err != nil {
		// On collection failure drop the marker: this round can still succeed by re-reporting
		// instead of locking the item as "reported" forever.
		g.mu.Lock()
		delete(g.reported, f.ItemID)
		g.mu.Unlock()
		return fmt.Errorf("记录发现失败: %w", err)
	}
	return nil
}

// nodeToolHandler turns one MCP tool call into one node RPC. Failures always return IsError faithfully:
// flattening a failure into empty output would let the model judge from an empty result.
func (g *Gateway) nodeToolHandler(exposed string, d *agentv1.ToolDescriptor) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if g.isClosed() {
			return errorResult("本轮巡检已结束,不再调用节点工具"), nil
		}
		if g.fleet == nil {
			return errorResult("网关未装配 Fleet,无法调用节点工具"), nil
		}
		var args string
		if req.Params != nil {
			// Pass arguments verbatim: allowlist and path rules are judged by the node plugin; the gateway does no second-layer rewriting.
			args = string(req.Params.Arguments)
		}
		resp, err := g.fleet.CallTool(ctx, g.nodeID, d.PluginId, d.ToolName, args)

		fail := func(text string) (*mcp.CallToolResult, error) {
			g.RecordFailure(exposed, text)
			return errorResult(text), nil
		}
		switch {
		case err != nil:
			return fail(fmt.Sprintf("调用节点 %s 的工具 %s 失败: %v", g.nodeID, exposed, err))
		case resp == nil:
			return fail(fmt.Sprintf("节点 %s 的工具 %s 返回空结果(RPC 既无响应也无错误)", g.nodeID, exposed))
		case resp.GetIsError():
			detail := resp.GetErrorMessage()
			if detail == "" {
				detail = unwrapContentJSON(resp.GetContentJson())
			}
			if detail == "" {
				detail = "插件报告错误但没有给出原因"
			}
			return fail(fmt.Sprintf("节点 %s 的工具 %s 报告错误: %s", g.nodeID, exposed, detail))
		}
		text := unwrapContentJSON(resp.GetContentJson())
		g.RecordCall(exposed, text)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil
	}
}

// recorded reports whether some text is a substring of this round's tool outputs. Substring rather
// than equality: the model's paraphrase may wrap its own words around the verbatim quoted part.
func (g *Gateway) recorded(output string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, r := range g.records {
		if strings.Contains(r.output, output) {
			return true
		}
	}
	return false
}

// recordedTools returns the tool names recorded this round: the set validates evidence.tool, the slice is for error messages.
func (g *Gateway) recordedTools() (map[string]struct{}, []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	set := make(map[string]struct{}, len(g.records)*2)
	canonical := make(map[string]struct{}, len(g.records))
	for _, r := range g.records {
		canonical[r.tool] = struct{}{}
		set[r.tool] = struct{}{}
		// In session the model sees <server>_<tool>: asking it to strip the prefix earns only invalid
		// retries (4 per round on the lab run). Accept both spellings; attribution is the same tool.
		set[ActionName(aiServerName, r.tool)] = struct{}{}
	}
	return set, slices.Sorted(maps.Keys(canonical))
}

// toolNames renders even an empty set as a human sentence, so error messages are never blank.
func toolNames(names []string) string {
	if len(names) == 0 {
		return "(无,本轮还没调用过任何工具)"
	}
	return strings.Join(names, ", ")
}

func (g *Gateway) isClosed() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.closed
}

func (g *Gateway) sortedItemIDs() []string { return slices.Sorted(maps.Keys(g.items)) }

// toolPrefix is the node tool name prefix: the client only sees names, so the prefix is its only clue to "which machine".
func (g *Gateway) toolPrefix() string { return nodeToolPrefix(g.nodeID) }

// nodeToolPrefix squeezes a node id into a tool name prefix, using the same rule as gateway-exposed tools.
func nodeToolPrefix(nodeID string) string {
	var b strings.Builder
	for _, r := range nodeID {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "node"
	}
	return b.String()
}

// uniqueToolName handles same-named tools: add the plugin segment, then a sequence number if still
// clashing. Reserve suffix digits before joining, otherwise a full-length base truncates to itself each
// time; return "" on exhaustion to skip — dropping one tool beats two tools sharing one name.
func uniqueToolName(prefix, pluginID, toolName string, used map[string]struct{}) string {
	base := clipName(prefix + "_" + sanitizeName(toolName))
	if _, clash := used[base]; !clash {
		return base
	}
	base = clipName(prefix + "_" + sanitizeName(strings.ReplaceAll(pluginID, ".", "_")) + "_" + sanitizeName(toolName))
	if _, clash := used[base]; !clash {
		return base
	}
	for i := 2; i < maxToolNameSuffix; i++ {
		suffix := fmt.Sprintf("_%d", i)
		candidate := clipNameN(base, maxToolNameLen-len(suffix)) + suffix
		if _, clash := used[candidate]; !clash {
			return candidate
		}
	}
	return ""
}

// sanitizeName squeezes an identifier into the MCP tool name charset (letters, digits and _ - .).
func sanitizeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// clipName truncates to the MCP tool name limit. Truncation can still collide; callers' sequence suffix catches that.
func clipName(name string) string { return clipNameN(name, maxToolNameLen) }

// clipNameN truncates at the given limit; non-ASCII in names was already squeezed to "_", so it never splits a multi-byte character.
func clipNameN(name string, limit int) string {
	if len(name) <= limit {
		return name
	}
	return name[:limit]
}

// unwrapContentJSON unwraps the node's MCP content envelope into text the model can read.
//
// On the real link ContentJson is [{"type":"text","text":"..."}]: raw JSON shows escaped text, so real
// newlines the model copies are not its substrings. Concatenate only when all blocks are text; else return the envelope.
func unwrapContentJSON(contentJSON string) string {
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(contentJSON), &blocks); err != nil || len(blocks) == 0 {
		return contentJSON
	}
	var b strings.Builder
	for _, blk := range blocks {
		if blk.Type != "text" {
			return contentJSON
		}
		b.WriteString(blk.Text)
	}
	return b.String()
}

// nodeInputSchema uses the node's object schema, else falls back to an empty object (a bad schema must not stop the round).
func nodeInputSchema(raw string) any {
	if strings.TrimSpace(raw) == "" {
		return json.RawMessage(objectSchema)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return json.RawMessage(objectSchema)
	}
	if t, _ := m["type"].(string); t != "object" {
		return json.RawMessage(objectSchema)
	}
	return json.RawMessage(raw)
}

func errorResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}
