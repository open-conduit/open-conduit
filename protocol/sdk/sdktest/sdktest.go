// Package sdktest is an in-memory host for unit-testing an extension's
// handlers. New serves an sdk.Extension over a real jsonrpc pipe, as the
// daemon would, and answers the scoped extension-to-host methods from
// memory: KV with versions and conflicts, event.accept and ingress.deliver,
// the state.* reads of seeded scopes, Works and Events, secrets from
// options, artifacts (with artifact.read of the files a call names, see
// File) and telemetry.capture. A test then calls into the
// extension (Operation, or the typed Call, and Configure, Route, RunTask,
// Check, Tunnel and Host.Call for any other method) and inspects what it wrote
// (KV, Events, Commits, Artifacts, Captured).
//
// It is not the host: causal depth and rate limits, timers, Work control,
// probes and config.* are not served (they answer CodeUnsupported), and a
// method the manifest does not enable is refused with CodeUndeclared, as the
// host refuses it. To see a package in the real daemon, use extensiontest.
package sdktest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/jsonrpc"
	"github.com/open-conduit/open-conduit/protocol/sdk"
	"github.com/open-conduit/open-conduit/storage"
)

// Clock is the host's clock. Pass conformance.NewClock() and advance it in
// the test; tests never wait on real time.
type Clock interface{ Now() time.Time }

type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

// Start is the default clock's fixed time (conformance.NewClock's start).
var Start = time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)

// Option configures New.
type Option func(*Host)

// WithClock sets the host's clock (default: fixed at Start).
func WithClock(c Clock) Option { return func(h *Host) { h.clock = c } }

// WithScopes configures scopes for the extension: only these (and the
// scopes of Configure's entries) are visible to state reads, secrets and
// event.accept.
func WithScopes(scopes ...domain.Scope) Option {
	return func(h *Host) {
		for _, s := range scopes {
			h.addScope(s)
		}
	}
}

// WithWorks seeds Work. Its scope is configured.
func WithWorks(works ...domain.Work) Option {
	return func(h *Host) {
		for _, w := range works {
			h.addScope(domain.Scope{ID: w.ScopeID, Name: string(w.ScopeID)})
			h.works = append(h.works, w)
		}
	}
}

// WithWaits seeds Waits, read with state.waits (a Work's Waits, for a Work
// seeded with WithWorks in a configured scope).
func WithWaits(ws ...domain.Wait) Option {
	return func(h *Host) { h.waits = append(h.waits, ws...) }
}

// WithPending seeds the input routed to Work that no attempt has read yet,
// read with state.pending (for a Work seeded with WithWorks in a configured
// scope), by Work.
func WithPending(work domain.ID, in ...protocol.PendingInput) Option {
	return func(h *Host) {
		if h.pending == nil {
			h.pending = map[domain.ID][]protocol.PendingInput{}
		}
		h.pending[work] = append(h.pending[work], in...)
	}
}

// WithRetry seeds what the runtime will do about work's latest failure,
// read with state.retry (for a Work seeded with WithWorks in a configured
// scope).
func WithRetry(work domain.ID, r protocol.RetryStatus) Option {
	return func(h *Host) {
		if h.retries == nil {
			h.retries = map[domain.ID]protocol.RetryStatus{}
		}
		h.retries[work] = r
	}
}

// WithHold seeds what keeps work from starting, read with state.hold (for a
// Work seeded with WithWorks in a configured scope).
func WithHold(work domain.ID, held protocol.HoldStatus) Option {
	return func(h *Host) {
		if h.holds == nil {
			h.holds = map[domain.ID]protocol.HoldStatus{}
		}
		h.holds[work] = held
	}
}

// WithStartDelay seeds why ready work hasn't started, read with
// state.start_delay (for a Work seeded with WithWorks in a configured scope).
func WithStartDelay(work domain.ID, d protocol.StartDelay) Option {
	return func(h *Host) {
		if h.delays == nil {
			h.delays = map[domain.ID]protocol.StartDelay{}
		}
		h.delays[work] = d
	}
}

// WithExecutions seeds Executions, read with state.executions and the
// coordination state executor.known answers from. A kv.commit's lease is
// checked against them: it is held while its Execution is running under it.
func WithExecutions(xs ...domain.Execution) Option {
	return func(h *Host) { h.executions = append(h.executions, xs...) }
}

// WithEvents seeds accepted Events in scope, in order, as ingress would
// accept them: each is a causal root. An Event without an ID gets one from
// its source and delivery ID; an unset ReceivedAt is the clock's now.
func WithEvents(scope domain.ID, events ...domain.Event) Option {
	return func(h *Host) {
		h.addScope(domain.Scope{ID: scope, Name: string(scope)})
		h.seeds = append(h.seeds, func() {
			for _, e := range events {
				h.acceptLocked(scope, e, "")
			}
		})
	}
}

// WithSecrets sets the secret values an entry of the extension in scope
// resolves (secret.resolve without a connection).
func WithSecrets(scope domain.ID, values map[string]string) Option {
	return func(h *Host) {
		h.addScope(domain.Scope{ID: scope, Name: string(scope)})
		h.secrets[secretKey{scope: scope}] = values
	}
}

// WithTakenSecrets names stored secrets that are somebody else's, which the
// host refuses to let the extension keep one under (Host.KeepSecret).
func WithTakenSecrets(names ...string) Option {
	return func(h *Host) { h.taken = append(h.taken, names...) }
}

// WithBindingSecrets sets the secret values a binding of the extension's
// executor in scope selects (Host.BindingSecrets).
func WithBindingSecrets(scope domain.ID, binding string, values map[string]string) Option {
	return func(h *Host) {
		h.addScope(domain.Scope{ID: scope, Name: string(scope)})
		h.secrets[secretKey{scope: scope, binding: binding}] = values
	}
}

// WithUnresolvedBindingSecrets makes a binding in scope one a route of the
// extension's binds, with these secrets of its runs unresolved
// (Host.UnresolvedBindingSecrets); nil for none. A binding no option names
// is refused, as the host refuses one none of the extension's routes binds.
func WithUnresolvedBindingSecrets(scope domain.ID, binding string, unresolved ...extension.UnresolvedSecret) Option {
	return func(h *Host) {
		h.addScope(domain.Scope{ID: scope, Name: string(scope)})
		h.unresolved[secretKey{scope: scope, binding: binding}] = unresolved
	}
}

// WithConnectionSecrets sets the secret values of a connection in scope
// (Host.ConnectionSecrets, or an operation acting as its binding's
// connection).
func WithConnectionSecrets(scope domain.ID, connection string, values map[string]string) Option {
	return func(h *Host) {
		h.addScope(domain.Scope{ID: scope, Name: string(scope)})
		h.secrets[secretKey{scope: scope, connection: connection}] = values
	}
}

// WithKV seeds a KV value.
func WithKV(namespace, key string, value []byte) Option {
	return func(h *Host) { h.kvPut(namespace, key, value) }
}

// WithCommitFailure makes every kv.commit fail, as a host whose store is
// unavailable would, so a test can see what the extension does when a
// write it relies on doesn't land.
func WithCommitFailure() Option { return func(h *Host) { h.failCommits = true } }

// WithUnqueriedWorks makes state.works ignore its query and answer every
// readable Work in one response, as a host that predates the query did, so
// a test bounding what an extension reads has a negative control.
func WithUnqueriedWorks() Option { return func(h *Host) { h.unqueried = true } }

// WithUnpagedExecutions makes state.executions answer every attempt of the
// Work in one response whatever it is asked for, as a host that predates its
// pages does, so a test bounding what an extension reads has a negative
// control.
func WithUnpagedExecutions() Option { return func(h *Host) { h.unpaged = true } }

// seededAttempts is the storage read a page of the seeded attempts is made
// from.
type seededAttempts struct{ xs []domain.Execution }

func (s seededAttempts) ListExecutions(work domain.ID) (out []domain.Execution, _ error) {
	for _, x := range s.xs {
		if x.WorkID == work {
			out = append(out, x)
		}
	}
	return out, nil
}
func (seededAttempts) Work(domain.ID) (domain.Work, error) {
	return domain.Work{}, storage.ErrNotFound
}

// WithKVVersion sets the KV layout the host has recorded for the
// extension, so Configure asks it to migrate from that version (default:
// the manifest's kv_version, so no migration runs).
func WithKVVersion(v int) Option { return func(h *Host) { h.kvVersion = v } }

// WithStateDir sets the private state directory given at initialize
// (default: t.TempDir()).
func WithStateDir(dir string) Option { return func(h *Host) { h.stateDir = dir } }

// WithExecutorDirs sets the executor state directories given at initialize.
func WithExecutorDirs(dirs map[string]string) Option {
	return func(h *Host) { h.executorDirs = dirs }
}

// WithAuthority sets the authority Operation calls carry. Unset fields
// default as Authority describes.
func WithAuthority(a extension.Authority) Option { return func(h *Host) { h.authority = a } }

// Host is the in-memory host serving one extension.
type Host struct {
	taskWakes    []string
	timers       []protocol.Timer
	t            testing.TB
	ext          *sdk.Extension
	conn         *jsonrpc.Conn
	server       *sdk.Server
	clock        Clock
	stateDir     string
	executorDirs map[string]string
	enabled      map[string]bool

	mu         sync.Mutex
	scopes     []domain.Scope
	works      []domain.Work
	executions []domain.Execution
	waits      []domain.Wait
	pending    map[domain.ID][]protocol.PendingInput
	retries    map[domain.ID]protocol.RetryStatus
	holds      map[domain.ID]protocol.HoldStatus
	delays     map[domain.ID]protocol.StartDelay
	events     []domain.AcceptedEvent
	// eventByID and eventByDelivery are where each Event is in events, so
	// that accepting one doesn't read every one before it.
	eventByID       map[domain.ID]int
	eventByDelivery map[delivery]int
	causal          map[domain.ID]causal
	kv              map[string]map[string][]byte
	kvVersion       int
	// failCommits makes every kv.commit fail (WithCommitFailure).
	failCommits bool
	commits     []protocol.KVCommitParams
	opened      []extension.Opened
	secrets     map[secretKey]map[string]string
	resolves    []protocol.SecretResolveParams
	unresolved  map[secretKey][]extension.UnresolvedSecret
	// kept are the secrets the extension keeps for itself, and taken the
	// names that are somebody else's.
	kept      map[string]string
	taken     []string
	sources   map[string]protocol.SourceDecl
	webhooks  []string
	writers   map[string]*writer
	artifacts []Artifact
	// files are the files the caller holds (File), and reading those the
	// calls in progress name, which artifact.read serves.
	files        map[string]Artifact
	reading      map[string]int
	captured     []protocol.TelemetryEvent
	authority    extension.Authority
	calls        int
	eventsRead   int
	worksRead    int
	attemptsRead int
	unqueried    bool
	unpaged      bool
	tunnels      map[string]chan<- string
	seeds        []func() // run once every option is applied (the clock is set)
}

type secretKey struct {
	scope      domain.ID
	connection string
	binding    string
}

// delivery is what a source delivers once.
type delivery struct{ source, id string }

type causal struct {
	scope domain.ID
	root  domain.ID
	depth int
}

type writer struct {
	mediaType string
	data      []byte
}

// Artifact is one committed artifact, and a file's name when the caller
// holds it as a file.
type Artifact struct {
	Ref  domain.ArtifactRef
	Data []byte
	Name string
}

// New serves ext on an in-memory host and initializes it. The connection
// closes when the test ends. It fails the test on an invalid manifest or a
// refused initialize.
func New(t testing.TB, ext *sdk.Extension, opts ...Option) *Host {
	t.Helper()
	if err := ext.Manifest.Validate(); err != nil {
		t.Fatalf("sdktest: manifest: %v", err)
	}
	h := &Host{t: t, ext: ext, clock: fixedClock{Start}, kvVersion: ext.Manifest.KVVersion,
		eventByID: map[domain.ID]int{}, eventByDelivery: map[delivery]int{}, causal: map[domain.ID]causal{}, kv: map[string]map[string][]byte{}, secrets: map[secretKey]map[string]string{}, unresolved: map[secretKey][]extension.UnresolvedSecret{}, kept: map[string]string{},
		sources: map[string]protocol.SourceDecl{}, writers: map[string]*writer{}, files: map[string]Artifact{}, reading: map[string]int{}, enabled: map[string]bool{}, tunnels: map[string]chan<- string{}}
	for _, m := range ext.Manifest.Enabled() {
		h.enabled[m] = true
	}
	for _, o := range opts {
		o(h)
	}
	for _, seed := range h.seeds {
		seed()
	}
	if h.stateDir == "" {
		h.stateDir = t.TempDir()
	}
	sr, hw := io.Pipe()
	hr, sw := io.Pipe()
	h.server = sdk.NewServer(ext, sr, sw)
	h.conn = jsonrpc.NewConn(hr, hw, h.handle, jsonrpc.Options{})
	t.Cleanup(func() {
		_ = h.conn.Close()
		_ = hw.Close()
		_ = sw.Close()
		<-h.server.Done()
	})
	if err := h.conn.Call(context.Background(), "initialize", protocol.InitializeParams{ProtocolVersions: ext.Manifest.Protocol, StateDir: h.stateDir, ExecutorDirs: h.executorDirs}, nil); err != nil {
		t.Fatalf("sdktest: initialize: %v", err)
	}
	return h
}

// Server is the served extension (its StateDir and Host).
func (h *Host) Server() *sdk.Server { return h.server }

// Manifest is the served extension's manifest.
func (h *Host) Manifest() protocol.Manifest { return h.ext.Manifest }

// StateDir is the private state directory given at initialize.
func (h *Host) StateDir() string { return h.stateDir }

// Now is the host clock's time.
func (h *Host) Now() time.Time { return h.clock.Now() }

// Calls into the extension.

// Call makes any host-to-extension call, for a surface without a helper.
func (h *Host) Call(ctx context.Context, method string, params, out any) error {
	return h.conn.Call(ctx, method, params, out)
}

// Tunnel holds a tunnel.run of type typ open, as the host does for the
// daemon's life, until ctx ends or the extension ends the run, and sends
// each URL the extension reports through tunnel.url to urls. It returns the
// run's result: nil once ctx ends, an error coded invalid for a config the
// provider refused (extension.ErrTunnelConfig).
func (h *Host) Tunnel(ctx context.Context, typ, addr string, config domain.Payload, urls chan<- string) error {
	h.mu.Lock()
	h.calls++
	id := "run-" + strconv.Itoa(h.calls)
	h.tunnels[id] = urls
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.tunnels, id)
		h.mu.Unlock()
	}()
	err := h.conn.Call(ctx, "tunnel.run", protocol.TunnelRunParams{Type: typ, Run: id, Addr: addr, Config: protocol.FromPayload(config)}, nil)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// Verify asks the extension's credential verifier of type typ about token,
// as the host does for a bearer credential it didn't issue, offered to the
// trusted issuer issuer with config.
func (h *Host) Verify(ctx context.Context, typ, issuer string, config domain.Payload, token string) (protocol.CredentialVerifyResult, error) {
	var out protocol.CredentialVerifyResult
	err := h.conn.Call(ctx, "credential.verify", protocol.CredentialVerifyParams{Type: typ, Issuer: issuer, Config: protocol.FromPayload(config), Token: token}, &out)
	return out, err
}

// KeptSecrets are the secrets the extension keeps for itself now
// (Host.KeepSecret). A secret of an entry that WithSecrets doesn't set
// resolves to the one kept under its name, as if the scope's secret_refs read
// it as stored:<name>.
func (h *Host) KeptSecrets() map[string]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return maps.Clone(h.kept)
}

// StartSignIn, CompleteSignIn, SignIns and ForgetSignIn run the extension's
// sign-ins as the host does for a client of its API (signin.*).
func (h *Host) StartSignIn(ctx context.Context, s extension.SignInStart) (extension.SignInPage, error) {
	var out protocol.SignInStartResult
	if err := h.conn.Call(ctx, "signin.start", protocol.SignInStartParams{Kind: s.Kind, Name: s.Name, Args: s.Args, Secrets: s.Secrets, Redirect: s.Redirect,
		Caller: protocol.Caller{Kind: s.Caller.Kind, ID: s.Caller.ID}}, &out); err != nil {
		return extension.SignInPage{}, err
	}
	p := extension.SignInPage{URL: out.URL, State: out.State, Expires: out.ExpiresAt}
	return p, p.Validate()
}

func (h *Host) CompleteSignIn(ctx context.Context, r extension.SignInReturn) (extension.SignIn, error) {
	var out protocol.SignIn
	if err := h.conn.Call(ctx, "signin.complete", protocol.SignInCompleteParams{Name: r.Name, Query: r.Query}, &out); err != nil {
		return extension.SignIn{}, err
	}
	s := out.Extension()
	return s, s.Validate()
}

func (h *Host) SignIns(ctx context.Context) ([]extension.SignIn, error) {
	var out protocol.SignInListResult
	if err := h.conn.Call(ctx, "signin.list", struct{}{}, &out); err != nil {
		return nil, err
	}
	var list []extension.SignIn
	for _, w := range out.SignIns {
		s := w.Extension()
		if err := s.Validate(); err != nil {
			return nil, err
		}
		list = append(list, s)
	}
	return list, nil
}

func (h *Host) ForgetSignIn(ctx context.Context, name string) error {
	return h.conn.Call(ctx, "signin.forget", protocol.SignInForgetParams{Name: name}, nil)
}

// ServeSecret asks the extension's secret provider of scheme for the value
// reference names, as the host does when a slot's consumer needs it.
func (h *Host) ServeSecret(ctx context.Context, scheme, reference string) (protocol.SecretServeResult, error) {
	var out protocol.SecretServeResult
	err := h.conn.Call(ctx, "secret.serve", protocol.SecretServeParams{Scheme: scheme, Reference: reference}, &out)
	return out, err
}

// StoreSecret asks the extension's secret provider of scheme to store value
// under name, as the host does when the daemon's secret store writes to
// the scheme (secret.store).
func (h *Host) StoreSecret(ctx context.Context, p protocol.SecretStoreParams) (protocol.SecretStoreResult, error) {
	var out protocol.SecretStoreResult
	err := h.conn.Call(ctx, "secret.store", p, &out)
	return out, err
}

// DeleteSecret asks the extension's secret provider of scheme to remove
// what reference names (secret.delete).
func (h *Host) DeleteSecret(ctx context.Context, p protocol.SecretDeleteParams) (protocol.SecretDeleteResult, error) {
	var out protocol.SecretDeleteResult
	err := h.conn.Call(ctx, "secret.delete", p, &out)
	return out, err
}

// SecretProvider is the extension's secret provider of scheme as the host
// reaches it over the wire: Serve, Store and Delete are secret.serve,
// secret.store and secret.delete, a code in the answer a
// SecretRefusal. Run conformance.RunSecretWriter against it.
func (h *Host) SecretProvider(scheme string) *WireSecrets {
	return &WireSecrets{h: h, scheme: scheme}
}

// WireSecrets is a secret provider reached over the wire (SecretProvider).
type WireSecrets struct {
	h      *Host
	scheme string
}

func (w *WireSecrets) Serve(ctx context.Context, r extension.SecretRequest) (string, error) {
	out, err := w.h.ServeSecret(ctx, r.Scheme, r.Reference)
	switch {
	case err != nil:
		return "", err
	case out.Code != "":
		return "", &extension.SecretRefusal{Code: out.Code}
	}
	return out.Value, nil
}

func (w *WireSecrets) Store(ctx context.Context, s extension.SecretWrite) (string, error) {
	out, err := w.h.StoreSecret(ctx, protocol.SecretStoreParams{Scheme: s.Scheme, Name: s.Name, Value: s.Value, Config: s.Config, Owner: s.Owner})
	switch {
	case err != nil:
		return "", err
	case out.Code != "":
		return "", &extension.SecretRefusal{Code: out.Code}
	}
	return out.Reference, nil
}

func (w *WireSecrets) Delete(ctx context.Context, d extension.SecretDelete) error {
	out, err := w.h.DeleteSecret(ctx, protocol.SecretDeleteParams{Scheme: d.Scheme, Reference: d.Reference, Owner: d.Owner})
	switch {
	case err != nil:
		return err
	case out.Code != "":
		return &extension.SecretRefusal{Code: out.Code}
	}
	return nil
}

// Configure applies a configuration generation. With p.KV unset it sends
// the recorded KV version and the manifest's, so a WithKVVersion below the
// manifest's runs Migrate first. Each entry's scope becomes configured, and
// the sources the result registers can be delivered to.
func (h *Host) Configure(ctx context.Context, p protocol.ConfigureParams) (protocol.ConfigureResult, error) {
	if p.KV == (protocol.KVState{}) {
		h.mu.Lock()
		p.KV = protocol.KVState{Stored: h.kvVersion, Declared: h.ext.Manifest.KVVersion}
		h.mu.Unlock()
	}
	if p.Generation == "" {
		p.Generation = "sdktest"
	}
	var out protocol.ConfigureResult
	if err := h.conn.Call(ctx, "configure", p, &out); err != nil {
		return out, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, e := range p.Entries {
		h.addScope(domain.Scope{ID: domain.ID(e.ScopeID), Name: e.ScopeID})
	}
	h.sources = map[string]protocol.SourceDecl{}
	for _, s := range out.Sources {
		h.sources[s.Name] = s
	}
	h.webhooks = out.WebhookPaths
	h.kvVersion = out.KVVersion
	return out, nil
}

// OperationResult is what an operation returned. Output is a handler's
// output, a wait plan's output or an emission's commit output. Wait is the
// plan of a wait operation, nil when it answered instead
// (extension.WaitPlan.Answered); Event the Event an emission accepted.
type OperationResult struct {
	Output domain.Payload
	Wait   *extension.WaitPlan
	Event  *extension.Emitted
}

// Call calls a declared operation with in as its input's data, encoded as
// JSON (a domain.Payload passes as it is), and decodes the output's data
// into Out (a domain.Payload, or an OperationResult for the whole result,
// is returned as it is). It is Operation with the default authority, for a
// test that never builds a payload by hand:
//
//	got, err := sdktest.Call[weather.Forecast](ctx, h, "weather.forecast", weather.Request{City: "Leeds"})
func Call[Out any](ctx context.Context, h *Host, name string, in any) (Out, error) {
	var out Out
	input, ok := in.(domain.Payload)
	if !ok {
		data, err := json.Marshal(in)
		if err != nil {
			return out, err
		}
		input = domain.Payload{Data: data}
	}
	res, err := h.Operation(ctx, name, input)
	if err != nil {
		return out, err
	}
	switch v := any(&out).(type) {
	case *OperationResult:
		*v = res
		return out, nil
	case *domain.Payload:
		*v = res.Output
		return out, nil
	}
	if len(res.Output.Data) == 0 {
		return out, nil
	}
	if err := json.Unmarshal(res.Output.Data, &out); err != nil {
		return out, fmt.Errorf("sdktest: decode %s output: %w", name, err)
	}
	return out, nil
}

// Operation calls a declared toolbelt operation with the default authority
// (see OperationAs).
func (h *Host) Operation(ctx context.Context, name string, input domain.Payload) (OperationResult, error) {
	return h.OperationAs(ctx, h.defaultAuthority(), name, input)
}

func (h *Host) defaultAuthority() extension.Authority {
	h.mu.Lock()
	defer h.mu.Unlock()
	a := h.authority
	if a.ScopeID == "" && len(h.scopes) > 0 {
		a.ScopeID = h.scopes[0].ID
	}
	return a
}

// OperationAs calls a declared toolbelt operation with authority a, by the
// kind its manifest declares. Unset fields of a default: WorkID
// "sdktest-work", ExecutionID "sdktest-execution", ExpiresAt an hour after
// now, Operations every declared operation and EventTypes every declared
// family. An emission is accepted in a.ScopeID with a.TriggerID as its
// cause and its commit's records written to KV, as the toolbelt would.
func (h *Host) OperationAs(ctx context.Context, a extension.Authority, name string, input domain.Payload) (OperationResult, error) {
	var decl *protocol.OperationDecl
	for i, d := range h.ext.Manifest.Provides.Operations {
		if d.Name == name {
			decl = &h.ext.Manifest.Provides.Operations[i]
		}
	}
	if decl == nil {
		return OperationResult{}, protocol.Errorf(protocol.CodeUndeclared, "operation "+name+" is not declared")
	}
	if a.WorkID == "" {
		a.WorkID = "sdktest-work"
	}
	if a.ExecutionID == "" {
		a.ExecutionID = "sdktest-execution"
	}
	if a.ExpiresAt.IsZero() {
		a.ExpiresAt = h.Now().Add(time.Hour)
	}
	if a.Operations == nil {
		for _, d := range h.ext.Manifest.Provides.Operations {
			a.Operations = append(a.Operations, d.Name)
		}
	}
	if a.EventTypes == nil {
		for _, f := range h.ext.Manifest.Provides.Families {
			a.EventTypes = append(a.EventTypes, f.Type)
		}
	}
	h.mu.Lock()
	h.calls++
	request := "sdktest-" + strconv.Itoa(h.calls)
	h.mu.Unlock()
	p := protocol.OperationParams{Operation: name, Authority: protocol.FromAuthority(a), Input: protocol.FromPayload(input), RequestID: request}
	switch decl.Kind {
	case protocol.OperationWait:
		var plan protocol.WaitPlan
		if err := h.conn.Call(ctx, "operation.wait", p, &plan); err != nil {
			return OperationResult{}, err
		}
		w := plan.Extension()
		if w.Answered {
			return OperationResult{Output: w.Output}, nil
		}
		return OperationResult{Output: w.Output, Wait: &w}, nil
	case protocol.OperationEmit:
		var plan protocol.EmitPlan
		if err := h.conn.Call(ctx, "operation.emit", p, &plan); err != nil {
			return OperationResult{}, err
		}
		return h.emit(ctx, a, plan)
	}
	release, err := h.callFiles(&p)
	if err != nil {
		return OperationResult{}, err
	}
	defer release()
	var out protocol.OperationResult
	if err := h.conn.Call(ctx, "operation.call", p, &out); err != nil {
		return OperationResult{}, err
	}
	output, err := h.handedFile(out.Output.Domain())
	if err != nil {
		return OperationResult{}, err
	}
	return OperationResult{Output: output}, nil
}

// File holds data as a file the caller sent, as the toolbelt would after
// the os client sent a file_path: put the File it returns in an
// operation's input as its `file` (extension.FileField), and the extension
// may read it (artifact.read) while it serves that call.
func (h *Host) File(name, mediaType string, data []byte) extension.File {
	h.mu.Lock()
	defer h.mu.Unlock()
	sum := sha256.Sum256(data)
	ref := domain.ArtifactRef{ID: "file/" + digest(strconv.Itoa(len(h.files))+"\x00"+string(data)), Size: int64(len(data)), MediaType: mediaType, SHA256: hex.EncodeToString(sum[:])}
	h.files[ref.ID] = Artifact{Ref: ref, Data: slices.Clone(data), Name: name}
	return extension.FileOf(ref, name)
}

// FileData is the content of a file the caller holds: one it sent (File)
// or one an operation handed back.
func (h *Host) FileData(f extension.File) ([]byte, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	held, ok := h.files[f.ID]
	return slices.Clone(held.Data), ok
}

// callFiles checks the file an operation's input names is one the caller
// holds, gives the extension the host's ref for it, and lets it read the
// file until the returned func runs.
func (h *Host) callFiles(p *protocol.OperationParams) (func(), error) {
	f, ok, err := extension.NamedFile(p.Input.Data)
	if err != nil {
		return nil, invalid(err.Error())
	}
	if !ok {
		return func() {}, nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	held, holds := h.files[f.ID]
	if !holds {
		return nil, unauthorized("the input names a file the caller doesn't hold")
	}
	name := held.Name
	if f.Name != "" {
		name = f.Name
	}
	data, err := extension.WithFile(p.Input.Data, extension.FileOf(held.Ref, name))
	if err != nil {
		return nil, invalid(err.Error())
	}
	p.Input.Data = data
	h.reading[f.ID]++
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.reading[f.ID]--; h.reading[f.ID] <= 0 {
			delete(h.reading, f.ID)
		}
	}, nil
}

// handedFile makes a file an operation hands back one the caller holds,
// when it is content the extension committed.
func (h *Host) handedFile(out domain.Payload) (domain.Payload, error) {
	f, ok, err := extension.OutputFile(out)
	if err != nil {
		return domain.Payload{}, invalid(err.Error())
	}
	if !ok {
		return out, nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, a := range h.artifacts {
		if a.Ref.ID == f.ID {
			a.Name = f.Name
			h.files[f.ID] = a
			data, err := extension.WithFile(out.Data, extension.FileOf(a.Ref, f.Name))
			if err != nil {
				return domain.Payload{}, invalid(err.Error())
			}
			out.Data = data
			return out, nil
		}
	}
	return domain.Payload{}, invalid("an operation hands back only a file the extension wrote (artifact.commit)")
}

func (h *Host) readArtifact(raw json.RawMessage) (any, error) {
	var p protocol.ArtifactReadParams
	if err := jsonrpc.Params(raw, &p); err != nil {
		return nil, err
	}
	if p.Offset < 0 || p.Length <= 0 || p.Length > protocol.MaxChunkBytes {
		return nil, invalid("read 1 to MaxChunkBytes bytes from a non-negative offset")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	held, ok := h.files[p.Artifact.ID]
	if !ok || h.reading[p.Artifact.ID] == 0 {
		return nil, unauthorized("artifact.read reads only a file a call the extension is serving names")
	}
	if p.Artifact.Size != held.Ref.Size || p.Artifact.MediaType != held.Ref.MediaType || p.Artifact.SHA256 != "" && p.Artifact.SHA256 != held.Ref.SHA256 {
		return nil, invalid("the artifact reference doesn't match the file the call names")
	}
	if p.Offset > held.Ref.Size {
		return nil, invalid("offset is past the file's end")
	}
	end := min(p.Offset+int64(p.Length), held.Ref.Size)
	return protocol.ArtifactReadResult{Chunk: append([]byte{}, held.Data[p.Offset:end]...), EOF: end == held.Ref.Size}, nil
}

func (h *Host) emit(ctx context.Context, a extension.Authority, plan protocol.EmitPlan) (OperationResult, error) {
	e := plan.Event.Domain()
	if !slices.Contains(a.EventTypes, e.Type) || !h.ownFamily(e.Type) {
		return OperationResult{}, protocol.Errorf(protocol.CodeUndeclared, "family not declared")
	}
	if e.ID != "" || e.Source != "" || e.CausationID != "" || e.WorkID != "" || e.ExecutionID != "" || !e.ReceivedAt.IsZero() {
		return OperationResult{}, protocol.Errorf(protocol.CodeUnauthorized, "the host assigns an emission's identity, source and causation")
	}
	if e.DeliveryID == "" {
		return OperationResult{}, protocol.Errorf(protocol.CodeInvalid, "an emission needs a delivery ID")
	}
	if err := h.ext.Manifest.CheckWrite(e.Data); err != nil {
		return OperationResult{}, protocol.Errorf(protocol.CodeSchema, err.Error())
	}
	e.Source = "execution/" + string(a.ExecutionID)
	e.ID = domain.ID("emit/" + digest(string(a.ExecutionID)+"\x00"+e.DeliveryID))
	e.WorkID, e.ExecutionID = a.WorkID, a.ExecutionID
	parent := a.TriggerID
	if plan.Cause != "" {
		parent = domain.ID(plan.Cause)
	}
	h.mu.Lock()
	accepted, added := h.acceptLocked(a.ScopeID, e, parent)
	info := h.causal[accepted.Event.ID]
	h.mu.Unlock()
	emitted := extension.Emitted{Event: accepted, Added: added, Root: info.root, Depth: info.depth}
	out := OperationResult{Event: &emitted}
	if plan.CommitID == "" {
		return out, nil
	}
	var commit protocol.EmitCommit
	if err := h.conn.Call(ctx, "emit.commit", protocol.EmitCommitParams{CommitID: plan.CommitID, Emitted: protocol.FromEmitted(emitted)}, &commit); err != nil {
		return OperationResult{}, err
	}
	for _, r := range commit.Records {
		if err := h.ownNamespace(r.Namespace, r.Key); err != nil {
			return OperationResult{}, err
		}
	}
	if added {
		h.mu.Lock()
		for _, r := range commit.Records {
			h.kvPut(r.Namespace, r.Key, r.Value)
		}
		h.mu.Unlock()
	}
	out.Output = commit.Output.Domain()
	return out, nil
}

// Route asks a route handler to match one input.
func (h *Host) Route(ctx context.Context, handler string, in extension.RouteInput) (extension.RouteDecision, error) {
	var out protocol.RouteDecision
	err := h.conn.Call(ctx, "route.match", protocol.RouteMatchParams{Handler: handler, Input: protocol.FromRouteInput(in)}, &out)
	return out.Extension(), err
}

// RunTask runs a background task once.
func (h *Host) RunTask(ctx context.Context, name string) error {
	return h.conn.Call(ctx, "task.run", protocol.TaskRunParams{Task: name}, nil)
}

// RunPlannedTask runs a background task once and returns what it said about
// its next run.
func (h *Host) RunPlannedTask(ctx context.Context, name string) (protocol.TaskRunResult, error) {
	var out protocol.TaskRunResult
	err := h.conn.Call(ctx, "task.run", protocol.TaskRunParams{Task: name}, &out)
	return out, err
}

// TaskWakes are the tasks the extension has asked to run early (task.wake),
// in order.
func (h *Host) TaskWakes() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.taskWakes)
}

// Addresses are where outside services send what the configured entries take
// (address.list). It fails for one the host would drop: a source the last
// configure didn't register, a path it doesn't serve, or one listed twice.
func (h *Host) Addresses(ctx context.Context) ([]extension.DeliveryAddress, error) {
	var out protocol.AddressListResult
	if err := h.conn.Call(ctx, "address.list", struct{}{}, &out); err != nil {
		return nil, err
	}
	var as []extension.DeliveryAddress
	for _, w := range out.Addresses {
		if w.Secret && w.Path != "" {
			return nil, fmt.Errorf("sdktest: the secret address of %s is listed with its path", w.Source)
		}
		a := w.Extension()
		if err := a.Validate(); err != nil {
			return nil, err
		}
		if slices.ContainsFunc(as, func(o extension.DeliveryAddress) bool { return o.Source == a.Source && o.Name == a.Name }) {
			return nil, fmt.Errorf("sdktest: the address %q of %s is listed twice", a.Name, a.Source)
		}
		if err := h.checkAddress(a.Source, a.Path, a.Secret); err != nil {
			return nil, err
		}
		as = append(as, a)
	}
	return as, nil
}

// RevealAddress is the path of an address listed as secret, as an admin is
// shown it (address.reveal).
func (h *Host) RevealAddress(ctx context.Context, source, name string) (string, error) {
	var out protocol.AddressRevealResult
	if err := h.conn.Call(ctx, "address.reveal", protocol.AddressRevealParams{Source: source, Name: name}, &out); err != nil {
		return "", err
	}
	if err := h.checkAddress(source, out.Path, false); err != nil {
		return "", err
	}
	return out.Path, nil
}

// Choices is what a field of a configured entry can name (choice.list). It
// fails for a field the manifest doesn't declare for the entry's type, as the
// host never asks for one, and for a list the host would refuse.
func (h *Host) Choices(ctx context.Context, q extension.ChoiceQuery) (extension.ChoiceList, error) {
	if !slices.ContainsFunc(h.ext.Manifest.Provides.Extensions, func(d protocol.ExtensionDecl) bool { return d.Type == q.Type && slices.Contains(d.Choices, q.Field) }) {
		return extension.ChoiceList{}, fmt.Errorf("sdktest: the manifest declares no choices for the field %s of %s", q.Field, q.Type)
	}
	var out protocol.ChoiceListResult
	if err := h.conn.Call(ctx, "choice.list", protocol.ChoiceListParams{ScopeID: string(q.Scope), Type: q.Type, Entry: q.Entry, Field: q.Field}, &out); err != nil {
		return extension.ChoiceList{}, err
	}
	l := out.Extension()
	return l, l.Validate()
}

// checkAddress holds an address to what the last configure result declared.
func (h *Host) checkAddress(source, path string, secret bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.sources[source]; !ok {
		return fmt.Errorf("sdktest: an address names %s, which the last configure didn't register", source)
	}
	if secret {
		return nil
	}
	at, err := extension.AddressPath(path)
	if err != nil {
		return err
	}
	for _, p := range h.webhooks {
		if at == p || strings.HasPrefix(at, p+"/") {
			return nil
		}
	}
	return fmt.Errorf("sdktest: the address of %s is not under a webhook path the extension serves", source)
}

// Check runs a doctor check (shallow, with an empty configuration view).
func (h *Host) Check(ctx context.Context, name string) (protocol.CheckRunResult, error) {
	return h.CheckRun(ctx, protocol.CheckRunParams{Check: name})
}

// CheckRun runs a check with the given params (Deep, Config).
func (h *Host) CheckRun(ctx context.Context, p protocol.CheckRunParams) (protocol.CheckRunResult, error) {
	var out protocol.CheckRunResult
	err := h.conn.Call(ctx, "check.run", p, &out)
	return out, err
}

// Inspection.

// KV returns a copy of a namespace's values by key.
func (h *Host) KV(namespace string) map[string][]byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string][]byte{}
	for k, v := range h.kv[namespace] {
		out[k] = slices.Clone(v)
	}
	return out
}

// Events returns every accepted Event in order: seeded, derived, delivered
// and emitted.
func (h *Host) Events() []domain.AcceptedEvent {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.events)
}

// EventsRead is how many Events state.events and state.work_events have
// sent the extension: what its reads of the log cost, whatever it kept.
func (h *Host) EventsRead() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.eventsRead
}

// RecordsRead is how many Work and Execution records state.work,
// state.works, state.executions and state.execution have sent the
// extension: what its reads of coordination state cost, whatever it kept.
func (h *Host) RecordsRead() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.worksRead + h.attemptsRead
}

// Commits returns each kv.commit batch the host applied, in order.
// Refused batches (a failed check) are not included.
func (h *Host) Commits() []protocol.KVCommitParams {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.commits)
}

// Opened are the items the extension declared it opened (extension.Opened), in
// the order the host took them, one declared again under its ID included.
func (h *Host) Opened() []extension.Opened {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.opened)
}

// SecretResolves are the secret.resolve calls the extension has made, in
// order, so a test can see that a webhook delivery's secret is resolved to
// check it (Delivery) and not at all for a request with no signature.
func (h *Host) SecretResolves() []protocol.SecretResolveParams {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]protocol.SecretResolveParams(nil), h.resolves...)
}

// Artifacts returns the committed artifacts in order.
func (h *Host) Artifacts() []Artifact {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.artifacts)
}

// Captured returns the telemetry events recorded with telemetry.capture.
func (h *Host) Captured() []protocol.TelemetryEvent {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.captured)
}

// KVVersion is the KV layout the host has recorded (updated by Configure).
func (h *Host) KVVersion() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.kvVersion
}

// Serving the extension-to-host methods.

func unauthorized(msg string) error { return protocol.Errorf(protocol.CodeUnauthorized, msg) }
func invalid(msg string) error      { return protocol.Errorf(protocol.CodeInvalid, msg) }

var notFound = protocol.Errorf(protocol.CodeNotFound, "not found")

// Version is the KV version token the host gives a value.
func Version(value []byte) string { return digest(string(value)) }

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:16])
}

func (h *Host) handle(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	m, ok := protocol.Lookup(method)
	if !ok || m.Direction == protocol.HostToExtension {
		return nil, protocol.Errorf(protocol.CodeMethodNotFound, "no such host method")
	}
	if !h.enabled[method] {
		return nil, protocol.Errorf(protocol.CodeUndeclared, "method not enabled by the manifest")
	}
	switch method {
	case "timer.arm":
		var p protocol.TimerArmParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		t := p.Timer
		t.Revision = p.Expected + 1
		if i := slices.IndexFunc(h.timers, func(x protocol.Timer) bool { return x.ID == t.ID }); i >= 0 {
			h.timers[i] = t
		} else {
			h.timers = append(h.timers, t)
		}
		return struct{}{}, nil
	case "task.wake":
		var p protocol.TaskWakeParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(h.ext.Manifest.Provides.Tasks, func(t protocol.TaskDecl) bool { return t.Name == p.Task }) {
			return nil, protocol.Errorf(protocol.CodeUnauthorized, "not one of this extension's tasks")
		}
		h.mu.Lock()
		h.taskWakes = append(h.taskWakes, p.Task)
		h.mu.Unlock()
		return struct{}{}, nil
	case "kv.get":
		var p protocol.KVGetParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if err := h.ownNamespace(p.Namespace, p.Key); err != nil {
			return nil, err
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		v, ok := h.kv[p.Namespace][p.Key]
		if !ok {
			return protocol.KVGetResult{}, nil
		}
		return protocol.KVGetResult{Found: true, Entry: protocol.KVEntry{Key: p.Key, Value: v, Version: Version(v)}}, nil
	case "kv.list":
		var p protocol.KVListParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if err := h.ownNamespace(p.Namespace, "-"); err != nil {
			return nil, err
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		out := protocol.KVListResult{Entries: []protocol.KVEntry{}}
		for k, v := range h.kv[p.Namespace] {
			if strings.HasPrefix(k, p.Prefix) {
				out.Entries = append(out.Entries, protocol.KVEntry{Key: k, Value: v, Version: Version(v)})
			}
		}
		sort.Slice(out.Entries, func(i, j int) bool { return out.Entries[i].Key < out.Entries[j].Key })
		return p.Page(out.Entries), nil
	case "kv.commit":
		var p protocol.KVCommitParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if h.failCommits {
			return nil, protocol.Errorf(protocol.CodeInternal, "sdktest: commits fail")
		}
		if err := h.checkBatch(p.Checks, p.Puts, p.Deletes); err != nil {
			return nil, err
		}
		if p.Lease == nil && len(p.Puts)+len(p.Deletes)+len(p.Emissions)+len(p.Opened) == 0 {
			return nil, invalid("empty batch")
		}
		events := make([]domain.Event, len(p.Emissions))
		for i, em := range p.Emissions {
			e, err := h.emitted(em.Event)
			if err != nil {
				return nil, err
			}
			events[i] = e
		}
		for _, o := range p.Opened {
			if err := h.checkOpened(o); err != nil {
				return nil, err
			}
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if p.Lease != nil && !h.leasedLocked(p.Lease.Domain()) {
			return nil, protocol.Errorf(protocol.CodeLeaseLost, "the lease is not held")
		}
		for _, em := range p.Emissions {
			if err := h.emissionLocked(em); err != nil {
				return nil, err
			}
		}
		if err := h.checksLocked(p.Checks); err != nil {
			return nil, err
		}
		if len(p.Puts)+len(p.Deletes)+len(p.Emissions)+len(p.Opened) == 0 {
			return protocol.KVCommitResult{}, nil // a question about the lease
		}
		var out protocol.KVCommitResult
		for i, em := range p.Emissions {
			accepted, added := h.acceptLocked(domain.ID(em.ScopeID), events[i], domain.ID(em.Parent))
			out.Emissions = append(out.Emissions, protocol.EmissionResult{Event: protocol.FromAccepted(accepted), Added: added})
		}
		h.applyLocked(p.Puts, p.Deletes)
		for _, o := range p.Opened {
			h.opened = append(h.opened, o.Extension())
			out.Opened = append(out.Opened, protocol.OpenedResult{})
		}
		h.commits = append(h.commits, p)
		return out, nil
	case "executor.known":
		// The host's coordination state is the seeded executions
		// (WithExecutions); any sweep ID is taken as in progress.
		var p protocol.ExecutorKnownParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if len(p.Executions) > extension.MaxKnownBatch {
			return nil, protocol.Errorf(protocol.CodeInvalid, "too many executions")
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		var out protocol.ExecutorKnown
		for _, id := range p.Executions {
			for _, x := range h.executions {
				if x.ID == domain.ID(id) {
					out.Known = append(out.Known, id)
					break
				}
			}
		}
		return out, nil
	case "state.work", "state.works", "state.executions", "state.execution", "state.event", "state.delivery", "state.events", "state.work_events", "state.scopes", "state.timers", "state.waits", "state.pending", "state.retry", "state.hold", "state.start_delay", "state.sequence":
		var p protocol.StateParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.stateLocked(method, p)
	case "event.accept":
		var p protocol.EventAcceptParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		return h.accept(p)
	case "ingress.deliver":
		var p protocol.IngressDeliverParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		return h.deliver(ctx, p)
	case "secret.resolve":
		var p protocol.SecretResolveParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if !h.allowedLocked(domain.ID(p.ScopeID)) {
			return nil, unauthorized("scope is not configured for this extension")
		}
		if p.Connection != "" && p.Binding != "" {
			return nil, invalid("connection and binding are exclusive")
		}
		if p.Delivery && p.Binding != "" {
			return nil, invalid("delivery goes with neither a binding nor a probe grant")
		}
		h.resolves = append(h.resolves, p)
		values, ok := h.secrets[secretKey{scope: domain.ID(p.ScopeID), connection: p.Connection, binding: p.Binding}]
		if !ok && p.Connection != "" {
			return nil, unauthorized("connection is not bound to the extension in the scope")
		}
		if !ok && p.Binding != "" {
			return nil, unauthorized("binding is not one of the extension's executors in the scope")
		}
		out := protocol.SecretResolveResult{Values: map[string]string{}}
		for _, n := range p.Names {
			if v, ok := values[n]; ok {
				out.Values[n] = v
			} else if v, ok := h.kept[n]; ok && p.Connection == "" && p.Binding == "" {
				out.Values[n] = v
			}
		}
		return out, nil
	case "secret.keep":
		var p protocol.SecretKeepParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if slices.Contains(h.taken, p.Name) {
			return nil, protocol.Errorf(protocol.CodeConflict, extension.ErrSecretTaken.Error())
		}
		if p.Name == "" || p.Value == "" {
			return nil, invalid("a kept secret has a name and a value")
		}
		h.kept[p.Name] = p.Value
		return struct{}{}, nil
	case "secret.kept", "secret.drop":
		var p protocol.SecretKeptParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if method == "secret.drop" {
			delete(h.kept, p.Name)
			return struct{}{}, nil
		}
		v, ok := h.kept[p.Name]
		if !ok {
			return nil, protocol.Errorf(protocol.CodeNotFound, "the extension keeps no secret of that name")
		}
		return protocol.SecretKeptResult{Value: v}, nil
	case "secret.unresolved":
		var p protocol.SecretUnresolvedParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if !h.allowedLocked(domain.ID(p.ScopeID)) {
			return nil, unauthorized("scope is not configured for this extension")
		}
		unresolved, ok := h.unresolved[secretKey{scope: domain.ID(p.ScopeID), binding: p.Binding}]
		if !ok {
			return nil, unauthorized("no route of the extension's binds the binding in the scope")
		}
		return protocol.SecretUnresolvedResult{Secrets: protocol.FromUnresolvedSecrets(unresolved)}, nil
	case "artifact.create", "artifact.write", "artifact.commit", "artifact.abort":
		return h.artifact(method, raw)
	case "artifact.read":
		return h.readArtifact(raw)
	case "tunnel.url":
		var p protocol.TunnelURLParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		h.mu.Lock()
		urls := h.tunnels[p.Run]
		h.mu.Unlock()
		if urls == nil {
			return nil, protocol.Errorf(protocol.CodeConflict, "no tunnel.run in progress under that ID")
		}
		if p.URL != "" {
			if err := extension.CheckPublicURL(p.URL); err != nil {
				return nil, invalid(err.Error())
			}
		}
		select {
		case urls <- p.URL:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return struct{}{}, nil
	case "telemetry.capture":
		var p protocol.TelemetryEvent
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if p.ScopeID != "" && !h.allowedLocked(domain.ID(p.ScopeID)) {
			return nil, unauthorized("scope is not configured for this extension")
		}
		if p.At.IsZero() {
			p.At = h.clock.Now()
		}
		h.captured = append(h.captured, p)
		return struct{}{}, nil
	}
	return nil, protocol.Errorf(protocol.CodeUnsupported, method+" is not served by sdktest")
}

func (h *Host) ownNamespace(ns, key string) error {
	if key == "" || !protocol.Namespace(h.ext.Manifest.Name, ns) {
		return unauthorized("namespace " + ns + " is not owned by " + h.ext.Manifest.Name)
	}
	return nil
}

func (h *Host) ownFamily(t string) bool {
	for _, f := range h.ext.Manifest.Provides.Families {
		if f.Type == t {
			return true
		}
	}
	return false
}

func (h *Host) checkBatch(checks []protocol.KVCheck, puts []protocol.KVPut, deletes []protocol.KVDelete) error {
	for _, c := range checks {
		if err := h.ownNamespace(c.Namespace, c.Key); err != nil {
			return err
		}
		if c.Absent == (c.Version != "") {
			return invalid("a check names a version or absence")
		}
	}
	for _, p := range puts {
		if err := h.ownNamespace(p.Namespace, p.Key); err != nil {
			return err
		}
		if p.Value == nil {
			return invalid("a put needs a value")
		}
	}
	for _, d := range deletes {
		if err := h.ownNamespace(d.Namespace, d.Key); err != nil {
			return err
		}
	}
	return nil
}

// leasedLocked reports whether ref is the lease of a seeded Execution that
// is running and has not expired.
func (h *Host) leasedLocked(ref domain.LeaseRef) bool {
	for _, x := range h.executions {
		if x.ID == ref.ExecutionID {
			return ref.Owner != "" && x.State == domain.ExecutionRunning && x.Lease.Owner == ref.Owner && x.Lease.Epoch == ref.Epoch && h.clock.Now().Before(x.Lease.ExpiresAt)
		}
	}
	return false
}

func (h *Host) checksLocked(checks []protocol.KVCheck) error {
	for _, c := range checks {
		v, ok := h.kv[c.Namespace][c.Key]
		switch {
		case !ok:
			if !c.Absent {
				return protocol.Errorf(protocol.CodeConflict, "precondition failed")
			}
		case c.Absent || Version(v) != c.Version:
			return protocol.Errorf(protocol.CodeConflict, "precondition failed")
		}
	}
	return nil
}

func (h *Host) applyLocked(puts []protocol.KVPut, deletes []protocol.KVDelete) {
	for _, p := range puts {
		h.kvPut(p.Namespace, p.Key, p.Value)
	}
	for _, d := range deletes {
		delete(h.kv[d.Namespace], d.Key)
	}
}

func (h *Host) kvPut(ns, key string, value []byte) {
	if h.kv[ns] == nil {
		h.kv[ns] = map[string][]byte{}
	}
	h.kv[ns][key] = slices.Clone(value)
}

func (h *Host) addScope(s domain.Scope) {
	if s.ID == "" || h.allowedLocked(s.ID) {
		return
	}
	h.scopes = append(h.scopes, s)
}

func (h *Host) allowedLocked(id domain.ID) bool {
	for _, s := range h.scopes {
		if s.ID == id {
			return true
		}
	}
	return false
}

// acceptLocked records e in scope, deduplicated by ID, as a root (parent
// "") or derived from parent. It reports whether e was added.
func (h *Host) acceptLocked(scope domain.ID, e domain.Event, parent domain.ID) (domain.AcceptedEvent, bool) {
	if e.ID == "" {
		e.ID = domain.ID("ext/" + digest(e.Source+"\x00"+e.DeliveryID))
	}
	if i, ok := h.eventByID[e.ID]; ok {
		return h.events[i], false
	}
	from := delivery{e.Source, e.DeliveryID}
	if i, ok := h.eventByDelivery[from]; ok {
		return h.events[i], false
	}
	if e.ReceivedAt.IsZero() {
		e.ReceivedAt = h.clock.Now()
	}
	if e.OccurredAt.IsZero() {
		e.OccurredAt = e.ReceivedAt
	}
	info := causal{scope: scope, root: e.ID}
	if parent != "" {
		e.CausationID = parent
		if p, ok := h.causal[parent]; ok {
			info.root, info.depth = p.root, p.depth+1
		}
	}
	a := domain.AcceptedEvent{Event: e, Sequence: uint64(len(h.events) + 1)}
	h.eventByID[e.ID] = len(h.events)
	if e.DeliveryID != "" {
		h.eventByDelivery[from] = len(h.events)
	}
	h.events = append(h.events, a)
	h.causal[e.ID] = info
	return a, true
}

// checkOpened is what the host asks of an item before it records it: that it
// is well formed, and named in the extension's own source namespace.
func (h *Host) checkOpened(o protocol.Opened) error {
	item := o.Extension()
	if err := item.Validate(); err != nil {
		return invalid(err.Error())
	}
	for _, k := range item.Keys {
		if !protocol.SourceNamespace(h.ext.Manifest.Name, k.Source) {
			return unauthorized("source is outside the extension's namespace")
		}
	}
	return nil
}

// emitted checks an Event the extension emits, as the host does: its own
// family, source namespace and payload schema, no causation or execution
// of its own; it gets the host's ID.
func (h *Host) emitted(ev protocol.Event) (domain.Event, error) {
	e := ev.Domain()
	if !h.ownFamily(e.Type) {
		return e, protocol.Errorf(protocol.CodeUndeclared, "family not declared")
	}
	if !protocol.SourceNamespace(h.ext.Manifest.Name, e.Source) || e.DeliveryID == "" {
		return e, unauthorized("source is outside the extension's namespace")
	}
	if e.CausationID != "" || e.ExecutionID != "" {
		return e, unauthorized("causation and execution are assigned by the host")
	}
	if err := h.ext.Manifest.CheckWrite(e.Data); err != nil {
		return e, protocol.Errorf(protocol.CodeSchema, err.Error())
	}
	e.ID = domain.ID(protocol.EmittedEventID(e.Source, e.DeliveryID))
	return e, nil
}

// emissionLocked checks an Emission's scope and parent.
func (h *Host) emissionLocked(em protocol.Emission) error {
	scope := domain.ID(em.ScopeID)
	if !h.allowedLocked(scope) {
		return unauthorized("scope is not configured for this extension")
	}
	if em.Parent == "" {
		return nil
	}
	parent, ok := h.causal[domain.ID(em.Parent)]
	if !ok {
		return unauthorized("parent is not an accepted event")
	}
	if parent.scope != scope {
		return unauthorized("parent is outside the scope")
	}
	return nil
}

func (h *Host) accept(p protocol.EventAcceptParams) (protocol.EventAcceptResult, error) {
	var out protocol.EventAcceptResult
	scope := domain.ID(p.ScopeID)
	if p.Parent == "" {
		return out, unauthorized("a subprocess never mints a causal root outside ingress")
	}
	e := p.Event.Domain()
	if !h.ownFamily(e.Type) {
		return out, protocol.Errorf(protocol.CodeUndeclared, "family not declared")
	}
	if !protocol.SourceNamespace(h.ext.Manifest.Name, e.Source) || e.DeliveryID == "" {
		return out, unauthorized("source is outside the extension's namespace")
	}
	if e.CausationID != "" || e.ExecutionID != "" {
		return out, unauthorized("causation and execution are assigned by the host")
	}
	if err := h.ext.Manifest.CheckWrite(e.Data); err != nil {
		return out, protocol.Errorf(protocol.CodeSchema, err.Error())
	}
	if err := h.checkBatch(p.Checks, p.Records, p.Deletes); err != nil {
		return out, err
	}
	e.ID = domain.ID("ext/" + digest(e.Source+"\x00"+e.DeliveryID))
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.allowedLocked(scope) {
		return out, unauthorized("scope is not configured for this extension")
	}
	parent, ok := h.causal[domain.ID(p.Parent)]
	if !ok {
		return out, unauthorized("parent is not an accepted event")
	}
	if parent.scope != scope {
		return out, unauthorized("parent is outside the scope")
	}
	if err := h.checksLocked(p.Checks); err != nil {
		return out, err
	}
	accepted, added := h.acceptLocked(scope, e, domain.ID(p.Parent))
	if added {
		h.applyLocked(p.Records, p.Deletes)
	}
	return protocol.EventAcceptResult{Event: protocol.FromAccepted(accepted), Added: added}, nil
}

// deliver runs a delivery through the source's adapter (ingress.push) and
// accepts what it observed, as the host's ingress does.
func (h *Host) deliver(ctx context.Context, p protocol.IngressDeliverParams) (protocol.IngressDeliverResult, error) {
	h.mu.Lock()
	src, ok := h.sources[p.Name]
	h.mu.Unlock()
	if !ok {
		return protocol.IngressDeliverResult{}, unauthorized("not a source this extension registered")
	}
	if p.Delivery.ReceivedAt.IsZero() {
		p.Delivery.ReceivedAt = h.Now()
	}
	var pushed protocol.PushResult
	if err := h.conn.Call(ctx, "ingress.push", protocol.IngressPushParams{Name: p.Name, Source: src.Source, Delivery: p.Delivery}, &pushed); err != nil {
		return protocol.IngressDeliverResult{}, err
	}
	r := pushed.Extension()
	events := r.Events
	for _, o := range r.Observations {
		events = append(events, o.Event)
	}
	out := protocol.IngressDeliverResult{Accepted: []protocol.AcceptedEvent{}, Added: []bool{}}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, e := range events {
		if e.Source == "" {
			e.Source = src.Source.Namespace
		}
		a, added := h.acceptLocked(domain.ID(src.Source.ScopeID), e, "")
		out.Accepted, out.Added = append(out.Accepted, protocol.FromAccepted(a)), append(out.Added, added)
	}
	return out, nil
}

func (h *Host) stateLocked(method string, p protocol.StateParams) (any, error) {
	switch method {
	case "state.work":
		for _, w := range h.works {
			if w.ID == domain.ID(p.ID) && h.allowedLocked(w.ScopeID) {
				h.worksRead++
				return protocol.FromWork(w), nil
			}
		}
		return nil, notFound
	case "state.works":
		if p.ScopeID != "" && !h.allowedLocked(domain.ID(p.ScopeID)) {
			return nil, unauthorized("scope is not configured for this extension")
		}
		q, key, err := p.Query()
		if err != nil {
			return nil, protocol.Errorf(protocol.CodeInvalid, "malformed works query")
		}
		var readable []domain.Work
		for _, w := range h.works {
			if h.allowedLocked(w.ScopeID) && (key == nil || slices.Contains(w.CorrelationKeys, *key)) {
				readable = append(readable, w)
			}
		}
		if p.Paged && !h.unqueried {
			page, err := p.WorksPage(func(q storage.WorkQuery) ([]domain.Work, error) {
				works, _ := storage.SelectWorks(readable, q)
				return works, nil
			})
			h.worksRead += len(page.Works)
			return page, err
		}
		page, _ := storage.SelectWorks(readable, q)
		if h.unqueried {
			page = readable
		}
		h.worksRead += len(page)
		list := []protocol.Work{}
		for _, w := range page {
			list = append(list, protocol.FromWork(w))
		}
		return list, nil
	case "state.timers":
		return append([]protocol.Timer{}, h.timers...), nil
	case "state.waits":
		for i := range h.works {
			if h.works[i].ID == domain.ID(p.ID) && h.allowedLocked(h.works[i].ScopeID) {
				list := []protocol.Wait{}
				for _, w := range h.waits {
					if w.WorkID == h.works[i].ID {
						list = append(list, protocol.FromWait(w))
					}
				}
				return list, nil
			}
		}
		return nil, notFound
	case "state.pending":
		for i := range h.works {
			if h.works[i].ID == domain.ID(p.ID) && h.allowedLocked(h.works[i].ScopeID) {
				return append([]protocol.PendingInput{}, h.pending[h.works[i].ID]...), nil
			}
		}
		return nil, notFound
	case "state.retry":
		for i := range h.works {
			if h.works[i].ID == domain.ID(p.ID) && h.allowedLocked(h.works[i].ScopeID) {
				if r, ok := h.retries[h.works[i].ID]; ok {
					return &r, nil
				}
				return nil, nil
			}
		}
		return nil, notFound
	case "state.hold":
		for i := range h.works {
			if h.works[i].ID == domain.ID(p.ID) && h.allowedLocked(h.works[i].ScopeID) {
				if held, ok := h.holds[h.works[i].ID]; ok {
					return &held, nil
				}
				return nil, nil
			}
		}
		return nil, notFound
	case "state.start_delay":
		for i := range h.works {
			if h.works[i].ID == domain.ID(p.ID) && h.allowedLocked(h.works[i].ScopeID) {
				if d, ok := h.delays[h.works[i].ID]; ok {
					return &d, nil
				}
				return nil, nil
			}
		}
		return nil, notFound
	case "state.executions":
		var work *domain.Work
		for i := range h.works {
			if h.works[i].ID == domain.ID(p.ID) {
				work = &h.works[i]
			}
		}
		if work == nil || !h.allowedLocked(work.ScopeID) {
			return nil, notFound
		}
		if p.Paged && !h.unpaged {
			page, err := p.ExecutionsPage(work.ID, func(q storage.ExecutionQuery) ([]domain.Execution, error) {
				return storage.ScanExecutions(seededAttempts{h.executions}, q)
			})
			if err != nil {
				return nil, protocol.Errorf(protocol.CodeInvalid, "malformed executions query")
			}
			h.attemptsRead += len(page.Executions)
			return page, nil
		}
		list := []protocol.Execution{}
		for _, x := range h.executions {
			if x.WorkID == work.ID {
				list = append(list, protocol.FromExecution(x))
			}
		}
		h.attemptsRead += len(list)
		return list, nil
	case "state.execution":
		for _, x := range h.executions {
			if x.ID != domain.ID(p.ID) {
				continue
			}
			for _, w := range h.works {
				if w.ID == x.WorkID && h.allowedLocked(w.ScopeID) {
					h.attemptsRead++
					return protocol.FromExecution(x), nil
				}
			}
		}
		return nil, notFound
	case "state.delivery":
		for _, a := range h.events {
			if scope := h.causal[a.Event.ID].scope; p.Source != "" && a.Event.Source == p.Source && a.Event.DeliveryID == p.DeliveryID && h.allowedLocked(scope) {
				out := protocol.FromAccepted(a)
				out.ScopeID = string(scope)
				return out, nil
			}
		}
		return nil, notFound
	case "state.event":
		for _, a := range h.events {
			if scope := h.causal[a.Event.ID].scope; a.Event.ID == domain.ID(p.ID) && h.allowedLocked(scope) {
				out := protocol.FromAccepted(a)
				out.ScopeID = string(scope)
				return out, nil
			}
		}
		return nil, notFound
	case "state.sequence":
		var seq uint64
		for _, a := range h.events {
			seq = max(seq, a.Sequence)
		}
		return protocol.StateSequenceResult{Sequence: seq}, nil
	case "state.events", "state.work_events":
		read := func(after uint64, limit int) ([]protocol.AcceptedEvent, error) {
			return h.selectedLocked(method, p, after, limit), nil
		}
		if p.Paged {
			page, err := p.EventsPage(read)
			h.eventsRead += len(page.Events)
			return page, err
		}
		limit := p.Limit
		if limit <= 0 || limit > protocol.MaxEventsPage {
			limit = protocol.MaxEventsPage
		}
		list, err := read(p.After, limit)
		h.eventsRead += len(list)
		return list, err
	case "state.scopes":
		if p.ID != "" {
			for _, s := range h.scopes {
				if s.ID == domain.ID(p.ID) {
					return protocol.FromScope(s), nil
				}
			}
			return nil, notFound
		}
		list := []protocol.Scope{}
		for _, s := range h.scopes {
			list = append(list, protocol.FromScope(s))
		}
		return list, nil
	}
	return []protocol.Timer{}, nil // state.timers: sdktest arms none
}

// selectedLocked is the Events p, a state.events or state.work_events
// request, selects after a sequence, at most limit of them.
func (h *Host) selectedLocked(method string, p protocol.StateParams, after uint64, limit int) []protocol.AcceptedEvent {
	list := []protocol.AcceptedEvent{}
	if method == "state.work_events" && p.ID == "" {
		return list
	}
	for _, a := range h.events {
		if len(list) == limit {
			break
		}
		if method == "state.work_events" && a.Event.WorkID != domain.ID(p.ID) && a.RoutedWorkID != domain.ID(p.ID) {
			continue
		}
		if k := p.Correlation; method == "state.events" && k != nil && (a.Event.CorrelationKey == nil || *a.Event.CorrelationKey != domain.CorrelationKey{Source: k.Source, ExternalID: k.ExternalID}) {
			continue
		}
		if method == "state.events" && (p.Type != "" && a.Event.Type != p.Type || p.Source != "" && a.Event.Source != p.Source || p.Scopes != nil && !slices.Contains(p.Scopes, string(h.causal[a.Event.ID].scope))) {
			continue
		}
		// The host shows the extension that one of its Work ended because
		// its source moved, whichever scope the Work is in.
		moved := method == "state.work_events" && a.Event.Type == domain.TypeSourceMoved
		if scope := h.causal[a.Event.ID].scope; a.Sequence > after && (h.allowedLocked(scope) || moved) {
			out := protocol.FromAccepted(a)
			out.ScopeID = string(scope)
			list = append(list, out)
		}
	}
	return list
}

func (h *Host) artifact(method string, raw json.RawMessage) (any, error) {
	if method == "artifact.create" {
		var p protocol.ArtifactCreateParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		h.calls++
		id := "writer-" + strconv.Itoa(h.calls)
		h.writers[id] = &writer{mediaType: p.MediaType}
		return protocol.ArtifactCreateResult{Writer: id}, nil
	}
	var p protocol.ArtifactWriteParams
	if err := jsonrpc.Params(raw, &p); err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	w := h.writers[p.Writer]
	if w == nil {
		return nil, protocol.Errorf(protocol.CodeNotFound, "unknown writer")
	}
	switch method {
	case "artifact.write":
		if len(p.Chunk) > protocol.MaxChunkBytes {
			return nil, invalid("chunk too large")
		}
		w.data = append(w.data, p.Chunk...)
		return struct{}{}, nil
	case "artifact.commit":
		delete(h.writers, p.Writer)
		sum := sha256.Sum256(w.data)
		ref := domain.ArtifactRef{ID: "artifact/" + digest(fmt.Sprint(len(h.artifacts))+"\x00"+string(w.data)), Size: int64(len(w.data)), MediaType: w.mediaType, SHA256: hex.EncodeToString(sum[:])}
		h.artifacts = append(h.artifacts, Artifact{Ref: ref, Data: w.data})
		return protocol.FromArtifact(ref), nil
	}
	delete(h.writers, p.Writer) // artifact.abort
	return struct{}{}, nil
}
