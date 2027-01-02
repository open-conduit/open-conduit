// Package bootstrap composes the Open Conduit daemon (`open-conduit serve`).
// It owns no domain logic: it wires SQLite coordination behind lifecycle
// instrumentation, local artifacts, the shell and Claude Code executors, configuration, the
// router, scheduler, timers, toolbelt and the local management server, and
// drives them with one host loop (routing, polling, starting, observation,
// lease renewal, physical-stop confirmation and retention).
package bootstrap

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/extproc"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/telemetry"
	"github.com/open-conduit/open-conduit/observability"
	"github.com/open-conduit/open-conduit/storage"
)

// Options are resolved by the `serve` command. Paths must be absolute.
type Options struct {
	Version, Commit string
	StateDir        string
	ConfigPath      string
	// PolicyPath is the operator's policy above the config (--policy,
	// OPEN_CONDUIT_POLICY), read once at start; empty is none.
	PolicyPath string
	// AcceptPolicy accepts running shared state under a policy other than
	// the one it last ran under: this policy's digest, or "none".
	AcceptPolicy string
	// AdoptConfig accepts replacing this stored generation of shared state,
	// which doesn't validate here, with the config file. 0 accepts nothing.
	AdoptConfig uint64
	// Socket defaults to StateDir/management.sock.
	Socket string
	// ToolbeltDir contains the `os` binary (default: beside the executable).
	ToolbeltDir string
	// LifecycleLog receives one JSON line per lifecycle record (default
	// StateDir/logs/lifecycle.jsonl, appended across restarts and rotated
	// by size; logfile.go).
	LifecycleLog string
	// Log receives daemon diagnostics (default stderr).
	Log io.Writer
	// PollInterval paces the host loop (default 1s).
	PollInterval time.Duration
	// LeaseDuration is the execution lease (default 1m). After a crash a new
	// daemon recovers a running attempt only once its lease has expired.
	LeaseDuration time.Duration
	// RetentionInterval paces the retention sweep (kept_executions and
	// kept_finished_days, default 10m).
	RetentionInterval time.Duration
	// BackupInterval paces the scheduled online backups (default 24h;
	// negative turns them off). BackupDir receives them (default
	// StateDir/backups) and BackupsKept is how many are kept (default 7).
	BackupInterval time.Duration
	BackupDir      string
	BackupsKept    int
	// UpgradeBundlesKept is how many pre-upgrade bundles are kept in
	// BackupDir (default 3) and UpgradeBundlesMaxAge how long (zero: no
	// limit); the newest is always kept. NoUpgradeBundle starts on an older
	// database without taking one (preupgrade.go).
	UpgradeBundlesKept   int
	UpgradeBundlesMaxAge time.Duration
	NoUpgradeBundle      bool
	// ArtifactGrace is how old unreferenced artifact content must be before
	// the retention pass collects it (default 24h).
	ArtifactGrace time.Duration
	// ResourceInterval paces the container and resource passes (default
	// 5s), which a run that ends or parks also asks for.
	ResourceInterval time.Duration
	// CallTimeout bounds each call the host loop makes into an extension
	// or tool it can't vouch for: a route's decision (route.match) and a
	// container runtime's list and inspect (default 5s).
	CallTimeout time.Duration
	// SweepInterval paces the spare-workspace sweep (default 6h).
	// The first sweep runs one interval after the first start; its due
	// time is durable, so restarts don't put it off.
	SweepInterval time.Duration
	// Ready, when set, is called once the management socket is listening.
	Ready func()
	// instanceLease, instanceRenew and instanceRetry pace the instance lease
	// on shared state (default instanceTTL, instanceRenewEvery and
	// instanceRetry). Tests shorten them.
	instanceLease, instanceRenew, instanceRetry time.Duration
	// instanceWait is how long a call waits for a resource it has made (default
	// instanceWait). Tests shorten it.
	instanceWait time.Duration
	// afterUpgradeBundle, in tests, runs between keeping a pre-upgrade bundle
	// and raising the state it preserved.
	afterUpgradeBundle func()
	// startTicks, in tests, replaces the ticker that paces a long start's log.
	startTicks <-chan time.Time
	// WebhookAddr enables the webhook listener on this TCP address (for
	// example 127.0.0.1:8787). Empty falls back to settings.webhooks, and
	// with neither the daemon is reconcile-only.
	WebhookAddr string
	// Tunnel exposes the webhook listener (optional). Any tunnel field
	// replaces the stored settings.webhooks tunnel; Binary applies to both.
	Tunnel TunnelOptions
	// ProbeAddr enables the probe listener on this TCP address (for
	// example 0.0.0.0:8080): /livez and /readyz with no credential, for an
	// orchestrator's liveness and readiness probes (health.go). Empty
	// leaves it off.
	ProbeAddr string
	// AfterStop is what the process does once it has stopped while
	// quiescent: AfterStopExit (the default) exits 0; AfterStopPark lets go
	// of everything and parks until it is ended, for a service manager that
	// restarts a process whatever its exit status (quiescestop.go).
	AfterStop string
	// ReleaseStop is the instance whose stop while quiescent this start
	// releases under AfterStopPark, running instead of parking on it. It
	// names one stop, so left in a deployment's arguments it releases no
	// later one.
	ReleaseStop string
	// Ended, when set, is called once the daemon has stopped serving,
	// before it parks or returns: whatever the caller runs beside it (the
	// web view) ends with it.
	Ended func()
	// StallAfter is how long the host loop may go without completing a
	// pass before its host_loop component is stalled and /livez fails
	// (default DefaultStallAfter).
	StallAfter time.Duration
	// MetricReaders collect the daemon's meter beside the host's own
	// reader, which sends each collection to the metrics exporter packages
	// (metricexport.go) every MetricInterval (default
	// DefaultMetricInterval). Tests read the meter through them.
	MetricReaders  []sdkmetric.Reader
	MetricInterval time.Duration
	// NoTunnel disables the listener and tunnel (reconcile-only).
	NoTunnel bool
	// DryRun makes no external writes: GitHub projections, tool writes and
	// webhook management report dry_run, and Claude Code turns run as
	// stubs on a cheap model.
	DryRun bool
	// Management is the opt-in management listener on a TCP address
	// (management.NetworkConfig): off by default, so the owner-only socket
	// is the only way in. Half-configured is a startup error.
	Management management.NetworkConfig
	// NoTelemetry turns off the anonymous usage reports (usage.go).
	NoTelemetry bool
	// Releases installs releases of the daemon's binary for an admin
	// (management.Options.Releases); nil, for a binary managed some other
	// way (serve --no-updates), leaves that out.
	Releases management.Releases
	// TelemetryURL and TelemetryKey override where usage reports go
	// (tests). A dev build reports only when TelemetryURL is set.
	TelemetryURL, TelemetryKey string
}

// components are rebuilt for every committed configuration generation; the
// shared stores, executors and listener survive a reload.
type components struct {
	generation string
	router     *runtime.Router
	toolbelt   *runtime.Toolbelt
	scheduler  *runtime.Scheduler
	timers     *runtime.Timers
	control    *runtime.Control
	server     *management.Server
}

type attemptKey struct {
	id    domain.ID
	epoch uint64
}

type daemon struct {
	// policy is the operator's policy above the config, read once at start.
	policy *config.Policy
	o      Options
	// configHandles holds the config texts extensions refer to by handle
	// (configHost).
	configHandles configHandles
	// defaultDoc is the first-run setup's configuration (DefaultConfig),
	// built once the packages have started.
	defaultDoc []byte
	log        *slog.Logger
	now        func() time.Time
	owner      string
	coord      storage.Store
	artifacts  storage.ArtifactStore
	// events is the event archive, which holds what the live log retired.
	events storage.EventArchive
	// compactor gives the database\'s free space back, when its backend can.
	compactor storage.Compactor
	// scrubber leaves nothing deleted in the database's files, when its
	// backend needs that, and archiveName is what an operator knows the event
	// archive by. erasures is what is still being erased (erasure.go).
	scrubber    storage.Scrubber
	archiveName string
	erasures    erasures
	// sharedState is set when this daemon holds its state under the instance
	// lease, so a successor on another host may take it over.
	sharedState bool
	// archiveShared is set when the event archive states that another host
	// can reach it, so on shared state Events may be retired into it.
	archiveShared bool
	// servableConfig is the stored generation refuseUnservableConfig last
	// found this host can serve.
	servableConfig uint64
	backups        backupState
	duties         dutyClock
	// retaining is set while a retention pass runs. startup is this start's
	// timing, recorded once its first pass is done.
	retaining atomic.Bool
	// pace spaces out the pieces of a retention pass (housekeeping.go).
	pace    pacer
	startup startupClock
	// progress is what the start is doing, which door answers with until
	// serving is set. upgrading is when this start began raising the stored
	// format, zero when it didn't.
	progress  startProgress
	door      *frontDoor
	serving   atomic.Bool
	upgrading time.Time
	configs   *management.ConfigService
	resolver  *config.Resolver
	// secrets is the daemon's one secret store (secretStore).
	secrets       *config.SecretStore
	secretsOnce   sync.Once
	pipeline      *telemetry.Pipeline
	ingress       *runtime.Ingress
	telemetry     telemetryFanout
	telemetryFile *rotatingLog
	// lifecycleFile is the lifecycle log.
	lifecycleFile *rotatingLog
	// noOS is why this daemon has no `os` to give its runs, "" when it has
	// one (toolbelt.go).
	noOS          string
	resources     resourceState
	instances     instanceState
	executorState executorStateSweep
	limitRecheck  limitRecheck
	sandboxes     sandboxState
	containers    containerState
	// sites records the sites the host gave each resource type.
	sites     siteLedger
	hooks     webhookState
	external  externalState
	endpoint  string
	endpoints *management.Endpoints
	// git is the toolbelt's git transport, one across config generations
	// so a reload doesn't end a git command's session mid-push.
	git *management.GitTransport
	// refusals budgets the audit ledger's records of refused credentials,
	// one across config generations so an apply starts no new budget.
	refusals *management.RefusalAudit
	// served are the secret values the toolbelt served each execution,
	// in memory only, scrubbed from what the execution publishes.
	served    runtime.ServedSecrets
	cursorKey []byte
	current   atomic.Pointer[components]

	ctx      context.Context
	mu       sync.Mutex
	inflight map[attemptKey]domain.LeaseRef
	// leftForNext are the leases of attempts whose attendance ended with
	// the daemon's shutdown, still running, for releaseAll to release so
	// the next daemon adopts them at once.
	leftForNext []domain.LeaseRef
	// hosted are the attempts that may have a process on this host.
	hosted hostedRuns
	// stopping are the attempts a stop follow-up is stopping, off the loop.
	stopping map[attemptKey]bool
	// from are the executable and toolbelt the daemon started from.
	from     []string
	reported map[string]string
	// reportedAt is when each reported key was last reported, so
	// pruneReported can drop per-record keys nobody reports any more.
	reportedAt map[string]time.Time
	// behind is the new Work the last pass of starts left waiting for its
	// scope's started Work, with how many it waits for (finish_first).
	behind map[domain.ID]int
	// diagnosed is what each reported key carries beyond its code, for the
	// runtime_diagnostics doctor check (diagnostics.go).
	diagnosed map[string]diagnosis
	wg        sync.WaitGroup
	nudge     chan struct{}
	// idle is whether the loop's next pass needs storage (idle.go).
	idle idleGate
	// workers are the sources and Work the pass's workers are busy with.
	workers workerState
	// passTimes records how long each pass and its phases take.
	passTimes *passTimes
	// cutOffs notes the runs the toolbelt stopped answering, across the
	// Toolbelts each configuration builds.
	cutOffs runtime.CutOffs
	// txTimes records how long write transactions wait for and hold the
	// writer, when the store reports it.
	txTimes *txTimes
	// health is whether the daemon is alive and ready (health.go).
	health healthState
	// metricExports is how the metrics exporter packages' last exports
	// went (metricexport.go).
	metricExports metricExports
	// fence closes the store when the daemon stops while quiescent, and
	// requestStop ends the host loop then (quiescestop.go). beforeFence is
	// a test's hook into the moment between the stop request and the fence.
	fence       *stopFence
	requestStop func()
	beforeFence func()
	// lastStop is the record of this process's stop while quiescent, once
	// it has stopped, and stopProbes ends the probe listener, which a
	// parked process keeps (quiescestop.go).
	lastStop   atomic.Pointer[management.QuiescenceStopRecord]
	stopProbes func()
}

// ErrInstallRemoved reports that the daemon's own executable or its
// toolbelt went away while it ran, as an upgrade does when it replaces the
// install directory. The daemon stops rather than run on without the files of
// its install; a service manager restarts it on the new one.
var ErrInstallRemoved = errors.New("the installed open-conduit was removed or replaced; restart to run the new version")

// runningFrom is what the daemon runs from: its executable, links resolved,
// and the toolbelt's `os`. Only paths present at startup are watched.
func runningFrom(toolbelt string) []string {
	var paths []string
	if self, err := os.Executable(); err == nil {
		if real, err := filepath.EvalSymlinks(self); err == nil {
			paths = append(paths, real)
		}
	}
	if toolbelt != "" {
		paths = append(paths, filepath.Join(toolbelt, "os"))
	}
	return slices.DeleteFunc(paths, func(p string) bool { _, err := os.Stat(p); return err != nil })
}

// removed is the first of paths that no longer exists, or "".
func removed(paths []string) string {
	for _, p := range paths {
		if _, err := os.Stat(p); errors.Is(err, fs.ErrNotExist) {
			return p
		}
	}
	return ""
}

// installCheckInterval is how often a running daemon looks for its install.
const installCheckInterval = time.Second

// watchInstall stops the daemon with ErrInstallRemoved once a path it runs
// from is gone. It looks at each tick, apart from the loop, so a long pass
// is cut short, as any shutdown does, rather than waited for.
func (d *daemon) watchInstall(ctx context.Context, ticks <-chan time.Time, stop context.CancelCauseFunc) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
		if p := removed(d.from); p != "" {
			d.log.Warn("stopping: the install this daemon runs from is gone", "path", p)
			stop(fmt.Errorf("%w (%s)", ErrInstallRemoved, p))
			return
		}
	}
}

func (o *Options) defaults() error {
	if !filepath.IsAbs(o.StateDir) || !filepath.IsAbs(o.ConfigPath) {
		return errors.New("state and config paths must be absolute")
	}
	if o.Socket == "" {
		o.Socket = filepath.Join(o.StateDir, "management.sock")
	}
	if o.ToolbeltDir == "" {
		if self, err := os.Executable(); err == nil {
			o.ToolbeltDir = toolbeltBeside(self)
		}
	}
	switch o.AfterStop {
	case "":
		o.AfterStop = AfterStopExit
	case AfterStopExit, AfterStopPark:
	default:
		return fmt.Errorf("after a stop while quiescent the daemon can %s or %s, not %q", AfterStopExit, AfterStopPark, o.AfterStop)
	}
	if o.LifecycleLog == "" {
		o.LifecycleLog = filepath.Join(o.StateDir, "logs", "lifecycle.jsonl")
	}
	if o.Log == nil {
		o.Log = os.Stderr
	}
	if o.PollInterval == 0 {
		o.PollInterval = time.Second
	}
	if o.LeaseDuration == 0 {
		o.LeaseDuration = time.Minute
	}
	if o.RetentionInterval == 0 {
		o.RetentionInterval = 10 * time.Minute
	}
	if o.BackupInterval == 0 {
		o.BackupInterval = 24 * time.Hour
	}
	if o.BackupDir == "" {
		o.BackupDir = filepath.Join(o.StateDir, "backups")
	}
	if o.BackupsKept == 0 {
		o.BackupsKept = 7
	}
	if o.UpgradeBundlesKept == 0 {
		o.UpgradeBundlesKept = defaultUpgradeBundlesKept
	}
	if !filepath.IsAbs(o.BackupDir) || o.BackupsKept < 1 || o.UpgradeBundlesKept < 1 || o.UpgradeBundlesMaxAge < 0 {
		return errors.New("backups need an absolute directory and at least one kept")
	}
	if o.ArtifactGrace == 0 {
		o.ArtifactGrace = 24 * time.Hour
	}
	if o.ResourceInterval == 0 {
		o.ResourceInterval = 5 * time.Second
	}
	if o.CallTimeout == 0 {
		o.CallTimeout = runtime.DefaultRouteTimeout
	}
	if o.SweepInterval == 0 {
		o.SweepInterval = 6 * time.Hour
	}
	if o.StallAfter == 0 {
		o.StallAfter = DefaultStallAfter
	}
	if o.MetricInterval == 0 {
		o.MetricInterval = DefaultMetricInterval
	}
	faultPace(o)
	if o.instanceWait == 0 {
		o.instanceWait = instanceWait
	}
	if o.instanceLease == 0 {
		o.instanceLease = instanceTTL
	}
	if o.instanceRenew == 0 {
		o.instanceRenew = instanceRenewEvery
	}
	if o.instanceRetry == 0 {
		o.instanceRetry = instanceRetry
	}
	if o.PollInterval <= 0 || o.LeaseDuration <= 0 || o.LeaseDuration > 24*time.Hour || o.RetentionInterval <= 0 || o.ArtifactGrace <= 0 || o.ResourceInterval <= 0 || o.CallTimeout <= 0 || o.SweepInterval <= 0 || o.StallAfter <= 0 || o.MetricInterval <= 0 {
		return errors.New("intervals must be positive")
	}
	return nil
}

// Serve runs the daemon until ctx is cancelled. Detached executor processes
// keep running across a shutdown or crash; the next daemon adopts them. Only a
// daemon that learns another instance has taken its state over stops them.
func Serve(ctx context.Context, o Options) (err error) {
	if err = o.defaults(); err != nil {
		return err
	}
	d := &daemon{o: o, log: slog.New(slog.NewTextHandler(o.Log, nil)), now: daemonClock(), inflight: map[attemptKey]domain.LeaseRef{}, reported: map[string]string{}, reportedAt: map[string]time.Time{}, diagnosed: map[string]diagnosis{}, nudge: make(chan struct{}, 1), resolver: &config.Resolver{SecretsFile: config.SecretsPath(o.ConfigPath)}}
	if d.policy, err = config.LoadPolicy(o.PolicyPath); err != nil {
		return fmt.Errorf("policy %s: %w", o.PolicyPath, err)
	}
	d.resolver.Policy = d.policy
	suffix := make([]byte, 4)
	if _, err = rand.Read(suffix); err != nil {
		return err
	}
	host, _ := os.Hostname()
	d.owner = fmt.Sprintf("open-conduit/%s/%d/%s", host, os.Getpid(), hex.EncodeToString(suffix))
	d.health.phase.Store(management.PhaseStarting)
	d.startup.began = d.now()
	// A daemon that stopped while quiescent parks here, last, once it has
	// let go of everything, if it was told to; it keeps only the probe
	// listener, which it ends either way.
	parent := ctx
	defer func() {
		if d.o.Ended != nil {
			d.o.Ended()
		}
		if d.stopProbes == nil {
			return
		}
		if err == nil && d.o.AfterStop == AfterStopPark && d.lastStop.Load() != nil {
			d.park(parent)
		}
		d.stopProbes()
	}()
	// A listener that would serve plaintext to the network, or is
	// half-configured, stops the start before anything is touched.
	if err = o.Management.Check(); err != nil {
		return err
	}
	d.endpoint = "unix://" + o.Socket
	d.from = runningFrom(o.ToolbeltDir)

	// The exclusive lock precedes every touch of the database or socket.
	lock, err := management.AcquireLock(o.StateDir)
	if err != nil {
		return err
	}
	defer lock.Close()
	// An in-place restore that stopped part way leaves the directory with
	// some of each timeline: never serve it.
	if err = restoreInterrupted(o.StateDir); err != nil {
		return err
	}
	// Executions get a copy of the toolbelt, so one still running when an
	// upgrade removes the old install keeps its `os`, and finds the new one
	// once the daemon restarts on it.
	dir, err := stableToolbelt(o.StateDir, o.ToolbeltDir)
	switch d.noOS = missingOS(o.ToolbeltDir, err); {
	case d.noOS != "":
		// build says which bindings that stops, once there is a config.
	case err != nil:
		d.log.Warn("executions get the install's own toolbelt directory, which an upgrade removes", "error", err)
	default:
		d.o.ToolbeltDir, o.ToolbeltDir = dir, dir
	}
	// Each execution's toolbelt is served on a socket of its own in its run
	// directory, answered by the current generation's server.
	d.git = management.NewGitTransport(nil, nil)
	d.refusals = management.NewRefusalAudit(d.now)
	if d.endpoints, err = management.NewEndpoints(lock, o.StateDir, "", func(id domain.ID) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			d.current.Load().server.ExecutionHandler(id).ServeHTTP(w, r)
		})
	}); err != nil {
		return err
	}
	// The probe listener answers from here on, so an orchestrator sees a
	// standby as alive and not ready rather than restarting it. It is the only
	// listener a standby opens, and it reads no state until the daemon runs.
	if d.stopProbes, err = d.startProbes(); err != nil {
		return err
	}
	// Under AfterStopPark the stop outlives the process that made it: a
	// start that finds it neither started nor released since writes
	// nothing, and goes back through the ordinary shutdown into the park.
	// On shared state the stop is read in place first, so such a start
	// neither opens the store nor takes the instance lease.
	if o.AfterStop == AfterStopPark {
		held, e := stopHeldInPlace(ctx, o.StateDir)
		if e != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			d.log.Warn("could not read the last stop while quiescent in place; reading it once the state is open", "error", e)
		}
		if d.parksOn(held) {
			return nil
		}
	}
	// The state directory's storage choice selects the backend.
	// On state other hosts can reach, a live holder makes this daemon a
	// standby, here, until it releases the lease or lets it expire.
	// Opening raises the stored format, after which an older binary refuses
	// the database: a bundle of it as it stands is kept first, once no other
	// instance is changing it.
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { d.current.Load().server.ServeHTTP(w, r) })
	d.door = &frontDoor{listen: func() (net.Listener, error) { return management.Listen(lock, o.Socket) }, handler: d.answering(api)}
	defer d.door.close()
	d.starting("opening the database", 0, nil)
	stopReporting := d.reportingStart(ctx)
	defer stopReporting()
	// On shared state a live holder may make this a standby, which opens no
	// listener: there the door opens once the state is this daemon's.
	if located, err := coordinationOf(o.StateDir); err != nil {
		return err
	} else if !located.shared() {
		if err = d.door.open(); err != nil {
			return err
		}
	}
	backend, store, err := openServing(ctx, o.StateDir, d.log, o.instanceLease, o.instanceRetry, d.prepareToOpen, func() {
		d.health.phase.Store(management.PhaseStandby)
		d.starting("", 0, nil)
	})
	if err != nil {
		return err
	}
	defer store.Close()
	if !d.upgrading.IsZero() {
		d.log.Info("database upgraded", "took", d.now().Sub(d.upgrading).Round(time.Millisecond))
	}
	d.starting("loading the configuration and its packages", 0, nil)
	if err = d.door.open(); err != nil {
		return err
	}
	d.health.phase.CompareAndSwap(management.PhaseStandby, management.PhaseStarting)
	// Read again once the state is open: state that isn't shared is read
	// only here, and a start that waited as a standby may have taken over
	// from a holder that stopped while quiescent in the meantime.
	if o.AfterStop == AfterStopPark {
		if parks, e := d.parksOnceOpen(ctx, store); e != nil || parks {
			return e
		}
	}
	if held, ok := store.(*heldDatabase); ok {
		d.sharedState = true
		// Superseded, this daemon has no authority left: it stops, and
		// comes back as a standby if something restarts it.
		var lose context.CancelCauseFunc
		ctx, lose = context.WithCancelCause(ctx)
		defer lose(nil)
		defer func() {
			if cause := context.Cause(ctx); errors.Is(cause, storage.ErrInstanceFenced) {
				err = fmt.Errorf("another instance took over this state: %w", cause)
			}
		}()
		held.onLost(func(cause error) {
			d.log.Error("another instance took over this state; stopping")
			// Ingress belongs to the successor from now on: refuse it and
			// report unready at once, not when the loop has wound down.
			d.health.superseded.Store(true)
			d.health.phase.Store(management.PhaseStopping)
			lose(cause)
		})
		//duty:instance_renewal
		ticks := time.NewTicker(o.instanceRenew)
		defer ticks.Stop()
		kept := make(chan struct{})
		keepCtx, stopKeeping := context.WithCancel(ctx)
		go func() { defer close(kept); held.keep(keepCtx, ticks.C, d.log) }()
		defer func() { stopKeeping(); <-kept }()
		// Before anything acts on the state: the policy is an authority limit
		// and lives on each host, so a takeover must not lower it unnoticed.
		if err = admitPolicy(ctx, held, d.now, d.policy, o.AcceptPolicy, d.owner, d.log); err != nil {
			return err
		}
	}
	d.recordBuild(ctx, store)
	// The installation's ID, made on its first start, claims the event
	// archive and the artifact store before either is used, so a
	// storage.json copied from another installation can't turn this one
	// loose on that one's data.
	if err = d.openInstallation(ctx, store); err != nil {
		return err
	}
	ownership := storage.Ownership{Installation: d.containerHost()}
	archived, err := archiveOf(o.StateDir)
	if err != nil {
		return fmt.Errorf("event archive: %w", err)
	}
	archive, err := archived.open(ctx)
	if err != nil {
		return fmt.Errorf("event archive: %w", err)
	}
	defer archive.Close()
	unmarked, err := claimStorage(ctx, ownership, ownedStorage{"event archive", archive})
	if err != nil {
		return err
	}
	if err := archived.holdsHistory(ctx, store, d.now(), archive); err != nil {
		return fmt.Errorf("event archive: %w", err)
	}
	d.events = archive
	d.archiveShared = archiveShared(archive)
	d.archiveName = archived.name
	d.compactor = compactorOf(store)
	d.scrubber, _ = rawDatabase(store).(storage.Scrubber)

	logFile, err := openLog(o.LifecycleLog)
	if err != nil {
		return err
	}
	defer logFile.Close()
	d.lifecycleFile = logFile
	// The host's own reader collects for the metrics exporter packages.
	collector := sdkmetric.NewManualReader()
	// The tracer's spans go to the span exporter packages
	// (telemetry.traces), batched so a slow one never holds up the
	// telemetry pipeline.
	tracer, meter, logger := sdktrace.NewTracerProvider(sdktrace.WithBatcher(spanFanout{d})), newMeterProvider(append([]sdkmetric.Reader{collector}, o.MetricReaders...)...), sdklog.NewLoggerProvider()
	otel, err := telemetry.NewOTel(telemetry.OTelOptions{Tracer: tracer, Meter: meter, Logger: logger})
	if err != nil {
		return err
	}
	if d.passTimes, err = newPassTimes(meter.Meter(telemetry.Scope)); err != nil {
		return err
	}
	// The loop skips the passes over storage that would find nothing
	// (idle.go), when the store says when it changed.
	if commits, ok := rawDatabase(store).(storage.CommitNotifier); ok {
		d.idle.commits = commits
	}
	if timer, ok := rawDatabase(store).(storage.TransactionTimer); ok {
		if d.txTimes, err = newTxTimes(meter.Meter(telemetry.Scope)); err != nil {
			return err
		}
		d.txTimes.log = d.log
		timer.TimeTransactions(d.txTimes.record)
		defer timer.TimeTransactions(nil)
	}
	if err = d.openTelemetry(); err != nil {
		return err
	}
	defer d.closeTelemetry()
	exporters := append(append([]observability.Exporter{telemetry.NewLogExporter(logFile), otel}, d.packageExporters()...), extensionExporter{d})
	usage, err := newUsageReporter(o)
	if err != nil {
		return err
	}
	if usage != nil {
		exporters = append(exporters, usage)
	}
	// Only served secrets need scrubbing by value: a lifecycle record never
	// carries an executor's environment or a payload, where a binding's
	// resolved secrets are.
	d.pipeline, err = telemetry.New(telemetry.Options{Exporters: exporters, FlushInterval: 200 * time.Millisecond, Secrets: d.served.All, Diagnostic: func(x telemetry.Diagnostic) {
		d.log.Warn("telemetry export degraded", "exporter", x.Exporter, "code", x.Code, "records", x.Records)
	}})
	if err != nil {
		return err
	}
	d.resolver.Providers, d.resolver.Observe, d.resolver.Cache = d.secretProvider, d.observeSecret, &config.SecretCache{Now: d.now}
	// A stored: reference reads a name the store wrote to a provider from
	// the coordination store's record of it, which every host sharing the
	// state reads alike.
	d.resolver.Stored = func(ctx context.Context, name string) (string, error) {
		if d.coord == nil {
			return "", nil
		}
		return management.StoredReference(ctx, d.coord, d.now(), name)
	}
	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = d.pipeline.Shutdown(shutdown)
		_ = tracer.Shutdown(shutdown)
		_ = meter.Shutdown(shutdown)
		_ = logger.Shutdown(shutdown)
	}()
	// Every write goes through the fence, which a stop while quiescent
	// closes (quiescestop.go).
	d.fence = &stopFence{}
	coord := storage.Retry(d.fence.wrap(faultStore(store, d.log)), d.retryPolicy())
	if d.coord, err = runtime.Instrument(coord, runtime.TelemetryOptions{Observer: d.pipeline, Diagnostic: func(code string) { d.report("telemetry", "", code) }}); err != nil {
		return err
	}
	// This start is on record before anything else writes, so the last
	// stop's record no longer reads as current even if the start dies
	// before its first pass.
	if err = d.markStart(ctx); err != nil {
		return fmt.Errorf("recording the start: %w", err)
	}
	// List cursors are signed with a key that outlives this process, so a
	// client's cursor survives a restart. On shared state it is in the store,
	// so one survives a takeover too.
	if d.sharedState {
		d.cursorKey, err = management.SharedCursorKey(ctx, d.coord, d.now)
	} else {
		d.cursorKey, err = management.CursorKey(filepath.Join(o.StateDir, "private", "cursor.key"))
	}
	if err != nil {
		return err
	}
	// Before anything else can write: a rebuild holds the write lock throughout,
	// and packages write from their handshake.
	d.rebuildAtStart(ctx, d.compactor, d.storedSettings(ctx))
	// The store is the state directory's chosen artifact backend; an
	// unknown one stops the daemon rather than open an empty store.
	_, artifacts, err := openArtifacts(context.Background(), o.StateDir)
	if err != nil {
		return fmt.Errorf("artifacts: %w", err)
	}
	d.artifacts = artifacts
	defer d.artifacts.Close()
	more, err := claimStorage(ctx, ownership, ownedStorage{"artifact store", artifacts})
	if err != nil {
		return err
	}
	for _, what := range append(unmarked, more...) {
		d.log.Warn("storage can't record which installation owns it; nothing stops another installation using it", "storage", what)
	}
	d.backups.source = backend
	if err = d.startBackups(backend.name, store); err != nil {
		return fmt.Errorf("backups: %w", err)
	}
	if err = os.MkdirAll(filepath.Join(o.StateDir, "executors"), 0o700); err != nil {
		return err
	}
	// The files a container provider kept in process under a directory of
	// its own (the ssh provider's pinned host keys) move to its package's
	// directory before any package starts.
	if moved, err := adoptLegacyContainerDirs(o.StateDir); err != nil {
		return fmt.Errorf("adopting in-process container files: %w", err)
	} else if moved > 0 {
		d.log.Info("moved in-process container files to their providers' directories", "files", moved)
	}
	// The playbook plugin exists before the executors that read it start.
	if err = d.preparePlaybooks(); err != nil {
		return err
	}
	if usage != nil {
		usage.known = firstPartyTypes()
	}
	defer d.settleAtStop(settleTimeout)
	// The spans come from the pipeline's records, so it is flushed first.
	defer d.stopRunning(func(ctx context.Context) {
		_ = d.pipeline.Flush(ctx)
		_ = tracer.ForceFlush(ctx)
	})
	d.openResources()
	d.openSandboxes()
	d.sites.dir = filepath.Join(d.o.StateDir, "sites")
	// The packages are catalogued before the configuration opens, so their
	// validators check it (07-03), and those the generation it opens uses
	// start first, all at once, so they validate it themselves (#734).
	d.openExtensions(ctx)
	d.external.change.Lock()
	d.startPackages(ctx, d.startingPackages(ctx))
	d.external.change.Unlock()
	// The packages' playbooks join the plugin the executor already reads.
	if err = d.preparePlaybooks(); err != nil {
		return err
	}
	reg := d.configRegistry(false)
	d.defaultDoc = d.defaultConfig()
	_, leased := store.(*heldDatabase)
	if err = logDrainInForce(ctx, d.coord, d.now(), d.log, o.StateDir, leased); err != nil {
		return err
	}
	ending := management.TellEnding(d.adoptionEnds)
	if d.sharedState {
		d.configs, err = management.OpenHeldConfig(ctx, d.coord, d.now, reg, o.ConfigPath, d.defaultDoc, o.AdoptConfig, d.refusedPackages(), ending)
	} else {
		d.configs, err = management.OpenConfig(ctx, d.coord, d.now, reg, o.ConfigPath, d.defaultDoc, ending)
	}
	if err != nil {
		return fmt.Errorf("configuration: %w", err)
	}
	d.configs.DiskRegistry = d.configRegistry(true)
	if a := d.configs.Adopted; a != nil {
		d.log.Warn("stored configuration generation no longer validates; adopted the config file", "stored_generation", a.Stored, "path", o.ConfigPath, "cause", a.Cause.Error())
	}
	if d.ingress, err = runtime.NewIngress(d.coord, d.now, runtime.IngressOptions{Declared: d.declaredSources, Moved: d.sourceMoved, Reassigned: d.sourceReassigned, LeftOut: d.sourceLeftOut, LeftBehind: d.workLeftBehind, Standing: d.standing, Late: d.sourceLate}); err != nil {
		return err
	}
	snapshot, generation := d.configs.Current()
	d.hooks.mu.Lock()
	d.hooks.stored = snapshot.Settings.Webhooks // before any source registers (takesWebhooks)
	d.hooks.mu.Unlock()
	// The configuration has the last word on which packages run: those its
	// generation uses that weren't foreseen start now, and those started
	// needlessly stop once it is active and configured.
	d.external.change.Lock()
	d.startWanted(ctx, snapshot)
	d.publishGeneration(snapshot, generation)
	c, err := d.build(snapshot, generation)
	if err != nil {
		d.external.change.Unlock()
		return err
	}
	d.current.Store(c)
	// Extensions are configured once the generation is active, so a
	// configure can arm timers through it, as every later apply can.
	d.configureExtensions(ctx)
	d.stopUnused(ctx, snapshot, snapshot)
	d.external.change.Unlock()
	// A terminal lives in this process, so any on record lost its client
	// with the last one. Its record keeps the Work from starting until what
	// it ran in is gone, so this needs the container providers up.
	d.sweepTerminals(ctx, true)
	// A committed reload swaps generation-pinned components; attempts already
	// running keep their pinned generation through HistoricalExecutors.
	d.configs.OnApply = func(_ context.Context, s *config.Snapshot, g uint64) {
		// The packages the generation uses start before it is built, so it
		// composes them. Those it no longer uses stop only once it is active
		// and they have had its configure, which lets them let go of what
		// they held for their entries; a failed build stops nothing.
		d.external.change.Lock()
		defer d.external.change.Unlock()
		prev, _ := d.extensionSnapshot()
		d.startWanted(d.lifetime(), s)
		next, err := d.build(s, g)
		if err != nil {
			d.log.Error("configuration generation not activated in this process; restart required", "generation", g)
			return
		}
		d.current.Store(next)
		// Nothing resolved under the last generation outlives it.
		if d.resolver.Cache != nil {
			d.resolver.Cache.Reset()
		}
		d.publishGeneration(s, g)
		d.configureExtensions(d.ctx)
		d.log.Info("configuration generation activated", "generation", g)
		d.stopUnused(d.lifetime(), prev, s)
		d.poke()
	}

	tokenPath := filepath.Join(o.StateDir, "private", "operator.token")
	if err = management.BootstrapOperator(ctx, d.coord, d.now, tokenPath); err != nil && !errors.Is(err, management.ErrCredentialExists) {
		return err
	}
	// The credential is in the shared store but its token is on the disk of
	// whichever host created it, so a successor makes sure of its own.
	if err != nil && d.sharedState {
		issued, err := management.EnsureHolderOperator(ctx, d.coord, d.now, tokenPath, d.owner)
		switch {
		case errors.Is(err, management.ErrCredentialExists):
			d.log.Error("operator token file holds no working credential and was left in place; run open-conduit auth recover or use a named operator", "error", err)
		case err != nil:
			return err
		case issued != "":
			d.log.Warn("issued this instance an operator credential: its disk held no working token", "token_id", issued, "owner", d.owner, "path", tokenPath)
		}
	}
	loopCtx, endLoop := context.WithCancelCause(ctx)
	stopLoop := func() { endLoop(nil) }
	defer stopLoop()
	d.ctx = loopCtx
	d.requestStop = stopLoop
	stopWebhooks, err := d.startWebhooks(loopCtx, snapshot.Settings.Webhooks)
	if err != nil {
		return err
	}
	defer func() {
		stopWebhooks()
		d.reportOversized(ctx, d.takeOversized(true))
	}()
	d.serving.Store(true)
	stopReporting()
	stopNetwork, err := d.startNetwork(api)
	if err != nil {
		return err
	}
	defer stopNetwork()
	d.log.Info("open-conduit serving", "version", o.Version, "commit", o.Commit, "endpoint", d.endpoint, "generation", generation, "owner", d.owner, "dry_run", o.DryRun)
	// A restart resumes the stored generation, never the file: say so when
	// they differ, or an edit looks applied when it is not.
	switch disk, unasked := d.configs.DiskStatus(); disk {
	case "default":
		d.log.Info("no config file: running the default configuration, a setup scope; the first apply writes the file", "generation", generation, "config", o.ConfigPath)
	case "pending_edit":
		d.log.Warn("config file differs from the active generation and was not applied; restarting does not apply it", "generation", generation, "config", o.ConfigPath, "apply_with", fmt.Sprintf("open-conduit config apply %s", o.ConfigPath))
	case "invalid":
		d.log.Warn("config file is invalid; the active generation keeps running", "generation", generation, "config", o.ConfigPath, "check_with", "open-conduit config validate "+o.ConfigPath)
	case "unchecked":
		d.log.Warn("config file not checked: extensions it uses aren't running; the active generation keeps running", "generation", generation, "config", o.ConfigPath, "extensions", unasked)
	}
	// A generation stored before these were refused still runs, and a name
	// that matches nothing may be a gate that holds nothing.
	if active, _ := d.configs.Current(); active != nil {
		for _, w := range config.ReferenceWarnings(active, d.configs.Registry()) {
			d.log.Warn("a name in the active config matches nothing", "generation", generation, "detail", w)
		}
	}
	d.startup.listening = d.now()
	if err := UsageNotice(o.Log, o); err != nil {
		d.log.Warn("the usage notice wasn't recorded as shown, so the next start shows it again", "error", err)
	}
	if o.Ready != nil {
		o.Ready()
	}
	current := func() *config.Snapshot { s, _ := d.configs.Current(); return s }
	if usage != nil {
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			usage.run(loopCtx, usageInterval, current)
		}()
	}

	if err = d.openMetrics(meter); err != nil {
		return err
	}
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		d.exportMetrics(loopCtx, collector)
	}()
	//duty:install_watch
	checks := time.NewTicker(installCheckInterval)
	defer checks.Stop()
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		d.watchInstall(loopCtx, checks.C, endLoop)
	}()
	loopErr := d.loop(loopCtx)
	d.health.phase.Store(management.PhaseStopping)

	// Graceful shutdown: stop serving, stop observing (processes survive) and
	// release live leases so the next daemon can recover them immediately.
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = d.door.srv.Shutdown(shutdown)
	stopNetwork()
	d.endpoints.Shutdown(shutdown)
	stopLoop()
	d.wg.Wait()
	d.recordRefusals(shutdown, true)
	d.releaseAll(shutdown)
	// A daemon told to stop while it was cut off can learn it was superseded
	// as late as from releasing its leases.
	if d.health.superseded.Load() {
		d.stopHosted()
	}
	if err := <-d.door.served; err != nil && !errors.Is(err, http.ErrServerClosed) && loopErr == nil {
		loopErr = err
	}
	if usage != nil {
		usage.stop(current(), loopErr)
	}
	d.log.Info("open-conduit stopped")
	return loopErr
}

func (d *daemon) build(s *config.Snapshot, gen uint64) (*components, error) {
	if s == nil || gen == 0 {
		return nil, storage.ErrInvalid
	}
	c := &components{generation: strconv.FormatUint(gen, 10)}
	set := s.Settings
	limits := runtime.CausalLimits{MaxDepth: set.CausalMaxDepth, PerMinute: set.CausalPerMinute}
	executors, pools := d.executorMap(), d.poolMap()
	composed := d.composedPackages(s)
	// Routing decides input for a binding whose executor hasn't started, by
	// what its manifest declares. The scheduler isn't given that executor,
	// so it leaves the Work ready and starts it once there is one.
	routable := map[string]extension.Executor{}
	packageExecutors(d.standIns(s), routable, map[string]string{})
	maps.Copy(routable, executors)
	bindings := map[string]runtime.RouteBinding{}
	for name, e := range routable {
		bindings[name] = runtime.RouteBinding{Executor: e}
	}
	var err error
	routeHandlers := handlers()
	packageHandlers(routeHandlers, composed)
	if c.router, err = runtime.NewRouter(d.coord, d.now, runtime.RouterOptions{Generation: c.generation, Handlers: routeHandlers, Bindings: bindings, CausalLimits: limits, RouteTimeout: d.o.CallTimeout}); err != nil {
		return nil, err
	}
	var belt *runtime.Toolbelt
	grant := d.configs.Grant(func() []string { return belt.EventTypes() }, describeWorkKind(d.configs.Registry()))
	// The configured causal limits bound toolbelt emissions too (03-08 fix:
	// they were applied only to routing, timers and control, so an execution's
	// emissions pinned the default limits on a new root).
	belt, err = runtime.NewToolbelt(d.coord, d.now, c.router, runtime.ToolbeltOptions{CausalLimits: limits, Authorize: d.configs.Authorize, Access: func(check runtime.AuthorityCheck, owner string) (json.RawMessage, error) {
		return d.configs.Access(check.ScopeID, check.Binding, owner)
	}, Served: &d.served, Grant: func(ctx context.Context, state runtime.AttemptState) (runtime.ToolbeltGrant, error) {
		g, err := grant(ctx, state)
		g.Operations = registeredOnly(g.Operations, belt.Operations())
		return g, err
	}, TakenIn: func(ctx context.Context, execution domain.ID) ([]domain.ID, error) {
		return c.scheduler.TakenIn(ctx, execution)
	}, Observer: d.pipeline, AuthorizeAlias: d.authorizeAlias, Extensions: d.extensionNames, Refusal: d.configs.Refusal, CutOffs: &d.cutOffs, Artifacts: d.toolbeltArtifacts(), Pause: d.pace.pause})
	if err != nil {
		return nil, err
	}
	if err = belt.Register(extension.Registration{Version: extension.ContractVersion, Name: resourceTools, Operations: d.resourceOperations()}); err != nil {
		return nil, err
	}
	if err = belt.Register(extension.Registration{Version: extension.ContractVersion, Name: planTools, Operations: d.planOperations(c)}); err != nil {
		return nil, err
	}
	if err = belt.Register(extension.Registration{Version: extension.ContractVersion, Name: usageTools, Operations: d.usageOperations(c)}); err != nil {
		return nil, err
	}
	if err = d.registerPackageTools(belt, s, composed); err != nil {
		return nil, err
	}
	c.toolbelt = belt
	if stopped := d.withoutOS(s); len(stopped) > 0 {
		d.log.Warn("runs of these bindings won't start: they require a toolbelt and there is none to give them", "cause", d.noOS, "bindings", strings.Join(stopped, ","), "fix", osFix)
	}
	// One binary registers the same executor implementations for every
	// generation, so earlier pinned attempts are reinstalled exactly.
	history := map[string]map[string]extension.Executor{}
	for g := uint64(1); g < gen; g++ {
		history[strconv.FormatUint(g, 10)] = executors
	}
	kinds := workKinds(composed)
	recurring := recurrences(composed)
	delays := make([]time.Duration, len(set.RetryDelaysSeconds))
	for i, seconds := range set.RetryDelaysSeconds {
		delays[i] = time.Duration(seconds) * time.Second
	}
	if c.scheduler, err = runtime.NewScheduler(d.coord, d.now, c.router, runtime.SchedulerOptions{
		Owner: d.owner, LeaseDuration: d.o.LeaseDuration, Generation: c.generation,
		Executors: executors, HistoricalExecutors: history, EventArchive: d.eventArchive(),
		GlobalLimit: set.Concurrency, ExecutorPools: pools, PoolLimits: map[string]int{jobPool: set.JobConcurrency},
		ScopeLimits: scopeLimits(s), FinishingSlots: finishingSlots(s), AdmissionLimits: admissionLimits(s), StartFirst: startFirst(s), FinishFirst: finishFirst(s), Pause: d.pace.pause, Retry: runtime.RetryPolicy{Delays: delays}, CausalLimits: limits,
		Timeout:  time.Duration(set.TimeoutSeconds) * time.Second,
		Toolbelt: belt, ToolbeltEndpoints: d.endpoints.Serve, ToolbeltDir: d.o.ToolbeltDir, NoToolbelt: d.toolbeltGap(), NotRunning: d.launchWaitsFor, PlaybookDir: d.pluginDir(), Secrets: d.configs.Secrets(d.resolver), Served: &d.served, Environment: d.runEnvironment,
		Resources: d.bindResources, Sandbox: d.bindSandbox, Container: d.bindContainer, Isolation: d.configs.Isolation, Signalled: d.containerSignalled, KeptExecutions: set.KeptExecutions, KeptFinished: keptFinished(set.KeptFinishedDays), Artifacts: d.artifacts,
		AuthorizeAlias: d.authorizeAlias, AliasFilter: belt.DependencyFilter,
		WorkKinds: kinds, Budgets: budgets(set.Budgets),
		AccountKey: accountKey(d.cursorKey), InContainer: d.inContainer, Erasing: d.erasing(c),
	}); err != nil {
		return nil, err
	}
	if c.timers, err = runtime.NewTimers(d.coord, d.now, runtime.TimerOptions{CausalLimits: limits, Recurrences: recurring}); err != nil {
		return nil, err
	}
	control, err := runtime.NewControl(d.coord, d.now, c.router, c.scheduler, limits)
	if err != nil {
		return nil, err
	}
	c.control = control
	if c.server, err = management.NewServer(management.Options{Store: d.coord, History: storage.EventHistory{Archive: d.eventArchive()}, Artifacts: d.artifacts, Now: d.now, Control: control, AdmitTrace: d.admitTrace, ConfigCandidate: d.configCandidate, Pages: d.pages, Extensions: d.installedExtensions, ExtensionKind: d.packageNamed, Toolbelt: belt, Git: d.git, Refusals: d.refusals, Config: d.configs, Version: d.o.Version, InstanceID: d.owner, CursorKey: d.cursorKey, Ingress: d.ingress, Scheduler: c.scheduler, Resolver: d.resolver, Secrets: d.secretStore(), SignIns: daemonSignIns{d}, Verifiers: d.verifier, StartVerifier: d.startVerifier, Checks: d.checks(), Releases: d.o.Releases,
		DeepChecks: d.packageChecks(true), Capacity: d.capacityPools, Annotate: d.annotate, Annotators: d.annotators, Describers: d.describers, Addresses: d.addresses, Choices: d.choices, Probe: d.runProbe, Actions: d.actions, Observer: d.pipeline, Attach: d.attach, ContainerAttach: d.containerAttach, ContainerDetach: d.containerDetach, StartTerminal: StartTerminal, Live: d.live, Continuity: continuity{d}, Eraser: workEraser{d, c}, Nudge: d.poke, SecretChanged: d.wakePackageTasks, Components: d.healthComponents, Phase: d.phase, Quiescence: d.quiescence, StopIfQuiescent: d.stopIfQuiescent, Drain: daemonDrain{d}, Backups: daemonBackups{d}, Portability: d.portability, RequestServed: d.requestServed, Diagnostic: func(code string) { d.report("audit", "", code); d.clear("audit", "") }, Unexplained: d.unexplained}); err != nil {
		return nil, err
	}
	return c, nil
}

// unexplained logs the error behind a request answered with a bare 503, under
// the request ID its caller was given, so the answer can be explained
// afterwards. An extension that runs as its own process keeps the reason in
// its own log, which the line then names. The error may quote what an
// operation was served, so it is scrubbed of that.
func (d *daemon) unexplained(x management.Unexplained) {
	attrs := []any{"request_id", x.RequestID, "route", x.Route}
	if x.Operation != "" {
		attrs = append(attrs, "operation", x.Operation)
	}
	if x.Execution != "" {
		attrs = append(attrs, "execution", string(x.Execution))
	}
	var kept *extproc.KeptError
	if errors.As(x.Err, &kept) && kept.Log != "" {
		attrs = append(attrs, "reason_in", kept.Log)
	}
	d.log.Warn("a request failed with an unexpected error; its caller was told only that storage or the runtime is unavailable", append(attrs, "error", runtime.ScrubString(x.Err.Error(), d.served.All()))...)
}

// checks are doctor's ordinary checks: none resolves a secret or calls a
// service (GET /doctor without check_secrets, and setup's doctor probe).
func (d *daemon) checks() []func(context.Context) runtime.Check {
	pipelineCheck := func(context.Context) runtime.Check {
		status, code, detail := d.pipeline.Health()
		return runtime.Check{Name: "telemetry", Status: status, Code: code, Detail: detail}
	}
	checks := append(append([]func(context.Context) runtime.Check{pipelineCheck}, d.packageChecks(false)...), d.filesystemCheck, d.webhookCheck, d.backupCheck, d.recoveryCheck, d.eventArchiveCheck, d.ownershipCheck, d.resourceCheck, d.executorStateCheck, d.capacityCheck, d.diagnosticsCheck, d.loopCheck, d.transactionsCheck, d.memoryCheck, d.metricsCheck, d.extensionCheck, d.trustCheck, d.grantCheck, d.referenceCheck, d.budgetsCheck, d.sandboxCheck, d.toolbeltCheck)
	if d.policy != nil {
		checks = append(checks, d.policyCheck)
	}
	if d.sharedState {
		checks = append(checks, d.artifactReachCheck)
	}
	return checks
}

// budgets maps settings.budgets onto the runtime's admission budgets.
func budgets(in []config.Budget) []runtime.Budget {
	out := make([]runtime.Budget, 0, len(in))
	for _, b := range in {
		out = append(out, runtime.Budget{Unit: b.Unit, Per: b.Per, Period: b.Period, ScopeID: domain.ID(b.Scope), Person: b.Person, Binding: b.Binding, IncludeChildren: b.IncludeChildren, Max: b.Max, WarnAt: b.WarnAt, PinnedMax: b.PinnedMax})
	}
	return out
}

// startFirst maps settings.start_first onto the runtime's start order.
func startFirst(s *config.Snapshot) []runtime.StartFirst {
	out := make([]runtime.StartFirst, 0, len(s.Settings.StartFirst))
	for _, f := range s.Settings.StartFirst {
		out = append(out, runtime.StartFirst{Scope: domain.ID(f.Scope), Binding: f.Binding})
	}
	return out
}

// finishFirst gives the scheduler each scope that finishes what it has
// started before it starts new Work, its own setting or an ancestor's.
func finishFirst(s *config.Snapshot) map[domain.ID]bool {
	out := map[domain.ID]bool{}
	for id, sc := range s.Scopes {
		if sc.FinishFirst {
			out[id] = true
		}
	}
	return out
}

// scopeLimits gives the scheduler each scope whose limits.concurrency
// narrows its parent's (or settings.concurrency at the root), or whose
// limits.finishing_slots do. The scheduler checks every ancestor, so an
// inherited limit needs no entry of its own.
func scopeLimits(s *config.Snapshot) map[domain.ID]int {
	out := map[domain.ID]int{}
	for id, sc := range s.Scopes {
		inherited, slots := s.Settings.Concurrency, 0
		if p, ok := s.Scopes[sc.ParentID]; ok {
			inherited, slots = p.Concurrency, p.FinishingSlots
		}
		if sc.Concurrency > 0 && (sc.Concurrency < inherited || sc.FinishingSlots < slots) {
			out[id] = sc.Concurrency
		}
	}
	return out
}

// finishingSlots gives the scheduler limits.finishing_slots of each scope
// scopeLimits gives it a limit for. An inherited one is its ancestor's to
// apply, as the limit is.
func finishingSlots(s *config.Snapshot) map[domain.ID]int {
	out := map[domain.ID]int{}
	for id := range scopeLimits(s) {
		if n := s.Scopes[id].FinishingSlots; n > 0 {
			out[id] = n
		}
	}
	return out
}

// admissionLimits gives the scheduler each scope's admission_limit, as
// validation narrowed it down the scope tree from settings.admission_limit.
// The field has no default, so a config that sets it nowhere caps nothing. The scheduler counts a scope's Work against every ancestor
// too, so a parent's limit bounds its descendants together.
func admissionLimits(s *config.Snapshot) map[domain.ID]int {
	out := map[domain.ID]int{}
	for id, sc := range s.Scopes {
		if sc.AdmissionLimit > 0 {
			out[id] = sc.AdmissionLimit
		}
	}
	return out
}

func (d *daemon) poke() {
	select {
	case d.nudge <- struct{}{}:
	default:
	}
}

// retryPolicy is storage.DefaultRetry for the daemon's store, logging a
// transaction that ran out of attempts: SQLite stayed busy past its busy
// timeout on every run, which is contention worth an operator's notice.
func (d *daemon) retryPolicy() storage.RetryPolicy {
	p := storage.DefaultRetry
	p.Observe = func(n int, final bool, err error) {
		if final {
			d.log.Warn("storage transaction aborted on every attempt", "attempts", n, "error", err.Error())
		}
	}
	return p
}

// report logs a diagnostic once per subject until its code changes, so a
// persistently ineligible item does not flood the log on every pass. A
// cause (runtime.FailureCause: a refusal's code and message) is logged with
// it, so the log says what went wrong, not only that something did. The
// cause stays in the log: it may quote anything an error carried, so the
// management API never shows it (see reportIn for what it does show).
func (d *daemon) report(kind string, subject domain.ID, code string, cause ...string) {
	d.reportIn(kind, subject, diagnosis{}, code, cause...)
}

// reportIn is report with what the reporter knows of the subject beyond its
// ID: the Scope it belongs to and a detail safe to show an operator
// (diagnosis). A diagnostic that isn't an ordinary hold (holdCode) is
// logged at WARN: it is why Work doesn't start or Events don't arrive.
func (d *daemon) reportIn(kind string, subject domain.ID, about diagnosis, code string, cause ...string) {
	key := kind + "\x00" + string(subject)
	d.mu.Lock()
	same := d.reported[key] == code
	if code == "" {
		delete(d.reported, key)
		delete(d.reportedAt, key)
		delete(d.diagnosed, key)
	} else {
		now := d.now()
		d.reported[key] = code
		d.reportedAt[key] = now
		if d.diagnosed == nil {
			d.diagnosed = map[string]diagnosis{}
		}
		if prior, ok := d.diagnosed[key]; same && ok {
			about.since = prior.since
		} else {
			about.since = now
		}
		d.diagnosed[key] = about
	}
	d.mu.Unlock()
	if !same && code != "" {
		attrs := []any{"kind", kind, "id", string(subject), "code", code}
		if about.scope != "" {
			attrs = append(attrs, "scope", string(about.scope))
		}
		if len(cause) > 0 && cause[0] != "" {
			attrs = append(attrs, "cause", cause[0])
		}
		if holdCode(code) {
			d.log.Info("runtime diagnostic", attrs...)
		} else {
			d.log.Warn("runtime diagnostic", attrs...)
		}
	}
}

// goSafe runs fn on its own goroutine, counted in d.wg. A panic in it (in
// an extension's projection or task, say) is recovered and logged with its
// stack instead of taking the daemon down; the next pass runs it again.
func (d *daemon) goSafe(kind string, fn func()) {
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		defer func() {
			if v := recover(); v != nil {
				d.log.Error("recovered from a panic", "kind", kind, "panic", fmt.Sprint(v), "stack", string(debug.Stack()))
				d.report(kind, "", "panic")
			}
		}()
		fn()
	}()
}

func (d *daemon) clear(kind string, subject domain.ID) {
	d.mu.Lock()
	delete(d.reported, kind+"\x00"+string(subject))
	delete(d.reportedAt, kind+"\x00"+string(subject))
	delete(d.diagnosed, kind+"\x00"+string(subject))
	d.mu.Unlock()
}

// reportedPerRecord are the diagnostic kinds whose subject is one Event,
// Work, execution or intent. There is no end to those, so their keys are
// pruned once they go unreported; every other kind's subject is a
// connection, extension or the daemon itself, a set the config bounds.
var reportedPerRecord = map[string]bool{"route": true, "start": true, "stop": true, "renew": true, "observe": true, "poll": true, "control": true}

// reportedTTL is how long a per-record diagnostic is remembered after it was
// last reported. A condition that persists is reported again on every pass
// and stays; one that stopped (the Work finished, the Event routed) goes.
const reportedTTL = time.Hour

// pruneReported drops per-record diagnostics not reported within
// reportedTTL, so the map follows the live problems, not every Event and
// Work the daemon has ever had trouble with.
func (d *daemon) pruneReported() {
	cutoff := d.now().Add(-reportedTTL)
	d.mu.Lock()
	defer d.mu.Unlock()
	for key, at := range d.reportedAt {
		kind, subject, _ := strings.Cut(key, "\x00")
		if subject != "" && reportedPerRecord[kind] && at.Before(cutoff) {
			delete(d.reported, key)
			delete(d.reportedAt, key)
			delete(d.diagnosed, key)
		}
	}
}

// eventArchive is the open event archive, a nil interface when there is none
// (a daemon built by a test), which every reader treats as no archive.
// toolbeltArtifacts is the store the toolbelt keeps the files executions
// send and operations hand back in, nil (a nil interface) when there is none.
func (d *daemon) toolbeltArtifacts() storage.Artifacts {
	if d.artifacts == nil {
		return nil
	}
	return d.artifacts
}

func (d *daemon) eventArchive() storage.EventArchive {
	if d.events == nil {
		return nil
	}
	return d.events
}

// keptFinished converts settings.kept_finished_days to a duration, capped at
// a century so the largest setting the config allows doesn't overflow.
func keptFinished(days int) time.Duration {
	return time.Duration(min(days, 36500)) * 24 * time.Hour
}
