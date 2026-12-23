package extproc

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/protocol"
)

// slowKV is a store that outlasts the handshake.
type slowKV struct{}

func (slowKV) StoredKV(context.Context, string) (int, error) { return 0, context.DeadlineExceeded }
func (slowKV) RecordKV(context.Context, string, int) error   { return context.DeadlineExceeded }

// A start the host's own store held up says so, rather than that the process
// did not answer (#1235).
func TestStartHeldUpByTheStoreIsNotBlamedOnTheProcess(t *testing.T) {
	p := &Process{name: "notes", o: Options{KV: slowKV{}, Found: Found{Manifest: protocol.Manifest{Name: "notes", Command: []string{"./notes"}}}}}
	_, launch := p.launch(context.Background())
	_, read := p.storedKV(context.Background())
	for name, err := range map[string]error{"launch": launch, "read": read, "record": p.recordKV(context.Background(), 1)} {
		if !errors.Is(err, ErrKV) || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "notes") {
			t.Errorf("%s: %v, want ErrKV naming the package and its cause", name, err)
		}
		if d := Diagnose("notes", err, Paths{}); d.Code != "store_failed" {
			t.Errorf("%s: diagnosed %s", name, d.Code)
		}
	}
	if d := Diagnose("notes", protocol.ErrTransport, Paths{}); d.Code != "handshake_failed" {
		t.Errorf("a dead process: diagnosed %s", d.Code)
	}
}
