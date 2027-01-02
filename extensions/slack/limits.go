package slack

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/storage"
)

// Work the runtime holds and carries on with by itself: its account is at its
// usage limit (issue #1404), whether its run met the limit or never started, its
// launch was refused for want of a runner (issue #1678), a service it can't run
// without isn't answering (issue #1681), or a secret it needs isn't stored yet
// (issue #1823). The person whose message waits is
// told once, and the progress message says what it waits for. A limit is told
// with the entry's failure reply for usage_limit, and a missing secret with the
// one a run that failed on it gets, for secret_unavailable. A refusal is told only when it
// named a reason code, with the entry's reply for that code or a built-in one: a
// pool that is only busy clears in minutes. An outage is told, with the reply
// for provider_unavailable or a built-in one, only when the next try isn't
// within a minute, as a failure is: many are over by the first.
//
// Work held for the budget of the person who asked for it (issue #1933) is told
// too, though it doesn't carry on by itself, and with failure_replies off as
// well: in the thread they asked in, which for Work a conversation handed on is
// that conversation's.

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

// overBudget reports whether h is a hold for the budget of the person who asked
// for the Work.
func overBudget(h inproc.HoldStatus) bool {
	return h.Kind == inproc.HoldBudget && h.ReasonCode == extension.ReasonPersonBudget
}

// held is w's hold for a usage limit, for capacity, for an outage, for a
// secret or for its person's own budget, nil when it has none of them.
// A hold's start and end each change the Work, so the host is asked once for
// each revision.
func (p *Projector) held(ctx context.Context, w domain.Work) (*inproc.HoldStatus, error) {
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
	if held && (h.Kind == inproc.HoldUsageLimit || h.Kind == inproc.HoldCapacity || h.Kind == inproc.HoldOutage || h.Kind == inproc.HoldSecret || overBudget(h)) {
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

// told reports whether the person whose message waits on h hears of it at now.
func told(h inproc.HoldStatus, now time.Time) bool {
	if h.Kind == inproc.HoldOutage {
		return h.Until.Sub(now) > retrySoon
	}
	return h.Kind == inproc.HoldUsageLimit || h.Kind == inproc.HoldSecret || h.ReasonCode != ""
}

// holdIntents derives the reply for each of works whose hold is told, for the
// latest person's message in its thread while it waits to be read. It has the
// ID a failed run's reply for that message would, so whichever is told first is
// the only one. set is the entry's settings for the pass.
func (p *Projector) holdIntents(ctx context.Context, set Settings, works []domain.Work) ([]Intent, error) {
	if p.o.Hold == nil || p.o.Pending == nil {
		return nil, nil
	}
	replies := set.FailureReplies
	var out []Intent
	for _, w := range works {
		_, _, own := p.Thread(w)
		if string(w.ScopeID) != set.Scope || w.State != domain.WorkReady || (!own || !replies) && w.RequestedBy == "" || !own && w.ParentID == "" {
			continue
		}
		hold, err := p.held(ctx, w)
		if err != nil {
			p.hostRefused("hold", err)
			continue
		}
		if hold == nil || (!own || !replies) && !overBudget(*hold) || !told(*hold, p.o.Now()) || p.o.Now().Sub(hold.At) > failureWindow {
			continue
		}
		var in *Intent
		if err := p.transact(ctx, func(tx storage.Tx) error {
			var err error
			if own {
				in, err = p.holdIntent(tx, set, w, *hold)
			} else {
				in, err = p.handedOnIntent(tx, set, w, *hold)
			}
			return err
		}); err != nil {
			return nil, err
		}
		if in == nil {
			continue
		}
		if !own {
			out = append(out, *in)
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

// holdIntent is the reply for w's latest person's message, nil when nobody
// wrote or it is already told.
func (p *Projector) holdIntent(tx storage.Tx, set Settings, w domain.Work, hold inproc.HoldStatus) (*Intent, error) {
	last, err := latestAttempt(tx, w.ID)
	if err != nil {
		return nil, err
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
	text, own := set.holdText(w, hold)
	return &Intent{ID: id, Work: w.ID, Execution: last.ID, Channel: channel, Thread: thread,
		Text: text, Mrkdwn: own, Durable: true, Binding: last.ExecutorBinding}, nil
}

// handedOnIntent is the reply that says hold, its person's own budget, holds w,
// which a conversation handed on: once for each limit and time it is used up, in
// the conversation's thread. It is nil when w came from no conversation here, or
// that is told already.
func (p *Projector) handedOnIntent(tx storage.Tx, set Settings, w domain.Work, hold inproc.HoldStatus) (*Intent, error) {
	from, ok, err := storage.Ancestor(tx, w, func(a domain.Work) bool { _, _, ok := p.Thread(a); return ok })
	if err != nil || !ok {
		return nil, err
	}
	last, err := latestAttempt(tx, from.ID)
	if err != nil {
		return nil, err
	}
	channel, thread, _, err := p.threadFor(tx, from, last)
	if err != nil {
		return nil, err
	}
	id := "failure/" + string(w.ID) + "/" + digest(hold.ReasonCode, hold.Detail, hold.ResetsAt.UTC().Format(time.RFC3339))[:16]
	if done, err := p.get(tx, intentKey(id), &intentRecord{}); err != nil || done {
		return nil, err
	}
	text, own := set.holdText(w, hold)
	return &Intent{ID: id, Work: w.ID, Channel: channel, Thread: thread, Text: text, Mrkdwn: own, Durable: true, Binding: last.ExecutorBinding}, nil
}

// resetsAtToken in a failure reply's text is when what the message waits for
// ends: a usage limit's reset, or the end of what a launch was refused for.
const resetsAtToken = "{resets_at}"

// failureText is the entry's reply for a failure's reason, with the reset in
// it when its text asks for one.
func (s Settings) failureText(reason string, resets time.Time) string {
	return s.withReset(s.FailureReply(reason), resets, "when the limit resets")
}

// limitText is the reply for Work held for the budget of the person who asked
// for it, by, in Slack's own syntax: it goes to them by name, since somebody
// else may have written the message it answers.
func limitText(h inproc.HoldStatus, by string) string {
	who, their := "Whoever asked me for this has", "their"
	if user, ok := strings.CutPrefix(by, Type+":"); ok {
		who, their = "<@"+escape(user)+">, you've", "your"
	}
	text := who + " reached " + their + " limit of " + escape(h.Detail) + ", so I've put this on hold. Someone who runs me can let it go on, or raise the limit."
	if !h.ResetsAt.IsZero() {
		text += " The count starts again on " + dateToken(h.ResetsAt) + ", but this stays on hold until they do."
	}
	return text
}

// holdText is the reply for a message of w's that waits on h. A hold's code with no
// words of the entry's gets a sentence of our own around the refusal's text,
// never the entry's general text: nothing went wrong. That sentence is always in
// Slack's own syntax (own), the one its quoted text is escaped for: in a
// markdown block the refusal could make a link.
func (s Settings) holdText(w domain.Work, h inproc.HoldStatus) (text string, own bool) {
	switch h.Kind {
	case inproc.HoldUsageLimit:
		return s.failureText(reasonUsageLimit, h.ResetsAt), false
	case inproc.HoldSecret:
		return s.failureText(domain.FailureSecret, time.Time{}), false
	}
	const unknown = "when that changes"
	if text, ok := s.FailureTexts[h.ReasonCode]; ok {
		return s.withReset(text, h.ResetsAt, unknown), false
	}
	if overBudget(h) {
		return limitText(h, w.RequestedBy), true
	}
	why, when := "", unknown
	if d := strings.TrimRight(strings.Join(strings.Fields(h.Detail), " "), ". "); d != "" {
		// The provider's plain text: nothing in it is a mention or a link.
		why = ": " + escape(d)
	}
	if h.Kind == inproc.HoldOutage {
		// Its run may have been under way.
		return "I can't go on yet" + why + ". I'll carry on by myself once that changes.", true
	}
	if !h.ResetsAt.IsZero() {
		when = dateToken(h.ResetsAt)
	}
	return "I can't start yet" + why + ". I'll carry on by myself " + when + ".", true
}

// withReset is text with resets, or unknown when that isn't known, where it
// asks for it. A text with a time in it is in Slack's own syntax.
func (s Settings) withReset(text string, resets time.Time, unknown string) string {
	if !strings.Contains(text, resetsAtToken) {
		return text
	}
	if resets.IsZero() {
		return strings.ReplaceAll(text, resetsAtToken, unknown)
	}
	if s.Projection.Format != FormatMrkdwn {
		text = toMrkdwn(text)
	}
	return strings.ReplaceAll(text, resetsAtToken, dateToken(resets))
}

// dateToken is t in Slack's own syntax, which shows it in each reader's time
// zone. It isn't one of Slack's _pretty ones: they show "Today" with a capital
// wherever they stand, and a text may have the time in the middle of a sentence.
func dateToken(t time.Time) string {
	return fmt.Sprintf("<!date^%d^{date_short} at {time}|%s>", t.Unix(), t.UTC().Format("2 Jan at 15:04 UTC"))
}

// ownSyntax reports whether in is in Slack's own syntax whatever the entry's
// format: it says so, or is a failure reply with a date token, which a markdown
// block shows as it is written.
func ownSyntax(in Intent) bool {
	return in.Mrkdwn || strings.HasPrefix(in.ID, "failure/") && strings.Contains(in.Text, "<!date^")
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
