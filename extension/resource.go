package extension

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/open-conduit/open-conduit/domain"
)

// Resource modes an executor may request from a provider. A provider documents
// which it supports and rejects others with ErrUnsupported. An empty mode
// selects the provider configuration's default.
const (
	// ResourceShared is one long-lived resource shared by concurrent users (for
	// example a scope's main checkout). It is never reset on a user's behalf.
	ResourceShared = "shared"
	// ResourceWork is private to one Work and reused by each of its attempts
	// until the Work is terminal (for example a directory that keeps a Work's
	// local changes between attempts).
	ResourceWork = "work"
	// ResourceFresh is private to one execution, created for it and cleaned up
	// after it finishes (kept for inspection after a failure).
	ResourceFresh = "fresh"
)

var (
	// ErrResourceSetup means the resource exists but its setup failed. The
	// returned Resource is still valid for inspection; it is retained under the
	// provider's failure policy.
	ErrResourceSetup = errors.New("resource setup failed")
	// ErrResourceNotFound means no lease with that reference is owned by the
	// caller. Lookup never creates a resource.
	ErrResourceNotFound = errors.New("resource lease not found")
	// ErrResourceExhausted means the provider refused to create a resource
	// because a host capacity it guards (such as free disk space) is too low.
	// Nothing was created. Trying again is refused the same way until the
	// capacity is freed, so the message says what to free.
	ErrResourceExhausted = errors.New("resource capacity exhausted")
	// ErrResourceVersion means the version a resource was to be made at
	// (ResourceRequest.Version) no longer exists. Nothing was made, and
	// the provider never puts another version in its place.
	ErrResourceVersion = errors.New("resource version no longer exists")
)

// ResourceOwner is the trusted identity a lease is acquired for. It is bound by
// the host from the attempt, never supplied by an executor.
type ResourceOwner struct {
	ScopeID, WorkID, ExecutionID domain.ID
}

// ResourceRequest is what an executor asks for. Params are provider-defined
// and opaque to core (for example a requested branch name). Log, when set,
// receives human-readable progress such as setup output or why a shared
// resource is behind; it never receives secrets from the provider.
//
// Sandboxed is set by the host when the binding runs its executor in a
// sandbox (B09). The provider then refuses, before it creates or runs
// anything, a resource that shares writable state outside its directory or
// runs code from it outside the sandbox (ErrUnsupported), and describes what
// a sandbox needs to use the one it hands out (Resource.Sandbox).
//
// Files are paths relative to the resource's directory an executor wants
// read at acquisition (a project's playbook additions, say). A provider
// that makes the resource at a site (Resource.Site) returns their contents
// in Resource.Files, since the executor can't read them on the host; one
// on the host's disk may leave them for the executor to read itself. A run
// that starts without its resource (Resource.Unmade) is given them too, when
// the provider can read them without making it (ResourceReader). There a name
// that ends in / is every file beneath that directory, and the executor may
// acquire again in the same launch, to name more files once it has read these:
// nothing is made, and only Files differs.
//
// Step, when set, is the host's: the provider calls it as it begins a part
// of the acquisition that can take long ("cloning the repository"), in a few
// words for a person, which the host shows while it runs and records with
// how long it took. A step ends when the next begins or the acquisition
// does. It is one line, cut at MaxLaunchStep, and never holds a secret.
//
// Version is the host's, whatever an executor says: the version to make the
// resource at when the provider has to make it, as the provider named it
// (Resource.Snapshot). It is the one the Work has been reading while it had
// no resource, so that what its agent worked out still holds there. A provider
// whose resources have versions makes it at that one, or refuses with
// ErrResourceVersion when it no longer exists. It leaves alone a resource the
// owner has or shares, and work of the owner's that the resource starts from
// (a branch it pushed). Empty means the newest.
type ResourceRequest struct {
	Mode      string
	Params    domain.Payload
	Log       io.Writer
	Sandboxed bool
	Files     []string
	Step      func(string)
	Version   string
}

// Resource is an acquired, provider-defined resource. Ref is the opaque lease
// reference an executor may keep in its recovery metadata. Dir is the working
// location, if the resource has one. Env is the provider's environment layer,
// applied after the sanitized process baseline and before binding variables
// (B05); it is never persisted by the provider. Data describes the acquisition
// (for example how far a shared checkout is behind) for history, and Summary
// says the same in one human-readable line. Sandbox is what a process
// sandbox must allow and deny for the resource to be used in it (its
// directory writable, its own control files read-only); nil means it can't
// be used in one.
//
// Site, when set, is the ID of the site the resource was made at
// (ResourceAcquisition.Site): Dir is a path there, not on the host, and
// only a launch placed at that site may use it. Files holds the contents
// of the request's Files that exist there, by the requested path.
//
// Created is the provider's: it made the resource for this acquisition,
// rather than handing back one it had. Remade is the host's, whatever a
// provider says: the Work had this resource (the same Ref) before and it
// was lost, with its host's disk say, so what earlier turns left in it is
// gone. It stays set until a turn has ended normally. An executor whose
// process carries on from earlier turns tells it, with RemadeNote.
//
// RemadeNote is the provider's word, in Markdown for an agent, on what goes
// when this kind of resource is lost and made again (work that was never
// pushed, say). A provider gives it whether or not that has happened, since
// only the host knows; it is empty when there is nothing to add.
//
// Snapshot is the provider's name for the version of what it provides that
// this resource holds, for a provider whose resources have versions (B12): a
// commit, say. It is the newest version from outside that the resource
// contains, read from the resource itself each time it is handed out. So
// the owner's own changes never move it, and a newer version is named only
// once the resource holds it. It is empty when there are no versions or the
// provider can't tell now. The host keeps it with the Work, gives it to
// operations (BindingResource.Snapshot) and never reads it (CheckSnapshot).
//
// Line is the provider's name for what the owner's own changes to the resource
// go on, for a provider that gives each Work one of its own: a branch, say. It
// is what others find those changes under once the owner shares them. The host
// keeps it with the Work and gives it to operations (BindingResource.Line), so
// one that acts on the changes need not guess the name, and never reads it. It
// keeps to CheckSnapshot, and is empty for a resource the Work has no line in.
//
// MovedFrom is the host's, whatever a provider says: the Snapshot the Work's
// last turn started with, when this is another. It stays set until a turn
// has ended normally. An executor whose process carries on from earlier
// turns tells it, with MovedNote.
//
// Latest is the newest version upstream as the run launches, by the
// provider's name for it: Snapshot itself when the resource holds that one,
// and empty when it isn't known. A provider that has just been upstream, to
// make the resource say, may name it. Otherwise the host asks one that can
// look (ResourceRefresher), and failing that gives what the Work last heard
// of while its resource is still at the same Snapshot.
//
// LatestTold is the host's, whatever a provider says: a turn of the Work that
// ended normally already knew of this Latest. An executor tells its agent of
// a newer version with LatestNote.
//
// Unmade is the host's: the binding has the resource made on demand, and the
// Work has none now. Kind, Ref and Dir are empty, and Snapshot is the version
// the Work is at. An executor that declares Capabilities.OnDemand runs such a
// run where it would run one whose binding has no resource. When a later
// launch of the Work has the resource, its session goes on there.
//
// Asked is the host's: the Work's agent asked for the resource
// (AcquireResource), and no turn has ended normally since it was answered.
// The answer is this resource, or with Unmade, that it couldn't be made, and
// Problem says why. An executor tells its agent with AskNote.
//
// Unread is the host's, with Unmade: the request named Files, and they
// couldn't be read, so Files doesn't say which of them there are.
type Resource struct {
	Kind       string
	Ref        string
	Dir        string
	Env        map[string]string
	Data       domain.Payload
	Summary    string
	Sandbox    *SandboxNeeds
	Site       string
	Files      map[string]string
	Created    bool
	Remade     bool
	RemadeNote string
	Snapshot   string
	Line       string
	MovedFrom  string
	Latest     string
	LatestTold bool
	Unmade     bool
	Asked      bool
	Problem    string
	Unread     bool
}

// MaxResourceProblem bounds a Resource's Problem, in bytes.
const MaxResourceProblem = 1024

// AskNote tells an agent, in Markdown, how it stands with a resource its
// binding has made on demand: that there is none yet, unless the process
// carries on from earlier turns (resumed), which know; or the answer to its
// asking for one. It is empty for a resource made without being asked for.
func (r Resource) AskNote(resumed bool) string {
	switch {
	case r.Unmade && r.Asked:
		return "## Your workspace couldn't be made\n\n" + r.Problem + "\n\nYou are still in the directory you were in. Carry on without a workspace if you can, or call `" + AcquireResource + "` to try again."
	case r.Unmade && !resumed:
		note := "## You have no workspace yet\n\nYou are in a directory of your own, and the project's files aren't in it. Call `" + AcquireResource + "` if you need them on disk, to change, build or run them."
		switch {
		case r.Unread:
			note += " The project's own instructions couldn't be read this time, so before you do anything they might cover, call it and read them."
		case len(r.Files) > 0:
			note += " You have been given the project's own instructions, and any copy of them in your directory is only for you to read. What else they refer to is in the workspace."
		}
		if r.Snapshot != "" {
			note += " Your Work is at the upstream version `" + r.Snapshot + "`: what your toolbelt reads for you is of that version unless you name another, and your workspace will be too."
		}
		return note
	case r.Asked && !r.Unmade:
		note := "## Your workspace is ready\n\nYou asked for it, and you are in it now: `" + r.Dir + "`."
		if r.Snapshot != "" {
			note += " It contains the upstream version `" + r.Snapshot + "`."
		}
		return note + " If it holds instructions for working on the project that you haven't been given, read them first."
	}
	return ""
}

// MaxSnapshot bounds a Resource's Snapshot, in bytes.
const MaxSnapshot = 256

// CheckSnapshot reports whether s can be a Resource's Snapshot: at most
// MaxSnapshot bytes of printable text on one line, with no backtick, since
// an agent is shown it as code.
func CheckSnapshot(s string) error {
	if len(s) > MaxSnapshot {
		return fmt.Errorf("%w: a snapshot is at most %d bytes", ErrInvalid, MaxSnapshot)
	}
	if !utf8.ValidString(s) || strings.ContainsFunc(s, func(r rune) bool { return r == '`' || !unicode.IsPrint(r) }) {
		return fmt.Errorf("%w: a snapshot is printable text on one line, without backticks", ErrInvalid)
	}
	return nil
}

// MovedNote tells an agent, in Markdown, that its workspace holds another
// version than its last turn started with (MovedFrom). It is empty when the
// version is the same.
func (r Resource) MovedNote() string {
	if r.MovedFrom == "" {
		return ""
	}
	if r.Unmade {
		return "## Your Work is at another version\n\nIt is at the upstream version `" + r.Snapshot + "`. When your last turn started, that was `" + r.MovedFrom + "`. Look at what changed between the two before you rely on what you read earlier."
	}
	return "## Your workspace is at another version\n\nIt contains the upstream version `" + r.Snapshot + "`. When your last turn started, that was `" + r.MovedFrom + "`. If you didn't bring the new version in yourself, look at what changed between the two before you rely on what you read earlier."
}

// LatestNote tells an agent, in Markdown, that there is a newer version
// upstream than its workspace holds (Latest). It is empty when none is known,
// and when the process carries on from earlier turns (resumed) that were told
// of this one, so that a version is told once and not at every turn.
func (r Resource) LatestNote(resumed bool) string {
	if r.Snapshot == "" || r.Latest == "" || r.Latest == r.Snapshot || resumed && r.LatestTold {
		return ""
	}
	if r.Unmade {
		return "## There is a newer version upstream than your Work is at\n\nThe latest upstream version is `" + r.Latest + "`, and your Work is at `" + r.Snapshot + "`. What you have read still holds for that version. Look upstream for anything you are asked about the latest version. If your work needs the newer one, `" + RefreshResource + "` moves your Work to it, when your toolbelt has that operation."
	}
	return "## There is a newer version upstream than in your workspace\n\nThe latest upstream version is `" + r.Latest + "`, and your workspace contains `" + r.Snapshot + "`. What you read in your workspace still holds for your work there. Bring the newer version in only if your work needs it, and look upstream for anything you are asked about the latest version."
}

// ResourceRefresher is optionally implemented by a ResourceProvider whose
// resources have versions (Resource.Snapshot): it finds out the newest one
// upstream when a run asks (RefreshResource), or when the host does as it
// launches one (Look), and reads again which one the owner's resource holds.
//
// Refresh may bring the newest version to where the owner can take it from
// (git's fetch), but never into the resource: its files, its branch and its
// Snapshot stay as they are, since a run is working in it. The owner brings
// the version in, and the next Refresh sees that it did. It never makes a
// resource. It is given the lease of the owner's resource (Ref), which it
// refuses with ErrResourceNotFound when the owner holds no such lease, or no
// Ref when the owner has none yet.
//
// Resources that have no versions, or can't be brought up to date, are
// refused with ErrUnsupported. An OperationError is a refusal the agent is
// told as it is; any other error is only logged.
type ResourceRefresher interface {
	Refresh(context.Context, ResourceRefresh) (ResourceVersion, error)
}

// ResourceRefresh is the trusted request a ResourceRefresher receives: the
// bound owner, the binding's opaque resource config and HostEnv, as an
// acquisition has them, and the lease reference of the owner's resource, ""
// while it has none.
//
// Look says a launch is waiting for the answer, and the agent it is for hasn't
// asked for anything: the provider only says what the newest version is, as
// quickly as it can, and brings nothing. The host carries on without an answer
// after a few seconds, and never fails the launch for want of one.
//
// A look with no Ref is for a Work whose resource isn't made yet, and finds
// the version to make it at (ResourceRequest.Version).
//
// Site is where that launch will run, as an acquisition has it
// (ResourceAcquisition.Site), so a provider can look from there with the
// launch's own sign-in. It is nil for a launch on the host, and when a run
// asks: its own launch has the site's toolbelt by then.
type ResourceRefresh struct {
	Owner   ResourceOwner
	Config  domain.Payload
	HostEnv map[string]string
	Ref     string
	Look    bool
	Site    Site
}

// ResourceVersion is what a Refresh found. Snapshot is the version the
// resource holds now, as Resource.Snapshot names it, or Latest when the owner
// has no resource yet; it is empty when the provider can't tell. Latest is the
// newest version upstream as this call found it, empty when the provider
// couldn't look. Both keep to CheckSnapshot.
//
// Next is the provider's word, in Markdown for the agent, on how to bring
// Latest into the resource (the git commands, say), or, without a Latest, on
// how to find it out. It is empty when there is nothing to do, and cut at
// MaxResourceNext.
type ResourceVersion struct {
	Snapshot, Latest, Next string
}

// MaxResourceNext bounds a ResourceVersion's Next, in bytes.
const MaxResourceNext = 1024

// ResourceAcquisition is the trusted request a provider receives: the bound
// owner, the binding's opaque resource config and the executor's request.
type ResourceAcquisition struct {
	Owner   ResourceOwner
	Config  domain.Payload
	Request ResourceRequest
	// HostEnv are the host's values of the variables the binding's
	// resource names in its own pass_env: the only variables of the host's
	// environment a provider adds to its own sanitized one for the
	// acquisition (its commands and setup). It is the provider's grant,
	// apart from the binding's pass_env (ExecutionContext.HostEnv), which
	// reaches the run, so an ssh agent the provider fetches with need not
	// reach the agent. The operator names them and the host resolves them;
	// a provider never chooses them.
	HostEnv map[string]string
	// Site is where the attempt's launch will run, when its container
	// provider places launches off the host (ContainerPlacer); nil means
	// the host. Only the host binds it (BindResourcesAt), never an
	// executor. A provider that can make the resource there does, and says
	// so in Resource.Site; one that can't ignores it and makes the resource
	// on the host as before. Commands run through it reach the execution's
	// toolbelt.
	Site Site
	// Status answers for an owner the provider holds something for, as in
	// Reconcile, while the acquisition runs. A provider that hands several
	// runs one resource asks it which of them still use it: its own record
	// of a run that has finished stays until the next Reconcile, and the
	// next run may start before that. Only the host sets it. When it is nil
	// or fails, the owner may still be running.
	Status ResourceStatusFunc
	// ReadOnly says the run's toolbelt signs it in only to read
	// (Operation.ReadOnly), so nothing it makes in the resource is meant to
	// go anywhere: a provider doesn't keep the resource for it, or report it
	// lost. It says nothing of what an earlier run of the owner's left there.
	// Only the host sets it.
	ReadOnly bool
}

// ResourceOwnerStatus is durable runtime state reported by the host for a
// lease owner. ExecutionDone means the attempt is terminal and its physical
// resource exclusion is confirmed, so nothing still runs in the resource.
type ResourceOwnerStatus struct {
	Known              bool
	ExecutionDone      bool
	ExecutionSucceeded bool
	WorkDone           bool
	WorkSucceeded      bool
	// Mounts are host paths a live process the host runs outside its own
	// process table (a container) holds. A resource beneath or holding one
	// is in use.
	Mounts []string
	// SiteLeaving says the host is about to remove the container the
	// owner's run had at a site, and the machine may go with it: this is
	// the provider's last sure chance to look at what it has there. A
	// provider that keeps resources at sites settles or inspects the
	// owner's now, so it can say what was lost if the site is then
	// ErrSiteGone. One it could neither settle nor look at it reports
	// (ResourceReport.Unsettled), and the host keeps the container for
	// another pass, for as long as a limit of its own allows. A machine can
	// take several passes to go, each saying this, and answer the first
	// alone: a look that fails says nothing against an earlier one.
	SiteLeaving bool
}

// ResourceStatusFunc reports owner status from trusted durable state.
type ResourceStatusFunc func(context.Context, ResourceOwner) (ResourceOwnerStatus, error)

// ResourceLeaseReport describes one lease that needs operator attention.
type ResourceLeaseReport struct {
	Ref, Mode, State, Code string
	RetainUntil            time.Time
}

// Reasons a ResourceLoss gives.
const (
	LossUncommitted = "uncommitted" // changes that were never committed
	LossUnpushed    = "unpushed"    // commits no other copy has
	LossUnreadable  = "unreadable"  // the provider couldn't read what was there
	LossUnchecked   = "unchecked"   // it went before the provider could look; Summary says why
)

// ResourceLoss is work that went with a resource's site (ErrSiteGone)
// before the provider could keep it: whose it was, why it was worth keeping
// (Reason, one of the Loss constants or the provider's own word) and one
// line for a person. The host records it with the owner's run.
type ResourceLoss struct {
	Owner           ResourceOwner
	Ref, Mode, Site string
	Reason, Summary string
}

// ResourceUnsettled is a resource at a site that is leaving
// (ResourceOwnerStatus.SiteLeaving) that a pass could neither settle nor look
// at, so what goes with the site isn't known: whose it is, and why, in one
// line for a person with no credential in it. The host logs it.
type ResourceUnsettled struct {
	Owner     ResourceOwner
	Ref, Site string
	Cause     string
}

// ResourceReport summarizes one reconcile pass. Lost is what the pass found
// gone with its site, each loss reported once. Gone are the IDs of sites
// that answered ErrSiteGone and that the provider keeps nothing at any
// more, so the host can forget it gave them. Unsettled is what the pass
// couldn't look at before its site goes, said on every pass that couldn't.
type ResourceReport struct {
	Active, Released, Removed, Retained int
	Attention                           []ResourceLeaseReport
	Lost                                []ResourceLoss
	Gone                                []string
	Unsettled                           []ResourceUnsettled
}

// ResourceSpare is one spare resource a sweep found: why it was spare
// (Spare: finished_work, owner_unknown or orphaned) and, when the sweep kept
// it, why (Kept: uncommitted, unpushed, in_use, unreadable, remove_failed or the
// provider's own word).
type ResourceSpare struct {
	Ref, Mode, Spare, Kept string
}

// ResourceSweepReport summarizes one sweep.
type ResourceSweepReport struct {
	Removed, Kept []ResourceSpare
}

// ResourceSweeper is optionally implemented by a provider that can find spare
// resources no lease release covers: those of finished Work it still keeps,
// those whose owner no record holds and those no lease holds at all. A sweep
// never removes one with unsaved changes or one a running process uses. The
// host calls it on a slow cadence (default every 6 hours) with the same
// trusted status as Reconcile.
type ResourceSweeper interface {
	Sweep(context.Context, ResourceStatusFunc) (ResourceSweepReport, error)
}

// ResourceUnsaved is a resource holding work that exists only where it is:
// Kept says why (uncommitted, unpushed, unreadable, at_site for one at a
// remote site the provider didn't inspect, set_aside for one no lease holds
// any more, or the provider's own word). Path is where it is.
type ResourceUnsaved struct {
	Ref, Mode, Path, Site, Kept string
}

// ResourceUnsavedReporter is optionally implemented by a provider that can
// say which of its resources hold work a move of this host would lose. It
// reads and changes nothing, and is asked before a move.
type ResourceUnsavedReporter interface {
	Unsaved(context.Context) ([]ResourceUnsaved, error)
}

// ResourceProvider is an optional extension that supplies execution resources.
// Core never calls it and never inspects resources; a host binds it to an
// attempt (BindResources) and drives Reconcile from durable owner state.
//
// Acquire is idempotent per owner and mode: acquiring again (a resumed segment
// or a retried launch) returns the same lease and never duplicates the
// resource. A provider durably records a lease before creating anything, so a
// crash at any point leaves a lease Reconcile can find. When a service it can't
// do without didn't answer (a Git host that is down), it leaves nothing and
// refuses with an OutageError, so the Work waits for the service instead of
// spending its retries. Lookup returns an
// existing lease owned by the caller and never creates one. Reconcile releases
// leases whose owners finished, applies retention, retries failed cleanup and
// must be safe to call repeatedly and after restart.
type ResourceProvider interface {
	Acquire(context.Context, ResourceAcquisition) (Resource, error)
	Lookup(ctx context.Context, owner ResourceOwner, ref string) (Resource, error)
	Reconcile(context.Context, ResourceStatusFunc) (ResourceReport, error)
}

// ResourceModeDefaulter is optionally implemented by a ResourceProvider to
// say which mode a binding's resource config names as its default, "" for
// none. It answers from what the config itself writes, not from a default
// the provider fills in, so config check warns only about a mode the
// operator set that never applies (an executor's own request wins).
type ResourceModeDefaulter interface {
	ModeDefault(config json.RawMessage) string
}

// ResourceSandboxChecker is optionally implemented by a ResourceProvider to
// refuse, at config check, a resource config whose workspace an executor
// running in a sandbox could only use by writing outside it, or that runs
// setup outside it. Mode is the mode the binding's executor requests ("" for
// the config's default). Its error is a fixed, secret-free reason shown in
// the sandbox_workspace diagnostic; it never echoes config values.
type ResourceSandboxChecker interface {
	SandboxWorkspace(config json.RawMessage, mode string) error
}

// ResourceModer is optionally implemented by an executor to say which
// resource mode a binding config makes it request, "" for the resource
// config's default, so config check can pass it to the provider's sandbox
// check and warn when a resource config's own mode never applies.
type ResourceModer interface {
	ResourceMode(config json.RawMessage) string
}

// FolderConfigurer is optionally implemented by an executor whose binding
// config names folders. When a binding comes from an included folder's
// config, the host calls it once, before validation, with that folder and
// whether the binding has a resource: it resolves relative paths against
// folder and may default the folder a workspace-free binding (one without a
// resource) runs in. The host stores the config it returns in the
// generation, so the binding runs with it unchanged. An error rejects the
// binding config; its message is not shown.
type FolderConfigurer interface {
	FolderConfig(config json.RawMessage, folder string, resource bool) (json.RawMessage, error)
}

// ResourceReader is optionally implemented by a ResourceProvider that can read
// files of what it provides without making a resource of it (B12): a file of a
// repository at a commit, say. The host asks it as a run starts without its
// resource, for the files its executor named (ResourceRequest.Files), such as
// the project's instructions to an agent.
//
// ReadResource answers with the contents of the files that exist at the
// version, by the name asked for, or for a directory by that name and the
// file's path beneath it. A link is followed while it stays within the
// resource. A name that isn't there, or isn't a file of text, is left out,
// and that is no error. It makes nothing an owner has to release, and takes
// no lease.
//
// It never answers with another version, or with a part of what was asked. A
// version that no longer exists is refused with ErrResourceVersion, and files
// that come to more than MaxResourceFiles bytes with ErrFileTooLarge. An
// OperationError is a refusal in words for a person; any other error is only
// logged.
type ResourceReader interface {
	ReadResource(context.Context, ResourceRead) (map[string]string, error)
}

// ResourceRead is the trusted request a ResourceReader receives: the owner,
// config, HostEnv and Site a ResourceRefresh that looks has, the version to
// read (Resource.Snapshot), which is never empty, and the files. Each is a
// ResourceFileName. A launch is waiting for the answer, and the host carries
// on without it after half a minute.
type ResourceRead struct {
	Owner   ResourceOwner
	Config  domain.Payload
	HostEnv map[string]string
	Version string
	Files   []string
	Site    Site
}

const (
	// MaxResourceFiles bounds what a ResourceReader answers with, in bytes.
	MaxResourceFiles = 1 << 20
	// maxResourceNames bounds how many files a ResourceRead names.
	maxResourceNames = 256
)

// ResourceFileName reports whether name can be a ResourceRead's: a
// slash-separated path that stays within the resource, of printable text,
// ending in / for a directory.
func ResourceFileName(name string) bool {
	path := strings.TrimSuffix(name, "/")
	return path != "." && len(path) <= 1024 && fs.ValidPath(path) && !strings.ContainsFunc(path, func(r rune) bool { return !unicode.IsPrint(r) || r == '\\' || r == utf8.RuneError })
}

// ResourceFileNames is the names of files a ResourceRead may have, each once.
// The others can't be in any resource.
func ResourceFileNames(files []string) []string {
	var out []string
	for _, name := range files {
		if len(out) < maxResourceNames && ResourceFileName(name) && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// CheckResourceFiles reports whether got can be the answer to a ResourceRead
// for files: only what it asked for, as text, within MaxResourceFiles.
func CheckResourceFiles(files []string, got map[string]string) error {
	size := 0
	for name, text := range got {
		asked := slices.ContainsFunc(files, func(f string) bool {
			return f == name && !strings.HasSuffix(f, "/") || strings.HasSuffix(f, "/") && len(name) > len(f) && strings.HasPrefix(name, f)
		})
		if !asked || !ResourceFileName(name) || strings.HasSuffix(name, "/") {
			return fmt.Errorf("%w: a file that wasn't asked for", ErrInvalid)
		}
		if !ResourceText(text) {
			return fmt.Errorf("%w: a file that isn't text", ErrInvalid)
		}
		size += len(text)
	}
	if size > MaxResourceFiles {
		return ErrFileTooLarge
	}
	return nil
}

// ResourceText reports whether a file's contents are text, as a ResourceReader
// answers with.
func ResourceText(s string) bool { return utf8.ValidString(s) && !strings.ContainsRune(s, 0) }

// ConfigWarner is optionally implemented by an executor or a sandbox provider
// to warn about a binding config, or a sandbox policy, that is valid but should
// change: a setting that is deprecated or ignored, a default a later release
// drops, or a policy every launch on this machine would refuse. Config check
// shows each warning, prefixed with the scope and binding, without failing, and
// doctor shows a sandbox provider's too. Only those two ask a sandbox provider,
// so its warnings may take reading the disk. A warning is a fixed sentence that
// never echoes config values, which could be secrets. A sandbox provider's may
// name a path it found on this machine.
type ConfigWarner interface {
	ConfigWarnings(config json.RawMessage) []string
}

// ResourceConfigValidator is optionally implemented by an executor to check a
// binding config knowing whether the binding has a resource, as config check
// and apply do, so that what can't go with one is refused there and not at each
// run. The host calls it in place of ValidateConfig.
type ResourceConfigValidator interface {
	ValidateConfigWithResource(config json.RawMessage, secretNames []string, resource bool) error
}

// ResourceBroker is what an executor sees in its ExecutionContext: a provider
// bound to the attempt's trusted owner and binding config.
type ResourceBroker interface {
	Acquire(context.Context, ResourceRequest) (Resource, error)
	Lookup(ctx context.Context, ref string) (Resource, error)
}

// BindResources binds a provider to one attempt. Hosts call it; executors only
// see the returned broker, so they cannot act for another owner.
func BindResources(p ResourceProvider, owner ResourceOwner, config domain.Payload) ResourceBroker {
	return boundResources{p: p, owner: owner, config: config}
}

// BindResourcesEnv is BindResources with the host's values of the
// binding's resource pass_env (ResourceAcquisition.HostEnv).
func BindResourcesEnv(p ResourceProvider, owner ResourceOwner, config domain.Payload, hostEnv map[string]string) ResourceBroker {
	return boundResources{p: p, owner: owner, config: config, hostEnv: hostEnv}
}

// BindResourcesAt is BindResourcesEnv with the site the attempt's launch
// is placed at (ResourceAcquisition.Site), for a container binding to use
// once it has placed the execution (ContainerBinding.AtSite).
func BindResourcesAt(p ResourceProvider, owner ResourceOwner, config domain.Payload, hostEnv map[string]string, site Site) ResourceBroker {
	return boundResources{p: p, owner: owner, config: config, hostEnv: hostEnv, site: site}
}

type boundResources struct {
	p       ResourceProvider
	owner   ResourceOwner
	config  domain.Payload
	hostEnv map[string]string
	site    Site
}

func (b boundResources) Acquire(ctx context.Context, r ResourceRequest) (Resource, error) {
	return b.p.Acquire(ctx, ResourceAcquisition{Owner: b.owner, Config: b.config, Request: r, HostEnv: b.hostEnv, Site: b.site})
}
func (b boundResources) Lookup(ctx context.Context, ref string) (Resource, error) {
	return b.p.Lookup(ctx, b.owner, ref)
}
