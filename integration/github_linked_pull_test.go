package integration_test

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/storage"
)

// hook delivers a webhook, then routes what it brought.
func (e *toolsEnv) hook(event, id string, body []byte) {
	e.t.Helper()
	if code := e.deliver(event, id, body); code != 202 {
		e.t.Fatalf("%s delivery: %d", event, code)
	}
	e.route()
	if err := e.scheduler.ReconcileSubscriptions(context.Background(), 50); err != nil {
		e.t.Fatal(err)
	}
	e.route()
}

// opensPull has Work without an issue open a PR from head and end its turn
// waiting for conds, each of which may name the PR as %d.
func (e *toolsEnv) opensPull(thread, head string, conds ...string) (domain.Work, int) {
	e.t.Helper()
	w := e.request(thread)
	a := e.start(w.ID)
	pr := int(e.must(a, gh.OpPRCreate, "", map[string]any{"title": "Fix the header", "body": "Centres the logo.", "head": head})["number"].(float64))
	e.route()
	for i := range conds {
		conds[i] = strings.ReplaceAll(conds[i], "%d", itoa(pr))
	}
	e.must(a, gh.OpWait, "", map[string]any{"conditions": conds, "reason": "Waiting on the PR."})
	e.finish(a, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Data: statusData("review")}})
	e.sync()
	if got := e.work(w.ID); got.State != domain.WorkWaiting {
		e.t.Fatalf("the opener isn't parked: %v", got.State)
	}
	return w, pr
}

// link is a person adding a line to a PR's description.
func (e *toolsEnv) link(pr int, line string) {
	e.fake.DescribePull(pr, e.fake.Issue(pr).Body+"\n\n"+line)
}

// pullKeys are the keys the accepted Events of a PR carry.
func (e *toolsEnv) pullKeys(pr int) (keys []string) {
	e.t.Helper()
	for _, a := range e.events() {
		var p struct {
			Number int    `json:"number"`
			Kind   string `json:"kind"`
		}
		switch a.Event.Data.Schema {
		case gh.SchemaPull, gh.SchemaChecks, gh.SchemaConflict, gh.SchemaComment:
		default:
			continue
		}
		if err := json.Unmarshal(a.Event.Data.Data, &p); err != nil {
			e.t.Fatal(err)
		}
		if p.Number == pr && p.Kind != gh.KindIssue && !slices.Contains(keys, a.Event.CorrelationKey.ExternalID) {
			keys = append(keys, a.Event.CorrelationKey.ExternalID)
		}
	}
	return keys
}

// A person who adds "Fixes #N" to the description of a PR that Work without an
// issue opened doesn't take its news away: the Work that opened it goes on
// hearing its checks, reviews, comments and merge, and a wait it made before
// the edit still ends. The issue's Work hears none of it (#1426).
func TestGitHubLinkAddedLaterLeavesAPRWithItsOpener(t *testing.T) {
	for _, keyword := range []string{"Fixes", "Refs"} {
		for _, news := range []string{"checks", "review"} {
			for _, by := range []string{"webhook", "scan"} {
				t.Run(keyword+"/"+news+"/"+by, func(t *testing.T) {
					e := newToolsEnv(t)
					n, issues := e.claim("Header wobbles", "It wobbles on scroll.", "bug")
					e.park(issues.ID)
					opener, pr := e.opensPull("thread-linked", "fix/header", "pr:%d:checks")

					e.link(pr, keyword+" #"+itoa(n))
					if by == "webhook" {
						e.hook("pull_request", "edited", e.fake.PullHook("edited", pr))
					} else {
						e.sync()
					}
					for _, w := range []domain.ID{opener.ID, issues.ID} {
						if got := e.work(w); got.State != domain.WorkWaiting {
							t.Fatalf("the edit woke %s: %v", w, e.queued(w))
						}
					}

					sha, want := e.fake.Pull(pr).HeadSHA, gh.TypeChecksFailed
					var event string
					var body []byte
					if news == "checks" {
						e.fake.SetCheck(sha, "ci", "completed", "failure")
						event, body = "check_run", e.fake.CheckRunHook(sha, pr)
					} else {
						want = gh.TypeCommentHuman
						event, body = "pull_request_review", e.fake.ReviewHook("submitted", pr, e.fake.AddReview(pr, ghAlice, "CHANGES_REQUESTED", "The logo is still off."))
					}
					if by == "webhook" {
						e.hook(event, "news", body)
					} else {
						e.sync()
					}
					if got := e.work(opener.ID); got.State != domain.WorkReady || !contains(e.queued(opener.ID), want) {
						t.Fatalf("the opener wasn't woken: %v %v", got.State, e.queued(opener.ID))
					}
					// The other way in finds nothing new, so both gave one key.
					before := len(e.events())
					if e.sync(); by == "webhook" && len(e.events()) != before {
						t.Fatalf("the scan accepted what the webhooks had brought: %+v", e.events()[before:])
					}

					e.fake.AddComment(pr, ghAlice, "Never mind, I see it.")
					e.fake.MergePull(pr)
					if keyword == "Fixes" {
						e.fake.CloseIssue(n, "completed") // as GitHub does
					}
					e.sync()
					if heard := contains(e.queued(issues.ID), gh.TypeIssueClosed); heard != (keyword == "Fixes") {
						t.Fatalf("the issue's Work heard: %v", e.queued(issues.ID))
					}
					for _, typ := range []string{gh.TypeCommentHuman, gh.TypePullMerged} {
						if !contains(e.queued(opener.ID), typ) {
							t.Fatalf("the opener didn't hear %s: %v", typ, e.queued(opener.ID))
						}
					}
					if keys := e.pullKeys(pr); !equal(keys, gh.PullKey(pr)) {
						t.Fatalf("the PR's news is keyed to %v", keys)
					}
					for _, typ := range e.queued(issues.ID) {
						if typ != gh.TypeIssueClosed {
							t.Fatalf("the issue's Work heard the PR's %s", typ)
						}
					}
				})
			}
		}
	}
}

// Only the Work that holds a PR's key keeps it from the issue it names. A PR
// nobody holds goes to the issue, whether it named it from the start or since,
// and so does one on the issue's own branch, whoever holds its key.
func TestGitHubLinkedPRNobodyOpenedGoesToTheIssue(t *testing.T) {
	for name, tc := range map[string]struct {
		body, branch, later string
		held                bool
	}{
		"opened with the link":     {body: "Fixes #%d", branch: "fix/header"},
		"linked later":             {body: "Centres the logo.", branch: "fix/header", later: "Fixes #%d"},
		"on the issue's branch":    {body: "Centres the logo.", branch: "agent/issue-%d"},
		"on its branch, yet held":  {body: "Centres the logo.", branch: "agent/issue-%d", held: true},
		"on its branch, and links": {body: "Fixes #%d", branch: "agent/issue-%d", held: true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newToolsEnv(t)
			n, issues := e.claim("Header wobbles", "It wobbles on scroll.", "bug")
			e.park(issues.ID)
			of := func(s string) string { return strings.ReplaceAll(s, "%d", itoa(n)) }
			if tc.held {
				// The number the next PR gets.
				key := domain.CorrelationKey{Source: e.settings.Namespace, ExternalID: gh.PullKey(n + 1)}
				e.read(func(tx storage.Tx) error {
					return tx.PutWork(domain.Work{ID: "work/holder", Kind: "fixture.request", ScopeID: ghScope, State: domain.WorkReady, CorrelationKeys: []domain.CorrelationKey{key}}, 0)
				})
			}
			pr := e.fake.OpenPull("Fix the header", of(tc.body), of(tc.branch), "h1", ghAlice)
			if pr != n+1 {
				t.Fatalf("PR %d after issue %d", pr, n)
			}
			e.sync()
			if tc.later != "" {
				if keys := e.pullKeys(pr); !equal(keys, gh.PullKey(pr)) {
					t.Fatalf("before the link: %v", keys)
				}
				e.link(pr, of(tc.later))
				e.hook("pull_request", "edited", e.fake.PullHook("edited", pr))
			}
			e.fake.SetCheck("h1", "ci", "completed", "failure")
			e.hook("check_run", "news", e.fake.CheckRunHook("h1", pr))
			if got := e.work(issues.ID); got.State != domain.WorkReady || !contains(e.queued(issues.ID), gh.TypeChecksFailed) {
				t.Fatalf("the issue's Work didn't hear its PR: %v %v", got.State, e.queued(issues.ID))
			}
		})
	}
}

// The agent that opened a PR can edit its description with the link a person
// gave it still there, or add one itself. The issue's agent sees the PR as
// another agent's, with no PR of its own to read the checks of.
func TestGitHubLinkedPRIsItsOpenersToEdit(t *testing.T) {
	e := newToolsEnv(t)
	n, issues := e.claim("Header wobbles", "It wobbles on scroll.", "bug")
	opener, pr := e.opensPull("thread-edit", "fix/header", "pr:%d:checks")
	link := "Fixes #" + itoa(n)
	e.link(pr, link)
	e.sync()

	b := e.start(issues.ID)
	list, _ := e.must(b, gh.OpPRList, "", map[string]any{})["prs"].([]any)
	if len(list) != 1 || !strings.Contains(string(mustJSON(list)), "another agent opened it") {
		t.Fatalf("the issue's PRs: %v", list)
	}
	_, err := e.call(b, gh.OpChecks, "", map[string]any{})
	refused(t, err, "no_open_pr")
	e.finish(b, nil)

	e.fake.AddComment(pr, ghAlice, "Say why in the description.")
	e.sync()
	a := e.start(opener.ID)
	for _, body := range []string{link + "\n\nCentres the logo, which wobbled.", "Centres the logo.", "Centres the logo.\n\n" + link} {
		if out := e.must(a, gh.OpPREdit, "", map[string]any{"number": pr, "body": body}); out["state"] != "edited" {
			t.Fatalf("edit: %v", out)
		}
		if got := e.fake.Issue(pr).Body; strings.Contains(body, link) != strings.Contains(got, link) {
			t.Fatalf("edited to %q, reads %q", body, got)
		}
	}
	e.finish(a, nil)
	e.sync()
	if keys := e.pullKeys(pr); !equal(keys, gh.PullKey(pr)) {
		t.Fatalf("the PR's news is keyed to %v", keys)
	}
}

// The Work that opened a PR hears that it conflicts with its base, whether the
// description names an issue or not, in an entry that tracks no PRs.
func TestGitHubOpenerHearsItsPRConflicts(t *testing.T) {
	for _, linked := range []bool{false, true} {
		for _, by := range []string{"webhook", "scan"} {
			t.Run(by+"/linked="+strconv.FormatBool(linked), func(t *testing.T) {
				e := newToolsEnv(t)
				n, issues := e.claim("Header wobbles", "It wobbles on scroll.", "bug")
				e.park(issues.ID)
				opener, pr := e.opensPull("thread-conflicts", "fix/header", "pr:%d:merged")
				if linked {
					e.link(pr, "Fixes #"+itoa(n))
				}
				no := false
				e.fake.SetMergeable(pr, &no)
				if by == "webhook" {
					e.hook("pull_request", "conflicts", e.fake.PullHook("edited", pr))
				} else {
					e.sync()
				}
				if got := e.work(opener.ID); got.State != domain.WorkReady || !contains(e.queued(opener.ID), gh.TypePullConflicts) {
					t.Fatalf("the opener wasn't told: %v %v", got.State, e.queued(opener.ID))
				}
				if got := e.work(issues.ID); got.State != domain.WorkWaiting {
					t.Fatalf("the issue's Work was woken: %v", e.queued(issues.ID))
				}
			})
		}
	}
}
