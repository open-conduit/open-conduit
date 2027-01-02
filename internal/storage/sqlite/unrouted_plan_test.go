package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// TestUnroutedReadsSearchIndexes: the reads routing makes for every Event
// (UnroutedInput, and MarkRouted's check for earlier input) and the
// scheduler's read of its own timer Events (UnroutedOfType) search the
// unrouted backlog's indexes and never scan events, the backlog included,
// so draining a backlog costs each route its Work's own input (#705).
// UnroutedEvents, which reads the whole backlog, is the control.
func TestUnroutedReadsSearchIndexes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conduit.db")
	s, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	plan := func(query string, args []any) string {
		rows, err := db.Query("EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err = rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			out = append(out, detail)
		}
		return strings.Join(out, " | ")
	}
	// backlog is whether a plan reads events other than through the
	// targeted indexes or the primary key: a scan, or a range of the whole
	// backlog's index.
	backlog := func(p string) bool {
		for _, step := range strings.Split(p, " | ") {
			if strings.HasPrefix(step, "SCAN correlations") || strings.HasPrefix(step, "SCAN executions") {
				return true
			}
			if !strings.Contains(step, " events ") && !strings.HasSuffix(step, " events") {
				continue
			}
			if strings.HasPrefix(step, "SCAN") || !strings.Contains(step, "events_unrouted_") && !strings.Contains(step, "INTEGER PRIMARY KEY") {
				return true
			}
		}
		return false
	}
	check := func(label, query string, args []any) {
		t.Helper()
		if p := plan(query, args); backlog(p) {
			t.Errorf("%s reads the backlog: %s", label, p)
		}
	}
	// The usage feed's read searches its type's index from the cursor, in
	// sequence order, so a page never sorts or walks the retained log.
	for _, scopes := range [][]domain.ID{nil, {"a", ""}} {
		q, args := typeEventsQuery(domain.TypeExecutionUsage, scopes, 10, 200)
		if p := plan(q, args); !strings.HasPrefix(p, "SEARCH events USING INDEX events_type (") || !strings.Contains(p, "sequence>?") && !strings.Contains(p, "rowid>?") || strings.Contains(p, "TEMP B-TREE") {
			t.Errorf("the type read with scopes %v: %s", scopes, p)
		}
	}
	// So does a dependency's or a Wait's read of one key.
	if p := plan(correlationEventsQuery, []any{"github", "1", 10, 200}); !strings.HasPrefix(p, "SEARCH events USING INDEX events_key (") || strings.Contains(p, "TEMP B-TREE") {
		t.Errorf("the correlation key read: %s", p)
	}
	// A filtered list's read (QueryEvents) is driven by the narrowest thing
	// it names, whatever else it does: a key's and a Work's Events are
	// gathered from their indexes alone and then read by sequence, already
	// in order, so a page never sorts records or walks the log.
	for _, q := range []struct {
		q    storage.EventQuery
		want []string
	}{
		{storage.EventQuery{Key: "issue/1"}, []string{"INDEX events_key (<expr>=? AND <expr>=? AND sequence>? AND sequence<?)", "INDEX events_key (<expr>=? AND <expr>>? AND <expr><?)"}},
		{storage.EventQuery{Key: "issue/1", Type: "a.b", Within: []domain.ID{"a", ""}}, []string{"INDEX events_key ("}},
		{storage.EventQuery{WorkID: "w"}, []string{"INDEX events_work (<expr>=? AND sequence>? AND sequence<?)", "INDEX events_routed_work (<expr>=? AND sequence>? AND sequence<?)"}},
		{storage.EventQuery{WorkID: "w", Type: "a.b", Within: []domain.ID{"a", ""}}, []string{"INDEX events_work ("}},
	} {
		for _, newest := range []bool{false, true} {
			q.q.Newest, q.q.Limit = newest, 200
			query, args := liveEventFields.query("record", q.q)
			p := plan(query, args)
			ok := strings.HasPrefix(p, "SEARCH events USING INTEGER PRIMARY KEY (rowid=?)") && !strings.Contains(p, "SCAN events") && !strings.Contains(p, "TEMP B-TREE")
			for _, want := range q.want {
				ok = ok && strings.Contains(p, "COVERING "+want)
			}
			if !ok {
				t.Errorf("the event query %+v: %s", q.q, p)
			}
		}
	}
	for _, newest := range []bool{false, true} {
		for _, source := range []string{"", "github"} { // which no index leads with in order of sequence
			q, args := liveEventFields.query("record", storage.EventQuery{Type: domain.TypeExecutionUsage, Source: source, Within: []domain.ID{"a", ""}, Newest: newest, Limit: 200})
			if p := plan(q, args); !strings.HasPrefix(p, "SEARCH events USING INDEX events_type (<expr>=? AND sequence>? AND sequence<?)") || strings.Contains(p, "TEMP B-TREE") {
				t.Errorf("the event query of a type and source %q, newest %v: %s", source, newest, p)
			}
		}
	}
	keys := []domain.CorrelationKey{{Source: "github", ExternalID: "1"}, {Source: "slack", ExternalID: "2"}}
	for _, target := range []storage.InputTarget{{Work: "w", Keys: keys}, {Work: "w"}, {Keys: keys[:1]}} {
		for _, bounds := range [][2]uint64{{0, 0}, {10, 500}} {
			query, args := unroutedInput(target, []string{"x1", "x2"}, false, bounds[0], bounds[1])
			check(fmt.Sprintf("UnroutedInput %+v %v", target, bounds), query, args)
			// A Work with too many attempts to name has the unrouted events
			// that name one read instead.
			if target.Work == "" {
				continue
			}
			query, args = unroutedInput(target, nil, true, bounds[0], bounds[1])
			check(fmt.Sprintf("UnroutedInput of many attempts %+v %v", target, bounds), query, args)
		}
	}
	query, args := unroutedOfType([]string{"core.retry.due", domain.TypeExecutionTimeout})
	check("UnroutedOfType", query, args)
	query, args = earlierInput("w", keys, 10)
	check("MarkRouted's earlier input", query, args)
	if p := plan("SELECT record FROM events WHERE sequence>? AND "+unrouted+" ORDER BY sequence LIMIT ?", []any{0, -1}); !backlog(p) {
		t.Errorf("control: UnroutedEvents does not read the backlog: %s", p)
	}
}
