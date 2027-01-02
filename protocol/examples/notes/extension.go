package notes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk"
	"github.com/open-conduit/open-conduit/storage"
)

// Build returns the served extension. onFault performs an armed fault for
// the subprocess (crash, partial response, hang, panic); nil ignores faults.
func Build(o Options, onFault func(Fault)) *sdk.Extension {
	fault := func(method string) (Fault, bool) {
		f, ok := TakeFault(o.StateDir, method)
		if ok && onFault != nil && f.Mode != "reenter" {
			onFault(f)
		}
		return f, ok
	}
	if o.Fixture {
		return fixture(fault)
	}
	m := Manifest(o)
	var mu sync.Mutex
	sources := map[string]*Ingress{}
	ext := &sdk.Extension{Manifest: m, Upcasters: Upcasters()}
	ext.Migrate = func(ctx context.Context, h *sdk.Host, from, to int) error {
		if from >= 2 || to < 2 {
			return nil
		}
		entries, err := h.List(ctx, IndexNS, "")
		if err != nil {
			return err
		}
		for _, e := range entries {
			if err := h.Update(ctx, IndexNS, e.Key, func(old []byte, found bool) ([]byte, error) {
				if !found || strings.HasPrefix(string(old), "{") {
					return old, nil // already migrated: idempotent
				}
				return json.Marshal(map[string]string{"text": string(old)})
			}); err != nil {
				return err
			}
		}
		return nil
	}
	ext.Validate = func(_ context.Context, p protocol.ValidateParams) error {
		// The route's binding check: a note's Work runs alone.
		if p.Kind == protocol.ValidateBinding && p.Binding != nil && slices.Contains(p.Binding.Operations, extension.CreateWork) {
			return errors.New("a notes route's binding may not grant create_work")
		}
		if p.Kind == protocol.ValidateResource && p.Type == Scratch {
			_, err := parseScratch(p.Config)
			return err
		}
		if p.Kind == protocol.ValidateContainer && p.Type == Pod {
			_, err := extension.ParseContainerConfig(p.Config)
			return err
		}
		if p.Kind == protocol.ValidateTunnel && p.Type == Relay {
			return parseRelay(p.Config)
		}
		if p.Kind == protocol.ValidateVerifier && p.Type == Badge {
			_, err := parseBadges(p.Config)
			return err
		}
		if p.Kind == protocol.ValidateSandbox && p.Type == Jail {
			_, err := parseJail(p.Config)
			return err
		}
		if p.Kind != protocol.ValidateExtension || p.Type != "notes" {
			return nil
		}
		var cfg struct {
			Service string `json:"service"`
		}
		if json.Unmarshal(p.Config, &cfg) != nil || cfg.Service == "" {
			return errors.New("a notes entry needs a service file")
		}
		return nil
	}
	scopes := func() []string {
		mu.Lock()
		defer mu.Unlock()
		var out []string
		for _, in := range sources {
			out = append(out, in.Scope)
		}
		return out
	}
	ext.Configure = func(ctx context.Context, h *sdk.Host, p protocol.ConfigureParams) (protocol.ConfigureResult, error) {
		var out protocol.ConfigureResult
		next := map[string]*Ingress{}
		for _, e := range p.Entries {
			if e.Type != "notes" {
				continue
			}
			var cfg struct {
				Service string `json:"service"`
			}
			if err := json.Unmarshal(e.Config, &cfg); err != nil || cfg.Service == "" {
				return out, protocol.Errorf(protocol.CodeInvalid, "notes entry needs a service file")
			}
			source := entrySource(e)
			name := source.Namespace
			next[name] = &Ingress{Service: cfg.Service, Scope: e.ScopeID, Release: o.Release, StableIdentity: o.StableIdentity}
			out.WebhookPaths = append(out.WebhookPaths, "/"+name)
			out.Sources = append(out.Sources, protocol.SourceDecl{Name: name, Source: source, IntervalSeconds: 60, Families: []protocol.EventFamily{{Type: Changed, ReDerivable: true}, {Type: Deleted, Loss: m.Provides.Families[1].Loss}}})
		}
		mu.Lock()
		sources = next
		mu.Unlock()
		return out, nil
	}
	ext.EntrySources("notes", func(e protocol.ConfigEntry) ([]protocol.Source, error) {
		return []protocol.Source{entrySource(e)}, nil
	})
	ext.Ingress = func(name string) (extension.Ingress, bool) {
		mu.Lock()
		defer mu.Unlock()
		in, ok := sources[name]
		if !ok {
			return nil, false
		}
		return &faulty{in: in, fault: fault}, true
	}
	ext.Routes = map[string]extension.RouteHandler{"notes": routeFunc(func(_ context.Context, in extension.RouteInput) (extension.RouteDecision, error) {
		e := in.Event.Event
		if e.Type != Changed || e.CorrelationKey == nil {
			return extension.RouteDecision{}, nil
		}
		fault("route.match")
		id := e.CorrelationKey.ExternalID
		return extension.RouteDecision{Match: true, CreateID: domain.ID("notes/" + id), Kind: Kind, Display: Display(id)}, nil
	})}
	ext.Triggers = map[string]func([]domain.Event) int{Kind: func(in []domain.Event) int { return len(in) - 1 }}
	ext.Recurrences = map[string]sdk.RecurrenceFunc{Recurrence: func(_ []byte, fired domain.Timer, _ time.Time) (*domain.Event, *domain.Timer, error) {
		if f, ok := fault("recurrence.next"); ok && f.Mode == "reenter" {
			// A callback while serving an in-transaction method: the host
			// refuses it with reentrant_call.
			if _, _, err := reenter(); err != nil {
				return nil, nil, err
			}
		}
		occ := domain.Event{Type: Indexed, Source: Name + "/daily", DeliveryID: "daily/" + fired.FireAt.UTC().Format(time.RFC3339)}
		next := fired
		next.FireAt = fired.FireAt.Add(24 * time.Hour)
		return &occ, &next, nil
	}}
	ext.Operations = []extension.Operation{
		{Name: "notes.lookup", Handler: func(ctx context.Context, _ extension.Authority, in domain.Payload) (domain.Payload, error) {
			var req struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(in.Data, &req) != nil || req.ID == "" {
				return domain.Payload{}, &extension.OperationError{Code: "bad_request", Message: "lookup needs an id"}
			}
			v, _, err := sdk.HostFrom(ctx).Get(ctx, IndexNS, req.ID)
			if errors.Is(err, storage.ErrNotFound) {
				return domain.Payload{}, &extension.OperationError{Code: "unknown_note", Message: "no note " + req.ID}
			}
			if err != nil {
				return domain.Payload{}, err
			}
			out, _ := json.Marshal(map[string]string{"text": indexText(v)})
			return domain.Payload{Schema: "notes.lookup.v1", Data: out}, nil
		}},
		{Name: "notes.annotate", Emit: func(ctx context.Context, _ extension.Authority, in domain.Payload) (extension.EmitPlan, error) {
			var req struct {
				Note string `json:"note"`
			}
			_ = json.Unmarshal(in.Data, &req)
			id := extension.CallRequestID(ctx)
			if id == "" {
				id = "annotation"
			}
			return extension.EmitPlan{Event: domain.Event{Type: Annotated, DeliveryID: "annotate/" + id}, Commit: func(em extension.Emitted) (extension.EmitCommit, error) {
				if _, ok := fault("emit.commit"); ok {
					return extension.EmitCommit{}, errors.New("unreachable after a fault")
				}
				out, _ := json.Marshal(map[string]any{"event": em.Event.Event.ID, "depth": em.Depth})
				return extension.EmitCommit{Records: []extension.Record{{Namespace: Name + ".annotations", Key: string(em.Event.Event.ID), Value: []byte(req.Note)}}, Output: domain.Payload{Schema: "notes.annotation.v1", Data: out}}, nil
			}}, nil
		}},
	}
	ext.Tasks = map[string]func(context.Context, *sdk.Host) error{
		"notes-index":  func(ctx context.Context, h *sdk.Host) error { return index(ctx, h, o, ext) },
		"notes-derive": func(ctx context.Context, h *sdk.Host) error { return derive(ctx, h) },
		TelemetryTask:  func(ctx context.Context, h *sdk.Host) error { return telemetry(ctx, h, o, scopes()) },
		ConfigTask:     func(ctx context.Context, h *sdk.Host) error { return proposeConfig(ctx, h, o, scopes()) },
	}
	ext.ConfigCandidate = candidateFor
	ext.Sink = func(_ context.Context, _ *sdk.Host, e protocol.TelemetryEvent) error {
		return appendLine(o.StateDir, "sink.log", e.ScopeID+" "+e.Name)
	}
	ext.Checks = map[string]func(context.Context, *sdk.Host, bool) (string, error){"notes": func(context.Context, *sdk.Host, bool) (string, error) { return "ok", nil }}
	ext.Webhooks = func(path string) (http.Handler, bool) {
		name := strings.TrimPrefix(path, "/")
		mu.Lock()
		_, ok := sources[name]
		mu.Unlock()
		if !ok {
			return nil, false
		}
		return webhook(name), true
	}
	ext.Providers = map[string]extension.ResourceProvider{Scratch: scratch{stateDir: o.StateDir}}
	ext.Sandboxes = map[string]extension.SandboxProvider{Jail: jail{}}
	ext.Containers = map[string]extension.ContainerProvider{Pod: newPod()}
	ext.Tunnels = map[string]extension.TunnelProvider{Relay: relay{}}
	ext.Verifiers = map[string]extension.CredentialVerifier{Badge: badges{now: time.Now}}
	ext.Exporter = exporter{stateDir: o.StateDir}
	ext.Annotate = annotate
	ext.RunLayer = func(_ context.Context, _ *sdk.Host, r extension.RunEnvironmentRequest) (extension.RunLayer, error) {
		layer := extension.RunLayer{Env: map[string]string{"NOTES_WORK": string(r.Owner.WorkID), "NOTES_CONNECTION": r.Connection, "NOTES_BINDING": r.Binding}}
		if r.FilesDir != "" {
			layer.Files = map[string]string{"notes.conf": "work = " + string(r.Owner.WorkID) + "\n"}
			layer.Env["NOTES_CONFIG"] = filepath.Join(r.FilesDir, "notes.conf")
		}
		return layer, nil
	}
	ext.Actions = func(ctx context.Context, _ *sdk.Host, t extension.ActionTarget) ([]extension.Action, error) {
		return Actions{}.Actions(ctx, t)
	}
	ext.Act = func(ctx context.Context, _ *sdk.Host, c extension.ActionCall) (extension.ActionPlan, error) {
		return Actions{}.Invoke(ctx, c)
	}
	ext.Panels = func(ctx context.Context, _ *sdk.Host, t extension.ActionTarget) ([]extension.Panel, error) {
		return Actions{}.Panels(ctx, t)
	}
	ext.Setups = map[string]extension.Setup{Name: Setup{}}
	ext.Render = func(e domain.Event) (string, bool) {
		if e.Type != Changed || e.CorrelationKey == nil {
			return "", false
		}
		return "note " + e.CorrelationKey.ExternalID + ": " + Text(e.Data), true
	}
	return ext
}

// reenter is replaced by the subprocess with a real host callback.
var reenter = func() ([]byte, string, error) { return nil, "", nil }

// SetReenter installs the callback used by the reenter fault.
func SetReenter(f func() ([]byte, string, error)) { reenter = f }

func indexText(v []byte) string {
	var m struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(v, &m) == nil && m.Text != "" {
		return m.Text
	}
	return string(v)
}

// index stores each changed note's text under notes.index and derives a
// notes.note.indexed Event whose record joins the same transaction.
func index(ctx context.Context, h *sdk.Host, o Options, ext *sdk.Extension) error {
	events, err := h.Events(ctx, 0, 1000)
	if err != nil {
		return err
	}
	for _, a := range events {
		e := a.Event
		if e.Type != Changed || e.CorrelationKey == nil {
			continue
		}
		data, err := sdk.Upcast(ext.Manifest, ext.Upcasters, e.Data)
		if err != nil {
			continue // an unreadable payload is skipped deterministically
		}
		value := []byte(Text(data))
		if kvVersion(o.Release) >= 2 {
			value, _ = json.Marshal(map[string]string{"text": Text(data)})
		}
		scope := strings.TrimPrefix(e.Source, Name+"/")
		if _, _, err := h.Accept(ctx, protocol.EventAcceptParams{ScopeID: scope, Parent: string(e.ID), Event: protocol.Event{Type: Indexed, Source: Name + "/index", DeliveryID: "indexed/" + string(e.ID)}, Records: []protocol.KVPut{{Namespace: IndexNS, Key: e.CorrelationKey.ExternalID, Value: value}}}); err != nil {
			return err
		}
	}
	return nil
}

// derive extends one causal chain by a derived Event per run, from the
// first changed note; the chain's depth and rate bounds are the host's.
func derive(ctx context.Context, h *sdk.Host) error {
	last, _, err := h.Get(ctx, Name+".chain", "last")
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	parent, scope := string(last), ""
	if parent != "" {
		raw, _, err := h.Get(ctx, Name+".chain", "scope")
		if err != nil {
			return err
		}
		scope = string(raw)
	}
	if parent == "" {
		events, err := h.Events(ctx, 0, 1000)
		if err != nil {
			return err
		}
		for _, a := range events {
			if a.Event.Type == Changed {
				parent, scope = string(a.Event.ID), strings.TrimPrefix(a.Event.Source, Name+"/")
				break
			}
		}
		if parent == "" {
			return nil
		}
	}
	n := 0
	if raw, _, err := h.Get(ctx, Name+".chain", "n"); err == nil {
		n, _ = strconv.Atoi(string(raw))
	}
	accepted, _, err := h.Accept(ctx, protocol.EventAcceptParams{ScopeID: scope, Parent: parent, Event: protocol.Event{Type: Indexed, Source: Name + "/chain", DeliveryID: "chain/" + strconv.Itoa(n)}})
	if err != nil {
		return err
	}
	return h.Commit(ctx, protocol.KVCommitParams{Puts: []protocol.KVPut{
		{Namespace: Name + ".chain", Key: "last", Value: []byte(accepted.Event.ID)},
		{Namespace: Name + ".chain", Key: "scope", Value: []byte(scope)},
		{Namespace: Name + ".chain", Key: "n", Value: []byte(strconv.Itoa(n + 1))},
	}})
}

// fixture serves the fixture profile, declared once: each registration
// sets its handler and its manifest declaration, and TestFixtureManifestIsDerived
// checks the result equals the hand-written Manifest(Options{Fixture: true}).
func fixture(fault func(string) (Fault, bool)) *sdk.Extension {
	return sdk.New("fixture", sdk.Version("1.0.0"), sdk.Command("notes-extension", "--fixture")).
		Family(protocol.Family{Type: "fixture.changed.v1", ReDerivable: true}).
		Operation("fixture.echo", sdk.Handler(func(_ context.Context, _ extension.Authority, in domain.Payload) (domain.Payload, error) {
			fault("operation.call")
			return in, nil
		})).
		Operation("fixture.wait", sdk.Wait(func(context.Context, extension.Authority, domain.Payload) (extension.WaitPlan, error) {
			return extension.WaitPlan{}, extension.ErrInvalid
		})).
		Operation("fixture.report", sdk.Emit(func(ctx context.Context, _ extension.Authority, in domain.Payload) (extension.EmitPlan, error) {
			return extension.EmitPlan{Event: domain.Event{Type: "fixture.changed.v1", DeliveryID: "report/" + extension.CallRequestID(ctx)}, Commit: func(em extension.Emitted) (extension.EmitCommit, error) {
				if _, ok := fault("emit.commit"); ok {
					return extension.EmitCommit{}, errors.New("unreachable after a fault")
				}
				out, _ := json.Marshal(map[string]any{"event": em.Event.Event.ID, "added": em.Added})
				return extension.EmitCommit{Records: []extension.Record{{Namespace: "fixture.reports", Key: string(em.Event.Event.ID), Value: in.Data}}, Output: domain.Payload{Schema: "fixture.report.v1", Data: out}}, nil
			}}, nil
		}), sdk.Commit()).
		// fixture.notify emits without a commit: the Event is accepted and
		// nothing is written or returned.
		Operation("fixture.notify", sdk.Emit(func(ctx context.Context, _ extension.Authority, _ domain.Payload) (extension.EmitPlan, error) {
			return extension.EmitPlan{Event: domain.Event{Type: "fixture.changed.v1", DeliveryID: "notify/" + extension.CallRequestID(ctx)}}, nil
		})).
		// fixture.connection acts as the calling binding's connection: it
		// resolves that connection's secret names named in the input, and
		// answers with the connection and the names it resolved, never
		// their values.
		Operation("fixture.connection", sdk.Handler(fixtureConnection)).
		// fixture.refuse refuses every call, with the code and message
		// the input names.
		Operation("fixture.refuse", sdk.Handler(func(_ context.Context, _ extension.Authority, req RefuseRequest) (domain.Payload, error) {
			return domain.Payload{}, &extension.OperationError{Code: req.Code, Message: req.Message}
		})).
		DependencyFilter(func(filter domain.Payload, e domain.Event) bool { return string(filter.Data) == string(e.Data.Data) })
}

// RefuseRequest is fixture.refuse's input.
type RefuseRequest struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ConnectionRequest is fixture.connection's input.
type ConnectionRequest struct {
	Names []string `json:"names,omitempty"`
}

// ConnectionResult is fixture.connection's output.
type ConnectionResult struct {
	Connection string   `json:"connection"`
	Resolved   []string `json:"resolved"`
}

func fixtureConnection(ctx context.Context, a extension.Authority, req ConnectionRequest) (ConnectionResult, error) {
	out := ConnectionResult{Connection: a.Connection, Resolved: []string{}}
	if a.Connection == "" || len(req.Names) == 0 {
		return out, nil
	}
	values, err := sdk.HostFrom(ctx).ConnectionSecrets(ctx, a.ScopeID, a.Connection, req.Names...)
	if err != nil {
		return out, err
	}
	for _, n := range req.Names {
		if values[n] != "" {
			out.Resolved = append(out.Resolved, n)
		}
	}
	return out, nil
}

type routeFunc func(context.Context, extension.RouteInput) (extension.RouteDecision, error)

func (f routeFunc) Match(ctx context.Context, in extension.RouteInput) (extension.RouteDecision, error) {
	return f(ctx, in)
}

// faulty applies armed faults to ingress calls.
type faulty struct {
	in    *Ingress
	fault func(string) (Fault, bool)
}

func (f *faulty) Spec() extension.IngressSpec { return f.in.Spec() }
func (f *faulty) Push(ctx context.Context, s extension.Source, d extension.Delivery) (extension.PushResult, error) {
	f.fault("ingress.push")
	return f.in.Push(ctx, s, d)
}
func (f *faulty) Reconcile(ctx context.Context, s extension.Scan) (extension.Snapshot, error) {
	f.fault("ingress.reconcile")
	return f.in.Reconcile(ctx, s)
}

// Display is what a note's Work is: the note's name and its page on the
// (fictional) notes service.
func Display(id string) *domain.WorkDisplay {
	return &domain.WorkDisplay{Title: "Note " + id, Ref: id, Links: []domain.Link{{Label: "Note", URL: "https://notes.example/" + id}}}
}

// entrySource is the source a notes entry declares, one for each scope.
func entrySource(e protocol.ConfigEntry) protocol.Source {
	return protocol.Source{Namespace: Name + "/" + e.ScopeID, ScopeID: e.ScopeID}
}
