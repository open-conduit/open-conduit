package integration_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// An agent waits for a time alone by giving a timeout and nothing to match, in
// any of the ways agents write that (#1974). News of the Work doesn't end the
// wait, and the time does. Work that owns no key can wait so too.
func TestAgentWaitsForATimeAlone(t *testing.T) {
	ctx := context.Background()
	key := &client.Key{Source: "ops", ExternalID: "thread-1"}
	for name, c := range map[string]struct {
		input string
		key   *client.Key
	}{
		"no match":         {`{"timeout_seconds":15}`, key},
		"an empty match":   {`{"match":{},"timeout_seconds":15}`, key},
		"empty lists":      {`{"match":{"types":[],"keys":[]},"timeout_seconds":15}`, key},
		"Work with no key": {`{"timeout_seconds":15}`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			h := newManagementHarness(t)
			root, err := h.operatorClient().SubmitEvent(ctx, client.EventRequest{ScopeID: "ops", Type: "operator.requested", DeliveryID: "thread", CorrelationKey: c.key}, "root")
			if err != nil {
				t.Fatal(err)
			}
			work := domain.ID(root.RoutedWorkID)
			attempt, err := h.scheduler.Start(ctx, work)
			if err != nil {
				t.Fatal(err)
			}
			token := <-h.tokens
			declared, err := h.execClient(token, token).ToolbeltCall(ctx, client.ToolCall{Operation: "wait", Input: json.RawMessage(c.input)})
			if err != nil || declared.Wait == nil {
				t.Fatalf("the wait was refused: %v", err)
			}
			if err = h.scheduler.Complete(ctx, attempt.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}); err != nil {
				t.Fatal(err)
			}
			timers, err := runtime.NewTimers(h.store, h.clock.Now, runtime.TimerOptions{})
			if err != nil {
				t.Fatal(err)
			}
			state := func() (w domain.Work) {
				t.Helper()
				if _, err := h.scheduler.Poll(ctx, timers, 100); err != nil {
					t.Fatal(err)
				}
				if err := storage.View(ctx, h.store, h.clock.Now(), func(tx storage.Tx) (err error) { w, err = tx.Work(work); return err }); err != nil {
					t.Fatal(err)
				}
				return w
			}
			if c.key != nil {
				if _, err = h.operatorClient().SubmitEvent(ctx, client.EventRequest{ScopeID: "ops", Type: "operator.note", DeliveryID: "note", CorrelationKey: c.key}, "note"); err != nil {
					t.Fatal(err)
				}
			}
			h.clock.Advance(14 * time.Second)
			if w := state(); w.State != domain.WorkWaiting {
				t.Fatalf("after 14 of 15 seconds the Work is %s", w.State)
			}
			h.clock.Advance(time.Second)
			if w := state(); w.State != domain.WorkReady {
				t.Fatalf("after 15 seconds the Work is %s", w.State)
			}
			next, err := h.scheduler.Start(ctx, work)
			if err != nil {
				t.Fatal(err)
			}
			if err = storage.View(ctx, h.store, h.clock.Now(), func(tx storage.Tx) error {
				wait, err := tx.Wait(domain.ID(declared.Wait.ID))
				if err != nil {
					return err
				}
				woke, err := tx.Event(wait.WakeEventID)
				if err == nil && woke.Event.Type != domain.TypeWaitTimeout {
					t.Errorf("the wait ended with %s", woke.Event.Type)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			// The news it slept through is in the turn it wakes to.
			if got := len(next.Request.Inputs); c.key != nil && got != 2 {
				t.Errorf("the next turn reads %d Events, want the note and the time", got)
			}
		})
	}
}

// A wait that could never end, or that names what no Event is called, is
// refused with what to send instead, and the agent can still send it (#1974).
func TestRefusedWaitSaysWhatToSend(t *testing.T) {
	ctx := context.Background()
	h := newManagementHarness(t)
	root, err := h.operatorClient().SubmitEvent(ctx, client.EventRequest{ScopeID: "ops", Type: "operator.requested", DeliveryID: "thread", CorrelationKey: &client.Key{Source: "ops", ExternalID: "thread-1"}}, "root")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.scheduler.Start(ctx, domain.ID(root.RoutedWorkID)); err != nil {
		t.Fatal(err)
	}
	token := <-h.tokens
	agent := h.execClient(token, token)
	wait := func(input string) error {
		_, err := agent.ToolbeltCall(ctx, client.ToolCall{Operation: "wait", Input: json.RawMessage(input)})
		return err
	}
	for input, want := range map[string]string{
		`{}`:                     "give timeout_seconds alone to wait for a time",
		`{"match":{"types":[]}}`: "give timeout_seconds alone to wait for a time",
		`{"match":{"types":["*"]},"timeout_seconds":15}`:              "leave match out and give timeout_seconds",
		`{"match":{"types":["operator.*"]},"timeout_seconds":15}`:     "can't have a wildcard",
		`{"match":{"types":["reply"]}}`:                               "must have a namespace before a dot",
		`{"timeout_seconds":31536001}`:                                "timeout_seconds must be 1 to 31536000",
		`{"match":{"types":["operator.reply"]},"timeout_seconds":-1}`: "timeout_seconds must be positive",
	} {
		if err := wait(input); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", input, err, want)
		}
	}
	if err := wait(`{"timeout_seconds":31536000}`); err != nil {
		t.Errorf("the longest wait, after the refusals: %v", err)
	}
}
