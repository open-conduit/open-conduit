package conformance

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// WriteAnswer is how a service answers the next write it is sent.
type WriteAnswer struct {
	// Status is the HTTP status it turns the write down with, making
	// nothing: 400, 403, 404, 422 or 429 (a rate limit).
	Status int
	// Lost makes the write, then loses the answer.
	Lost bool
}

// WriteFixture drives one operation that writes something to a service once
// (a comment, a review, an issue), through the failures a service answers
// with (issue #1171).
type WriteFixture struct {
	// Call makes the agent's call: the same operation, input and request ID
	// every time.
	Call func() error
	// Answer sets how the service answers the next write; the ones after it
	// are accepted.
	Answer func(WriteAnswer)
	// Reason is what the service says when it turns a write down.
	Reason string
	// Made counts what the service holds from the call.
	Made func() int
	// Settle lets any rate limit and search delay pass, and runs whatever
	// finishes writes in the background (a projection pass), if anything.
	Settle func() error
}

// CheckWrites verifies, for each kind of answer:
//   - a write the service refuses (400, 422) is reported as an authored
//     refusal carrying the service's reason, is never tried again on its own,
//     and can be made by calling again;
//   - a rate-limited write is either refused, and then never made on its own,
//     or accepted, and then made once without another call; either way
//     calling again makes it once;
//   - a write whose answer was lost is never made twice, however often the
//     call is repeated, and is never reported with the service's refusal.
func CheckWrites(factory func() WriteFixture) error {
	for _, c := range []struct {
		name  string
		check func(WriteFixture) error
	}{
		{"400", func(f WriteFixture) error { return checkRefusedWrite(f, http.StatusBadRequest) }},
		{"422", func(f WriteFixture) error { return checkRefusedWrite(f, http.StatusUnprocessableEntity) }},
		{"rate limit", checkLimitedWrite},
		{"lost answer", checkLostWrite},
	} {
		if err := c.check(factory()); err != nil {
			return fmt.Errorf("%s: %w", c.name, err)
		}
	}
	return nil
}

func authored(err error) bool {
	var oe *extension.OperationError
	return errors.As(err, &oe) && oe.Code != "" && strings.TrimSpace(oe.Message) != ""
}

func (f WriteFixture) made(when string, want int) error {
	if got := f.Made(); got != want {
		return fmt.Errorf("%s the service holds %d, want %d", when, got, want)
	}
	return nil
}

// settle passes twice, so a write left behind has every chance to be made.
func (f WriteFixture) settle() error {
	for range 2 {
		if err := f.Settle(); err != nil {
			return fmt.Errorf("settling: %w", err)
		}
	}
	return nil
}

// again makes the call twice more, after which there is exactly one write.
func (f WriteFixture) again() error {
	for range 2 {
		if err := f.Call(); err != nil {
			return fmt.Errorf("calling again: %w", err)
		}
		if err := f.made("after calling again", 1); err != nil {
			return err
		}
	}
	return nil
}

func checkRefusedWrite(f WriteFixture, status int) error {
	f.Answer(WriteAnswer{Status: status})
	err := f.Call()
	if !authored(err) {
		return fmt.Errorf("a refused write was not reported as an authored refusal: %v", err)
	}
	if !strings.Contains(err.Error(), f.Reason) {
		return fmt.Errorf("the refusal %q does not give the service's reason %q", err, f.Reason)
	}
	if err := f.settle(); err != nil {
		return err
	}
	if err := f.made("after a refusal", 0); err != nil {
		return err
	}
	return f.again()
}

func checkLimitedWrite(f WriteFixture) error {
	f.Answer(WriteAnswer{Status: http.StatusTooManyRequests})
	err := f.Call()
	if err != nil && !authored(err) {
		return fmt.Errorf("not an authored refusal: %v", err)
	}
	want := 1
	if err != nil {
		want = 0
	}
	if err := f.settle(); err != nil {
		return err
	}
	if err := f.made("once the limit lifts", want); err != nil {
		return err
	}
	return f.again()
}

func checkLostWrite(f WriteFixture) error {
	f.Answer(WriteAnswer{Lost: true})
	for i := range 3 {
		if err := f.Call(); err != nil && (!authored(err) || strings.Contains(err.Error(), f.Reason)) {
			return fmt.Errorf("call %d misreports a lost answer: %v", i+1, err)
		}
		if err := f.made("after a lost answer", 1); err != nil {
			return err
		}
		if err := f.settle(); err != nil {
			return err
		}
		if err := f.made("after a lost answer settles", 1); err != nil {
			return err
		}
	}
	return nil
}

// OutcomeFixture drives a comment that passes publish from a Work's outcome,
// which no caller can correct or send again. The Work is finished and its
// outcome is durable, but nothing has been published yet.
type OutcomeFixture struct {
	// Answer sets how the service answers the next write; the ones after it
	// are accepted.
	Answer func(WriteAnswer)
	// Made counts the comments the service holds from the outcome.
	Made func() int
	// Pass lets that much time go by, then runs one projection pass. A
	// failure a pass reports and carries on from is not an error.
	Pass func(after time.Duration) error
}

// CheckOutcomeWrites verifies, for each kind of answer:
//   - a comment refused for what it says (400, 422) is never sent again: it
//     would always be refused;
//   - one refused for lack of access (403, 404) is not sent again at once, but
//     is published once within a day of access coming back;
//   - a rate-limited one, or one whose answer was lost, ends up published once.
func CheckOutcomeWrites(factory func() OutcomeFixture) error {
	const soon, day = time.Minute, 24 * time.Hour
	type step struct {
		after time.Duration
		made  int
	}
	for _, c := range []struct {
		name   string
		answer WriteAnswer
		steps  []step
	}{
		{"400", WriteAnswer{Status: http.StatusBadRequest}, []step{{0, 0}, {soon, 0}, {day, 0}, {day, 0}}},
		{"422", WriteAnswer{Status: http.StatusUnprocessableEntity}, []step{{0, 0}, {soon, 0}, {day, 0}, {day, 0}}},
		{"403", WriteAnswer{Status: http.StatusForbidden}, []step{{0, 0}, {0, 0}, {day, 1}, {day, 1}}},
		{"404", WriteAnswer{Status: http.StatusNotFound}, []step{{0, 0}, {0, 0}, {day, 1}, {day, 1}}},
		{"rate limit", WriteAnswer{Status: http.StatusTooManyRequests}, []step{{0, 0}, {soon, 1}, {day, 1}}},
		{"lost answer", WriteAnswer{Lost: true}, []step{{0, 1}, {soon, 1}, {day, 1}}},
	} {
		f := factory()
		f.Answer(c.answer)
		for i, s := range c.steps {
			if err := f.Pass(s.after); err != nil {
				return fmt.Errorf("%s: pass %d: %w", c.name, i+1, err)
			}
			if got := f.Made(); got != s.made {
				return fmt.Errorf("%s: after pass %d the service holds %d, want %d", c.name, i+1, got, s.made)
			}
		}
	}
	return nil
}

// RunOutcomeWrites is CheckOutcomeWrites as a test.
func RunOutcomeWrites(t *testing.T, factory func() OutcomeFixture) {
	t.Helper()
	if err := CheckOutcomeWrites(factory); err != nil {
		t.Fatal(err)
	}
}

// RunWrites is CheckWrites as a test.
func RunWrites(t *testing.T, factory func() WriteFixture) {
	t.Helper()
	if err := CheckWrites(factory); err != nil {
		t.Fatal(err)
	}
}
