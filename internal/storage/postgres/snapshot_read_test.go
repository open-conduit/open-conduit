package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// b64 is a record or a KV value as a snapshot's line holds it.
func b64(t testing.TB, v any) string {
	t.Helper()
	b, ok := v.([]byte)
	if !ok {
		var err error
		if b, err = json.Marshal(v); err != nil {
			t.Fatal(err)
		}
	}
	return base64.StdEncoding.EncodeToString(b)
}

// writeSnapshot writes a whole snapshot, its digest right, of the rows tables
// gives for each table that isn't empty, and opens it.
func writeSnapshot(t testing.TB, sequence int, tables map[string]func(row func(...any))) *os.File {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "snapshot"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	hash := sha256.New()
	line := func(v any) {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		b = append(b, '\n')
		hash.Write(b)
		if _, err := f.Write(b); err != nil {
			t.Fatal(err)
		}
	}
	line(snapshotHeader{Format: snapshotFormat, Version: snapshotVersion, Schema: SchemaVersion, Records: RecordFormat})
	for _, spec := range snapshotTables {
		names := make([]string, len(spec.columns))
		for i, c := range spec.columns {
			names[i] = c.name
		}
		line(tableHeader{Table: spec.name, Columns: names})
		n := 0
		row := func(values ...any) { line(values); n++ }
		switch spec.name {
		case "metadata":
			row("record_format", fmt.Sprint(RecordFormat))
			row("schema_version", fmt.Sprint(SchemaVersion))
		case "event_sequence":
			row(1, sequence)
		default:
			if rows := tables[spec.name]; rows != nil {
				rows(row)
			}
		}
		line(tableEnd{Rows: &n})
	}
	b, err := json.Marshal(snapshotEnd{SHA256: hex.EncodeToString(hash.Sum(nil))})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		t.Fatal(err)
	}
	return f
}

// snapshotEvent is an Event, retired or not, as a delivery leaves one.
func snapshotEvent(seq int, id, delivery string, retired bool) domain.AcceptedEvent {
	a := domain.AcceptedEvent{Sequence: uint64(seq), ScopeID: "eng", Routed: true, Retired: retired,
		Event: domain.Event{ID: domain.ID(id), Type: "github.delivery", Source: "github/github.com/octo/repo", DeliveryID: delivery, OccurredAt: time.Unix(int64(seq), 0).UTC()}}
	if !retired {
		a.Event.Data = domain.Payload{Schema: "github.delivery.v1", Data: json.RawMessage(`{"body":"` + strings.Repeat("x", 400) + `"}`)}
	}
	return a
}

// eventRow is an Event's row in events, or in event_tombstones once retired.
func eventRow(t testing.TB, a domain.AcceptedEvent) []any {
	e := a.Event
	if a.Retired {
		return []any{e.ID, e.Source, e.DeliveryID, a.Sequence, b64(t, a)}
	}
	return []any{a.Sequence, e.ID, e.Source, e.DeliveryID, e.Type, e.WorkID, e.ExecutionID, nil, nil, a.Routed, a.RoutedWorkID, a.ScopeID, b64(t, a)}
}

// heldBy is the memory an index of a snapshot of n rows in each table that
// grows with every delivery holds, once what building it took is collected.
func heldBy(t testing.TB, n int) int64 {
	t.Helper()
	f := writeSnapshot(t, 2*n, map[string]func(func(...any)){
		"events": func(row func(...any)) {
			for i := 1; i <= n; i++ {
				row(eventRow(t, snapshotEvent(i, fmt.Sprintf("event-%032d", i), fmt.Sprintf("delivery-%032d", i), false))...)
			}
		},
		"event_tombstones": func(row func(...any)) {
			for i := n + 1; i <= 2*n; i++ {
				row(eventRow(t, snapshotEvent(i, fmt.Sprintf("event-%032d", i), fmt.Sprintf("delivery-%032d", i), true))...)
			}
		},
		"timer_versions": func(row func(...any)) {
			for i := range n {
				row(fmt.Sprintf("timer-%032d", i), 1)
			}
		},
		"kv": func(row func(...any)) {
			for i := range n {
				row("test.kv", b64(t, fmt.Appendf(nil, "key-%032d", i)), b64(t, []byte("value")))
			}
		},
	})
	live := func() int64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.GC()
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}
	before := live()
	s, err := indexSnapshot(f, time.Unix(1, 0))
	if err != nil {
		t.Fatal(err)
	}
	held := live() - before
	runtime.KeepAlive(s)
	return held
}

// Reading a snapshot back holds little for each row, whatever the row holds:
// every backup is read back by the daemon that made it, beside everything
// else it runs. An entry for each row, with its strings, took a daemon with
// half a million Events from 330 MB to 902 MB (#1896).
func TestReadSnapshotHoldsLittleForEachRow(t *testing.T) {
	// Four tables, n rows each. An Event needs two hashes and two sequences
	// (32 bytes, and what a slice grows ahead by), and nothing else a row.
	const n, most = 2_000, 30
	small, large := heldBy(t, n), heldBy(t, 3*n)
	each := float64(large-small) / float64(4*2*n)
	t.Logf("%d rows held %d KB and %d rows %d KB: %.0f bytes for each more", 4*n, small>>10, 4*3*n, large>>10, each)
	if each > most {
		t.Errorf("each row more takes %.0f bytes of memory, want at most %d", each, most)
	}
}

// A read finds its rows wherever they are in the file: at either end of a
// block, in the middle of one, and across several.
func TestReadSnapshotFindsEveryRowAcrossBlocks(t *testing.T) {
	const n = 3_000
	key := func(ns, i int) string { return fmt.Sprintf("key-%d-%06d", i%3, 2*(ns*n+i)) }
	// Every third key shares a prefix, and the keys are in order.
	var keys [2][]string
	for ns := range keys {
		for part := range 3 {
			for i := part; i < n; i += 3 {
				keys[ns] = append(keys[ns], key(ns, i))
			}
		}
	}
	f := writeSnapshot(t, 2*n, map[string]func(func(...any)){
		"events": func(row func(...any)) {
			for i := 1; i <= n; i++ {
				row(eventRow(t, snapshotEvent(2*i, fmt.Sprintf("event-%d", i), fmt.Sprint(i), false))...)
			}
		},
		"kv": func(row func(...any)) {
			for ns := range keys {
				for _, k := range keys[ns] {
					row(fmt.Sprintf("ns-%d", ns), b64(t, []byte(k)), b64(t, []byte("value of "+k)))
				}
			}
		},
	})
	s, err := indexSnapshot(f, time.Unix(1, 0))
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"events", "kv"} {
		if got := len(s.tables[table].blocks); got < 4 {
			t.Fatalf("%s is in %d blocks, which tries too little", table, got)
		}
	}
	tx := snapshotTx{s: s}
	for ns := range keys {
		name := fmt.Sprintf("ns-%d", ns)
		for _, k := range keys[ns] {
			if v, err := tx.Get(name, k); err != nil || string(v) != "value of "+k {
				t.Fatalf("Get(%s, %s) = %q, %v", name, k, v, err)
			}
			if v, err := tx.Get(name, k+"x"); !errors.Is(err, storage.ErrNotFound) {
				t.Fatalf("Get of a key past %s = %q, %v", k, v, err)
			}
		}
		for prefix, want := range map[string][]string{"": keys[ns], "key-1-": keys[ns][n/3 : 2*n/3], "key-3": nil, "a": nil} {
			got, err := tx.List(name, prefix)
			if err != nil || len(got) != len(want) {
				t.Fatalf("List(%s, %q) gave %d entries, want %d (%v)", name, prefix, len(got), len(want), err)
			}
			for i, e := range got {
				if e.Key != want[i] || string(e.Value) != "value of "+want[i] {
					t.Fatalf("List(%s, %q) entry %d is %s = %q, want %s", name, prefix, i, e.Key, e.Value, want[i])
				}
			}
		}
	}
	for i := 1; i <= n; i++ {
		id := domain.ID(fmt.Sprintf("event-%d", i))
		if a, err := tx.Event(id); err != nil || a.Event.ID != id || a.Sequence != uint64(2*i) {
			t.Fatalf("Event(%s) = %s at %d, %v", id, a.Event.ID, a.Sequence, err)
		}
		// From a sequence that is there, and from one that isn't.
		for _, after := range []int{2*i - 1, 2*i - 2} {
			if page, err := tx.Events(uint64(after), 1); err != nil || len(page) != 1 || page[0].Event.ID != id {
				t.Fatalf("Events(%d, 1) = %v, %v, want %s", after, page, err, id)
			}
		}
	}
	for _, after := range []uint64{2 * n, math.MaxInt64, math.MaxUint64} {
		if page, err := tx.Events(after, 0); err != nil || len(page) != 0 {
			t.Fatalf("Events(%d) = %d Events, %v, want none", after, len(page), err)
		}
	}
	if all, err := tx.Events(0, 0); err != nil || len(all) != n {
		t.Fatalf("Events(0) = %d Events, %v, want %d", len(all), err, n)
	}
}

// Events are found by a hash of their ID or delivery, and told apart by what
// they say: when every hash is the same, each is still found as itself, a live
// one before a retired one of the same delivery, and none is taken for a
// repeat of another.
func TestReadSnapshotTellsEventsApartWhenTheirHashesMeet(t *testing.T) {
	was := hashEventKey
	t.Cleanup(func() { hashEventKey = was })
	hashEventKey = func(string, string) uint64 { return 7 }
	f := writeSnapshot(t, 9, map[string]func(func(...any)){
		"events": func(row func(...any)) {
			row(eventRow(t, snapshotEvent(4, "e4", "again", false))...)
			row(eventRow(t, snapshotEvent(5, "e5", "d5", false))...)
		},
		"event_tombstones": func(row func(...any)) {
			row(eventRow(t, snapshotEvent(1, "e1", "again", true))...)
			row(eventRow(t, snapshotEvent(2, "e2", "d2", true))...)
		},
	})
	if err := Backend.ReadSnapshot(context.Background(), f.Name(), time.Unix(1, 0), func(tx storage.Tx) error {
		for id, seq := range map[domain.ID]uint64{"e1": 1, "e2": 2, "e4": 4, "e5": 5} {
			if a, err := tx.Event(id); err != nil || a.Event.ID != id || a.Sequence != seq {
				t.Errorf("Event(%s) = %s at %d, %v", id, a.Event.ID, a.Sequence, err)
			}
		}
		for delivery, id := range map[string]domain.ID{"again": "e4", "d5": "e5", "d2": "e2"} {
			if a, err := tx.EventByDelivery("github/github.com/octo/repo", delivery); err != nil || a.Event.ID != id {
				t.Errorf("EventByDelivery(%s) = %s, %v, want %s", delivery, a.Event.ID, err, id)
			}
		}
		if a, err := tx.Event("e3"); !errors.Is(err, storage.ErrNotFound) {
			t.Errorf("Event(e3) = %s, %v", a.Event.ID, err)
		}
		if a, err := tx.EventByDelivery("elsewhere", "d5"); !errors.Is(err, storage.ErrNotFound) {
			t.Errorf("EventByDelivery of another source = %s, %v", a.Event.ID, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// What a server's constraints would refuse is refused with no server, though
// the file is whole: the index keeps less than the rows, and still knows.
func TestReadSnapshotRefusesWhatAServerWould(t *testing.T) {
	events := func(as ...domain.AcceptedEvent) func(func(...any)) {
		return func(row func(...any)) {
			for _, a := range as {
				row(eventRow(t, a)...)
			}
		}
	}
	timer := func(revision int) map[string]func(func(...any)) {
		return map[string]func(func(...any)){
			"timer_versions": func(row func(...any)) { row("t1", 1); row("t2", 2) },
			"timers": func(row func(...any)) {
				row("t2", b64(t, domain.Timer{ID: "t2", Revision: domain.Revision(revision)}))
			},
		}
	}
	for name, c := range map[string]struct {
		tables map[string]func(func(...any))
		want   string
	}{
		"nothing wrong": {tables: map[string]func(func(...any)){
			"events":           events(snapshotEvent(2, "e2", "d", false), snapshotEvent(3, "e3", "d3", false)),
			"event_tombstones": events(snapshotEvent(1, "e1", "d", true)),
		}},
		"an ID twice": {want: "Event e1 is there twice", tables: map[string]func(func(...any)){
			"events": events(snapshotEvent(2, "e1", "d2", false), snapshotEvent(3, "e1", "d3", false)),
		}},
		"an ID live and retired": {want: "Event e1 is there twice", tables: map[string]func(func(...any)){
			"events":           events(snapshotEvent(2, "e1", "d2", false)),
			"event_tombstones": events(snapshotEvent(1, "e1", "d1", true)),
		}},
		"a delivery twice": {want: "two Events have delivery", tables: map[string]func(func(...any)){
			"events": events(snapshotEvent(2, "e2", "d", false), snapshotEvent(3, "e3", "d", false)),
		}},
		"a delivery retired twice": {want: "two Events have delivery", tables: map[string]func(func(...any)){
			"event_tombstones": events(snapshotEvent(2, "e2", "d", true), snapshotEvent(3, "e3", "d", true)),
		}},
		"a sequence live and retired": {want: "sequence 3 is both live and retired", tables: map[string]func(func(...any)){
			"events":           events(snapshotEvent(1, "e1", "d1", false), snapshotEvent(3, "e3", "d3", false)),
			"event_tombstones": events(snapshotEvent(2, "e2", "d2", true), snapshotEvent(3, "e4", "d4", true)),
		}},
		"a timer at its version":      {tables: timer(2)},
		"a timer at another version":  {want: "timer t2 has no matching version", tables: timer(1)},
		"a timer without any version": {want: "timer t2 has no matching version", tables: map[string]func(func(...any)){"timers": timer(2)["timers"]}},
	} {
		t.Run(name, func(t *testing.T) {
			f := writeSnapshot(t, 9, c.tables)
			err := Backend.ReadSnapshot(context.Background(), f.Name(), time.Unix(1, 0), func(storage.Tx) error { return nil })
			if c.want == "" && err != nil {
				t.Fatalf("refused a good snapshot: %v", err)
			}
			if c.want != "" && (!errors.Is(err, errSnapshot) || !strings.Contains(err.Error(), c.want)) {
				t.Fatalf("read it with %v, want %q", err, c.want)
			}
		})
	}
}

// A value read is the reader's own: changing it changes no later read.
func TestReadSnapshotGivesCopiesOfValues(t *testing.T) {
	f := writeSnapshot(t, 1, map[string]func(func(...any)){
		"kv": func(row func(...any)) { row("ns", b64(t, []byte("k")), b64(t, []byte("value"))) },
	})
	if err := Backend.ReadSnapshot(context.Background(), f.Name(), time.Unix(1, 0), func(tx storage.Tx) error {
		for range 2 {
			v, err := tx.Get("ns", "k")
			if err != nil || !bytes.Equal(v, []byte("value")) {
				return fmt.Errorf("Get = %q, %v", v, err)
			}
			clear(v)
			l, err := tx.List("ns", "")
			if err != nil || len(l) != 1 || string(l[0].Value) != "value" {
				return fmt.Errorf("List = %q, %v", l, err)
			}
			clear(l[0].Value)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
