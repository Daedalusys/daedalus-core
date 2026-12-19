// Package patrol implements the patrol subsystem: checklist model, finding model,
// cross-round state, four-way change classification, a one-round MCP gateway exposing
// a machine's read-only tool surface to an AI client, and round orchestration.
//
// The gateway listens on loopback HTTP within the same process; round orchestration
// (round.go) execs the AI client and reads the round directory.
// SMTP transport is still provided by the wiring layer — this package only renders
// changes into email and neither parses nor validates delivery parameters.
package patrol

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// Severity vocabulary. The model may raise but not lower severity; worsening classification compares info < warning < critical.
const (
	SeverityInfo     = "info"
	SeverityWarning  = "warning"
	SeverityCritical = "critical"
)

// itemIDPattern is the shape of a checklist item id. id is the sole basis for cross-round
// dedup and email grouping; loosening the shape would treat "the same item spelled
// differently" as a new finding.
var itemIDPattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// nodeIDPattern is the node id allowlist. State files are written as <node>.json; a path
// separator or ".." in the id would splice the path outside the directory.
var nodeIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// ValidNodeID reports whether a node id is safe to use as a path segment. An empty id is
// not a node identifier — callers needing a "global view" pass an empty string to
// ChecklistFor themselves; do not treat it as a node name.
func ValidNodeID(id string) bool {
	if id == "" || id == "." || id == ".." {
		return false
	}
	return nodeIDPattern.MatchString(id)
}

// Item is one patrol checklist item.
//
// Tools is hint-level information only (written into the prompt to suggest which tools
// this item uses), not an enforced allowlist: enforcing "a given item may only use
// certain tools" would need an extra protocol for "which item the model is currently
// on" — out of scope this round.
type Item struct {
	ID       string   `json:"id"`
	Prompt   string   `json:"prompt"`
	Tools    []string `json:"tools,omitempty"`
	Severity string   `json:"severity"`
	Enabled  bool     `json:"enabled"`
}

// Checklist is the merged checklist from the perspective of a node.
type Checklist struct {
	Items []Item `json:"items"`
}

// AIClientConfig is the [patrol.ai_client] section: swapping the AI client changes only the command, not the code.
type AIClientConfig struct {
	Command []string `json:"command"`
}

// SMTPConfig is the [patrol.smtp] section: delivery parameters only. Credentials come
// via systemd LoadCredential and never enter the config file.
type SMTPConfig struct {
	Host     string   `json:"host"`
	Port     int      `json:"port"`
	From     string   `json:"from"`
	To       []string `json:"to"`
	StartTLS bool     `json:"starttls"`
}

// PatrolConfig is the [patrol] section: scheduling and external-dependency runtime parameters.
type PatrolConfig struct {
	Interval    string         `json:"interval"`
	NodeTimeout string         `json:"node_timeout"`
	AIClient    AIClientConfig `json:"ai_client"`
	SMTP        SMTPConfig     `json:"smtp"`
}

// Config is the complete patrol config shape: runtime parameters + global checklist + per-node merged view.
type Config struct {
	Patrol PatrolConfig
	Global Checklist
	Nodes  map[string]Checklist
}

// ChecklistFor returns the checklist from a node's perspective (a copy: Config is a
// read-only snapshot). An unknown node is not an error: it just has no node-specific
// items and falls back to the global baseline.
func (c Config) ChecklistFor(nodeID string) Checklist {
	if nodeID == "" {
		return copyChecklist(c.Global)
	}
	if ck, ok := c.Nodes[nodeID]; ok {
		return copyChecklist(ck)
	}
	return copyChecklist(c.Global)
}

// copyChecklist copies each item's Tools too: callers mutating the returned checklist
// must not write back into Config.
func copyChecklist(c Checklist) Checklist {
	items := make([]Item, len(c.Items))
	for i, it := range c.Items {
		items[i] = it
		if it.Tools != nil {
			items[i].Tools = append([]string(nil), it.Tools...)
		}
	}
	return Checklist{Items: items}
}

// EnabledItems filters out disabled items: the checklist is config, the switch decides whether to run.
func EnabledItems(items []Item) []Item {
	out := make([]Item, 0, len(items))
	for _, it := range items {
		if it.Enabled {
			out = append(out, it)
		}
	}
	return out
}

// LoadChecklist reads the config and returns the merged checklist for a node — the input
// to one patrol round. Empty nodeID means global baseline only; non-empty must be a valid
// node id (it gets spliced into state file paths).
func LoadChecklist(path, nodeID string) (Checklist, error) {
	if nodeID != "" && !ValidNodeID(nodeID) {
		return Checklist{}, fmt.Errorf("节点 id %q 非法(只允许字母、数字与 . _ -)", nodeID)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		return Checklist{}, err
	}
	return cfg.ChecklistFor(nodeID), nil
}

// LoadConfig strictly parses the config file: unknown keys and invalid items are errors.
//
// Checklist parsing is fail-closed — a bad config must fail the whole round instead of
// silently dropping items: quietly skipping one check is harder to notice than an alert.
func LoadConfig(path string) (Config, error) {
	var raw rawFile
	md, err := toml.DecodeFile(path, &raw)
	if err != nil {
		return Config{}, decodeError(path, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}
		return Config{}, fmt.Errorf("巡检配置 %s 含未知键: %s", path, strings.Join(keys, ", "))
	}

	global, err := mergeItems(nil, raw.Checklist.Item)
	if err != nil {
		return Config{}, fmt.Errorf("巡检配置 %s: %w", path, err)
	}

	nodes := make(map[string]Checklist, len(raw.Node))
	for nodeID, sec := range raw.Node {
		// Node keys get spliced into state file paths, so they use the same allowlist as request-side --node.
		if !ValidNodeID(nodeID) {
			return Config{}, fmt.Errorf("巡检配置 %s 的节点键 %q 非法(只允许字母、数字与 . _ -)", path, nodeID)
		}
		items, err := mergeItems(raw.Checklist.Item, sec.Checklist.Item)
		if err != nil {
			return Config{}, fmt.Errorf("巡检配置 %s 的节点 %q: %w", path, nodeID, err)
		}
		nodes[nodeID] = Checklist{Items: items}
	}

	return Config{
		Patrol: PatrolConfig{
			Interval:    raw.Patrol.Interval,
			NodeTimeout: raw.Patrol.NodeTimeout,
			AIClient:    AIClientConfig{Command: raw.Patrol.AIClient.Command},
			SMTP: SMTPConfig{
				Host:     raw.Patrol.SMTP.Host,
				Port:     raw.Patrol.SMTP.Port,
				From:     raw.Patrol.SMTP.From,
				To:       raw.Patrol.SMTP.To,
				StartTLS: raw.Patrol.SMTP.StartTLS,
			},
		},
		Global: Checklist{Items: global},
		Nodes:  nodes,
	}, nil
}

// decodeError adds a hint for the most easily hit syntax when decoding fails: checklist
// items must be an array of tables; the single-table form [node.<id>.checklist.item] can
// hold only one item and does not parse.
func decodeError(path string, err error) error {
	msg := fmt.Sprintf("解析巡检配置 %s 失败: %v", path, err)
	if strings.Contains(err.Error(), "incompatible types") {
		msg += `(清单项要用数组表:[[checklist.item]] 与 [[node."<节点 id>".checklist.item]])`
	}
	return errors.New(msg)
}

// rawItem uses pointers to distinguish "this node section did not declare the field"
// from "declared empty": the former inherits the global value, the latter is a bad
// config (e.g. prompt = "").
type rawItem struct {
	ID       string    `toml:"id"`
	Prompt   *string   `toml:"prompt"`
	Tools    *[]string `toml:"tools"`
	Severity *string   `toml:"severity"`
	Enabled  *bool     `toml:"enabled"`
}

type rawChecklist struct {
	Item []rawItem `toml:"item"`
}

type rawNode struct {
	Checklist rawChecklist `toml:"checklist"`
}

type rawAIClient struct {
	Command []string `toml:"command"`
}

type rawSMTP struct {
	Host     string   `toml:"host"`
	Port     int      `toml:"port"`
	From     string   `toml:"from"`
	To       []string `toml:"to"`
	StartTLS bool     `toml:"starttls"`
}

type rawPatrol struct {
	Interval    string      `toml:"interval"`
	NodeTimeout string      `toml:"node_timeout"`
	AIClient    rawAIClient `toml:"ai_client"`
	SMTP        rawSMTP     `toml:"smtp"`
}

// rawFile is the in-memory shape of the config file. All fields are declared explicitly
// so unknown keys land in md.Undecoded() and are rejected.
type rawFile struct {
	Patrol    rawPatrol          `toml:"patrol"`
	Checklist rawChecklist       `toml:"checklist"`
	Node      map[string]rawNode `toml:"node"`
}

// mergeItems merges node-specific items into the global baseline: same id overlays field
// by field (only fields explicitly declared in the local section), different ids append
// at the end. ID uniqueness is checked per section first — writing the same item twice in
// one section is a bad config, not an override.
func mergeItems(base, local []rawItem) ([]Item, error) {
	for _, side := range []struct {
		name  string
		items []rawItem
	}{{"全局清单", base}, {"本机清单", local}} {
		if err := checkUniqueIDs(side.items, side.name); err != nil {
			return nil, err
		}
	}

	merged := make([]rawItem, len(base))
	copy(merged, base)
	for _, it := range local {
		idx := slices.IndexFunc(merged, func(x rawItem) bool { return x.ID == it.ID })
		if idx < 0 {
			merged = append(merged, it)
			continue
		}
		merged[idx] = overlay(merged[idx], it)
	}
	return toItems(merged)
}

// overlay applies the fields explicitly declared by a local item onto the baseline;
// undeclared fields keep the baseline value.
func overlay(base, local rawItem) rawItem {
	out := base
	if local.Prompt != nil {
		out.Prompt = local.Prompt
	}
	if local.Tools != nil {
		out.Tools = local.Tools
	}
	if local.Severity != nil {
		out.Severity = local.Severity
	}
	if local.Enabled != nil {
		out.Enabled = local.Enabled
	}
	return out
}

func checkUniqueIDs(items []rawItem, scope string) error {
	seen := make(map[string]struct{}, len(items))
	for i, it := range items {
		if _, ok := seen[it.ID]; ok {
			return fmt.Errorf("%s里 id %q 重复(第 %d 项)", scope, it.ID, i+1)
		}
		seen[it.ID] = struct{}{}
	}
	return nil
}

// toItems converts the merged raw items into the public model and validates semantics along the way.
func toItems(raw []rawItem) ([]Item, error) {
	items := make([]Item, 0, len(raw))
	for _, it := range raw {
		if !itemIDPattern.MatchString(it.ID) {
			return nil, fmt.Errorf("清单项 id %q 非法(需匹配 %s)", it.ID, itemIDPattern)
		}
		tools := derefStrings(it.Tools)
		for _, tool := range tools {
			if strings.TrimSpace(tool) == "" {
				return nil, fmt.Errorf("清单项 %q 的 tools 里有空串", it.ID)
			}
		}
		prompt := derefString(it.Prompt)
		if strings.TrimSpace(prompt) == "" {
			return nil, fmt.Errorf("清单项 %q 的 prompt 为空", it.ID)
		}
		severity := derefString(it.Severity)
		if !validSeverity(severity) {
			return nil, fmt.Errorf("清单项 %q 的 severity %q 不在 {%s, %s, %s} 里",
				it.ID, severity, SeverityInfo, SeverityWarning, SeverityCritical)
		}
		// Omitting enabled means enabled: checklist items default to "on".
		enabled := true
		if it.Enabled != nil {
			enabled = *it.Enabled
		}
		items = append(items, Item{
			ID:       it.ID,
			Prompt:   prompt,
			Tools:    tools,
			Severity: severity,
			Enabled:  enabled,
		})
	}
	return items, nil
}

func validSeverity(s string) bool {
	switch s {
	case SeverityInfo, SeverityWarning, SeverityCritical:
		return true
	}
	return false
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func derefStrings(p *[]string) []string {
	if p == nil {
		return nil
	}
	return *p
}
