package protocol_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// padding is what a row is made large with, cut to size.
var padding = strings.Repeat("x", protocol.MaxStatePageBytes+1)

// sentSize is how many bytes page is as it is sent. It leaves an x of each of
// its rows' padding and reads the rest into back as its reader would: padding
// is sent as it is, a byte to a byte, and under the race detector encoding and
// reading tens of MiB of it again is most of what a test costs (#1821).
func sentSize(t *testing.T, page, back any, padded ...*string) int {
	t.Helper()
	cut := 0
	for _, p := range padded {
		if len(*p) > 1 {
			cut += len(*p) - 1
			*p = "x"
		}
	}
	raw, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, back); err != nil {
		t.Fatal(err)
	}
	return cut + len(raw)
}

// stateRows is a log and a list of Work whose records are of these sizes, and
// how many of them were read.
type stateRows struct {
	sizes []int
	read  int
}

func (r *stateRows) events(after uint64, limit int) ([]protocol.AcceptedEvent, error) {
	var out []protocol.AcceptedEvent
	for i := int(after); i < len(r.sizes) && len(out) < limit; i++ {
		out = append(out, protocol.AcceptedEvent{Sequence: uint64(i + 1), Event: protocol.Event{DeliveryID: padding[:r.sizes[i]]}})
	}
	r.read += len(out)
	return out, nil
}

func (r *stateRows) works(q storage.WorkQuery) ([]domain.Work, error) {
	var all []domain.Work
	for i, size := range r.sizes {
		// In pairs of one time, which the ID then orders.
		all = append(all, domain.Work{ID: domain.ID(fmt.Sprintf("%05d", i+1)), CreatedAt: time.Unix(int64(i/2), 0).UTC(), LatestExecutor: padding[:size]})
	}
	page, _ := storage.SelectWorks(all, q)
	r.read += len(page)
	return page, nil
}

// statePage is one page of either: its rows by number, its size as it is
// sent, and the request for the next, if it says there may be more.
type statePage struct {
	rows []int
	size int
	next *protocol.StateParams
}

func stateReads(t *testing.T, r *stateRows) map[string]func(protocol.StateParams) statePage {
	works := func(p protocol.StateParams) (out statePage) {
		page, err := p.WorksPage(r.works)
		if err != nil {
			t.Fatal(err)
		}
		var padded []*string
		for i := range page.Works {
			padded = append(padded, &page.Works[i].LatestExecutor)
		}
		var back protocol.WorksPage
		out.size = sentSize(t, page, &back, padded...)
		for _, w := range back.Works {
			var n int
			_, _ = fmt.Sscanf(w.ID, "%d", &n)
			out.rows = append(out.rows, n)
		}
		if back.Next != nil {
			p.Cursor = back.Next
			out.next = &p
		}
		return out
	}
	return map[string]func(protocol.StateParams) statePage{
		"events": func(p protocol.StateParams) (out statePage) {
			page, err := p.EventsPage(r.events)
			if err != nil {
				t.Fatal(err)
			}
			var padded []*string
			for i := range page.Events {
				padded = append(padded, &page.Events[i].Event.DeliveryID)
			}
			var back protocol.EventsPage
			out.size = sentSize(t, page, &back, padded...)
			for _, e := range back.Events {
				out.rows = append(out.rows, int(e.Sequence))
			}
			if back.Next != 0 {
				p.After = back.Next
				out.next = &p
			}
			return out
		},
		"works": works,
		"works, latest first": func(p protocol.StateParams) statePage {
			p.Order = string(storage.WorkCreatedDesc)
			return works(p)
		},
	}
}

// A page of Events or of Work fits a message with room to spare, holds a row
// larger than that on its own, and says where the next starts whenever there
// may be more; following that reads every row once, in order (#1710).
func TestStatePagesFitAMessage(t *testing.T) {
	r := &stateRows{}
	const rows, large = 10, 9 // 17 MiB, more than a message holds
	for i := range rows {
		size := 1 << 20
		if i == large-1 {
			size = protocol.MaxStatePageBytes + 1
		}
		r.sizes = append(r.sizes, size)
	}
	for name, read := range stateReads(t, r) {
		t.Run(name, func(t *testing.T) {
			r.read = 0
			var got []int
			pages := 0
			for p := (&protocol.StateParams{Paged: true}); p != nil; pages++ {
				page := read(*p)
				if alone := slices.Equal(page.rows, []int{large}); page.size > protocol.MaxStatePageBytes+1024 && !alone || slices.Contains(page.rows, large) && !alone {
					t.Errorf("page %d of rows %v is %d bytes", pages, page.rows, page.size)
				}
				got, p = append(got, page.rows...), page.next
			}
			want := make([]int, rows)
			for i := range want {
				want[i] = i + 1
			}
			if strings.Contains(name, "latest") {
				slices.Reverse(want)
			}
			if !slices.Equal(got, want) || pages != 4 {
				t.Errorf("%d pages read %v, want %v in 4", pages, got, want)
			}
		})
	}
}

func TestStatePageReadsAboutWhatItHolds(t *testing.T) {
	small := &stateRows{sizes: make([]int, 2500)}
	large := &stateRows{sizes: slices.Repeat([]int{64 << 10}, 2500)}
	for _, c := range []struct {
		name  string
		rows  *stateRows
		limit int
		len   int
		more  bool
		read  int // at most
	}{
		{"a limit", small, 150, 150, true, 150},
		{"one", small, 1, 1, true, 1},
		{"no limit", small, 0, 1000, true, 1000},
		{"more than a page", small, 5000, 1000, true, 1000},
		// 127 of them and their field names are 8 MiB.
		{"large rows", large, 1000, 127, true, 200},
		{"the end", &stateRows{sizes: make([]int, 7)}, 1000, 7, false, 7},
		{"none", &stateRows{}, 1000, 0, false, 0},
	} {
		for name, read := range stateReads(t, c.rows) {
			c.rows.read = 0
			page := read(protocol.StateParams{Paged: true, Limit: c.limit})
			if len(page.rows) != c.len || (page.next != nil) != c.more || c.rows.read > c.read {
				t.Errorf("%s, %s: %d rows, more %v, %d read; want %d, %v and at most %d read", name, c.name, len(page.rows), page.next != nil, c.rows.read, c.len, c.more, c.read)
			}
		}
	}
	if _, err := (protocol.StateParams{Order: "sideways"}).WorksPage(small.works); !errors.Is(err, storage.ErrInvalid) {
		t.Errorf("an unknown order: %v, want invalid", err)
	}
}

// A host that predates these pages answers a bare array, whatever it is asked.
func TestStatePagesReadAnEarlierHostsArray(t *testing.T) {
	var events protocol.EventsPage
	if err := json.Unmarshal([]byte(` [{"sequence":2},{"sequence":3}]`), &events); err != nil || len(events.Events) != 2 || events.Events[1].Sequence != 3 || events.Next != 0 {
		t.Errorf("%+v %v", events, err)
	}
	var works protocol.WorksPage
	if err := json.Unmarshal([]byte(`[{"id":"a"}]`), &works); err != nil || len(works.Works) != 1 || works.Works[0].ID != "a" || works.Next != nil {
		t.Errorf("%+v %v", works, err)
	}
	if err := errors.Join(json.Unmarshal([]byte(`null`), &events), json.Unmarshal([]byte(`null`), &works)); err != nil || len(events.Events)+len(works.Works) != 0 {
		t.Errorf("null: %+v %+v %v", events, works, err)
	}
}
