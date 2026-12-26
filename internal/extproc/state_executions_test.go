package extproc

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

func (t worksTx) ListExecutions(work domain.ID) ([]domain.Execution, error) {
	var out []domain.Execution
	for _, x := range t.s.xs {
		if x.WorkID == work {
			out = append(out, x)
		}
	}
	*t.s.read += len(out)
	return out, nil
}

func (t worksTx) QueryExecutions(q storage.ExecutionQuery) ([]domain.Execution, error) {
	before := *t.s.read
	xs, err := storage.ScanExecutions(t, q)
	*t.s.read = before + len(xs)
	return xs, err
}

// state.executions sends a caller that asks for pages the attempts after the
// one it names, and reads no others. One that predates pages (#1700) goes on
// getting every attempt, as an array, or an answer too long to send: never
// some of them as though they were all.
func TestStateExecutionsPages(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	const attempts = 9000
	summary := strings.Repeat("s", 2000)
	read, listed := 0, 0
	store := worksStore{t: t, read: &read, listed: &listed, works: []domain.Work{
		{ID: "job", ScopeID: "eng", Kind: "acme.job", State: domain.WorkReady},
		{ID: "short", ScopeID: "eng", Kind: "acme.job", State: domain.WorkReady},
		{ID: "foreign", ScopeID: "gone", Kind: "other.kind", State: domain.WorkRunning}}}
	add := func(work domain.ID, n uint32) {
		store.xs = append(store.xs, domain.Execution{ID: domain.ID(fmt.Sprintf("%s/%d", work, n)), WorkID: work, Attempt: n, State: domain.ExecutionCompleted, Outcome: &domain.Outcome{Kind: domain.OutcomeCompleted, Summary: summary}})
	}
	for n := uint32(1); n <= attempts; n++ {
		add("job", n)
	}
	for n := uint32(1); n <= 3; n++ {
		add("short", n)
	}
	add("foreign", 1)
	m := protocol.Manifest{Protocol: []int{protocol.Version}, Name: "acme", Version: "1.0.0", Command: []string{"./acme"}, Provides: protocol.Provides{Routes: []protocol.RouteDecl{{Handler: "acme"}}, WorkKinds: []protocol.WorkKindDecl{{Kind: "acme.job"}}}}
	s, err := NewService(m, Deps{Store: store, Now: func() time.Time { return now }, Scopes: func() []domain.ID { return []domain.ID{"eng"} }})
	if err != nil {
		t.Fatal(err)
	}
	call := func(p string) (any, []byte, error) {
		read = 0
		out, err := s.Handle(context.Background(), "state.executions", json.RawMessage(p))
		raw, _ := json.Marshal(out)
		return out, raw, err
	}

	out, _, err := call(fmt.Sprintf(`{"id":"job","paged":true,"after":%d}`, attempts-2))
	page, ok := out.(protocol.ExecutionsPage)
	if err != nil || !ok || len(page.Executions) != 2 || page.Executions[0].Attempt != attempts-1 || page.Next != 0 {
		t.Fatalf("the attempts after the checkpoint: %+v %v", page, err)
	}
	if read != 1+2 {
		t.Errorf("read %d records for them, want the Work and the two", read)
	}
	if out, _, err = call(`{"id":"job","paged":true,"order":"-attempt","limit":1}`); err != nil || out.(protocol.ExecutionsPage).Executions[0].Attempt != attempts || read != 2 {
		t.Errorf("the latest attempt: %+v %v, %d records read", out, err, read)
	}
	if _, _, err = call(`{"id":"job","paged":true,"order":"created"}`); protocol.ErrorCode(err) != protocol.CodeInvalid {
		t.Errorf("an order that isn't by attempt: %v, want invalid", err)
	}
	if _, _, err = call(`{"id":"foreign","paged":true}`); protocol.ErrorCode(err) != protocol.CodeNotFound {
		t.Errorf("another scope's Work: %v, want not_found", err)
	}

	// A caller that predates pages.
	out, _, err = call(`{"id":"short"}`)
	if list, ok := out.([]protocol.Execution); err != nil || !ok || len(list) != 3 {
		t.Errorf("without pages: %T %v, want an array of all three", out, err)
	}
	out, raw, err := call(`{"id":"job"}`)
	if list, ok := out.([]protocol.Execution); err != nil || !ok || len(list) != attempts || len(raw) <= protocol.MaxMessageBytes {
		t.Errorf("without pages: %T of %d bytes, %v; want every attempt, though they don't fit a message", out, len(raw), err)
	}
}
