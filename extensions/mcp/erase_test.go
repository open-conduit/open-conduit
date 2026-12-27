package mcp

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// Erasing ended Work takes what the servers said out of its calls' marks, which
// still say that each was sent, and names the keys its event waits and tasks
// were on, though those records went when it ended. Other Work's stay.
func TestEraseWork(t *testing.T) {
	ctx := context.Background()
	f := newTaskFixture(t, false)
	clk := &clock{now: t0}
	b := New(Options{Now: clk.Now})
	defer b.Close()
	b.Configure([]ConfiguredEntry{{Scope: "org", Name: "ci", Type: StdioType, Config: f.cfg}})
	h := newEventsHost(t)
	want := []domain.CorrelationKey{f.started(t, b, h, clk).Dependencies[0].SourceKey}
	h.finish("w1", domain.WorkCompleted)
	clk.Add(doneRecheck)
	if _, err := b.Tick(ctx, h); err != nil {
		t.Fatal(err)
	}

	events := newEventFixture(t, serverEvents("poll"))
	cfg := events.stdio(t, emailEvent())
	b.Configure([]ConfiguredEntry{{Scope: "org", Name: "mail", Type: StdioType, Config: cfg}})
	plan, err := b.Wait(ctx, h, extension.Authority{WorkID: "w1", ScopeID: "org"}, waitCall(StdioType, "mail", cfg, "email_received_wait", `{"reason":"the reply from Sam","arguments":{"from":"sam@example.com"}}`))
	if err != nil {
		t.Fatal(err)
	}
	want = append(want, plan.Dependencies[0].SourceKey)

	const word = "zanzibar"
	for work, key := range map[domain.ID]string{"w1": "ours", "w2": "theirs"} {
		m, r := conformance.Said[callMark](word), conformance.Said[taskRecord](word)
		m.Work, m.Done, m.Kept, r.Work = work, true, true, work
		for ns, record := range map[string]any{CallsNamespace: m, TasksNamespace: r} {
			if err := h.Update(ctx, ns, key, func([]byte, bool) ([]byte, error) { return json.Marshal(record) }); err != nil {
				t.Fatal(err)
			}
		}
	}
	for range 2 {
		keys, err := b.EraseWork(ctx, h, "w1")
		if err != nil {
			t.Fatal(err)
		}
		order := func(a, b domain.CorrelationKey) int { return strings.Compare(a.Source, b.Source) }
		slices.SortFunc(keys, order)
		slices.SortFunc(want, order)
		if !reflect.DeepEqual(keys, want) {
			t.Fatalf("keys %v, want %v", keys, want)
		}
	}
	says := func(ns, key string) (fields []string) {
		raw, _, err := h.Get(ctx, ns, key)
		if err != nil {
			t.Fatal(err)
		}
		var record map[string]any
		if err = json.Unmarshal(raw, &record); err != nil {
			t.Fatal(err)
		}
		for name, v := range record {
			if s, _ := v.(string); strings.Contains(s, word) {
				fields = append(fields, name)
			}
		}
		slices.Sort(fields)
		return fields
	}
	for at, stay := range map[[2]string][]string{
		{CallsNamespace, "ours"}:   {"at", "code", "schema", "task"},
		{CallsNamespace, "theirs"}: {"at", "code", "input", "message", "output", "schema", "task"},
		{TasksNamespace, "ours"}:   {"entry", "operation", "scope", "status", "task_id", "tool", "updated"},
		{TasksNamespace, "theirs"}: {"entry", "operation", "scope", "status", "status_message", "task_id", "tool", "updated"},
	} {
		if got := says(at[0], at[1]); !reflect.DeepEqual(got, stay) {
			t.Errorf("%v still says it in %v, want %v", at, got, stay)
		}
	}
	var mark callMark
	raw, _, _ := h.Get(ctx, CallsNamespace, "ours")
	if json.Unmarshal(raw, &mark) != nil || !mark.Done || mark.Kept {
		t.Fatalf("the call may be sent again: %+v", mark)
	}
	if keys, err := b.EraseWork(ctx, h, "w3"); err != nil || len(keys) != 0 {
		t.Fatalf("Work it knows nothing of: %v %v", keys, err)
	}
}
