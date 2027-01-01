package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// GitHub's merge queue (#1614). A branch that has one takes changes only
// through it: a PR joins, GitHub checks it together with what is ahead of it,
// then merges it or takes it out. Only GraphQL tells of a queue. REST reports
// a PR on such a branch as clean, queued or not, and lists only the queues a
// ruleset asks for, not those of branch protection.

// mergeQueue is what GitHub says of a PR and its base branch's merge queue.
type mergeQueue struct {
	// Enabled says the base branch has a queue.
	Enabled bool
	// Entry is the PR's place in it, nil when it isn't queued.
	Entry *queueEntry
	// Left is when and why the open PR last left the queue without merging,
	// nil while it is queued and when it never has.
	Left *queueRemoval
}

type queueEntry struct {
	Position   int       `json:"position"`
	EnqueuedAt time.Time `json:"enqueuedAt"`
}

type queueRemoval struct {
	At time.Time `json:"createdAt"`
	// Reason is GitHub's word for why, free text in its schema: manual,
	// failed_checks, checks_timed_out and merge_conflict have been seen.
	Reason string `json:"reason"`
}

// queueLanded is the reason GitHub gives for a PR that left the queue
// because the queue merged it.
const queueLanded = "merged"

// why is the reason in words, "" when GitHub gave none.
func (r queueRemoval) why() string {
	return oneLine(strings.ReplaceAll(r.Reason, "_", " "))
}

const queuesQuery = `query($ids: [ID!]!) {
  nodes(ids: $ids) {
    ... on PullRequest {
      number state isMergeQueueEnabled
      mergeQueueEntry { position enqueuedAt }
      timelineItems(last: 1, itemTypes: [REMOVED_FROM_MERGE_QUEUE_EVENT]) {
        nodes { ... on RemovedFromMergeQueueEvent { createdAt reason } }
      }
    }
  }
}`

// MergeQueues reads where each of some PRs, 100 at most, stands with its base
// branch's merge queue, by number. A GitHub Enterprise Server from before
// merge queues knows none of the fields, and has no queue.
func (c *Client) MergeQueues(ctx context.Context, repo string, pulls ...rawPull) (map[int]mergeQueue, error) {
	ids := make([]string, len(pulls))
	for i, p := range pulls {
		ids[i] = p.NodeID
	}
	var data struct {
		Nodes []struct {
			Number  int         `json:"number"`
			State   string      `json:"state"`
			Enabled bool        `json:"isMergeQueueEnabled"`
			Entry   *queueEntry `json:"mergeQueueEntry"`
			Removed struct {
				Nodes []queueRemoval `json:"nodes"`
			} `json:"timelineItems"`
		} `json:"nodes"`
	}
	out := map[int]mergeQueue{}
	err := c.graphql(ctx, false, repo, queuesQuery, map[string]any{"ids": ids}, &data)
	if IsStatus(err, http.StatusUnprocessableEntity) && strings.Contains(statusMessage(err), "doesn't exist on type") {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	for _, x := range data.Nodes {
		q := mergeQueue{Enabled: x.Enabled, Entry: x.Entry}
		if last := x.Removed.Nodes; x.State == "OPEN" && x.Entry == nil && len(last) > 0 && !strings.EqualFold(last[len(last)-1].Reason, queueLanded) {
			q.Left = &last[len(last)-1]
		}
		out[x.Number] = q
	}
	for _, p := range pulls {
		if _, ok := out[p.Number]; !ok {
			return nil, fmt.Errorf("%w: no answer about PR %d's merge queue", errUnreadable, p.Number)
		}
	}
	return out, nil
}

// MergeQueue is MergeQueues for one PR.
func (c *Client) MergeQueue(ctx context.Context, repo string, p rawPull) (mergeQueue, error) {
	of, err := c.MergeQueues(ctx, repo, p)
	return of[p.Number], err
}

// EnqueuePull adds a PR to its base branch's merge queue as the writer, only
// while its head is still head.
func (c *Client) EnqueuePull(ctx context.Context, repo, nodeID, head string) (queueEntry, error) {
	var out struct {
		Enqueue struct {
			Entry queueEntry `json:"mergeQueueEntry"`
		} `json:"enqueuePullRequest"`
	}
	err := c.graphql(ctx, true, repo, `mutation($pr: ID!, $head: GitObjectID!) { enqueuePullRequest(input: {pullRequestId: $pr, expectedHeadOid: $head}) { mergeQueueEntry { position enqueuedAt } } }`,
		map[string]any{"pr": nodeID, "head": head}, &out)
	return out.Enqueue.Entry, err
}

// DequeuePull takes a PR out of its merge queue as the writer.
func (c *Client) DequeuePull(ctx context.Context, repo, nodeID string) error {
	return c.graphql(ctx, true, repo, `mutation($pr: ID!) { dequeuePullRequest(input: {id: $pr}) { mergeQueueEntry { position } } }`, map[string]any{"pr": nodeID}, nil)
}

// ---- observing -----------------------------------------------------------------

// DequeuedPayload is an open PR that left its merge queue without merging.
// The Event's time is when it left.
type DequeuedPayload struct {
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	// Reason is GitHub's word for why (queueRemoval), "" when it gave none.
	Reason string `json:"reason,omitempty"`
	URL    string `json:"url"`
}

// dequeuedObservation reports PR p having left the merge queue. A webhook and
// a scan both read the leaving from the PR's history, so they agree on it: a
// webhook's own reason is in words GitHub doesn't document. The PR's
// head isn't part of it, or each push after it would make it news again.
func (n *normalizer) dequeuedObservation(ctx context.Context, p rawPull, left queueRemoval) (extension.Observation, error) {
	key, _, err := n.pullKey(ctx, p)
	if err != nil {
		return extension.Observation{}, err
	}
	return n.observation("pr/"+strconv.Itoa(p.Number)+"/queue", TypePullDequeued, key, left.At, SchemaDequeued,
		DequeuedPayload{Repo: n.s.Repo, Number: p.Number, Reason: left.Reason, URL: p.HTMLURL})
}

// dequeued observes the leaving a webhook tells of. GitHub sends the same
// webhook when the queue merges the PR, which is no such leaving. One this
// connection may not read about is left out, as a scan leaves it.
func (n *normalizer) dequeued(ctx context.Context, p rawPull) (extension.Observation, bool, error) {
	if p.State != "open" {
		return extension.Observation{}, false, nil
	}
	q, err := n.c.MergeQueue(ctx, n.s.Repo, p)
	if IsStatus(err, http.StatusForbidden) {
		return extension.Observation{}, false, nil
	}
	if err != nil || q.Left == nil {
		return extension.Observation{}, false, err
	}
	o, err := n.dequeuedObservation(ctx, p, *q.Left)
	return o, err == nil, err
}

// queueReread is how long a scan goes by what it last read of the queue for a
// page of PRs none of which has changed. GraphQL never answers 304, so asking
// on every pass would spend the allowance of a repository where nothing
// happens (#1350).
const queueReread = 15 * time.Minute

// queueRead is what a scan read of the merge queue for a page of open PRs:
// those that had left it, as they were at version.
type queueRead struct {
	version string
	at      time.Time
	left    map[int]queueRemoval
}

// leftQueue is the open PRs on a page of the listing that have left the merge
// queue without merging.
func (g *Ingress) leftQueue(ctx context.Context, n *normalizer, page int, pulls []rawPull) (map[int]queueRemoval, error) {
	if len(pulls) == 0 {
		return nil, nil
	}
	parts := make([]string, len(pulls))
	for i, p := range pulls {
		parts[i] = strconv.Itoa(p.Number) + "@" + stamp(p.UpdatedAt)
	}
	version, now := digest(parts...), g.now()
	g.mu.Lock()
	last, ok := g.queues[page]
	g.mu.Unlock()
	if ok && last.version == version && now.Sub(last.at) < queueReread {
		return last.left, nil
	}
	left := map[int]queueRemoval{}
	err := n.refused.ask(g.s.get().Repo+" merge queue", func() error {
		of, err := g.c.MergeQueues(ctx, g.s.get().Repo, pulls...)
		for number, q := range of {
			if q.Left != nil {
				left[number] = *q.Left
			}
		}
		return err
	})
	if IsStatus(err, http.StatusForbidden) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	g.queues[page] = queueRead{version: version, at: now, left: left}
	g.mu.Unlock()
	return left, nil
}

// ---- the tools -----------------------------------------------------------------

// queueView is what github.pr.view says of an open PR and the merge queue, nil
// when there is nothing to say. What can't be read is said to be unknown: the
// rest of the PR still reads.
func queueView(ctx context.Context, c *Client, repo string, p rawPull) map[string]any {
	q, err := c.MergeQueue(ctx, repo, p)
	switch {
	case err != nil:
		return map[string]any{"state": "unknown", "note": "GitHub didn't say whether the PR is in a merge queue"}
	case q.Entry != nil:
		return map[string]any{"state": "queued", "position": q.Entry.Position, "queued_at": stamp(q.Entry.EnqueuedAt),
			"note": "GitHub merges it once its checks pass together with what is ahead of it"}
	case q.Left != nil:
		view := map[string]any{"state": "left", "left_at": stamp(q.Left.At), "note": "it left the merge queue without merging"}
		if why := q.Left.why(); why != "" {
			view["reason"] = why
		}
		return view
	}
	return nil
}

// enqueue is github.pr.merge on a branch with a merge queue, once every check
// it makes of the PR itself has passed.
func (t *Tools) enqueue(ctx context.Context, b *bound, src Source, p rawPull) (any, error) {
	repo, c := src.Settings.Repo, src.Client
	if src.Settings.Projection.DryRun {
		return map[string]any{"state": "dry_run", "number": p.Number, "url": p.HTMLURL, "note": fmt.Sprintf("dry run: would add PR #%d to %s's merge queue at %s", p.Number, p.Base.Ref, short(p.Head.SHA))}, nil
	}
	e, err := c.EnqueuePull(ctx, repo, p.NodeID, p.Head.SHA)
	switch {
	case IsStatus(err, http.StatusUnprocessableEntity):
		// A fresh read says why more surely than GitHub's words do, as for a
		// direct merge.
		now, rerr := c.Pull(ctx, repo, p.Number)
		if rerr != nil {
			return nil, mergeRefused(p, "", statusMessage(err))
		}
		if now.Head.SHA != p.Head.SHA {
			return nil, headMoved(now, p.Head.SHA)
		}
		if q, qerr := c.MergeQueue(ctx, repo, now); qerr == nil && q.Entry != nil {
			return t.queued(ctx, b, src, now, *q.Entry, "was already in")
		}
		return nil, mergeRefused(now, "", statusMessage(err))
	case err != nil:
		return nil, forbidden(ctx, c, repo, OpPRMerge, fmt.Sprintf("add PR #%d to %s's merge queue", p.Number, p.Base.Ref), err)
	}
	return t.queued(ctx, b, src, p, e, "joined")
}

// queued answers github.pr.merge for a PR in the merge queue, and has the
// caller's waits for its merge end if it leaves.
func (t *Tools) queued(ctx context.Context, b *bound, src Source, p rawPull, e queueEntry, how string) (any, error) {
	if err := t.recordQueued(ctx, b, src.Settings.Repo, p.Number, &e.EnqueuedAt); err != nil {
		return nil, err
	}
	return map[string]any{"state": "queued", "number": p.Number, "url": p.HTMLURL, "head": p.Head.SHA, "position": e.Position,
		"note": fmt.Sprintf("PR #%d %s %s's merge queue and hasn't merged yet: GitHub checks it with what is ahead of it, then merges it by the queue's own method, so method has no effect; waiting for pr:%d:merged ends when it merges, or leaves the queue without merging; %s takes it out",
			p.Number, how, p.Base.Ref, p.Number, OpPRDequeue)}, nil
}

type prDequeueInput struct {
	Number int    `json:"number" doc:"the PR to take out of the merge queue"`
	Repo   string `json:"repo,omitempty" doc:"the repository (owner/name) the PR is in; defaults to this Work's own, else this project's only one"`
}

// prDequeue stops a merge that hasn't happened yet. It asks for no head and
// doesn't mind who is working: a merge is stopped because something changed.
func (t *Tools) prDequeue(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in prDequeueInput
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
	repo, c := src.Settings.Repo, src.Client
	doing := fmt.Sprintf("take PR #%d out of the merge queue", in.Number)
	// read is the PR and whether it is queued, refused once it has ended.
	read := func() (rawPull, bool, error) {
		p, err := c.Pull(ctx, repo, in.Number)
		switch {
		case err != nil:
			return p, false, err
		case p.MergedAt != nil:
			return p, false, refuse("pull_request_closed", "PR #%d has already merged, so it is too late to take it out of the merge queue", p.Number)
		case p.State != "open":
			return p, false, refuse("pull_request_closed", "PR #%d is closed, so it isn't in a merge queue", p.Number)
		}
		q, err := c.MergeQueue(ctx, repo, p)
		if err != nil {
			return p, false, forbidden(ctx, c, repo, OpPRDequeue, doing, err)
		}
		return p, q.Entry != nil, nil
	}
	p, queued, err := read()
	if err != nil {
		return nil, err
	}
	out := func(state, note string) (any, error) {
		return map[string]any{"state": state, "number": p.Number, "url": p.HTMLURL, "note": note}, nil
	}
	absent := fmt.Sprintf("PR #%d isn't in a merge queue, so there was nothing to take it out of", p.Number)
	if !queued {
		return out("not_queued", absent)
	}
	if src.Settings.Projection.DryRun {
		return out("dry_run", "dry run: would "+doing)
	}
	switch err := c.DequeuePull(ctx, repo, p.NodeID); {
	case IsStatus(err, http.StatusUnprocessableEntity):
		// It may have merged, or left by itself, since it was read.
		_, still, rerr := read()
		if rerr != nil {
			return nil, rerr
		}
		if !still {
			return out("not_queued", absent)
		}
		return nil, refuse("dequeue_refused", "GitHub won't %s: %s", doing, statusMessage(err))
	case err != nil:
		return nil, forbidden(ctx, c, repo, OpPRDequeue, doing, err)
	}
	if err := t.recordQueued(ctx, b, repo, p.Number, nil); err != nil {
		return nil, err
	}
	return out("dequeued", fmt.Sprintf("PR #%d is out of the merge queue and stays open; %s would add it again", p.Number, OpPRMerge))
}

// ---- waiting on what was queued ------------------------------------------------

// queuedNamespace keeps, per Work, when each PR it asked github.pr.merge to
// land joined the merge queue. That Work's wait for the PR's merge also ends
// when the PR leaves the queue, or it would wait for a merge that isn't
// coming. Nobody else's does: another agent waiting for the PR, and an issue
// held for it, wait for the merge however many tries it takes.
const queuedNamespace = "github.tools.queued"

// queuedKept is how long such a record is of use: a queue decides in
// hours at most, and a Work that merges PRs for months keeps no more.
const queuedKept = 30 * 24 * time.Hour

func queuedItem(repo string, number int) string {
	return strings.ToLower(repo) + "#" + strconv.Itoa(number)
}

func queuedRecord(tx storage.Tx, work domain.ID) (map[string]time.Time, error) {
	rec := map[string]time.Time{}
	data, err := tx.Get(queuedNamespace, string(work))
	if errors.Is(err, storage.ErrNotFound) {
		return rec, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &rec)
	}
	return rec, err
}

// recordQueued records that a PR b's Work asked to land joined the queue at
// at, by GitHub's clock, or with nil that the Work needs no word of it.
func (t *Tools) recordQueued(ctx context.Context, b *bound, repo string, number int, at *time.Time) error {
	return t.o.Store.Transact(ctx, storage.Guard{Now: t.o.Now()}, func(tx storage.Tx) error {
		rec, err := queuedRecord(tx, b.work.ID)
		if err != nil {
			return err
		}
		item, had := queuedItem(repo, number), len(rec)
		if at == nil {
			delete(rec, item)
			if len(rec) == had {
				return nil
			}
		} else {
			old := at.Add(-queuedKept)
			maps.DeleteFunc(rec, func(_ string, queued time.Time) bool { return queued.Before(old) })
			rec[item] = *at
		}
		data, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		return tx.Put(queuedNamespace, string(b.work.ID), data)
	})
}

// waitFor is holdFor for a wait of b's own Work, which also ends when a PR the
// Work queued leaves the merge queue. One that has left already refuses the
// wait: that may come within seconds of joining, before the Work has got as
// far as waiting.
func (t *Tools) waitFor(ctx context.Context, b *bound, conds []string, until string) (Hold, []resolvedCond, error) {
	h, resolved, err := t.holdFor(ctx, b, conds, until)
	if err != nil {
		return h, nil, err
	}
	for i := range resolved {
		left, err := t.orLeavesQueue(ctx, b, &resolved[i])
		if err != nil {
			return h, nil, err
		}
		if left == nil {
			continue
		}
		// The refusal tells the Work, so nothing need tell it again.
		if err = t.recordQueued(ctx, b, left.Repo, left.Number, nil); err != nil {
			return h, nil, err
		}
		why := (queueRemoval{Reason: left.Reason}).why()
		if why != "" {
			why = " (" + why + ")"
		}
		return h, nil, refuse("already_met", "PR #%d has left the merge queue without merging%s: no need to wait, carry on now", left.Number, why)
	}
	return h, resolved, nil
}

// orLeavesQueue has r, when it waits for a PR to merge or close, end when the
// PR leaves the merge queue b's Work put it in. left is that it has already
// and the Work hasn't heard: r then ends as soon as it is registered. A Work
// that has heard and waits all the same waits for someone else to land the PR,
// as any other does.
func (t *Tools) orLeavesQueue(ctx context.Context, b *bound, r *resolvedCond) (left *DequeuedPayload, err error) {
	var f dependencyFilter
	if json.Unmarshal(r.dep.Filter.Data, &f) != nil || f.Kind != "pr" {
		return nil, nil
	}
	var since *time.Time
	told := false
	if err := t.o.Store.Transact(ctx, storage.Guard{Now: t.o.Now()}, func(tx storage.Tx) error {
		since, left, told = nil, nil, false
		rec, err := queuedRecord(tx, b.work.ID)
		if err != nil {
			return err
		}
		at, ok := rec[queuedItem(f.Repo, f.Number)]
		if !ok {
			return nil
		}
		since = &at
		events, err := tx.CorrelationEvents(r.dep.SourceKey, 0, 0)
		if err != nil {
			return err
		}
		q := dependencyFilter{Repo: f.Repo, Number: f.Number, Since: since}
		for _, a := range slices.Backward(events) {
			if p, ok := q.dequeued(a.Event); ok {
				left = &p
				told, err = toldLeft(tx, b.work.ID, q, a.Event)
				return err
			}
		}
		return nil
	}); err != nil || since == nil {
		return nil, err
	}
	if told {
		return nil, t.recordQueued(ctx, b, f.Repo, f.Number, nil)
	}
	d := r.dep
	d.ID, d.Types = d.ID+"/queue", []string{TypePullDequeued}
	d.Filter = filterPayload(dependencyFilter{Kind: "pr_queue", Repo: f.Repo, Number: f.Number, Since: since})
	r.more = append(r.more, d)
	return left, nil
}

// toldLeft reports whether work has been given the leaving e, of the PR f
// names: by a wait that it ended, or as news of a PR of its own, which may be
// a copy of e on another key.
func toldLeft(tx storage.Tx, work domain.ID, f dependencyFilter, e domain.Event) (bool, error) {
	events, err := tx.WorkEvents(work, 0, 0)
	if err != nil {
		return false, err
	}
	for _, a := range slices.Backward(events) {
		if metBy(a.Event) == e.ID {
			return true, nil
		}
		if _, ok := f.dequeued(a.Event); ok && a.Event.OccurredAt.Equal(e.OccurredAt) {
			return true, nil
		}
	}
	return false, nil
}

// dequeued is the PR e says left the merge queue, when it is the one the
// filter names and it left since the filter counts from.
func (f dependencyFilter) dequeued(e domain.Event) (p DequeuedPayload, ok bool) {
	ok = e.Type == TypePullDequeued && e.Data.Schema == SchemaDequeued && json.Unmarshal(e.Data.Data, &p) == nil && p.Number == f.Number && strings.EqualFold(p.Repo, f.Repo) && !f.stale(e)
	return p, ok
}
