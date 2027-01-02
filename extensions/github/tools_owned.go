package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/storage"
)

// PRs that no issue's branch leads to. Work that owns no GitHub issue (a Slack
// thread, a job, a webhook delivery, an operator's Work or child Work) opens
// them in a repository its scope registers or its binding grants (granted.go).
// With access.github, an issue's Work opens them too, in a repository other
// than its issue's, and a PR's own Work in any, its own included. Such Work
// names the branch and the repository (the PR operations' repo rule), lists and
// edits the PRs it opened, and hears their news. A PR it opens becomes its
// own through TypePullOwned, which the tools accept for it once the PR is
// open and the `github` route turns into the PR's key (PullKey) on the
// Work: the key the PR's observations carry from then on, whatever issue its
// description names (normalizer.joins). A PR in a repository only the binding
// grants is opened but not owned: no entry brings its news. Nothing here reads
// the prompt to choose the repository or the owner: the scope's registrations
// and the Work's durable keys decide.

// PullOwned is the SchemaPullOwned payload: the entry (by namespace), its
// repository, and the PR a Work opened there.
type PullOwned struct {
	Namespace string `json:"namespace"`
	Repo      string `json:"repo"`
	Number    int    `json:"number"`
	URL       string `json:"url,omitempty"`
}

// PullOwnedLoss is the declared loss limitation of TypePullOwned.
const PullOwnedLoss = "accepted by the tools when Work opens a PR that isn't from its issue's branch; GitHub does not record which Work opened a PR, so nothing upstream re-derives it"

// maxBefore bounds the finished Work predecessorsInTx reads.
const maxBefore = 100

// inherit reads the finished Work that the calling Work succeeds
// (extension.RouteDecision.Successor): an issue claimed again, say.
// The host leads the news of the PRs that Work opened to this one, so they are
// this one's to list, edit and go on with. The host names each predecessor in
// the core.work.created Event it writes, which nothing else can.
func (t *Tools) inherit(ctx context.Context, b *bound) error {
	if b.before != nil {
		return nil
	}
	return storage.View(ctx, t.o.Store, t.o.Now(), func(tx storage.Tx) error {
		before, err := predecessorsInTx(tx, b.work)
		b.before = before
		return err
	})
}

// predecessorsInTx is the finished Work that w succeeds, latest first, and
// never nil without an error.
func predecessorsInTx(tx storage.Tx, w domain.Work) ([]domain.Work, error) {
	before := []domain.Work{}
	for len(before) < maxBefore {
		created, err := tx.QueryEvents(storage.EventQuery{WorkID: w.ID, Type: "core.work.created"})
		if err != nil {
			return nil, err
		}
		var from struct{ PredecessorID domain.ID }
		for _, a := range created {
			if a.Event.Source == domain.LineageSource && a.Event.WorkID == w.ID && json.Unmarshal(a.Event.Data.Data, &from) == nil && from.PredecessorID != "" {
				break
			}
		}
		if from.PredecessorID == "" {
			break
		}
		if w, err = tx.Work(from.PredecessorID); err != nil {
			return nil, err
		}
		before = append(before, w)
	}
	return before, nil
}

// heirsInTx is the live Work that goes on with the PR whose PullKey is pull,
// in place of the finished Work that opened it: inherit seen from the PR's
// side. The finished Work keeps the key, so nothing its successor owns names
// the PR. It is empty while the Work that opened the PR is alive.
func heirsInTx(tx storage.Tx, pull domain.CorrelationKey) ([]domain.Work, error) {
	opener, err := tx.WorkByCorrelation(pull)
	if errors.Is(err, storage.ErrNotFound) || err == nil && !opener.State.Terminal() {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	live, err := tx.LiveWorks()
	if err != nil {
		return nil, err
	}
	var heirs []domain.Work
	for _, w := range live {
		// A successor is in the scope of the Work it succeeds, and Work on an
		// issue or a PR of GitHub's succeeds only Work on the same one, whose
		// keys name it (claimKey).
		if w.State.Terminal() || w.ScopeID != opener.ScopeID || slices.ContainsFunc(w.CorrelationKeys, func(k domain.CorrelationKey) bool {
			item := newsKey(k)
			_, _, issue := ParseIssueKey(item.ExternalID)
			_, pr := ParsePullRequestKey(item.ExternalID)
			return k.Source == pull.Source && (issue || pr) && !sameItem(opener, item)
		}) {
			continue
		}
		before, err := predecessorsInTx(tx, w)
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(before, func(b domain.Work) bool { return b.ID == opener.ID }) {
			heirs = append(heirs, w)
		}
	}
	return heirs, nil
}

// pullKeys are the keys of the PRs the Work opened, or the finished Work it
// succeeds did (inherit), among its other keys.
func (b *bound) pullKeys() []domain.CorrelationKey {
	keys := slices.Clone(b.work.CorrelationKeys)
	for _, w := range b.before {
		keys = append(keys, w.CorrelationKeys...)
	}
	return keys
}

// owns reports whether the Work owns the PR number of src's repository: it
// opened it, and the route gave it the PR's key, or the finished Work it
// succeeds did.
func (b *bound) owns(src Source, number int) bool {
	return slices.Contains(b.pullKeys(), domain.CorrelationKey{Source: src.Settings.Namespace, ExternalID: PullKey(number)})
}

// ownHead reports whether PR p of src's repository is from a branch of the
// Work's own there, not a fork's. In its issue's repository an issue's Work
// proves it by the branch, which can't be forged: only someone who can push to
// the repository makes the Work's branch there. Anywhere else, and for any
// other Work, the PR's key proves it, which only the Work's own create gave it,
// or that of the finished Work it succeeds (inherit, which the caller has
// called).
func (b *bound) ownHead(src Source, p rawPull) bool {
	if p.Head.Repo == nil || !strings.EqualFold(p.Head.Repo.FullName, src.Settings.Repo) {
		return false
	}
	if b.ownRepo(src) {
		return p.Head.Ref != "" && p.Head.Ref == b.branch()
	}
	return b.owns(src, p.Number)
}

// opened reports whether a PR's body carries the marker of this Work or of the
// finished Work it succeeds.
func (b *bound) opened(body string) bool {
	a := ParseAgent(body)
	return a != nil && (a.Work == string(b.work.ID) || slices.ContainsFunc(b.before, func(w domain.Work) bool { return a.Work == string(w.ID) }))
}

// itemRef is how a PR refers to the item the Work is on in the service that
// tracks it (extension.RefOf), in that service's own words. One that would
// link an issue of the PR's own repository isn't about the Work's item.
func itemRef(s Settings, w domain.Work) (extension.ItemRef, bool) {
	ref, ok := extension.RefOf(w)
	return ref, ok && len(bodyRefs(s, ref.Text)) == 0
}

// ownedPull is a PR the Work opened, with the entry it is in.
type ownedPull struct {
	src    Source
	number int
}

func (o ownedPull) url() string {
	return o.src.Client.web + "/" + o.src.Settings.Repo + "/pull/" + strconv.Itoa(o.number)
}

// ownedPulls are the PRs the Work opened (heldPulls), those of repo alone when
// it is set, in the repositories its binding may use.
func (t *Tools) ownedPulls(b *bound, repo string) []ownedPull {
	return slices.DeleteFunc(t.heldPulls(b), func(p ownedPull) bool {
		return repo != "" && !strings.EqualFold(p.src.Settings.Repo, repo) || b.allow(p.src) != nil
	})
}

// heldPulls are the PRs the Work hears the news of as their opener: its PullKey
// keys in the namespaces of its scope's entries. The news reaches it whatever
// its binding may do in their repositories.
func (t *Tools) heldPulls(b *bound) []ownedPull {
	var out []ownedPull
	for _, s := range t.o.Sources() {
		if s.Settings.Scope != string(b.work.ScopeID) {
			continue
		}
		for _, k := range b.pullKeys() {
			if k.Source != s.Settings.Namespace || !strings.HasPrefix(k.ExternalID, "pr/") {
				continue
			}
			if n, err := strconv.Atoi(strings.TrimPrefix(k.ExternalID, "pr/")); err == nil && n > 0 && PullKey(n) == k.ExternalID {
				out = append(out, ownedPull{src: s, number: n})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].src.Settings.Repo != out[j].src.Settings.Repo {
			return out[i].src.Settings.Repo < out[j].src.Settings.Repo
		}
		return out[i].number < out[j].number
	})
	return out
}

// elsewhere reports whether repo, which an issue's Work names for its PRs, is
// another than the one its issue's branch is in, which only access.github
// allows. Its own must be in the binding's access too, when it has one.
func (b *bound) elsewhere(repo string) (bool, error) {
	if repo = strings.TrimSpace(repo); repo == "" || strings.EqualFold(repo, b.code.Settings.Repo) {
		return false, b.allow(b.code)
	}
	if b.access == nil {
		return false, refuse("other_repo", "this Work's PRs are in %s, the repository of its issue's branch. An operator can let it open PRs in others by listing them in its binding's access.github", b.code.Settings.Repo)
	}
	return true, b.allowIn(repo)
}

// noIssueLink refuses to open a PR whose body names a tracker issue with a
// closing or reference keyword: until the PR is this Work's own (own), it
// would be keyed to that issue and its news would go to the issue's Work.
func noIssueLink(src Source, body string) error {
	if refs := bodyRefs(src.Settings, body); len(refs) > 0 {
		return refuse("issue_link", "the body links issue #%d with a keyword (Closes, Fixes, Refs …), which would give the PR's first news to that issue's Work; open it without the keyword, and add the link with %s once the PR is open", refs[0], OpPREdit)
	}
	return nil
}

// noIssueToClose refuses closes for a PR that isn't from the branch of the
// Work's issue. An issue's Work may say that its PR elsewhere doesn't close the
// issue, which is so already.
func (b *bound) noIssueToClose(closes *bool) error {
	switch {
	case closes == nil || b.number > 0 && !*closes:
		return nil
	case b.number > 0:
		return refuse("no_issue", "only a PR in %s can close this Work's issue: leave closes_issue out of one in another repository", b.code.Settings.Repo)
	}
	return refuse("no_issue", "closes_issue applies only to Work that owns an issue; this Work's PR closes none")
}

// keepIssueOpen is the body of a PR of src's repository that isn't from the
// branch of the Work's issue, with any keyword that would have its merge close
// that issue made a plain reference: GitHub closes an issue from a PR in
// another repository too.
func (b *bound) keepIssueOpen(src Source, body string) string {
	if b.number == 0 {
		return body
	}
	tracker := b.issue.Settings.Repo
	at := Settings{Repo: src.Settings.Repo, TrackerRepo: tracker, SharedTracker: !strings.EqualFold(src.Settings.Repo, tracker)}
	return rewriteLinks(at, b.number, body, closingPattern, issueRef(at, "Refs", b.number))
}

// ownedList lists the PRs the Work opened, open or not.
func (t *Tools) ownedList(ctx context.Context, b *bound, repo string) (any, error) {
	if repo = strings.TrimSpace(repo); repo != "" {
		if _, err := t.pullSource(b, repo); err != nil {
			return nil, err
		}
	}
	out, err := t.ownedViews(ctx, b, repo)
	return map[string]any{"prs": out}, err
}

// ownedViews are ownedPulls as github.pr.list shows them. One in a repository
// the connection has lost (the App was taken off it) says so, rather than
// keep the others from being listed.
func (t *Tools) ownedViews(ctx context.Context, b *bound, repo string) ([]map[string]any, error) {
	if err := t.inherit(ctx, b); err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for _, o := range t.ownedPulls(b, repo) {
		p, err := o.src.Client.Pull(ctx, o.src.Settings.Repo, o.number)
		if noAccess(err) {
			out = append(out, map[string]any{"repo": o.src.Settings.Repo, "number": o.number, "url": o.url(),
				"unreadable": "GitHub doesn't let this connection read it now, so its state isn't known"})
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"repo": o.src.Settings.Repo, "number": p.Number, "state": pullState(p), "branch": p.Head.Ref, "title": p.Title,
			"created_at": stamp(p.CreatedAt), "updated_at": stamp(p.UpdatedAt), "url": p.HTMLURL})
	}
	return out, nil
}

// ownedContext is github.context for Work without an issue: its scope's
// repository (or the list to choose from), the base branch, and the PRs it
// opened.
func (t *Tools) ownedContext(ctx context.Context, b *bound) (map[string]any, error) {
	out := map[string]any{"work": string(b.work.ID), "scope": string(b.work.ScopeID),
		"rules": "the repository's CLAUDE.md or AGENTS.md (and any rule skills they list)"}
	src, err := t.pullSource(b, "")
	var op *extension.OperationError
	switch {
	case err == nil:
		base := src.Settings.BaseBranch
		if base == "" {
			if base, err = src.Client.DefaultBranch(ctx, src.Settings.Repo); err != nil {
				return nil, err
			}
		}
		out["repo"], out["base"] = src.Settings.Repo, base
	case errors.As(err, &op) && op.Code == "repo_required":
		var repos []string
		for _, s := range t.scopeSources(b) {
			if !slices.ContainsFunc(repos, func(r string) bool { return strings.EqualFold(r, s.Settings.Repo) }) {
				repos = append(repos, s.Settings.Repo)
			}
		}
		out["repos"], out["note"] = repos, "this project registers several repositories: name one with repo in each PR operation"
	default:
		return nil, err
	}
	if err := t.inherit(ctx, b); err != nil {
		return nil, err
	}
	pulls := []map[string]any{}
	for _, o := range t.ownedPulls(b, "") {
		pulls = append(pulls, map[string]any{"repo": o.src.Settings.Repo, "number": o.number,
			"url": o.url()})
	}
	out["prs"] = pulls
	return out, nil
}

// ownedCreate opens a PR that isn't from the branch of the Work's issue, from
// the branch the call names in the repository the repo rule picks, and gives
// the PR to the Work. It never closes that issue (keepIssueOpen). The
// branch must be the repository's own (not a fork's) and not an issue's
// branch, and the body must link no issue yet (noIssueLink). It gets the
// reference to the item the Work is on elsewhere when it doesn't name it
// (itemRef). A retried or lost create finds the open PR from the branch, and
// takes it only if it carries the marker of this Work or of the finished Work
// it succeeds.
func (t *Tools) ownedCreate(ctx context.Context, b *bound, in prCreateInput) (any, error) {
	if err := b.noIssueToClose(in.ClosesIssue); err != nil {
		return nil, err
	}
	src, err := t.pullSource(b, in.Repo)
	if err != nil {
		return nil, err
	}
	head := strings.TrimSpace(in.Head)
	switch {
	case head == "":
		return nil, refuse("head_required", "the branch this PR is from isn't known here, as an issue's own is: pass head, the branch you pushed to %s", src.Settings.Repo)
	case strings.Contains(head, ":"):
		return nil, refuse("invalid_head", "head is a branch of %s, not owner:branch", src.Settings.Repo)
	}
	if src.Settings.Branch != nil && src.Settings.Branch.MatchString(head) {
		return nil, refuse("issue_branch", "%s is an issue's branch, whose PRs belong to that issue's Work; push to a branch of your own", head)
	}
	body := b.keepIssueOpen(src, in.Body)
	if err := noIssueLink(src, body); err != nil {
		return nil, err
	}
	if err := t.inherit(ctx, b); err != nil {
		return nil, err
	}
	if ref, ok := itemRef(src.Settings, b.work); ok {
		body = ref.AddTo(body)
	}
	body = withPullMarker(body, string(b.work.ID), src.Client.Signs(), isAgent(b.work.LatestExecutor))
	base := in.Base
	if base == "" {
		if base = src.Settings.BaseBranch; base == "" {
			if base, err = src.Client.DefaultBranch(ctx, src.Settings.Repo); err != nil {
				return nil, err
			}
		}
	}
	if src.Settings.Projection.DryRun {
		return map[string]any{"state": "dry_run", "note": fmt.Sprintf("dry run: would open %s → %s in %s", head, base, src.Settings.Repo)}, nil
	}
	repo := src.Settings.Repo
	p, err := src.Client.CreatePull(ctx, repo, in.Title, body, head, base, in.Draft)

	note := ""
	if err != nil {
		// GitHub allows one open PR per head: a retried (or lost) create
		// finds the PR the first attempt opened, and Work that succeeds
		// another the one that Work did. Only one carrying their marker, from
		// the repository itself, is taken as its own.
		pulls, e := src.Client.PullsForHead(ctx, repo, head)
		if e != nil {
			return nil, err
		}
		i := slices.IndexFunc(pulls, func(x rawPull) bool { return x.State == "open" })
		if i < 0 {
			return nil, err
		}
		x := pulls[i]
		if !b.opened(x.Body) || x.Head.Repo == nil || !strings.EqualFold(x.Head.Repo.FullName, repo) {
			return nil, refuse("head_taken", "PR #%d is already open from %s, and this Work didn't open it; push to another branch", x.Number, head)
		}
		p, note = x, "a PR from this branch is already open"
	}
	t.openedPull(ctx, b, src, p)
	out := map[string]any{"state": "open", "number": p.Number, "url": p.HTMLURL, "repo": repo}
	if note != "" {
		out["note"] = note
	}
	if src.Settings.Namespace == "" {
		// Only the binding grants the repository: no entry brings its
		// events to the scope, so there is nothing to give the PR to.
		out["note"] = "the PR is open; no entry in this project takes " + repo + "'s events, so its checks and reviews won't reach you"
		return out, nil
	}
	if b.owns(src, p.Number) {
		return out, nil
	}
	if err := t.own(ctx, b, src, p); err != nil {
		if !errors.Is(err, inproc.ErrCausalLimit) && !errors.Is(err, errNoOwner) {
			return nil, err
		}
		out["note"] = "the PR is open, but Open Conduit couldn't give it to this Work, so its checks and reviews won't reach you; report it as a problem"
	}
	return out, nil
}

// errNoOwner: the host gave the tools no way to accept TypePullOwned.
var errNoOwner = errors.New("github: no TypePullOwned acceptor")

// own accepts TypePullOwned for the calling Work and PR p of src, derived
// from the calling attempt's trigger. Its delivery is the PR's, so a retry
// accepts it once, and a PR is given to one Work.
func (t *Tools) own(ctx context.Context, b *bound, src Source, p rawPull) error {
	if t.o.Own == nil {
		return errNoOwner
	}
	data, err := json.Marshal(PullOwned{Namespace: src.Settings.Namespace, Repo: src.Settings.Repo, Number: p.Number, URL: p.HTMLURL})
	if err != nil {
		return err
	}
	cause := b.a.TriggerID
	if cause == "" {
		if cause, err = t.trigger(ctx, b); err != nil {
			return err
		}
	}
	at := t.o.Now().UTC()
	e := domain.Event{Type: TypePullOwned, Source: src.Settings.Namespace, DeliveryID: "owned/" + digest(src.Settings.Namespace, PullKey(p.Number))[:32],
		WorkID: b.work.ID, OccurredAt: at, ReceivedAt: at, Data: domain.Payload{Schema: SchemaPullOwned, Data: data}}
	return t.o.Own(ctx, b.work.ScopeID, cause, e)
}

// trigger is the calling execution's trigger, read from durable state.
func (t *Tools) trigger(ctx context.Context, b *bound) (domain.ID, error) {
	var id domain.ID
	err := t.o.Store.Transact(ctx, storage.Guard{Now: t.o.Now()}, func(tx storage.Tx) error {
		id = ""
		x, err := tx.Execution(b.a.ExecutionID)
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		if err == nil && x.WorkID == b.work.ID {
			id = x.TriggerID
		}
		return err
	})
	return id, err
}
