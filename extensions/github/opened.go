package github

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// What the operations open, declared to the host (extension.Opened) so that it
// can show that one Work led to another. An issue or a PR may start Work in
// any entry that reads its repository, whichever scope that is in, so each
// entry's key for it is declared.

// Opener declares what the operations open. Its zero value declares nothing.
type Opener struct {
	// Declare is the host's (inproc.Host.OpenedInTx).
	Declare func(storage.Tx, extension.Opened) error
	// Entries are the settings of every registered entry.
	Entries func() []Settings
}

// opening is an issue or a PR as it is declared.
type opening struct {
	id              string
	work, execution domain.ID
	scope           string
	// namespace is the entry it was opened through, "" for a repository that
	// only a binding grants.
	namespace, repo string
	pull            bool
	number          int // 0 while GitHub hasn't answered with it
	title, url      string
	at              time.Time
}

func (o opening) keys(entries []Settings) []domain.CorrelationKey {
	if o.number <= 0 {
		return nil
	}
	in := func(ns string) []domain.CorrelationKey {
		if o.pull {
			return []domain.CorrelationKey{{Source: ns, ExternalID: PullRequestKey(o.number)}, {Source: ns, ExternalID: PullKey(o.number)}}
		}
		return []domain.CorrelationKey{{Source: ns, ExternalID: IssueKey(o.number, "")}}
	}
	own := o.namespace
	if own == "" {
		// No entry brings its news, and it is still an item somebody opened.
		own = Type + "/repository/" + strings.ToLower(o.repo)
	}
	out := in(own)
	for _, s := range entries {
		if s.Namespace != own && strings.EqualFold(s.Repo, o.repo) && (o.pull || s.TrackIssues) && len(out)+2 <= extension.MaxOpenedKeys {
			out = append(out, in(s.Namespace)...)
		}
	}
	return out
}

func (o Opener) inTx(tx storage.Tx, x opening) error {
	if o.Declare == nil {
		return nil
	}
	var entries []Settings
	if o.Entries != nil {
		entries = o.Entries()
	}
	d := &domain.WorkDisplay{Title: extension.Clip(x.title, extension.MaxDisplayTitle)}
	what := "Issue"
	if x.pull {
		what = "PR"
	}
	if x.number > 0 {
		d.Ref = fmt.Sprintf("#%d", x.number)
		if x.pull {
			d.Ref = "PR " + d.Ref
		}
		d.Links = linkTo(fmt.Sprintf("%s #%d", what, x.number), x.url)
	}
	if d.Title == "" && d.Ref == "" {
		d = nil
	}
	return o.Declare(tx, extension.Opened{ID: x.id, WorkID: x.work, ExecutionID: x.execution, Keys: x.keys(entries), ScopeID: domain.ID(x.scope), Display: d, At: x.at})
}

// issue is rec as it is declared.
func (p *Projector) issue(rec issueRecord) opening {
	s := p.o.Settings
	if p.o.grant != nil {
		s.Scope = "" // it is no scope's, so whoever may read the Work may read it
	}
	return opening{id: "issue/" + rec.ID, work: rec.Work, execution: rec.Execution, scope: s.Scope, namespace: s.Namespace, repo: rec.Repo, number: rec.Number, title: rec.Title, url: rec.URL}
}

// openedPull declares a PR the calling Work opened. The PR is open whatever
// comes of this, so a failure is not the call's: only the line that would show
// it goes missing, and a call made again declares it.
func (t *Tools) openedPull(ctx context.Context, b *bound, src Source, p rawPull) {
	s := src.Settings
	x := opening{id: fmt.Sprintf("pull/%s/%d", strings.ToLower(s.Repo), p.Number), work: b.work.ID, execution: b.a.ExecutionID, scope: s.Scope, namespace: s.Namespace, repo: s.Repo, pull: true, number: p.Number, title: p.Title, url: p.HTMLURL}
	if s.Namespace == "" {
		x.scope = ""
	}
	_ = t.o.Store.Transact(context.WithoutCancel(ctx), storage.Guard{Now: t.o.Now()}, func(tx storage.Tx) error {
		return t.o.opened().inTx(tx, x)
	})
}

// opened is the Opener the tools declare with.
func (o ToolsOptions) opened() Opener {
	return Opener{Declare: o.Opened, Entries: func() []Settings {
		var out []Settings
		for _, s := range o.Sources() {
			out = append(out, s.Settings)
		}
		return out
	}}
}

// recalled is how far recall has read, in the entry's own records.
const recalledKey = "opened/recalled"

type recalled struct {
	Issues, Pulls uint64
	Done          bool
}

// recallPage is how many Events one step of recall reads.
const recallPage = 100

// recall declares, once, what this entry's Work opened before the operations
// declared it, a page of the log for each pass. An issue is taken for an
// agent's only when this connection wrote it itself: anyone may write the mark
// in an issue of their own. A PR is only when its branch proves it (openedBy).
// Whatever neither shows stays unsaid.
func (p *Projector) recall(ctx context.Context) error {
	if p.o.Opened.Declare == nil || p.o.grant != nil || p.o.Settings.Projection.DryRun {
		return nil
	}
	var done bool
	err := p.transact(ctx, func(tx storage.Tx) error {
		var at recalled
		if _, err := p.get(tx, recalledKey, &at); err != nil || at.Done {
			done = at.Done
			return err
		}
		scopes := []domain.ID{domain.ID(p.o.Settings.Scope)}
		issues, err := tx.TypeEvents(TypeIssueOpen, scopes, at.Issues, recallPage)
		if err != nil {
			return err
		}
		for _, a := range issues {
			at.Issues = a.Sequence
			if x, ok := p.recalledIssue(a.Event); ok {
				if err := p.o.Opened.inTx(tx, x); err != nil {
					return err
				}
			}
		}
		pulls, err := tx.TypeEvents(TypePullOpen, scopes, at.Pulls, recallPage)
		if err != nil {
			return err
		}
		for _, a := range pulls {
			at.Pulls = a.Sequence
			if x, ok := p.recalledPull(a); ok {
				if err := p.o.Opened.inTx(tx, x); err != nil {
					return err
				}
			}
		}
		at.Done = len(issues) < recallPage && len(pulls) < recallPage
		done = at.Done
		return p.put(tx, recalledKey, at)
	})
	if err == nil && !done && p.o.Wake != nil {
		p.o.Wake()
	}
	return err
}

func (p *Projector) recalledIssue(e domain.Event) (opening, bool) {
	s := p.o.Settings
	var i IssuePayload
	// A later version may have been edited by whoever may edit the issue.
	if e.Source != s.Namespace || e.Revises || e.Data.Schema != SchemaIssue || json.Unmarshal(e.Data.Data, &i) != nil || !i.ByConnection || i.Number <= 0 || i.Generation != "" {
		return opening{}, false
	}
	a := lastAgent(i.Body)
	if a == nil || a.Work == "" {
		return opening{}, false
	}
	return opening{id: fmt.Sprintf("recalled/%s/issue/%d", s.Namespace, i.Number), work: domain.ID(a.Work), scope: s.Scope, namespace: s.Namespace, repo: i.Repo, number: i.Number, title: i.Title, url: i.URL, at: i.CreatedAt}, true
}

func (p *Projector) recalledPull(a domain.AcceptedEvent) (opening, bool) {
	s := p.o.Settings
	var x PullPayload
	if a.Event.Source != s.Namespace || a.Event.Data.Schema != SchemaPull || json.Unmarshal(a.Event.Data.Data, &x) != nil || !openedBy(x, a.RoutedWorkID) {
		return opening{}, false
	}
	return opening{id: fmt.Sprintf("recalled/%s/pull/%d", s.Namespace, x.Number), work: a.RoutedWorkID, scope: s.Scope, namespace: s.Namespace, repo: x.Repo, pull: true, number: x.Number, title: x.Title, url: x.URL, at: x.CreatedAt}, true
}
