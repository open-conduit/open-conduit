package pipe_test

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/protocol/pipe"
)

// blocked is a pipe that says when a write reaches it.
type blocked struct {
	*io.PipeWriter
	entered chan struct{}
}

func (b blocked) Write(p []byte) (int, error) {
	select {
	case b.entered <- struct{}{}:
	default:
	}
	return b.PipeWriter.Write(p)
}

type result struct {
	begun bool
	err   error
}

func write(p *pipe.Writer, ctx context.Context, line string) chan result {
	done := make(chan result, 1)
	go func() { begun, err := p.Write(ctx, []byte(line)); done <- result{begun, err} }()
	return done
}

func await(t *testing.T, done chan result) result {
	t.Helper()
	select {
	case r := <-done:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("the write never returned")
		return result{}
	}
}

// A line given up on part-way is still written whole; one given up on
// before its turn is not written at all; and a posted one follows.
func TestWriteGivenUpOn(t *testing.T) {
	r, w := io.Pipe()
	b := blocked{w, make(chan struct{}, 1)}
	p := pipe.NewWriter(b, nil)
	defer p.Close()
	ctx, cancel := context.WithCancel(context.Background())
	first := write(p, ctx, "first")
	<-b.entered
	second := write(p, ctx, "second")
	cancel()
	if got := await(t, first); !got.begun || !errors.Is(got.err, context.Canceled) {
		t.Fatalf("the line under way: %+v", got)
	}
	if got := await(t, second); got.begun || !errors.Is(got.err, context.Canceled) {
		t.Fatalf("the line waiting its turn: %+v", got)
	}
	p.Post([]byte("third"))
	s := bufio.NewScanner(r)
	for _, want := range []string{"first", "third"} {
		if !s.Scan() || s.Text() != want {
			t.Fatalf("read %q, want %q", s.Text(), want)
		}
	}
}

// Close ends a write the reader never takes, and refuses later ones.
func TestCloseEndsWrites(t *testing.T) {
	_, w := io.Pipe()
	b := blocked{w, make(chan struct{}, 1)}
	p := pipe.NewWriter(b, nil)
	stuck := write(p, context.Background(), "x")
	<-b.entered
	_ = p.Close()
	if got := await(t, stuck); got.err == nil {
		t.Fatal("a write to a closed pipe succeeded")
	}
	if begun, err := p.Write(context.Background(), []byte("y")); begun && err == nil {
		t.Fatal("a closed Writer wrote")
	}
	p.Answer([]byte("z")) // returns
}

// A failed write reports itself once and closes the Writer.
func TestFailedWriteClosesTheWriter(t *testing.T) {
	r, w := io.Pipe()
	_ = r.CloseWithError(io.ErrUnexpectedEOF)
	failed := make(chan struct{})
	p := pipe.NewWriter(w, func() { close(failed) })
	p.Post([]byte("x"))
	select {
	case <-failed:
	case <-time.After(5 * time.Second):
		t.Fatal("the failure was never reported")
	}
	if _, err := p.Write(context.Background(), []byte("y")); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("after a failed write: %v", err)
	}
}

// A reply frees what it holds when its turn comes, before its reader can
// have any of it, and not while another line is being written.
func TestReplyFreesAtItsTurn(t *testing.T) {
	r, w := io.Pipe()
	b := blocked{w, make(chan struct{}, 1)}
	p := pipe.NewWriter(b, nil)
	defer p.Close()
	first := write(p, context.Background(), "first")
	<-b.entered
	freed := make(chan bool, 1) // whether the reply's own write had begun
	go p.Reply([]byte("reply"), func() {
		select {
		case <-b.entered:
			freed <- true
		default:
			freed <- false
		}
	})
	if len(freed) != 0 {
		t.Fatal("freed while another line had the turn")
	}
	s := bufio.NewScanner(r)
	for _, want := range []string{"first", "reply"} {
		if !s.Scan() || s.Text() != want {
			t.Fatalf("read %q, want %q", s.Text(), want)
		}
	}
	select {
	case begun := <-freed:
		if begun {
			t.Fatal("freed after the write had begun")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("never freed")
	}
	if got := await(t, first); got.err != nil {
		t.Fatal(got.err)
	}
}

// A reply whose turn never comes frees what it holds when the Writer closes.
func TestCloseFreesAWaitingReply(t *testing.T) {
	_, w := io.Pipe()
	b := blocked{w, make(chan struct{}, 1)}
	p := pipe.NewWriter(b, nil)
	stuck := write(p, context.Background(), "x")
	<-b.entered
	freed := make(chan struct{})
	go p.Reply([]byte("y"), func() { close(freed) })
	_ = p.Close()
	select {
	case <-freed:
	case <-time.After(5 * time.Second):
		t.Fatal("a reply that will never be written still holds its slot")
	}
	await(t, stuck)
}

// Answer takes no more than 256 answers that nobody has read.
func TestAnswersWaitForTheirReader(t *testing.T) {
	const limit, total = 256, 5000
	r, w := io.Pipe()
	p := pipe.NewWriter(w, nil)
	defer p.Close()
	var taken atomic.Int64
	go func() {
		for range total {
			p.Answer([]byte("x"))
			taken.Add(1)
		}
	}()
	for deadline := time.Now().Add(10 * time.Second); taken.Load() < limit; runtime.Gosched() {
		if time.Now().After(deadline) {
			t.Fatalf("only %d answers were taken", taken.Load())
		}
	}
	s := bufio.NewScanner(r)
	for read := range int64(total) {
		if n := taken.Load(); n > limit+read {
			t.Fatalf("%d answers were taken with %d read", n, read)
		}
		if !s.Scan() {
			t.Fatal(s.Err())
		}
	}
}
