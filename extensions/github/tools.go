package github

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// The agent-facing engineering tools (03-04): toolbelt operations registered
// through the public Registrar. An agent reaches them as `call {operation,
// input}` (MCP) or `os call <operation> --data <json>` (CLI). Every handler
// receives validated authority, reads the Work it serves from durable state, and
// acts only on that Work's issue and repository (or another scope's, for an
// authorized cross-scope wait). The PR operations also reach any PR in a
// repository the Work's scope registers, so Work without an issue (a Slack
// request, a job) can review one, and such Work opens, lists and edits PRs
// of its own there (tools_owned.go). Non-re-derivable writes are marked and
// idempotent.

// Event families the tools and the host add to the extension's ingress
// families.
const (
	// TypeDependencyMet is the alias a satisfied wait condition delivers to
	// the waiting Work (B04 dependency subscription). The extension also
	// accepts it itself for a merge waiting on an agent that has already
	// handed back (wakeRefused); sealed, so no executor can emit one.
	TypeDependencyMet = "github.dependency.met"
	// TypeHoldReleased starts a held issue's first agent turn.
	TypeHoldReleased = "github.hold.released"
	// TypePullOwned gives a PR that isn't from an issue's branch to the Work
	// that opened it (github.pr.create): the route attaches the PR's key to that Work, so
	// its news reaches it. Only the tools accept it; the family is sealed,
	// so no executor can emit one with the builtin emit and take a PR.
	TypePullOwned = "github.pull_request.owned"
)

// Payload schemas of the tools' families and outputs.
const (
	SchemaHoldReleased = "github.hold.released.v1"
	// SchemaPullOwned is TypePullOwned's payload (PullOwned).
	SchemaPullOwned = "github.pull_request.owned.v1"
	SchemaFilter    = "github.dependency.filter.v1"
	// SchemaDependencyMet is the payload of a TypeDependencyMet the
	// extension accepts itself (wakeRefused).
	SchemaDependencyMet = "github.dependency.met.v1"
	SchemaHold          = "github.hold.v1"
	// SchemaHoldRecovery is the hold executor's persisted recovery state.
	SchemaHoldRecovery = "github.hold.recovery.v1"
	// SchemaClaim is an operator's claim request (TypeClaimRequested).
	SchemaClaim = "github.claim.v1"
	// SchemaTool is the engineering tools' input and output.
	SchemaTool = "github.tool.v1"
	// FileSchema is the generic toolbelt file result: the `os` client reads
	// the file it names from the host and writes it to save_to in the
	// agent's own directory.
	FileSchema = extension.FileSchema
)

// Operation names.
const (
	OpContext      = "github.context"
	OpIssueView    = "github.issue.view"
	OpIssueComment = "github.issue.comment"
	OpIssueList    = "github.issue.list"
	OpIssueCreate  = "github.issue.create"
	OpIssueRelease = "github.issue.release"
	OpIssueClose   = "github.issue.close"
	OpPRList       = "github.pr.list"
	OpPRView       = "github.pr.view"
	OpPRCreate     = "github.pr.create"
	OpPRComment    = "github.pr.comment"
	OpPRReply      = "github.pr.reply"
	OpPRResolve    = "github.pr.resolve"
	OpPREdit       = "github.pr.edit"
	OpPRReview     = "github.pr.review"
	OpChecks       = "github.checks"
	OpUpload       = "github.attachment.upload"
	OpFetch        = "github.attachment.get"
	OpWait         = "github.wait"
	OpHoldStatus   = "github.hold.status"
	OpHold         = "github.hold"
)

// Operations lists every tool operation (for binding operation lists).
func Operations() []string { return extension.OperationNames(Declared()) }

// Declared declares each operation: its name, one-line summary and input
// (inproc.Declarer); the host gives the registered operations both.
func Declared() []extension.Operation {
	return []extension.Operation{
		{Name: OpContext, Summary: "Show this Work's repository, issue or PR, branch, base branch and where the project's rules are.",
			Input: extension.InputSchema[noInput]()},
		{Name: OpIssueView, Summary: "Read this Work's issue, or another by number, here or in another repository, with every comment and why its agent hasn't started; a long thread comes in parts, newest comments first.",
			Input: extension.InputSchema[issueViewInput]()},
		{Name: OpIssueComment, Summary: "Comment on this Work's issue, or another issue by number, there or in another repository.",
			Input: extension.InputSchema[issueCommentInput]()},
		{Name: OpIssueList, Summary: "List the open issues of this project's repository, or of another project's or repository's.",
			Input: extension.InputSchema[issueListInput]()},
		{Name: OpIssueCreate, Summary: "Open a new issue, here or in another repository, optionally held until conditions are met or a time comes, or put on the backlog.",
			Input: extension.InputSchema[issueCreateInput]()},
		{Name: OpIssueRelease, Summary: "Take an issue off the backlog, so it is worked unless something else still keeps it back.",
			Input: extension.InputSchema[issueReleaseInput]()},
		{Name: OpIssueClose, Summary: "Close this Work's own issue, when someone whose comments you act on asks you to.",
			Input: extension.InputSchema[issueCloseInput]()},
		{Name: OpPRList, Summary: "List the PRs of this Work's issue and any others this Work opened, open or not; with open, every open PR in the repository.",
			Input: extension.InputSchema[prListInput]()},
		{Name: OpPRSearch, Summary: "Search the repository's PRs, whoever opened them, by state, author, head and base branch, newest first, without their bodies; github.issue.list lists its open issues.",
			Input: extension.InputSchema[prSearchInput]()},
		{Name: OpPRView, Summary: "Read a PR with every comment, inline review comment and review on it, a long thread in parts with the newest first, and the names of the files it changes; github.pr.diff reads the changes.",
			Input: extension.InputSchema[prViewInput]()},
		{Name: OpPRDiff, Summary: "Read what a PR changes, or what changed since a commit: each file's patch, its lines numbered as github.pr.review takes them, a page at a time.",
			Input: extension.InputSchema[prDiffInput]()},
		{Name: OpFileView, Summary: "Read a text file of the repository, or of another in read_repos, whole or by line range, at this Work's version or a commit you name, such as the code around a PR's change.",
			Input: extension.InputSchema[fileViewInput]()},
		{Name: OpFileList, Summary: "List what a directory of the repository, or of another in read_repos, holds, or every file beneath it, at this Work's version or a commit you name.",
			Input: extension.InputSchema[fileListInput]()},
		{Name: OpFileSearch, Summary: "Find text or a regular expression in the files of the repository, or of another in read_repos, at this Work's version or a commit you name: each matching line with its file and number.",
			Input: extension.InputSchema[fileSearchInput]()},
		{Name: OpCommitList, Summary: "List a branch's latest commits, newest first, or those that changed a path, in the repository or another in read_repos.",
			Input: extension.InputSchema[commitListInput]()},
		{Name: OpCommitView, Summary: "Read a commit's message and what it changed, in the repository or another in read_repos: each file's patch, a page at a time.",
			Input: extension.InputSchema[commitViewInput]()},
		{Name: OpCommitCompare, Summary: "Read what changed between two branches or commits of the repository, or of another in read_repos, with or without a PR: each file's patch, a page at a time.",
			Input: extension.InputSchema[commitCompareInput]()},
		{Name: OpBranchList, Summary: "List the branches of the repository, or of another in read_repos, each with the commit it is at now.",
			Input: extension.InputSchema[branchListInput]()},
		{Name: OpPRCreate, Summary: "Open a PR from this issue's branch, linked to the issue so its merge closes it unless told otherwise; without an issue, or in another repository, from the branch you name.",
			Input: extension.InputSchema[prCreateInput]()},
		{Name: OpPRComment, Summary: "Comment on a PR's conversation.",
			Input: extension.InputSchema[prCommentInput]()},
		{Name: OpPRReply, Summary: "Reply in the inline review thread a PR comment is in.",
			Input: extension.InputSchema[prReplyInput]()},
		{Name: OpCommentEdit, Summary: "Replace the text of a comment this Work posted on its own issue or PR, such as a report it keeps up to date.",
			Input: extension.InputSchema[commentEditInput]()},
		{Name: OpPRResolve, Summary: "Resolve the inline review thread a PR comment is in, once its point is addressed.",
			Input: extension.InputSchema[prResolveInput]()},
		{Name: OpPREdit, Summary: "Change the title, description or draft state of an open PR this Work opened, or whether its merge closes the issue; an edit keeps the closing line unless closes_issue is false.",
			Input: extension.InputSchema[prEditInput]()},
		{Name: OpPRReview, Summary: "Submit one review of a PR: approve, request changes or comment, with optional inline comments.",
			Input: extension.InputSchema[prReviewInput]()},
		{Name: OpPRMerge, Summary: "Merge a PR at the head you read, once nobody on it is still working and GitHub's own rules allow it, else refused with its reason; a base branch with a merge queue queues it (state queued).",
			Input: extension.InputSchema[prMergeInput]()},
		{Name: OpPRDequeue, Summary: "Take a PR out of its base branch's merge queue, so GitHub doesn't merge it; it stays open.",
			Input: extension.InputSchema[prDequeueInput]()},
		{Name: OpPRUpdateBranch, Summary: "Bring a PR's branch up to date with its base, from the head you read, while no agent on it is working.",
			Input: extension.InputSchema[prUpdateBranchInput]()},
		{Name: OpWorkflowRun, Summary: "Start a workflow the repository's entry allows on a branch, with inputs; a retried call starts no second run.",
			Input: extension.InputSchema[workflowRunInput]()},
		{Name: OpChecks, Summary: "Show the state of every check on a PR's head commit, with links to failing ones.",
			Input: extension.InputSchema[checksInput]()},
		{Name: OpChecksLog, Summary: "Read the failing part of a GitHub Actions job's log, on a PR's head or in a workflow run you name, or save the whole log to a file.",
			Input: extension.InputSchema[checksLogInput]()},
		{Name: OpChecksRerun, Summary: "Run the failed GitHub Actions jobs on the head of this Work's own PR again, all or one, at the same commit, when the failure isn't the change's.",
			Input: extension.InputSchema[checksRerunInput]()},
		{Name: OpUpload, Summary: "Upload a file of up to 100 MiB to this Work's issue tracker and get a link to put in a comment.",
			Input: extension.InputSchema[uploadInput]()},
		{Name: OpFetch, Summary: "Download a file of up to 100 MiB a comment or link points to on GitHub, signed in, to a path you choose.",
			Input: extension.InputSchema[fetchInput]()},
		{Name: OpWait, Summary: "Park this Work until a PR, issue or job condition is met or a time comes; end the turn after calling it.",
			Input: extension.InputSchema[waitInput]()},
		{Name: OpHoldStatus, Summary: "Report whether this held issue still has something to wait for before it is worked.",
			Input: extension.InputSchema[noInput]()},
		{Name: OpHold, Summary: "Keep this held issue waiting until what it was opened to wait for happens.",
			Input: extension.InputSchema[noInput]()},
		{Name: OpGitCredential, Summary: "Answer git's credential request with a short-lived token for this Work's code repository.",
			Wants: "sign in to git for {path}", Input: extension.InputSchema[gitCredentialInput]()},
		{Name: OpGitRead, Summary: "Answer git's credential request with a short-lived token that can read this Work's code repository and not push to it.",
			Wants: "read {path} with git", Input: extension.InputSchema[gitCredentialInput]()},
	}
}

// Source is one registered GitHub extension entry the tools can act on.
type Source struct {
	Settings Settings
	// Connection is the ID of the connection the entry reads and writes
	// with (Client's).
	Connection string
	Client     *Client
	Projector  *Projector
}

// ToolsOptions configure Tools.
type ToolsOptions struct {
	Store storage.Store
	// Artifacts reads the file a call names and holds the files operations
	// hand back (extension.ToolbeltFiles): the host's artifact store. Nil
	// refuses a file by reference and hands a downloaded file back inline,
	// up to protocol.MaxOperationFileBytes.
	Artifacts storage.Artifacts
	// WakeSweep asks for a token sweep soon, after minting a token.
	WakeSweep func()
	// WakePosts asks for a projection pass soon, after leaving a post in a
	// repository only a binding grants for one to finish.
	WakePosts func()
	// Sources returns the registered sources (the host's live registry).
	Sources func() []Source
	// DryRun is the daemon's dry run, for the repositories only a binding
	// grants. A registered source carries it in its own settings.
	DryRun bool
	Now    func() time.Time
	// Jobs resolves a `job:<name>` condition (05-02): the named job's
	// correlation key in the scope and the Event types announcing one of its
	// runs ending. Nil, or an unknown job, refuses the condition.
	Jobs func(ctx context.Context, scope domain.ID, name string) (key domain.CorrelationKey, types []string, ok bool)
	// WaitProgress sets the progress line of a Work's active Wait, when a
	// GitHub operation declared it (the host's wait.progress). Nil shows
	// no progress.
	WaitProgress func(ctx context.Context, work domain.ID, progress string) error
	// Writers supplies the client of the calling binding's own `github`
	// connection (Authority.Connection), which its comments, replies and
	// reviews go out as. Nil leaves every binding on the entry's connection.
	Writers *Writers
	// MayRead answers whether a scope may depend on another scope's events
	// (its authorization.read_scopes). A condition on a project the scope
	// may not read is refused when it is resolved, saying how to allow it,
	// rather than when the wait registers. Nil leaves the check to the
	// runtime.
	MayRead func(reader, target domain.ID) error
	// MayFile answers whether a scope may file issues in, and comment on,
	// another scope's tracker (its authorization.file_scopes). Nil allows
	// no other scope.
	MayFile func(filer, target domain.ID) error
	// Own accepts a TypePullOwned or TypeDependencyMet Event into scope, derived from cause (the
	// calling attempt's trigger) when there is one, else as a root
	// (inproc.Host.AcceptDerivedInTx and AcceptInTx). Nil: a PR that isn't
	// from an issue's branch isn't given to the Work that opens it, and the
	// call says so.
	Own func(ctx context.Context, scope, cause domain.ID, e domain.Event) error
	// Opened declares to the host what an operation opened, in the
	// transaction that records it (inproc.Host.OpenedInTx). Nil declares
	// nothing.
	Opened func(tx storage.Tx, o extension.Opened) error
	// Accounts tells the accounts of this daemon's connections (nil: each
	// entry's own is the only one).
	Accounts AccountsFunc
	// Pending reads the input routed to a Work that no attempt has read
	// (the host's state.pending), which github.pr.merge and
	// github.pr.update-branch check every agent on the PR for. Nil: they
	// can't rule unread input out, and refuse.
	Pending func(ctx context.Context, work domain.ID) ([]inproc.PendingInput, error)
	// Retry, Hold and StartDelay say why Work hasn't started (inproc.Host),
	// which github.issue.view passes on. Nil: it can't say.
	Retry      RetryFunc
	Hold       HoldFunc
	StartDelay func(ctx context.Context, work domain.ID) (inproc.StartDelay, bool, error)
}

// Tools implements the operations.
type Tools struct {
	o   ToolsOptions
	git gitGrants
	// diffs are the PR diffs being read page by page, and reads what is
	// kept of the repositories read without a checkout.
	diffs lru[diffKey, pullDiff]
	reads repositoryReads
	// permissions are the commenters' permissions read lately, by entry
	// and repository (permissionMemo).
	permissionsMu sync.Mutex
	permissions   map[string]permissionMemo
}

// NewTools validates options.
func NewTools(o ToolsOptions) (*Tools, error) {
	if o.Store == nil || o.Sources == nil {
		return nil, storage.ErrInvalid
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Tools{o: o, diffs: lru[diffKey, pullDiff]{max: maxDiffCache}, reads: newRepositoryReads()}, nil
}

// Registration is the toolbelt registration: every operation, the families
// executions may emit, and the dependency filter.
func (t *Tools) Registration() extension.Registration {
	type handler = func(context.Context, *bound, json.RawMessage) (any, error)
	wrap := func(bind func(context.Context, extension.Authority) (*bound, error), f handler) func(context.Context, extension.Authority, domain.Payload) (domain.Payload, error) {
		return func(ctx context.Context, a extension.Authority, in domain.Payload) (domain.Payload, error) {
			ctx = spendFor(ctx, forAgents)
			b, err := bind(ctx, a)
			if err != nil {
				return domain.Payload{}, err
			}
			out, err := f(ctx, b, in.Data)
			if err != nil {
				return domain.Payload{}, refusal(err)
			}
			if p, ok := out.(domain.Payload); ok {
				return p, nil
			}
			data, err := json.Marshal(out)
			if err != nil {
				return domain.Payload{}, err
			}
			return domain.Payload{Schema: SchemaTool, Data: data}, nil
		}
	}
	// h binds the Work's issue; pr binds the Work with or without one;
	// repo binds a Work that has a repository, its issue's or its PR's;
	// code binds Work that opens PRs of its own.
	h := func(f handler) func(context.Context, extension.Authority, domain.Payload) (domain.Payload, error) {
		return wrap(t.bind, f)
	}
	repo := func(f handler) func(context.Context, extension.Authority, domain.Payload) (domain.Payload, error) {
		return wrap(t.bindRepo, f)
	}
	pr := func(f handler) func(context.Context, extension.Authority, domain.Payload) (domain.Payload, error) {
		return wrap(t.bindWork, f)
	}
	code := func(f handler) func(context.Context, extension.Authority, domain.Payload) (domain.Payload, error) {
		return wrap(t.bindCode, f)
	}
	r := extension.Registration{Version: extension.ContractVersion, Name: Type, EventTypes: []string{TypeHoldReleased, TypePullOwned, TypeDependencyMet},
		SealedEventTypes: []string{TypePullOwned, TypeDependencyMet},
		DependencyFilter: extension.PureFilter(DependencyFilter),
		Operations: []extension.Operation{
			{Name: OpContext, Handler: pr(t.context)},
			// Issue operations bind any Work: one without an issue of its
			// own (a triage, a job, a Slack thread) names the issue, and
			// files in its scope's tracker, with project another's, or with
			// repo any its access allows.
			{Name: OpIssueView, Handler: pr(t.issueView)},
			{Name: OpIssueComment, Handler: pr(t.issueComment)},
			{Name: OpIssueList, Handler: pr(t.issueList)},
			{Name: OpIssueCreate, Handler: pr(t.issueCreate)},
			{Name: OpIssueRelease, Handler: pr(t.issueRelease)},
			// Close takes no number: it binds an issue's Work, and closes
			// that issue alone.
			{Name: OpIssueClose, Handler: h(t.issueClose)},
			// List binds any Work: with open, a PR's own Work or a job
			// lists every open PR; otherwise it needs code work of its own.
			{Name: OpPRList, Handler: pr(t.prList)},
			// Search binds any Work: the repository's PRs, whoever opened
			// them, in a repository the Work's scope registers.
			{Name: OpPRSearch, Handler: pr(t.prSearch)},
			{Name: OpPRView, Handler: pr(t.prView)},
			{Name: OpPRDiff, Handler: pr(t.prDiff)},
			{Name: OpFileView, Handler: pr(t.fileView)},
			{Name: OpFileList, Handler: pr(t.fileList)},
			{Name: OpFileSearch, Handler: pr(t.fileSearch)},
			{Name: OpCommitList, Handler: pr(t.commitList)},
			{Name: OpCommitView, Handler: pr(t.commitView)},
			{Name: OpCommitCompare, Handler: pr(t.commitCompare)},
			{Name: OpBranchList, Handler: pr(t.branchList)},
			{Name: OpPRCreate, Handler: code(t.prCreate)},
			// Edit acts only on a PR this Work opened: whose body carries
			// its marker, which only create puts there, from its issue's
			// branch, or given to it when it opened it (TypePullOwned).
			{Name: OpPREdit, Handler: code(t.prEdit)},
			{Name: OpPRComment, Handler: pr(t.prComment)},
			{Name: OpPRReply, Handler: pr(t.prReply)},
			// Edit acts only on a comment this Work posted, on the issue
			// or PR it is working (ownComment, worksOn).
			{Name: OpCommentEdit, Handler: pr(t.commentEdit)},
			{Name: OpPRResolve, Handler: pr(t.prResolve)},
			{Name: OpPRReview, Handler: pr(t.prReview)},
			{Name: OpChecks, Handler: pr(t.checks)},
			{Name: OpChecksLog, Handler: pr(t.checksLog)},
			// Rerun acts only on a PR from the Work's own branch, or one
			// given to it when it opened it (ownHead).
			{Name: OpChecksRerun, Handler: code(t.checksRerun)},
			// Landing work binds any Work: the rules are checked here,
			// whoever asks.
			{Name: OpPRMerge, Handler: pr(t.prMerge)},
			{Name: OpPRDequeue, Handler: pr(t.prDequeue)},
			{Name: OpPRUpdateBranch, Handler: pr(t.prUpdateBranch)},
			{Name: OpWorkflowRun, Handler: pr(t.workflowRun)},
			{Name: OpUpload, Handler: h(t.upload)},
			{Name: OpFetch, Handler: repo(t.fetch)},
			{Name: OpHoldStatus, Handler: h(t.holdStatus)},
			{Name: OpGitCredential, Handler: pr(t.gitCredential), Serves: extension.CapabilityGitCredential},
			{Name: OpGitRead, Handler: pr(t.gitRead), Serves: extension.CapabilityGitCredential, ReadOnly: true},
			{Name: OpWait, Wait: t.waitPlan(false)},
			{Name: OpHold, Wait: t.waitPlan(true)},
		}}
	for i, op := range r.Operations {
		r.Operations[i] = named(op)
	}
	return r
}

// refuse is a safe refusal the agent reads verbatim.
func refuse(code, format string, args ...any) error {
	return &extension.OperationError{Code: code, Message: fmt.Sprintf(format, args...)}
}

// reason is what GitHub said about a refusal, as ": <message>" to end a
// sentence with, or "" when it said nothing.
func reason(err error) string {
	var s *StatusError
	if !errors.As(err, &s) || s.Message == "" {
		return ""
	}
	return ": " + s.Message
}

// pendingNote tells the agent what became of a write (what: "comment") not
// yet confirmed, from the failure that left it so: a later pass finishes it
// either way, so the agent need not retry.
func pendingNote(what string, err error) string {
	var limit *RateLimitError
	switch {
	case errors.As(err, &limit):
		return fmt.Sprintf("GitHub's rate limit is in force until %s, so the %s isn't sent yet; it will be sent once after that; do not send it again", limit.Until.UTC().Format(time.RFC3339), what)
	case errors.Is(err, ErrCredential), IsStatus(err, http.StatusUnauthorized):
		return fmt.Sprintf("GitHub wouldn't take the connection's credential, so the %s isn't sent yet; it will be sent once GitHub does; report it as a problem and do not send it again", what)
	}
	return fmt.Sprintf("the %s is being confirmed and will appear once; do not send it again", what)
}

// The refusals of a call GitHub couldn't answer for now, which may work later.
const (
	codeRateLimited = "github_rate_limited"
	codeUnavailable = "github_unavailable"
)

// missing reports that GitHub has no such item, or has moved it to another
// repository.
func missing(err error) bool {
	return errors.Is(err, errGone) || IsStatus(err, http.StatusNotFound) || IsStatus(err, http.StatusGone)
}

// refusal maps service failures onto safe refusals: the agent learns what to
// do next, never a token, a reference or a raw service body.
func refusal(err error) error {
	var op *extension.OperationError
	var limit *RateLimitError
	switch {
	case errors.As(err, &op):
		return err
	case errors.Is(err, extension.ErrUnauthorized), errors.Is(err, extension.ErrInvalid):
		return err
	case errors.As(err, &limit):
		return refuse(codeRateLimited, "GitHub's rate limit is in force until %s; try again after that", limit.Until.UTC().Format(time.RFC3339))
	case errors.Is(err, ErrWriter):
		return refuse("github_writer", "this binding's own GitHub connection can't be written as (removed, invalid, or another GitHub than the repository's); report it as a problem")
	case errors.Is(err, ErrCredential), IsStatus(err, http.StatusUnauthorized):
		return refuse("github_credential", "the GitHub connection's credential could not be used; report it as a problem")
	case missing(err):
		return refuse("not_found", "GitHub has no such item (or this connection cannot see it)")
	case IsStatus(err, http.StatusForbidden):
		var se *StatusError
		if errors.As(err, &se) {
			if needs := acceptedNeeds(se.Accepted); needs != "" {
				return refuse("github_forbidden", "GitHub refused the request for this connection: it says it needs %s", needs)
			}
		}
		return refuse("github_forbidden", "GitHub refused the request for this connection%s", reason(err))
	case IsStatus(err, http.StatusUnprocessableEntity):
		return refuse("github_unprocessable", "GitHub rejected the request as invalid%s", reason(err))
	case refused(err):
		return refuse("github_refused", "GitHub refused the request%s", reason(err))
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	}
	return refuse(codeUnavailable, "GitHub could not be reached or answered with an error; try again")
}

// bound is the Work a call serves, resolved from durable state.
type bound struct {
	a      extension.Authority
	access *RepoAccess // the binding's access.github; nil without one
	op     string      // the operation being called, which access goes by
	work   domain.Work
	key    domain.CorrelationKey
	issue  Source // owns the issue (its tracker)
	code   Source // owns the code (PRs); equal to issue without a shared tracker
	number int    // the issue; 0 when the Work owns none (bindWork only)
	// pull is the PR a PR's own Work is for (it owns the PR's key, key,
	// and no issue); 0 otherwise.
	pull int
	// named are the logins the Work's route names (Tools.named), read
	// where a call goes by them.
	named []string
	// before is the finished Work that Work without an issue succeeds,
	// latest first, read where a call goes by the PRs it opened
	// (Tools.inherit).
	before []domain.Work
	// ack marks an issue's acknowledgement Work: it owns the copy of the
	// issue's opening (key), not the issue, so it reads and comments on
	// number but does no issue Work's work (PRs, holds, uploads).
	ack bool
}

// bind resolves the Work a call serves and the GitHub issue it owns.
func (t *Tools) bind(ctx context.Context, a extension.Authority) (*bound, error) {
	b, err := t.bindWork(ctx, a)
	if err != nil {
		return nil, err
	}
	if b.number == 0 {
		return nil, refuse("no_issue", "this Work is not a GitHub issue of a registered repository")
	}
	if b.ack {
		return nil, refuse("acknowledgement", "this Work acknowledges issue #%d; it may read the issue and comment on it, and nothing more", b.number)
	}
	return b, b.allow(b.issue)
}

// bindRepo resolves a Work that has a repository: an issue's Work, or a
// PR's own Work, which reads issues and links in its PR's repository.
func (t *Tools) bindRepo(ctx context.Context, a extension.Authority) (*bound, error) {
	b, err := t.bindWork(ctx, a)
	if err != nil {
		return nil, err
	}
	if b.number == 0 && b.pull == 0 {
		return nil, refuse("no_issue", "this Work is not a GitHub issue of a registered repository")
	}
	return b, nil
}

// bindCode resolves a Work that opens PRs of its own: an issue's Work, or
// Work that owns no issue (a Slack thread, a job, a webhook delivery, child
// Work), which opens them in a repository its scope registers and keeps
// those it opened (tools_owned.go). A PR's own Work works on that PR, and opens
// others only where its binding's access says so. An acknowledgement only
// comments.
func (t *Tools) bindCode(ctx context.Context, a extension.Authority) (*bound, error) {
	b, err := t.bindWork(ctx, a)
	if err != nil {
		return nil, err
	}
	if b.ack {
		return nil, refuse("acknowledgement", "this Work acknowledges issue #%d; it may read the issue and comment on it, and nothing more", b.number)
	}
	if b.pull > 0 && b.access == nil {
		return nil, refuse("pull_request_work", "this Work is PR #%d's own: it works on that PR and opens or edits no PR of its own. An operator can let it, by listing the repositories in its binding's access.github", b.pull)
	}
	return b, nil
}

// bindWork resolves the Work a call serves, with the GitHub issue it owns
// when it owns one, and what its binding's access lets it use.
func (t *Tools) bindWork(ctx context.Context, a extension.Authority) (*bound, error) {
	b, err := t.ownedBy(ctx, a)
	if err != nil || a.Access == nil {
		return b, err
	}
	access, err := ParseAccess(a.Access)
	if err != nil {
		return nil, refuse("invalid_access", "this run's binding has an access.github that can't be read, so it may use no repository; report it as a problem")
	}
	b.access = &access
	b.op, _ = ctx.Value(calling{}).(string)
	return b, nil
}

// ownedBy is bindWork before the binding's access.
func (t *Tools) ownedBy(ctx context.Context, a extension.Authority) (*bound, error) {
	var w domain.Work
	if err := t.o.Store.Transact(ctx, storage.Guard{Now: t.o.Now()}, func(tx storage.Tx) error {
		var err error
		w, err = tx.Work(a.WorkID)
		return err
	}); err != nil {
		return nil, extension.ErrUnauthorized
	}
	if w.ScopeID != a.ScopeID {
		return nil, extension.ErrUnauthorized
	}
	sources := t.o.Sources()
	for _, k := range w.CorrelationKeys {
		n, _, ok := ParseIssueKey(k.ExternalID)
		if !ok {
			continue
		}
		b := &bound{a: a, work: w, key: k, number: n}
		found := false
		for _, s := range sources {
			if s.Settings.Scope == string(w.ScopeID) && s.Settings.Namespace == k.Source && s.Settings.TrackIssues {
				b.issue, b.code, found = s, s, true
				break
			}
		}
		if !found {
			continue
		}
		for _, s := range sources {
			if s.Settings.Scope == string(w.ScopeID) && s.Settings.SharedTracker && s.Settings.TrackerNS == k.Source {
				b.code = s
				break
			}
		}
		return b, nil
	}
	for _, k := range w.CorrelationKeys {
		n, ok := ParseIssueAckKey(k.ExternalID)
		if !ok {
			continue
		}
		for _, s := range sources {
			if s.Settings.Scope == string(w.ScopeID) && s.Settings.Namespace == k.Source && s.Settings.TrackIssues {
				return &bound{a: a, work: w, key: k, issue: s, code: s, number: n, ack: true}, nil
			}
		}
	}
	for _, k := range w.CorrelationKeys {
		n, ok := ParsePullRequestKey(k.ExternalID)
		if !ok {
			continue
		}
		for _, s := range sources {
			if s.Settings.Scope == string(w.ScopeID) && s.Settings.Namespace == k.Source {
				return &bound{a: a, work: w, key: k, code: s, issue: t.trackerOf(s), pull: n}, nil
			}
		}
	}
	return &bound{a: a, work: w}, nil
}

// pullSource is the repository a PR operation acts on: the one the call
// names, else the Work's own code repository (its issue's, or the PR's it
// is for), else the scope's only registered one, else the one the
// binding grants (granted) when the scope registers none. A named
// repository must be one the scope registers or the binding grants. The PR
// need not belong to this Work, and its key is never attached to it: PRs
// are keyed to their tracker issue and may be another Work's (B04). A binding
// with access has the repositories that lists, and no others (accessPull).
func (t *Tools) pullSource(b *bound, repo string) (Source, error) {
	repo = strings.TrimSpace(repo)
	if b.access != nil {
		return t.accessPull(b, repo)
	}
	if (b.number > 0 || b.pull > 0) && (repo == "" || strings.EqualFold(repo, b.code.Settings.Repo)) {
		return b.code, nil
	}
	var registered []Source
	for _, s := range t.o.Sources() {
		if s.Settings.Scope != string(b.work.ScopeID) {
			continue
		}
		if repo != "" && strings.EqualFold(s.Settings.Repo, repo) {
			return s, nil
		}
		if !registers(registered, s.Settings.Repo) {
			registered = append(registered, s)
		}
	}
	// The binding's repository is looked at only when no entry answers.
	var grant *Source
	if repo != "" || len(registered) != 1 {
		if g, ok := t.granted(b.work.ScopeID, b.a); ok && !registers(registered, g.Settings.Repo) {
			if repo != "" && strings.EqualFold(g.Settings.Repo, repo) {
				return g, nil
			}
			grant = &g
		}
	}
	switch {
	case repo != "":
		return Source{}, refuse("unregistered_repo", "%s isn't a repository this Work's scope registers or its binding grants", repo)
	case len(registered) == 1:
		return registered[0], nil
	case len(registered) == 0 && grant != nil:
		return *grant, nil
	case len(registered) == 0:
		return Source{}, refuse("no_repository", "this Work's scope registers no GitHub repository, and its binding grants none")
	}
	names := make([]string, 0, len(registered)+1)
	for _, s := range registered {
		names = append(names, s.Settings.Repo)
	}
	if grant != nil {
		names = append(names, grant.Settings.Repo)
	}
	return Source{}, refuse("repo_required", "this Work's scope registers several repositories (%s): name one with repo", strings.Join(names, ", "))
}

// writer is the connection the calling execution's binding writes to GitHub
// as: the `github` connection the binding names (Authority.Connection), or ""
// for the entry's own when it names none, names the entry's, or names a
// connection of another type.
func (t *Tools) writer(b *bound, src Source) (string, error) {
	id, _, err := t.bindingClient(b, src)
	return id, err
}

// bindingClient is the connection the calling execution's binding acts as
// on src's GitHub and its client: as writer, or src's own ("" and
// src.Client) when the binding names no `github` connection of its own.
func (t *Tools) bindingClient(b *bound, src Source) (string, *Client, error) {
	id := b.a.Connection
	// Another project's tracker is written on its own connection: the
	// binding's is granted in this Work's scope, not that one.
	if id == "" || id == src.Connection || src.Settings.Scope != string(b.work.ScopeID) {
		return "", src.Client, nil
	}
	switch c, err := t.o.Writers.Client(b.work.ScopeID, id, src.Client); {
	case errors.Is(err, errNotWriter):
		return "", src.Client, nil
	case err != nil:
		return "", nil, err
	default:
		return id, c, nil
	}
}

// ownRepo reports whether src is the code repository of the Work's issue.
func (b *bound) ownRepo(src Source) bool {
	return b.number > 0 && src.Settings.Repo == b.code.Settings.Repo
}

// replyRepo is the repo field a reply hint carries: empty for the Work's own
// code repository, which the call finds without it.
func replyRepo(b *bound, src Source) string {
	if b.ownRepo(src) {
		return ""
	}
	return fmt.Sprintf("\"repo\": %q, ", src.Settings.Repo)
}

func decode(data json.RawMessage, v any) error {
	if err := strict(data, v); err != nil {
		return refuse("invalid_input", "the input is malformed or has unknown fields: %s", safeDecodeError(err))
	}
	return nil
}

func safeDecodeError(err error) string {
	msg := err.Error()
	if len(msg) > 120 {
		msg = msg[:120]
	}
	return msg
}

// intentID is a call's stable write identity: its request ID when the agent
// supplied one, else the digest of the operation and input, so a retried
// call never writes twice.
func intentID(ctx context.Context, b *bound, op string, data json.RawMessage) string {
	if id := extension.CallRequestID(ctx); id != "" {
		return callPrefix + string(b.a.ExecutionID) + "/" + id
	}
	return callPrefix + string(b.a.ExecutionID) + "/" + op + "/" + digest(string(data))[:24]
}

func issueRef(s Settings, keyword string, number int) string {
	if s.SharedTracker {
		return keyword + " " + s.TrackerRepo + "#" + strconv.Itoa(number)
	}
	return keyword + " #" + strconv.Itoa(number)
}

// linkBody links a PR body to its issue with `Closes #N`, or `Refs #N` when
// closes is false (one PR of several, whose merge mustn't close the issue),
// unless the body already names the issue with a keyword of its own.
// Ingress links the PR by its `Refs` and by its branch either way.
func linkBody(s Settings, number int, body string, closes bool) string {
	if slices.Contains(bodyRefs(s, body), number) {
		return body
	}
	keyword := "Closes"
	if !closes {
		keyword = "Refs"
	}
	return issueRef(s, keyword, number) + "\n\n" + body
}

// issueBranch is the branch an issue's Work works on when its config names no
// other.
func issueBranch(number int) string { return "agent/issue-" + strconv.Itoa(number) }

// branch is the one the issue's Work works on: what its workspace was made on,
// or until it has one, the usual name where the repository's branch_pattern
// takes it.
func (b *bound) branch() string {
	if line := b.a.Line(); line != "" {
		return line
	}
	branch := issueBranch(b.number)
	if b.code.Settings.Branch != nil && !b.code.Settings.Branch.MatchString(branch) {
		return ""
	}
	return branch
}

func (t *Tools) base(ctx context.Context, b *bound) (string, error) {
	return baseOf(ctx, b.code)
}

// ---- context and issues ------------------------------------------------------

// noInput is the input of an operation that takes none.
type noInput struct{}

func (t *Tools) context(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in noInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	out, err := t.workContext(ctx, b)
	if err == nil && b.access != nil {
		out["access"] = b.access.Repos
	}
	return out, err
}

func (t *Tools) workContext(ctx context.Context, b *bound) (map[string]any, error) {
	if b.code.Client != nil && b.allow(b.code) != nil {
		return map[string]any{"work": string(b.work.ID), "scope": string(b.work.ScopeID),
			"note": "this Work is on " + b.code.Settings.Repo + ", which its binding's access.github doesn't list, so this run may not use it; access has what it may"}, nil
	}
	if b.number == 0 {
		if b.pull == 0 {
			return t.ownedContext(ctx, b)
		}
		// A PR's own Work: the PR is what it is about.
		return map[string]any{"repo": b.code.Settings.Repo, "pr": b.pull,
			"pr_url": b.code.Client.web + "/" + b.code.Settings.Repo + "/pull/" + strconv.Itoa(b.pull),
			"work":   string(b.work.ID), "scope": string(b.work.ScopeID),
			"rules": "the repository's CLAUDE.md or AGENTS.md (and any rule skills they list)"}, nil
	}
	if b.ack {
		// An acknowledgement: the issue it answers, and no branch to work on.
		return map[string]any{"repo": b.code.Settings.Repo, "issue": b.number, "acknowledgement": true,
			"issue_url": b.issue.Client.web + "/" + b.issue.Settings.Repo + "/issues/" + strconv.Itoa(b.number),
			"work":      string(b.work.ID), "scope": string(b.work.ScopeID)}, nil
	}
	base, err := t.base(ctx, b)
	if err != nil {
		return nil, err
	}
	return map[string]any{"repo": b.code.Settings.Repo, "tracker": b.issue.Settings.Repo, "issue": b.number,
		"issue_url": b.issue.Client.web + "/" + b.issue.Settings.Repo + "/issues/" + strconv.Itoa(b.number),
		"branch":    b.branch(), "base": base, "work": string(b.work.ID), "scope": string(b.work.ScopeID),
		"rules": "the repository's CLAUDE.md or AGENTS.md (and any rule skills they list)"}, nil
}

type commentView struct {
	ID     int64  `json:"id"`
	Kind   string `json:"kind"`
	Author string `json:"author"`
	Agent  string `json:"agent,omitempty"`
	Bot    bool   `json:"bot,omitempty"`
	At     string `json:"at"`
	URL    string `json:"url"`
	Path   string `json:"path,omitempty"`
	Line   int    `json:"line,omitempty"`
	State  string `json:"state,omitempty"`
	Reply  string `json:"reply,omitempty"`
	Body   string `json:"body"`
	// NotAdmitted is that the author isn't admitted (thread.given).
	NotAdmitted bool `json:"not_admitted,omitempty"`
	// BodyPart says which of the body's bytes this is, when it isn't all.
	BodyPart string `json:"body_part,omitempty"`
	// user and association are who wrote it, as GitHub says.
	user        rawUser
	association string
}

func view(kind string, c rawComment, reply string) commentView {
	v := commentView{user: c.User, association: c.Association, ID: c.ID, Kind: kind, Author: c.User.Login, NotAdmitted: true, Bot: c.User.Type == "Bot", URL: c.HTMLURL, Path: c.Path, State: c.State, Reply: reply, Body: strings.TrimSpace(unsigned(c.Body))}
	if a := ParseAgent(c.Body); a != nil {
		v.Agent = "agent"
		if a.Work != "" {
			v.Agent = "agent on " + a.Work
		}
	}
	if t := firstTime(c.CreatedAt, c.SubmittedAt, c.UpdatedAt); !t.IsZero() {
		v.At = t.Format(time.RFC3339)
	}
	if c.Line != nil {
		v.Line = *c.Line
	} else if c.OriginalLine != nil {
		v.Line = *c.OriginalLine
	}
	return v
}

// stamp is how an operation gives a time GitHub reported.
func stamp(at time.Time) string { return at.UTC().Format(time.RFC3339) }

type issueViewInput struct {
	Number  int    `json:"number,omitempty" doc:"the issue to read; defaults to this Work's issue, and is required with project"`
	Project string `json:"project,omitempty" doc:"another project (its ID or name) whose issue to read; this Work's project if omitted"`
	Repo    string `json:"repo,omitempty" doc:"instead of project, the repository (owner/name) the issue is in, one github.context shows this run has access to; number is then required"`
	Next    string `json:"next,omitempty" doc:"the next value of the reply before, with the same number and project or repo, to read on in a thread too long for one reply"`
}

func (t *Tools) issueView(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in issueViewInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	at, err := t.issuesIn(ctx, b, in.Project, in.Repo, false)
	if err != nil {
		return nil, err
	}
	n, err := at.issue(b, in.Number)
	if err != nil {
		return nil, err
	}
	src, reply := at.Source, at.hint
	if at.other || b.number == 0 {
		reply += fmt.Sprintf("\"number\": %d, ", n)
	}
	repo := src.Settings.Repo
	i, err := src.Client.Issue(ctx, repo, n)
	if err != nil {
		return nil, err
	}
	comments, err := src.Client.IssueComments(ctx, repo, n, time.Time{})
	if err != nil {
		return nil, err
	}
	var labels []string
	for _, l := range i.Labels {
		labels = append(labels, l.Name)
	}
	about := map[string]any{"number": n, "title": i.Title, "url": i.HTMLURL, "state": i.State, "author": i.User.Login, "labels": labels,
		"created_at": stamp(i.CreatedAt), "updated_at": stamp(i.UpdatedAt)}
	if i.State == "open" {
		waiting, err := t.notStarted(ctx, b, at.tracker, n)
		if err != nil {
			return nil, err
		}
		if waiting != nil {
			about["not_started"] = waiting
		}
	}
	admits, err := t.speakers(ctx, b, src)
	if err != nil {
		return nil, err
	}
	views := []commentView{}
	for _, c := range comments {
		views = append(views, view(KindIssue, c, fmt.Sprintf("call %s {%s\"body\": …}", OpIssueComment, reply)))
	}
	return (&thread{op: OpIssueView, repo: repo, number: n, about: about, body: strings.TrimSpace(unsigned(i.Body)), comments: views, admits: admits}).reply(in.Next)
}

func (t *Tools) post(ctx context.Context, b *bound, src Source, intent Intent) (any, error) {
	if err := b.allow(src); err != nil {
		return nil, err
	}
	writer, err := t.writer(b, src)
	if err != nil {
		return nil, err
	}
	intent.Writer, intent.Agent = writer, isAgent(b.work.LatestExecutor)
	state, err := src.Projector.Deliver(ctx, intent)
	if errors.Is(err, ErrWriter) || err != nil && state != intentAttempted && state != intentPending {
		return nil, err
	}
	out := map[string]any{"state": state}
	if id, url, ok, e := src.Projector.IntentComment(ctx, intent.ID); e == nil && ok {
		out["state"], out["comment_id"], out["url"] = intentPosted, id, url
		return out, nil
	}
	if src.Settings.Projection.DryRun {
		out["state"] = "dry_run"
		out["note"] = "dry run: nothing was posted"
		return out, nil
	}
	what := "comment"
	if intent.Review != nil {
		what = "review"
	}
	out["state"], out["note"] = "pending", pendingNote(what, err)
	return out, nil
}

type issueCommentInput struct {
	Body    string `json:"body" doc:"the comment, in Markdown; must not be empty"`
	Number  int    `json:"number,omitempty" doc:"the issue to comment on; defaults to this Work's issue, and is required with project"`
	Project string `json:"project,omitempty" doc:"another project (its ID or name) whose issue to comment on; this project must be allowed to file there"`
	Repo    string `json:"repo,omitempty" doc:"instead of project, the repository (owner/name) the issue is in, one github.context shows this run has access to; number is then required"`
}

func (t *Tools) issueComment(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in issueCommentInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Body) == "" {
		return nil, refuse("empty_body", "the body is empty")
	}
	at, err := t.issuesIn(ctx, b, in.Project, in.Repo, true)
	if err != nil {
		return nil, err
	}
	n, err := at.issue(b, in.Number)
	if err != nil {
		return nil, err
	}
	return t.post(ctx, b, at.Source, Intent{ID: intentID(ctx, b, OpIssueComment, data), Work: b.work.ID, Number: n, Body: in.Body, Durable: true})
}

type issueListInput struct {
	Project string `json:"project,omitempty" doc:"another project (its ID or name) whose open issues to list; this Work's project if omitted"`
	Repo    string `json:"repo,omitempty" doc:"instead of project, the repository (owner/name) whose open issues to list, one github.context shows this run has access to"`
}

func (t *Tools) issueList(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in issueListInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	src, err := t.issuesIn(ctx, b, in.Project, in.Repo, false)
	if err != nil {
		return nil, err
	}
	issues, err := src.Client.OpenIssues(ctx, src.Settings.Repo)
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for _, i := range issues {
		var labels []string
		for _, l := range i.Labels {
			labels = append(labels, l.Name)
		}
		out = append(out, map[string]any{"number": i.Number, "title": i.Title, "labels": labels,
			"created_at": stamp(i.CreatedAt), "updated_at": stamp(i.UpdatedAt), "url": i.HTMLURL})
	}
	return map[string]any{"issues": out}, nil
}

// notIssue says what a Work that owns no issue is, for a refusal.
func notIssue(b *bound) string {
	if b.pull > 0 {
		return fmt.Sprintf("this Work is PR #%d, not an issue", b.pull)
	}
	return "this Work is not a GitHub issue"
}

// ownTracker is the tracker and code repository of the Work's own scope:
// its issue's (or its PR's) when it has one, else the scope's first
// registered tracker, so a Work without an issue (a triage, a scheduled
// job, a Slack thread) still files and reads in its own project; else the
// repository its binding grants (granted).
func (t *Tools) ownTracker(b *bound) (issue, code Source, err error) {
	if b.number > 0 || b.pull > 0 {
		return b.issue, b.code, nil
	}
	if b.access != nil {
		return t.accessTracker(b)
	}
	issue, code, found := t.trackerIn(b.work.ScopeID)
	if !found {
		if g, ok := t.granted(b.work.ScopeID, b.a); ok {
			return g, g, nil
		}
		return Source{}, Source{}, refuse("no_repository", "project %s has no GitHub issue tracker registered, and this Work's binding grants no repository; name another project with project", b.work.ScopeID)
	}
	return issue, code, nil
}

// issueHome is where an issue operation acts.
type issueHome struct {
	Source
	// tracker is the entry whose routes work the repository's issues: the
	// Source itself, or another project's. None does when it is empty.
	tracker Source
	// other is that this isn't where the Work's own issue is, and project
	// that it is another project's tracker, named as one.
	other, project bool
	// in names it in a refusal, and hint in the input of a further call.
	in, hint string
}

// issue is the issue a call acts on, by the number it gives, or else the
// Work's own.
func (h issueHome) issue(b *bound, number int) (int, error) {
	switch {
	case number > 0:
		return number, nil
	case h.other && h.in != "":
		return 0, refuse("number_required", "name the issue in %s with number", h.in)
	case b.number <= 0:
		return 0, refuse("number_required", "%s: name the issue with number", notIssue(b))
	}
	return b.number, nil
}

// issuesIn is where an issue operation acts: the repository the call names,
// which only the binding's access allows (accessIssues), else the tracker of
// the project it names, else the Work's own (issueProject).
func (t *Tools) issuesIn(ctx context.Context, b *bound, project, repo string, filing bool) (issueHome, error) {
	project, repo = strings.TrimSpace(project), strings.TrimSpace(repo)
	switch {
	case repo != "" && project != "":
		return issueHome{}, refuse("invalid_input", "give project or repo, not both: each says where the issue is")
	case repo != "" && b.access != nil:
		return t.accessIssues(ctx, b, repo)
	}
	src, other, err := t.issueProject(ctx, b, project, filing)
	if err != nil {
		return issueHome{}, err
	}
	if repo != "" && !strings.EqualFold(repo, src.Settings.Repo) {
		return issueHome{}, refuse("unregistered_repo", "this run's issues are in %s. An operator can let it use those of another repository by listing that in its binding's access.github, or name another project with project", src.Settings.Repo)
	}
	if b.access != nil && !other && b.number == 0 && b.pull == 0 {
		// The repository its access gives it, as if the call had named it.
		at, err := t.accessIssues(ctx, b, src.Settings.Repo)
		at.in = ""
		return at, err
	}
	at := issueHome{Source: src, other: other, project: other}
	if !src.grantedOnly() {
		at.tracker = src
	}
	if other {
		at.in, at.hint = "project "+project, fmt.Sprintf("\"project\": %q, ", project)
	}
	return at, nil
}

// issueProject is the tracker an issue operation acts on: the Work's own
// scope's (ownTracker) when project is empty or names its own scope, else
// that project's registered tracker (other is then true). Filing (create, comment) needs
// the project in this scope's authorization.file_scopes; looking (list,
// view) is allowed by file_scopes or read_scopes. A refusal names the grant
// to add, so the agent can tell the owner. Either way the repository must be
// one the binding's access lists, when it has one.
func (t *Tools) issueProject(ctx context.Context, b *bound, project string, filing bool) (src Source, other bool, err error) {
	if src, other, err = t.projectTracker(ctx, b, project, filing); err == nil {
		err = b.allow(src)
	}
	return src, other, err
}

func (t *Tools) projectTracker(ctx context.Context, b *bound, project string, filing bool) (src Source, other bool, err error) {
	project = strings.TrimSpace(project)
	if project == "" || project == string(b.work.ScopeID) {
		if src, _, err = t.ownTracker(b); err != nil {
			return Source{}, false, err
		}
		src, err = t.asRouted(ctx, src)
		return src, false, err
	}
	scope, err := t.scopeNamed(ctx, project)
	if err != nil {
		return Source{}, false, err
	}
	if scope == "" {
		return Source{}, false, refuse("no_project", "no project here is called %s", project)
	}
	if scope == b.work.ScopeID {
		if src, _, err = t.ownTracker(b); err != nil {
			return Source{}, false, err
		}
		src, err = t.asRouted(ctx, src)
		return src, false, err
	}
	mayFile := t.o.MayFile != nil && t.o.MayFile(b.work.ScopeID, scope) == nil
	mayRead := t.o.MayRead != nil && t.o.MayRead(b.work.ScopeID, scope) == nil
	switch {
	case filing && !mayFile:
		return Source{}, false, refuse("not_allowed", "project %s may not file issues in %s; to allow it, add %q to %s's authorization.file_scopes", b.work.ScopeID, scope, string(scope), b.work.ScopeID)
	case !filing && !mayFile && !mayRead:
		return Source{}, false, refuse("not_allowed", "project %s may not read %s's issues; to allow it, add %q to %s's authorization.file_scopes (or read_scopes)", b.work.ScopeID, scope, string(scope), b.work.ScopeID)
	}
	issue, _, found := t.trackerIn(scope)
	if !found {
		return Source{}, false, refuse("no_project", "project %s has no GitHub repository registered", project)
	}
	src, err = t.asRouted(ctx, issue)
	return src, true, err
}

// asRouted is src with what an entry follows of its config (Settings.following)
// read from the stored scope, as the routes read it (settingsFor). An apply
// reaches the routes before the registered entry, and an operation that
// answers for them, or writes a label they act on, would otherwise follow
// rules they no longer do. The rest of the settings stay the registration's,
// which its client and projector run with. A source whose entry the scope no longer has (or never had: granted)
// is returned as it is.
func (t *Tools) asRouted(ctx context.Context, src Source) (Source, error) {
	now, ok, err := currentSettings(ctx, t.o.Store, t.o.Now(), src.Settings)
	if err != nil {
		return Source{}, err
	}
	if ok {
		src.Settings = src.Settings.following(now)
	}
	return src, nil
}

// holdFor reads conditions and a time into a hold, checking each names
// something that exists and has not already happened.
func (t *Tools) holdFor(ctx context.Context, b *bound, conds []string, until string) (Hold, []resolvedCond, error) {
	var h Hold
	if until != "" {
		at, err := ParseTime(until)
		if err != nil {
			return h, nil, refuse("invalid_time", "%q isn't a time: use an ISO instant like 2026-10-25T09:00Z", until)
		}
		if !at.After(t.o.Now()) {
			return h, nil, refuse("time_past", "%s is already past", at.Format(time.RFC3339))
		}
		h.Until = &at
	}
	var resolved []resolvedCond
	for _, arg := range conds {
		c, err := ParseCond(arg)
		if err != nil {
			return h, nil, refuse(codeInvalidCondition, "%s", err.Error())
		}
		r, err := t.resolveCond(ctx, b, c, nil)
		if err != nil {
			return h, nil, err
		}
		if r.met != "" {
			return h, nil, refuse("already_met", "%s: no need to wait, carry on now", r.met)
		}
		h.Conds = append(h.Conds, r.cond)
		resolved = append(resolved, r)
	}
	if len(h.Conds) == 0 && h.Until == nil {
		return h, nil, refuse("nothing_to_wait_for", "say what to wait for: a condition, until <time>, or both")
	}
	return h, resolved, nil
}

type issueCreateInput struct {
	Title   string   `json:"title" doc:"the issue's title; must not be empty"`
	Body    string   `json:"body" doc:"the issue's description, in Markdown; must not be empty"`
	Wait    []string `json:"wait,omitempty" doc:"conditions to hold the issue for before it is worked, any one of which starts it: pr:<n>[:merged|closed|commented|pushed|checks|<state>], issue:<n>[:closed|<state>] or job:<name>, with <project>/<n> or <project>/<name> for another project's"`
	Until   string   `json:"until,omitempty" doc:"a future ISO time (e.g. 2026-10-25T09:00Z) to hold the issue until; with wait, whichever comes first"`
	Project string   `json:"project,omitempty" doc:"another project (its ID or name) to open the issue in; this project must be allowed to file there, and the issue can't then be held"`
	Repo    string   `json:"repo,omitempty" doc:"instead of project, the repository (owner/name) to open the issue in, one github.context shows this run has access to; the issue can't then be held"`
	Backlog bool     `json:"backlog,omitempty" doc:"put the issue on the backlog, so it isn't worked until it is taken off (github.issue.release); not with wait or until"`
}

func (t *Tools) issueCreate(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in issueCreateInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Title) == "" || strings.TrimSpace(in.Body) == "" {
		return nil, refuse("missing_field", "title and body are required")
	}
	body, labels := in.Body, []string(nil)
	held := len(in.Wait) > 0 || in.Until != ""
	if held && in.Backlog {
		return nil, refuse("backlog_held", "a backlogged issue waits to be taken off the backlog, so it can't also be held: give backlog, or wait/until, not both")
	}
	at, err := t.issuesIn(ctx, b, in.Project, in.Repo, true)
	if err != nil {
		return nil, err
	}
	src := at.Source
	switch {
	case held && at.project:
		return nil, refuse("hold_unsupported", "an issue in project %s can't be held: open it without wait or until, and that project's routes pick it up", in.Project)
	case held && src.grantedOnly():
		return nil, refuse("hold_unsupported", "nothing in this project works the issues of %s, so one there can't be held: open it without wait or until", src.Settings.Repo)
	case held && strings.TrimSpace(in.Repo) != "" && at.other:
		// Held, it reads its conditions as about its own repository, and the
		// caller means them about the Work's.
		return nil, refuse("hold_unsupported", "an issue opened with repo can't be held: open it in %s without wait or until, or with backlog", src.Settings.Repo)
	case in.Backlog && at.tracker.Client == nil:
		return nil, refuse("backlog_unsupported", "nothing here works the issues of %s, so it has no backlog: open the issue without backlog", src.Settings.Repo)
	}
	if in.Backlog {
		l := at.tracker.Settings.Labels.Backlog()
		if l == "" {
			return nil, refuse("backlog_unsupported", "this project keeps no backlog (no skip labels are configured), so the issue would be worked at once")
		}
		labels = []string{l}
	}
	var h Hold
	if held {
		if labels, err = t.holdLabels(ctx, src); err != nil {
			return nil, err
		}
		if h, _, err = t.holdFor(ctx, b, in.Wait, in.Until); err != nil {
			return nil, err
		}
		body += "\n\n" + h.Marker()
	}
	issue, state, err := src.Projector.CreateIssue(ctx, IssueIntent{ID: intentID(ctx, b, OpIssueCreate, data), Work: b.work.ID, Execution: b.a.ExecutionID, Title: in.Title, Body: body, Labels: labels, Agent: isAgent(b.work.LatestExecutor)})
	if err != nil && state != intentAttempted && state != intentPending {
		return nil, err
	}
	out := map[string]any{"state": state}
	if issue.Number > 0 {
		out["state"], out["number"], out["url"] = intentPosted, issue.Number, issue.URL
	} else if src.Settings.Projection.DryRun {
		out["state"], out["note"] = "dry_run", "dry run: nothing was opened"
	} else {
		out["state"], out["note"] = "pending", pendingNote("issue", err)
	}
	if held {
		out["held"] = h.Waiting()
	}
	if in.Backlog {
		out["backlog"] = "it is on the backlog and isn't worked until it is taken off with " + OpIssueRelease
	}
	return out, nil
}

type issueReleaseInput struct {
	Number  int    `json:"number" doc:"the issue to take off the backlog"`
	Project string `json:"project,omitempty" doc:"another project (its ID or name) whose issue to release; this project must be allowed to file there"`
	Repo    string `json:"repo,omitempty" doc:"instead of project, the repository (owner/name) the issue is in, one github.context shows this run has access to"`
}

// issueRelease takes an issue off the backlog: it removes the project's
// backlog skip label (Labels.Backlog), the one github.issue.create's backlog
// adds, and nothing else. The issue's next observation then carries no such
// label, so the route claims it unless something else keeps it back (another
// skip label a person put there, a required label it lacks, Work it already
// has), which the result names. An issue not on the backlog is left as it is.
func (t *Tools) issueRelease(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in issueReleaseInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	if b.ack {
		return nil, refuse("acknowledgement", "this Work acknowledges issue #%d; it may read the issue and comment on it, and nothing more", b.number)
	}
	if in.Number <= 0 {
		return nil, refuse("number_required", "name the issue to take off the backlog with number")
	}
	at, err := t.issuesIn(ctx, b, in.Project, in.Repo, true)
	if err != nil {
		return nil, err
	}
	src, labels := at.Source, at.Settings.Labels
	if at.tracker.Client != nil {
		labels = at.tracker.Settings.Labels
	}
	backlog := labels.Backlog()
	if backlog == "" {
		return nil, refuse("backlog_unsupported", "this project keeps no backlog (no skip labels are configured), so no issue is on it")
	}
	repo := src.Settings.Repo
	i, err := src.Client.Issue(ctx, repo, in.Number)
	if err != nil {
		return nil, err
	}
	if i.PullRequest != nil {
		return nil, refuse("not_an_issue", "#%d is a PR, not an issue", in.Number)
	}
	if i.State != "open" {
		return nil, refuse("issue_closed", "issue #%d is closed", in.Number)
	}
	var on string
	var rest []string
	for _, l := range i.Labels {
		if on == "" && strings.EqualFold(l.Name, backlog) {
			on = l.Name
			continue
		}
		rest = append(rest, l.Name)
	}
	out := map[string]any{"number": in.Number, "url": i.HTMLURL, "state": "released"}
	if on == "" {
		out["state"] = "not_on_backlog"
	} else {
		if src.Settings.Projection.DryRun {
			return map[string]any{"number": in.Number, "url": i.HTMLURL, "state": "dry_run", "note": fmt.Sprintf("dry run: would remove %s from #%d", on, in.Number)}, nil
		}
		_, client, err := t.bindingClient(b, src)
		if err != nil {
			return nil, err
		}
		if err := client.EditLabels(ctx, repo, in.Number, nil, []string{on}); err != nil {
			return nil, forbidden(ctx, client, repo, OpIssueRelease, "edit issue labels", err)
		}
	}
	if reason := labels.refusal(IssuePayload{State: i.State, Labels: rest}); reason != "" {
		out["kept_back"] = reason
		out["note"] = "it isn't on the backlog, but isn't started: " + reason
	} else {
		out["note"] = "it is off the backlog, and is worked once Open Conduit next sees it if its routes admit it"
	}
	return out, nil
}

// closeReasons are the reasons GitHub records for a close; the first is the
// default.
var closeReasons = []string{"completed", "not_planned"}

type issueCloseInput struct {
	Reason string `json:"reason,omitempty" doc:"completed (the default), or not_planned when the issue is closed without being done"`
}

// issueClose closes the Work's own issue. The grant is the authority to: no
// toolset has it, so an operator names it for the bindings that may. The
// close comes back as the issue's news, as anyone's does. An issue that is
// closed already is left as it is, which is also what a retry finds after a
// lost response. One reopened since this Work claimed it is another Work's.
func (t *Tools) issueClose(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in issueCloseInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	if in.Reason == "" {
		in.Reason = closeReasons[0]
	}
	if !slices.Contains(closeReasons, in.Reason) {
		return nil, refuse("invalid_reason", "reason must be one of %s", strings.Join(closeReasons, ", "))
	}
	src := b.issue
	repo := src.Settings.Repo
	i, err := src.Client.Issue(ctx, repo, b.number)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"number": b.number, "url": i.HTMLURL, "state": "closed"}
	if i.State != "open" {
		out["state"] = "already_closed"
		return out, nil
	}
	n, err := t.normalizer(ctx, src, newMemo())
	if err != nil {
		return nil, err
	}
	gen, _, _, err := n.generation(ctx, repo, i, time.Time{})
	if err != nil {
		return nil, err
	}
	if IssueKey(b.number, gen) != b.key.ExternalID {
		return nil, refuse("issue_reopened", "issue #%d was closed and reopened since this Work took it on, so it is no longer this Work's to close", b.number)
	}
	if src.Settings.Projection.DryRun {
		out["state"], out["note"] = "dry_run", fmt.Sprintf("dry run: would close #%d as %s", b.number, in.Reason)
		return out, nil
	}
	_, client, err := t.bindingClient(b, src)
	if err != nil {
		return nil, err
	}
	if err := client.CloseIssue(ctx, repo, b.number, in.Reason); err != nil {
		return nil, forbidden(ctx, client, repo, OpIssueClose, "close issues", err)
	}
	return out, nil
}

// ---- pull requests -------------------------------------------------------------

// issuePulls are the PRs of the Work's issue, by number, and others those
// that name the issue but aren't its own (normalizer.joins), whose news the
// Work doesn't hear.
func (t *Tools) issuePulls(ctx context.Context, b *bound) (own, others []rawPull, err error) {
	found := map[int]rawPull{}
	if branch := b.branch(); branch != "" {
		pulls, err := b.code.Client.PullsForHead(ctx, b.code.Settings.Repo, branch)
		if err != nil {
			return nil, nil, err
		}
		for _, p := range pulls {
			found[p.Number] = p
		}
	}
	n, err := t.normalizer(ctx, b.code, newMemo())
	if err != nil {
		return nil, nil, err
	}
	open, err := all[rawPull](ctx, b.code.Client, b.code.Settings.Repo, repoPath(b.code.Settings.Repo, "/pulls?state=open"))
	if err != nil {
		return nil, nil, err
	}
	for _, p := range open {
		if v, ok := n.pullIssue(p); ok && v == b.number {
			found[p.Number] = p
		}
	}
	for _, p := range found {
		// A fork's author GitHub can't tell us about for now isn't admitted,
		// as in speakers. Nothing else about a PR is guessed.
		joins, err := n.joins(ctx, p, b.key)
		if err != nil && !b.code.Settings.forked(p) {
			return nil, nil, err
		}
		if joins {
			own = append(own, p)
		} else {
			others = append(others, p)
		}
	}
	byNumber := func(a, b rawPull) int { return cmp.Compare(a.Number, b.Number) }
	slices.SortFunc(own, byNumber)
	slices.SortFunc(others, byNumber)
	return own, others, nil
}

func pullState(p rawPull) string {
	switch {
	case p.MergedAt != nil:
		return "merged"
	case p.State == "closed":
		return "closed"
	}
	return "open"
}

type prListInput struct {
	Repo string `json:"repo,omitempty" doc:"only the PRs in this repository (owner/name); without open, defaults to every one this Work opened PRs in"`
	Open bool   `json:"open,omitempty" doc:"every open PR in the repository, whoever opened it, drafts included, instead of this Work's own"`
}

func (t *Tools) prList(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in prListInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	if in.Open {
		return t.openList(ctx, b, in.Repo)
	}
	if b.ack {
		return nil, refuse("acknowledgement", "this Work acknowledges issue #%d; it may read the issue and comment on it, and nothing more", b.number)
	}
	if b.pull > 0 && b.access == nil {
		return nil, refuse("pull_request_work", "this Work is PR #%d's own and has no PRs of its own; list every open PR with open", b.pull)
	}
	if b.number == 0 {
		return t.ownedList(ctx, b, in.Repo)
	}
	if other, err := b.elsewhere(in.Repo); err != nil {
		return nil, err
	} else if other {
		return t.ownedList(ctx, b, in.Repo)
	}
	pulls, others, err := t.issuePulls(ctx, b)
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	add := func(p rawPull) map[string]any {
		v := map[string]any{"number": p.Number, "state": pullState(p), "author": p.User.Login, "branch": p.Head.Ref, "title": p.Title,
			"created_at": stamp(p.CreatedAt), "updated_at": stamp(p.UpdatedAt), "url": p.HTMLURL}
		out = append(out, v)
		return v
	}
	for _, p := range pulls {
		add(p)
	}
	for _, p := range others {
		why := "another agent opened it for Work of its own"
		if b.code.Settings.forked(p) {
			why = "comes from a fork by someone who isn't admitted"
		}
		add(p)["someone_elses"] = "it names this issue, but " + why + ": it isn't this Work's PR, and its news doesn't reach you"
	}
	if strings.TrimSpace(in.Repo) == "" {
		elsewhere, err := t.ownedViews(ctx, b, "")
		if err != nil {
			return nil, err
		}
		out = append(out, elsewhere...)
	}
	return map[string]any{"prs": out}, nil
}

type prViewInput struct {
	Number int    `json:"number" doc:"the PR to read"`
	Repo   string `json:"repo,omitempty" doc:"the repository (owner/name) the PR is in; defaults to this Work's own, else this project's only one"`
	Next   string `json:"next,omitempty" doc:"the next value of the reply before, with the same number and repo, to read on in a thread too long for one reply"`
}

func (t *Tools) prView(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in prViewInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	if in.Number <= 0 {
		return nil, refuse("missing_field", "number (the PR) is required")
	}
	src, err := t.pullSource(b, in.Repo)
	if err != nil {
		return nil, err
	}
	repo, c, hint := src.Settings.Repo, src.Client, replyRepo(b, src)
	p, err := c.Pull(ctx, repo, in.Number)
	if err != nil {
		return nil, err
	}
	conv, err := c.IssueComments(ctx, repo, in.Number, time.Time{})
	if err != nil {
		return nil, err
	}
	inline, err := c.PullComments(ctx, repo, in.Number)
	if err != nil {
		return nil, err
	}
	reviews, err := c.Reviews(ctx, repo, in.Number)
	if err != nil {
		return nil, err
	}
	about := map[string]any{"repo": repo, "number": p.Number, "title": p.Title, "url": p.HTMLURL, "state": pullState(p), "branch": p.Head.Ref, "base": p.Base.Ref,
		"head": p.Head.SHA, "author": p.User.Login, "created_at": stamp(p.CreatedAt), "updated_at": stamp(p.UpdatedAt)}
	if in.Next == "" {
		if about["changes"], err = viewedFiles(ctx, c, repo, p, hint); err != nil {
			return nil, err
		}
		if p.State == "open" {
			if q := queueView(ctx, c, repo, p); q != nil {
				about["merge_queue"] = q
			}
		}
	}
	admits, err := t.speakers(ctx, b, src)
	if err != nil {
		return nil, err
	}
	views := []commentView{}
	for _, of := range []struct {
		kind     string
		comments []rawComment
	}{{KindPullRequest, conv}, {KindReviewComment, inline}, {KindReview, reviews}} {
		for _, x := range of.comments {
			if of.kind == KindReview && x.State == "PENDING" {
				continue
			}
			reply := fmt.Sprintf("call %s {%s\"number\": %d, \"body\": …}", OpPRComment, hint, in.Number)
			if of.kind == KindReviewComment {
				reply = fmt.Sprintf("call %s {%s\"number\": %d, \"comment_id\": %d, \"body\": …}", OpPRReply, hint, in.Number, x.ID)
			}
			views = append(views, view(of.kind, x, reply))
		}
	}
	return (&thread{op: OpPRView, repo: repo, number: p.Number, about: about, body: strings.TrimSpace(unsigned(p.Body)), comments: views, admits: admits}).reply(in.Next)
}

type prCreateInput struct {
	Title string `json:"title" doc:"the PR's title; must not be empty"`
	Body  string `json:"body" doc:"what the PR changes, in Markdown; must not be empty, and a link to this Work's issue, wherever that is tracked, is added when the body has none, except in another repository than the issue's"`
	Base  string `json:"base,omitempty" doc:"the branch to merge into; defaults to the repository's base branch"`
	Head  string `json:"head,omitempty" doc:"the branch to open the PR from; defaults to the issue's branch, and a PR from another branch isn't linked to the issue; required when this Work owns no GitHub issue, and in another repository"`
	Draft bool   `json:"draft,omitempty" doc:"open the PR as a draft"`
	// ClosesIssue false links the PR without closing the issue on
	// merge: every PR but the last of a multi-PR issue.
	ClosesIssue *bool  `json:"closes_issue,omitempty" doc:"whether merging the PR closes the issue (default true); false on every PR but the last of an issue that takes several; one in another repository never does"`
	Repo        string `json:"repo,omitempty" doc:"the repository (owner/name) to open the PR in, which for an issue's or a PR's Work is its own or one github.context shows it has access to; defaults to this Work's own, else this project's only one"`
}

func (t *Tools) prCreate(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in prCreateInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Title) == "" || strings.TrimSpace(in.Body) == "" {
		return nil, refuse("missing_field", "title and body are required")
	}
	if b.number == 0 {
		return t.ownedCreate(ctx, b, in)
	}
	if other, err := b.elsewhere(in.Repo); err != nil {
		return nil, err
	} else if other {
		return t.ownedCreate(ctx, b, in)
	}
	head, body := in.Head, in.Body
	own := b.branch()
	if head == "" {
		if head = own; head == "" {
			return nil, refuse("no_branch", "the issue has no branch under this repository's branch_pattern; pass head")
		}
	}
	if head == own {
		body = linkBody(b.code.Settings, b.number, body, in.ClosesIssue == nil || *in.ClosesIssue)
	}
	// The marker is how github.pr.edit knows the PR as this Work's own.
	body = withPullMarker(body, string(b.work.ID), b.code.Client.Signs(), isAgent(b.work.LatestExecutor))
	base := in.Base
	if base == "" {
		var err error
		if base, err = t.base(ctx, b); err != nil {
			return nil, err
		}
	}
	if b.code.Settings.Projection.DryRun {
		return map[string]any{"state": "dry_run", "note": fmt.Sprintf("dry run: would open %s → %s", head, base)}, nil
	}
	repo := b.code.Settings.Repo
	p, err := b.code.Client.CreatePull(ctx, repo, in.Title, body, head, base, in.Draft)
	if err != nil {
		// GitHub allows one open PR per head, so a retried (or lost) create
		// finds the PR the first attempt opened instead of opening another.
		pulls, e := b.code.Client.PullsForHead(ctx, repo, head)
		if e == nil {
			for _, x := range pulls {
				if x.State == "open" {
					if b.opened(x.Body) {
						t.openedPull(ctx, b, b.code, x)
					}
					return map[string]any{"state": "open", "number": x.Number, "url": x.HTMLURL, "note": "a PR from this branch is already open"}, nil
				}
			}
		}
		return nil, err
	}
	t.openedPull(ctx, b, b.code, p)
	return map[string]any{"state": "open", "number": p.Number, "url": p.HTMLURL}, nil
}

// prEdit changes the title, body or draft state of a PR this Work opened:
// one from the Work's branch in the repository itself (not a fork) whose
// body carries the marker github.pr.create put there; any other PR,
// and a closed or merged one, is refused. A new body gets the marker back,
// and keeps the link to the Work's issue, closing it on merge or not as
// before, unless closes_issue changes that. Only what differs
// from the PR is sent, so a retry changes nothing. Title and body go
// through REST, draft state through GraphQL (REST can't change it), both
// as the connection that opened the PR. The issue's Work never hears its
// own edit: its routes pass on no PR edits.
type prEditInput struct {
	Number int     `json:"number" doc:"the PR to edit: an open one this Work opened"`
	Title  *string `json:"title,omitempty" doc:"the new title; not empty"`
	Body   *string `json:"body,omitempty" doc:"the new description, in Markdown; not empty, and the link to this Work's issue, wherever that is tracked, is kept as the PR has it"`
	Draft  *bool   `json:"draft,omitempty" doc:"true to mark the PR as a draft, false to mark it ready for review"`
	// ClosesIssue left out keeps what the PR does now.
	ClosesIssue *bool  `json:"closes_issue,omitempty" doc:"whether merging the PR closes this Work's issue: false takes the closing line out and later edits keep it out, true puts it back; left out, the PR stays as it is"`
	Repo        string `json:"repo,omitempty" doc:"the repository (owner/name) the PR is in; defaults to this Work's own, else this project's only one"`
}

func (t *Tools) prEdit(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in prEditInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	if in.Number <= 0 {
		return nil, refuse("missing_field", "number (the PR) is required")
	}
	if in.Title == nil && in.Body == nil && in.Draft == nil && in.ClosesIssue == nil {
		return nil, refuse("missing_field", "give at least one of title, body, draft and closes_issue")
	}
	if in.Title != nil && strings.TrimSpace(*in.Title) == "" || in.Body != nil && strings.TrimSpace(*in.Body) == "" {
		return nil, refuse("missing_field", "title and body can't be empty")
	}
	src, err := t.pullSource(b, in.Repo)
	if err != nil {
		return nil, err
	}
	// fromIssue: the PR is one of the issue's, whose link its body keeps.
	fromIssue := b.ownRepo(src)
	if !fromIssue {
		if err := b.noIssueToClose(in.ClosesIssue); err != nil {
			return nil, err
		}
		if err := t.inherit(ctx, b); err != nil {
			return nil, err
		}
	}
	repo, c := src.Settings.Repo, src.Client
	p, err := c.Pull(ctx, repo, in.Number)
	if err != nil {
		return nil, err
	}
	// The marker says which Work opened the PR, but anyone who opens a PR
	// writes its body and can copy it, so the head has to be the Work's too.
	if !b.ownHead(src, p) || !b.opened(p.Body) {
		return nil, refuse("not_own_pull_request", "PR #%d wasn't opened by this Work, so it can't be edited from here; comment on it with %s instead", in.Number, OpPRComment)
	}
	if state := pullState(p); state != "open" {
		return nil, refuse("pull_request_closed", "PR #%d is %s, so it can't be edited", in.Number, state)
	}
	fields := map[string]string{}
	changed := []string{}
	if in.Title != nil && *in.Title != p.Title {
		fields["title"] = *in.Title
		changed = append(changed, "title")
	}
	if in.Body != nil || in.ClosesIssue != nil {
		body := p.Body
		if in.Body != nil {
			body = *in.Body
		}
		if fromIssue {
			body = editLink(src.Settings, b.number, p.Body, body, in.ClosesIssue)
		} else {
			body = b.keepIssueOpen(src, body)
			if ref, ok := itemRef(src.Settings, b.work); ok && ref.In(p.Body) {
				body = ref.AddTo(body)
			}
		}
		// A signature the PR lacks, or no longer should have, is no change of
		// its own: it comes with the next one.
		if body = withPullMarker(body, string(b.work.ID), c.Signs(), isAgent(b.work.LatestExecutor)); !sameBody(unsigned(body), unsigned(p.Body)) {
			fields["body"] = body
			changed = append(changed, "body")
		}
	}
	draft := in.Draft != nil && *in.Draft != p.Draft
	if draft {
		changed = append(changed, "draft")
	}
	out := map[string]any{"number": p.Number, "url": p.HTMLURL}
	if len(changed) == 0 {
		out["state"], out["note"] = "unchanged", "the PR already reads this way; nothing was changed"
		return out, nil
	}
	if src.Settings.Projection.DryRun {
		out["state"], out["note"] = "dry_run", fmt.Sprintf("dry run: would change the %s of PR #%d", strings.Join(changed, ", "), in.Number)
		return out, nil
	}
	if len(fields) > 0 {
		if _, err := c.EditPull(ctx, repo, in.Number, fields); err != nil {
			return nil, forbidden(ctx, c, repo, OpPREdit, "edit PRs", err)
		}
	}
	if draft {
		if err := c.SetPullDraft(ctx, repo, p.NodeID, *in.Draft); err != nil {
			return nil, forbidden(ctx, c, repo, OpPREdit, "edit PRs", err)
		}
	}
	out["state"], out["changed"] = "edited", changed
	return out, nil
}

// editLink gives a PR's edited body its link to the issue. closes is
// closes_issue as the agent gave it; left out, the PR stays as was, its
// body before the edit, has it: closing the issue on merge or not, whatever
// keyword the new body uses. The body is the only record of that choice, so
// a PR that doesn't close its issue says `Refs #N`, and one whose link a
// person took out isn't linked again unless closes_issue asks for it.
func editLink(s Settings, number int, was, body string, closes *bool) string {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	closing := closesIssue(s, number, was)
	linked := closing || slices.Contains(bodyRefs(s, was), number)
	if closes != nil {
		closing, linked = *closes, true
	}
	if closing {
		if closesIssue(s, number, body) {
			return body
		}
		return issueRef(s, "Closes", number) + "\n\n" + rewriteLinks(s, number, body, refsLine, "")
	}
	body = rewriteLinks(s, number, body, closingLine, "")
	body = rewriteLinks(s, number, body, closingPattern, issueRef(s, "Refs", number))
	if linked {
		body = linkBody(s, number, body, false)
	}
	return body
}

// sameBody reports whether two PR bodies read the same; GitHub may hand a
// body back with CRLF line ends or trimmed.
func sameBody(a, b string) bool {
	norm := func(s string) string { return strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n")) }
	return norm(a) == norm(b)
}

type prCommentInput struct {
	Number int    `json:"number" doc:"the PR to comment on"`
	Body   string `json:"body" doc:"the comment, in Markdown; must not be empty"`
	Repo   string `json:"repo,omitempty" doc:"the repository (owner/name) the PR is in; defaults to this Work's own, else this project's only one"`
}

func (t *Tools) prComment(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in prCommentInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	if in.Number <= 0 || strings.TrimSpace(in.Body) == "" {
		return nil, refuse("missing_field", "number (the PR) and body are required")
	}
	src, err := t.pullSource(b, in.Repo)
	if err != nil {
		return nil, err
	}
	return t.post(ctx, b, src, Intent{ID: intentID(ctx, b, OpPRComment, data), Work: b.work.ID, Number: in.Number, Body: in.Body, Durable: true})
}

type prReplyInput struct {
	Number    int             `json:"number" doc:"the PR the review thread is on"`
	CommentID json.RawMessage `json:"comment_id" doc:"the ID (a number, or a string of digits) of an inline review comment in the thread, as github.pr.view shows it"`
	Body      string          `json:"body" doc:"the reply, in Markdown; must not be empty"`
	Repo      string          `json:"repo,omitempty" doc:"the repository (owner/name) the PR is in; defaults to this Work's own, else this project's only one"`
}

func (t *Tools) prReply(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in prReplyInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	id, err := strconv.ParseInt(strings.Trim(string(in.CommentID), `"`), 10, 64)
	if in.Number <= 0 || err != nil || id <= 0 || strings.TrimSpace(in.Body) == "" {
		return nil, refuse("missing_field", "number (the PR), comment_id (the inline comment) and body are required")
	}
	src, err := t.pullSource(b, in.Repo)
	if err != nil {
		return nil, err
	}
	return t.post(ctx, b, src, Intent{ID: intentID(ctx, b, OpPRReply, data), Work: b.work.ID, Number: in.Number, ReplyTo: id, Body: in.Body, Durable: true})
}

// prResolve resolves the review thread an inline comment is in, once its
// point is addressed. The agent names the comment by the ID it sees in
// github.pr.view or a reply hint; the thread and GitHub's GraphQL are the
// extension's business. It is written as the binding's GitHub connection,
// like a reply, and resolving a resolved thread changes nothing, so a retry
// is safe. Any thread on a PR the Work can reach may be resolved. GitHub's
// rule is Pull requests write and Contents write (opPermissions); a refusal
// names what GitHub, or the App's installation, says is missing.
type prResolveInput struct {
	Number    int             `json:"number" doc:"the PR the review thread is on"`
	CommentID json.RawMessage `json:"comment_id" doc:"the ID (a number, or a string of digits) of an inline review comment in the thread to resolve, not a review's or a conversation comment's"`
	Repo      string          `json:"repo,omitempty" doc:"the repository (owner/name) the PR is in; defaults to this Work's own, else this project's only one"`
}

func (t *Tools) prResolve(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in prResolveInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	id, err := strconv.ParseInt(strings.Trim(string(in.CommentID), `"`), 10, 64)
	if in.Number <= 0 || err != nil || id <= 0 {
		return nil, refuse("missing_field", "number (the PR) and comment_id (an inline comment in the thread) are required")
	}
	src, err := t.pullSource(b, in.Repo)
	if err != nil {
		return nil, err
	}
	_, c, err := t.bindingClient(b, src)
	if err != nil {
		return nil, err
	}
	repo := src.Settings.Repo
	thread, ok, err := c.FindReviewThread(ctx, repo, in.Number, id)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, refuse("no_thread", "PR #%d has no review thread holding inline comment %d: comment_id must be an inline comment's id (kind review_comment in github.pr.view), not a review's or a conversation comment's", in.Number, id)
	}
	if thread.Resolved {
		return map[string]any{"state": "resolved", "note": "the thread was already resolved"}, nil
	}
	if src.Settings.Projection.DryRun {
		return map[string]any{"state": "dry_run", "note": fmt.Sprintf("dry run: would resolve the thread holding comment %d on PR #%d", id, in.Number)}, nil
	}
	if err := c.ResolveReviewThread(ctx, repo, thread.ID); err != nil {
		return nil, forbidden(ctx, c, repo, OpPRResolve, "resolve review threads", err)
	}
	return map[string]any{"state": "resolved"}, nil
}

// reviewEvents maps the operation's review events onto GitHub's.
var reviewEvents = map[string]string{"approve": "APPROVE", "request_changes": "REQUEST_CHANGES", "comment": "COMMENT"}

// prReview submits one review: an approval, a change request or a comment,
// with any inline comments. It is a marked durable intent like a comment, so
// a retry or a lost response never submits a second review. GitHub posts it
// as the connection's writer (the bot App, or the token's account), never as
// the person who asked for it.
type prReviewInput struct {
	Number   int                    `json:"number" doc:"the PR to review"`
	Event    string                 `json:"event" doc:"the verdict: approve, request_changes or comment"`
	Body     string                 `json:"body,omitempty" doc:"the review's summary, in Markdown; required unless event is approve"`
	Repo     string                 `json:"repo,omitempty" doc:"the repository (owner/name) the PR is in; defaults to this Work's own, else this project's only one"`
	Comments []prReviewCommentInput `json:"comments,omitempty" doc:"inline comments on lines of the PR's diff, submitted with the review"`
}

type prReviewCommentInput struct {
	Path string `json:"path" doc:"the file's path in the repository"`
	Line int    `json:"line" doc:"the line the comment is on, which must be a line of the PR's diff"`
	Side string `json:"side,omitempty" doc:"RIGHT for the new file (the default) or LEFT for the old"`
	Body string `json:"body" doc:"the comment, in Markdown; must not be empty"`
}

func (t *Tools) prReview(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in prReviewInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	event, ok := reviewEvents[strings.ToLower(strings.TrimSpace(in.Event))]
	if in.Number <= 0 || !ok {
		return nil, refuse("missing_field", "number (the PR) and event (approve, request_changes or comment) are required")
	}
	if event != "APPROVE" && strings.TrimSpace(in.Body) == "" {
		return nil, refuse("missing_field", "body is required to request changes or comment")
	}
	review := &Review{Event: event}
	for i, c := range in.Comments {
		side := strings.ToUpper(strings.TrimSpace(c.Side))
		if strings.TrimSpace(c.Path) == "" || c.Line <= 0 || strings.TrimSpace(c.Body) == "" || (side != "" && side != "LEFT" && side != "RIGHT") {
			return nil, refuse("invalid_comment", "comments[%d] needs path, line (a line of the diff) and body; side is LEFT (the old file) or RIGHT (the new, the default)", i)
		}
		review.Comments = append(review.Comments, ReviewInline{Path: c.Path, Line: c.Line, Side: side, Body: c.Body})
	}
	src, err := t.pullSource(b, in.Repo)
	if err != nil {
		return nil, err
	}
	out, err := t.post(ctx, b, src, Intent{ID: intentID(ctx, b, OpPRReview, data), Work: b.work.ID, Number: in.Number, Body: in.Body, Review: review, Durable: true})
	var status *StatusError
	switch {
	case err == nil:
	case errors.As(err, &status) && status.Status == http.StatusUnprocessableEntity && strings.Contains(strings.ToLower(status.Message), "own pull request"):
		return nil, refuse("own_pull_request", "GitHub doesn't let the account that opened PR #%d approve it or request changes on it, and this binding writes as that account; submit a comment review instead, or ask a person to review it", in.Number)
	case IsStatus(err, http.StatusUnprocessableEntity):
		return nil, refuse("github_unprocessable", "GitHub rejected the review: each inline comment must be on a line of the PR's diff (side RIGHT for the new file, LEFT for the old), and the PR must be open; nothing was posted%s", reason(err))
	case IsStatus(err, http.StatusForbidden):
		_, c, cerr := t.bindingClient(b, src)
		if cerr != nil {
			c = nil
		}
		return nil, forbidden(ctx, c, src.Settings.Repo, OpPRReview, "submit reviews", err)
	default:
		return nil, err
	}
	if m, ok := out.(map[string]any); ok {
		if id, ok := m["comment_id"]; ok {
			delete(m, "comment_id")
			m["review_id"] = id
		}
	}
	return out, nil
}

type checksInput struct {
	Number int    `json:"number,omitempty" doc:"the PR whose checks to read; defaults to the open PR of this Work's issue, and is required for any other"`
	Repo   string `json:"repo,omitempty" doc:"the repository (owner/name) the PR is in; defaults to this Work's own, else this project's only one"`
}

// checkResult is a check as github.checks shows it: how it counts (State), and
// for a finished check run what GitHub concluded, which tells a cancelled check
// from a failed one and a skipped one from one that passed. The conclusion is
// not in CheckRun because an observation's identity covers its payload: adding
// it there would deliver every open PR's checks again.
type checkResult struct {
	CheckRun
	Conclusion string `json:"conclusion,omitempty"`
}

func (t *Tools) checks(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in checksInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	src, err := t.pullSource(b, in.Repo)
	if err != nil {
		return nil, err
	}
	p, err := t.checksPull(ctx, b, src, in.Number, "")
	if err != nil {
		return nil, err
	}
	repo, c := src.Settings.Repo, src.Client
	runs, statuses, from, err := c.CheckState(ctx, repo, p.Head.SHA)
	if err != nil {
		return nil, err
	}
	n, err := t.normalizer(ctx, src, newMemo())
	if err != nil {
		return nil, err
	}
	n.remember(p)
	// The checks the base branch requires (08-01), read once here and
	// shared with the evaluation through the normalizer's memo.
	req, err := n.requiredChecks(ctx, p.Base.Ref)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"pr": p.Number, "sha": p.Head.SHA, "state": "no checks", "runs": []checkResult{}}
	if len(req.Names) > 0 || len(req.Refused) > 0 {
		out["required"] = map[string]any{"names": nonNil(req.Names), "from": nonNil(req.From), "refused": req.Refused}
	}
	var notes []string
	if from == RunsUnreadable {
		notes = append(notes, "this connection cannot read check runs or workflow runs (a fine-grained token has no Checks permission; grant Actions: read or use a GitHub App), so only commit statuses are shown")
		if len(statuses) == 0 {
			out["state"] = "unknown"
		}
	}
	if note := RequiredNote(req, from); note != "" {
		notes = append(notes, note)
	}
	if len(notes) > 0 {
		out["note"] = strings.Join(notes, "; ")
	}
	verify := from == RunsFromCheckRuns
	if len(runs)+len(statuses) == 0 && verify && len(req.Names) > 0 {
		// Nothing reported at all, though the base branch requires checks.
		out["state"], out["missing"] = "waiting on required checks", req.Names
		if _, due, _ := n.checksDue(ctx, p); due {
			out["state"] = "required checks missing"
		}
	}
	if o, ok, err := n.checksObservation(ctx, p, headChecks{runs: runs, statuses: statuses, from: from}); err != nil {
		return nil, err
	} else if ok {
		var cp ChecksPayload
		_ = json.Unmarshal(o.Event.Data.Data, &cp)
		switch {
		case o.Event.Type == TypeChecksPassed:
			out["state"] = "passed"
		case o.Event.Type == TypeChecksFailed:
			out["state"], out["failed"] = "failed", cp.Failed
		case o.Event.Type == TypeChecksMissing:
			out["state"] = "required checks missing"
		case cp.Complete && len(cp.Missing) > 0:
			out["state"] = "waiting on required checks"
		default:
			out["state"] = "pending"
		}
		if len(cp.Missing) > 0 {
			out["missing"] = cp.Missing
		}
		concluded := map[int64]string{}
		for _, r := range runs {
			concluded[r.ID] = r.Conclusion
		}
		results := make([]checkResult, len(cp.Runs))
		for i, r := range cp.Runs {
			results[i].CheckRun = r
			if r.Kind == "run" {
				results[i].Conclusion = concluded[r.ID]
			}
		}
		out["runs"] = results
		if cp.Preview != "" {
			out["preview"] = cp.Preview
		}
	}
	return out, nil
}

// checksPull is the PR a checks call reads: the one numbered, else the open
// PR of the Work's own issue. hint ends the refusal when there is neither,
// saying what else the operation takes.
func (t *Tools) checksPull(ctx context.Context, b *bound, src Source, number int, hint string) (rawPull, error) {
	if number > 0 {
		return src.Client.Pull(ctx, src.Settings.Repo, number)
	}
	if !b.ownRepo(src) {
		// Only the Work's own issue has PRs to default to.
		return rawPull{}, refuse("missing_field", "number (the PR) is required outside this Work's own issue%s", hint)
	}
	pulls, _, err := t.issuePulls(ctx, b)
	if err != nil {
		return rawPull{}, err
	}
	var p rawPull
	for _, x := range pulls {
		if x.State == "open" {
			p = x
		}
	}
	if p.Number == 0 {
		return rawPull{}, refuse("no_open_pr", "the issue has no open PR%s", hint)
	}
	return p, nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// ---- attachments ---------------------------------------------------------------

type uploadInput struct {
	Name          string          `json:"name,omitempty" doc:"the file's name, shown in the link; file_path's base name when the os client sends it"`
	File          *extension.File `json:"file,omitempty" doc:"the file, up to 100 MiB, as the host holds it; pass file_path instead and the os client sends the file and fills this in"`
	ContentBase64 string          `json:"content_base64,omitempty" doc:"the file's content, base64, up to 10 MiB, instead of file"`
}

func (t *Tools) upload(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in uploadInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	content, err := t.inputFile(ctx, in.File, in.ContentBase64, MaxAttachment)
	if err != nil {
		return nil, err
	}
	name := SafeName(in.Name)
	if b.issue.Settings.Projection.DryRun {
		return map[string]any{"state": "dry_run", "note": "dry run: would upload " + name}, nil
	}
	// The path is deterministic for the request, so a retry keeps one file.
	file := strconv.Itoa(b.number) + "/" + digest(intentID(ctx, b, OpUpload, data))[:12] + "-" + name
	link, err := b.issue.Client.Attach(ctx, b.issue.Settings.Repo, file, fmt.Sprintf("Attach %s for #%d", name, b.number), content)
	if err != nil {
		return nil, err
	}
	md := "[" + name + "](" + link + ")"
	if strings.HasPrefix(http.DetectContentType(content), "image/") {
		md = "![" + name + "](" + link + ")"
	}
	return map[string]any{"url": link, "markdown": md}, nil
}

// fetchSource is the registered source github.attachment.get signs a link
// under repo in with: the Work's own tracker or code repository, another
// repository its project registers, or one registered by a project it may
// read (authorization.read_scopes or file_scopes). Anything else is
// refused, so a link can't reach a repository the connection's token
// happens to see but the project was never granted.
func (t *Tools) fetchSource(b *bound, host, repo string) (Source, error) {
	if b.access != nil {
		src, err := t.accessPull(b, repo)
		if err == nil && src.Client.Host() != host {
			err = refuse("not_allowed", "%s on %s isn't a repository this run may use", repo, host)
		}
		return src, err
	}
	for _, s := range []Source{b.issue, b.code} {
		if s.Client != nil && s.Client.Host() == host && strings.EqualFold(s.Settings.Repo, repo) {
			return s, nil
		}
	}
	if g, ok := t.granted(b.work.ScopeID, b.a); ok && g.Client.Host() == host && strings.EqualFold(g.Settings.Repo, repo) {
		return g, nil
	}
	for _, s := range t.o.Sources() {
		if s.Client == nil || s.Client.Host() != host || !strings.EqualFold(s.Settings.Repo, repo) {
			continue
		}
		scope := domain.ID(s.Settings.Scope)
		if scope == b.work.ScopeID || t.o.MayRead != nil && t.o.MayRead(b.work.ScopeID, scope) == nil || t.o.MayFile != nil && t.o.MayFile(b.work.ScopeID, scope) == nil {
			return s, nil
		}
	}
	return Source{}, refuse("not_allowed", "%s isn't a repository project %s may read: only this Work's repositories and those of projects in its authorization.read_scopes can be fetched from", repo, b.work.ScopeID)
}

type fetchInput struct {
	URL     string `json:"url" doc:"the link to download: a comment attachment, or a file in a repository this project may read"`
	SaveTo  string `json:"save_to,omitempty" doc:"the path the os client saves the file to; without it the file isn't saved"`
	Project string `json:"project,omitempty" doc:"the project (its ID or name) whose issue or PR the attachment was posted on, when it isn't this Work's"`
}

func (t *Tools) fetch(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in fetchInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	// A comment attachment's link doesn't say which repository it was
	// posted in: the Work's own, or with project another project's it may
	// read (its tracker and code repository either way).
	issue, code := b.issue, b.code
	if strings.TrimSpace(in.Project) != "" {
		src, other, err := t.issueProject(ctx, b, in.Project, false)
		if err != nil {
			return nil, err
		}
		if other {
			issue, code, _ = t.trackerIn(domain.ID(src.Settings.Scope))
		}
	}
	// The link is read on that host (the tracker's, then the code
	// repository's), else on the host of another registered repository;
	// fetchSource then checks the Work may read it.
	var src Source
	var link FetchLink
	err := ErrForeignLink
	sources := append([]Source{issue, code}, t.o.Sources()...)
	if g, ok := t.granted(b.work.ScopeID, b.a); ok {
		sources = append(sources, g)
	}
	own := code
	if b.access != nil {
		if len(b.allowed(issue)) == 0 {
			issue = Source{}
		}
		if len(b.allowed(code)) == 0 {
			code = Source{}
		}
	}
	for _, s := range sources {
		if s.Client == nil {
			continue
		}
		if link, err = s.Client.ParseFetchLink(in.URL); !errors.Is(err, ErrForeignLink) {
			src = s
			break
		}
	}
	switch {
	case errors.Is(err, ErrForeignLink):
		return nil, refuse("foreign_link", "%s isn't a link to this GitHub host: fetch it with curl", in.URL)
	case errors.Is(err, ErrPlainLink):
		return nil, refuse("not_https", "%s is an http link, and files are fetched from this GitHub only over https", in.URL)
	case errors.Is(err, ErrNoRepoLink):
		return nil, refuse("not_allowed", "%s isn't under a repository: only links to this Work's repositories, ones its project may read, and comment attachments can be fetched", in.URL)
	case err != nil:
		return nil, err
	}
	var repos []string
	if link.Repo != "" {
		if src, err = t.fetchSource(b, src.Client.Host(), link.Repo); err != nil {
			return nil, err
		}
		repos = []string{src.Settings.Repo}
	} else {
		// A comment attachment, signed in for the tracker and, on the same
		// connection and owner, the code repository: it may sit on either.
		switch host := src.Client.Host(); {
		case issue.Client != nil && issue.Client.Host() == host:
			src = issue
		case code.Client != nil && code.Client.Host() == host:
			src = code
		case own.Client != nil && b.allow(own) != nil:
			return nil, b.allow(own)
		default:
			return nil, refuse("not_allowed", "%s is an attachment on another GitHub host: pass the project whose issue or PR it was posted on as project", in.URL)
		}
		repos = []string{src.Settings.Repo}
		trackerOwner, _, _ := strings.Cut(issue.Settings.Repo, "/")
		codeOwner, _, _ := strings.Cut(code.Settings.Repo, "/")
		if src.Client == issue.Client && code.Client == issue.Client && !strings.EqualFold(code.Settings.Repo, issue.Settings.Repo) && strings.EqualFold(trackerOwner, codeOwner) {
			repos = []string{issue.Settings.Repo, code.Settings.Repo}
		}
	}
	content, ctype, err := src.Client.Fetch(ctx, repos, link)
	if IsStatus(err, http.StatusNotFound) && link.Repo == "" && in.Project == "" {
		return nil, refuse("not_found", "%s wasn't found in this Work's repositories: if it was posted on another project's issue or PR, pass that project as project", in.URL)
	}
	if err != nil {
		return nil, err
	}
	name := SafeName(in.URL[strings.LastIndex(in.URL, "/")+1:])
	if i := strings.IndexAny(name, "?#"); i > 0 {
		name = name[:i]
	}
	return t.fileResult(ctx, name, ctype, content, in.SaveTo)
}

// inputFile is the content of the file a call names (file, read from the
// host while the call is served) or carries inline (content_base64), at
// most limit bytes.
func (t *Tools) inputFile(ctx context.Context, file *extension.File, inline string, limit int64) ([]byte, error) {
	if file != nil && inline != "" {
		return nil, refuse("invalid_input", "give file or content_base64, not both")
	}
	if file == nil {
		content, err := base64.StdEncoding.DecodeString(inline)
		if err != nil || len(content) == 0 {
			return nil, refuse("missing_field", "the file is required: pass file_path to the os client, which sends it")
		}
		if int64(len(content)) > limit {
			return nil, refuse("too_large", "the file goes up to %d MiB", limit>>20)
		}
		return content, nil
	}
	if file.Size > limit {
		return nil, refuse("too_large", "the file is %.1f MiB, and goes up to %d MiB", float64(file.Size)/(1<<20), limit>>20)
	}
	if file.Size == 0 {
		return nil, refuse("missing_field", "the file is empty")
	}
	if t.o.Artifacts == nil {
		return nil, refuse("unsupported", "this host doesn't move files by reference: pass content_base64")
	}
	r, err := t.o.Artifacts.Open(ctx, file.Ref())
	if err != nil {
		return nil, err
	}
	content, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err = errors.Join(err, r.Close()); err != nil {
		return nil, err
	}
	return content, nil
}

// fileResult hands content back to the caller as a file (FileSchema),
// which the os client saves to saveTo: held by the host as an artifact, or
// without one inline, up to protocol.MaxOperationFileBytes.
func (t *Tools) fileResult(ctx context.Context, name, ctype string, content []byte, saveTo string) (domain.Payload, error) {
	out := map[string]any{"name": name, "content_type": ctype, "size": len(content), "save_to": saveTo}
	if t.o.Artifacts == nil {
		if len(content) > protocol.MaxOperationFileBytes {
			return domain.Payload{}, refuse("too_large", "the file is %.1f MiB; this host hands back a file of up to %d MiB", float64(len(content))/(1<<20), protocol.MaxOperationFileBytes>>20)
		}
		out["base64"] = base64.StdEncoding.EncodeToString(content)
	} else {
		w, err := t.o.Artifacts.Create(ctx, mediaTypeOf(ctype))
		if err != nil {
			return domain.Payload{}, err
		}
		if _, err = w.Write(content); err != nil {
			_ = w.Close()
			return domain.Payload{}, err
		}
		ref, err := w.Commit(ctx)
		if err != nil {
			return domain.Payload{}, err
		}
		out[extension.FileField] = extension.FileOf(ref, name)
	}
	file, _ := json.Marshal(out)
	return domain.Payload{Schema: FileSchema, Data: file}, nil
}

// mediaTypeOf is a Content-Type's media type, without its parameters.
func mediaTypeOf(ctype string) string {
	if mt, _, err := mime.ParseMediaType(ctype); err == nil {
		return mt
	}
	return "application/octet-stream"
}
