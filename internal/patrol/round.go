// round.go orchestrates one patrol round: checklist → gateway → AI client → classify → notify → state.
//
// Read-only discipline: the node side exposes only read-only tools; the AI client's only write
// outlet is the gateway's report_finding. Failures are findings too: node unreachable, client
// failure or timeout, checklist parse failure, or a clean exit that did not cover every checklist
// item all produce a patrol-level finding (SelfCheckItemID) and are delivered as usual — a
// silent empty round would make people think the machine is healthy.
package patrol

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// SelfCheckItemID is the patrol's own failure item. It is not a checklist item: the gateway
	// accepts only checklist ids, and the orchestrator appends this one directly.
	SelfCheckItemID = "patrol-self-check"

	// defaultNodeTimeout is the fallback AI client execution limit; patrol.toml can override it.
	defaultNodeTimeout = 10 * time.Minute
	// shutdownTimeout is how long teardown waits for handlers to finish (the client has already exited; normally milliseconds).
	shutdownTimeout = 10 * time.Second

	findingsFileName = "findings.jsonl"
	promptFileName   = "prompt.txt"
	aiStdoutFileName = "ai-client.stdout.log"
	aiStderrFileName = "ai-client.stderr.log"
	// stateErrorFileName records state-file corruption and the backup path for this round: the
	// round directory is the only post-mortem scene of this round, so the reason a bad state was
	// reset must be findable here.
	stateErrorFileName = "state-error.txt"
	// promptPlaceholder lets [patrol.ai_client].command choose which argument carries the prompt;
	// without it the prompt is appended as the last positional argument (opencode run takes the
	// prompt as a positional argument).
	promptPlaceholder = "{prompt}"
	roundTimeLayout   = "20060102T150405Z"
	roundDirAttempts  = 10
	tokenBytes        = 32

	// The round directory holds this round's token and raw tool outputs; unreadable on the same machine.
	roundDirMode  = 0o700
	roundFileMode = 0o600
)

// errIncompleteRound marks "the client exited cleanly, but this round's findings did not cover every enabled item".
var errIncompleteRound = errors.New("本轮发现没有覆盖全部启用的清单项")

// errNoToolCalls marks "the client exited cleanly, but called no node tool at all": no observation means no conclusion.
var errNoToolCalls = errors.New("本轮没有成功调用任何节点工具")

// roundKeep is the number of round directories kept per node (a round every 30 minutes is about 25 hours).
// Round directories hold generated client configs (which may inline provider credentials); without a cap keys would remain indefinitely.
const roundKeep = 50

// RunConfig is the full input for one patrol round. The zero value is unusable: everything except NodeTimeout is required.
type RunConfig struct {
	// ChecklistPath is the patrol.toml path; Runner reads it and merges the checklist by NodeID itself.
	ChecklistPath string
	// StatePath is the cross-round state file (<state dir>/<node>.json).
	StatePath string
	// RoundRoot is the round directory root, one subdirectory per round.
	RoundRoot string
	NodeID    string
	// AICommand is the AI client command; it may include a {prompt} placeholder.
	AICommand []string
	// NodeTimeout bounds only the AI client's execution time; zero falls back to defaultNodeTimeout.
	// Gateway startup/teardown and mail delivery are outside it (the former is local, the latter has SMTP deadlines).
	NodeTimeout time.Duration
}

// Runner runs one patrol round. Fleet is the node call surface (fleet.ToolCaller satisfies it);
// Mail is the delivery surface (mailer.Sender satisfies it); both may be nil, in which case the
// round only persists state and sends no mail.
type Runner struct {
	Config RunConfig
	Fleet  Fleet
	Mail   Sender
	// Now is the clock injection seam; zero uses time.Now.
	Now func() time.Time
	// runAI is the AI client execution seam; zero runs the real subprocess (execAI).
	runAI aiClientRunner
}

// aiClientRun is the full context needed for one AI client execution.
type aiClientRun struct {
	// ConfigPath is the generated client config, handed to the client via OPENCODE_CONFIG.
	ConfigPath string
	// Prompt is this round's prompt.
	Prompt string
	// Dir is the round directory: the client's working directory, where stdout/stderr also land.
	Dir string
}

// aiClientRunner executes the AI client and waits for it to exit.
type aiClientRunner func(ctx context.Context, spec aiClientRun) error

// roundFailure is why this round did not finish: summary goes into the mail, err decides the exit code.
type roundFailure struct {
	summary string
	cause   error
}

// Run runs one round and returns the change relative to the previous round. A non-nil error means
// the round did not finish cleanly, or hit an anomaly needing human attention (e.g. a corrupt
// state file, already backed up and reset), while findings, mail and state are still persisted as
// usual — failures themselves must reach humans too.
func (r *Runner) Run(ctx context.Context) (Changes, error) {
	if err := r.validate(); err != nil {
		return Changes{}, err
	}

	checklist, err := LoadChecklist(r.Config.ChecklistPath, r.Config.NodeID)
	if err != nil {
		return r.roundFailed(ctx, "清单解析失败", err)
	}
	items := EnabledItems(checklist.Items)
	if len(items) == 0 {
		// No checklist items means no patrol round: do not start the gateway, pull the client, or send mail.
		return Changes{}, nil
	}

	dir, err := r.createRoundDir()
	if err != nil {
		return Changes{}, err
	}
	findings, toolCalls, failure := r.inspect(ctx, dir, items)
	if failure == nil {
		// Successful rounds also check coverage: a missed item would be classified as "recovered", a false recovery.
		// Missing items and "never called a tool" can hold together, and both must be reported — reporting only
		// the missing items would hide the more important fact "this round had no observation at all".
		var reasons []string
		var causes []error
		if missing := missingItems(items, findings); len(missing) > 0 {
			reasons = append(reasons, fmt.Sprintf("AI 客户端没交齐全清单项(缺:%s)", strings.Join(missing, ", ")))
			causes = append(causes, errIncompleteRound)
		}
		if toolCalls == 0 {
			reasons = append(reasons, "AI 客户端一次节点工具都没成功调用,本轮没有任何观测")
			causes = append(causes, errNoToolCalls)
		}
		if len(reasons) > 0 {
			failure = &roundFailure{summary: strings.Join(reasons, "; "), cause: errors.Join(causes...)}
		}
	}
	if failure == nil {
		return r.finish(ctx, dir, findings, nil, nil)
	}
	self := selfCheckFinding(r.Config.NodeID, failure.summary, failure.cause)
	findings = appendSelfCheck(findings, self)
	return r.finish(ctx, dir, findings, &self, failure.cause)
}

// roundFailed condenses a patrol-level failure into one finding and takes the same finish path.
func (r *Runner) roundFailed(ctx context.Context, summary string, cause error) (Changes, error) {
	dir, err := r.createRoundDir()
	if err != nil {
		return Changes{}, errors.Join(cause, err)
	}
	self := selfCheckFinding(r.Config.NodeID, summary, cause)
	return r.finish(ctx, dir, []Finding{self}, &self, cause)
}

// inspect starts the gateway, runs the client and collects this round's findings. When the node is
// unreachable it does not pull the client: concluding against an empty tool surface only produces
// evidence-free noise.
func (r *Runner) inspect(ctx context.Context, dir string, items []Item) ([]Finding, int, *roundFailure) {
	buf := &findingBuffer{}
	g := NewGateway(r.Config.NodeID, items, r.Fleet, buf)
	defer func() { _ = g.Close() }()

	token, err := newRoundToken()
	if err != nil {
		return nil, 0, &roundFailure{"本轮令牌生成失败", err}
	}
	g.SetToken(token)

	if err := g.Prepare(); err != nil {
		summary := "节点不可达,本轮没有拿到工具面"
		if errors.Is(err, ErrNoRemoteTools) {
			summary = "节点没有可远程调用的只读工具,本轮无法观测"
		}
		return nil, 0, &roundFailure{summary, err}
	}

	srv, endpoint, serveErr, err := serveGateway(g)
	if err != nil {
		return nil, 0, &roundFailure{"网关监听失败", err}
	}
	defer func() { _ = srv.Close() }()

	cfgPath, err := WriteAIClientConfig(dir, endpoint, token)
	if err != nil {
		return nil, 0, &roundFailure{"生成 AI 客户端配置失败", err}
	}
	prompt := buildPrompt(r.Config.NodeID, items)
	if err := os.WriteFile(filepath.Join(dir, promptFileName), []byte(prompt), roundFileMode); err != nil {
		return nil, 0, &roundFailure{"写本轮提示词失败", err}
	}

	runCtx, cancel := context.WithTimeout(ctx, r.nodeTimeout())
	defer cancel()
	runErr := r.aiRunner()(runCtx, aiClientRun{ConfigPath: cfgPath, Prompt: prompt, Dir: dir})

	// Teardown order: wait for handlers → close gateway (reject new findings) → take snapshot. The client
	// has exited and Shutdown normally returns in milliseconds; the separate timeout only guards late long-lived connections.
	shutCtx, shutCancel := context.WithTimeout(context.Background(), shutdownTimeout)
	_ = srv.Shutdown(shutCtx)
	shutCancel()
	// The count must be read before Close: Close clears the evidence pool (and with it the call records).
	calls := g.CallCount()
	_ = g.Close()
	serveFailure := <-serveErr

	if runErr != nil {
		return buf.snapshot(), calls, &roundFailure{"AI 客户端失败", runErr}
	}
	if serveFailure != nil && !errors.Is(serveFailure, http.ErrServerClosed) {
		return buf.snapshot(), calls, &roundFailure{"网关监听中断", fmt.Errorf("http.Serve: %w", serveFailure)}
	}
	return buf.snapshot(), calls, nil
}

// finish is the round's single closing path: write findings → read back → classify → notify → save state.
//
// self != nil marks a failed round: there was no observation this round, so "absent this round" must not
// count as recovery, and state must not overwrite the previous round's active items. Delivery failure
// writes no state — only recomputing next round can resend. A corrupt state file does not take the
// failed-round path: back up the original and classify as "no baseline" as usual, so one corruption
// does not stall patrol forever.
func (r *Runner) finish(ctx context.Context, dir string, findings []Finding, self *Finding, roundErr error) (Changes, error) {
	path := filepath.Join(dir, findingsFileName)

	prev, err := LoadState(r.Config.StatePath)
	stateReset := err != nil
	if stateReset {
		// A corrupt state must not stall this machine forever: rename the original to preserve evidence and
		// continue this round without a baseline. The cost is that this round's active items all count as
		// added — better to over-report once than to stop patrolling after one corruption; the backup file,
		// the note in the round directory and the exit code leave the anomaly in the audit trail together.
		backup, backupErr := quarantineState(r.Config.StatePath, r.now())
		if backupErr != nil {
			return Changes{}, errors.Join(roundErr, err, backupErr)
		}
		audit := fmt.Sprintf("%s 巡检状态损坏,已备份为 %s,本轮按无基线处理:%v\n",
			r.now().UTC().Format(time.RFC3339), backup, err)
		if writeErr := os.WriteFile(filepath.Join(dir, stateErrorFileName), []byte(audit), roundFileMode); writeErr != nil {
			// Finish the round even when the audit file cannot be written, but do not swallow the write failure.
			err = errors.Join(err, writeErr)
		}
		prev = map[string]Finding{}
		note := "巡检状态损坏,已备份为 " + filepath.Base(backup) + ",本轮按无基线处理"
		if self == nil {
			findings = appendSelfCheck(findings, selfCheckFinding(r.Config.NodeID, note, err))
		} else {
			self.Summary += ";" + note
			findings = appendSelfCheck(findings, *self)
		}
		roundErr = errors.Join(roundErr, err)
	}

	if err := WriteFindings(path, findings); err != nil {
		return Changes{}, errors.Join(roundErr, err)
	}
	stored, err := ReadFindings(path)
	if err != nil {
		return Changes{}, errors.Join(roundErr, err)
	}

	var changes Changes
	var next map[string]Finding
	if self != nil {
		changes = failureChanges(prev, *self)
		next = failureState(prev, *self)
	} else {
		changes = Classify(prev, stored)
		next = ActiveFindings(stored)
		if stateReset {
			// State corruption is a one-off incident this round, already reported; it is not part of the
			// node's health baseline, so it does not enter state — otherwise next round would produce a
			// gratuitous "recovered patrol-self-check" email.
			delete(next, SelfCheckItemID)
		}
	}
	if err := r.notify(ctx, changes); err != nil {
		return changes, errors.Join(roundErr, err)
	}
	if err := SaveState(r.Config.StatePath, next); err != nil {
		return changes, errors.Join(roundErr, err)
	}
	return changes, roundErr
}

// failureChanges keeps only "previously active items still active" and "self-check if newly found".
// A failed round has no observation; counting absent items as recovered would make one email report
// both new findings and every old problem recovered.
func failureChanges(prev map[string]Finding, self Finding) Changes {
	var ch Changes
	for _, id := range slices.Sorted(maps.Keys(prev)) {
		ch.Ongoing = append(ch.Ongoing, prev[id])
	}
	if _, ok := prev[self.ItemID]; !ok {
		ch.Added = append(ch.Added, self)
	}
	return ch
}

// failureState keeps the previous active items and merges self-check (overwriting by id): when the
// next round succeeds old problems remain ongoing instead of becoming added again; self-check only
// counts as recovered once it disappears.
func failureState(prev map[string]Finding, self Finding) map[string]Finding {
	next := make(map[string]Finding, len(prev)+1)
	maps.Copy(next, prev)
	next[self.ItemID] = self
	return next
}

// missingItems returns item_ids from the checklist (in checklist order) not covered by any finding.
// The gateway already rejects duplicates, so only missing items are checked.
func missingItems(items []Item, findings []Finding) []string {
	seen := make(map[string]struct{}, len(findings))
	for _, f := range findings {
		seen[f.ItemID] = struct{}{}
	}
	var missing []string
	for _, it := range items {
		if _, ok := seen[it.ID]; !ok {
			missing = append(missing, it.ID)
		}
	}
	return missing
}

// notify goes through the shared Notify: empty changes send no mail, and that decision should have one place only.
func (r *Runner) notify(ctx context.Context, changes Changes) error {
	if r.Mail == nil {
		return nil
	}
	if err := Notify(changes, func(subject, body string) error {
		return r.Mail.Send(ctx, subject, body)
	}); err != nil {
		return fmt.Errorf("发送巡检邮件失败: %w", err)
	}
	return nil
}

// serveGateway listens on a random loopback port; the returned channel receives Serve's outcome (buffered 1).
func serveGateway(g *Gateway) (*http.Server, string, <-chan error, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", nil, fmt.Errorf("监听 127.0.0.1 失败: %w", err)
	}
	srv := &http.Server{Handler: g.Handler(), ReadHeaderTimeout: 10 * time.Second}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	// The token goes in the Authorization header, not in the URL (which would end up in logs).
	return srv, "http://" + ln.Addr().String() + "/mcp", done, nil
}

// aiRunner returns the executor for this round: an injected test runner takes priority, otherwise the real subprocess.
func (r *Runner) aiRunner() aiClientRunner {
	if r.runAI != nil {
		return r.runAI
	}
	return r.execAI
}

// execAI launches the AI client without a shell; stdout/stderr land in the round directory for later inspection.
func (r *Runner) execAI(ctx context.Context, spec aiClientRun) error {
	argv := expandPrompt(r.Config.AICommand, spec.Prompt)
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = spec.Dir
	cmd.Env = mergeEnv(os.Environ(), "OPENCODE_CONFIG", spec.ConfigPath)

	stdout, err := os.OpenFile(filepath.Join(spec.Dir, aiStdoutFileName), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, roundFileMode)
	if err != nil {
		return fmt.Errorf("创建 AI 客户端 stdout 日志失败: %w", err)
	}
	defer func() { _ = stdout.Close() }()
	stderr, err := os.OpenFile(filepath.Join(spec.Dir, aiStderrFileName), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, roundFileMode)
	if err != nil {
		return fmt.Errorf("创建 AI 客户端 stderr 日志失败: %w", err)
	}
	defer func() { _ = stderr.Close() }()

	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("AI 客户端 %s 运行失败: %w", argv[0], err)
	}
	return nil
}

// expandPrompt hands the prompt to the client: if the command contains {prompt} it is replaced, otherwise appended as the last argument.
func expandPrompt(argv []string, prompt string) []string {
	out := make([]string, len(argv))
	found := false
	for i, a := range argv {
		if strings.Contains(a, promptPlaceholder) {
			out[i] = strings.ReplaceAll(a, promptPlaceholder, prompt)
			found = true
			continue
		}
		out[i] = a
	}
	if !found {
		out = append(out, prompt)
	}
	return out
}

// mergeEnv overrides one environment variable. Appending directly would leave two entries with the
// same name, and libc reads the first after exec, so the new value would be invisible.
func mergeEnv(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, prefix+value)
}

func newRoundToken() (string, error) {
	var raw [tokenBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("读取随机源失败: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

// buildPrompt assembles the prompt from the checklist items. tools is hint-level guidance, not an enforced allowlist.
func buildPrompt(nodeID string, items []Item) string {
	var b strings.Builder
	fmt.Fprintf(&b, "对节点 %q 做一轮只读巡检。只观察、只报告,不要执行任何修复动作。\n\n", nodeID)
	fmt.Fprintf(&b, "可用工具:名字以 %s_ 开头的节点工具(只读),以及 report_finding(交回发现)。\n", nodeToolPrefix(nodeID))
	b.WriteString("每条清单项必须且只能调用一次 report_finding:status 用 problem 表示有问题、ok 表示看过没问题。\n")
	fmt.Fprintf(&b, "problem 必须带 evidence:tool 填你调用的工具名(会话里看到的 %s_<名字>,或去掉 %s_ 前缀的 <名字>,两种都认),output 逐字复制本轮工具返回的一段原文。\n\n", aiServerName, aiServerName)
	for i, it := range items {
		fmt.Fprintf(&b, "%d. item_id = %s(基线严重级 %s", i+1, it.ID, it.Severity)
		if len(it.Tools) > 0 {
			fmt.Fprintf(&b, ",建议工具:%s", strings.Join(it.Tools, ", "))
		}
		fmt.Fprintf(&b, ")\n   %s\n", it.Prompt)
	}
	return b.String()
}

// selfCheckFinding turns a patrol-level failure into one finding. Evidence is the verbatim error text
// from the peer (patrol's own fact, not the model's paraphrase), so it skips the gateway's "substring
// of tool output" check. The summary is flattened to one line: it goes into an email bullet, and
// errors.Join's Error() joins causes with newlines, which would split one finding into two. Evidence
// keeps the verbatim text — findings.jsonl is JSON, so newlines are escaped and there is no line break issue.
func selfCheckFinding(nodeID, summary string, cause error) Finding {
	return Finding{
		Node:     nodeID,
		ItemID:   SelfCheckItemID,
		Status:   StatusProblem,
		Severity: SeverityWarning,
		Summary:  summary + ": " + oneLine(cause.Error()),
		Evidence: []Evidence{{Tool: "patrol", Output: cause.Error()}},
	}
}

// appendSelfCheck guarantees patrol-level findings are unique: if the checklist happens to contain an
// item with the same id, patrol's own failure wins.
func appendSelfCheck(findings []Finding, self Finding) []Finding {
	out := make([]Finding, 0, len(findings)+1)
	for _, f := range findings {
		if f.ItemID != self.ItemID {
			out = append(out, f)
		}
	}
	return append(out, self)
}

// findingBuffer is the gateway's finding collector. The gateway guarantees serial Append, but at
// teardown a late handler can still interleave — locking keeps snapshot and Append from racing.
type findingBuffer struct {
	mu       sync.Mutex
	findings []Finding
}

func (b *findingBuffer) Append(f Finding) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.findings = append(b.findings, f)
	return nil
}

func (b *findingBuffer) snapshot() []Finding {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]Finding(nil), b.findings...)
}

func (r *Runner) validate() error {
	if !ValidNodeID(r.Config.NodeID) {
		return fmt.Errorf("巡检节点 id %q 非法(只允许字母、数字与 . _ -)", r.Config.NodeID)
	}
	for _, side := range []struct {
		name  string
		value string
	}{
		{"清单文件路径", r.Config.ChecklistPath},
		{"状态文件路径", r.Config.StatePath},
		{"轮次目录根", r.Config.RoundRoot},
	} {
		if strings.TrimSpace(side.value) == "" {
			return fmt.Errorf("巡检配置缺少%s", side.name)
		}
	}
	if len(r.Config.AICommand) == 0 {
		return errors.New("巡检配置缺少 [patrol.ai_client].command")
	}
	return nil
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Runner) nodeTimeout() time.Duration {
	if r.Config.NodeTimeout <= 0 {
		return defaultNodeTimeout
	}
	return r.Config.NodeTimeout
}
