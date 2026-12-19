package patrol_test

// This file pins the gateway's trust core: the three hard checks on report_finding (item_id in
// checklist, valid severity, evidence is a substring of tool output) and faithful error reporting
// for failed node tool calls. All assertions go through a real MCP client and Streamable HTTP
// connection, never by calling handler internals directly — checks that exist only in unit tests
// leave the production path unpinned.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	agentv1 "github.com/Daedalusys/daedalus-sdk/proto/agent/v1"

	"github.com/Daedalusys/daedalus-core/internal/fleet"
	"github.com/Daedalusys/daedalus-core/internal/patrol"
)

// Compile-time pin for the wiring seam: the patrol binary hands *fleet.ToolCaller straight to the gateway with no adapter layer.
var _ patrol.Fleet = (*fleet.ToolCaller)(nil)

const testNode = "lab-a"

// shellToolDesc builds a node-declared read-only tool; on the real link "allowlist ∩ ReadOnlyHint"
// is decided on the node side and the gateway takes it as given, so the fixture must also carry
// ReadOnly to match semantics.
func shellToolDesc() agentv1.ToolDescriptor {
	return agentv1.ToolDescriptor{
		PluginId:        "daedalus.shell",
		ToolName:        "shell_exec",
		Description:     "run an allowed command",
		InputSchemaJson: `{"type":"object","properties":{"command":{"type":"string"}}}`,
		ReadOnly:        true,
	}
}

// testItems is this round's checklist; three items with distinct ids make it reusable across the severity table-driven test on one gateway.
var testItems = []patrol.Item{
	{ID: "disk-health", Prompt: "看根分区余量", Severity: patrol.SeverityWarning},
	{ID: "service-failed", Prompt: "看失败的单元", Severity: patrol.SeverityWarning},
	{ID: "kernel-panic", Prompt: "看内核报错", Severity: patrol.SeverityCritical},
}

type fakeCall struct {
	nodeID, pluginID, toolName, arguments string
}

// fakeFleet records each call's arguments so tests can assert "arguments pass through verbatim".
type fakeFleet struct {
	mu      sync.Mutex
	tools   []agentv1.ToolDescriptor
	listErr error
	resp    *agentv1.CallToolResponse
	callErr error
	calls   []fakeCall
}

func (f *fakeFleet) ListTools(_ context.Context, _ string) ([]agentv1.ToolDescriptor, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.tools, nil
}

func (f *fakeFleet) CallTool(_ context.Context, nodeID, pluginID, toolName, arguments string) (*agentv1.CallToolResponse, error) {
	f.mu.Lock()
	f.calls = append(f.calls, fakeCall{nodeID: nodeID, pluginID: pluginID, toolName: toolName, arguments: arguments})
	f.mu.Unlock()
	if f.callErr != nil {
		return nil, f.callErr
	}
	return f.resp, nil
}

func (f *fakeFleet) lastCall(t *testing.T) fakeCall {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		t.Fatal("节点一次都没被调用")
	}
	return f.calls[len(f.calls)-1]
}

// memSink is the finding collector; "no new finding" is the only meaningful assertion when a hard check fails.
// delay widens the window where two Appends write concurrently; maxParallel is the probe for the gateway's serialization contract.
type memSink struct {
	mu       sync.Mutex
	findings []patrol.Finding
	err      error

	callsMu     sync.Mutex
	inFlight    int
	maxInFlight int
	delay       time.Duration
}

func (s *memSink) Append(f patrol.Finding) error {
	s.callsMu.Lock()
	s.inFlight++
	if s.inFlight > s.maxInFlight {
		s.maxInFlight = s.inFlight
	}
	s.callsMu.Unlock()
	defer func() {
		s.callsMu.Lock()
		s.inFlight--
		s.callsMu.Unlock()
	}()
	if s.delay > 0 {
		time.Sleep(s.delay)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.findings = append(s.findings, f)
	return nil
}

func (s *memSink) maxParallel() int {
	s.callsMu.Lock()
	defer s.callsMu.Unlock()
	return s.maxInFlight
}

func (s *memSink) setErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

func (s *memSink) all() []patrol.Finding {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]patrol.Finding(nil), s.findings...)
}

// newGateway assembles the gateway and closes it at test cleanup.
func newGateway(t *testing.T, items []patrol.Item, f *fakeFleet, sink *memSink) *patrol.Gateway {
	t.Helper()
	g := patrol.NewGateway(testNode, items, f, sink)
	t.Cleanup(func() { _ = g.Close() })
	return g
}

// connect attaches to the gateway's Streamable HTTP endpoint with a real MCP client.
func connect(t *testing.T, h http.Handler) *mcp.ClientSession {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)

	session, err := mcp.NewClient(&mcp.Implementation{Name: "patrol-test", Version: "0"}, nil).
		Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint:             srv.URL,
			HTTPClient:           srv.Client(),
			DisableStandaloneSSE: true,
			MaxRetries:           -1,
		}, nil)
	if err != nil {
		t.Fatalf("连接网关失败: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func callTool(t *testing.T, s *mcp.ClientSession, name string, args any) *mcp.CallToolResult {
	t.Helper()
	res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("调用 %s 失败(协议层): %v", name, err)
	}
	return res
}

func resultText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

// reportArgs builds report_finding arguments; evidence outputs come from the caller, and the tool
// name defaults to "shell_exec" recorded manually by the test.
func reportArgs(itemID, severity string, outputs ...string) map[string]any {
	return reportArgsForTool("shell_exec", itemID, severity, outputs...)
}

func reportArgsForTool(tool, itemID, severity string, outputs ...string) map[string]any {
	evidence := make([]map[string]any, 0, len(outputs))
	for _, out := range outputs {
		evidence = append(evidence, map[string]any{
			"tool":       tool,
			"input":      `{"command":"df -h"}`,
			"output":     out,
			"returncode": 0,
		})
	}
	return map[string]any{
		"item_id":  itemID,
		"status":   patrol.StatusProblem,
		"severity": severity,
		"summary":  "根分区余量偏低",
		"evidence": evidence,
	}
}

func TestGateway_ReportFinding_RejectsUnknownItemID(t *testing.T) {
	sink := &memSink{}
	g := newGateway(t, testItems, &fakeFleet{}, sink)
	s := connect(t, g.Handler())
	g.RecordCall("shell_exec", "df -h\n")

	res := callTool(t, s, "report_finding", reportArgs("not-in-checklist", patrol.SeverityWarning, "df -h"))

	if !res.IsError {
		t.Fatalf("清单外的 item_id 必须被拒,实际放行:%s", resultText(t, res))
	}
	if got := len(sink.all()); got != 0 {
		t.Fatalf("被拒的发现不能进 sink,实际进了 %d 条", got)
	}
}

func TestGateway_ReportFinding_RejectsFabricatedEvidence(t *testing.T) {
	sink := &memSink{}
	g := newGateway(t, testItems, &fakeFleet{}, sink)
	s := connect(t, g.Handler())
	g.RecordCall("shell_exec", "df -h\nFilesystem Size Used Avail Use%\n/dev/vda1 40G 3G 35G 9% /\n")

	res := callTool(t, s, "report_finding",
		reportArgs("disk-health", patrol.SeverityWarning, "/dev/vda1 已用 97%,随时写满"))

	if !res.IsError {
		t.Fatalf("工具从未返回过的证据必须被拒,实际放行:%s", resultText(t, res))
	}
	if got := len(sink.all()); got != 0 {
		t.Fatalf("证据伪造的发现不能进 sink,实际进了 %d 条", got)
	}
}

func TestGateway_ReportFinding_AcceptsRealEvidence(t *testing.T) {
	sink := &memSink{}
	g := newGateway(t, testItems, &fakeFleet{}, sink)
	s := connect(t, g.Handler())
	g.RecordCall("shell_exec", "df -h\nFilesystem Size Used Avail Use%\n/dev/vda1 40G 3G 35G 9% /\n")

	res := callTool(t, s, "report_finding",
		reportArgs("disk-health", patrol.SeverityWarning, "/dev/vda1 40G 3G 35G 9% /"))

	if res.IsError {
		t.Fatalf("原文子串必须放行,实际被拒:%s", resultText(t, res))
	}
	got := sink.all()
	if len(got) != 1 {
		t.Fatalf("期望 sink 收到 1 条发现,实际 %d 条", len(got))
	}
	f := got[0]
	// The node is stamped by the gateway: the model reports only the checklist item and cannot name the machine itself.
	if f.Node != testNode || f.ItemID != "disk-health" || f.Severity != patrol.SeverityWarning {
		t.Fatalf("落库的发现身份不对: %+v", f)
	}
	if len(f.Evidence) != 1 || f.Evidence[0].Output != "/dev/vda1 40G 3G 35G 9% /" {
		t.Fatalf("证据原文没保住: %+v", f.Evidence)
	}
}

// Summaries are spliced into one bullet per finding in email: multi-line text from the model must be
// flattened or one finding splits into two. Evidence is unaffected — evidence must be verbatim.
func TestGateway_ReportFinding_FlattensMultilineSummary(t *testing.T) {
	sink := &memSink{}
	g := newGateway(t, testItems, &fakeFleet{}, sink)
	s := connect(t, g.Handler())
	g.RecordCall("shell_exec", "df -h\n/dev/vda1 40G 3G 35G 9% /\n")

	args := reportArgs("disk-health", patrol.SeverityWarning, "/dev/vda1 40G 3G 35G 9% /")
	args["summary"] = "根分区余量偏低\n建议清理 /var/log"
	if res := callTool(t, s, "report_finding", args); res.IsError {
		t.Fatalf("多行摘要不该被拒,实际被拒:%s", resultText(t, res))
	}
	got := sink.all()
	if len(got) != 1 {
		t.Fatalf("期望 sink 收到 1 条发现,实际 %d 条", len(got))
	}
	if strings.ContainsAny(got[0].Summary, "\n\r") {
		t.Fatalf("摘要必须压成单行,实际:%q", got[0].Summary)
	}
	if !strings.Contains(got[0].Summary, "建议清理") {
		t.Fatalf("压平不能丢内容,实际:%q", got[0].Summary)
	}
	if got[0].Evidence[0].Output != "/dev/vda1 40G 3G 35G 9% /" {
		t.Fatalf("证据必须逐字原文,实际:%q", got[0].Evidence[0].Output)
	}
}

func TestGateway_ReportFinding_SeverityWhitelist(t *testing.T) {
	sink := &memSink{}
	g := newGateway(t, testItems, &fakeFleet{}, sink)
	s := connect(t, g.Handler())
	g.RecordCall("shell_exec", "systemctl --failed\n0 loaded units listed.\n")

	bad := callTool(t, s, "report_finding",
		reportArgs("disk-health", "fatal", "systemctl --failed"))
	if !bad.IsError {
		t.Fatalf("表外 severity 必须被拒,实际放行:%s", resultText(t, bad))
	}

	for i, sev := range []string{patrol.SeverityInfo, patrol.SeverityWarning, patrol.SeverityCritical} {
		res := callTool(t, s, "report_finding",
			reportArgs(testItems[i].ID, sev, "0 loaded units listed."))
		if res.IsError {
			t.Fatalf("合法 severity %q 必须放行,实际被拒:%s", sev, resultText(t, res))
		}
	}
	if got := len(sink.all()); got != 3 {
		t.Fatalf("期望 3 条合法发现进 sink,实际 %d 条", got)
	}
}

// No more calls accepted after Close: a late call during teardown must not write into evidence and findings already delivered.
func TestGateway_ClosedGatewayRejectsCalls(t *testing.T) {
	f := &fakeFleet{
		tools: []agentv1.ToolDescriptor{shellToolDesc()},
		resp:  &agentv1.CallToolResponse{ContentJson: "df -h\n"},
	}
	sink := &memSink{}
	g := newGateway(t, testItems, f, sink)
	s := connect(t, g.Handler())
	g.RecordCall("shell_exec", "df -h\n")

	if err := g.Close(); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}

	if res := callTool(t, s, "lab_a_shell_exec", rawJSON(`{"command":"df -h"}`)); !res.IsError {
		t.Fatalf("关闭后的节点调用必须被拒:%s", resultText(t, res))
	}
	if res := callTool(t, s, "report_finding", reportArgs("disk-health", patrol.SeverityWarning, "df -h")); !res.IsError {
		t.Fatalf("关闭后的发现必须被拒:%s", resultText(t, res))
	}
	if got := len(sink.all()); got != 0 {
		t.Fatalf("关闭后不能写 sink,实际写了 %d 条", got)
	}
}

// One finding per item per round: the findings file's uniqueness invariant must not be broken by reporting twice.
func TestGateway_ReportFinding_RejectsDuplicateItem(t *testing.T) {
	sink := &memSink{}
	g := newGateway(t, testItems, &fakeFleet{}, sink)
	s := connect(t, g.Handler())
	g.RecordCall("shell_exec", "df -h\n")

	if res := callTool(t, s, "report_finding", reportArgs("disk-health", patrol.SeverityWarning, "df -h")); res.IsError {
		t.Fatalf("第一条发现应当放行:%s", resultText(t, res))
	}
	res := callTool(t, s, "report_finding", reportArgs("disk-health", patrol.SeverityCritical, "df -h"))
	if !res.IsError {
		t.Fatalf("同一项的第二条发现必须被拒,实际放行:%s", resultText(t, res))
	}
	if got := len(sink.all()); got != 1 {
		t.Fatalf("期望 sink 里只有 1 条,实际 %d 条", got)
	}
}

// A collector write failure must not lock the item as "reported": re-reporting this round must still work.
func TestGateway_ReportFinding_SinkFailureAllowsRetry(t *testing.T) {
	sink := &memSink{err: errors.New("磁盘写满")}
	g := newGateway(t, testItems, &fakeFleet{}, sink)
	s := connect(t, g.Handler())
	g.RecordCall("shell_exec", "df -h\n")

	bad := callTool(t, s, "report_finding", reportArgs("disk-health", patrol.SeverityWarning, "df -h"))
	if !bad.IsError {
		t.Fatalf("收集器失败必须回报错误:%s", resultText(t, bad))
	}
	if got := len(sink.all()); got != 0 {
		t.Fatalf("收集器失败时 sink 里不该有东西,实际 %d 条", got)
	}

	sink.setErr(nil)
	res := callTool(t, s, "report_finding", reportArgs("disk-health", patrol.SeverityWarning, "df -h"))
	if res.IsError {
		t.Fatalf("收集器恢复后重报应当成功:%s", resultText(t, res))
	}
	if got := len(sink.all()); got != 1 {
		t.Fatalf("期望 1 条发现,实际 %d 条", got)
	}
}

// Empty strings and whitespace are substrings of any text — not rejecting them separately makes "zero evidence can pass" a backdoor.
func TestGateway_ReportFinding_RejectsBlankEvidenceOutput(t *testing.T) {
	for _, blank := range []string{"", " \t ", "\n"} {
		sink := &memSink{}
		g := newGateway(t, testItems, &fakeFleet{}, sink)
		s := connect(t, g.Handler())
		// The records really contain these whitespace chars: substring matching would let them through, only TrimSpace stops them.
		g.RecordCall("shell_exec", "df -h\n \t \n")

		res := callTool(t, s, "report_finding", reportArgs("disk-health", patrol.SeverityWarning, blank))
		if !res.IsError {
			t.Fatalf("空白证据 %q 必须被拒,实际放行:%s", blank, resultText(t, res))
		}
		if got := len(sink.all()); got != 0 {
			t.Fatalf("空白证据 %q 的发现不能进 sink,实际进了 %d 条", blank, got)
		}
	}
}

// evidence.tool is self-reported by the model; without checking it, text from "another tool" could be attached to this conclusion.
func TestGateway_ReportFinding_RejectsUnrecordedTool(t *testing.T) {
	sink := &memSink{}
	g := newGateway(t, testItems, &fakeFleet{}, sink)
	s := connect(t, g.Handler())
	g.RecordCall("shell_exec", "df -h\n")

	res := callTool(t, s, "report_finding",
		reportArgsForTool("never_called", "disk-health", patrol.SeverityWarning, "df -h"))
	if !res.IsError {
		t.Fatalf("没调用过的工具名必须被拒,实际放行:%s", resultText(t, res))
	}
	if got := len(sink.all()); got != 0 {
		t.Fatalf("工具名不实的发现不能进 sink,实际进了 %d 条", got)
	}
}

// Clients display gateway tools as <server>_<gateway name>, so the model copying that name is the most natural spelling;
// accepting only the gateway name wastes retries every round (4 per round on the lab run), so both spellings must be accepted.
func TestGateway_ReportFinding_AcceptsClientVisibleToolName(t *testing.T) {
	sink := &memSink{}
	g := newGateway(t, testItems, &fakeFleet{}, sink)
	s := connect(t, g.Handler())
	g.RecordCall("shell_exec", "df -h\n")

	visible := patrol.ActionName("patrol-node", "shell_exec")
	res := callTool(t, s, "report_finding",
		reportArgsForTool(visible, "disk-health", patrol.SeverityWarning, "df -h"))
	if res.IsError {
		t.Fatalf("客户端可见的工具名 %q 应当被接受,实际被拒:%s", visible, resultText(t, res))
	}
	if got := len(sink.all()); got != 1 {
		t.Fatalf("带证据的发现应进 sink,实际进了 %d 条", got)
	}
}

// "Problem" without evidence is an alarm out of thin air: an empty array is not "no objection", it empties the burden of proof.
func TestGateway_ReportFinding_RejectsProblemWithoutEvidence(t *testing.T) {
	sink := &memSink{}
	g := newGateway(t, testItems, &fakeFleet{}, sink)
	s := connect(t, g.Handler())

	res := callTool(t, s, "report_finding", reportArgs("disk-health", patrol.SeverityCritical))
	if !res.IsError {
		t.Fatalf("problem 发现不带证据必须被拒,实际放行:%s", resultText(t, res))
	}
	if got := len(sink.all()); got != 0 {
		t.Fatalf("无证据的 problem 不能进 sink,实际进了 %d 条", got)
	}
}

func TestGateway_ReportFinding_AllowsOKWithoutEvidence(t *testing.T) {
	sink := &memSink{}
	g := newGateway(t, testItems, &fakeFleet{}, sink)
	s := connect(t, g.Handler())

	args := reportArgs("disk-health", patrol.SeverityInfo)
	args["status"] = patrol.StatusOK
	res := callTool(t, s, "report_finding", args)
	if res.IsError {
		t.Fatalf("ok 项允许零证据(本来就没有异常输出可贴),实际被拒:%s", resultText(t, res))
	}
	if got := len(sink.all()); got != 1 {
		t.Fatalf("期望 1 条发现,实际 %d 条", got)
	}
}

func TestGateway_NodeToolExposedAndArgumentsPassThrough(t *testing.T) {
	sink := &memSink{}
	f := &fakeFleet{
		tools: []agentv1.ToolDescriptor{shellToolDesc()},
		resp:  &agentv1.CallToolResponse{ContentJson: "df -h\n/dev/vda1 40G 3G 35G 9% /\n", AuditSeq: 7},
	}
	g := newGateway(t, testItems, f, sink)
	s := connect(t, g.Handler())

	var names []string
	for tool, err := range s.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatalf("拉工具清单失败: %v", err)
		}
		names = append(names, tool.Name)
	}
	if !slicesContains(names, "report_finding") || !slicesContains(names, "lab_a_shell_exec") {
		t.Fatalf("工具清单缺项: %v", names)
	}

	args := `{"command":"df -h"}`
	res := callTool(t, s, "lab_a_shell_exec", rawJSON(args))
	if res.IsError {
		t.Fatalf("节点调用应当成功:%s", resultText(t, res))
	}
	if got := resultText(t, res); !strings.Contains(got, "/dev/vda1") {
		t.Fatalf("节点返回原文没传回客户端: %q", got)
	}
	if call := f.lastCall(t); call.arguments != args || call.pluginID != "daedalus.shell" || call.toolName != "shell_exec" {
		t.Fatalf("参数没有原样透传: %+v", call)
	}

	// A real call's output also enters the evidence pool: the model can cite the text it just saw (using the exposed tool name).
	report := callTool(t, s, "report_finding",
		reportArgsForTool("lab_a_shell_exec", "disk-health", patrol.SeverityWarning, "/dev/vda1 40G 3G 35G 9%"))
	if report.IsError {
		t.Fatalf("引用节点原文证据必须放行:%s", resultText(t, report))
	}
}

// On the real link ContentJson is an MCP content envelope; the gateway must hand back the unwrapped
// text, otherwise the real newlines the model copies are not a substring of the envelope JSON (wrongly
// rejected), and the mail would paste escaped \n text.
func TestGateway_NodeToolUnwrapsContentEnvelope(t *testing.T) {
	const inner = "df -h\nFilesystem Size Used Avail Use%\n/dev/vda1 40G 3G 35G 9% /\n"
	envelope, err := json.Marshal([]map[string]string{
		{"type": "text", "text": inner},
		{"type": "text", "text": "(exit 0)\n"},
	})
	if err != nil {
		t.Fatalf("拼信封失败: %v", err)
	}
	sink := &memSink{}
	f := &fakeFleet{
		tools: []agentv1.ToolDescriptor{shellToolDesc()},
		resp:  &agentv1.CallToolResponse{ContentJson: string(envelope)},
	}
	g := newGateway(t, testItems, f, sink)
	s := connect(t, g.Handler())

	res := callTool(t, s, "lab_a_shell_exec", rawJSON(`{"command":"df -h"}`))
	if res.IsError {
		t.Fatalf("节点调用应当成功:%s", resultText(t, res))
	}
	if got, want := resultText(t, res), inner+"(exit 0)\n"; got != want {
		t.Fatalf("模型应当看到解包后的原文\n got=%q\nwant=%q", got, want)
	}

	// Evidence uses the multi-line text with real newlines (not JSON-escaped form) and must pass.
	line := "/dev/vda1 40G 3G 35G 9% /"
	report := callTool(t, s, "report_finding",
		reportArgsForTool("lab_a_shell_exec", "disk-health", patrol.SeverityWarning, line))
	if report.IsError {
		t.Fatalf("引用解包后的原文必须放行:%s", resultText(t, report))
	}
	finding := sink.all()[0]
	if got := finding.Evidence[0].Output; got != line {
		t.Fatalf("落库的证据应当是解包后的原文,实际 %q", got)
	}
}

// Two concurrent reports for different items must both reach the sink: the gateway owns sink serialization (implementations should not lock).
func TestGateway_ConcurrentReportsBothRecorded(t *testing.T) {
	sink := &memSink{delay: 20 * time.Millisecond}
	g := newGateway(t, testItems, &fakeFleet{}, sink)
	s := connect(t, g.Handler())
	g.RecordCall("shell_exec", "df -h\n")

	resCh := make(chan *mcp.CallToolResult, 2)
	callErr := make(chan error, 2)
	var wg sync.WaitGroup
	for _, item := range []string{"disk-health", "service-failed"} {
		wg.Add(1)
		go func(item string) {
			defer wg.Done()
			res, err := s.CallTool(context.Background(), &mcp.CallToolParams{
				Name:      "report_finding",
				Arguments: reportArgs(item, patrol.SeverityWarning, "df -h"),
			})
			if err != nil {
				callErr <- err
				return
			}
			resCh <- res
		}(item)
	}
	wg.Wait()
	close(resCh)
	close(callErr)

	for err := range callErr {
		t.Fatalf("并发调用在协议层失败: %v", err)
	}
	for res := range resCh {
		if res.IsError {
			t.Fatalf("并发报告不该有一条被拒:%s", resultText(t, res))
		}
	}
	if got := len(sink.all()); got != 2 {
		t.Fatalf("期望 sink 收到 2 条发现,实际 %d 条", got)
	}
	if got := sink.maxParallel(); got != 1 {
		t.Fatalf("sink.Append 被并发调用了(%d 条同时在写):网关必须串行化,实现方不该自己加锁", got)
	}
}

// Same-named full-length tool names must converge during dedup: truncation must not return the same name (otherwise the sequence loop never ends).
func TestGateway_DuplicateToolNamesDoNotHang(t *testing.T) {
	// Plugin id and tool name share the same prefix: after both base truncations collide, the sequence branch must fire.
	longTool := func() agentv1.ToolDescriptor {
		return agentv1.ToolDescriptor{
			PluginId:        strings.Repeat("t", 10),
			ToolName:        strings.Repeat("t", 40),
			InputSchemaJson: `{"type":"object"}`,
			ReadOnly:        true,
		}
	}
	f := &fakeFleet{tools: []agentv1.ToolDescriptor{longTool(), longTool()}}
	g := patrol.NewGateway(strings.Repeat("n", 120), testItems, f, &memSink{})
	t.Cleanup(func() { _ = g.Close() })

	done := make(chan error, 1)
	go func() { done <- g.Prepare() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Prepare 失败: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("工具名去重没有收敛:满长名字下疑似死循环")
	}
}

func TestGateway_NodeToolRPCCallErrorIsReportedAsError(t *testing.T) {
	f := &fakeFleet{
		tools:   []agentv1.ToolDescriptor{shellToolDesc()},
		callErr: errors.New("节点 lab-a 未注册"),
	}
	g := newGateway(t, testItems, f, &memSink{})
	s := connect(t, g.Handler())

	res := callTool(t, s, "lab_a_shell_exec", rawJSON(`{"command":"df -h"}`))
	if !res.IsError {
		t.Fatalf("RPC 失败不能伪装成成功:%s", resultText(t, res))
	}
	if got := resultText(t, res); !strings.Contains(got, "未注册") {
		t.Fatalf("失败原因必须写进内容: %q", got)
	}
}

func TestGateway_NodeToolBusinessErrorIsReportedAsError(t *testing.T) {
	f := &fakeFleet{
		tools: []agentv1.ToolDescriptor{shellToolDesc()},
		resp:  &agentv1.CallToolResponse{IsError: true, ErrorMessage: "command not allowed: rm -rf /"},
	}
	g := newGateway(t, testItems, f, &memSink{})
	s := connect(t, g.Handler())

	res := callTool(t, s, "lab_a_shell_exec", rawJSON(`{"command":"rm -rf /"}`))
	if !res.IsError {
		t.Fatalf("插件业务错误不能伪装成成功:%s", resultText(t, res))
	}
	if got := resultText(t, res); !strings.Contains(got, "command not allowed") {
		t.Fatalf("业务错误原因必须写进内容: %q", got)
	}
}

// Failure text also sits in the evidence pool: otherwise the real alert "tool is broken" has no evidence to cite,
// so the model can only report ok and next round four-way classification marks it Recovered — mail reads "could not check" as "recovered".
func TestGateway_NodeToolFailureTextIsCitableEvidence(t *testing.T) {
	f := &fakeFleet{
		tools: []agentv1.ToolDescriptor{shellToolDesc()},
		resp:  &agentv1.CallToolResponse{IsError: true, ErrorMessage: "systemd is not running"},
	}
	sink := &memSink{}
	g := newGateway(t, testItems, f, sink)
	s := connect(t, g.Handler())

	failure := callTool(t, s, "lab_a_shell_exec", rawJSON(`{"command":"systemctl --failed"}`))
	if !failure.IsError {
		t.Fatalf("插件业务错误不能伪装成成功:%s", resultText(t, failure))
	}
	// Cite the whole string the model actually saw (including the gateway prefix) to prove "what the model sees == what is in the pool".
	seen := resultText(t, failure)

	report := callTool(t, s, "report_finding",
		reportArgsForTool("lab_a_shell_exec", "service-failed", patrol.SeverityCritical, seen))
	if report.IsError {
		t.Fatalf("失败原文必须能作为证据上报,实际被拒:%s", resultText(t, report))
	}
	got := sink.all()
	if len(got) != 1 {
		t.Fatalf("期望 sink 收到 1 条发现,实际 %d 条", len(got))
	}
	if got[0].Evidence[0].Output != seen {
		t.Fatalf("落库证据应当是模型看到的那串失败文本,实际 %q", got[0].Evidence[0].Output)
	}
}

// Neither response nor error is a protocol anomaly: the dangerous outcome is not an error report but being treated as "tool returned empty".
func TestGateway_NodeToolEmptyResponseIsError(t *testing.T) {
	f := &fakeFleet{tools: []agentv1.ToolDescriptor{shellToolDesc()}}
	g := newGateway(t, testItems, f, &memSink{})
	s := connect(t, g.Handler())

	res := callTool(t, s, "lab_a_shell_exec", rawJSON(`{"command":"df -h"}`))
	if !res.IsError {
		t.Fatalf("空响应必须按错误处理:%s", resultText(t, res))
	}
}

// Failing to fetch the tool list only means this machine has nothing to check this round; it must not take report_finding down with it.
func TestGateway_ListToolsErrorStillAllowsReport(t *testing.T) {
	sink := &memSink{}
	f := &fakeFleet{listErr: errors.New("节点 lab-a 未注册")}
	g := newGateway(t, testItems, f, sink)

	if err := g.Prepare(); err == nil {
		t.Fatal("节点不可达时 Tools() 必须回报错误,便于本轮记一条发现")
	}

	s := connect(t, g.Handler())
	g.RecordCall("shell_exec", "df -h\n")
	res := callTool(t, s, "report_finding",
		reportArgs("disk-health", patrol.SeverityWarning, "df -h"))
	if res.IsError {
		t.Fatalf("清单拉取失败不该连带拒掉发现:%s", resultText(t, res))
	}
	if got := len(sink.all()); got != 1 {
		t.Fatalf("期望 1 条发现,实际 %d 条", got)
	}
}

func TestGateway_TokenAuth(t *testing.T) {
	g := newGateway(t, testItems, &fakeFleet{}, &memSink{})
	g.SetToken("round-token-1")

	srv := httptest.NewServer(g.Handler())
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)

	// Without token: handshake fails.
	client := mcp.NewClient(&mcp.Implementation{Name: "no-token", Version: "0"}, nil)
	if _, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             srv.URL,
		HTTPClient:           srv.Client(),
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}, nil); err == nil {
		t.Fatal("没带本轮令牌的客户端必须连不进来")
	}

	// With token: handshake succeeds.
	withToken := &http.Client{Transport: tokenHeader{srv.Client().Transport, "X-Patrol-Token", "round-token-1"}}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "with-token", Version: "0"}, nil).
		Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint:             srv.URL,
			HTTPClient:           withToken,
			DisableStandaloneSSE: true,
			MaxRetries:           -1,
		}, nil)
	if err != nil {
		t.Fatalf("带正确令牌应当握上手: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
}

// tokenHeader adds one header to every request; when base is nil, DefaultTransport is used.
type tokenHeader struct {
	base        http.RoundTripper
	header, val string
}

func (h tokenHeader) RoundTrip(r *http.Request) (*http.Response, error) {
	base := h.base
	if base == nil {
		base = http.DefaultTransport
	}
	clone := r.Clone(r.Context())
	clone.Header.Set(h.header, h.val)
	return base.RoundTrip(clone)
}

// rawJSON sends arguments as raw text: the client marshals the bytes verbatim, pinning "pass through verbatim".
type rawJSON string

func (r rawJSON) MarshalJSON() ([]byte, error) { return []byte(r), nil }

func slicesContains(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}

// Node reachable but with not a single read-only tool (empty allowlist / plugins do not advertise read-only): this round must fail.
// Otherwise the model is left with only report_finding, can report evidence-free ok for every item, and the round ends "all green" —
// exactly the "silent empty round makes people think the machine is healthy" failure.
func TestGateway_PrepareFailsWhenNodeExposesNoTools(t *testing.T) {
	g := newGateway(t, testItems, &fakeFleet{}, &memSink{})
	if err := g.Prepare(); !errors.Is(err, patrol.ErrNoRemoteTools) {
		t.Fatalf("零工具节点必须以 ErrNoRemoteTools 失败,实际 err=%v", err)
	}
}

// Read-only is decided on the node side; this is only a transport-contract self-check — if agent ever leaks a write tool,
// core must not endorse it.
func TestGateway_DoesNotExposeNonReadOnlyTools(t *testing.T) {
	f := &fakeFleet{tools: []agentv1.ToolDescriptor{
		{
			PluginId:        "daedalus.shell",
			ToolName:        "write_file",
			InputSchemaJson: `{"type":"object"}`,
			ReadOnly:        false,
		},
		{
			PluginId:        "daedalus.shell",
			ToolName:        "read_file",
			InputSchemaJson: `{"type":"object"}`,
			ReadOnly:        true,
		},
	}}
	g := newGateway(t, testItems, f, &memSink{})
	if err := g.Prepare(); err != nil {
		t.Fatalf("有只读工具时本轮应当能起,实际 err=%v", err)
	}
	s := connect(t, g.Handler())
	listed, err := s.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("列工具失败: %v", err)
	}
	var names []string
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
	}
	// Tool surface = that one read-only tool + the gateway's own report_finding.
	if len(names) != 2 || !slices.Contains(names, "lab_a_read_file") {
		t.Fatalf("只该暴露那一个只读工具,实际 %v", names)
	}
	if slices.Contains(names, "lab_a_write_file") {
		t.Fatalf("非只读工具不该暴露给模型: %v", names)
	}
}

// Only write tools left is equivalent to zero tool surface: the model has nothing observable; this round must fail.
func TestGateway_PrepareFailsWhenOnlyNonReadOnlyTools(t *testing.T) {
	f := &fakeFleet{tools: []agentv1.ToolDescriptor{{
		PluginId:        "daedalus.shell",
		ToolName:        "write_file",
		InputSchemaJson: `{"type":"object"}`,
		ReadOnly:        false,
	}}}
	g := newGateway(t, testItems, f, &memSink{})
	if err := g.Prepare(); !errors.Is(err, patrol.ErrNoRemoteTools) {
		t.Fatalf("只剩写工具时必须以 ErrNoRemoteTools 失败,实际 err=%v", err)
	}
}

// Failed calls do not count as "observed": when tools are all broken or rejected by the allowlist, the model reporting ok
// against error text still means never checked. Failure text itself stays in the evidence pool — a node timeout is also reportable observation.
func TestGateway_CallCountOnlyCountsSuccessfulCalls(t *testing.T) {
	f := &fakeFleet{tools: []agentv1.ToolDescriptor{{
		PluginId:        "daedalus.service",
		ToolName:        "service_list",
		InputSchemaJson: `{"type":"object"}`,
		ReadOnly:        true,
	}}, callErr: errors.New("节点超时")}
	g := newGateway(t, testItems, f, &memSink{})
	if err := g.Prepare(); err != nil {
		t.Fatalf("有只读工具时不该在 Prepare 失败: %v", err)
	}
	s := connect(t, g.Handler())

	res := callTool(t, s, "lab_a_service_list", map[string]any{})
	if !res.IsError {
		t.Fatalf("节点调用失败必须如实回 IsError: %s", resultText(t, res))
	}
	if got := g.CallCount(); got != 0 {
		t.Fatalf("失败调用不能算成功观测,CallCount=%d", got)
	}

	res = callTool(t, s, "report_finding",
		reportArgsForTool("lab_a_service_list", "disk-health", patrol.SeverityWarning, "节点超时"))
	if res.IsError {
		t.Fatalf("失败文案应当可以作证据,实际被拒:%s", resultText(t, res))
	}
}
