package email

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// Checks are doctor's: email, how each entry's mail is doing and what became of
// what arrived, and email_auth, which signs in.
func (x *Extension) Checks() []inproc.Check {
	return []inproc.Check{{Run: x.check}, {Deep: true, Run: x.authCheck}, inproc.ConfigCheck(reviewConfig)}
}

var rank = map[string]int{inproc.CheckOK: 0, inproc.CheckInfo: 1, inproc.CheckWarn: 2, inproc.CheckFail: 3}

func raiser(check *inproc.CheckResult) func(status, code string) {
	return func(status, code string) {
		if rank[status] > rank[check.Status] {
			check.Status, check.Code = status, code
		}
	}
}

// lately is how far back check looks at what became of mail.
const lately = 7 * day

// check says, for each entry, whether its mail is being read and sent, and how
// many messages of the last week weren't heard and why, with the latest of
// each reason. It calls no service.
func (x *Extension) check(ctx context.Context, _ protocol.CheckConfig) inproc.CheckResult {
	check := inproc.CheckResult{Name: Type, Status: inproc.CheckOK, Code: "ok"}
	raise := raiser(&check)
	x.mu.Lock()
	failed := maps.Clone(x.failed)
	x.mu.Unlock()
	entries := x.list()
	if len(entries) == 0 && len(failed) == 0 {
		check.Status, check.Code, check.Detail = inproc.CheckInfo, "not_configured", "no email entries are configured"
		return check
	}
	for _, name := range slices.Sorted(maps.Keys(failed)) {
		raise(inproc.CheckFail, failed[name])
		check.Items = append(check.Items, name+": not registered ("+failed[name]+")")
	}
	for _, e := range entries {
		notes := append(e.transportNotes(raise), e.mailNotes(ctx, raise)...)
		check.Items = append(check.Items, e.name+": "+strings.Join(notes, "; "))
	}
	return check
}

// transportNotes say whether the entry's mail comes and goes.
func (e *entry) transportNotes(raise func(status, code string)) []string {
	set, h, now := e.settings(), e.health(), e.x.now()
	notes := []string{strings.Join(set.Addresses[:min(len(set.Addresses), 5)], ", ")}
	if n := len(set.Addresses) - 5; n > 0 {
		notes[0] += fmt.Sprintf(" and %d more", n)
	}
	if _, ok := e.mail().(*platform); ok {
		notes = append(notes, "mail is handed over at POST /"+e.name)
	} else {
		switch {
		case h.code != "":
			raise(inproc.CheckFail, h.code)
			notes = append(notes, "the mailbox isn't being read: "+h.detail)
			if h.due.After(now) {
				notes = append(notes, "tried again at "+stamp(h.due))
			}
		case h.read.IsZero():
			notes = append(notes, "the mailbox hasn't been read yet")
		case h.listening:
			notes = append(notes, "mailbox last read "+stamp(h.read)+", and its server tells of new mail")
		default:
			notes = append(notes, "mailbox last read "+stamp(h.read)+", on an interval")
		}
	}
	if h.checking > 0 {
		raise(inproc.CheckWarn, "senders_unchecked")
		notes = append(notes, fmt.Sprintf("%s for DNS to answer, to check who sent it, for up to %d hours", counted(h.checking, "message waits", "messages wait"), checkFor/time.Hour))
	}
	if h.refused != "" {
		raise(inproc.CheckFail, "deliveries_refused")
		notes = append(notes, h.refused+" (is the source registered? see extension_ingress)")
	}
	if h.sending != "" {
		raise(inproc.CheckFail, "outbox_unreadable")
		notes = append(notes, h.sending)
	}
	if e.x.dry(set) {
		notes = append(notes, "dry run (sends nothing)")
	}
	return notes
}

// mailNotes say what became of the last week's mail.
func (e *entry) mailNotes(ctx context.Context, raise func(status, code string)) []string {
	now := e.x.now()
	var got []record
	var waiting, lost []outgoing
	if err := e.view(ctx, func(tx storage.Tx) (err error) {
		if got, err = e.book.since(tx, now.Add(-lately), now.Add(time.Second)); err != nil {
			return err
		}
		waiting, lost, err = e.book.unsettled(tx, now.Add(-lately))
		return err
	}); err != nil {
		raise(inproc.CheckWarn, "state_unreadable")
		return []string{"what became of its mail couldn't be read"}
	}
	heard, by := 0, map[string][]record{}
	for _, r := range got {
		switch {
		case r.Heard:
			heard++
		case r.Agent == nil && (r.Kind != TypeMessageAgent || r.Ref != ""):
			// Not one the daemon sent, which isn't news.
			by[r.Reason] = append(by[r.Reason], r)
		}
	}
	notes := []string{fmt.Sprintf("%s heard in the last 7 days", counted(heard, "message", "messages"))}
	if _, ok := e.mail().(*mailbox); ok && heard == 0 {
		notes[0] += " (doctor --check-secrets also looks in the mailbox's spam folder)"
	}
	for _, reason := range slices.SortedFunc(maps.Keys(by), func(a, b string) int {
		if d := len(by[b]) - len(by[a]); d != 0 {
			return d
		}
		return strings.Compare(a, b)
	}) {
		last := by[reason][len(by[reason])-1]
		notes = append(notes, fmt.Sprintf("%d not heard, %s (the last from %s at %s: %s)", len(by[reason]), reason, last.From.Address, stamp(last.Arrived), last.Detail))
		switch reason {
		case ReasonOverLimit:
			raise(inproc.CheckWarn, reason)
		case ReasonUncheckable:
			raise(inproc.CheckWarn, reason)
		}
	}
	if n := len(waiting); n > 0 {
		raise(inproc.CheckWarn, "answers_waiting")
		last := waiting[n-1]
		notes = append(notes, fmt.Sprintf("%s to be sent (%s), tried again at %s", counted(n, "answer waits", "answers wait"), last.Detail, stamp(last.NextAt)))
	}
	if n := len(lost); n > 0 {
		raise(inproc.CheckWarn, "answers_not_sent")
		last := slices.MaxFunc(lost, func(a, b outgoing) int { return a.CreatedAt.Compare(b.CreatedAt) })
		notes = append(notes, fmt.Sprintf("%s sent in the last 7 days, or may not have been (the last to %s at %s: %s)", counted(n, "answer wasn't", "answers weren't"), names(last.To), stamp(last.CreatedAt), last.Detail))
	}
	return notes
}

func counted(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// authCheck signs in to each entry's mail servers, or its platform. It says
// when mail the entry would hear is in the mailbox's spam folder, and when an
// entry hears anyone at all on a binding with nothing around it.
func (x *Extension) authCheck(ctx context.Context, cfg protocol.CheckConfig) inproc.CheckResult {
	check := inproc.CheckResult{Name: Type + "_auth", Status: inproc.CheckOK, Code: "verified"}
	raise := raiser(&check)
	entries := x.list()
	if len(entries) == 0 {
		check.Status, check.Code, check.Detail = inproc.CheckInfo, "not_configured", "no email entries are configured"
		return check
	}
	looking, done := context.WithTimeout(ctx, spamTime)
	defer done()
	for _, e := range entries {
		limited, cancel := context.WithTimeout(ctx, 30*time.Second)
		said, err := e.mail().check(limited)
		cancel()
		if err != nil {
			var code string
			code, said = failure(err)
			raise(inproc.CheckFail, code)
		} else if m, ok := e.mail().(*mailbox); ok {
			if note := m.spamNote(looking, e.settings(), x.now(), raise); note != "" {
				said += "; " + note
			}
		}
		if e.settings().AdmitsAnyone() {
			if open := inproc.Unconfined(cfg, string(e.scope), Type); len(open) > 0 {
				raise(inproc.CheckWarn, inproc.CodeOutsideUnconfined)
				said += "; " + inproc.OutsideUnconfined([]string{`"*", anyone with an email address`}, open)
			}
		}
		check.Items = append(check.Items, e.name+": "+said)
	}
	return check
}
