package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/artifacts"
	"github.com/open-conduit/open-conduit/internal/bootstrap"
	"github.com/open-conduit/open-conduit/internal/cli"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

const managementConfig = `{
  "version": 1,
  "settings": {},
  "connections": [],
  "scopes": [{
    "id": "ops", "name": "Operations",
    "authorization": {"connections": [], "operations": ["emit", "read_context", "declare_outcome", "create_work", "wait"], "read_scopes": []},
    "bindings": [{"name": "run", "executor": "fixture", "requires": {"toolbelt": "cli"}, "operations": ["emit", "read_context", "declare_outcome", "create_work", "wait"], "secret_names": ["api"], "config": {}}],
    "routes": [{"name": "incoming", "handler": "manual", "binding": "run", "active_policy": "queue", "config": {}}],
    "secret_refs": {"api": "cmd:printf super-secret-value", "other": "env:SECRET_FIXTURE_TOKEN"}
  }]
}`

// harnessVersion is the release the harness's daemon says it is running.
const harnessVersion = "0.9.0"

type managementHarness struct {
	t testing.TB
	// releases is the daemon's release installer, a fake.
	releases   *fakeReleases
	state      string
	configPath string
	store      storage.Store
	control    *runtime.Control
	clock      *conformance.Clock
	scheduler  *runtime.Scheduler
	router     *runtime.Router
	executor   *schedulerExecutor
	belt       *runtime.Toolbelt
	configs    *management.ConfigService
	artifacts  *artifacts.Store
	endpoint   string
	// endpoints serves each execution its own toolbelt socket and token
	// directory under state/runs, as the daemon does.
	endpoints *management.Endpoints
	server    *management.Server
	// refusals is the audit ledger's budget for refused credentials.
	refusals *management.RefusalAudit
	// unexplained are the errors the server answered with a bare 503.
	unexplainedMu sync.Mutex
	unexplained   []management.Unexplained
	tokens        chan string
	secrets       chan map[string]string
	// sockets is the toolbelt endpoint each issued execution token was
	// handed with: the execution's own socket.
	socketsMu sync.Mutex
	sockets   map[string]string
	lock      *management.Lock
	actions   map[string]extension.ActionProvider
	// providerTimeout and viewDeadline, when set, time action provider
	// calls in place of the real timers.
	providerTimeout func(provider string) <-chan time.Time
	viewDeadline    func() <-chan time.Time
	// candidate, when set, is the configuration a Work proposes.
	candidate func(domain.Work) management.ConfigCandidate
	// sandbox, when set, binds each attempt's sandbox as the daemon's
	// bindSandbox does; attach, when set, is the executors' attach.
	sandbox func(context.Context, runtime.AttemptState, extension.ResourceBroker, func(extension.SandboxPlan) error) (extension.SandboxBroker, extension.ResourceBroker, error)
	attach  func(context.Context, string, domain.Work) (management.AttachSpec, error)
	// container, when set, binds each attempt's container as the daemon's
	// bindContainer does; containerAttach and containerDetach are the
	// daemon's attach containers.
	container       func(context.Context, runtime.AttemptState, extension.ResourceBroker, func(extension.ContainerPin) error) (runtime.ContainerBinding, error)
	containerAttach func(context.Context, string, domain.Work, domain.ID) (management.ContainerAttachment, error)
	containerDetach func(context.Context, domain.Work, string) error
	// continuity, when set, is what the executors keep between attempts.
	continuity management.Continuity
	// probe, when set, runs the probes an admin asks for.
	probe func(context.Context, management.ProbeRun) (extension.ProbeResult, error)
	// keeper is that store as an extension keeps secrets in it.
	keeper management.SecretKeeper
	// signIns, when set, runs the sign-ins an admin asks for.
	signIns management.SignIns
	// keyring is the secret store's keyring, observed the records the
	// management server observes.
	keyring *memoryKeyring
	// vault is a writable secret provider serving fixture-vault, which a
	// config may name once a test registers the scheme.
	vault    *memoryVault
	observed *recordedObserver
	// gitUpstream, when set, is how the toolbelt's git transport reaches
	// repositories (a test's TLS server).
	gitUpstream http.RoundTripper
	// verifiers are the credential verifier types trusted issuers name,
	// as the running packages' declared verifiers are.
	verifiers map[string]management.Verifier
	// addresses are the packages that report delivery addresses.
	addresses map[string]management.AddressProvider
	// packages are the installed packages' names, which act for their own
	// kind of people (Host.Act), so no client credential may.
	packages map[string]bool
	// drain and stopIfQuiescent, when set, are the daemon's drain and its
	// stop on request.
	drain           management.DrainControl
	stopIfQuiescent func(context.Context, func(storage.Tx) error) (management.QuiescenceStop, error)
}

// takenBackup is a daemon always taking the same bundle.
type takenBackup struct{}

const takenBundle = "conduit-20261102T090000Z"

func (takenBackup) RequestBackup(context.Context) (management.Backup, bool, error) {
	return management.Backup{Bundle: takenBundle, State: management.BackupTaking, Destinations: []management.BackupDestination{}}, false, nil
}
func (b takenBackup) Backup(ctx context.Context, bundle string) (management.Backup, bool, error) {
	out, _, err := b.RequestBackup(ctx)
	return out, bundle == takenBundle, err
}

// harnessDrain is the daemon's drain as h.drain has it.
type harnessDrain struct{ h *managementHarness }

func (d harnessDrain) control() (management.DrainControl, error) {
	if d.h.drain == nil {
		return nil, errors.New("the harness has no drain")
	}
	return d.h.drain, nil
}
func (d harnessDrain) DrainStatus(ctx context.Context) (runtime.DrainStatus, error) {
	c, err := d.control()
	if err != nil {
		return runtime.DrainStatus{}, err
	}
	return c.DrainStatus(ctx)
}
func (d harnessDrain) BeginDrain(ctx context.Context, reason string) (runtime.DrainStatus, error) {
	c, err := d.control()
	if err != nil {
		return runtime.DrainStatus{}, err
	}
	return c.BeginDrain(ctx, reason)
}
func (d harnessDrain) EndDrain(ctx context.Context) (runtime.DrainStatus, error) {
	c, err := d.control()
	if err != nil {
		return runtime.DrainStatus{}, err
	}
	return c.EndDrain(ctx)
}

// harnessContinuity is the executors' continuity as h.continuity has it.
type harnessContinuity struct{ h *managementHarness }

func (c harnessContinuity) Continuity(ctx context.Context, executor string, work domain.ID, tail int64) ([]extension.LiveOutput, error) {
	if c.h.continuity == nil {
		return nil, management.ErrContinuityUnsupported
	}
	return c.h.continuity.Continuity(ctx, executor, work, tail)
}
func (c harnessContinuity) ClearContinuity(ctx context.Context, executor string, work domain.ID) error {
	if c.h.continuity == nil {
		return management.ErrContinuityUnsupported
	}
	return c.h.continuity.ClearContinuity(ctx, executor, work)
}

// upstreamFunc is a function as an http.RoundTripper.
type upstreamFunc func(*http.Request) (*http.Response, error)

func (f upstreamFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newManagementHarness(t testing.TB) *managementHarness {
	t.Helper()
	return newManagementHarnessWith(t, managementConfig, nil)
}

// newManagementHarnessWith starts the harness on cfg, with registry
// additions made by register (nil for none).
func newManagementHarnessWith(t testing.TB, cfg string, register func(*config.Registry)) *managementHarness {
	t.Helper()
	return newManagementHarnessServing(t, cfg, register, nil)
}

// newManagementHarnessServing is newManagementHarnessWith whose management
// API reads through wrap(store) (the store itself when wrap is nil).
func newManagementHarnessServing(t testing.TB, cfg string, register func(*config.Registry), wrap func(storage.Store) storage.Store) *managementHarness {
	t.Helper()
	return newHarness(t, cfg, register, wrap, true, nil)
}

// newHarness is newManagementHarnessServing whose daemon installs releases
// through h.releases, or with updates off (no Releases) unless releasing, and
// whose state is in on, or in a SQLite database of its own when on is nil.
func newHarness(t testing.TB, cfg string, register func(*config.Registry), wrap func(storage.Store) storage.Store, releasing bool, on storage.Store) *managementHarness {
	t.Helper()
	ctx := context.Background()
	state, err := os.MkdirTemp("/tmp", "oc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(state) })
	h := &managementHarness{t: t, state: state, clock: conformance.NewClock(), tokens: make(chan string, 8), sockets: map[string]string{}, secrets: make(chan map[string]string, 8),
		keyring: &memoryKeyring{values: map[string]string{}}, vault: &memoryVault{values: map[string]string{}}, observed: &recordedObserver{}, releases: &fakeReleases{latest: "1.0.0"}}
	h.lock, err = management.AcquireLock(state)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.lock.Close() })
	db := on
	if db == nil {
		own, err := sqlite.Open(ctx, filepath.Join(state, "conduit.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { own.Close() })
		db = own
	}
	h.store = db
	if err = os.MkdirAll(filepath.Join(state, "artifacts"), 0o700); err != nil {
		t.Fatal(err)
	}
	if h.artifacts, err = artifacts.Open(filepath.Join(state, "artifacts")); err != nil {
		t.Fatal(err)
	}
	h.executor = &schedulerExecutor{Caps: domain.Capabilities{Toolbelt: extension.ToolbeltCLI}}
	h.executor.OnRun = func(ctx context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		h.socketsMu.Lock()
		h.sockets[r.Context.ToolbeltToken] = r.Context.ToolbeltEndpoint
		h.socketsMu.Unlock()
		h.tokens <- r.Context.ToolbeltToken
		h.secrets <- r.Context.Secrets
		return &schedulerHandle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}}, nil
	}
	h.configPath = filepath.Join(state, "config", "config.json")
	if err = config.SaveAtomic(h.configPath, []byte(cfg)); err != nil {
		t.Fatal(err)
	}
	registry := config.Registry{Executors: map[string]extension.Executor{"fixture": h.executor}, Handlers: map[string]bool{"manual": true}}
	if register != nil {
		register(&registry)
	}
	h.configs, err = management.OpenConfig(ctx, db, h.clock.Now, registry, h.configPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	router, err := runtime.NewRouter(db, h.clock.Now, runtime.RouterOptions{Generation: "1", Handlers: map[string]extension.RouteHandler{"manual": routingHandlerFunc(routingDecision)}, Bindings: map[string]runtime.RouteBinding{"fixture": {Executor: h.executor, Capabilities: h.executor.Capabilities()}}})
	if err != nil {
		t.Fatal(err)
	}
	h.router = router
	h.belt, err = runtime.NewToolbelt(db, h.clock.Now, router, runtime.ToolbeltOptions{Authorize: h.configs.Authorize, Grant: h.configs.Grant(func() []string { return h.belt.EventTypes() }, nil)})
	if err != nil {
		t.Fatal(err)
	}
	if err = h.belt.Register(extension.Registration{Version: extension.ContractVersion, Name: "fixture", EventTypes: []string{"fixture.reported.v1"}}); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(state, "management.sock")
	h.endpoint = "unix://" + socket
	h.openEndpoints(func(id domain.ID) http.Handler { return h.server.ExecutionHandler(id) })
	serve := func(ctx context.Context, id domain.ID, token string) (string, string, error) {
		return h.endpoints.Serve(ctx, id, token)
	}
	h.scheduler, err = runtime.NewScheduler(db, h.clock.Now, router, runtime.SchedulerOptions{Owner: "daemon", Generation: "1", Executors: map[string]extension.Executor{"fixture": h.executor}, Toolbelt: h.belt, ToolbeltEndpoints: serve, Secrets: h.configs.Secrets(&config.Resolver{}),
		Sandbox: func(ctx context.Context, st runtime.AttemptState, r extension.ResourceBroker, pin func(extension.SandboxPlan) error) (extension.SandboxBroker, extension.ResourceBroker, error) {
			if h.sandbox == nil {
				return nil, r, nil
			}
			return h.sandbox(ctx, st, r, pin)
		},
		Container: func(ctx context.Context, st runtime.AttemptState, r extension.ResourceBroker, _ map[string]string, pin func(extension.ContainerPin) error) (runtime.ContainerBinding, error) {
			if h.container == nil {
				return runtime.ContainerBinding{}, nil
			}
			return h.container(ctx, st, r, pin)
		}})
	if err != nil {
		t.Fatal(err)
	}
	control, err := runtime.NewControl(db, h.clock.Now, router, h.scheduler, runtime.CausalLimits{})
	if err != nil {
		t.Fatal(err)
	}
	h.control = control
	var served storage.Store = db
	if wrap != nil {
		served = wrap(db)
	}
	secretsFile := filepath.Join(state, "config", "secrets.json")
	providers := func(scheme string) (extension.SecretProvider, string, bool) {
		return h.vault, "fixture", scheme == "fixture-vault"
	}
	cache := &config.SecretCache{Now: h.clock.Now}
	var releases management.Releases
	if releasing {
		releases = h.releases
	}
	secrets := &config.SecretStore{File: secretsFile, Keyring: h.keyring, Providers: providers, Cache: cache, Owner: func(ctx context.Context) (string, error) {
		return management.SecretStoreOwner(ctx, served, h.clock.Now)
	}}
	resolver := &config.Resolver{SecretsFile: secretsFile, Keyring: h.keyring, LookupEnv: func(string) (string, bool) { return "", false }, Providers: providers, Cache: cache, Stored: func(ctx context.Context, name string) (string, error) {
		return management.StoredReference(ctx, served, h.clock.Now(), name)
	}}
	h.keeper = management.SecretKeeper{Store: served, Secrets: secrets, Resolver: resolver, Now: h.clock.Now, Settings: func() config.SecretStoreSettings { return config.SecretStoreSettings{} }}
	h.refusals = management.NewRefusalAudit(h.clock.Now)
	server, err := management.NewServer(management.Options{Refusals: h.refusals, Releases: releases, Store: served, Artifacts: h.artifacts, Now: h.clock.Now, Control: control, Toolbelt: h.belt, Config: h.configs, Version: harnessVersion, InstanceID: "instance-1",
		Git: management.NewGitTransport(upstreamFunc(func(r *http.Request) (*http.Response, error) {
			if h.gitUpstream == nil {
				return nil, errors.New("no git upstream")
			}
			return h.gitUpstream.RoundTrip(r)
		}), h.clock.Now),
		Secrets:  secrets,
		Resolver: resolver,
		Observer: h.observed,
		Unexplained: func(x management.Unexplained) {
			h.unexplainedMu.Lock()
			defer h.unexplainedMu.Unlock()
			h.unexplained = append(h.unexplained, x)
		},
		Continuity: harnessContinuity{h}, Eraser: harnessEraser{h},
		ConfigCandidate: func(_ context.Context, w domain.Work) (management.ConfigCandidate, error) {
			if h.candidate == nil {
				return management.ConfigCandidate{}, storage.ErrNotFound
			}
			return h.candidate(w), nil
		},
		Verifiers: func(typ string) (management.Verifier, bool) {
			v, ok := h.verifiers[typ]
			return v, ok
		},
		Actions:       func(context.Context, domain.ID) map[string]extension.ActionProvider { return h.actions },
		Addresses:     func() map[string]management.AddressProvider { return h.addresses },
		ExtensionKind: func(kind string) bool { return h.packages[kind] },
		Attach: func(ctx context.Context, executor string, w domain.Work) (management.AttachSpec, error) {
			if h.attach == nil {
				return management.AttachSpec{}, management.ErrAttachUnsupported
			}
			return h.attach(ctx, executor, w)
		},
		ContainerAttach: func(ctx context.Context, executor string, w domain.Work, x domain.ID) (management.ContainerAttachment, error) {
			if h.containerAttach == nil {
				return management.ContainerAttachment{}, management.ErrAttachUnsupported
			}
			return h.containerAttach(ctx, executor, w, x)
		},
		ContainerDetach: func(ctx context.Context, w domain.Work, ref string) error {
			if h.containerDetach == nil {
				return management.ErrAttachUnsupported
			}
			return h.containerDetach(ctx, w, ref)
		},
		Probe: func(ctx context.Context, r management.ProbeRun) (extension.ProbeResult, error) {
			if h.probe == nil {
				return extension.ProbeResult{}, storage.ErrNotFound
			}
			return h.probe(ctx, r)
		},
		SignIns:       harnessSignIns{h},
		StartTerminal: bootstrap.StartTerminal,
		Drain:         harnessDrain{h},
		Backups:       takenBackup{},
		StopIfQuiescent: func(ctx context.Context, inTx func(storage.Tx) error) (management.QuiescenceStop, error) {
			if h.stopIfQuiescent == nil {
				return management.QuiescenceStop{}, errors.New("the harness doesn't stop")
			}
			return h.stopIfQuiescent(ctx, inTx)
		},
		ProviderTimeout: func(p string) <-chan time.Time {
			if h.providerTimeout != nil {
				return h.providerTimeout(p)
			}
			return nil
		},
		ViewDeadline: func() <-chan time.Time {
			if h.viewDeadline != nil {
				return h.viewDeadline()
			}
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	if err = management.BootstrapOperator(ctx, db, h.clock.Now, filepath.Join(state, "private", "operator.token")); err != nil {
		t.Fatal(err)
	}
	listener, err := management.Listen(h.lock, socket)
	if err != nil {
		t.Fatal(err)
	}
	h.server = server
	srv := &http.Server{Handler: server, ReadHeaderTimeout: 5 * time.Second}
	go srv.Serve(listener)
	t.Cleanup(func() { srv.Close() })
	return h
}

// openEndpoints (re)opens the per-execution endpoints, as a daemon start does.
func (h *managementHarness) openEndpoints(handler func(domain.ID) http.Handler) {
	h.t.Helper()
	e, err := management.NewEndpoints(h.lock, h.state, "", handler)
	if err != nil {
		h.t.Fatal(err)
	}
	h.endpoints = e
	h.t.Cleanup(func() { e.Shutdown(context.Background()) })
}

func (h *managementHarness) cli(args ...string) (string, string, int) {
	var out, errOut bytes.Buffer
	env := map[string]string{"OPEN_CONDUIT_DATA_DIR": h.state, "HOME": h.state}
	code := cli.RunOperator("test", "abc", args, cli.Env{Getenv: func(k string) string { return env[k] }, Cwd: h.state}, &out, &errOut)
	return out.String(), errOut.String(), code
}
func (h *managementHarness) mustCLI(v any, args ...string) {
	h.t.Helper()
	out, errOut, code := h.cli(args...)
	if code != 0 {
		h.t.Fatalf("%v: exit %d: %s", args, code, errOut)
	}
	if v != nil {
		if err := json.Unmarshal([]byte(out), v); err != nil {
			h.t.Fatalf("%v: %v: %s", args, err, out)
		}
	}
}

// execClient dials the toolbelt socket the execution holding issued was
// given, with token (issued itself, or another token for that execution).
func (h *managementHarness) execClient(issued, token string) *client.Client {
	h.socketsMu.Lock()
	endpoint := h.sockets[issued]
	h.socketsMu.Unlock()
	if endpoint == "" || endpoint == h.endpoint {
		h.t.Fatalf("execution token was not handed its own toolbelt socket: %q", endpoint)
	}
	c, err := client.New(endpoint, token)
	if err != nil {
		h.t.Fatal(err)
	}
	return c
}

func (h *managementHarness) operatorClient() *client.Client {
	f, err := client.ReadTokenFile(filepath.Join(h.state, "private", "operator.token"))
	if err != nil {
		h.t.Fatal(err)
	}
	c, err := client.New(h.endpoint, f.Token)
	if err != nil {
		h.t.Fatal(err)
	}
	return c
}

func TestManagementSocketAndLock(t *testing.T) {
	h := newManagementHarness(t)
	info, err := os.Stat(filepath.Join(h.state, "management.sock"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("socket permissions: %v %v", info.Mode(), err)
	}
	if _, err = management.AcquireLock(h.state); err == nil {
		t.Fatal("second instance acquired the state lock")
	}
	open, err := os.MkdirTemp("/tmp", "oc-open-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(open)
	if err = os.Chmod(open, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err = management.AcquireLock(open); err == nil {
		t.Fatal("world-readable state directory accepted")
	}
	if err = management.BootstrapOperator(context.Background(), h.store, h.clock.Now, filepath.Join(h.state, "private", "operator.token")); !errors.Is(err, management.ErrCredentialExists) {
		t.Fatalf("bootstrap replaced credential: %v", err)
	}
	tokenInfo, _ := os.Stat(filepath.Join(h.state, "private", "operator.token"))
	if tokenInfo.Mode().Perm() != 0o600 {
		t.Fatalf("token file mode %v", tokenInfo.Mode())
	}
}

// TestManagementOperatorWorkflow drives a causal chain and work control using
// only the CLI/client against a real Unix socket server.
func TestManagementOperatorWorkflow(t *testing.T) {
	h := newManagementHarness(t)
	ctx := context.Background()
	var health client.Health
	h.mustCLI(&health, "health")
	if health.State != "ready" || health.ConfigGeneration != "1" {
		t.Fatalf("health: %+v", health)
	}
	// Manual trigger enters the event stream and routes to Work.
	var root client.Event
	h.mustCLI(&root, "events", "emit", "--scope-id", "ops", "--type", "operator.requested", "--delivery-id", "d1", "--schema", "fixture.v1", "--data", `{"n":1}`, "--key", "k1")
	if root.Source != "core.manual" || root.CausationID != "" || !root.Routed {
		t.Fatalf("manual event: %+v", root)
	}
	var dup client.Event
	h.mustCLI(&dup, "events", "emit", "--scope-id", "ops", "--type", "operator.requested", "--delivery-id", "d1", "--schema", "fixture.v1", "--data", `{"n":1}`, "--key", "k1")
	if dup.ID != root.ID || dup.Sequence != root.Sequence {
		t.Fatal("idempotent replay changed result")
	}
	if _, errOut, code := h.cli("events", "emit", "--scope-id", "ops", "--type", "operator.requested", "--delivery-id", "d2", "--key", "k1"); code != 1 || !strings.Contains(errOut, "idempotency_conflict") {
		t.Fatalf("changed request with reused key: %d %s", code, errOut)
	}
	workID := root.RoutedWorkID
	attempt, err := h.scheduler.Start(ctx, domain.ID(workID))
	if err != nil {
		t.Fatal(err)
	}
	token := <-h.tokens
	secrets := <-h.secrets
	if len(secrets) != 1 || secrets["api"] != "super-secret-value" {
		t.Fatalf("executor did not receive exactly its binding secrets: %d", len(secrets))
	}
	// The management socket is operator-only: an execution token reaches
	// neither its reads nor the toolbelt there.
	onManagement, err := client.New(h.endpoint, token)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = onManagement.Health(ctx); !isStatus(err, 403) {
		t.Fatalf("execution token read management: %v", err)
	}
	var refused *client.Error
	if _, err = onManagement.ToolbeltCall(ctx, client.ToolCall{Operation: "read_context"}); !errors.As(err, &refused) || refused.Status != 403 || refused.Code != "wrong_credential_class" {
		t.Fatalf("execution token reached the toolbelt on management.sock: %v", err)
	}
	// It is served on its execution's own toolbelt socket.
	exec := h.execClient(token, token)
	if _, err = exec.ToolbeltCall(ctx, client.ToolCall{Operation: "read_context"}); err != nil {
		t.Fatalf("execution token on its own toolbelt socket: %v", err)
	}
	// An extension operation's input may carry a file inline, so the
	// toolbelt call takes more than the 1 MiB other mutations do, up to
	// what a protocol message carries to the operation (#1046): a padded
	// input past 1 MiB is read, and refused as an operation nobody serves;
	// one past the bound is 413. A built-in's input becomes durable state,
	// so an emit past 1 MiB is still 413.
	padded := func(n int) json.RawMessage {
		return json.RawMessage(`{"pad":"` + strings.Repeat("a", n) + `"}`)
	}
	if _, err = exec.ToolbeltCall(ctx, client.ToolCall{Operation: "fixture.unserved", Input: padded(4 << 20)}); err == nil || isStatus(err, 413) {
		t.Fatalf("a 4 MiB extension operation input: %v", err)
	}
	if _, err = exec.ToolbeltCall(ctx, client.ToolCall{Operation: "fixture.unserved", Input: padded(protocol.MaxOperationInputBytes)}); !isStatus(err, 413) {
		t.Fatalf("an extension operation input over the bound: %v", err)
	}
	big := json.RawMessage(`{"type":"fixture.reported.v1","delivery_id":"big","data":{"schema":"fixture.v1","data":{"pad":"` + strings.Repeat("a", 2<<20) + `"}}}`)
	if _, err = exec.ToolbeltCall(ctx, client.ToolCall{Operation: "emit", Input: big}); !isStatus(err, 413) {
		t.Fatalf("a 2 MiB emit: %v", err)
	}
	// Credential classes are separated in both directions.
	if _, err = h.operatorClient().ToolbeltCall(ctx, client.ToolCall{Operation: "read_context"}); !isStatus(err, 403) {
		t.Fatalf("operator masqueraded as execution: %v", err)
	}
	emitted, err := exec.ToolbeltCall(ctx, client.ToolCall{Operation: "emit", RequestID: "r1", Input: json.RawMessage(`{"type":"fixture.reported.v1","delivery_id":"report-1","data":{"schema":"fixture.v1","data":{"ok":true}}}`)})
	if err != nil || emitted.Event == nil {
		t.Fatalf("toolbelt emit: %v", err)
	}
	// The host routes accepted execution emissions like any other event.
	if err = h.router.Route(ctx, domain.ID(emitted.Event.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err = exec.ToolbeltCall(ctx, client.ToolCall{Operation: "emit", Input: json.RawMessage(`{"type":"undeclared.v1","delivery_id":"x"}`)}); !isStatus(err, 403) {
		t.Fatalf("undeclared emit: %v", err)
	}
	if _, err = exec.ToolbeltCall(ctx, client.ToolCall{Operation: "read_context", WorkID: "other"}); !isStatus(err, 403) {
		t.Fatalf("cross-work assertion: %v", err)
	}
	var chain []client.Event
	h.mustCLI(&chain, "events", "chain", emitted.Event.ID)
	if len(chain) != 2 || chain[0].ID != emitted.Event.ID || chain[1].ID != root.ID || chain[0].ExecutionID != string(attempt.Lease.ExecutionID) {
		t.Fatalf("causal chain: %+v", chain)
	}
	var events client.Page[client.Event]
	h.mustCLI(&events, "events", "list", "--json", "--work-id", workID)
	if len(events.Items) != 2 {
		t.Fatalf("events by work: %d", len(events.Items))
	}
	// Operator cancels the execution; the work is held until manual retry.
	var x client.Execution
	h.mustCLI(&x, "executions", "get", string(attempt.Lease.ExecutionID))
	if _, errOut, code := h.cli("executions", "cancel", x.ID, "--revision", "999", "--key", "c0"); code != 1 || !strings.Contains(errOut, "revision_conflict") {
		t.Fatalf("stale revision: %s", errOut)
	}
	var cancelled client.ControlResult
	h.mustCLI(&cancelled, "executions", "cancel", x.ID, "--revision", x.Revision, "--reason", "operator", "--key", "c1")
	var again client.ControlResult
	h.mustCLI(&again, "executions", "cancel", x.ID, "--revision", x.Revision, "--reason", "operator", "--key", "c1")
	if again != cancelled || cancelled.EventID == "" {
		t.Fatalf("response-loss replay differs: %+v %+v", cancelled, again)
	}
	if _, err = exec.ToolbeltCall(ctx, client.ToolCall{Operation: "read_context"}); !isStatus(err, 403) {
		t.Fatalf("cancelled execution kept authority: %v", err)
	}
	if _, err = h.scheduler.Start(ctx, domain.ID(workID)); err == nil {
		t.Fatal("operator-cancelled work scheduled without manual retry")
	}
	var w client.Work
	h.mustCLI(&w, "work", "get", workID)
	if w.State != "ready" {
		t.Fatalf("work after execution cancel: %s", w.State)
	}
	var retried client.ControlResult
	h.mustCLI(&retried, "work", "retry", workID, "--revision", w.Revision, "--key", "r1")
	// Physical stop evidence is trusted host input, never implied by cancel.
	if _, err = h.scheduler.Start(ctx, domain.ID(workID)); !errors.Is(err, runtime.ErrResourceHeld) {
		t.Fatalf("unconfirmed stop released resources: %v", err)
	}
	if err = h.scheduler.ConfirmStopped(ctx, attempt.Lease.ExecutionID, attempt.Lease.Epoch); err != nil {
		t.Fatal(err)
	}
	second, err := h.scheduler.Start(ctx, domain.ID(workID))
	if err != nil {
		t.Fatalf("manual retry did not release hold: %v", err)
	}
	found := false
	for _, in := range second.Request.Inputs {
		found = found || in.ID == domain.ID(retried.EventID)
	}
	if !found {
		t.Fatalf("retry event not in attempt inputs: %+v", second.Request.Inputs)
	}
	<-h.tokens
	<-h.secrets
	// Artifact/log access through the authenticated stream.
	writer, err := h.artifacts.Create(ctx, "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	writer.Write([]byte("hello log output"))
	ref, err := writer.Commit(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = h.scheduler.Complete(ctx, second.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeFailed, Summary: "boom"}, Artifacts: []domain.ArtifactRef{ref}}); err != nil {
		t.Fatal(err)
	}
	out, errOut, code := h.cli("artifacts", "cat", ref.ID, "--range", "bytes=6-8")
	if code != 0 || out != "log" {
		t.Fatalf("artifact range: %q %s", out, errOut)
	}
	// Work cancellation terminalizes through a control event.
	h.mustCLI(&w, "work", "get", workID)
	var workCancel client.ControlResult
	h.mustCLI(&workCancel, "work", "cancel", workID, "--revision", w.Revision, "--key", "wc")
	h.mustCLI(&w, "work", "get", workID)
	if w.State != "cancelled" {
		t.Fatalf("work cancel: %s", w.State)
	}
	var executions client.Page[client.Execution]
	h.mustCLI(&executions, "executions", "list", "--json", "--work-id", workID)
	if len(executions.Items) != 2 {
		t.Fatalf("executions: %d", len(executions.Items))
	}
	for _, args := range [][]string{{"executions", "list", "--json"}, {"events", "list", "--json"}, {"scopes", "list", "--json"}, {"work", "list", "--json"}, {"waits", "list", "--json"}} {
		out, _, _ := h.cli(args...)
		if strings.Contains(out, "super-secret") || strings.Contains(out, "printf") || strings.Contains(out, token) {
			t.Fatalf("%v leaked a secret, reference or token", args)
		}
	}
	// Plaintext secrets and tokens are absent from coordination storage.
	if err = h.store.Transact(ctx, storage.Guard{Now: h.clock.Now()}, func(tx storage.Tx) error {
		for _, ns := range []string{"core.toolbelt.tokens", "core.scheduler.attempts", "core.management.idempotency", "core.management.auth"} {
			rows, e := tx.List(ns, "")
			if e != nil {
				return e
			}
			for _, row := range rows {
				if strings.Contains(string(row.Value), "super-secret") || strings.Contains(string(row.Value), token) {
					t.Fatalf("plaintext persisted in %s", ns)
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func isStatus(err error, status int) bool {
	var api *client.Error
	return errors.As(err, &api) && api.Status == status
}

func TestManagementAuthRotationRevocationAndLease(t *testing.T) {
	h := newManagementHarness(t)
	ctx := context.Background()
	old := h.operatorClient()
	if _, err := old.Health(ctx); err != nil {
		t.Fatal(err)
	}
	if _, errOut, code := h.cli("auth", "rotate"); code != 0 {
		t.Fatal(errOut)
	}
	if _, err := old.Health(ctx); !isStatus(err, 401) {
		t.Fatalf("rotated token still valid: %v", err)
	}
	fresh := h.operatorClient()
	if _, err := fresh.Health(ctx); err != nil {
		t.Fatal(err)
	}
	bad, _ := client.New(h.endpoint, "not-a-token")
	if _, err := bad.Health(ctx); !isStatus(err, 401) {
		t.Fatalf("unknown token: %v", err)
	}
	// Execution token revocation by ID and lease expiry.
	var root client.Event
	h.mustCLI(&root, "events", "emit", "--scope-id", "ops", "--type", "operator.requested", "--delivery-id", "lease")
	attempt, err := h.scheduler.Start(ctx, domain.ID(root.RoutedWorkID))
	if err != nil {
		t.Fatal(err)
	}
	token := <-h.tokens
	<-h.secrets
	exec := h.execClient(token, token)
	if _, err = exec.ToolbeltCall(ctx, client.ToolCall{Operation: "read_context"}); err != nil {
		t.Fatal(err)
	}
	// The execution is still running, so the refusal says recovery will
	// restore its authority and the call can be made again.
	h.clock.Advance(2 * time.Minute)
	var api *client.Error
	if _, err = exec.ToolbeltCall(ctx, client.ToolCall{Operation: "read_context"}); !errors.As(err, &api) || api.Status != 503 || api.Code != "authority_recovering" {
		t.Fatalf("expired lease accepted, or not refused as recovering: %v", err)
	}
	recovered, err := h.scheduler.Recover(ctx, attempt.Lease.ExecutionID)
	if err != nil && !errors.Is(err, extension.ErrNotAdoptable) {
		t.Fatal(err)
	}
	_ = recovered
	id, fresher, err := h.belt.IssueWithID(ctx, extension.Authority{ScopeID: "ops", WorkID: domain.ID(root.RoutedWorkID), ExecutionID: attempt.Lease.ExecutionID, Lease: domain.LeaseRef{}, ExpiresAt: h.clock.Now().Add(time.Minute)})
	if err == nil {
		t.Fatalf("token issued for stale lease: %s %s", id, fresher)
	}
	// Revoke a live execution token through the management API.
	var second client.Event
	h.mustCLI(&second, "events", "emit", "--scope-id", "ops", "--type", "operator.requested", "--delivery-id", "revoke")
	a2, err := h.scheduler.Start(ctx, domain.ID(second.RoutedWorkID))
	if err != nil {
		t.Fatal(err)
	}
	a2Token := <-h.tokens
	<-h.secrets
	id, live, err := h.belt.IssueWithID(ctx, extension.Authority{ScopeID: "ops", WorkID: domain.ID(second.RoutedWorkID), ExecutionID: a2.Lease.ExecutionID, Lease: a2.Lease, ExpiresAt: h.clock.Now().Add(time.Minute), Operations: []string{"read_context"}})
	if err != nil {
		t.Fatal(err)
	}
	liveClient := h.execClient(a2Token, live)
	if _, err = liveClient.ToolbeltCall(ctx, client.ToolCall{Operation: "read_context"}); err != nil {
		t.Fatal(err)
	}
	var revoked client.Revocation
	h.mustCLI(&revoked, "auth", "revoke", id, "--key", "rv")
	if _, err = liveClient.ToolbeltCall(ctx, client.ToolCall{Operation: "read_context"}); err == nil {
		t.Fatal("revoked execution token accepted")
	}
}

func TestManagementConfigReloadAndRedaction(t *testing.T) {
	h := newManagementHarness(t)
	ctx := context.Background()
	write := func(name, body string) string {
		p := filepath.Join(h.state, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	var validation client.ConfigValidation
	h.mustCLI(&validation, "config", "validate", write("same.json", managementConfig))
	var scope client.Scope
	h.mustCLI(&scope, "scopes", "get", "ops")
	for _, leaked := range []string{string(validation.Config), string(scope.Config), scope.SecretRefs["api"]} {
		for _, needle := range []string{"printf", "super-secret", "cmd:", "env:", "SECRET_FIXTURE"} {
			if strings.Contains(leaked, needle) {
				t.Fatalf("secret reference leaked: %s", needle)
			}
		}
	}
	// Invalid edit: diagnostics, last good generation stays active.
	invalid := strings.Replace(managementConfig, `"active_policy": "queue"`, `"active_policy": "inject"`, 1)
	_, errOut, code := h.cli("config", "apply", write("bad.json", invalid), "--generation", "1")
	if code != 1 || !strings.Contains(errOut, "unsupported_policy") || strings.Contains(errOut, "printf") {
		t.Fatalf("invalid config: %d %s", code, errOut)
	}
	if _, gen := h.configs.Current(); gen != 1 {
		t.Fatalf("generation moved on invalid apply: %d", gen)
	}
	narrowed := strings.Replace(managementConfig, `"operations": ["emit", "read_context", "declare_outcome", "create_work", "wait"], "secret_names"`, `"operations": ["emit", "declare_outcome", "create_work", "wait"], "secret_names"`, 1)
	if narrowed == managementConfig {
		t.Fatal("fixture replace failed")
	}
	// A live token loses a revoked operation immediately after reload.
	var root client.Event
	h.mustCLI(&root, "events", "emit", "--scope-id", "ops", "--type", "operator.requested", "--delivery-id", "reload")
	if _, err := h.scheduler.Start(ctx, domain.ID(root.RoutedWorkID)); err != nil {
		t.Fatal(err)
	}
	reloadToken := <-h.tokens
	exec := h.execClient(reloadToken, reloadToken)
	<-h.secrets
	if _, err := exec.ToolbeltCall(ctx, client.ToolCall{Operation: "read_context"}); err != nil {
		t.Fatal(err)
	}
	if _, errOut, code = h.cli("config", "apply", write("stale.json", narrowed), "--generation", "0"); code != 1 || !strings.Contains(errOut, "generation_conflict") {
		t.Fatalf("stale generation: %s", errOut)
	}
	// Without --generation, apply reads the current generation itself.
	var applied client.ConfigApplied
	h.mustCLI(&applied, "config", "apply", write("narrow.json", narrowed), "--key", "apply-1")
	if applied.Generation != "2" {
		t.Fatalf("generation %s", applied.Generation)
	}
	if _, err := exec.ToolbeltCall(ctx, client.ToolCall{Operation: "read_context"}); !isStatus(err, 403) {
		t.Fatalf("narrowed operation still authorized: %v", err)
	}
	// config apply sends the file's text, which is saved as written.
	saved, _ := os.ReadFile(h.configPath)
	backup, _ := os.ReadFile(h.configPath + ".last-good")
	if string(saved) != narrowed || string(backup) != managementConfig {
		t.Fatalf("atomic save/last-good backup mismatch:\n%s\n---\n%s", saved, backup)
	}
	// Restart: a disk edit alone never changes the committed generation.
	if err := config.SaveAtomic(h.configPath, []byte(invalid)); err != nil {
		t.Fatal(err)
	}
	registry := config.Registry{Executors: map[string]extension.Executor{"fixture": h.executor}, Handlers: map[string]bool{"manual": true}}
	reopened, err := management.OpenConfig(ctx, h.store, h.clock.Now, registry, h.configPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	if snap, gen := reopened.Current(); gen != 2 || string(snap.Normalized) == "" {
		t.Fatalf("restart generation %d", gen)
	}
	if err = reopened.Authorize(ctx, runtime.AuthorityCheck{ScopeID: "ops", Binding: "run", Operation: "read_context"}); err == nil {
		t.Fatal("restart restored a revoked grant")
	}
}

// A stored generation that an upgrade stopped validating (it names an
// operation no longer registered) is replaced by a valid config file at start,
// and the error names the operation while the file is still stale.
func TestManagementAdoptsFileOverInvalidStoredGeneration(t *testing.T) {
	ctx := context.Background()
	clock := conformance.NewClock()
	state := t.TempDir()
	db, err := sqlite.Open(ctx, filepath.Join(state, "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	path := filepath.Join(state, "config.json")
	withOld := strings.Replace(managementConfig, `"operations": ["emit", "read_context", "declare_outcome", "create_work", "wait"], "read_scopes"`, `"operations": ["emit", "read_context", "declare_outcome", "create_work", "wait", "ext.removed"], "read_scopes"`, 1)
	if withOld == managementConfig {
		t.Fatal("fixture replace failed")
	}
	if err = config.SaveAtomic(path, []byte(withOld)); err != nil {
		t.Fatal(err)
	}
	executors := map[string]extension.Executor{"fixture": &schedulerExecutor{Caps: domain.Capabilities{Toolbelt: extension.ToolbeltCLI}}}
	older := config.Registry{Executors: executors, Handlers: map[string]bool{"manual": true}, Operations: []string{"ext.removed"}}
	if _, err = management.OpenConfig(ctx, db, clock.Now, older, path, nil); err != nil {
		t.Fatal(err)
	}
	upgraded := config.Registry{Executors: executors, Handlers: map[string]bool{"manual": true}}
	if _, err = management.OpenConfig(ctx, db, clock.Now, upgraded, path, nil); err == nil || !strings.Contains(err.Error(), "ext.removed") || !strings.Contains(err.Error(), "stored generation 1") {
		t.Fatalf("stale file: %v", err)
	}
	if err = config.SaveAtomic(path, []byte(managementConfig)); err != nil {
		t.Fatal(err)
	}
	adopted, err := management.OpenConfig(ctx, db, clock.Now, upgraded, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, gen := adopted.Current(); gen != 2 || adopted.Adopted == nil || adopted.Adopted.Stored != 1 {
		t.Fatalf("adopted generation %d %+v", gen, adopted.Adopted)
	}
	reopened, err := management.OpenConfig(ctx, db, clock.Now, upgraded, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, gen := reopened.Current(); gen != 2 || reopened.Adopted != nil {
		t.Fatalf("restart after adoption: generation %d %+v", gen, reopened.Adopted)
	}
}

// On shared state the same generation and a valid file don't adopt: this host
// may only be missing what the others have. Only naming the generation does,
// and that is audited. The unshared OpenConfig above is the control.
func TestManagementHeldConfigAdoptsOnlyWhenNamed(t *testing.T) {
	ctx := context.Background()
	clock := conformance.NewClock()
	state := t.TempDir()
	db, err := sqlite.Open(ctx, filepath.Join(state, "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	path := filepath.Join(state, "config.json")
	withOld := strings.Replace(managementConfig, `"operations": ["emit", "read_context", "declare_outcome", "create_work", "wait"], "read_scopes"`, `"operations": ["emit", "read_context", "declare_outcome", "create_work", "wait", "ext.removed"], "read_scopes"`, 1)
	if withOld == managementConfig {
		t.Fatal("fixture replace failed")
	}
	if err = config.SaveAtomic(path, []byte(withOld)); err != nil {
		t.Fatal(err)
	}
	executors := map[string]extension.Executor{"fixture": &schedulerExecutor{Caps: domain.Capabilities{Toolbelt: extension.ToolbeltCLI}}}
	having := config.Registry{Executors: executors, Handlers: map[string]bool{"manual": true}, Operations: []string{"ext.removed"}}
	if _, err = management.OpenHeldConfig(ctx, db, clock.Now, having, path, nil, 0, nil); err != nil {
		t.Fatal(err)
	}
	if err = config.SaveAtomic(path, []byte(managementConfig)); err != nil {
		t.Fatal(err)
	}
	lacking := config.Registry{Executors: executors, Handlers: map[string]bool{"manual": true}}
	for _, accept := range []uint64{0, 2} {
		_, err = management.OpenHeldConfig(ctx, db, clock.Now, lacking, path, nil, accept, nil)
		if !errors.Is(err, management.ErrStoredConfigRefused) || !strings.Contains(err.Error(), "ext.removed") || !strings.Contains(err.Error(), "--adopt-config 1") {
			t.Fatalf("accepting %d: %v", accept, err)
		}
		if generation, _, err := management.StoredGeneration(ctx, db, clock.Now); err != nil || generation != 1 {
			t.Fatalf("accepting %d left generation %d: %v", accept, generation, err)
		}
	}
	// Under the lease too, a package that is here but refused isn't "missing".
	_, err = management.OpenHeldConfig(ctx, db, clock.Now, lacking, path, nil, 0, []string{"widgets: untrusted_package"})
	if !errors.Is(err, management.ErrStoredConfigRefused) || !strings.Contains(err.Error(), "widgets: untrusted_package") || strings.Contains(err.Error(), "--adopt-config") {
		t.Fatalf("a refused package: %v", err)
	}
	adopted, err := management.OpenHeldConfig(ctx, db, clock.Now, lacking, path, nil, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, gen := adopted.Current(); gen != 2 || adopted.Adopted == nil {
		t.Fatalf("adopted generation %d %+v", gen, adopted.Adopted)
	}
	var records []domain.AuditRecord
	if err = db.Transact(ctx, storage.Guard{Now: clock.Now()}, func(tx storage.Tx) error {
		var err error
		records, err = tx.AuditRecords(0, 0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(records, func(r domain.AuditRecord) bool {
		return r.Action == management.AuditActionConfigAdopted && r.Detail["replaced_generation"] == "1" && r.Detail["generation"] == "2"
	}) {
		t.Fatalf("no audit of the adoption: %+v", records)
	}
}

func TestManagementPaginationAndRequestValidation(t *testing.T) {
	h := newManagementHarness(t)
	ctx := context.Background()
	c := h.operatorClient()
	for _, d := range []string{"p1", "p2", "p3", "p4", "p5"} {
		if _, err := c.SubmitEvent(ctx, client.EventRequest{ScopeID: "ops", Type: "operator.requested", DeliveryID: d}, "key-"+d); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]bool{}
	cursor := ""
	pages := 0
	for {
		q := map[string][]string{"limit": {"2"}, "type": {"operator.requested"}}
		if cursor != "" {
			q["cursor"] = []string{cursor}
		}
		page, err := c.Events(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		for _, e := range page.Items {
			if seen[e.ID] {
				t.Fatal("duplicate across pages")
			}
			seen[e.ID] = true
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
		// A new item after traversal start is outside the captured bound.
		if pages == 1 {
			if _, err = c.SubmitEvent(ctx, client.EventRequest{ScopeID: "ops", Type: "operator.requested", DeliveryID: "late"}, "key-late"); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(seen) != 5 || pages != 3 {
		t.Fatalf("pagination saw %d items over %d pages", len(seen), pages)
	}
	if _, err := c.Events(ctx, map[string][]string{"cursor": {cursor + "x"}}); !isStatus(err, 400) {
		t.Fatalf("tampered cursor: %v", err)
	}
	if _, err := c.Events(ctx, map[string][]string{"bogus": {"1"}}); !isStatus(err, 400) {
		t.Fatalf("unknown filter: %v", err)
	}
	work, err := c.Works(ctx, map[string][]string{"limit": {"2"}})
	if err != nil || len(work.Items) != 2 || work.NextCursor == "" {
		t.Fatalf("work pagination: %v", err)
	}
	if _, err = c.Works(ctx, map[string][]string{"cursor": {work.NextCursor}, "state": {"ready"}}); !isStatus(err, 400) {
		t.Fatalf("cursor reused with different filters: %v", err)
	}
	// Strict request validation.
	raw := func(body, key, contentType string) int {
		f, _ := client.ReadTokenFile(filepath.Join(h.state, "private", "operator.token"))
		tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", strings.TrimPrefix(h.endpoint, "unix://"))
		}}
		req, _ := http.NewRequest("POST", "http://localhost/v1/events", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+f.Token)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		resp, err := (&http.Client{Transport: tr}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	valid := `{"scope_id":"ops","type":"operator.requested","delivery_id":"v"}`
	if s := raw(valid, "", "application/json"); s != 400 {
		t.Fatalf("missing idempotency key: %d", s)
	}
	if s := raw(valid, "k", "text/plain"); s != 415 {
		t.Fatalf("media type: %d", s)
	}
	if s := raw(`{"scope_id":"ops","scope_id":"ops","type":"operator.requested","delivery_id":"v"}`, "k2", "application/json"); s != 400 {
		t.Fatalf("duplicate key: %d", s)
	}
	if s := raw(`{"scope_id":"ops","type":"operator.requested","delivery_id":"v","extra":1}`, "k3", "application/json"); s != 400 {
		t.Fatalf("unknown field: %d", s)
	}
	if s := raw(`{"scope_id":"ops","type":"x","delivery_id":"`+strings.Repeat("a", 1<<20)+`"}`, "k4", "application/json"); s != 413 {
		t.Fatalf("body limit: %d", s)
	}
	if s := raw(`{"scope_id":"ops","type":"core.forged","delivery_id":"v"}`, "k5", "application/json"); s != 422 {
		t.Fatalf("forged core family: %d", s)
	}
}

// TestManagementDeclaredWaitAndOperatorWake parks via the HTTP toolbelt and
// wakes through the operator wake endpoint, which only accepts ordinary events.
func TestManagementDeclaredWaitAndOperatorWake(t *testing.T) {
	h := newManagementHarness(t)
	ctx := context.Background()
	c := h.operatorClient()
	key := &client.Key{Source: "ops", ExternalID: "thread-1"}
	root, err := c.SubmitEvent(ctx, client.EventRequest{ScopeID: "ops", Type: "operator.requested", DeliveryID: "thread", CorrelationKey: key}, "wake-root")
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := h.scheduler.Start(ctx, domain.ID(root.RoutedWorkID))
	if err != nil {
		t.Fatal(err)
	}
	waitToken := <-h.tokens
	exec := h.execClient(waitToken, waitToken)
	<-h.secrets
	declared, err := exec.ToolbeltCall(ctx, client.ToolCall{Operation: "wait", Input: json.RawMessage(`{"match":{"keys":[{"source":"ops","external_id":"thread-1"}],"types":["operator.reply"]},"timeout_seconds":3600}`)})
	if err != nil || declared.Wait == nil || declared.Wait.TimeoutTimerID == "" {
		t.Fatalf("declared wait: %v", err)
	}
	if _, err = exec.ToolbeltCall(ctx, client.ToolCall{Operation: "read_context"}); !isStatus(err, 403) {
		t.Fatalf("authority survived wait: %v", err)
	}
	if err = h.scheduler.Complete(ctx, attempt.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}); err != nil {
		t.Fatal(err)
	}
	var waits client.Page[client.Wait]
	h.mustCLI(&waits, "waits", "list", "--json", "--work-id", root.RoutedWorkID, "--state", "active")
	if len(waits.Items) != 1 || waits.Items[0].ID != declared.Wait.ID {
		t.Fatalf("active waits: %+v", waits.Items)
	}
	var w client.Work
	h.mustCLI(&w, "work", "get", root.RoutedWorkID)
	if w.State != "waiting" {
		t.Fatalf("work state %s", w.State)
	}
	var miss client.WakeResult
	h.mustCLI(&miss, "work", "wake", w.ID, "--revision", w.Revision, "--type", "operator.note", "--delivery-id", "n1", "--key-source", "ops", "--key-external-id", "thread-1", "--key", "wk1")
	if miss.Matched {
		t.Fatal("nonmatching event woke the wait")
	}
	h.mustCLI(&w, "work", "get", root.RoutedWorkID)
	var hit client.WakeResult
	h.mustCLI(&hit, "work", "wake", w.ID, "--revision", w.Revision, "--type", "operator.reply", "--delivery-id", "r1", "--key-source", "ops", "--key-external-id", "thread-1", "--key", "wk2")
	if !hit.Matched {
		t.Fatalf("matching event did not wake: %+v", hit)
	}
	var woken client.Wait
	h.mustCLI(&woken, "waits", "get", declared.Wait.ID)
	if woken.State != "woken" || woken.WakeEventID != hit.Event.ID {
		t.Fatalf("wait after wake: %+v", woken)
	}
	if _, err = h.scheduler.Start(ctx, domain.ID(root.RoutedWorkID)); err != nil {
		t.Fatalf("woken work did not continue: %v", err)
	}
}

// An included folder's scopes join the generation; deleting the folder
// leaves a configuration that still applies, with those scopes kept but
// disabled, and putting it back enables them again.
func TestManagementIncludedFolderSurvivesDeletion(t *testing.T) {
	ctx := context.Background()
	clock := conformance.NewClock()
	state := t.TempDir()
	db, err := sqlite.Open(ctx, filepath.Join(state, "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	folder := filepath.Join(state, "web")
	fragment := `{"version": 1, "scopes": [{"id": "web", "name": "Web",
		"bindings": [{"name": "run", "executor": "fixture", "requires": {"toolbelt": "cli"}, "operations": ["emit"], "secret_names": ["api"], "config": {}}],
		"routes": [{"name": "incoming", "handler": "manual", "binding": "run", "active_policy": "queue", "config": {}}]}]}`
	writeFragment := func() {
		if err := os.MkdirAll(filepath.Join(folder, ".open-conduit"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(folder, config.FragmentFile), []byte(fragment), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFragment()
	path := filepath.Join(state, "config.json")
	data := []byte(strings.Replace(managementConfig, `"connections": [],`, `"connections": [], "includes": [{"path": "web", "parent": "ops"}],`, 1))
	if err = config.SaveAtomic(path, data); err != nil {
		t.Fatal(err)
	}
	registry := config.Registry{Executors: map[string]extension.Executor{"fixture": &schedulerExecutor{Caps: domain.Capabilities{Toolbelt: extension.ToolbeltCLI}}}, Handlers: map[string]bool{"manual": true}}
	configs, err := management.OpenConfig(ctx, db, clock.Now, registry, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if disk, _ := configs.DiskStatus(); !configs.Enabled("web") || disk != "current" {
		t.Fatalf("included scope not active: %s", disk)
	}
	apply := func(want bool) {
		t.Helper()
		snapshot, err := configs.Validate(data)
		if err != nil {
			t.Fatalf("validate: %v", err)
		}
		_, gen := configs.Current()
		if _, _, err = configs.Apply(ctx, data, snapshot.Hash, gen, nil); err != nil {
			t.Fatalf("apply: %v", err)
		}
		if configs.Enabled("web") != want || !configs.Enabled("ops") {
			t.Fatalf("web enabled %v, want %v", configs.Enabled("web"), want)
		}
	}
	if err = os.RemoveAll(folder); err != nil {
		t.Fatal(err)
	}
	if disk, _ := configs.DiskStatus(); disk != "pending_edit" {
		t.Fatalf("deleted folder status %s", disk)
	}
	apply(false)
	reopened, err := management.OpenConfig(ctx, db, clock.Now, registry, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if snap, _ := reopened.Current(); reopened.Enabled("web") || snap.Scopes["web"] == nil {
		t.Fatal("restart lost the disabled scope or enabled it")
	}
	writeFragment()
	apply(true)
}

// TestManagementGrantsBindingGrantsTheWorkTook: an attempt's toolbelt grant
// is the binding's operations plus those of the grants its Work took, never
// another grant's, and every granted operation passes the current ceiling.
func TestManagementGrantsBindingGrantsTheWorkTook(t *testing.T) {
	cfg := strings.Replace(managementConfig, `"operations": ["emit", "read_context", "declare_outcome", "create_work", "wait"], "secret_names": ["api"], "config": {}`,
		`"operations": ["read_context", "declare_outcome"], "secret_names": ["api"], "config": {}, "grants": [{"name": "children", "operations": ["create_work", "wait"]}, {"name": "events", "operations": ["emit"]}]`, 1)
	h := newManagementHarnessWith(t, cfg, nil)
	grant := h.configs.Grant(nil, nil)
	for _, c := range []struct {
		grants []string
		want   []string
	}{
		{nil, []string{"read_context", "declare_outcome"}},
		{[]string{"children"}, []string{"read_context", "declare_outcome", "create_work", "wait"}},
		{[]string{"children", "events"}, []string{"read_context", "declare_outcome", "create_work", "wait", "emit"}},
	} {
		g, err := grant(context.Background(), runtime.AttemptState{ScopeID: "ops", Generation: "1", Binding: domain.Binding{Name: "run"}, Grants: c.grants})
		if err != nil || !slices.Equal(g.Operations, c.want) {
			t.Errorf("grants %v: %v (%v), want %v", c.grants, g.Operations, err, c.want)
		}
	}
	if err := h.configs.Authorize(context.Background(), runtime.AuthorityCheck{ScopeID: "ops", Binding: "run", Operation: "emit"}); err != nil {
		t.Fatalf("a grant's operation fails the ceiling: %v", err)
	}
	// A binding without a connection pins none.
	if g, err := grant(context.Background(), runtime.AttemptState{ScopeID: "ops", Generation: "1", Binding: domain.Binding{Name: "run"}}); err != nil || g.Connection != "" {
		t.Fatalf("a binding without a connection pinned %q: %v", g.Connection, err)
	}
}

// TestManagementGrantPinsBindingConnection: an attempt's toolbelt grant
// carries the connection its binding names, which the token's authority
// then hands to every operation handler.
func TestManagementGrantPinsBindingConnection(t *testing.T) {
	cfg := strings.Replace(managementConfig, `"connections": [],`, `"connections": [{"id": "acme-reviewer", "type": "acme", "config": {}, "secret_refs": {}}],`, 1)
	cfg = strings.Replace(cfg, `"authorization": {"connections": []`, `"authorization": {"connections": ["acme-reviewer"]`, 1)
	cfg = strings.Replace(cfg, `{"name": "run", "executor": "fixture",`, `{"name": "run", "executor": "fixture", "connection": "acme-reviewer",`, 1)
	h := newManagementHarnessWith(t, cfg, func(r *config.Registry) {
		if r.Connections == nil {
			r.Connections = map[string]func(json.RawMessage) error{}
		}
		r.Connections["acme"] = nil
	})
	g, err := h.configs.Grant(nil, nil)(context.Background(), runtime.AttemptState{ScopeID: "ops", Generation: "1", Binding: domain.Binding{Name: "run"}})
	if err != nil || g.Connection != "acme-reviewer" {
		t.Fatalf("grant connection %q: %v", g.Connection, err)
	}
}

// TestManagementNamedOperators issues a credential for a named operator and
// checks that what each operator does is recorded as theirs, that their
// request keys never meet, and that a named operator can't lock the owner
// out.
func TestManagementNamedOperators(t *testing.T) {
	h := newManagementHarness(t)
	ctx := context.Background()
	owner := h.operatorClient()
	aliceFile := filepath.Join(h.state, "alice.token")
	var added map[string]string
	h.mustCLI(&added, "auth", "add", "alice", "--out", aliceFile)
	if added["name"] != "alice" || added["token_file"] != aliceFile {
		t.Fatalf("auth add: %v", added)
	}
	if _, errOut, code := h.cli("auth", "add", "alice", "--out", aliceFile+".2"); code == 0 || !strings.Contains(errOut, "operator_exists") {
		t.Fatalf("second credential for alice: %d %s", code, errOut)
	}
	if _, _, code := h.cli("auth", "add", "local", "--out", aliceFile+".3"); code == 0 {
		t.Fatal("named an operator local")
	}
	if _, _, code := h.cli("auth", "add", "bo", "--out", aliceFile); code == 0 {
		t.Fatal("auth add overwrote an existing file")
	}
	f, err := client.ReadTokenFile(aliceFile)
	if err != nil {
		t.Fatal(err)
	}
	alice, err := client.New(h.endpoint, f.Token)
	if err != nil {
		t.Fatal(err)
	}

	// Each operator's Event records who sent it. The same Idempotency-Key
	// from both is two requests: before keys were per operator, alice's
	// would have been refused as a reuse of the owner's.
	mine, err := owner.SubmitEvent(ctx, client.EventRequest{ScopeID: "ops", Type: "operator.requested", DeliveryID: "owner-1"}, "same-key")
	if err != nil {
		t.Fatal(err)
	}
	theirs, err := alice.SubmitEvent(ctx, client.EventRequest{ScopeID: "ops", Type: "operator.requested", DeliveryID: "alice-1"}, "same-key")
	if err != nil {
		t.Fatalf("alice's request under the owner's key: %v", err)
	}
	if mine.Actor != "operator:local" || theirs.Actor != "operator:alice" {
		t.Fatalf("actors: owner %q, alice %q", mine.Actor, theirs.Actor)
	}

	// A control is recorded as the operator who made it.
	w, err := alice.Work(ctx, theirs.RoutedWorkID)
	if err != nil {
		t.Fatal(err)
	}
	held, err := alice.HoldWork(ctx, w.ID, w.Revision, "looking", "hold-1")
	if err != nil {
		t.Fatal(err)
	}
	e, err := owner.Event(ctx, held.EventID)
	if err != nil {
		t.Fatal(err)
	}
	if e.Type != "core.manual.hold" || e.Actor != "operator:alice" {
		t.Fatalf("hold event: %s by %q", e.Type, e.Actor)
	}

	var operators []client.Operator
	h.mustCLI(&operators, "auth", "operators")
	if len(operators) != 2 || operators[0].Name != "alice" || operators[1].Name != "local" {
		t.Fatalf("operators: %+v", operators)
	}
	local := operators[1].TokenID

	// Alice can't revoke the owner's credential; the owner can revoke hers.
	if _, err = alice.Revoke(ctx, local, "", "rv-owner"); !isStatus(err, 404) {
		t.Fatalf("alice revoked the owner: %v", err)
	}
	if _, err = owner.Health(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = owner.Revoke(ctx, f.TokenID, "left", "rv-alice"); err != nil {
		t.Fatal(err)
	}
	if _, err = alice.Health(ctx); !isStatus(err, 401) {
		t.Fatalf("revoked operator still accepted: %v", err)
	}
	// Once revoked, the name can be issued again.
	h.mustCLI(nil, "auth", "add", "alice", "--out", aliceFile+".new")
}

// TestManagementExpiringOperators issues credentials with a TTL: each stops
// authenticating at its expiry, a name can hold several at once (a
// session each) beside its one that never expires, rotation keeps the
// expiry, and the retention sweep forgets one a day after it expired.
func TestManagementExpiringOperators(t *testing.T) {
	h := newManagementHarness(t)
	ctx := context.Background()
	owner := h.operatorClient()
	dir := h.state

	var added map[string]string
	h.mustCLI(&added, "auth", "add", "dana", "--role", "operate", "--ttl", "1h", "--out", filepath.Join(dir, "dana-laptop.token"))
	if want := h.clock.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano); added["expires_at"] == "" || added["expires_at"] != want {
		t.Fatalf("auth add --ttl: expires_at %q, want %q", added["expires_at"], want)
	}
	if _, errOut, code := h.cli("auth", "add", "dana", "--ttl", "soon", "--out", filepath.Join(dir, "bad.token")); code == 0 || !strings.Contains(errOut, "malformed") {
		t.Fatalf("an unparseable ttl was accepted: %d %s", code, errOut)
	}
	if _, err := owner.AddExpiringOperator(ctx, "dana", "operate", "-5m"); !isStatus(err, 400) {
		t.Fatalf("a negative ttl was accepted: %v", err)
	}
	// A second session of the same person, and a credential that never
	// expires, sit beside the first; a second that never expires doesn't.
	browser, err := owner.AddExpiringOperator(ctx, "dana", "view", "3h")
	if err != nil {
		t.Fatalf("a second expiring credential for dana: %v", err)
	}
	if _, err = owner.AddOperator(ctx, "dana", "view"); err != nil {
		t.Fatalf("a lasting credential beside expiring ones: %v", err)
	}
	if _, err = owner.AddOperator(ctx, "dana", "view"); !isStatus(err, 409) {
		t.Fatalf("a second lasting credential for dana: %v", err)
	}

	f, err := client.ReadTokenFile(filepath.Join(dir, "dana-laptop.token"))
	if err != nil {
		t.Fatal(err)
	}
	laptop, err := client.New(h.endpoint, f.Token)
	if err != nil {
		t.Fatal(err)
	}
	tab, err := client.New(h.endpoint, browser.Token)
	if err != nil {
		t.Fatal(err)
	}
	// Both sessions are dana: the same actor, and one Idempotency-Key
	// namespace between them.
	sent, err := laptop.SubmitEvent(ctx, client.EventRequest{ScopeID: "ops", Type: "operator.requested", DeliveryID: "dana-1"}, "dana-key")
	if err != nil {
		t.Fatal(err)
	}
	if sent.Actor != "operator:dana" {
		t.Fatalf("actor %q", sent.Actor)
	}

	// Rotating keeps the expiry rather than starting it again.
	h.clock.Advance(30 * time.Minute)
	rotated, err := laptop.Rotate(ctx, f.TokenID)
	if err != nil {
		t.Fatal(err)
	}
	laptop, err = client.New(h.endpoint, rotated.Token)
	if err != nil {
		t.Fatal(err)
	}
	operators, err := owner.Operators(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var rotatedExpiry string
	for _, o := range operators {
		if o.TokenID == rotated.TokenID {
			rotatedExpiry = o.ExpiresAt
		}
	}
	if rotatedExpiry != added["expires_at"] {
		t.Fatalf("rotated credential expires %q, want %q", rotatedExpiry, added["expires_at"])
	}

	// At its expiry the laptop's credential stops authenticating; the
	// browser's, which lasts longer, still works.
	h.clock.Advance(30 * time.Minute)
	if _, err = laptop.Health(ctx); !isStatus(err, 401) {
		t.Fatalf("an expired credential was accepted: %v", err)
	}
	if _, err = tab.Health(ctx); err != nil {
		t.Fatalf("a live session was refused: %v", err)
	}

	// A day after its expiry the sweep forgets it; until then it is listed.
	if n, err := h.server.SweepOperators(ctx, 24*time.Hour, 100); err != nil || n != 0 {
		t.Fatalf("swept %d before the grace passed: %v", n, err)
	}
	h.clock.Advance(24*time.Hour + time.Minute)
	if n, err := h.server.SweepOperators(ctx, 24*time.Hour, 100); err != nil || n != 2 {
		t.Fatalf("swept %d, want the laptop's two (rotated away and its replacement): %v", n, err)
	}
	h.clock.Advance(2 * time.Hour)
	if n, err := h.server.SweepOperators(ctx, 24*time.Hour, 100); err != nil || n != 1 {
		t.Fatalf("swept %d, want the browser's: %v", n, err)
	}
	if operators, err = owner.Operators(ctx); err != nil {
		t.Fatal(err)
	}
	for _, o := range operators {
		if o.ExpiresAt != "" {
			t.Fatalf("an expired credential outlived the sweep: %+v", o)
		}
	}
	if _, err = tab.Health(ctx); !isStatus(err, 401) {
		t.Fatalf("a swept credential was accepted: %v", err)
	}
}

// TestManagementOperatorRoles checks each role at the routes it gates:
// view only reads, operate also runs controls, and only admin applies
// config or manages other operators. The owner is always admin.
func TestManagementOperatorRoles(t *testing.T) {
	h := newManagementHarness(t)
	ctx := context.Background()
	owner := h.operatorClient()
	login := func(name, role string) (*client.Client, client.TokenFile) {
		t.Helper()
		path := filepath.Join(h.state, name+".token")
		h.mustCLI(nil, "auth", "add", name, "--role", role, "--out", path)
		f, err := client.ReadTokenFile(path)
		if err != nil {
			t.Fatal(err)
		}
		c, err := client.New(h.endpoint, f.Token)
		if err != nil {
			t.Fatal(err)
		}
		return c, f
	}
	if _, errOut, code := h.cli("auth", "add", "eve", "--role", "root", "--out", filepath.Join(h.state, "eve.token")); code == 0 {
		t.Fatalf("unknown role accepted: %s", errOut)
	}
	viewer, viewerFile := login("vic", "view")
	operator, _ := login("olly", "operate")
	admin, _ := login("ada", "admin")
	forbidden := func(what string, err error) {
		t.Helper()
		var api *client.Error
		if !errors.As(err, &api) || api.Status != 403 || api.Code != "forbidden_role" {
			t.Fatalf("%s: want 403 forbidden_role, got %v", what, err)
		}
	}

	// view reads, and is refused every control.
	if _, err := viewer.Health(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := viewer.Events(ctx, nil); err != nil {
		t.Fatal(err)
	}
	_, err := viewer.SubmitEvent(ctx, client.EventRequest{ScopeID: "ops", Type: "operator.requested", DeliveryID: "vic-1"}, "k")
	forbidden("view sending an Event", err)
	_, err = viewer.Operators(ctx)
	forbidden("view listing operators", err)
	_, err = viewer.Issuers(ctx)
	forbidden("view listing issuers", err)

	// operate runs controls, but can't manage operators.
	e, err := operator.SubmitEvent(ctx, client.EventRequest{ScopeID: "ops", Type: "operator.requested", DeliveryID: "olly-1"}, "k")
	if err != nil || e.Actor != "operator:olly" {
		t.Fatalf("operate sending an Event: %+v %v", e, err)
	}
	_, err = operator.AddOperator(ctx, "mal", "admin")
	forbidden("operate adding an operator", err)
	_, err = operator.Operators(ctx)
	forbidden("operate listing operators", err)
	_, err = operator.Issuers(ctx)
	forbidden("operate listing issuers", err)
	_, err = operator.Revoke(ctx, viewerFile.TokenID, "", "rv-1")
	forbidden("operate revoking another operator", err)
	_, err = operator.ApplyConfigText(ctx, []byte(`{}`), "hash", "1", "ap-1")
	forbidden("operate applying config", err)

	// admin manages operators; the owner is admin without being told.
	if _, err = admin.AddOperator(ctx, "zed", "view"); err != nil {
		t.Fatal(err)
	}
	if _, err = admin.Revoke(ctx, viewerFile.TokenID, "", "rv-2"); err != nil {
		t.Fatal(err)
	}
	if _, err = viewer.Health(ctx); !isStatus(err, 401) {
		t.Fatalf("revoked viewer still accepted: %v", err)
	}
	if _, err = owner.AddOperator(ctx, "yan", "operate"); err != nil {
		t.Fatal(err)
	}
	var operators []client.Operator
	h.mustCLI(&operators, "auth", "operators")
	roles := map[string]string{}
	for _, o := range operators {
		roles[o.Name] = o.Role
	}
	if roles["local"] != "admin" || roles["olly"] != "operate" || roles["zed"] != "view" {
		t.Fatalf("roles: %v", roles)
	}
}

// playbookFixture is the fixture executor, starting its turns on the
// binding config's playbook (extension.PlaybookNamer).
type playbookFixture struct{ *schedulerExecutor }

func (playbookFixture) Playbook(raw json.RawMessage) string {
	var c struct {
		Playbook string `json:"playbook"`
	}
	_ = json.Unmarshal(raw, &c)
	return c.Playbook
}

// A refused call is classified as configuration drift against the
// generation its execution is pinned to, from what validating that
// generation found its binding's playbook declares; applying a generation
// whose binding runs no playbook changes neither the pinned answer nor
// asks the executor again.
func TestManagementRefusalFollowsThePinnedGeneration(t *testing.T) {
	ctx := context.Background()
	clock := conformance.NewClock()
	state := t.TempDir()
	db, err := sqlite.Open(ctx, filepath.Join(state, "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	path := filepath.Join(state, "config.json")
	withPlaybook := strings.Replace(managementConfig, `"secret_names": ["api"], "config": {}`, `"secret_names": ["api"], "config": {"playbook": "work"}`, 1)
	if withPlaybook == managementConfig {
		t.Fatal("fixture replace failed")
	}
	if err = config.SaveAtomic(path, []byte(withPlaybook)); err != nil {
		t.Fatal(err)
	}
	registry := config.Registry{Executors: map[string]extension.Executor{"fixture": playbookFixture{&schedulerExecutor{Caps: domain.Capabilities{Toolbelt: extension.ToolbeltCLI}}}},
		Handlers: map[string]bool{"manual": true}, Operations: []string{"ext.edit"}, Playbooks: map[string][]string{"work": {"ext.edit"}}}
	configs, err := management.OpenConfig(ctx, db, clock.Now, registry, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	check := func(gen, op string) string {
		return configs.Refusal(ctx, runtime.AuthorityCheck{ScopeID: "ops", Binding: "run", Generation: gen, Operation: op})
	}
	if got := check("1", "ext.edit"); got != runtime.RefusalConfigDrift {
		t.Fatalf("declared operation: %q", got)
	}
	if got := check("1", "create_work"); got != "" {
		t.Fatalf("undeclared operation: %q", got)
	}
	s, err := configs.Validate([]byte(managementConfig))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = configs.Apply(ctx, []byte(managementConfig), s.Hash, 1, nil); err != nil {
		t.Fatal(err)
	}
	if got := check("2", "ext.edit"); got != "" {
		t.Fatalf("generation 2 runs no playbook: %q", got)
	}
	if got := check("1", "ext.edit"); got != runtime.RefusalConfigDrift {
		t.Fatalf("generation 1 after apply: %q", got)
	}
}

// A control with no expected_revision acts on the Work's current revision,
// as the CLI does without --revision, and its Event records the revision it
// acted on. A stated revision still has to be current.
func TestManagementControlWithoutRevisionActsOnCurrent(t *testing.T) {
	h := newManagementHarness(t)
	ctx := context.Background()
	c := h.operatorClient()
	root, err := c.SubmitEvent(ctx, client.EventRequest{ScopeID: "ops", Type: "operator.requested", DeliveryID: "unrevised", CorrelationKey: &client.Key{Source: "ops", ExternalID: "unrevised"}}, "unrevised-root")
	if err != nil {
		t.Fatal(err)
	}
	work := root.RoutedWorkID
	w, err := c.Work(ctx, work)
	if err != nil {
		t.Fatal(err)
	}
	held, err := c.HoldWork(ctx, work, "", "no revision given", "unrevised-hold")
	if err != nil {
		t.Fatalf("hold without expected_revision: %v", err)
	}
	e, err := c.Event(ctx, held.EventID)
	if err != nil || e.Data == nil || !strings.Contains(string(e.Data.Data), `"revision":`+w.Revision) {
		t.Fatalf("hold event does not record the revision it acted on (%s): %+v %v", w.Revision, e.Data, err)
	}
	if _, err = c.ReleaseWork(ctx, work, "999", "stale", "unrevised-stale"); !isStatus(err, 409) {
		t.Fatalf("a stale stated revision was not refused: %v", err)
	}
	if _, err = c.ReleaseWork(ctx, work, "current", "bad", "unrevised-bad"); !isStatus(err, 400) || !strings.Contains(err.Error(), "expected_revision") {
		t.Fatalf("a malformed revision was not refused by name: %v", err)
	}
	if _, err = c.CancelWork(ctx, work, "", "no revision given", "unrevised-cancel"); err != nil {
		t.Fatalf("cancel without expected_revision: %v", err)
	}
	if w, err = c.Work(ctx, work); err != nil || w.State != "cancelled" {
		t.Fatalf("work after cancel: %+v %v", w, err)
	}
}

// config export writes the running generation back to a missing config
// file, with secret references as reference text; applying the file is no
// change. It never replaces a file, and only an admin may export.
func TestManagementConfigExportRestoresAMissingFile(t *testing.T) {
	h := newManagementHarness(t)
	before, err := os.ReadFile(h.configPath)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(h.configPath); err != nil {
		t.Fatal(err)
	}
	snap, gen := h.configs.Current()
	out, errOut, code := h.cli("config", "export")
	if code != 0 || !strings.Contains(out, h.configPath) {
		t.Fatalf("export: %d %q %s", code, out, errOut)
	}
	exported, err := os.ReadFile(h.configPath)
	if err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(h.configPath); info.Mode().Perm() != 0o600 {
		t.Fatalf("exported file mode %v", info.Mode())
	}
	if strings.Contains(string(before), "secret_refs") && !strings.Contains(string(exported), "secret_refs") {
		t.Fatalf("secret references dropped:\n%s", exported)
	}
	var applied client.ConfigApplied
	h.mustCLI(&applied, "config", "apply", h.configPath)
	if s, g := h.configs.Current(); s.Hash != snap.Hash {
		t.Fatalf("the exported file is another configuration: generation %d -> %d (%+v)", gen, g, applied)
	}
	if _, errOut, code = h.cli("config", "export"); code == 0 || !strings.Contains(errOut, "exists") {
		t.Fatalf("export replaced an existing file: %d %s", code, errOut)
	}
	printed, _, code := h.cli("config", "export", "-")
	if code != 0 || printed != string(exported) {
		t.Fatalf("export - printed %q", printed)
	}

	path := filepath.Join(h.state, "viewer.token")
	h.mustCLI(nil, "auth", "add", "viewer", "--role", "view", "--out", path)
	f, err := client.ReadTokenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	viewer, err := client.New(h.endpoint, f.Token)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = viewer.ExportConfig(context.Background()); !isStatus(err, 403) {
		t.Fatalf("a view operator exported the config: %v", err)
	}
}
