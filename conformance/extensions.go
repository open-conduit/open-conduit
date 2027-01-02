package conformance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/observability"
	"github.com/open-conduit/open-conduit/storage"
)

// IngressFixture supplies a service-specific fixture with two versions of one
// item, two complete scan pages, and a declared one-shot push event.
type IngressFixture struct {
	Ingress   extension.Ingress
	Source    extension.Source
	Delivery  extension.Delivery
	Canonical extension.Observation
	// OneShotType names the declared non-re-derivable family push yields.
	// It may be empty only when every declared family is re-derivable, so
	// reconcile alone recovers everything (a reconcile-first source).
	OneShotType string
	// OneShot, when set, is a separate delivery yielding the one-shot event,
	// for services whose one-shot family never accompanies an observation
	// (Slack's push-only deletions). Delivery then yields only Canonical.
	OneShot *extension.Delivery
}

func CheckIngress(f IngressFixture) error {
	ctx := context.Background()
	families := map[string]extension.EventFamily{}
	for _, family := range f.Ingress.Spec().Families {
		if family.Type == "" || !family.ReDerivable && family.Loss == "" {
			return fmt.Errorf("missing explicit loss limitation")
		}
		if _, ok := families[family.Type]; ok {
			return fmt.Errorf("duplicate event family")
		}
		families[family.Type] = family
	}
	if f.OneShotType != "" {
		one, ok := families[f.OneShotType]
		if !ok || one.ReDerivable || one.Loss == "" {
			return fmt.Errorf("one-shot loss limitation missing")
		}
	} else {
		for _, family := range families {
			if !family.ReDerivable {
				return fmt.Errorf("one-shot loss limitation missing")
			}
		}
		if f.OneShot != nil {
			return fmt.Errorf("one-shot delivery without a one-shot family")
		}
	}
	pushOnly := len(families) > 0
	for _, family := range families {
		pushOnly = pushOnly && !family.ReDerivable
	}
	if pushOnly {
		return checkPushOnly(ctx, f)
	}
	push, err := f.Ingress.Push(ctx, f.Source, f.Delivery)
	if err != nil {
		return err
	}
	retry, err := f.Ingress.Push(ctx, f.Source, f.Delivery)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(push, retry) {
		return fmt.Errorf("push normalization is unstable")
	}
	if len(push.Observations) != 1 || !reflect.DeepEqual(push.Observations[0], f.Canonical) {
		return fmt.Errorf("push canonical observation mismatch")
	}
	oneShot := push
	if f.OneShotType == "" {
		if len(push.Events) != 0 {
			return fmt.Errorf("undeclared non-re-derivable event")
		}
	} else if f.OneShot != nil {
		if len(push.Events) != 0 {
			return fmt.Errorf("canonical delivery carries unexpected one-shot events")
		}
		if oneShot, err = f.Ingress.Push(ctx, f.Source, *f.OneShot); err != nil {
			return err
		}
		if len(oneShot.Observations) != 0 {
			return fmt.Errorf("one-shot delivery carries observations")
		}
	}
	if f.OneShotType != "" && (len(oneShot.Events) != 1 || oneShot.Events[0].Type != f.OneShotType) {
		return fmt.Errorf("one-shot fixture missing")
	}
	for _, e := range oneShot.Events {
		if family, ok := families[e.Type]; !ok || family.ReDerivable {
			return fmt.Errorf("undeclared non-re-derivable event")
		}
	}
	var all []extension.Observation
	scan := extension.Scan{Source: f.Source}
	seen := map[string]bool{}
	for n := 0; n < 10; n++ {
		page, err := f.Ingress.Reconcile(ctx, scan)
		if err != nil {
			return err
		}
		if page.ScanID == "" || scan.ScanID != "" && scan.ScanID != page.ScanID || page.Complete && page.NextCursor != "" {
			return fmt.Errorf("invalid completeness/generation")
		}
		all = append(all, page.Observations...)
		if page.NextCursor == "" {
			if !page.Complete {
				return fmt.Errorf("fixture scan incomplete")
			}
			found := false
			for _, o := range all {
				family, declared := families[o.Event.Type]
				if !declared || !family.ReDerivable || o.ID == "" || o.Version == "" || o.Event.Source != f.Source.Namespace || o.Event.DeliveryID == "" {
					return fmt.Errorf("invalid observation identity/family")
				}
				if o.ID == f.Canonical.ID {
					found = reflect.DeepEqual(o, f.Canonical)
				}
			}
			if !found {
				return fmt.Errorf("push/reconcile canonical identity differs")
			}
			return nil
		}
		if page.Complete || seen[page.NextCursor] {
			return fmt.Errorf("pagination repeats or completes early")
		}
		seen[page.NextCursor] = true
		scan.ScanID, scan.Cursor, scan.Checkpoint = page.ScanID, page.NextCursor, page.Checkpoint
	}
	return fmt.Errorf("scan did not finish")
}

// checkPushOnly is CheckIngress for a push-only source, one whose every
// family is one-shot (a job webhook: an arbitrary POST with no readable
// history). Its delivery yields exactly the one-shot event, stably and with
// no observation, so the fixture has no canonical observation; and reconcile,
// having nothing to read, completes with none.
func checkPushOnly(ctx context.Context, f IngressFixture) error {
	if f.Canonical.ID != "" || f.OneShot != nil {
		return fmt.Errorf("push-only source with a canonical observation or a separate one-shot delivery")
	}
	push, err := f.Ingress.Push(ctx, f.Source, f.Delivery)
	if err != nil {
		return err
	}
	retry, err := f.Ingress.Push(ctx, f.Source, f.Delivery)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(push, retry) {
		return fmt.Errorf("push normalization is unstable")
	}
	if len(push.Observations) != 0 {
		return fmt.Errorf("push-only source yields observations")
	}
	if len(push.Events) != 1 || push.Events[0].Type != f.OneShotType {
		return fmt.Errorf("one-shot fixture missing")
	}
	scan := extension.Scan{Source: f.Source}
	seen := map[string]bool{}
	for n := 0; n < 10; n++ {
		page, err := f.Ingress.Reconcile(ctx, scan)
		if err != nil {
			return err
		}
		if page.ScanID == "" || scan.ScanID != "" && scan.ScanID != page.ScanID || page.Complete && page.NextCursor != "" {
			return fmt.Errorf("invalid completeness/generation")
		}
		if len(page.Observations) != 0 {
			return fmt.Errorf("push-only source reconciles observations")
		}
		if page.NextCursor == "" {
			if !page.Complete {
				return fmt.Errorf("fixture scan incomplete")
			}
			return nil
		}
		if page.Complete || seen[page.NextCursor] {
			return fmt.Errorf("pagination repeats or completes early")
		}
		seen[page.NextCursor] = true
		scan.ScanID, scan.Cursor, scan.Checkpoint = page.ScanID, page.NextCursor, page.Checkpoint
	}
	return fmt.Errorf("scan did not finish")
}

func RunIngress(t *testing.T, factory func() IngressFixture) {
	t.Helper()
	if err := CheckIngress(factory()); err != nil {
		t.Fatal(err)
	}
}

func CheckExecutor(e extension.Executor, r extension.RunRequest) error {
	if err := extension.ValidateBinding(domain.Binding{}, e); err != nil {
		return err
	}
	persisted := false
	var state domain.Payload
	r.PersistRecovery = func(s domain.Payload) error { persisted = true; state = s; return nil }
	h, err := e.Run(context.Background(), r)
	if err != nil {
		return err
	}
	if h == nil || !persisted {
		return fmt.Errorf("run acknowledged before recovery metadata")
	}
	result, err := h.Wait(context.Background())
	if err != nil {
		return err
	}
	if err := extension.ValidateResult(result); err != nil {
		return err
	}
	// Recovery must not call Run or overwrite metadata and must keep the outcome.
	// It must re-acknowledge the identical metadata under its new lease: the
	// production scheduler fails an adopted handle that wasn't.
	reacknowledged := false
	r.PersistRecovery = func(p domain.Payload) error {
		if !reflect.DeepEqual(p, state) {
			return fmt.Errorf("recovery launched replacement")
		}
		reacknowledged = true
		return nil
	}
	adopted, err := e.Recover(context.Background(), r, state)
	if err != nil {
		return err
	}
	if adopted == nil {
		return fmt.Errorf("recovery returned no handle")
	}
	if !reacknowledged {
		return fmt.Errorf("recovery adopted without re-acknowledging its metadata under the new lease")
	}
	recovered, err := adopted.Wait(context.Background())
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(result, recovered) {
		return fmt.Errorf("recovery changed result")
	}
	if _, err := e.Recover(context.Background(), r, domain.Payload{}); !errors.Is(err, extension.ErrNotAdoptable) {
		return fmt.Errorf("unknown recovery state accepted: %v", err)
	}
	stop := errors.New("persistence failed")
	r.PersistRecovery = func(domain.Payload) error { return stop }
	if _, err := e.Run(context.Background(), r); !errors.Is(err, stop) {
		return fmt.Errorf("recovery persistence failure ignored: %v", err)
	}
	return nil
}
func RunExecutor(t *testing.T, factory func() extension.Executor, r extension.RunRequest) {
	t.Helper()
	if err := CheckExecutor(factory(), r); err != nil {
		t.Fatal(err)
	}
}

// InjectFixture drives an inject-capable executor through the generic inject
// acknowledgement contract (B04, 04-02). Request starts an attempt that stays
// running until Finish. Ready returns once the running attempt can take input.
// Finish lets the attempt take in everything injected so far and finish (for
// example a fake process reading its inbox, or a fake claude echoing).
type InjectFixture struct {
	Executor extension.Executor
	Request  extension.RunRequest
	Ready    func() error
	Finish   func() error
}

// CheckInjectExecutor verifies, for an executor that advertises inject:
//   - Inject to an execution the executor does not hold is ErrNotAccepting;
//   - Inject to the running attempt is accepted (nil), and delivering the same
//     Event identity again (a retried ambiguous dispatch) is accepted too;
//   - the finished result proves consumption of what the attempt took in, at
//     most once per Event and never naming an Event it was not given;
//   - TakenIn, when the executor has it (extension.IntakeExecutor), names only
//     Events the attempt was given, and nothing for an execution it doesn't
//     hold;
//   - after the result, Inject is ErrNotAccepting (nothing can take input);
//   - Recover returns the identical proof (it is durable executor state).
func CheckInjectExecutor(f InjectFixture) error {
	e := f.Executor
	if !e.Capabilities().Inject {
		return fmt.Errorf("executor does not advertise inject")
	}
	if err := extension.ValidateBinding(domain.Binding{Name: "inject", Requires: domain.Capabilities{Inject: true}}, e); err != nil {
		return err
	}
	injector := e.(extension.InjectExecutor)
	ctx := context.Background()
	r := f.Request
	var state domain.Payload
	r.PersistRecovery = func(s domain.Payload) error { state = s; return nil }
	h, err := e.Run(ctx, r)
	if err != nil {
		return err
	}
	if f.Ready != nil {
		if err := f.Ready(); err != nil {
			return err
		}
	}
	first := domain.Event{ID: "inject-conformance-first", Type: "fixture.message", Source: "fixture", DeliveryID: "first", Data: domain.Payload{Schema: "fixture.message.v1", Data: []byte(`{"text":"also this"}`)}}
	if err := injector.Inject(ctx, "inject-conformance-unknown", first); !errors.Is(err, extension.ErrNotAccepting) {
		return fmt.Errorf("inject to an unknown execution: %v, want ErrNotAccepting", err)
	}
	if err := injector.Inject(ctx, r.Execution.ID, first); err != nil {
		return fmt.Errorf("inject to the running attempt: %w", err)
	}
	if err := injector.Inject(ctx, r.Execution.ID, first); err != nil {
		return fmt.Errorf("retried inject of the same event: %w", err)
	}
	if x, ok := e.(extension.IntakeExecutor); ok {
		if ids, err := x.TakenIn(ctx, "inject-conformance-unknown"); err == nil && len(ids) != 0 {
			return fmt.Errorf("an unknown execution took in %v", ids)
		}
		// The attempt may or may not have taken the Event in yet. An
		// executor served out of process may not support the question.
		ids, err := x.TakenIn(ctx, r.Execution.ID)
		if err != nil && !errors.Is(err, extension.ErrUnsupported) {
			return fmt.Errorf("what the running attempt has taken in: %w", err)
		}
		if len(ids) > 1 || len(ids) == 1 && ids[0] != first.ID {
			return fmt.Errorf("the running attempt took in %v, but was given only %s", ids, first.ID)
		}
	}
	if f.Finish != nil {
		if err := f.Finish(); err != nil {
			return err
		}
	}
	result, err := h.Wait(ctx)
	if err != nil {
		return err
	}
	if err := extension.ValidateResult(result); err != nil {
		return err
	}
	// It may say it took in what it was started with too.
	proof := slices.DeleteFunc(slices.Clone(result.ConsumedInputs), func(id domain.ID) bool {
		return slices.ContainsFunc(r.Inputs, func(in domain.Event) bool { return in.ID == id })
	})
	if len(proof) != 1 || proof[0] != first.ID {
		return fmt.Errorf("consumption proof %v, want exactly [%s] of what was injected", result.ConsumedInputs, first.ID)
	}
	late := domain.Event{ID: "inject-conformance-late", Type: "fixture.message", Source: "fixture", DeliveryID: "late"}
	if err := injector.Inject(ctx, r.Execution.ID, late); !errors.Is(err, extension.ErrNotAccepting) {
		return fmt.Errorf("inject after the result: %v, want ErrNotAccepting", err)
	}
	r.PersistRecovery = func(p domain.Payload) error {
		if !reflect.DeepEqual(p, state) {
			return fmt.Errorf("recovery launched replacement")
		}
		return nil
	}
	adopted, err := e.Recover(ctx, r, state)
	if err != nil {
		return err
	}
	recovered, err := adopted.Wait(ctx)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(recovered.ConsumedInputs, result.ConsumedInputs) {
		return fmt.Errorf("recovery changed the consumption proof: %v vs %v", recovered.ConsumedInputs, result.ConsumedInputs)
	}
	return nil
}

// RunInjectExecutor runs CheckInjectExecutor as a test.
func RunInjectExecutor(t *testing.T, factory func() InjectFixture) {
	t.Helper()
	if err := CheckInjectExecutor(factory()); err != nil {
		t.Fatal(err)
	}
}

// ToolbeltFixture exposes only public interfaces plus trusted test controls.
// Factory starts a running execution and issues a token for all five builtins
// and fixture.echo; fixture.changed.v1 is its declared emitted event family.
type ToolbeltFixture struct {
	Belt extension.Toolbelt
	// Files moves files for the fixture's execution under its token.
	Files     extension.ToolbeltFiles
	Issuer    extension.TokenIssuer
	Registrar extension.Registrar
	Token     string
	Authority extension.Authority
	Advance   func(time.Duration)
	LoseLease func() error
}
type ToolbeltCase struct {
	Name  string
	Check func(ToolbeltFixture) error
}

// registerOps registers handler operations under name.
func registerOps(r extension.Registrar, name string, ops ...string) error {
	reg := extension.Registration{Version: extension.ContractVersion, Name: name}
	for _, op := range ops {
		reg.Operations = append(reg.Operations, extension.Operation{Name: op, Handler: func(context.Context, extension.Authority, domain.Payload) (domain.Payload, error) {
			return domain.Payload{}, nil
		}})
	}
	return r.Register(reg)
}

func ToolbeltCases() []ToolbeltCase {
	return []ToolbeltCase{
		{"cross_scope_work_execution", func(f ToolbeltFixture) error {
			for _, c := range []extension.ToolCall{{Operation: extension.ReadContext, ScopeID: "foreign"}, {Operation: extension.ReadContext, WorkID: "foreign"}, {Operation: extension.ReadContext, ExecutionID: "foreign"}} {
				if _, err := f.Belt.Call(context.Background(), f.Token, c); !errors.Is(err, extension.ErrUnauthorized) {
					return fmt.Errorf("cross-target authority accepted: %v", err)
				}
			}
			return nil
		}},
		{"expiry_revocation_and_lease", func(f ToolbeltFixture) error {
			ctx := context.Background()
			c := extension.ToolCall{Operation: extension.ReadContext}
			if _, err := f.Belt.Call(ctx, f.Token, c); err != nil {
				return err
			}
			if err := f.Issuer.Revoke(ctx, f.Token); err != nil {
				return err
			}
			if _, err := f.Belt.Call(ctx, f.Token, c); !errors.Is(err, extension.ErrUnauthorized) {
				return fmt.Errorf("revoked token accepted: %v", err)
			}
			token, err := f.Issuer.Issue(ctx, f.Authority)
			if err != nil {
				return err
			}
			f.Advance(time.Minute)
			if _, err := f.Belt.Call(ctx, token, c); !errors.Is(err, extension.ErrUnauthorized) {
				return fmt.Errorf("expired token accepted: %v", err)
			}
			return nil
		}},
		{"stale_lease", func(f ToolbeltFixture) error {
			if err := f.LoseLease(); err != nil {
				return err
			}
			if _, err := f.Belt.Call(context.Background(), f.Token, extension.ToolCall{Operation: extension.ReadContext}); !errors.Is(err, extension.ErrUnauthorized) {
				return fmt.Errorf("stale lease accepted: %v", err)
			}
			return nil
		}},
		{"registration_and_allowlist", func(f ToolbeltFixture) error {
			ctx := context.Background()
			if _, err := f.Belt.Call(ctx, f.Token, extension.ToolCall{Operation: "missing"}); !errors.Is(err, extension.ErrUndeclared) {
				return fmt.Errorf("undeclared operation accepted: %v", err)
			}
			if err := registerOps(f.Registrar, "fixture", "fixture.echo"); !errors.Is(err, extension.ErrConflict) {
				return fmt.Errorf("conflicting operation accepted: %v", err)
			}
			a := f.Authority
			a.Operations = []string{extension.ReadContext}
			token, err := f.Issuer.Issue(ctx, a)
			if err != nil {
				return err
			}
			if _, err := f.Belt.Call(ctx, token, extension.ToolCall{Operation: "fixture.echo"}); !errors.Is(err, extension.ErrUnauthorized) {
				return fmt.Errorf("operation allowlist ignored: %v", err)
			}
			return nil
		}},
		// An extension registers operations only under its own name, so
		// one that loads first can't take the calls meant for another
		// (an installed package claiming github.*), and a collision is
		// refused rather than won by whoever came first.
		{"operation_namespace", func(f ToolbeltFixture) error {
			if err := registerOps(f.Registrar, "namespaced", "namespaced.echo"); err != nil {
				return fmt.Errorf("an operation in its own namespace refused: %v", err)
			}
			for _, op := range []string{"fixture.squat", "namespaced.squat", "squatterx.echo", "squatter"} {
				if err := registerOps(f.Registrar, "squatter", op); !errors.Is(err, extension.ErrInvalid) {
					return fmt.Errorf("operation %q outside its namespace accepted: %v", op, err)
				}
			}
			// The refusals registered nothing: the name is still free.
			if err := registerOps(f.Registrar, "squatter", "squatter.echo"); err != nil {
				return fmt.Errorf("a refused registration kept its name: %v", err)
			}
			// Names don't nest, so neither do namespaces.
			if err := registerOps(f.Registrar, "namespaced.sub", "namespaced.sub.echo"); !errors.Is(err, extension.ErrInvalid) {
				return fmt.Errorf("a registration named inside another's namespace accepted: %v", err)
			}
			for _, c := range []struct {
				name string
				ops  []string
			}{{"namespaced", []string{"namespaced.other"}}, {"twice", []string{"twice.echo", "twice.echo"}}, {"builtin", []string{extension.Emit}}} {
				if err := registerOps(f.Registrar, c.name, c.ops...); !errors.Is(err, extension.ErrConflict) {
					return fmt.Errorf("collision %s %v accepted: %v", c.name, c.ops, err)
				}
			}
			return nil
		}},
		// Entry operations exist because config declares them: the
		// toolbelt registers exactly the operations a registration's
		// entries declare, as <registration>.<entry>.<name> under the
		// namespace and conflict rules, serves them from the entry
		// handler and only in the scopes where the entry is in effect,
		// and refuses everything else as undeclared, granted or not.
		{"entry_operations", func(f ToolbeltFixture) error {
			ctx := context.Background()
			var got []extension.EntryCall
			handler := func(_ context.Context, a extension.Authority, c extension.EntryCall) (domain.Payload, error) {
				got = append(got, c)
				return c.Input, nil
			}
			decl := func(entry, name string, scopes ...domain.ID) extension.EntryOperation {
				return extension.EntryOperation{Entry: entry, EntryOperationDecl: extension.EntryOperationDecl{Name: name, Summary: "Look a customer up."}, Scopes: scopes}
			}
			reg := func(name string, ops ...extension.EntryOperation) extension.Registration {
				return extension.Registration{Version: extension.ContractVersion, Name: name, EntryOperations: ops, EntryHandler: handler}
			}
			for _, c := range []struct {
				why string
				reg extension.Registration
				err error
			}{
				{"an entry named outside the segment rule", reg("malformed", decl("crm.eu", "lookup", f.Authority.ScopeID)), extension.ErrInvalid},
				{"an operation named outside the segment rule", reg("malformed", decl("crm", "Lookup", f.Authority.ScopeID)), extension.ErrInvalid},
				{"an entry operation whose full name is too long", reg("malformed", decl(strings.Repeat("e", 63), strings.Repeat("o", 63), f.Authority.ScopeID)), extension.ErrInvalid},
				{"entry operations without a handler", extension.Registration{Version: extension.ContractVersion, Name: "malformed", EntryOperations: []extension.EntryOperation{decl("crm", "lookup", f.Authority.ScopeID)}}, extension.ErrInvalid},
				{"an entry operation declared twice", reg("twice", decl("crm", "lookup", f.Authority.ScopeID), decl("crm", "lookup", "elsewhere")), extension.ErrConflict},
				{"an entry operation colliding with a fixed one", extension.Registration{Version: extension.ContractVersion, Name: "colliding", EntryHandler: handler,
					Operations: []extension.Operation{{Name: "colliding.crm.lookup", Handler: func(context.Context, extension.Authority, domain.Payload) (domain.Payload, error) {
						return domain.Payload{}, nil
					}}},
					EntryOperations: []extension.EntryOperation{decl("crm", "lookup", f.Authority.ScopeID)}}, extension.ErrConflict},
			} {
				if err := f.Registrar.Register(c.reg); !errors.Is(err, c.err) {
					return fmt.Errorf("%s accepted: %v", c.why, err)
				}
			}
			if err := f.Registrar.Register(reg("entries", decl("crm", "lookup", f.Authority.ScopeID), decl("crm", "archive", "elsewhere"))); err != nil {
				return fmt.Errorf("declared entry operations refused: %v", err)
			}
			a := f.Authority
			a.Operations = append(slices.Clone(a.Operations), "entries.crm.lookup", "entries.crm.archive")
			token, err := f.Issuer.Issue(ctx, a)
			if err != nil {
				return err
			}
			input := domain.Payload{Schema: "fixture.lookup.v1", Data: []byte(`{"id":"c1"}`)}
			out, err := f.Belt.Call(ctx, token, extension.ToolCall{Operation: "entries.crm.lookup", Input: input})
			if err != nil {
				return fmt.Errorf("a declared entry operation refused: %v", err)
			}
			if !reflect.DeepEqual(input, out.Output) || len(got) != 1 || got[0].Entry != "crm" || got[0].Operation != "lookup" {
				return fmt.Errorf("entry handler not given the entry and operation: %+v", got)
			}
			if _, err := f.Belt.Call(ctx, token, extension.ToolCall{Operation: "entries.crm.archive"}); !errors.Is(err, extension.ErrUndeclared) {
				return fmt.Errorf("entry operation called from a scope its entry isn't in accepted: %v", err)
			}
			// What no entry declares can't be called, even by a token that
			// names it (a toolbelt may refuse to issue that token at all).
			a.Operations = append(a.Operations, "entries.crm.delete")
			if token, err = f.Issuer.Issue(ctx, a); errors.Is(err, extension.ErrUndeclared) {
				return nil
			} else if err != nil {
				return err
			}
			if _, err := f.Belt.Call(ctx, token, extension.ToolCall{Operation: "entries.crm.delete"}); !errors.Is(err, extension.ErrUndeclared) {
				return fmt.Errorf("an entry operation config doesn't declare accepted: %v", err)
			}
			return nil
		}},
		{"emission_causation", func(f ToolbeltFixture) error {
			e := domain.Event{ID: "emission", Type: "fixture.changed.v1", DeliveryID: "report", OccurredAt: NewClock().Now()}
			out, err := f.Belt.Call(context.Background(), f.Token, extension.ToolCall{Operation: extension.Emit, Event: &e})
			if err != nil {
				return err
			}
			if out.Event == nil {
				return fmt.Errorf("no accepted emission")
			}
			saved := out.Event.Event
			if saved.CausationID != f.Authority.TriggerID || saved.WorkID != f.Authority.WorkID || saved.ExecutionID != f.Authority.ExecutionID {
				return fmt.Errorf("emission lost causation/authority")
			}
			e.ID = "forged"
			e.CausationID = "foreign"
			if _, err := f.Belt.Call(context.Background(), f.Token, extension.ToolCall{Operation: extension.Emit, Event: &e}); !errors.Is(err, extension.ErrUnauthorized) {
				return fmt.Errorf("forged causation accepted: %v", err)
			}
			e.CausationID = ""
			e.Type = "undeclared"
			if _, err := f.Belt.Call(context.Background(), f.Token, extension.ToolCall{Operation: extension.Emit, Event: &e}); !errors.Is(err, extension.ErrUndeclared) {
				return fmt.Errorf("undeclared event accepted: %v", err)
			}
			return nil
		}},
		// A family its registration seals is emitted only through that
		// registration's own operations: the builtin emit refuses it even
		// to an execution whose authority lists it, so a route can trust
		// it passed the operation's checks.
		{"sealed_family", func(f ToolbeltFixture) error {
			ctx := context.Background()
			if err := f.Registrar.Register(extension.Registration{Version: extension.ContractVersion, Name: "unsealed", EventTypes: []string{"unsealed.opened"}, SealedEventTypes: []string{"unsealed.other"}}); !errors.Is(err, extension.ErrInvalid) {
				return fmt.Errorf("a sealed type outside the registration's event types accepted: %v", err)
			}
			if err := f.Registrar.Register(extension.Registration{Version: extension.ContractVersion, Name: "sealer", EventTypes: []string{"sealer.opened", "sealer.noted"}, SealedEventTypes: []string{"sealer.opened"}}); err != nil {
				return err
			}
			a := f.Authority
			a.EventTypes = append(slices.Clone(a.EventTypes), "sealer.opened", "sealer.noted")
			token, err := f.Issuer.Issue(ctx, a)
			if err != nil {
				return err
			}
			e := domain.Event{ID: "noted", Type: "sealer.noted", DeliveryID: "noted", OccurredAt: NewClock().Now()}
			if _, err := f.Belt.Call(ctx, token, extension.ToolCall{Operation: extension.Emit, Event: &e}); err != nil {
				return fmt.Errorf("an unsealed family of the same registration refused: %v", err)
			}
			e = domain.Event{ID: "opened", Type: "sealer.opened", DeliveryID: "opened", OccurredAt: NewClock().Now()}
			if _, err := f.Belt.Call(ctx, token, extension.ToolCall{Operation: extension.Emit, Event: &e}); !errors.Is(err, extension.ErrUnauthorized) {
				return fmt.Errorf("sealed family emitted through the builtin emit: %v", err)
			}
			return nil
		}},
		{"child_and_extension_operation", func(f ToolbeltFixture) error {
			ctx := context.Background()
			child := domain.Work{ID: "child", Kind: "fixture.child", ScopeID: "foreign"}
			if _, err := f.Belt.Call(ctx, f.Token, extension.ToolCall{Operation: extension.CreateWork, Child: &child}); !errors.Is(err, extension.ErrUnauthorized) {
				return fmt.Errorf("cross-scope child accepted: %v", err)
			}
			child.ScopeID = ""
			// Authority names the kinds of child Work it may ask for; any
			// other kind is refused, whatever the caller was told.
			ungranted := domain.Work{ID: "ungranted", Kind: "fixture.ungranted"}
			if _, err := f.Belt.Call(ctx, f.Token, extension.ToolCall{Operation: extension.CreateWork, Child: &ungranted}); !errors.Is(err, extension.ErrUnauthorized) {
				return fmt.Errorf("child of a kind the authority doesn't grant accepted: %v", err)
			}
			out, err := f.Belt.Call(ctx, f.Token, extension.ToolCall{Operation: extension.CreateWork, Child: &child})
			if err != nil {
				return err
			}
			if out.Event == nil || out.Event.Event.CausationID != f.Authority.TriggerID {
				return fmt.Errorf("child lost causation")
			}
			if out.Work == nil || out.Work.ParentID != f.Authority.WorkID || out.Work.ScopeID != f.Authority.ScopeID {
				return fmt.Errorf("child lost parent authority")
			}
			input := domain.Payload{Schema: "fixture.echo.v1", Data: []byte(`{"ok":true}`)}
			out, err = f.Belt.Call(ctx, f.Token, extension.ToolCall{Operation: "fixture.echo", Input: input})
			if err != nil {
				return err
			}
			if !reflect.DeepEqual(input, out.Output) {
				return fmt.Errorf("extension operation lost payload")
			}
			return nil
		}},
		// What a handler answers is about what it was asked for: its own
		// refusal reaches the caller as it wrote it, and finding nothing
		// is never told as a loss of the caller's authority.
		{"handler_refusals", func(f ToolbeltFixture) error {
			ctx := context.Background()
			own := &extension.OperationError{Code: "not_found", Message: "no such item"}
			handler := func(err error) func(context.Context, extension.Authority, domain.Payload) (domain.Payload, error) {
				return func(context.Context, extension.Authority, domain.Payload) (domain.Payload, error) {
					return domain.Payload{}, err
				}
			}
			if err := f.Registrar.Register(extension.Registration{Version: extension.ContractVersion, Name: "refusing", Operations: []extension.Operation{
				{Name: "refusing.own", Handler: handler(own)},
				{Name: "refusing.missing", Handler: handler(fmt.Errorf("item 7: %w", storage.ErrNotFound))},
			}}); err != nil {
				return err
			}
			a := f.Authority
			a.Operations = []string{"refusing.own", "refusing.missing"}
			token, err := f.Issuer.Issue(ctx, a)
			if err != nil {
				return err
			}
			var refused *extension.OperationError
			if _, err := f.Belt.Call(ctx, token, extension.ToolCall{Operation: "refusing.own"}); !errors.As(err, &refused) || *refused != *own {
				return fmt.Errorf("a handler's refusal reached the caller as %v", err)
			}
			if _, err := f.Belt.Call(ctx, token, extension.ToolCall{Operation: "refusing.missing"}); !errors.Is(err, storage.ErrNotFound) || errors.Is(err, extension.ErrUnauthorized) {
				return fmt.Errorf("a handler that found nothing reached the caller as %v", err)
			}
			return nil
		}},
		// Whoever holds a key takes the news that arrives on it, so an
		// execution gives its child no key of an extension's or the core's.
		{"child_keys", func(f ToolbeltFixture) error {
			ctx := context.Background()
			for n, key := range []domain.CorrelationKey{
				{Source: "fixture", ExternalID: "unclaimed"},
				{Source: "fixture/account", ExternalID: "unclaimed"},
				domain.LineageKey("another-work"),
			} {
				child := domain.Work{ID: domain.ID(fmt.Sprint("taker-", n)), Kind: "fixture.child", CorrelationKeys: []domain.CorrelationKey{key}}
				var oe *extension.OperationError
				if _, err := f.Belt.Call(ctx, f.Token, extension.ToolCall{Operation: extension.CreateWork, Child: &child}); !errors.As(err, &oe) || oe.Code != extension.CodeKeyNotYours {
					return fmt.Errorf("child given %s/%s, a key that isn't the caller's: %v", key.Source, key.ExternalID, err)
				}
			}
			own := domain.CorrelationKey{Source: "caller-chosen", ExternalID: "report"}
			child := domain.Work{ID: "keyed", Kind: "fixture.child", CorrelationKeys: []domain.CorrelationKey{own}}
			out, err := f.Belt.Call(ctx, f.Token, extension.ToolCall{Operation: extension.CreateWork, Child: &child})
			if err != nil {
				return fmt.Errorf("child with a key of the caller's own refused: %w", err)
			}
			if out.Work == nil || !slices.Contains(out.Work.CorrelationKeys, own) {
				return fmt.Errorf("child lost the key it was given: %+v", out.Work)
			}
			return nil
		}},
		// cancel_work ends only the caller's own child Work that hasn't
		// ended, and records who cancelled it, caused by the trigger.
		{"cancel_child", func(f ToolbeltFixture) error {
			ctx := context.Background()
			child := domain.Work{ID: "cancellable", Kind: "fixture.child"}
			if _, err := f.Belt.Call(ctx, f.Token, extension.ToolCall{Operation: extension.CreateWork, Child: &child}); err != nil {
				return err
			}
			for _, target := range []domain.ID{f.Authority.WorkID, "unknown"} {
				if _, err := f.Belt.Call(ctx, f.Token, extension.ToolCall{Operation: extension.CancelWork, Cancel: &extension.CancelRequest{Work: target}}); !errors.Is(err, extension.ErrUnauthorized) {
					return fmt.Errorf("cancel of Work that isn't the caller's child accepted (%s): %v", target, err)
				}
			}
			out, err := f.Belt.Call(ctx, f.Token, extension.ToolCall{Operation: extension.CancelWork, Cancel: &extension.CancelRequest{Work: child.ID, Reason: "no longer needed"}})
			if err != nil {
				return err
			}
			if out.Work == nil || out.Work.ID != child.ID || out.Work.State != domain.WorkCancelled {
				return fmt.Errorf("cancelled child not returned cancelled: %+v", out.Work)
			}
			if out.Event == nil || out.Event.Event.Type != domain.TypeChildCancel || out.Event.Event.WorkID != child.ID || out.Event.Event.CausationID != f.Authority.TriggerID {
				return fmt.Errorf("cancel not recorded on the child with the trigger's causation")
			}
			// The record is the host's, from a source no execution emits
			// from, so the caller can't pre-empt or replace it.
			if out.Event.Event.Source != domain.LineageSource {
				return fmt.Errorf("cancel recorded from source %q, not the host's %q", out.Event.Event.Source, domain.LineageSource)
			}
			var oe *extension.OperationError
			if _, err := f.Belt.Call(ctx, f.Token, extension.ToolCall{Operation: extension.CancelWork, Cancel: &extension.CancelRequest{Work: child.ID}}); !errors.As(err, &oe) || oe.Code != extension.CodeWorkEnded {
				return fmt.Errorf("cancel of ended child Work accepted: %v", err)
			}
			return nil
		}},
		{"wait_releases_authority", func(f ToolbeltFixture) error {
			timeout := NewClock().Now().Add(time.Hour)
			out, err := f.Belt.Call(context.Background(), f.Token, extension.ToolCall{Operation: extension.Wait, Wait: &extension.WaitRequest{Match: domain.EventMatch{Keys: []domain.CorrelationKey{{Source: "fixture", ExternalID: "item"}}, Types: []string{"fixture.changed.v1"}}, Timeout: &timeout}})
			if err != nil {
				return err
			}
			if out.Wait == nil || out.Wait.TimeoutTimerID == "" {
				return fmt.Errorf("wait missing durable timeout")
			}
			if _, err := f.Belt.Call(context.Background(), f.Token, extension.ToolCall{Operation: extension.ReadContext}); !errors.Is(err, extension.ErrUnauthorized) {
				return fmt.Errorf("waiting execution retained authority: %v", err)
			}
			return nil
		}},
		{"wait_for_a_time_alone", func(f ToolbeltFixture) error {
			// With nothing to end it, a wait is refused, and the caller
			// keeps its authority to ask again.
			if _, err := f.Belt.Call(context.Background(), f.Token, extension.ToolCall{Operation: extension.Wait, Wait: &extension.WaitRequest{}}); err == nil {
				return fmt.Errorf("a wait nothing could end accepted")
			}
			timeout := NewClock().Now().Add(time.Hour)
			out, err := f.Belt.Call(context.Background(), f.Token, extension.ToolCall{Operation: extension.Wait, Wait: &extension.WaitRequest{Timeout: &timeout}})
			if err != nil {
				return fmt.Errorf("a wait for a time alone refused: %w", err)
			}
			if out.Wait == nil || out.Wait.TimeoutTimerID == "" {
				return fmt.Errorf("a wait for a time alone has no durable timeout")
			}
			// With no types it would end with any Event on its keys.
			if !slices.Equal(out.Wait.Match.Types, []string{domain.TypeWaitTimeout}) {
				return fmt.Errorf("a wait for a time alone can end with %q", out.Wait.Match.Types)
			}
			return nil
		}},
		{"outcome_releases_authority", func(f ToolbeltFixture) error {
			_, err := f.Belt.Call(context.Background(), f.Token, extension.ToolCall{Operation: extension.DeclareOutcome, Outcome: &domain.Outcome{Kind: domain.OutcomeCompleted}})
			if err != nil {
				return err
			}
			if _, err := f.Belt.Call(context.Background(), f.Token, extension.ToolCall{Operation: extension.ReadContext}); !errors.Is(err, extension.ErrUnauthorized) {
				return fmt.Errorf("terminal execution retained authority: %v", err)
			}
			return nil
		}},
		{"files_by_reference", checkFiles},
	}
}

// checkFiles is the files_by_reference case: a file moves between an
// execution and an operation by reference. A call may name only a file its
// execution sent, the handler is told the file as the host holds it
// (extension.CallFiles), a file an operation hands back is one the
// execution may read, the same content sent again is the same file, and
// nothing moves once the token has lost authority.
func checkFiles(f ToolbeltFixture) error {
	ctx := context.Background()
	if f.Files == nil {
		return errors.New("the toolbelt moves no files")
	}
	var seen []extension.File
	reg := extension.Registration{Version: extension.ContractVersion, Name: "filer", Operations: []extension.Operation{{Name: "filer.take",
		Handler: func(ctx context.Context, _ extension.Authority, in domain.Payload) (domain.Payload, error) {
			seen = extension.CallFiles(ctx)
			named, _, err := extension.NamedFile(in.Data)
			if err != nil {
				return domain.Payload{}, err
			}
			out, _ := json.Marshal(map[string]any{"name": named.Name, "file": named})
			return domain.Payload{Schema: extension.FileSchema, Data: out}, nil
		}}}}
	if err := f.Registrar.Register(reg); err != nil {
		return err
	}
	a := f.Authority
	a.Operations = append(slices.Clone(a.Operations), "filer.take")
	token, err := f.Issuer.Issue(ctx, a)
	if err != nil {
		return err
	}
	content := []byte(strings.Repeat("load run ", 4096))
	sent, err := f.Files.PutFile(ctx, token, "run.tar.gz", "application/gzip", bytes.NewReader(content))
	if err != nil {
		return fmt.Errorf("a file refused: %w", err)
	}
	if sent.ID == "" || sent.Size != int64(len(content)) || sent.Name != "run.tar.gz" {
		return fmt.Errorf("the file sent is %+v", sent)
	}
	again, err := f.Files.PutFile(ctx, token, "run.tar.gz", "application/gzip", bytes.NewReader(content))
	if err != nil || again.ID != sent.ID {
		return fmt.Errorf("the same content sent again is another file (%v), so a retried call names another input", err)
	}
	call := func(file extension.File) (extension.ToolResult, error) {
		seen = nil
		data, _ := json.Marshal(map[string]any{"file": file})
		return f.Belt.Call(ctx, token, extension.ToolCall{Operation: "filer.take", Input: domain.Payload{Data: data}})
	}
	claimed := sent
	claimed.Size = 1
	out, err := call(claimed)
	if err != nil {
		return fmt.Errorf("a call naming a file the execution sent refused: %w", err)
	}
	if len(seen) != 1 || seen[0].ID != sent.ID || seen[0].Size != sent.Size {
		return fmt.Errorf("the handler was told %+v, not the file as the host holds it", seen)
	}
	handed, ok, err := extension.OutputFile(out.Output)
	if err != nil || !ok || handed.ID != sent.ID {
		return fmt.Errorf("the file handed back: %+v %v %v", handed, ok, err)
	}
	got, r, err := f.Files.OpenFile(ctx, token, handed.ID)
	if err != nil {
		return fmt.Errorf("a file the execution holds unreadable: %w", err)
	}
	b, err := io.ReadAll(r)
	r.Close()
	if err != nil || !bytes.Equal(b, content) || got.ID != sent.ID {
		return fmt.Errorf("the file read back differs: %d bytes, %v", len(b), err)
	}
	for _, forged := range []extension.File{{ID: "forged", Size: 4}, {ID: sent.ID + "x", Size: sent.Size}} {
		if _, err := call(forged); !errors.Is(err, extension.ErrUnauthorized) {
			return fmt.Errorf("a call naming a file the execution didn't send accepted: %v", err)
		}
		if seen != nil {
			return errors.New("a call naming a file the execution didn't send reached its handler")
		}
		if _, _, err := f.Files.OpenFile(ctx, token, forged.ID); !errors.Is(err, extension.ErrUnauthorized) {
			return fmt.Errorf("a file the execution doesn't hold read: %v", err)
		}
	}
	if err := f.Issuer.Revoke(ctx, token); err != nil {
		return err
	}
	if _, err := f.Files.PutFile(ctx, token, "late.txt", "text/plain", strings.NewReader("late")); !errors.Is(err, extension.ErrUnauthorized) {
		return fmt.Errorf("a revoked token sent a file: %v", err)
	}
	if _, _, err := f.Files.OpenFile(ctx, token, sent.ID); !errors.Is(err, extension.ErrUnauthorized) {
		return fmt.Errorf("a revoked token read a file: %v", err)
	}
	return nil
}

func RunToolbelt(t *testing.T, factory func() ToolbeltFixture) {
	t.Helper()
	for _, c := range ToolbeltCases() {
		t.Run(c.Name, func(t *testing.T) {
			if err := c.Check(factory()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// CheckObserver verifies boundary validation and redaction without an exporter.
func CheckObserver(o observability.Observer, records func() []observability.Record) error {
	ctx := context.Background()
	valid := observability.Record{Name: "execution.completed", At: NewClock().Now(), Correlation: observability.Correlation{WorkID: "work", EventID: "event", ExecutionID: "execution", ScopeID: "scope", ExecutorBinding: "shell", TraceID: "trace"}, Attributes: map[string]string{"message": "bearer secret-value", "OS_TOKEN": "unknown-value"}}
	cost := 0.25
	tokens := uint64(42)
	valid.Usage = &observability.Measurement{InputTokens: &tokens, Cost: &cost, Currency: "USD"}
	for _, field := range []string{"work", "event", "execution", "scope", "binding", "trace"} {
		bad := valid
		switch field {
		case "work":
			bad.Correlation.WorkID = ""
		case "event":
			bad.Correlation.EventID = ""
		case "execution":
			bad.Correlation.ExecutionID = ""
		case "scope":
			bad.Correlation.ScopeID = ""
		case "binding":
			bad.Correlation.ExecutorBinding = ""
		case "trace":
			bad.Correlation.TraceID = ""
		}
		if err := o.Observe(ctx, bad); err == nil {
			return fmt.Errorf("missing %s correlation accepted", field)
		}
	}
	// A scan record precedes any Event; it must be anchored by its source
	// rather than accepted with neither an Event nor a source.
	unanchored := observability.Record{Name: "ingress.scan_failed", At: valid.At, Correlation: observability.Correlation{ScopeID: "scope", TraceID: "trace"}, Attributes: map[string]string{}}
	if err := o.Observe(ctx, unanchored); err == nil {
		return fmt.Errorf("unanchored ingress record accepted")
	}
	// So is a provider health record, anchored by the provider's name.
	unanchored.Name = "provider.timing_out"
	if err := o.Observe(ctx, unanchored); err == nil {
		return fmt.Errorf("unanchored provider record accepted")
	}
	// An operator record needs no scope, but only because the operator who
	// made the call anchors it.
	unanchored.Name, unanchored.Correlation.ScopeID = "operator.secret_set", ""
	if err := o.Observe(ctx, unanchored); err == nil {
		return fmt.Errorf("unanchored operator record accepted")
	}
	if err := o.Observe(ctx, valid); err != nil {
		return err
	}
	got := records()
	if len(got) != 1 {
		return fmt.Errorf("invalid records exported")
	}
	if got[0].Attributes["message"] != "bearer [REDACTED]" || got[0].Attributes["OS_TOKEN"] != "[REDACTED]" {
		return fmt.Errorf("secret escaped redaction")
	}
	if !reflect.DeepEqual(got[0].Correlation, valid.Correlation) {
		return fmt.Errorf("telemetry lost correlation")
	}
	if got[0].Usage == nil || got[0].Usage.InputTokens == nil || *got[0].Usage.InputTokens != tokens || got[0].Usage.Cost == nil || *got[0].Usage.Cost != cost || got[0].Usage.Currency != "USD" {
		return fmt.Errorf("executor usage/cost missing")
	}
	if valid.Attributes["message"] != "bearer secret-value" {
		return fmt.Errorf("redaction mutated caller")
	}
	return nil
}
func RunObserver(t *testing.T, o observability.Observer, records func() []observability.Record) {
	t.Helper()
	if err := CheckObserver(o, records); err != nil {
		t.Fatal(err)
	}
}
