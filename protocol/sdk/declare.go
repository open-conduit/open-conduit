package sdk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
)

// Declaring each surface once.
//
// New starts an Extension whose manifest is derived from what is registered
// on it: Operation, Route, WorkKind, Task, Check, IngressType, Recurrence,
// Family and DependencyFilter each set the handler and add the declaration that
// enables it, so the two cannot disagree. Hand-set what cannot be inferred
// (permissions, kv_version, the surfaces with no registration method) on
// Manifest or with an Option; a literal Extension keeps working unchanged.
// A registration that cannot be served panics, as http.HandleFunc does.

// Option sets a manifest field New cannot infer.
type Option func(*protocol.Manifest)

// Version sets the manifest's version (required).
func Version(v string) Option { return func(m *protocol.Manifest) { m.Version = v } }

// Summary sets the manifest's one-line summary.
func Summary(s string) Option { return func(m *protocol.Manifest) { m.Summary = s } }

// Command sets the package's command (default: "<name>-extension").
func Command(argv ...string) Option { return func(m *protocol.Manifest) { m.Command = argv } }

// Permissions adds permissions the extension uses.
func Permissions(p ...string) Option {
	return func(m *protocol.Manifest) { m.Permissions = append(m.Permissions, p...) }
}

// KVVersion sets the layout version of the extension's own KV namespaces.
func KVVersion(v int) Option { return func(m *protocol.Manifest) { m.KVVersion = v } }

// New returns an Extension named name, speaking protocol version 1, whose
// manifest its registrations fill in.
func New(name string, opts ...Option) *Extension {
	m := protocol.Manifest{Protocol: []int{protocol.Version}, Name: name, Command: []string{name + "-extension"}}
	for _, o := range opts {
		o(&m)
	}
	return &Extension{Manifest: m}
}

// Op is a typed toolbelt operation: Handler, Wait or Emit makes one, and
// Extension.Operation registers it under a name.
type Op struct {
	kind  string
	input json.RawMessage
	bind  func(name, output string) extension.Operation
}

// OperationOption adds to an operation's declaration.
type OperationOption func(*operationDecl)

type operationDecl struct {
	protocol.OperationDecl
	output string
}

// Guidance tells an agent when and how to use the operation, in Markdown.
func Guidance(text string) OperationOption {
	return func(d *operationDecl) { d.Guidance = text }
}

// Describe gives the operation's one-line summary (at most
// extension.MaxSummary bytes), for the operations reference and the agents
// granted it.
func Describe(summary string) OperationOption {
	return func(d *operationDecl) { d.Summary = summary }
}

// Wants says what a call does in a person's words, for whoever is asked to
// approve it: a verb phrase after "wants to", with {field} for a top-level
// input value ("deploy {service} to {env}"; extension.Operation.Wants).
func Wants(phrase string) OperationOption {
	return func(d *operationDecl) { d.Wants = phrase }
}

// Serves declares that a Handler answers a capability the host routes by
// name, such as extension.CapabilityGitCredential.
func Serves(capability string) OperationOption {
	return func(d *operationDecl) { d.Serves = capability }
}

// ReadOnly declares that what an operation declared with Serves answers lets a
// run read and change nothing, such as a git sign-in that can't push
// (extension.Operation.ReadOnly).
func ReadOnly() OperationOption { return func(d *operationDecl) { d.ReadOnly = true } }

// SecretOutput declares that the named top-level fields of a Handler's or a Wait's
// output hold secrets, such as a credential's key and token. The host then
// never keeps the result for replay, and scrubs the values it served from
// the calling execution's transcript, activity, outcome and live output
// (extension.Operation.SecretOutput).
func SecretOutput(fields ...string) OperationOption {
	return func(d *operationDecl) { d.SecretOutput = append([]string(nil), fields...) }
}

// Answers declares the Event types the operation answers: a call of it sends
// what the agent says to whoever wrote one, as a chat's reply does. An executor
// can then tell its agent before a turn ends that nobody has been answered
// (extension.Operation.Answers).
func Answers(types ...string) OperationOption {
	return func(d *operationDecl) { d.Answers = append([]string(nil), types...) }
}

// Commit marks an Emit whose plan writes records through EmitPlan.Commit.
func Commit() OperationOption { return func(d *operationDecl) { d.Commit = true } }

// OutputSchema names the payload schema a Handler's typed output is sent
// as (default "<operation>.v1"). An output of type domain.Payload keeps its
// own.
func OutputSchema(schema string) OperationOption {
	return func(d *operationDecl) { d.output = schema }
}

var payloadType = reflect.TypeFor[domain.Payload]()

// Handler makes a request/response operation. The input's data is decoded
// into In strictly: a missing required field (see SchemaOf), a field In
// does not have, or a value of the wrong type refuses the call with
// bad_request before fn runs. Out is encoded as the
// output's data. An In or Out of type domain.Payload passes the payload
// as it is.
func Handler[In, Out any](fn func(context.Context, extension.Authority, In) (Out, error)) Op {
	schema, required, fields := inputSchema[In]()
	return Op{kind: protocol.OperationHandler, input: schema, bind: func(name, output string) extension.Operation {
		return extension.Operation{Name: name, Handler: func(ctx context.Context, a extension.Authority, p domain.Payload) (domain.Payload, error) {
			in, err := decodeInput[In](name, required, fields, p)
			if err != nil {
				return domain.Payload{}, err
			}
			out, err := fn(ctx, a, in)
			if err != nil {
				return domain.Payload{}, err
			}
			return encodeOutput(out, output)
		}}
	}}
}

// Wait makes an operation that suspends the Work (see extension.Operation).
// In is decoded as for Handler.
func Wait[In any](fn func(context.Context, extension.Authority, In) (extension.WaitPlan, error)) Op {
	schema, required, fields := inputSchema[In]()
	return Op{kind: protocol.OperationWait, input: schema, bind: func(name, _ string) extension.Operation {
		return extension.Operation{Name: name, Wait: func(ctx context.Context, a extension.Authority, p domain.Payload) (extension.WaitPlan, error) {
			in, err := decodeInput[In](name, required, fields, p)
			if err != nil {
				return extension.WaitPlan{}, err
			}
			return fn(ctx, a, in)
		}}
	}}
}

// Emit makes an operation that emits one Event of a declared family; with
// the Commit option its plan may write records (see extension.Operation).
// In is decoded as for Handler.
func Emit[In any](fn func(context.Context, extension.Authority, In) (extension.EmitPlan, error)) Op {
	schema, required, fields := inputSchema[In]()
	return Op{kind: protocol.OperationEmit, input: schema, bind: func(name, _ string) extension.Operation {
		return extension.Operation{Name: name, Emit: func(ctx context.Context, a extension.Authority, p domain.Payload) (extension.EmitPlan, error) {
			in, err := decodeInput[In](name, required, fields, p)
			if err != nil {
				return extension.EmitPlan{}, err
			}
			return fn(ctx, a, in)
		}}
	}}
}

// inputSchema is In's JSON Schema, its required top-level fields and
// every top-level field's name.
func inputSchema[In any]() (json.RawMessage, []string, map[string]bool) {
	t := reflect.TypeFor[In]()
	if t == payloadType {
		return nil, nil, nil
	}
	if t.Kind() != reflect.Struct && !(t.Kind() == reflect.Pointer && t.Elem().Kind() == reflect.Struct) {
		panic(fmt.Sprintf("sdk: an operation's input must be a struct or domain.Payload, not %s", t))
	}
	schema := SchemaOf(t)
	raw, err := json.Marshal(schema)
	if err != nil {
		panic(err)
	}
	required, _ := schema["required"].([]string)
	fields := map[string]bool{}
	if props, ok := schema["properties"].(map[string]any); ok {
		for name := range props {
			fields[name] = true
		}
	}
	return raw, required, fields
}

func decodeInput[In any](name string, required []string, fields map[string]bool, p domain.Payload) (In, error) {
	var in In
	if v, ok := any(&in).(*domain.Payload); ok {
		*v = p
		return in, nil
	}
	data := bytes.TrimSpace(p.Data)
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		data = []byte("{}")
	}
	var present map[string]json.RawMessage
	if json.Unmarshal(data, &present) != nil {
		return in, &extension.OperationError{Code: "bad_request", Message: name + ": the input must be a JSON object"}
	}
	// encoding/json matches a struct's fields case-insensitively, the
	// last of several matching keys winning, so {"role":"read","Role":
	// "write"} would reach the handler as "write" while a gate that reads
	// the input as JSON sees "read". Every top-level key must be exactly
	// one of In's field names, once, so the handler reads only what the
	// input plainly says.
	keys, err := topLevelKeys(data)
	if err != nil {
		return in, &extension.OperationError{Code: "bad_request", Message: name + ": the input must be a JSON object"}
	}
	seen := map[string]bool{}
	for _, k := range keys {
		if seen[k] {
			return in, &extension.OperationError{Code: "bad_request", Message: fmt.Sprintf("%s: field %q is given twice", name, k)}
		}
		seen[k] = true
		if !fields[k] {
			return in, &extension.OperationError{Code: "bad_request", Message: fmt.Sprintf("%s: unknown field %q", name, k)}
		}
	}
	for _, f := range required {
		if _, ok := present[f]; !ok {
			return in, &extension.OperationError{Code: "bad_request", Message: fmt.Sprintf("%s: missing field %q", name, f)}
		}
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return in, &extension.OperationError{Code: "bad_request", Message: name + ": " + inputError(err)}
	}
	if dec.More() {
		return in, &extension.OperationError{Code: "bad_request", Message: name + ": trailing data after the input"}
	}
	return in, nil
}

// topLevelKeys are a JSON object's keys, in order, repeats included.
func topLevelKeys(data []byte) ([]string, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, errors.New("not an object")
	}
	var keys []string
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		k, ok := t.(string)
		if !ok {
			return nil, errors.New("not an object")
		}
		keys = append(keys, k)
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return nil, err
		}
	}
	return keys, nil
}

// inputError says what is wrong with an input without Go type names.
func inputError(err error) string {
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) && typeErr.Field != "" {
		return fmt.Sprintf("field %q has the wrong type (got a JSON %s)", typeErr.Field, typeErr.Value)
	}
	if s, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
		return "unknown field " + s
	}
	return "the input is not valid JSON for this operation"
}

func encodeOutput[Out any](out Out, schema string) (domain.Payload, error) {
	if p, ok := any(out).(domain.Payload); ok {
		return p, nil
	}
	data, err := json.Marshal(out)
	if err != nil {
		return domain.Payload{}, err
	}
	return domain.Payload{Schema: schema, Data: data}, nil
}

// Operation registers a toolbelt operation and declares it, with its kind
// and the JSON Schema of its input.
func (e *Extension) Operation(name string, op Op, opts ...OperationOption) *Extension {
	if op.bind == nil {
		panic("sdk: operation " + name + " needs sdk.Handler, sdk.Wait or sdk.Emit")
	}
	d := operationDecl{OperationDecl: protocol.OperationDecl{Name: name, Kind: op.kind, Input: op.input}, output: name + ".v1"}
	for _, o := range opts {
		o(&d)
	}
	if d.Commit && op.kind != protocol.OperationEmit {
		panic("sdk: operation " + name + ": only sdk.Emit operations commit records")
	}
	x := op.bind(name, d.output)
	if d.Serves != "" && op.kind != protocol.OperationHandler {
		panic("sdk: operation " + name + ": only sdk.Handler operations serve a capability")
	}
	if d.ReadOnly && d.Serves == "" {
		panic("sdk: operation " + name + ": only an operation that serves a capability is read-only")
	}
	x.Summary = d.Summary
	x.Input = d.Input
	x.Guidance = d.Guidance
	x.Wants = d.Wants
	if len(d.SecretOutput) > 0 && op.kind != protocol.OperationHandler && op.kind != protocol.OperationWait {
		panic("sdk: operation " + name + ": only sdk.Handler and sdk.Wait operations have a secret output")
	}
	x.Serves = d.Serves
	x.ReadOnly = d.ReadOnly
	x.SecretOutput = d.SecretOutput
	x.Answers = d.Answers
	e.Operations = append(e.Operations, x)
	e.Manifest.Provides.Operations = append(e.Manifest.Provides.Operations, d.OperationDecl)
	return e
}

// Toolset declares a toolset (extension.Toolset): a named set of the
// extension's operations and builtins for a role its agents play, which
// config grants as "@<name>". Give each operation the toolset version it
// joined in, and only ever add to it, so an install granting the toolset
// gets what a later version adds.
func (e *Extension) Toolset(t extension.Toolset) *Extension {
	e.Manifest.Provides.Toolsets = append(e.Manifest.Provides.Toolsets, protocol.ToolsetDecl{Name: t.Name, Summary: t.Summary, Operations: t.Operations})
	return e
}

// Access declares that the extension holds a binding's runs to the binding's
// access config for it (manifest access): its operations find that in
// extension.Authority.Access and its run layer in
// extension.RunEnvironmentRequest.Access. Validate checks one with kind access.
func (e *Extension) Access(fields ...protocol.FieldDecl) *Extension {
	e.Manifest.Provides.Access = &protocol.AccessDecl{Fields: fields}
	return e
}

// RouteOption adds to a route handler's declaration.
type RouteOption func(*protocol.RouteDecl)

// RouteConfig marks a handler whose routes carry config, checked by
// Validate with kind route.
func RouteConfig() RouteOption { return func(d *protocol.RouteDecl) { d.Config = true } }

// RouteBinding marks a handler that checks the binding each of its routes
// binds, through Validate with kind binding.
func RouteBinding() RouteOption { return func(d *protocol.RouteDecl) { d.Binding = true } }

// Route registers a route handler and declares it; a handler that is an
// extension.RouteSampler is declared as offering samples.
func (e *Extension) Route(handler string, h extension.RouteHandler, opts ...RouteOption) *Extension {
	d := protocol.RouteDecl{Handler: handler}
	if _, ok := h.(extension.RouteSampler); ok {
		d.Samples = true
	}
	for _, o := range opts {
		o(&d)
	}
	if e.Routes == nil {
		e.Routes = map[string]extension.RouteHandler{}
	}
	e.Routes[handler] = h
	e.Manifest.Provides.Routes = append(e.Manifest.Provides.Routes, d)
	return e
}

// WorkKindOption adds to a Work kind's declaration.
type WorkKindOption func(*Extension, *protocol.WorkKindDecl)

// Standing marks a kind whose Work stays open across triggers.
func Standing() WorkKindOption {
	return func(_ *Extension, d *protocol.WorkKindDecl) { d.Standing = true }
}

// Timed marks a kind that runs on a clock (a scheduled job): a dry run
// starts none of its Work.
func Timed() WorkKindOption {
	return func(_ *Extension, d *protocol.WorkKindDecl) { d.Timed = true }
}

// Trigger selects, from a Work's pending inputs, the index of the one that
// triggers its next execution.
func Trigger(fn func([]domain.Event) int) WorkKindOption {
	return func(e *Extension, d *protocol.WorkKindDecl) {
		d.Trigger = true
		if e.Triggers == nil {
			e.Triggers = map[string]func([]domain.Event) int{}
		}
		e.Triggers[d.Kind] = fn
	}
}

// WorkKind declares a kind of Work the extension's routes create.
func (e *Extension) WorkKind(kind string, opts ...WorkKindOption) *Extension {
	d := protocol.WorkKindDecl{Kind: kind}
	for _, o := range opts {
		o(e, &d)
	}
	e.Manifest.Provides.WorkKinds = append(e.Manifest.Provides.WorkKinds, d)
	return e
}

// Task registers a task the host runs every interval (whole seconds, at
// least one) and declares it.
func (e *Extension) Task(name string, every time.Duration, fn func(context.Context, *Host) error) *Extension {
	if e.Tasks == nil {
		e.Tasks = map[string]func(context.Context, *Host) error{}
	}
	e.Tasks[name] = fn
	e.Manifest.Provides.Tasks = append(e.Manifest.Provides.Tasks, protocol.TaskDecl{Name: name, IntervalSeconds: int(every / time.Second)})
	return e
}

// PlannedTask registers a task that says when it next has something to do.
// every is its interval whenever its result says neither a time nor a wake,
// and after it fails.
func (e *Extension) PlannedTask(name string, every time.Duration, fn func(context.Context, *Host) (protocol.TaskRunResult, error)) *Extension {
	if e.TaskPlans == nil {
		e.TaskPlans = map[string]func(context.Context, *Host) (protocol.TaskRunResult, error){}
	}
	e.TaskPlans[name] = fn
	e.Manifest.Provides.Tasks = append(e.Manifest.Provides.Tasks, protocol.TaskDecl{Name: name, IntervalSeconds: int(every / time.Second)})
	return e
}

// CheckOption adds to a check's declaration.
type CheckOption func(*protocol.CheckDecl)

// Deep marks a check that also runs a slower, deeper probe on doctor --deep.
func Deep() CheckOption { return func(d *protocol.CheckDecl) { d.Deep = true } }

// ReadsConfig marks a check that reads nothing but the configuration it is
// given, so `config check` runs it too (protocol.CheckDecl.Config).
func ReadsConfig() CheckOption { return func(d *protocol.CheckDecl) { d.Config = true } }

// Check registers a doctor check and declares it. fn returns a detail line,
// and an error when the check fails.
func (e *Extension) Check(name string, fn func(ctx context.Context, h *Host, deep bool) (string, error), opts ...CheckOption) *Extension {
	d := protocol.CheckDecl{Name: name}
	for _, o := range opts {
		o(&d)
	}
	if e.Checks == nil {
		e.Checks = map[string]func(context.Context, *Host, bool) (string, error){}
	}
	e.Checks[name] = fn
	e.Manifest.Provides.Checks = append(e.Manifest.Provides.Checks, d)
	return e
}

// Probe registers a setup probe and declares it (extension.SetupProbe).
func (e *Extension) Probe(p extension.SetupProbe) *Extension {
	d := protocol.ProbeInfo{Name: p.Name, Summary: p.Summary, Secrets: p.Secrets}
	for _, a := range p.Args {
		d.Args = append(d.Args, protocol.ProbeArg{Name: a.Name, Summary: a.Summary, Required: a.Required, Connection: a.Connection})
	}
	e.Probes = append(e.Probes, p)
	e.Manifest.Provides.Probes = append(e.Manifest.Provides.Probes, d)
	return e
}

// SignIn declares a kind of sign-in (extension.SignInKind). Set the
// Extension's StartSignIn and the rest to serve it.
func (e *Extension) SignIn(k extension.SignInKind) *Extension {
	e.Manifest.Provides.SignIns = append(e.Manifest.Provides.SignIns, protocol.FromSignInKind(k))
	return e
}

// IngressType declares an extension type whose entries take ingress, with the
// families its sources observe, and registers the lookup of a source the
// last Configure registered by name. Several calls each add a type; a
// source is looked up in each in turn.
func (e *Extension) IngressType(extType string, lookup func(name string) (extension.Ingress, bool), families ...protocol.Family) *Extension {
	prev := e.Ingress
	e.Ingress = func(name string) (extension.Ingress, bool) {
		if prev != nil {
			if in, ok := prev(name); ok {
				return in, true
			}
		}
		return lookup(name)
	}
	e.Manifest.Provides.Extensions = append(e.Manifest.Provides.Extensions, protocol.ExtensionDecl{Type: extType, Ingress: true})
	e.Manifest.Provides.Families = append(e.Manifest.Provides.Families, families...)
	return e
}

// EntryConnection marks an extension type declared before this call as one whose
// every entry needs a connection of connType
// (protocol.ExtensionDecl.Connection). The host refuses an entry without one.
func (e *Extension) EntryConnection(extType, connType string) *Extension {
	for i := range e.Manifest.Provides.Extensions {
		if d := &e.Manifest.Provides.Extensions[i]; d.Type == extType {
			d.Connection = connType
		}
	}
	return e
}

// EntrySourcesFunc are the sources Configure would declare for an entry. The
// entry may belong to a config nobody has applied, so it must start, store,
// reach and change nothing: read the entry alone, ideally with the function
// Configure itself uses. An error says the entry declares none that can be
// told.
type EntrySourcesFunc func(e protocol.ConfigEntry) ([]protocol.Source, error)

// EntrySources marks an ingress type IngressType has declared as one that
// says which sources an entry declares before it is configured
// (protocol.ExtensionDecl.Sources), and registers how. The host uses it to
// tell an operator what a config would change before they apply it.
func (e *Extension) EntrySources(extType string, fn EntrySourcesFunc) *Extension {
	if e.Sources == nil {
		e.Sources = map[string]EntrySourcesFunc{}
	}
	e.Sources[extType] = fn
	for i, x := range e.Manifest.Provides.Extensions {
		if x.Type == extType {
			e.Manifest.Provides.Extensions[i].Sources = true
		}
	}
	return e
}

// EntryCall is a call of an entry operation as the SDK hands it to the
// entry type's serve function: the entry's type, name and config in the
// caller's scope, the operation's declaration as that config gives it, the
// caller's authority and the input. The SDK has checked that the config
// declares the operation; serve checks that what the entry fronts still
// offers it as declared, and refuses the call if it has drifted.
type EntryCall struct {
	Type, Entry string
	Config      json.RawMessage
	Operation   extension.EntryOperationDecl
	Authority   extension.Authority
	Input       domain.Payload
}

// EntryType is an extension entry type whose config declares toolbelt
// operations (EntryOperations).
type EntryType struct {
	// Declared reads the operations an entry's config declares, from the
	// config alone: it must not start or reach anything, since config
	// check asks it offline. An error refuses the config, as Validate's
	// does.
	Declared func(config json.RawMessage) ([]extension.EntryOperationDecl, error)
	// Serve serves a call of one of them.
	Serve func(ctx context.Context, h *Host, c EntryCall) (domain.Payload, error)
	// Wait plans the translated wait of one of kind
	// extension.EntryKindWait: the caller parks on the plan, as on a fixed
	// wait operation's (Wait). A type whose configs declare such
	// operations must set it.
	Wait func(ctx context.Context, h *Host, c EntryCall) (extension.WaitPlan, error)
	// Sandbox declares that an entry of the type names a sandbox for the
	// processes the extension runs for it (protocol.EntrySandboxRequired
	// or protocol.EntrySandboxOptional), which Host.EntrySandbox plans
	// them in. Config check refuses a sandbox on a type without one.
	Sandbox string
}

// EntryOperations declares an extension entry type whose config declares
// toolbelt operations (protocol.ExtensionDecl.Operations), and registers
// how they are read from an entry's config and served. The host registers
// each as <extension>.<entry>.<name> in the scopes the entry is in effect
// in; an operation the config doesn't declare is never registered, granted
// or served. A type IngressType has declared is marked rather than added
// again.
func (e *Extension) EntryOperations(extType string, t EntryType) *Extension {
	if e.EntryTypes == nil {
		e.EntryTypes = map[string]EntryType{}
	}
	e.EntryTypes[extType] = t
	for i, x := range e.Manifest.Provides.Extensions {
		if x.Type == extType {
			e.Manifest.Provides.Extensions[i].Operations = true
			e.Manifest.Provides.Extensions[i].Sandbox = t.Sandbox
			return e
		}
	}
	e.Manifest.Provides.Extensions = append(e.Manifest.Provides.Extensions, protocol.ExtensionDecl{Type: extType, Operations: true, Sandbox: t.Sandbox})
	return e
}

// Recurrence registers a calendar recurrence kind and declares it.
func (e *Extension) Recurrence(kind string, fn RecurrenceFunc) *Extension {
	if e.Recurrences == nil {
		e.Recurrences = map[string]RecurrenceFunc{}
	}
	e.Recurrences[kind] = fn
	e.Manifest.Provides.Recurrences = append(e.Manifest.Provides.Recurrences, kind)
	return e
}

// Target registers the resolver of a wait target kind ("job" for a
// `job:<name>` wait another extension's wait operation names) and declares
// it. The Event types it answers must be the extension's own families.
func (e *Extension) Target(kind string, fn func(ctx context.Context, h *Host, scope domain.ID, name string) (domain.CorrelationKey, []string, bool)) *Extension {
	if e.TargetResolvers == nil {
		e.TargetResolvers = map[string]func(ctx context.Context, h *Host, scope domain.ID, name string) (domain.CorrelationKey, []string, bool){}
	}
	e.TargetResolvers[kind] = fn
	e.Manifest.Provides.Targets = append(e.Manifest.Provides.Targets, kind)
	return e
}

// OnSegmentEnd registers what the extension does when an execution's
// container segment ends (revoking what it issued for it) and declares it.
func (e *Extension) OnSegmentEnd(fn func(ctx context.Context, h *Host, execution domain.ID)) *Extension {
	e.SegmentEnded = fn
	e.Manifest.Provides.SegmentEnd = true
	return e
}

// OnWorkErased registers how the extension takes the words out of what it
// keeps of ended Work an operator had erased, and declares it. An extension
// that keeps none registers NothingToErase.
func (e *Extension) OnWorkErased(fn func(ctx context.Context, h *Host, erased extension.WorkErasure) (eventsOn []domain.CorrelationKey, err error)) *Extension {
	e.WorkErased = fn
	e.Manifest.Provides.WorkErased = true
	return e
}

// NothingToErase is the OnWorkErased of an extension that keeps no words of
// any Work's.
func NothingToErase(context.Context, *Host, extension.WorkErasure) ([]domain.CorrelationKey, error) {
	return nil, nil
}

// Family declares event families the extension emits or derives (an
// ingress type's families come with Ingress).
func (e *Extension) Family(families ...protocol.Family) *Extension {
	e.Manifest.Provides.Families = append(e.Manifest.Provides.Families, families...)
	return e
}

// OperationGate registers the extension's gate on other extensions'
// operations and declares it (see extension.Gate). The host asks it only
// when the manifest also declares the operation.gate permission
// (sdk.Permissions(protocol.PermissionOperationGate)), which the operator
// sees at install.
func (e *Extension) OperationGate(fn extension.Gate) *Extension {
	e.Gate = fn
	e.Manifest.Provides.OperationGate = true
	return e
}

// StartGate registers the extension's start gate, asked before the first
// attempt of any Work in its scopes starts, and declares it (see
// extension.StartGate). The host asks it only when the manifest also
// declares the work.start_gate permission
// (sdk.Permissions(protocol.PermissionStartGate)), which the operator sees
// at install; Host.SettleHold settles the holds it places.
func (e *Extension) StartGate(fn extension.StartGate) *Extension {
	e.Start = fn
	e.Manifest.Provides.StartGate = true
	return e
}

// DependencyFilter registers the dependency filter of the extension's wait
// operations and declares it.
func (e *Extension) DependencyFilter(fn func(filter domain.Payload, event domain.Event) bool) *Extension {
	e.Filter = fn
	e.Manifest.Provides.DependencyFilter = true
	return e
}
