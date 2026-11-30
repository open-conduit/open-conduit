package extproc

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/protocol"
)

// work.settle_hold answers not_found for a Work the package's start gate
// doesn't hold, so a package can drop a stale record of a hold rather than
// fail on it; any other failure still crosses as internal.
func TestSettleHoldNotHeldIsNotFound(t *testing.T) {
	m := protocol.Manifest{Protocol: []int{protocol.Version}, Name: "acme", Version: "1.0.0", Command: []string{"./acme"}, Permissions: []string{protocol.PermissionStartGate}, Provides: protocol.Provides{StartGate: true}}
	var answer error
	s, err := NewService(m, Deps{Now: time.Now, SettleHold: func(_ context.Context, owner string, work domain.ID, _ bool, _, _ string) (domain.ID, error) {
		if owner != "acme" {
			return "", fmt.Errorf("owner %q", owner)
		}
		return "settled/" + work, answer
	}})
	if err != nil {
		t.Fatal(err)
	}
	call := func() (any, error) {
		raw, _ := json.Marshal(protocol.WorkSettleHoldParams{WorkID: "w1", Admit: true, Key: "k1"})
		return s.Handle(context.Background(), "work.settle_hold", raw)
	}
	if out, err := call(); err != nil || out != (protocol.WorkSettleHoldResult{EventID: "settled/w1"}) {
		t.Fatalf("a held Work: %#v %v", out, err)
	}
	answer = runtime.ErrHeld
	if _, err := call(); protocol.ErrorCode(err) != protocol.CodeNotFound {
		t.Fatalf("a Work the gate doesn't hold: %v, want not_found", err)
	}
	// The negative control: another failure is not mistaken for not held.
	answer = fmt.Errorf("database down")
	if _, err := call(); protocol.ErrorCode(err) == protocol.CodeNotFound {
		t.Fatalf("a failure crossed as not_found: %v", err)
	}
}
