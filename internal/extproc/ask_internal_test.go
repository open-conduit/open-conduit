package extproc

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
)

// TestAskOfAStoppedExtension (#1619): checking a config asks an extension about
// each object of its types. One that exited is waited for, but only until
// ValidateTimeout after it did, so the calls don't each wait that long. A call
// it doesn't answer is told apart from a refusal, which is about the config.
func TestAskOfAStoppedExtension(t *testing.T) {
	answer := func(_ context.Context, _ string, raw json.RawMessage) (any, error) {
		var p protocol.ValidateParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		switch string(p.Config) {
		case `"refuse"`:
			return nil, protocol.Errorf(protocol.CodeInvalid, "no")
		case `"busy"`:
			return nil, protocol.Errorf(protocol.CodeOverloaded, "busy")
		}
		return struct{}{}, nil
	}
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	p := processOver(t, answer, "validate")
	p.changed = make(chan struct{})
	p.o.Now = func() time.Time { return now }
	r := &Remote{p: p}
	ask := func(config string) error {
		return r.Validator(protocol.ValidateRoute, "acme")(json.RawMessage(config), nil)
	}

	if err := ask(`"ok"`); err != nil {
		t.Fatalf("running: %v", err)
	}
	if err := ask(`"refuse"`); !errors.Is(err, ErrInvalidConfig) || errors.Is(err, ErrUnasked) {
		t.Errorf("a refusal: %v", err)
	}
	if err := ask(`"busy"`); !errors.Is(err, ErrUnasked) || errors.Is(err, ErrInvalidConfig) {
		t.Errorf("no answer: %v", err)
	}

	// It exits, and comes back while a call waits for it.
	conn := p.conn
	exited := func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.conn, p.out = nil, outage{since: now}
		p.notify()
	}
	exited()
	// ask reads the clock once it has found the process stopped.
	stopped := make(chan struct{})
	p.o.Now = sync.OnceValue(func() time.Time { close(stopped); return now })
	answered := make(chan error, 1)
	go func() { answered <- ask(`"ok"`) }()
	<-stopped
	p.mu.Lock()
	p.conn, p.out = conn, outage{}
	p.notify()
	p.mu.Unlock()
	if err := <-answered; err != nil {
		t.Errorf("a call while it was started again: %v", err)
	}

	p.o.Now = func() time.Time { return now }

	// It exits and stays away. However many calls a config takes, none waits
	// once the time to wait has passed.
	exited()
	now = now.Add(ValidateTimeout)
	began := time.Now()
	for range 20 {
		if err := ask(`"ok"`); !errors.Is(err, ErrUnasked) {
			t.Fatalf("stopped: %v", err)
		}
		for name, err := range map[string]error{
			"binding": r.BindingCheck("acme")(extension.RouteBinding{}),
			"sandbox": r.ResourceSandbox("acme")(nil, ""),
		} {
			if !errors.Is(err, ErrUnasked) {
				t.Fatalf("stopped: %s: %v", name, err)
			}
		}
		if _, err := r.ExecutorFolderConfig("acme")(nil, "", false); !errors.Is(err, ErrUnasked) {
			t.Fatalf("stopped: folder: %v", err)
		}
	}
	if took := time.Since(began); took >= ValidateTimeout {
		t.Errorf("80 calls of a stopped extension took %s, want no wait", took)
	}
}
