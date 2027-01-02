// Package git is the optional Git workspace resource provider. It gives an
// execution the scope's main checkout (shared), a branch worktree private to
// one Work and reused by its attempts (work), a separate clone on such a
// branch that shares nothing writable with the checkout (clone), or a
// detached worktree at the base branch's remote head private to one
// execution (fresh). It copies
// configured files (.env), runs setup when its inputs changed, supplies the
// provider environment layer (opted-in .env, signing policy) and cleans up
// from durable owner state. Core never imports it; executors reach it only
// through the public extension.ResourceBroker.
//
// Every lease is recorded in the provider's private ledger before anything is
// created, so a crash at any point leaves a lease Reconcile can release or
// remove. Shared checkouts are never reset, stashed or rebased.
package git

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// Lease states.
const (
	stateAcquiring = "acquiring"
	// statePreparing is a workspace that is whole, but that no run was given
	// yet: its files are being copied in and its setup run. The next
	// acquisition reuses it and runs setup again.
	statePreparing     = "preparing"
	stateActive        = "active"
	stateSetupFailed   = "setup_failed"
	stateRetained      = "retained"
	stateCleanupFailed = "cleanup_failed"
	// stateSetAside is a workspace moved out of its lease's way (setAside),
	// which no lease holds and nothing removes.
	stateSetAside = "set_aside"
)

// Why what is at a lease's path may not be whole (lease.Partial).
const (
	partialMaking   = "making"
	partialRemoving = "removing"
)

// Options configure one provider registration.
type Options struct {
	// StateDir is a private absolute directory for the ledger and workspaces.
	StateDir string
	// BaseDir resolves relative checkout paths (the config file's directory).
	BaseDir string
	// Now is the wall clock for retention (default time.Now).
	Now func() time.Time
	// Environ supplies the provider's own environment (default os.Environ).
	// Out of process it is sanitized; an acquisition adds the host's
	// values of its binding's pass_env (ResourceAcquisition.HostEnv).
	Environ func() []string
	// Git is the git binary (default "git").
	Git string
	// DiskSpace measures free space before a work, fresh or clone workspace
	// is made (default: the filesystem's own figures).
	DiskSpace DiskSpaceFunc
	// Log is told what Reconcile did that an operator may have to act on
	// (default: nothing).
	Log func(string)
}

// Provider implements extension.ResourceProvider.
type Provider struct {
	o     Options
	mu    sync.Mutex
	locks map[string]*sync.Mutex
	// sites resolves the sites leases are at (UseSites).
	sites extension.SiteResolver
	// reconcileBound replaces the deadline of one lease's site commands in
	// Reconcile, so a test can end it without waiting on real time.
	reconcileBound func(context.Context) (context.Context, context.CancelFunc)
	// lookBound replaces the deadline of a look upstream, likewise.
	lookBound func(context.Context) (context.Context, context.CancelFunc)
	// stopWithin stops what runs from a workspace that is about to go
	// (killWithin), so a test of other things needn't list every process.
	stopWithin func(path string)
	// storeFills are the copies in sites' stores being filled now, each
	// closed once it has been, and storeFailed when one last couldn't be
	// (storeUse.fill). Both are only this process's: another daemon that
	// fills the same copy costs time and nothing else.
	storeFills  map[string]chan struct{}
	storeFailed map[string]time.Time
}

// commitID is a commit's full ID, which names a version (Provider.snapshot).
var commitID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

var refName = regexp.MustCompile(`^(shared|work|fresh|clone)-[0-9a-f]{32}$`)

// New validates options and creates the private state directories.
func New(o Options) (*Provider, error) {
	if !filepath.IsAbs(o.StateDir) {
		return nil, errors.New("git provider state directory must be absolute")
	}
	if o.BaseDir != "" && !filepath.IsAbs(o.BaseDir) {
		return nil, errors.New("git provider base directory must be absolute")
	}
	for _, dir := range []string{o.StateDir, filepath.Join(o.StateDir, "leases"), filepath.Join(o.StateDir, "workspaces")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Environ == nil {
		o.Environ = os.Environ
	}
	if o.Git == "" {
		o.Git = "git"
	}
	if o.DiskSpace == nil {
		o.DiskSpace = diskSpace
	}
	if o.Log == nil {
		o.Log = func(string) {}
	}
	return &Provider{o: o, locks: map[string]*sync.Mutex{}, stopWithin: killWithin, storeFills: map[string]chan struct{}{}, storeFailed: map[string]time.Time{}}, nil
}

// lock serializes work on one key (a lease or a repository).
func (p *Provider) lock(key string) func() {
	p.mu.Lock()
	m := p.locks[key]
	if m == nil {
		m = &sync.Mutex{}
		p.locks[key] = m
	}
	p.mu.Unlock()
	m.Lock()
	return m.Unlock
}

// lease is one ledger record. Env values are never stored.
type lease struct {
	Ref        string                  `json:"ref"`
	Mode       string                  `json:"mode"`
	State      string                  `json:"state"`
	Owner      extension.ResourceOwner `json:"owner"`
	Holders    []domain.ID             `json:"holders,omitempty"`
	Checkout   string                  `json:"checkout"`
	Repository string                  `json:"repository,omitempty"`
	// Site is the site the workspace is at (Resource.Site), "" for the
	// host: Path is a path there.
	Site   string   `json:"site,omitempty"`
	Path   string   `json:"path"`
	Remote string   `json:"remote"`
	Base   string   `json:"base,omitempty"`
	Branch string   `json:"branch,omitempty"`
	Sign   bool     `json:"sign,omitempty"`
	DotEnv bool     `json:"dotenv,omitempty"`
	Copy   []string `json:"copy,omitempty"`
	// RetainSeconds is the config's retain_failed_seconds; 0 keeps no failed
	// run's workspace (retention).
	RetainSeconds int64 `json:"retain_seconds"`
	// ReadOnly says every run that had the workspace was signed in only to
	// read (extension.ResourceAcquisition.ReadOnly), so nothing in it is work
	// to keep: it isn't retained for what it holds, or reported lost.
	ReadOnly bool `json:"read_only,omitempty"`
	// moved is set by load on a lease whose workspace came with a moved
	// state directory. It isn't stored: saving records the new Path.
	moved bool
	// Partial says that what is at Path may not be whole. It is saved before
	// a workspace is made (partialMaking) and before one on the host is
	// removed (partialRemoving), and cleared once one is made, so a daemon
	// that ends partway leaves it set. No run is given such a workspace
	// (whole). No run ever had one that was being made, so it is cleared.
	// Reconcile finishes a removal, whose commits were saved, but an
	// acquisition that comes first sets what is left aside.
	Partial string `json:"partial,omitempty"`
	// Unused says no run was given the workspace since it was made, as when
	// its setup was cut off. The acquisition that hands it over then says it
	// was made (extension.Resource.Created), or a run would never hear that it
	// stands in for one that was lost.
	Unused   bool   `json:"unused,omitempty"`
	Code     string `json:"code,omitempty"`
	Attempts int    `json:"cleanup_attempts,omitempty"`
	// NextAttempt is when a site lease whose cleanup failed is tried
	// again (siteBackoff), and RetentionOver that the workspace goes whatever
	// it holds when its removal is tried again, since its retention ended. A
	// run that goes on in it clears it. On the host, a daemon from before
	// Partial said with it that a clone's commits were saved.
	NextAttempt   time.Time `json:"next_attempt,omitempty"`
	RetentionOver bool      `json:"retention_over,omitempty"`
	// Checked is what a site lease's workspace held when it was last
	// looked at before its site might go, nil when it hasn't been, and
	// CheckFailed why the last look failed, if it did. Leaving
	// says the site might have gone since, so Reconcile asks. SiteGone says
	// it has, while the Work the lease is of goes on: nothing is there any
	// more, and the Work's next attempt makes the workspace elsewhere.
	Checked     *siteCheck `json:"checked,omitempty"`
	CheckFailed string     `json:"check_failed,omitempty"`
	Leaving     bool       `json:"site_leaving,omitempty"`
	SiteGone    bool       `json:"site_gone,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	RetainUntil time.Time  `json:"retain_until,omitempty"`
}

// whole reports whether the ledger says that what is at the lease's path was
// finished and hasn't begun to be removed. Looking there can't say so: git
// finds a repository in half a clone. What it can't vouch for isn't whole: a
// daemon from before Partial left a lease acquiring while it made the
// workspace, though also while it took one over, and cleanup_failed, with no
// holder, when it couldn't clear one it had given up making.
func (l lease) whole() bool {
	switch {
	case l.Partial != "", l.State == stateAcquiring:
		return false
	case l.State == stateCleanupFailed:
		return len(l.Holders) > 0 && (l.Site != "" || !l.RetentionOver)
	}
	return true
}

// retention is how long the workspace stays once it is retained. With a
// RetainSeconds of 0 one is only ever retained for what would go with it, or
// for an owner the host doesn't know, and that is kept for the default time.
func (l lease) retention() time.Duration {
	if l.RetainSeconds == 0 {
		return defaultRetainSeconds * time.Second
	}
	return time.Duration(l.RetainSeconds) * time.Second
}

// making records that a workspace is about to be made at the lease's path, and
// made that it is whole.
func (p *Provider) making(l *lease) error {
	l.State, l.Partial = stateAcquiring, partialMaking
	return p.save(l)
}

func (p *Provider) made(l *lease) error {
	l.State, l.Partial, l.Unused = statePreparing, "", true
	return p.save(l)
}

// removing records that the workspace is about to be removed. A directory no
// lease holds (sweepOrphan) has no record, and none is made.
func (p *Provider) removing(l *lease) error {
	if l.Partial != "" || l.State == "" {
		return nil
	}
	l.Partial = partialRemoving
	return p.save(l)
}

// workspace is Resource.Data (WorkspaceSchema).
type workspace struct {
	Mode     string `json:"mode"`
	Dir      string `json:"dir"`
	Remote   string `json:"remote"`
	Base     string `json:"base,omitempty"`
	Branch   string `json:"branch,omitempty"`
	Head     string `json:"head,omitempty"`
	Reused   bool   `json:"reused,omitempty"`
	Dirty    int    `json:"dirty,omitempty"`
	SetupRan bool   `json:"setup_ran,omitempty"`
	// Seeded says a clone at a site started from the copy its store keeps
	// (storeUse).
	Seeded bool `json:"seeded,omitempty"`
	// created says this acquisition made it, and unused that an earlier one
	// did, for no run (lease.Unused): extension.Resource.Created is either.
	// snapshot is the version it holds (Provider.snapshot). latest is
	// the newest upstream, when the acquisition fetched and so knows it.
	created, unused  bool
	snapshot, latest string
	Sync
}

// perWork reports whether a mode's lease belongs to its Work, reused by each
// attempt, rather than to one execution.
func perWork(mode string) bool { return mode == extension.ResourceWork || mode == ModeClone }

func refFor(mode string, o extension.ResourceOwner) string {
	key := string(o.ScopeID) + "\x00" + string(o.ExecutionID)
	if perWork(mode) {
		key = string(o.ScopeID) + "\x00" + string(o.WorkID)
	}
	sum := sha256.Sum256([]byte(mode + "\x00" + key))
	return mode + "-" + hex.EncodeToString(sum[:16])
}

func (p *Provider) leasePath(ref string) string {
	return filepath.Join(p.o.StateDir, "leases", ref+".json")
}

func (p *Provider) load(ref string) (lease, bool, error) {
	var l lease
	b, err := os.ReadFile(p.leasePath(ref))
	if errors.Is(err, os.ErrNotExist) {
		return l, false, nil
	} else if err != nil {
		return l, false, err
	}
	if err = json.Unmarshal(b, &l); err != nil || l.Ref != ref {
		return l, false, fmt.Errorf("git provider: unreadable lease %s", ref)
	}
	// A state directory that was moved carries its workspaces, while the
	// ledger still names where they were.
	if l.Site == "" && l.Path != "" && l.Mode != extension.ResourceShared && !p.owned(l.Path) {
		here := filepath.Join(p.o.StateDir, "workspaces", ref)
		if has, err := present(here); err != nil {
			return l, false, err
		} else if has {
			l.Path, l.moved = here, true
		}
	}
	return l, true, nil
}

// reattach makes a moved workspace usable where it now is. A clone stands
// alone. A worktree's links to its checkout hold absolute paths, which git
// repairs while the checkout still has the worktree's record. It reports
// false when the workspace can't be reattached; an error means git couldn't
// say.
func (p *Provider) reattach(ctx context.Context, checkout string, l *lease) (bool, error) {
	ok, err := p.valid(ctx, l.Mode, checkout, l.Path)
	if ok || err != nil {
		return ok, err
	}
	if l.Mode == ModeClone {
		return false, nil
	}
	if has, err := present(checkout); err != nil || !has {
		return false, err
	}
	if _, err := p.git(ctx, checkout, "worktree", "repair", l.Path); err != nil {
		if answered(err) {
			return false, nil
		}
		return false, err
	}
	return p.valid(ctx, l.Mode, checkout, l.Path)
}

// save writes a lease atomically and durably.
func (p *Provider) save(l *lease) error {
	l.UpdatedAt = p.o.Now().UTC()
	if l.CreatedAt.IsZero() {
		l.CreatedAt = l.UpdatedAt
	}
	b, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return err
	}
	path := p.leasePath(l.Ref)
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err = f.Write(append(b, '\n')); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return syncDir(filepath.Dir(path))
}

func (p *Provider) drop(ref string) error {
	if err := os.Remove(p.leasePath(ref)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncDir(filepath.Join(p.o.StateDir, "leases"))
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	_ = d.Sync()
	return nil
}

func (p *Provider) leases() ([]lease, error) {
	entries, err := os.ReadDir(filepath.Join(p.o.StateDir, "leases"))
	if err != nil {
		return nil, err
	}
	var out []lease
	for _, e := range entries {
		ref, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !refName.MatchString(ref) {
			continue
		}
		if l, ok, err := p.load(ref); err == nil && ok {
			out = append(out, l)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Ref < out[j].Ref })
	return out, nil
}

// checkoutPath is where cfg's checkout is, a relative one from the base
// directory.
func (p *Provider) checkoutPath(cfg Config) string {
	if filepath.IsAbs(cfg.Checkout) {
		return filepath.Clean(cfg.Checkout)
	}
	return filepath.Join(p.o.BaseDir, cfg.Checkout)
}

func (p *Provider) checkout(ctx context.Context, cfg Config) (string, error) {
	dir := p.checkoutPath(cfg)
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("%w: relative checkout without a base directory", extension.ErrInvalid)
	}
	top, err := p.toplevel(ctx, dir)
	if err != nil {
		if notRepository(err) {
			return "", fmt.Errorf("%w: checkout is not the root of a git work tree", extension.ErrInvalid)
		}
		return "", fmt.Errorf("couldn't read the checkout: %w", err)
	}
	return top, nil
}

// Acquire returns the owner's lease for the requested mode, creating the
// workspace only when none exists. See extension.ResourceProvider.
func (p *Provider) Acquire(ctx context.Context, a extension.ResourceAcquisition) (extension.Resource, error) {
	ctx, log := withOutageLog(withHostEnv(ctx, a.HostEnv))
	cfg, err := ParseConfig(a.Config.Data)
	if err != nil {
		return extension.Resource{}, errors.Join(extension.ErrInvalid, err)
	}
	res, err := p.acquire(ctx, cfg, a)
	return res, authored(p.asOutage(ctx, cfg, log, err))
}

// ownCause are the errors that say themselves why an acquisition failed.
var ownCause = []error{extension.ErrResourceSetup, extension.ErrResourceExhausted, extension.ErrResourceVersion, extension.ErrInvalid, extension.ErrUnsupported, extension.ErrSiteUnavailable, extension.ErrOutage, context.Canceled, context.DeadlineExceeded}

// authored is err as an acquisition's caller is given it. What git said, its
// credentials taken out, is the reason: unauthored it would cross from this
// package as an internal error, and neither the run's history nor an agent that
// asked for the workspace would know why it has none.
func authored(err error) error {
	var git *gitError
	var site *siteError
	if !errors.As(err, &git) && !errors.As(err, &site) {
		return err
	}
	for _, known := range ownCause {
		if errors.Is(err, known) {
			return err
		}
	}
	return &extension.OperationError{Code: "workspace_failed", Message: firstLine(redact(err.Error()))}
}

func (p *Provider) acquire(ctx context.Context, cfg Config, a extension.ResourceAcquisition) (extension.Resource, error) {
	mode := a.Request.Mode
	if mode == "" {
		mode = cfg.Mode
	}
	if v := a.Request.Version; v != "" && !commitID.MatchString(v) {
		return extension.Resource{}, fmt.Errorf("%w: a version is a commit's full ID", extension.ErrInvalid)
	}
	o := a.Owner
	if o.ScopeID == "" || o.WorkID == "" || o.ExecutionID == "" {
		return extension.Resource{}, fmt.Errorf("%w: resource owner", extension.ErrInvalid)
	}
	prm, err := parseParams(a.Request.Params.Data)
	if err != nil {
		return extension.Resource{}, err
	}
	// A sandboxed binding takes only a clone without setup: refused before
	// anything is made or run.
	if a.Request.Sandboxed {
		if err := ValidateSandbox(a.Config.Data, mode); err != nil {
			return extension.Resource{}, fmt.Errorf("%w: %v", extension.ErrUnsupported, err)
		}
	}
	if cfg.Repository != "" {
		switch {
		case a.Site == nil:
			return extension.Resource{}, fmt.Errorf("%w: a git resource with a repository is cloned on the machine the run executes on, so its binding needs a container whose provider places launches", extension.ErrUnsupported)
		case mode != ModeClone:
			return extension.Resource{}, fmt.Errorf("%w: a repository is cloned where the run executes, so its mode is clone", extension.ErrUnsupported)
		}
		return p.atSite(ctx, cfg, prm, a)
	}
	checkout, err := p.checkout(ctx, cfg)
	if err != nil {
		return extension.Resource{}, err
	}
	switch mode {
	case extension.ResourceShared:
		return p.shared(ctx, cfg, checkout, a)
	case extension.ResourceWork, ModeClone:
		return p.work(ctx, cfg, checkout, mode, prm, a)
	case extension.ResourceFresh:
		return p.fresh(ctx, cfg, checkout, a)
	}
	return extension.Resource{}, fmt.Errorf("%w: git resource mode", extension.ErrUnsupported)
}

func newLease(ref, mode string, cfg Config, checkout string, o extension.ResourceOwner) lease {
	return lease{Ref: ref, Mode: mode, State: stateAcquiring, Owner: o, Checkout: checkout, Remote: cfg.Remote, Sign: cfg.Sign, DotEnv: cfg.DotEnv, Copy: cfg.Copy, RetainSeconds: cfg.RetainFailedSeconds}
}

// remadeNote is what an agent is told went with a workspace that was lost
// (extension.Resource.RemadeNote).
const remadeNote = "Files you hadn't committed are gone, and so are commits you hadn't pushed, unless `git log` still shows them."

// remadeReadNote is remadeNote for a run that can't push.
const remadeReadNote = "Anything you wrote in it is gone."

func resource(l lease, w workspace) extension.Resource {
	w.Mode, w.Dir, w.Remote, w.Base, w.Branch = l.Mode, l.Path, l.Remote, l.Base, l.Branch
	data, _ := json.Marshal(w)
	line := ""
	if perWork(l.Mode) {
		line = l.Branch
	}
	res := extension.Resource{Kind: "workspace", Line: line, Created: w.created || w.unused, RemadeNote: remadeNote, Snapshot: w.snapshot, Latest: w.latest, Ref: l.Ref, Dir: l.Path, Env: environment(l.Checkout, l.DotEnv, l.Sign), Data: domain.Payload{Schema: WorkspaceSchema, Data: data}, Summary: summary(w)}
	// The host-side needs make directories in the clone, which for one at
	// a site would put them on the host.
	if l.Site != "" {
		res.Site, res.Sandbox = l.Site, siteSandboxNeeds(l.Path)
		res.Summary += " at " + l.Site
	} else {
		res.Sandbox = sandboxNeeds(l)
	}
	if l.ReadOnly {
		res.RemadeNote = remadeReadNote
	}
	return res
}

// sandboxNeeds is what a sandbox must allow for a clone (B09): the clone
// writable, but never the files that make git run a program (its config,
// with any include it names, hooks and info), which the host-side git
// reads. A worktree commits through the checkout's .git
// and the shared mode is the checkout, so they can't be used in a sandbox.
func sandboxNeeds(l lease) *extension.SandboxNeeds {
	if l.Mode != ModeClone {
		return nil
	}
	return CloneSandboxNeeds(l.Path)
}

// CloneSandboxNeeds is what a sandbox needs to use the clone at dir. The
// hooks and info directories are made if missing, so a sandbox that can't
// protect a path that doesn't exist (bubblewrap) still covers them. A
// commondir file can't be protected that way (a placeholder breaks git), so
// the provider's own git pins GIT_COMMON_DIR instead (cloneDirs).
func CloneSandboxNeeds(dir string) *extension.SandboxNeeds {
	git := filepath.Join(dir, ".git")
	for _, d := range []string{"hooks", "info"} {
		_ = os.MkdirAll(filepath.Join(git, d), 0o755)
	}
	return &extension.SandboxNeeds{Write: []string{dir}, ReadOnly: []string{
		filepath.Join(git, "config"), filepath.Join(git, "hooks"), filepath.Join(git, "info")}}
}

// summary is the workspace in one line for run history (05-02).
func summary(w workspace) string {
	remote := w.Remote + "/" + w.Base
	switch w.Mode {
	case extension.ResourceShared:
		s := "main checkout"
		switch {
		case w.Updated > 0:
			s += fmt.Sprintf(", fast-forwarded %d commit(s) to %s", w.Updated, remote)
		case w.Behind > 0:
			s += fmt.Sprintf(", %d commit(s) behind %s: %s", w.Behind, remote, w.Stale)
		case w.Stale != "":
			s += ", " + w.Stale
		default:
			s += ", up to date with " + remote
		}
		if w.Dirty > 0 {
			s += fmt.Sprintf(", %d uncommitted path(s)", w.Dirty)
		}
		return s
	case extension.ResourceFresh:
		return "fresh worktree at " + remote + " " + w.Head[:min(7, len(w.Head))]
	}
	s := "worktree on branch " + w.Branch
	if w.Mode == ModeClone {
		s = "clone on branch " + w.Branch
	}
	if w.Seeded {
		s += ", from a kept copy"
	}
	if w.Reused {
		s += ", reused"
	}
	if w.Dirty > 0 {
		s += fmt.Sprintf(", %d uncommitted path(s) inherited", w.Dirty)
	}
	return s
}

// shared hands out the main checkout. The first user catches it up with a
// fast-forward only; while another execution uses it, it is only compared,
// and the run is told how far behind it is and why.
func (p *Provider) shared(ctx context.Context, cfg Config, checkout string, a extension.ResourceAcquisition) (extension.Resource, error) {
	ref := refFor(extension.ResourceShared, a.Owner)
	defer p.lock(ref)()
	l, ok, err := p.load(ref)
	if err != nil {
		return extension.Resource{}, err
	}
	if !ok {
		l = newLease(ref, extension.ResourceShared, cfg, checkout, a.Owner)
	}
	l.State, l.Path = stateActive, checkout
	if l.Base, err = p.base(ctx, cfg, checkout); err != nil {
		return extension.Resource{}, err
	}
	if err = p.save(&l); err != nil {
		return extension.Resource{}, err
	}
	defer p.lock("repo:" + checkout)()
	var others []string
	all, err := p.leases()
	if err != nil {
		return extension.Resource{}, err
	}
	for _, x := range all {
		if x.Mode == extension.ResourceShared && x.Ref != ref && x.Checkout == checkout && x.State == stateActive && !over(ctx, a.Status, x.Owner) {
			others = append(others, x.Ref)
		}
	}
	var w workspace
	if len(others) > 0 {
		w.Sync = p.behind(ctx, checkout, cfg.Remote, l.Base)
		if w.Behind > 0 && w.Stale == "" {
			w.Stale = "another execution is using the checkout"
		}
	} else {
		w.Sync = p.catchUp(ctx, checkout, cfg.Remote, l.Base)
	}
	w.Head, w.snapshot = p.head(ctx, checkout), p.snapshot(ctx, checkout, cfg.Remote, l.Base)
	if !strings.HasPrefix(w.Stale, "couldn't ") {
		w.latest = p.fetched(ctx, checkout, cfg.Remote, l.Base, w.snapshot)
	}
	if w.Dirty, err = p.dirty(ctx, checkout, nil); err != nil {
		return extension.Resource{}, err
	}
	log := a.Request.Log
	switch {
	case w.Updated > 0:
		logf(log, "fast-forwarded the checkout %d commit(s) to %s/%s", w.Updated, cfg.Remote, l.Base)
	case w.Behind > 0:
		logf(log, "running %d commit(s) behind %s/%s: %s", w.Behind, cfg.Remote, l.Base, w.Stale)
	case w.Stale != "":
		logf(log, "%s", w.Stale)
	}
	if w.Dirty > 0 {
		logf(log, "the checkout has %d uncommitted path(s); they were left untouched", w.Dirty)
	}
	return resource(l, w), nil
}

// over reports whether the host says the execution holding a shared lease has
// finished with it, so the lease only waits for a pass to drop it. Without an
// answer the execution may still be running.
func over(ctx context.Context, status extension.ResourceStatusFunc, o extension.ResourceOwner) bool {
	if status == nil {
		return false
	}
	st, err := status(ctx, o)
	return err == nil && sharedOver(st)
}

// sharedOver reports whether an owner in this state no longer uses the
// checkout it shared.
func sharedOver(st extension.ResourceOwnerStatus) bool { return !st.Known || st.ExecutionDone }

// fresh creates a detached worktree at the base branch's remote head for one
// execution; acquiring again (a resumed segment) reuses it.
func (p *Provider) fresh(ctx context.Context, cfg Config, checkout string, a extension.ResourceAcquisition) (extension.Resource, error) {
	ref := refFor(extension.ResourceFresh, a.Owner)
	defer p.lock(ref)()
	log := a.Request.Log
	l, ok, err := p.load(ref)
	if err != nil {
		return extension.Resource{}, err
	}
	var w workspace
	reuse, err := p.reusable(ctx, extension.ResourceFresh, checkout, ok, &l)
	if err != nil {
		return extension.Resource{}, err
	}
	if reuse {
		w.Reused, w.unused = true, l.Unused
		logf(log, "reusing %s", l.Path)
	} else {
		if err = p.makeWay(ctx, ref, extension.ResourceFresh, checkout, ok, l, log); err != nil {
			return extension.Resource{}, err
		}
		l = newLease(ref, extension.ResourceFresh, cfg, checkout, a.Owner)
		l.ReadOnly = a.ReadOnly
		l.Path = filepath.Join(p.o.StateDir, "workspaces", ref)
		if err = p.making(&l); err != nil {
			return extension.Resource{}, err
		}
		if err = p.createFresh(ctx, cfg, checkout, a.Request.Version, &l); err == nil {
			err = p.made(&l)
		}
		if err != nil {
			p.abandon(ctx, &l, log, err)
			return extension.Resource{}, err
		}
		w.created = true
		logf(log, "checked out %s/%s at %s in %s", cfg.Remote, l.Base, p.head(ctx, l.Path), l.Path)
	}
	return p.prepare(ctx, cfg, &l, w, a.Request)
}

func (p *Provider) createFresh(ctx context.Context, cfg Config, checkout, version string, l *lease) error {
	defer p.lock("repo:" + checkout)()
	var err error
	if l.Base, err = p.base(ctx, cfg, checkout); err != nil {
		return err
	}
	if _, err := p.git(ctx, checkout, "fetch", "-q", cfg.Remote, l.Base); err != nil {
		return err
	}
	start := cfg.Remote + "/" + l.Base
	if version != "" {
		if err := p.hasVersion(ctx, checkout, cfg.Remote, version); err != nil {
			return err
		}
		start = version
	}
	if err := p.roomFor(ctx, cfg, l, start); err != nil {
		return err
	}
	_, err = p.git(ctx, checkout, "worktree", "add", "-q", "--detach", l.Path, start)
	return err
}

// work creates or reuses the Work's branch worktree (work) or clone (clone).
// An existing one is never reset: local edits and commits stay, and the run
// is told about them.
func (p *Provider) work(ctx context.Context, cfg Config, checkout, mode string, prm params, a extension.ResourceAcquisition) (extension.Resource, error) {
	ref := refFor(mode, a.Owner)
	defer p.lock(ref)()
	log := a.Request.Log
	l, ok, err := p.load(ref)
	if err != nil {
		return extension.Resource{}, err
	}
	branch := prm.Branch
	if branch == "" {
		branch = strings.NewReplacer("{work}", sanitize(string(a.Owner.WorkID)), "{scope}", sanitize(string(a.Owner.ScopeID))).Replace(cfg.BranchTemplate)
	}
	var w workspace
	reuse, err := p.reusable(ctx, mode, checkout, ok, &l)
	if err != nil {
		return extension.Resource{}, err
	}
	if reuse {
		w.Reused, w.unused = true, l.Unused
		if branch != l.Branch {
			logf(log, "keeping the existing branch %s (requested %s)", l.Branch, branch)
		}
		logf(log, "reusing %s on %s", l.Path, l.Branch)
		l.Owner, l.RetentionOver = a.Owner, false
		l.ReadOnly = l.ReadOnly && a.ReadOnly
	} else {
		if err = p.makeWay(ctx, ref, mode, checkout, ok, l, log); err != nil {
			return extension.Resource{}, err
		}
		holders, created := l.Holders, l.CreatedAt
		l = newLease(ref, mode, cfg, checkout, a.Owner)
		l.Holders, l.CreatedAt, l.Branch, l.ReadOnly = holders, created, branch, a.ReadOnly
		l.Path = filepath.Join(p.o.StateDir, "workspaces", ref)
		// Another Work's workspace is moved here whole, with what its agent
		// left in it, so it is never recorded as one being made.
		l.State = statePreparing
		if err = p.save(&l); err != nil {
			return extension.Resource{}, err
		}
		took, err := p.takeOver(ctx, cfg, checkout, &l, log)
		if err != nil {
			// Nothing was made, so anything at the path is the other Work's
			// workspace: the lease stays with it.
			logf(log, "%s", err)
			if has, perr := present(l.Path); perr == nil && !has {
				_ = p.drop(l.Ref)
			}
			return extension.Resource{}, err
		}
		if !took {
			if err = p.making(&l); err != nil {
				return extension.Resource{}, err
			}
			if mode == ModeClone {
				err = p.createClone(ctx, cfg, checkout, a.Request.Version, &l, log)
			} else {
				err = p.createWork(ctx, cfg, checkout, a.Request.Version, &l, log)
			}
			if err == nil {
				err = p.made(&l)
			}
		}
		if err != nil {
			p.abandon(ctx, &l, log, err)
			return extension.Resource{}, err
		}
		w.Reused, w.created = took, !took
	}
	if !slices.Contains(l.Holders, a.Owner.ExecutionID) {
		l.Holders = append(l.Holders, a.Owner.ExecutionID)
	}
	l.Sign, l.DotEnv, l.Copy, l.RetainSeconds = cfg.Sign, cfg.DotEnv, cfg.Copy, cfg.RetainFailedSeconds
	if w.Dirty, err = p.dirty(ctx, l.Path, cfg.Copy); err != nil {
		return extension.Resource{}, err
	}
	if w.Dirty > 0 {
		logf(log, "the workspace has %d uncommitted path(s) from earlier runs; they were kept", w.Dirty)
	}
	return p.prepare(ctx, cfg, &l, w, a.Request)
}

// takeOver hands this lease the workspace of another Work that still has the
// branch checked out, when that Work ended without completing and its
// workspace is retained (a Work cancelled, then started again for the same
// issue). The worktree or clone is moved to this lease's path with its edits
// and commits, and the old lease is dropped. A holder that is not retained fails
// naming its Work. It reports false when no workspace of the provider holds
// the branch.
func (p *Provider) takeOver(ctx context.Context, cfg Config, checkout string, l *lease, log io.Writer) (bool, error) {
	all, err := p.leases()
	if err != nil {
		return false, err
	}
	for _, x := range all {
		if x.Ref == l.Ref || x.Mode != l.Mode || x.Checkout != checkout || x.Branch != l.Branch {
			continue
		}
		if took, err := p.takeOverFrom(ctx, cfg, checkout, x.Ref, l, log); took || err != nil {
			return took, err
		}
	}
	return false, nil
}

func (p *Provider) takeOverFrom(ctx context.Context, cfg Config, checkout, ref string, l *lease, log io.Writer) (bool, error) {
	defer p.lock(ref)()
	x, ok, err := p.load(ref)
	if err != nil || !ok || x.Path == "" || x.Partial != "" || !p.owned(x.Path) {
		return false, err
	}
	if ok, err := p.valid(ctx, x.Mode, checkout, x.Path); err != nil || !ok {
		return false, err
	}
	if head, err := p.git(ctx, x.Path, "symbolic-ref", "-q", "HEAD"); err != nil && !answered(err) {
		return false, err
	} else if err != nil || head != "refs/heads/"+l.Branch {
		return false, nil
	}
	if x.State != stateRetained {
		return false, fmt.Errorf("branch %s is checked out in the workspace of work %s (%s)", l.Branch, x.Owner.WorkID, x.State)
	}
	defer p.lock("repo:" + checkout)()
	if l.Base, err = p.base(ctx, cfg, checkout); err != nil {
		return false, err
	}
	p.stopWithin(x.Path)
	if x.Mode == ModeClone {
		if err := os.Rename(x.Path, l.Path); err != nil {
			return false, err
		}
	} else if _, err := p.git(ctx, checkout, "worktree", "move", x.Path, l.Path); err != nil {
		return false, errors.Join(err, p.undoMove(ctx, checkout, x.Path, l.Path))
	}
	l.ReadOnly = l.ReadOnly && x.ReadOnly
	logf(log, "took over the retained workspace of work %s on %s, moved to %s", x.Owner.WorkID, l.Branch, l.Path)
	// The old lease now names a path that is gone, so if dropping it fails,
	// its later removal finds nothing to remove.
	_ = p.drop(x.Ref)
	return true, nil
}

func (p *Provider) createWork(ctx context.Context, cfg Config, checkout, version string, l *lease, log io.Writer) error {
	defer p.lock("repo:" + checkout)()
	var err error
	if l.Base, err = p.base(ctx, cfg, checkout); err != nil {
		return err
	}
	if has, err := p.hasRemote(ctx, checkout, cfg.Remote); err != nil {
		return err
	} else if has {
		if _, err := p.git(ctx, checkout, "fetch", "-q", cfg.Remote); err != nil {
			if !answered(err) {
				return err
			}
			logf(log, "fetch failed, carrying on: %s", firstLine(err.Error()))
		}
	}
	from, err := p.startOf(ctx, cfg, checkout, l)
	if err != nil {
		return err
	}
	// start is what the checkout is made from; tracking, a remote branch it
	// follows.
	var start, tracking, done string
	var args []string
	switch {
	case from.local:
		start, args = l.Branch, []string{l.Path, l.Branch}
		done = fmt.Sprintf("checked out the existing branch %s in %s", l.Branch, l.Path)
	case from.remote:
		start = cfg.Remote + "/" + l.Branch
		tracking, args = start, []string{"-b", l.Branch, l.Path, start}
		done = fmt.Sprintf("checked out %s from %s in %s", l.Branch, cfg.Remote, l.Path)
	default:
		start = cfg.Remote + "/" + l.Base
		if !from.remoteBase {
			start = l.Base
		}
		if version != "" {
			if err := p.hasVersion(ctx, checkout, cfg.Remote, version); err != nil {
				return err
			}
			start = version
		}
		args = []string{"--no-track", "-b", l.Branch, l.Path, start}
		done = fmt.Sprintf("created %s from %s in %s", l.Branch, start, l.Path)
	}
	if err := p.roomFor(ctx, cfg, l, start); err != nil {
		return err
	}
	if _, err := p.git(ctx, checkout, append([]string{"worktree", "add", "-q"}, args...)...); err != nil {
		return err
	}
	if tracking != "" {
		_, _ = p.git(ctx, l.Path, "branch", "-q", "--set-upstream-to", tracking)
	}
	logf(log, "%s", done)
	return nil
}

// goneVersion is what git says when a remote no longer has a commit asked for
// by its ID, or won't give one that no branch leads to.
var goneVersion = regexp.MustCompile(`not our ref|unadvertised object|couldn't find remote ref`)

// hasVersion makes sure dir's repository has the commit a workspace is to
// start at (extension.ResourceRequest.Version). The base branch has just been
// fetched, so one that is missing has been left behind by a force push, which
// a server may still give when asked for it by name.
func (p *Provider) hasVersion(ctx context.Context, dir, remote, version string) error {
	_, err := p.git(ctx, dir, "cat-file", "-e", version+"^{commit}")
	if err == nil || !answered(err) {
		return err
	}
	if _, err = p.git(ctx, dir, "fetch", "-q", remote, version); err != nil && goneVersion.MatchString(err.Error()) {
		return fmt.Errorf("%w: commit %s", extension.ErrResourceVersion, version)
	}
	return err
}

// starts says what the checkout has for a new workspace's branch to start
// from.
type starts struct {
	// local and remote are a branch of that name in the checkout or on its
	// remote, and remoteBase the remote's base branch.
	local, remote, remoteBase bool
}

func (p *Provider) startOf(ctx context.Context, cfg Config, checkout string, l *lease) (starts, error) {
	var s starts
	for _, c := range []struct {
		ref string
		has *bool
	}{
		{"refs/heads/" + l.Branch, &s.local},
		{"refs/remotes/" + cfg.Remote + "/" + l.Branch, &s.remote},
		{"refs/remotes/" + cfg.Remote + "/" + l.Base, &s.remoteBase},
	} {
		var err error
		if *c.has, err = p.refExists(ctx, checkout, c.ref); err != nil {
			return s, err
		}
	}
	return s, nil
}

// prepare copies files and runs setup, then records the lease's outcome. A
// setup failure keeps the workspace (retained under the failure policy once
// its owner finishes) and returns it with ErrResourceSetup.
func (p *Provider) prepare(ctx context.Context, cfg Config, l *lease, w workspace, r extension.ResourceRequest) (extension.Resource, error) {
	log := r.Log
	copyFiles(log, l.Checkout, l.Path, cfg.Copy)
	ran, err := p.runSetup(ctx, r, cfg, l.Path, environment(l.Checkout, l.DotEnv, l.Sign))
	w.SetupRan, w.Head, w.snapshot = ran, p.head(ctx, l.Path), p.snapshot(ctx, l.Path, l.Remote, l.Base)
	if w.created {
		w.latest = p.fetched(ctx, l.Path, l.Remote, l.Base, w.snapshot)
	}
	if git := (*gitError)(nil); errors.As(err, &git) {
		// Setup didn't run, so it didn't fail: the next attempt runs it.
		return extension.Resource{}, err
	}
	if err != nil && ctx.Err() != nil {
		return extension.Resource{}, setupCutOff(ctx)
	}
	if err != nil {
		logf(log, "%s; the workspace is kept for inspection", err)
		l.State, l.Code, l.Unused = stateSetupFailed, "setup_failed", false
		if serr := p.save(l); serr != nil {
			return extension.Resource{}, serr
		}
		return resource(*l, w), fmt.Errorf("%w: %s", extension.ErrResourceSetup, err)
	}
	l.State, l.Code, l.Unused = stateActive, "", false
	if err = p.save(l); err != nil {
		return extension.Resource{}, err
	}
	return resource(*l, w), nil
}

// valid reports whether path is still the workspace a lease of mode made. An
// error means git couldn't say, and nothing may be made or removed there.
func (p *Provider) valid(ctx context.Context, mode, checkout, path string) (bool, error) {
	if mode == ModeClone {
		return p.validClone(ctx, path)
	}
	return p.validWorktree(ctx, checkout, path)
}

// abandon cleans up a creation that failed before the workspace was usable
// (refused for disk space, or a checkout git left half-made by a full disk),
// so it is never reused as if it were whole, and drops the lease. No run ever
// had it (makeWay left nothing at its path), so there is nothing to save. The
// cleanup goes on when ctx has ended. If it fails the lease is recorded as
// cleanup_failed for Reconcile. If this daemon ends before it is done, the
// lease still says the workspace was being made (Partial), so what is left goes
// at the next acquisition or pass.
func (p *Provider) abandon(ctx context.Context, l *lease, log io.Writer, cause error) {
	logf(log, "%s", cause)
	ctx, cancel := afterwards(ctx)
	defer cancel()
	l.Partial = partialMaking // Also when that it was made couldn't be saved.
	if err := p.removeWorkspace(ctx, l, false); err != nil {
		l.State, l.Code = stateCleanupFailed, "cleanup_failed"
		_ = p.save(l)
		logf(log, "couldn't clear the unfinished workspace; it will be removed later")
		return
	}
	if !errors.Is(cause, extension.ErrResourceExhausted) {
		logf(log, "the unfinished workspace was cleared")
	}
	_ = p.drop(l.Ref)
}

func (p *Provider) owned(path string) bool {
	root := filepath.Join(p.o.StateDir, "workspaces")
	rel, err := filepath.Rel(root, path)
	return err == nil && refName.MatchString(rel)
}

// removeWorkspace stops stray processes in the workspace and removes it, with
// the checkout's record of a worktree. With save, what was committed there is
// kept: a worktree's branches are the checkout's, and commits that would go
// with the workspace, on a clone's branches or a detached HEAD, are first
// saved into the checkout (saveClone, saveDetached). The lease then says the
// workspace is being removed (removing), so a removal that is tried again
// doesn't look for them in what is left. A workspace whose runs only read
// (lease.ReadOnly) has nothing to save, so none of it reaches the checkout.
func (p *Provider) removeWorkspace(ctx context.Context, l *lease, save bool) error {
	if l.Path == "" || !p.owned(l.Path) {
		return nil // Shared leases (the main checkout) are never removed.
	}
	info, err := os.Lstat(l.Path)
	if unlessMissing(err) != nil {
		return err
	}
	there := err == nil
	// What runs where a link leads isn't the workspace's.
	if there && info.IsDir() {
		p.stopWithin(l.Path)
	}
	defer p.lock("repo:" + l.Checkout)()
	save = save && l.Partial == "" && !l.ReadOnly
	if isClone(*l) {
		if !there {
			return nil
		}
		if save && !l.RetentionOver {
			if err := p.saveClone(ctx, *l); err != nil {
				return err
			}
		}
		if err := p.removing(l); err != nil {
			return err
		}
		return os.RemoveAll(l.Path)
	}
	if save {
		if err := p.saveDetached(ctx, *l); err != nil {
			return err
		}
	}
	if there {
		if err := p.removing(l); err != nil {
			return err
		}
		_, _ = p.git(ctx, l.Checkout, "worktree", "remove", "--force", l.Path)
		if err := os.RemoveAll(l.Path); err != nil {
			return err
		}
	}
	if exists(l.Checkout) {
		// Only this one's record: a prune would drop those of other worktrees
		// that aren't whole, and the commits only their HEAD has.
		_ = p.forget(ctx, l.Checkout, l.Path)
	}
	return nil
}

// usableBy reports whether the lease is one o holds, in a state to be handed
// out: a work or clone lease is its Work's, any other its execution's.
func (l lease) usableBy(o extension.ResourceOwner) bool {
	return l.Owner.ScopeID == o.ScopeID && l.Owner.WorkID == o.WorkID && (perWork(l.Mode) || l.Owner.ExecutionID == o.ExecutionID) &&
		l.Partial == "" && (l.State == stateActive || l.State == stateSetupFailed)
}

// Lookup returns an existing lease owned by the caller without creating,
// fetching or running setup. A work lease is owned by its Work; other leases
// by their execution.
func (p *Provider) Lookup(ctx context.Context, o extension.ResourceOwner, ref string) (extension.Resource, error) {
	if !refName.MatchString(ref) {
		return extension.Resource{}, extension.ErrResourceNotFound
	}
	defer p.lock(ref)()
	l, ok, err := p.load(ref)
	if err != nil {
		return extension.Resource{}, err
	}
	if !ok || !l.usableBy(o) {
		return extension.Resource{}, extension.ErrResourceNotFound
	}
	// A workspace at a site is checked there by the launch placed at it.
	if l.Site == "" {
		if has, err := present(l.Path); err != nil {
			return extension.Resource{}, err
		} else if !has {
			return extension.Resource{}, extension.ErrResourceNotFound
		}
	}
	// One that can't be reattached is for Acquire, which sets it aside.
	if l.moved {
		if ok, err := p.reattach(ctx, l.Checkout, &l); err != nil {
			return extension.Resource{}, err
		} else if !ok {
			return extension.Resource{}, extension.ErrResourceNotFound
		}
		if err = p.save(&l); err != nil {
			return extension.Resource{}, err
		}
	}
	w := workspace{Reused: true}
	if l.Site == "" {
		w.Head, w.snapshot = p.head(ctx, l.Path), p.snapshot(ctx, l.Path, l.Remote, l.Base)
	} else if info, ok := p.lookAtSite(ctx, l); ok {
		w.Head, w.snapshot = info.head, info.snapshot
	}
	changed := l.Checked != nil || l.CheckFailed != ""
	l.forgetLook() // A run goes on in it from here.
	if perWork(l.Mode) && !slices.Contains(l.Holders, o.ExecutionID) {
		l.Owner = o
		l.Holders = append(l.Holders, o.ExecutionID)
		// A lookup doesn't say whether this run can push.
		l.ReadOnly = false
		changed = true
	}
	if changed {
		if err = p.save(&l); err != nil {
			return extension.Resource{}, err
		}
	}
	return resource(l, w), nil
}

// Reconcile releases leases whose owners finished (fresh: removed after
// success, retained after failure; work and clone: when the Work is terminal; shared:
// released), removes workspaces whose retention expired and retries failed
// cleanup. It is safe to repeat and after restart.
func (p *Provider) Reconcile(ctx context.Context, status extension.ResourceStatusFunc) (extension.ResourceReport, error) {
	var report extension.ResourceReport
	all, err := p.leases()
	if err != nil {
		return report, err
	}
	var errs []error
	for _, l := range all {
		// Cut short, the pass still reports what it found lost: the leases
		// that said so are dropped.
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if err := p.reconcileOne(ctx, l.Ref, status, &report); err != nil {
			errs = append(errs, err)
		}
	}
	if err := p.forgetSites(&report); err != nil {
		errs = append(errs, err)
	}
	aside, err := p.setAsides()
	if err != nil {
		errs = append(errs, err)
	}
	for _, a := range aside {
		report.Attention = append(report.Attention, extension.ResourceLeaseReport{Ref: a.ref, Mode: a.mode, State: stateSetAside, Code: stateSetAside})
	}
	return report, errors.Join(errs...)
}

func (p *Provider) reconcileOne(ctx context.Context, ref string, status extension.ResourceStatusFunc, report *extension.ResourceReport) error {
	defer p.lock(ref)()
	l, ok, err := p.load(ref)
	if err != nil || !ok {
		return err
	}
	// A moved workspace that can't be reattached may hold the only copy of
	// its work, so nothing here removes it: an operator decides.
	if l.moved && l.Partial == "" {
		if ok, err := p.reattach(ctx, l.Checkout, &l); err != nil {
			return err
		} else if !ok {
			report.Attention = append(report.Attention, extension.ResourceLeaseReport{Ref: l.Ref, Mode: l.Mode, State: l.State, Code: "moved_unattached"})
			return nil
		}
		if err := p.save(&l); err != nil {
			return err
		}
	}
	now := p.o.Now()
	retain := func(code string) error {
		l.State, l.Code = stateRetained, code
		l.RetainUntil = now.Add(l.retention()).UTC()
		report.Retained++
		report.Attention = append(report.Attention, extension.ResourceLeaseReport{Ref: l.Ref, Mode: l.Mode, State: l.State, Code: code, RetainUntil: l.RetainUntil})
		return p.save(&l)
	}
	remove := func() error {
		if l.Site != "" {
			return p.reconcileAtSite(ctx, &l, retain, report)
		}
		err := p.removeWorkspace(ctx, &l, true)
		if lost := (*unsavableError)(nil); errors.As(err, &lost) {
			if l.State != stateRetained || l.Code != lost.code {
				return p.retainUnsavable(&l, lost, retain)
			}
			// It was kept, and reported as this, for its retention time.
			err = p.removeWorkspace(ctx, &l, false)
		}
		if err != nil {
			l.State, l.Code = stateCleanupFailed, "cleanup_failed"
			l.Attempts++
			report.Attention = append(report.Attention, extension.ResourceLeaseReport{Ref: l.Ref, Mode: l.Mode, State: l.State, Code: l.Code})
			return errors.Join(err, p.save(&l))
		}
		report.Removed++
		return p.drop(l.Ref)
	}
	// An acquisition holds the lease's lock while it makes a workspace, so one
	// still being made was cut off, as was a removal. Neither is of use to
	// anyone, whatever its owner does. One that failed is retried below.
	if l.Partial != "" && l.State != stateCleanupFailed {
		return remove()
	}
	if l.Site != "" {
		status = askedOnce(status)
		if settled, err := p.settleSite(ctx, &l, status, report); settled || err != nil {
			return err
		}
	}
	switch l.State {
	case stateRetained:
		if !now.Before(l.RetainUntil) {
			if l.Site != "" {
				// Retention is over: what the workspace kept goes with it,
				// as a retained clone's would but for its branch, which no
				// checkout is there to take.
				return p.removeLeaseAtSite(ctx, &l, true, retain, report)
			}
			return remove()
		}
		report.Attention = append(report.Attention, extension.ResourceLeaseReport{Ref: l.Ref, Mode: l.Mode, State: l.State, Code: l.Code, RetainUntil: l.RetainUntil})
		return nil
	case stateCleanupFailed:
		if l.Site != "" {
			if now.Before(l.NextAttempt) {
				report.Attention = append(report.Attention, extension.ResourceLeaseReport{Ref: l.Ref, Mode: l.Mode, State: l.State, Code: l.Code})
				return nil
			}
			return p.removeLeaseAtSite(ctx, &l, l.RetentionOver, retain, report)
		}
		return remove()
	}
	st, err := status(ctx, l.Owner)
	if err != nil {
		return err
	}
	switch l.Mode {
	case extension.ResourceShared:
		if sharedOver(st) {
			report.Released++
			return p.drop(l.Ref)
		}
	case extension.ResourceFresh:
		switch {
		case !st.Known:
			return retain("owner_unknown")
		case st.ExecutionDone && st.ExecutionSucceeded && l.State == stateActive:
			report.Released++
			return remove()
		case st.ExecutionDone:
			if l.RetainSeconds == 0 {
				report.Released++
				return remove()
			}
			return retain("failed_run")
		}
	case extension.ResourceWork, ModeClone:
		switch {
		case !st.Known:
			return p.retainChecked(ctx, &l, "owner_unknown", retain, report)
		case st.WorkDone && st.WorkSucceeded && l.State != stateAcquiring && l.State != statePreparing:
			report.Released++
			return remove()
		case st.WorkDone:
			if l.RetainSeconds == 0 {
				report.Released++
				return remove()
			}
			return p.retainChecked(ctx, &l, "failed_work", retain, report)
		}
	}
	report.Active++
	return nil
}

var _ extension.ResourceProvider = (*Provider)(nil)
