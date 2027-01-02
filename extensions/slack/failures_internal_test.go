package slack

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/storage"
)

// failedStore holds one failed attempt and the message it ran for, and calls
// during as each transaction begins.
type failedStore struct {
	storage.Store
	tx     failedTx
	during func()
}

func (s failedStore) Transact(_ context.Context, _ storage.Guard, fn func(storage.Tx) error) error {
	s.during()
	return fn(s.tx)
}

type failedTx struct {
	storage.Tx
	x       domain.Execution
	message domain.AcceptedEvent
}

func (t failedTx) ListExecutions(domain.ID) ([]domain.Execution, error) {
	return []domain.Execution{t.x}, nil
}
func (t failedTx) WorkEvents(domain.ID, uint64, int) ([]domain.AcceptedEvent, error) {
	return []domain.AcceptedEvent{t.message}, nil
}
func (failedTx) Get(string, string) ([]byte, error) { return nil, storage.ErrNotFound }
func (failedTx) Put(string, string, []byte) error   { return nil }

// An apply that turns the replies off in the middle of a pass doesn't leave
// the pass a reply with no text, which would be recorded and never posted.
func TestFailureRepliesTurnedOffInTheMiddleOfAPass(t *testing.T) {
	const ns, channel, ts = "slack/T0TEAM", "C0A", "1794597000.000001"
	now := time.Unix(1794597060, 0)
	payload, _ := json.Marshal(MessagePayload{Channel: channel, TS: ts})
	w := domain.Work{ID: "w", ScopeID: "support", State: domain.WorkReady, CorrelationKeys: []domain.CorrelationKey{{Source: ns, ExternalID: ThreadKey(channel, ts)}}}
	tx := failedTx{x: domain.Execution{ID: "x", WorkID: w.ID, Attempt: 1, State: domain.ExecutionFailed, UpdatedAt: now}}
	tx.message.Sequence, tx.message.Routed, tx.message.RoutedWorkID = 1, true, w.ID
	tx.message.Event = domain.Event{ID: "e", Type: TypeMessageHuman, Source: ns, Data: domain.Payload{Schema: SchemaMessage, Data: payload}}

	p := &Projector{ns: projectionNamespace(ns), settings: live(Settings{Namespace: ns, Scope: "support", FailureReplies: true, FailureText: "It broke."})}
	p.o = ProjectorOptions{Now: func() time.Time { return now },
		Store: failedStore{tx: tx, during: func() { p.settings.set(Settings{Namespace: ns, Scope: "support"}) }},
		Retry: func(context.Context, domain.ID) (inproc.RetryStatus, bool, error) {
			return inproc.RetryStatus{Execution: "x", Blocked: true, Exhausted: true}, true, nil
		}}
	got, err := p.failureIntents(context.Background(), []domain.Work{w})
	if err != nil || len(got) != 1 || got[0].Text != "It broke." {
		t.Fatalf("the pass under way: %+v %v", got, err)
	}
	if got, err = p.failureIntents(context.Background(), []domain.Work{w}); err != nil || len(got) != 0 {
		t.Fatalf("the next pass: %+v %v", got, err)
	}
}
