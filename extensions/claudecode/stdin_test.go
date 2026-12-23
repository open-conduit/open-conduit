package claudecode_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// A claude that isn't reading its stdin holds up neither Run, whose prompt
// is larger than a pipe holds, nor an Inject past its context (#1178). Once
// it reads, it gets the whole prompt, and not the input that was withdrawn.
func TestAClaudeThatIsNotReadingHoldsNothingUp(t *testing.T) {
	h := newHarness(t)
	h.mode("review")
	real := h.binary + "-reading"
	if err := os.Rename(h.binary, real); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nif [ \"$1\" != --version ]; then while [ ! -e \"$FAKE_DIR/read\" ]; do sleep 0.05; done; fi\nexec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(h.binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	e := h.executor()
	big := strings.Repeat("x", 300<<10)
	r, _ := h.request("work/stuck", "exec-stuck", 1, map[string]any{"args": big})

	type started struct {
		h   extension.RunHandle
		err error
	}
	ran := make(chan started, 1)
	go func() { rh, err := e.Run(context.Background(), r); ran <- started{rh, err} }()
	var s started
	select {
	case s = <-ran:
	case <-time.After(10 * time.Second):
		_ = os.WriteFile(filepath.Join(h.fake, "read"), nil, 0o600)
		<-ran
		t.Fatal("Run waited for claude to read its prompt")
	}
	if s.err != nil {
		t.Fatal(s.err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	injected := make(chan error, 1)
	go func() {
		injected <- e.Inject(ctx, "exec-stuck", domain.Event{ID: "ev-late", Type: "github.comment.human", Data: domain.Payload{Data: json.RawMessage(`{"author":"bob","body":"withdrawn"}`)}})
	}()
	select {
	case err := <-injected:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("inject into a claude that isn't reading: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Inject outlasted its context")
	}

	if err := os.WriteFile(filepath.Join(h.fake, "read"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	res := h.wait(s.h)
	if res.Outcome.Kind == domain.OutcomeFailed {
		t.Fatalf("the turn failed: %+v", res.Outcome)
	}
	if p := h.prompts(); len(p) != 1 || !strings.Contains(p[0], big) {
		t.Fatalf("claude read %d messages", len(p))
	}
	if d := dataOf(t, res); d.Injected != nil && d.Injected.Accepted != 0 {
		t.Fatalf("the withdrawn input was recorded: %+v", d.Injected)
	}
}
