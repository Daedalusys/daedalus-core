// finding.go defines the finding model and four-way cross-round change classification.
//
// Identity invariant: a checklist item on a node has at most one active finding at a time;
// identity = (node, item_id); dedup and email grouping rely on it, not on model wording.
package patrol

import (
	"sort"
	"strings"
)

// Finding status vocabulary. problem means "this item has a problem"; ok means "checked this round, no problem".
const (
	StatusProblem = "problem"
	StatusOK      = "ok"
)

// Evidence is the verbatim evidence of one tool call. Input is the call arguments' JSON
// text, Output is the tool's raw output; evidence accepts verbatim text only — the model
// has no rewrite authority, otherwise "evidence" would be the model's own paraphrase.
type Evidence struct {
	Tool       string `json:"tool"`
	Input      string `json:"input"`
	Output     string `json:"output"`
	ReturnCode int    `json:"returncode"`
}

// Finding is the finding for one checklist item in one patrol round.
type Finding struct {
	Node     string     `json:"node"`
	ItemID   string     `json:"item_id"`
	Status   string     `json:"status"`
	Severity string     `json:"severity"`
	Summary  string     `json:"summary"`
	Evidence []Evidence `json:"evidence,omitempty"`
}

// oneLine flattens multi-line text into one line. Summaries are rendered into one bullet
// per finding in email, where a newline would split one finding into two; evidence must
// not be treated this way — evidence must be the peer's verbatim text, guaranteed by the caller.
func oneLine(s string) string {
	return strings.NewReplacer("\r\n", "; ", "\n", "; ", "\r", "; ").Replace(s)
}

// Changes is the change of a patrol round relative to the previous one. Only the first
// three categories count as "changes"; ongoing items never enter email.
type Changes struct {
	Added     []Finding `json:"added"`
	Worsened  []Finding `json:"worsened"`
	Recovered []Finding `json:"recovered"`
	Ongoing   []Finding `json:"ongoing"`
}

// Classify compares this round's findings with the previous round's active state into
// four categories.
//
// prev is keyed by item_id (state files are stored per node); when both sides carry a node,
// different nodes mean different identities, so mixing nodes in one map cannot merge
// same-named items across machines.
// Every current-round status other than explicit ok is treated as "problem" (fail-closed:
// an unknown status is not normal); recovered entries carry the previous round's finding —
// the email must say "what was reported before, now gone".
//
// cur's item_id values must be unique: ReadFindings guarantees uniqueness by rejecting
// duplicates at entry, and this function does no second merge — silently merging would hide
// the real problem of "upstream reported the same item twice".
func Classify(prev map[string]Finding, cur []Finding) Changes {
	var ch Changes
	matched := make(map[string]struct{}, len(cur))

	for _, f := range cur {
		old, ok := activePrev(prev, f)
		switch {
		case !isProblem(f):
			// Current round reports normal: recovered only if there was an active problem last round; otherwise unchanged.
			if ok {
				ch.Recovered = append(ch.Recovered, old)
				matched[f.ItemID] = struct{}{}
			}
		case !ok:
			ch.Added = append(ch.Added, f)
		case severityRank(f.Severity) > severityRank(old.Severity):
			ch.Worsened = append(ch.Worsened, f)
			matched[f.ItemID] = struct{}{}
		default:
			// Same or lower severity is ongoing; a downgrade is rendered with the item's own severity and counts as neither worsened nor recovered.
			ch.Ongoing = append(ch.Ongoing, f)
			matched[f.ItemID] = struct{}{}
		}
	}

	// Previous active items that did not appear this round (the model stopped reporting them) also count as recovered.
	// Sort by id so the same input always yields the same output.
	ids := make([]string, 0, len(prev))
	for id := range prev {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if _, ok := matched[id]; ok {
			continue
		}
		if !isProblem(prev[id]) {
			continue
		}
		ch.Recovered = append(ch.Recovered, prev[id])
	}
	return ch
}

// ActiveFindings picks the active items from one round's findings (status not ok), keyed by item_id.
// This is the shape persisted into the state file for the next round's comparison: ok items are not
// stored, so if they become problems next round they count as added.
//
// cur's item_id values must be unique (guaranteed by ReadFindings): the last-write-wins here only
// means taking the last entry, not a merge policy — duplicates are rejected at entry.
func ActiveFindings(cur []Finding) map[string]Finding {
	st := make(map[string]Finding, len(cur))
	for _, f := range cur {
		if isProblem(f) {
			st[f.ItemID] = f
		}
	}
	return st
}

// isProblem reports whether a finding means "there is a problem". Only explicit ok counts
// as normal: unknown or missing status is treated as a problem so anomalies are not
// silently swallowed.
func isProblem(f Finding) bool { return f.Status != StatusOK }

// activePrev fetches the previous round's active finding for the same identity. Items whose
// stored status is ok have no active problem.
func activePrev(prev map[string]Finding, cur Finding) (Finding, bool) {
	old, ok := prev[cur.ItemID]
	if !ok || !isProblem(old) {
		return Finding{}, false
	}
	if old.Node != "" && cur.Node != "" && old.Node != cur.Node {
		return Finding{}, false
	}
	return old, true
}

// severityRank maps a severity to a comparable order. Off-table values rank below info:
// a broken severity does not fabricate a "worsened" alert out of nothing.
func severityRank(s string) int {
	switch s {
	case SeverityCritical:
		return 3
	case SeverityWarning:
		return 2
	case SeverityInfo:
		return 1
	}
	return 0
}
