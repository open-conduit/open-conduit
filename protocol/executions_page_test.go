package protocol_test

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// numbered is a Work's attempts by number, each with an outcome of size
// bytes, and how many were read.
type numbered struct {
	sizes []int
	read  int
}

func (n *numbered) query(q storage.ExecutionQuery) ([]domain.Execution, error) {
	xs, err := storage.ScanExecutions(n, q)
	n.read += len(xs)
	return xs, err
}
func (n *numbered) ListExecutions(work domain.ID) ([]domain.Execution, error) {
	var xs []domain.Execution
	for i, size := range n.sizes {
		xs = append(xs, domain.Execution{WorkID: work, Attempt: uint32(i + 1), State: domain.ExecutionCompleted, Outcome: &domain.Outcome{Kind: domain.OutcomeCompleted, Summary: padding[:size]}})
	}
	return xs, nil
}
func (*numbered) Work(domain.ID) (domain.Work, error) { return domain.Work{}, storage.ErrNotFound }

// A page of attempts fits a message with room to spare, holds one larger than
// that on its own, and says where the next starts whenever it stopped short of
// what was asked; following it reads every attempt once, either way.
func TestExecutionsPagesFitAMessage(t *testing.T) {
	const attempts, large = 10, 9 // 17 MiB, more than a message holds
	n := &numbered{}
	for i := range attempts {
		size := 1 << 20
		if i == large-1 {
			size = protocol.MaxExecutionsPageBytes + 1
		}
		n.sizes = append(n.sizes, size)
	}
	for _, order := range []storage.ExecutionOrder{storage.ExecutionAttempt, storage.ExecutionAttemptDesc} {
		p := protocol.ExecutionsParams(storage.ExecutionQuery{WorkID: "job", Order: order})
		var got []uint32
		pages := 0
		for {
			page, err := p.ExecutionsPage("job", n.query)
			if err != nil {
				t.Fatal(err)
			}
			var padded []*string
			for _, x := range page.Executions {
				padded = append(padded, &x.Outcome.Summary)
			}
			var back protocol.ExecutionsPage
			if size := sentSize(t, page, &back, padded...); size > protocol.MaxExecutionsPageBytes+4096 && len(page.Executions) != 1 {
				t.Fatalf("%s: page %d of %d attempts is %d bytes", order, pages, len(page.Executions), size)
			}
			if back.Next != page.Next || len(back.Executions) != len(page.Executions) {
				t.Fatalf("%s: page %d read back as %d attempts and next %d", order, pages, len(back.Executions), back.Next)
			}
			pages++
			for _, x := range page.Executions {
				got = append(got, x.Attempt)
			}
			if page.Next == 0 {
				break
			}
			p.After = uint64(page.Next)
		}
		for i, attempt := range got {
			want := uint32(i + 1)
			if order.Descending() {
				want = uint32(attempts - i)
			}
			if attempt != want {
				t.Fatalf("%s: attempt %d came at %d, want %d: %v", order, attempt, i, want, got)
			}
		}
		if len(got) != attempts || pages != 4 {
			t.Fatalf("%s: %d attempts in %d pages, want all %d in 4", order, len(got), pages, attempts)
		}
	}
}

func TestExecutionsPageReadsWhatItIsAskedFor(t *testing.T) {
	n := &numbered{sizes: make([]int, 2500)}
	for _, c := range []struct {
		name       string
		p          protocol.StateParams
		first, len int
		next       uint32
		read       int
	}{
		{"the latest", protocol.StateParams{Order: "-attempt", Limit: 1}, 2500, 1, 0, 1},
		{"after a checkpoint", protocol.StateParams{After: 2498}, 2499, 2, 0, 2},
		{"a limit that is met", protocol.StateParams{After: 10, Limit: 150}, 11, 150, 0, 150},
		{"every one, a page at a time", protocol.StateParams{}, 1, protocol.MaxExecutionsPage, protocol.MaxExecutionsPage, protocol.MaxExecutionsPage},
		{"more than a page", protocol.StateParams{Limit: 5000, After: 1000}, 1001, protocol.MaxExecutionsPage, 1000 + protocol.MaxExecutionsPage, protocol.MaxExecutionsPage},
		{"after more than there can be", protocol.StateParams{After: 1 << 40}, 0, 0, 0, 0},
	} {
		n.read = 0
		page, err := c.p.ExecutionsPage("job", n.query)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		first := 0
		if len(page.Executions) > 0 {
			first = int(page.Executions[0].Attempt)
		}
		if first != c.first || len(page.Executions) != c.len || page.Next != c.next || n.read != c.read {
			t.Errorf("%s: %d attempts from %d, next %d, %d read; want %d from %d, next %d, %d read", c.name, len(page.Executions), first, page.Next, n.read, c.len, c.first, c.next, c.read)
		}
	}
	for _, p := range []protocol.StateParams{{Order: "created"}, {Order: "sideways"}, {Limit: -1}} {
		if _, err := p.ExecutionsPage("job", n.query); !errors.Is(err, storage.ErrInvalid) {
			t.Errorf("%+v: %v, want invalid", p, err)
		}
	}
}

// A host that predates pages answers a bare array of every attempt.
func TestExecutionsPageReadsAnEarlierHostsArray(t *testing.T) {
	var page protocol.ExecutionsPage
	if err := json.Unmarshal([]byte(` [{"attempt":2},{"attempt":1}]`), &page); err != nil || len(page.Executions) != 2 || page.Next != 0 {
		t.Fatalf("%+v %v", page, err)
	}
	if err := json.Unmarshal([]byte(`[]`), &page); err != nil || len(page.Executions) != 0 {
		t.Fatalf("%+v %v", page, err)
	}
}
