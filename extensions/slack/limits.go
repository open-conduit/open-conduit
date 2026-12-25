package slack

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/storage"
)

// Work whose account is at its usage limit (issue #1404). The runtime holds
// it, whether its run met the limit or never started, and it goes on by itself
// once that lifts. The person whose message waits is told once, with the entry's
// failure reply for usage_limit, and the progress message says it is waiting.

// HoldFunc is what keeps a Work from starting (inproc.Host.Hold).
type HoldFunc func(ctx context.Context, work domain.ID) (inproc.HoldStatus, bool, error)

// PendingFunc is the input for a Work that no attempt of it has read yet
// (inproc.Host.Pending).
type PendingFunc func(ctx context.Context, work domain.ID) ([]inproc.PendingInput, error)

// reasonUsageLimit is the failure_replies reason for Work at a usage limit.
const reasonUsageLimit = "usage_limit"

// maxHolds bounds the holds remembered between passes.
const maxHolds = 4096

// heldAt is what a Work's hold was at one revision of it.
type heldAt struct {
	revision domain.Revision
	hold     *inproc.HoldStatus
}

// limited is w's usage-limit hold, nil when it has none. A hold's start and
// end each change the Work, so the host is asked once for each revision.
func (p *Projector) limited(ctx context.Context, w domain.Work) (*inproc.HoldStatus, error) {
	if p.o.Hold == nil || w.State.Terminal() || w.State == domain.WorkRunning {
		return nil, nil
	}
	p.mu.Lock()
	known, ok := p.holds[w.ID]
	p.mu.Unlock()
	if ok && known.revision == w.Revision {
		return known.hold, nil
	}
	h, held, err := p.o.Hold(ctx, w.ID)
	if err != nil {
		return nil, err
	}
	known = heldAt{revision: w.Revision}
	if held && h.Kind == inproc.HoldUsageLimit {
		known.hold = &h
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.holds == nil || len(p.holds) >= maxHolds {
		p.holds = map[domain.ID]heldAt{}
	}
	p.holds[w.ID] = known
	return known.hold, nil
}

// limitIntents derives the reply for each of works held at a usage limit, for
// the latest person's message in its thread while it waits to be read. It has
// the ID a failed run's reply for that message would, so whichever is told
// first is the only one.
func (p *Projector) limitIntents(ctx context.Context, works []domain.Work) ([]Intent, error) {
	if p.o.Hold == nil || p.o.Pending == nil {
		return nil, nil
	}
	var out []Intent
	for _, w := range works {
		if _, _, ok := p.Thread(w); !ok || string(w.ScopeID) != p.o.Settings.Scope || w.State != domain.WorkReady {
			continue
		}
		hold, err := p.limited(ctx, w)
		if err != nil {
			p.hostRefused("hold", err)
			continue
		}
		if hold == nil || p.o.Now().Sub(hold.At) > failureWindow {
			continue
		}
		var in *Intent
		if err := p.transact(ctx, func(tx storage.Tx) error {
			var err error
			in, err = p.limitIntent(tx, w, *hold)
			return err
		}); err != nil {
			return nil, err
		}
		if in == nil {
			continue
		}
		pending, err := p.o.Pending(ctx, w.ID)
		if err != nil {
			p.hostRefused("pending", err)
			continue
		}
		for _, i := range pending {
			// One already read was answered: another source's Event waits.
			if failureIntent(w.ID, i.EventID) == in.ID {
				out = append(out, *in)
				break
			}
		}
	}
	return out, nil
}

// limitIntent is the reply for w's latest person's message, nil when nobody
// wrote or it is already told.
func (p *Projector) limitIntent(tx storage.Tx, w domain.Work, hold inproc.HoldStatus) (*Intent, error) {
	xs, err := tx.ListExecutions(w.ID)
	if err != nil {
		return nil, err
	}
	var last domain.Execution
	for _, x := range xs {
		if x.Attempt >= last.Attempt {
			last = x
		}
	}
	channel, thread, _, err := p.threadFor(tx, w, last)
	if err != nil {
		return nil, err
	}
	message, err := p.failedMessage(tx, w, last, channel, thread)
	if err != nil || message == "" {
		return nil, err
	}
	id := failureIntent(w.ID, message)
	if done, err := p.get(tx, intentKey(id), &intentRecord{}); err != nil || done {
		return nil, err
	}
	return &Intent{ID: id, Work: w.ID, Execution: last.ID, Channel: channel, Thread: thread,
		Text: p.failureText(reasonUsageLimit, hold.ResetsAt), Durable: true, Binding: last.ExecutorBinding}, nil
}

// resetsAtToken in a failure reply's text is when a usage limit resets.
const resetsAtToken = "{resets_at}"

// failureText is the entry's reply for a failure's reason, with the reset in
// it when its text asks for one. A text with a time in it is in Slack's own
// syntax, which shows it in each reader's time zone. The token isn't one of
// Slack's _pretty ones: they show "Today" with a capital wherever they stand,
// and the operator's text may have the reset in the middle of a sentence.
func (p *Projector) failureText(reason string, resets time.Time) string {
	text := p.o.Settings.FailureReply(reason)
	if !strings.Contains(text, resetsAtToken) {
		return text
	}
	if resets.IsZero() {
		return strings.ReplaceAll(text, resetsAtToken, "when the limit resets")
	}
	if p.o.Settings.Projection.Format != FormatMrkdwn {
		text = toMrkdwn(text)
	}
	return strings.ReplaceAll(text, resetsAtToken, fmt.Sprintf("<!date^%d^{date_short} at {time}|%s>", resets.Unix(), resets.UTC().Format("2 Jan at 15:04 UTC")))
}

// ownSyntax reports whether in is a failure reply in Slack's own syntax
// whatever the entry's format: a markdown block shows a date token as it is
// written.
func ownSyntax(in Intent) bool {
	return strings.HasPrefix(in.ID, "failure/") && strings.Contains(in.Text, "<!date^")
}

// inlineMarkdown is the markdown a short reply uses: a link, bold and a bare
// link in angle brackets.
var inlineMarkdown = regexp.MustCompile(`\[([^\]\n]+)\]\(((?:https?://|mailto:)[^\s)]+)\)|\*\*([^*\n]+)\*\*|<((?:https?://|mailto:)[^>\s]+)>`)

// toMrkdwn is a short markdown text in Slack's own syntax.
func toMrkdwn(s string) string {
	var b strings.Builder
	at := 0
	for _, m := range inlineMarkdown.FindAllStringSubmatchIndex(s, -1) {
		b.WriteString(escape(s[at:m[0]]))
		switch {
		case m[2] >= 0:
			b.WriteString("<" + escape(s[m[4]:m[5]]) + "|" + escape(s[m[2]:m[3]]) + ">")
		case m[6] >= 0:
			b.WriteString("*" + escape(s[m[6]:m[7]]) + "*")
		default:
			b.WriteString("<" + escape(s[m[8]:m[9]]) + ">")
		}
		at = m[1]
	}
	return b.String() + escape(s[at:])
}
