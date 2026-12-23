package mcp

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"
)

// A request to a server that has stopped reading its input returns when its
// context ends (#1178), and so does one queued behind it.
func TestStdioRequestToAStuckServerEndsWithItsContext(t *testing.T) {
	stdinR, stdin := io.Pipe() // never read: a full pipe
	stdout, stdoutW := io.Pipe()
	defer stdinR.Close()
	tr := newStdioTransport(stdin, stdout, func() error { return stdoutW.Close() })
	defer tr.close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 3)
	for id := range 2 {
		go func() {
			_, err := tr.roundTrip(ctx, int64(id+1), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call"}`), nil)
			done <- err
		}()
	}
	go func() { done <- tr.notify(ctx, []byte(`{"jsonrpc":"2.0","method":"x"}`), nil) }()
	for range 3 {
		select {
		case err := <-done:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("stuck request: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a request to a stuck server outlasted its context")
		}
	}
}
