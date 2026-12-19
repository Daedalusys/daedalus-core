// notify.go renders one round's changes into email and decides whether to send.
//
// Only added / worsened / recovered are worth disturbing a human: ongoing items never enter
// mail, and when none of the three exist, not even one message is sent.
// Evidence in the body is copied verbatim from tool output — email is for humans to verify
// facts, not for the model to paraphrase.
package patrol

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Sender is the mail delivery surface; mailer.Sender satisfies it. Declared as an interface so
// this package does not depend on a concrete transport (SMTP parameters are held by the wiring
// layer) and tests can substitute a function.
type Sender interface {
	Send(ctx context.Context, subject, body string) error
}

// Notify sends one message when this round has changes and returns the delivery error (never swallowed).
//
// The node is taken from the findings: all changes in one round belong to the same machine, so the
// caller need not pass a name that could disagree with them.
func Notify(changes Changes, send func(subject, body string) error) error {
	subject, body := FormatMail(nodeOf(changes), changes)
	if subject == "" {
		return nil
	}
	if send == nil {
		// If the wiring forgot the delivery function, the worst case is not a missed mail but a panic rolling back the whole round's state.
		return errors.New("巡检有变化,但没有装配邮件投递函数")
	}
	return send(subject, body)
}

// FormatMail renders subject and body; when none of the three change categories exists it returns two
// empty strings, and that single signal means "send nothing".
func FormatMail(node string, changes Changes) (subject, body string) {
	added, worsened, recovered := len(changes.Added), len(changes.Worsened), len(changes.Recovered)
	if added+worsened+recovered == 0 {
		return "", ""
	}

	prefix := ""
	if node != "" {
		prefix = node + " "
	}
	subject = fmt.Sprintf("[Daedalus] %s巡检：新增 %d · 恶化 %d · 恢复 %d",
		prefix, added, worsened, recovered)

	var b strings.Builder
	writeGroup(&b, "新增", changes.Added)
	writeGroup(&b, "恶化", changes.Worsened)
	writeGroup(&b, "恢复", changes.Recovered)
	return subject, b.String()
}

// writeGroup writes one group of findings. Empty groups are omitted entirely: headings appear only
// with content, so the body never consists of empty sections.
func writeGroup(b *strings.Builder, title string, findings []Finding) {
	if len(findings) == 0 {
		return
	}
	fmt.Fprintf(b, "== %s (%d) ==\n\n", title, len(findings))
	for _, f := range findings {
		fmt.Fprintf(b, "* %s [%s] %s\n", f.ItemID, f.Severity, f.Summary)
		for _, ev := range f.Evidence {
			fmt.Fprintf(b, "  工具: %s\n", ev.Tool)
			if ev.Input != "" {
				fmt.Fprintf(b, "  参数: %s\n", ev.Input)
			}
			fmt.Fprintf(b, "  返回码: %d\n", ev.ReturnCode)
			b.WriteString("  证据原文:\n")
			b.WriteString(ev.Output)
			if !strings.HasSuffix(ev.Output, "\n") {
				b.WriteString("\n")
			}
		}
		b.WriteString("\n")
	}
}

// nodeOf takes the node of the first finding in group order. Returns "" when all three
// categories are empty — callers getting "" only produce an empty mail, so it cannot mis-send.
func nodeOf(changes Changes) string {
	for _, group := range [][]Finding{changes.Added, changes.Worsened, changes.Recovered} {
		for _, f := range group {
			if f.Node != "" {
				return f.Node
			}
		}
	}
	return ""
}
