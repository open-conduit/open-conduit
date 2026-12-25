package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
)

func fixtureCall(operation, data string) extension.ToolCall {
	return extension.ToolCall{Operation: operation, Input: domain.Payload{Schema: "fixture.in.v1", Data: json.RawMessage(data)}}
}

// A wait or outcome whose answer was lost with the daemon is answered when it
// is made again, though it released the authority, and by the daemon that
// adopted the run too. Every other call is still refused (#1453).
func TestProductionToolbeltAnswersADeclarationMadeAgain(t *testing.T) {
	ctx := context.Background()
	released := func(t *testing.T, h *toolbeltHarness, id string, c extension.ToolCall) {
		t.Helper()
		if _, err := h.belt.CallRequest(ctx, h.token, id, c); !errors.Is(err, extension.ErrAuthorityReleased) {
			t.Fatalf("%s %q after the declaration: %v, want ErrAuthorityReleased", c.Operation, id, err)
		}
	}
	recoverRun := func(t *testing.T, h *toolbeltHarness) {
		t.Helper()
		h.f.Clock.Advance(conformance.RuntimeLease + time.Second)
		recovered, err := h.scheduler.Recover(ctx, h.attempt.Lease.ExecutionID)
		if err != nil {
			t.Fatal(err)
		}
		a := h.authority()
		a.ExecutionID, a.Lease = recovered.Lease.ExecutionID, recovered.Lease
		if h.token, err = h.belt.Issue(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("an extension's wait", func(t *testing.T) {
		h := newToolbeltHarness(t, "persistent")
		plans := 0
		h.plan = func(a extension.Authority, in domain.Payload) (extension.WaitPlan, error) {
			plans++
			return depPlan(false, "")(a, in)
		}
		call := fixtureCall("fixture.wait", `{"for":"merge"}`)
		first, err := h.belt.Call(ctx, h.token, call)
		if err != nil {
			t.Fatal(err)
		}
		for _, after := range []string{"at once", "from the daemon that adopted the run"} {
			if after != "at once" {
				recoverRun(t, h)
			}
			again, err := h.belt.Call(ctx, h.token, call)
			if err != nil || again.Wait == nil || again.Wait.ID != first.Wait.ID || string(again.Output.Data) != string(first.Output.Data) {
				t.Fatalf("%s: %+v %v, want the first answer %+v", after, again, err, first)
			}
		}
		if plans != 1 {
			t.Fatalf("the wait was planned %d times", plans)
		}
		released(t, h, "", fixtureCall("fixture.wait", `{"for":"something else"}`))
		released(t, h, "", fixtureCall("fixture.echo", `{"for":"merge"}`))
		released(t, h, "", extension.ToolCall{Operation: extension.ReadContext})
	})
	t.Run("the builtin wait", func(t *testing.T) {
		h := newToolbeltHarness(t, "persistent")
		// The host turns a timeout into a time of day at each try.
		wait := func(typ string) extension.ToolCall {
			h.f.Clock.Advance(time.Second)
			at := h.f.Clock.Now().Add(time.Minute)
			return extension.ToolCall{Operation: extension.Wait, Wait: &extension.WaitRequest{Match: domain.EventMatch{Types: []string{typ}}, Timeout: &at}}
		}
		first, err := h.belt.CallRequest(ctx, h.token, "r1", wait("fixture.changed"))
		if err != nil {
			t.Fatal(err)
		}
		again, err := h.belt.CallRequest(ctx, h.token, "r1", wait("fixture.changed"))
		if err != nil || again.Wait == nil || again.Wait.ID != first.Wait.ID || again.Wait.TimeoutTimerID != first.Wait.TimeoutTimerID {
			t.Fatalf("made again: %+v %v, want %+v", again, err, first)
		}
		released(t, h, "r2", wait("fixture.changed"))
		released(t, h, "", wait("fixture.changed"))
		if _, err := h.belt.CallRequest(ctx, h.token, "r1", wait("fixture.other")); !errors.Is(err, runtime.ErrRequestConflict) {
			t.Fatalf("another wait under the first's request ID: %v", err)
		}
	})
	t.Run("an outcome", func(t *testing.T) {
		h := newToolbeltHarness(t, "persistent")
		outcome := func(kind domain.OutcomeKind) extension.ToolCall {
			return extension.ToolCall{Operation: extension.DeclareOutcome, Outcome: &domain.Outcome{Kind: kind, Summary: "done"}}
		}
		for range 2 {
			if _, err := h.belt.CallRequest(ctx, h.token, "r1", outcome(domain.OutcomeCompleted)); err != nil {
				t.Fatal(err)
			}
		}
		released(t, h, "r2", outcome(domain.OutcomeFailed))
	})
	// A run that parks a second time is never answered with its first wait,
	// here because the second's answer is too big to keep.
	t.Run("a later wait of the same run", func(t *testing.T) {
		h := newResumingToolbeltHarness(t)
		h.executor.OnResume = func(ctx context.Context, r extension.RunRequest, _ domain.Payload) (extension.RunHandle, error) {
			return h.executor.OnRun(ctx, r)
		}
		h.plan = depPlan(false, "")
		acceptSource(t, h, "merged-before", "fixture.merged", "")
		call := fixtureCall("fixture.wait", `{}`)
		first, err := h.belt.Call(ctx, h.token, call)
		if err != nil {
			t.Fatal(err)
		}
		if err = h.scheduler.Complete(ctx, h.attempt.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff}}); err != nil {
			t.Fatal(err)
		}
		resumed, err := h.scheduler.Start(ctx, "work/item")
		if err != nil {
			t.Fatal(err)
		}
		if resumed.Lease.ExecutionID != h.attempt.Lease.ExecutionID {
			t.Fatal("the harness started another execution, whose record is its own")
		}
		h.plan = func(a extension.Authority, in domain.Payload) (extension.WaitPlan, error) {
			plan, err := depPlan(true, "")(a, in)
			plan.Output.Data = json.RawMessage(`"` + strings.Repeat("a", 128<<10) + `"`)
			return plan, err
		}
		second, err := h.belt.Call(ctx, h.token, call)
		if err != nil || second.Wait.ID == first.Wait.ID {
			t.Fatalf("the second wait: %v %v", second.Wait, err)
		}
		released(t, h, "", call)
	})
}

// A call made again without a request ID, after its connection broke, runs only
// where that can't do the thing twice.
func TestProductionToolbeltRefusesARetryItCannotTellTheEndOf(t *testing.T) {
	h := newToolbeltHarness(t, "persistent")
	ctx := context.Background()
	retry := func(c extension.ToolCall) extension.ToolCall { c.Retry = true; return c }
	refused := func(c extension.ToolCall) {
		t.Helper()
		var oe *extension.OperationError
		if _, err := h.belt.Call(ctx, h.token, retry(c)); !errors.As(err, &oe) || oe.Code != extension.CodeCallInterrupted {
			t.Fatalf("%s: %v, want %s", c.Operation, err, extension.CodeCallInterrupted)
		}
	}
	echo := fixtureCall("fixture.echo", `{}`)
	refused(echo)
	refused(extension.ToolCall{Operation: extension.CreateWork, Child: &domain.Work{Kind: "fixture.child"}})
	if *h.echoes != 0 {
		t.Fatalf("a refused retry ran its handler %d times", *h.echoes)
	}
	// With an ID the host can tell; without the flag it is a new call.
	for range 2 {
		if _, err := h.belt.CallRequest(ctx, h.token, "r1", retry(echo)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.belt.Call(ctx, h.token, echo); err != nil || *h.echoes != 2 {
		t.Fatalf("the handler ran %d times, want once for r1 and once for the new call: %v", *h.echoes, err)
	}
	if _, err := h.belt.Call(ctx, h.token, retry(extension.ToolCall{Operation: extension.ReadContext})); err != nil {
		t.Fatal(err)
	}
	h.plan = depPlan(false, "")
	if out, err := h.belt.Call(ctx, h.token, retry(fixtureCall("fixture.wait", `{}`))); err != nil || out.Wait == nil {
		t.Fatalf("a wait that never landed, made again: %+v %v", out, err)
	}
}
