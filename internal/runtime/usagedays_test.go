package runtime_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// usageRecorded puts a turn's usage record in the feed, as recordUsageInTx does.
func usageRecorded(t *testing.T, f conformance.RuntimeFixture, id, model string, ended time.Time, usd float64) {
	t.Helper()
	scope := usageScope(t, f)
	data, _ := json.Marshal(domain.UsageRecord{Scope: string(scope), Binding: "agent", Executor: "fake", EndedAt: &ended, Amounts: map[string]float64{"usd": usd, "tokens": 10}, Attribution: map[string]string{"model": model, "billing": "metered"}})
	usageEvent(t, f, scope, id, data)
}

func usageScope(t *testing.T, f conformance.RuntimeFixture) (scope domain.ID) {
	t.Helper()
	routingRead(t, f, func(tx storage.Tx) error {
		scopes, err := tx.ListScopes()
		if err == nil {
			scope = scopes[0].ID
		}
		return err
	})
	return scope
}

func usageEvent(t *testing.T, f conformance.RuntimeFixture, scope domain.ID, id string, data []byte) {
	t.Helper()
	now := f.Clock.Now()
	if err := f.Store.Transact(context.Background(), storage.Guard{Now: now}, func(tx storage.Tx) error {
		e := domain.Event{ID: domain.ID(id), Type: domain.TypeExecutionUsage, Source: "core.execution", DeliveryID: id, OccurredAt: now, ReceivedAt: now, Data: domain.Payload{Schema: domain.SchemaExecutionUsage, Data: data}}
		if _, _, err := runtime.AcceptInTx(tx, scope, e); err != nil {
			return err
		}
		return tx.MarkRouted(e.ID, "", "unmatched")
	}); err != nil {
		t.Fatal(err)
	}
}

func usageDays(t *testing.T, s *runtime.Scheduler, from, to string, sees func(domain.ID) bool) (string, bool) {
	t.Helper()
	days, behind, err := s.UsageDays(context.Background(), from, to, sees)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, d := range days {
		out = append(out, fmt.Sprintf("%s %s %d %v", d.Day, d.Attribution["model"], d.Turns, d.Amounts["usd"]))
	}
	return strings.Join(out, ", "), behind
}

// TestUsageDaysCountEachRecordOnce (#1801): the days say the same before a pass,
// between two of its pages, after it and after another, with a record that can't
// be read among them.
func TestUsageDaysCountEachRecordOnce(t *testing.T) {
	ctx := context.Background()
	f := waitFixture(t, "reopen", waitOptions(true))
	s := f.Driver.(*waitDriver).Scheduler
	at := time.Date(2026, 11, 30, 23, 30, 0, 0, time.UTC)
	usageRecorded(t, f, "u1", "opus", at, 1)
	usageRecorded(t, f, "u2", "opus", at.Add(time.Minute), 2)
	usageEvent(t, f, usageScope(t, f), "odd", []byte(`"nothing"`))
	usageRecorded(t, f, "u3", "haiku", at.Add(time.Minute), 4)
	// The day is UTC's, whatever zone the record's time is in.
	usageRecorded(t, f, "u4", "opus", at.Add(time.Hour).In(time.FixedZone("behind", -5*3600)), 8)
	const want = "2026-11-30 haiku 1 4, 2026-11-30 opus 2 3, 2026-12-01 opus 1 8"
	check := func(when string) {
		t.Helper()
		if got, behind := usageDays(t, s, "2026-11-01", "2026-12-31", everyScope); !sameDays(got, want) || behind {
			t.Fatalf("%s: %s (behind %v), want %s", when, got, behind, want)
		}
	}
	check("before a pass")
	if more, err := s.TallyUsage(ctx, 2); err != nil || !more {
		t.Fatalf("the first page: more %v, %v", more, err)
	}
	check("after a page")
	for range 3 {
		if _, err := s.TallyUsage(ctx, 100); err != nil {
			t.Fatal(err)
		}
	}
	check("after the pass, and again")
	usageRecorded(t, f, "u5", "opus", at.Add(time.Hour), 16)
	if got, _ := usageDays(t, s, "2026-12-01", "2026-12-01", everyScope); got != "2026-12-01 opus 2 24" {
		t.Fatalf("a record since the pass, on its day alone: %s", got)
	}
	if got, _ := usageDays(t, s, "2026-11-01", "2026-12-31", func(domain.ID) bool { return false }); got != "" {
		t.Fatalf("somebody who may read no scope sees %s", got)
	}
	for _, c := range [][2]string{{"2026-12-02", "2026-12-01"}, {"yesterday", "2026-12-01"}, {"2026-12-01", ""}} {
		if _, _, err := s.UsageDays(ctx, c[0], c[1], everyScope); err == nil {
			t.Errorf("from %q to %q was answered", c[0], c[1])
		}
	}
}

// sameDays compares two answers whatever order one day's models are in.
func sameDays(a, b string) bool {
	x, y := strings.Split(a, ", "), strings.Split(b, ", ")
	count := map[string]int{}
	for _, s := range x {
		count[s]++
	}
	for _, s := range y {
		count[s]--
	}
	for _, n := range count {
		if n != 0 {
			return false
		}
	}
	return len(x) == len(y)
}

// An install that archives its Events has its oldest records in the archive when
// it is upgraded, and they are counted too.
func TestUsageDaysCountArchivedRecords(t *testing.T) {
	ctx := context.Background()
	f, archive := passFixture(t)
	at := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	usageRecorded(t, f, "old", "opus", at, 1)
	s := archiveScheduler(t, f, func(o *runtime.SchedulerOptions) { o.EventArchive = archive })
	if pass, err := s.ArchiveEvents(ctx, everything(f), 200); err != nil || pass.Archived != 1 {
		t.Fatalf("pass %+v, %v", pass, err)
	}
	usageRecorded(t, f, "new", "opus", at, 2)
	for _, when := range []string{"before", "after"} {
		if got, _ := usageDays(t, s, "2026-11-30", "2026-11-30", everyScope); got != "2026-11-30 opus 2 3" {
			t.Fatalf("%s the pass: %s", when, got)
		}
		if _, err := s.TallyUsage(ctx, 100); err != nil {
			t.Fatal(err)
		}
	}
}
