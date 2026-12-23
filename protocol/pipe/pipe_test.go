package pipe_test

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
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
