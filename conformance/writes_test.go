package conformance_test

import (
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/extension"
)

// writer is a reference write operation. Each weakening drops one guarantee.
type writer struct {
	// weakenings
	pendsRefusal, hidesReason, retriesRefusal, sticksRefused, dropsLimited, repeatsLost, lostAsRefused bool

	next  conformance.WriteAnswer
	made  int
	state string // "", "pending", "uncertain", "stuck" or "posted"
}

const writeReason = "body is too long"

func (w *writer) send() error {
	a := w.next
	w.next = conformance.WriteAnswer{}
	refuse := func(msg string) error { return &extension.OperationError{Code: "refused", Message: msg} }
	switch {
	case a.Lost:
		w.made++
		w.state = "uncertain"
		if w.lostAsRefused {
			return refuse(writeReason)
		}
		return nil
	case a.Status == 429:
		w.state = "pending"
		if w.dropsLimited {
			w.state = ""
		}
		return nil
	case a.Status != 0:
		switch {
		case w.pendsRefusal:
			w.state = "pending"
			return nil
		case w.retriesRefusal:
			w.state = "pending"
		case w.sticksRefused:
			w.state = "stuck"
		}
		if w.hidesReason {
			return refuse("no")
		}
		return refuse(writeReason)
	}
	w.made++
	w.state = "posted"
	return nil
}

func (w *writer) call() error {
	switch {
	case w.state == "stuck":
		return &extension.OperationError{Code: "uncertain", Message: "it may have been made"}
	case w.state == "" || w.state == "pending" || w.state == "uncertain" && w.repeatsLost:
		return w.send()
	}
	return nil
}

func (w *writer) settle() error {
	if w.state == "pending" {
		_ = w.send()
	}
	return nil
}

func writeFixture(weak writer) func() conformance.WriteFixture {
	return func() conformance.WriteFixture {
		w := weak
		return conformance.WriteFixture{Call: w.call, Answer: func(a conformance.WriteAnswer) { w.next = a }, Reason: writeReason,
			Made: func() int { return w.made }, Settle: w.settle}
	}
}

func TestReferenceWrites(t *testing.T) {
	conformance.RunWrites(t, writeFixture(writer{}))
}

func TestWeakenedWritesAreRejected(t *testing.T) {
	for name, w := range map[string]writer{
		"reports a refusal as pending":     {pendsRefusal: true},
		"hides the service's reason":       {hidesReason: true},
		"tries a refused write again":      {retriesRefusal: true},
		"can't try a refused write again":  {sticksRefused: true},
		"drops a rate-limited write":       {dropsLimited: true},
		"makes a lost write twice":         {repeatsLost: true},
		"reports a lost answer as refused": {lostAsRefused: true},
	} {
		if err := conformance.CheckWrites(writeFixture(w)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// outcomeWriter is a reference projector of one outcome comment. Each
// weakening drops one guarantee.
type outcomeWriter struct {
	// weakenings
	retriesContent, dropsAccess, retriesAtOnce, dropsLimited, repeatsLost bool

	next conformance.WriteAnswer
	now  time.Duration
	due  time.Duration
	done bool
	made int
}

func (w *outcomeWriter) pass(after time.Duration) error {
	w.now += after
	if w.done || w.now < w.due {
		return nil
	}
	a := w.next
	w.next = conformance.WriteAnswer{}
	switch {
	case a.Lost:
		w.made++
		w.done = !w.repeatsLost
	case a.Status == 429:
		w.due, w.done = w.now+30*time.Second, w.dropsLimited
	case a.Status == 403 || a.Status == 404:
		w.due, w.done = w.now+time.Minute, w.dropsAccess
		if w.retriesAtOnce {
			w.due = w.now
		}
	case a.Status != 0:
		w.due, w.done = w.now+time.Minute, !w.retriesContent
	default:
		w.made++
		w.done = true
	}
	return nil
}

func outcomeFixture(weak outcomeWriter) func() conformance.OutcomeFixture {
	return func() conformance.OutcomeFixture {
		w := weak
		return conformance.OutcomeFixture{Answer: func(a conformance.WriteAnswer) { w.next = a }, Made: func() int { return w.made }, Pass: w.pass}
	}
}

func TestReferenceOutcomeWrites(t *testing.T) {
	conformance.RunOutcomeWrites(t, outcomeFixture(outcomeWriter{}))
}

func TestWeakenedOutcomeWritesAreRejected(t *testing.T) {
	for name, w := range map[string]outcomeWriter{
		"tries refused content again":        {retriesContent: true},
		"gives up when access is refused":    {dropsAccess: true},
		"tries a refused connection at once": {retriesAtOnce: true},
		"drops a rate-limited comment":       {dropsLimited: true},
		"publishes a lost comment twice":     {repeatsLost: true},
	} {
		if err := conformance.CheckOutcomeWrites(outcomeFixture(w)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
