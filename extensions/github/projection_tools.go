package github

import (
	"context"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// IssueIntent is one issue an agent opens (follow-up child work). Like a
// comment it is not re-derivable: it has a stable ID, a durable record and a
// discoverable marker in its body, so an ambiguous create is found again
// instead of opening a duplicate.
type IssueIntent struct {
	ID   string
	Work domain.ID
	// Execution is the attempt whose call opens it.
	Execution domain.ID
	Title     string
	Body      string
	Labels    []string
	// Agent is as Intent's.
	Agent bool
}

// PostedIssue identifies an issue CreateIssue opened.
type PostedIssue struct {
	Number int    `json:"number"`
	URL    string `json:"url"`
}

type issueRecord struct {
	ID          string    `json:"id"`
	Work        domain.ID `json:"work"`
	Execution   domain.ID `json:"execution,omitempty"`
	Repo        string    `json:"repo"`
	Title       string    `json:"title"`
	Body        string    `json:"body"`
	Labels      []string  `json:"labels,omitempty"`
	State       string    `json:"state"`
	Attempts    int       `json:"attempts"`
	CreatedAt   time.Time `json:"created_at"`
	AttemptedAt time.Time `json:"attempted_at,omitempty"`
	Number      int       `json:"number,omitempty"`
	URL         string    `json:"url,omitempty"`
	Agent       bool      `json:"agent,omitempty"`
	Erased      bool      `json:"erased,omitempty"` // as intentRecord's
}

// unfinished says whether a later pass has the issue still to open.
func (r issueRecord) unfinished() bool { return r.State != intentPosted && !r.Erased }

// CreateIssue opens an issue in the tracker repository at most once per
// intent, as observed through its marker. It returns the issue once opened,
// with the durable state ("posted", or "attempted"/"pending" while an
// ambiguous create waits for its marker search; Converge finishes it). An
// error with no state means GitHub turned the issue down: the intent is
// forgotten, so a corrected call can try again.
func (p *Projector) CreateIssue(ctx context.Context, in IssueIntent) (PostedIssue, string, error) {
	issue, state, err := p.createIssue(ctx, in)
	if (state == intentPending || state == intentAttempted) && p.o.Wake != nil {
		p.o.Wake() // left for a later pass, which may be asleep
	}
	return issue, state, err
}

func (p *Projector) createIssue(ctx context.Context, in IssueIntent) (PostedIssue, string, error) {
	if in.ID == "" || strings.TrimSpace(in.Title) == "" {
		return PostedIssue{}, "", storage.ErrInvalid
	}
	repo, key := p.o.Settings.TrackerRepo, "issue-intent/"+digest(in.ID)[:40]
	var rec issueRecord
	err := p.transact(ctx, func(tx storage.Tx) error {
		rec = issueRecord{}
		found, err := p.get(tx, key, &rec)
		if err != nil {
			return err
		}
		if !found {
			rec = issueRecord{ID: in.ID, Work: in.Work, Execution: in.Execution, Repo: repo, Title: in.Title, Body: in.Body, Labels: in.Labels, Agent: in.Agent, State: intentPending, CreatedAt: p.o.Now().UTC()}
			if p.o.Settings.Projection.DryRun {
				return nil // as in deliver
			}
			// Its number may be known only long after the call is over.
			if err := p.o.Opened.inTx(tx, p.issue(rec)); err != nil {
				return err
			}
			return p.record(tx, key, rec)
		}
		if rec.Erased {
			return nil
		}
		if rec.Title != in.Title || rec.Body != in.Body || rec.Repo != repo {
			return ErrIntentConflict
		}
		return nil
	})
	if err != nil || !rec.unfinished() {
		return PostedIssue{Number: rec.Number, URL: rec.URL}, rec.State, err
	}
	return p.openIssue(ctx, key, rec)
}

func (p *Projector) openIssue(ctx context.Context, key string, rec issueRecord) (PostedIssue, string, error) {
	marker := markerID(rec.ID)
	if rec.State == intentAttempted {
		if p.o.Now().Sub(rec.AttemptedAt) < p.o.SearchDelay {
			return PostedIssue{}, rec.State, nil
		}
		issues, err := p.o.Client.RecentIssues(ctx, rec.Repo, rec.CreatedAt.Add(-time.Minute))
		if err != nil {
			return PostedIssue{}, rec.State, err
		}
		for _, i := range issues {
			if i.PullRequest == nil && hasIntent(i.Body, marker) {
				return p.issueOpened(ctx, key, i.Number, i.HTMLURL)
			}
		}
	}
	if p.o.Settings.Projection.DryRun {
		return PostedIssue{}, rec.State, nil
	}
	var cur issueRecord
	claimed := false
	err := p.transact(ctx, func(tx storage.Tx) error {
		cur, claimed = issueRecord{}, false
		found, err := p.get(tx, key, &cur)
		if err != nil {
			return err
		}
		if !found {
			return storage.ErrConflict // refused by GitHub meanwhile, and forgotten
		}
		if cur.State != rec.State || cur.Attempts != rec.Attempts {
			return nil
		}
		claimed = true
		cur.State, cur.Attempts, cur.AttemptedAt = intentAttempted, cur.Attempts+1, p.o.Now().UTC()
		return p.put(tx, key, cur)
	})
	if err != nil {
		return PostedIssue{}, rec.State, err
	}
	if !claimed {
		// Another caller is opening this issue, or has: that is its state,
		// not a failure.
		return PostedIssue{Number: cur.Number, URL: cur.URL}, cur.State, nil
	}
	body := rec.Body
	if p.o.Client.Signs() {
		body = sign(body, rec.Agent)
	}
	i, err := p.o.Client.CreateIssue(ctx, rec.Repo, rec.Title, WithMarker(body, string(rec.Work), marker), rec.Labels)
	if err != nil {
		state, err := p.settle(ctx, key, false, err, func(tx storage.Tx, state string) error {
			var cur issueRecord
			if found, err := p.get(tx, key, &cur); err != nil || !found || cur.State != intentAttempted {
				return err // settled by another caller
			}
			cur.State = state
			return p.put(tx, key, cur)
		})
		return PostedIssue{}, state, err
	}
	return p.issueOpened(ctx, key, i.Number, i.HTMLURL)
}

func (p *Projector) issueOpened(ctx context.Context, key string, number int, url string) (PostedIssue, string, error) {
	err := p.transact(ctx, func(tx storage.Tx) error {
		var cur issueRecord
		if _, err := p.get(tx, key, &cur); err != nil {
			return err
		}
		cur.State, cur.Number, cur.URL = intentPosted, number, url
		if err := p.o.Opened.inTx(tx, p.issue(cur)); err != nil {
			return err
		}
		return p.put(tx, key, cur)
	})
	if err != nil {
		return PostedIssue{}, intentAttempted, err
	}
	return PostedIssue{Number: number, URL: url}, intentPosted, nil
}

// redriveIssues finishes issue creations whose caller is gone. One that fails
// is given to fail and the rest carry on, unless fail says to stop.
func (p *Projector) redriveIssues(ctx context.Context, limit int, fail func(error) error) error {
	var pending []storage.UnfinishedRecord[issueRecord]
	if err := p.transact(ctx, func(tx storage.Tx) (err error) {
		pending, err = p.issues().List(tx)
		return err
	}); err != nil {
		return err
	}
	for i, x := range pending {
		if i >= limit {
			return nil
		}
		if _, _, err := p.openIssue(ctx, x.Key, x.Record); err != nil {
			if stop := fail(err); stop != nil {
				return stop
			}
		}
	}
	return nil
}
