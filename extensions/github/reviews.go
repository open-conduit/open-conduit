package github

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// reviewNamespace is the extension's durable KV namespace for what each
// observed review said first. GitHub's REST API and webhooks give a review no
// edit time, so unlike a comment's, a review's payload can't say by itself
// that it is a later version of one already delivered.
const reviewNamespace = "github.reviews"

// firstReview is a review as first observed: a digest of its payload, the
// delivery that carried it and what it closed (CommentPayload.Closes).
type firstReview struct {
	Payload  string  `json:"payload"`
	Delivery string  `json:"delivery"`
	Closes   []int64 `json:"closes,omitempty"`
}

// reviewCloses is what the review item of an entry's namespace closed when it
// was first observed, and whether it has been.
func reviewCloses(ctx context.Context, store storage.Store, now time.Time, namespace, item string) (closes []int64, observed bool, err error) {
	err = storage.View(ctx, store, now, func(tx storage.Tx) error {
		closes, observed = nil, false
		data, err := tx.Get(reviewNamespace, reviewKey(namespace, item))
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		var first firstReview
		if json.Unmarshal(data, &first) != nil {
			return storage.ErrInvalid
		}
		closes, observed = first.Closes, true
		return nil
	})
	return closes, observed, err
}

// closedReplies is the replies on PR number with which the author of review,
// an approval, closed points of their own: each in a thread they opened and
// which is resolved now, written by the time they approved. "Fixed,
// resolving" says no more than the approval does, while a thread left open
// and anyone else's words may ask for something. So may the comment that
// opens a thread, which is never one of these.
//
// Only the slot the agent's next turn may use depends on it, so an approval
// is never held up for it: when GitHub can't say, nothing is closed and the
// replies wait for an ordinary slot.
func (n *normalizer) closedReplies(ctx context.Context, number int, review rawComment) []int64 {
	comments, err := n.c.PullComments(ctx, n.s.Repo, number)
	if err != nil {
		return nil
	}
	byID := map[int64]rawComment{}
	for _, c := range comments {
		byID[c.ID] = c
	}
	approved := firstTime(review.SubmittedAt, review.CreatedAt)
	replies := map[int64]bool{}
	for _, c := range comments {
		// GitHub names the comment that opened the thread, whichever
		// comment in it was answered.
		root, ok := byID[c.InReplyTo]
		if ok && sameHand(c, review) && sameHand(root, review) && !firstTime(c.CreatedAt).After(approved) {
			replies[c.ID] = true
		}
	}
	if len(replies) == 0 {
		return nil
	}
	var closed []int64
	if err := n.c.reviewThreads(ctx, n.s.Repo, number, func(t ReviewThread, comments []int64) bool {
		for _, id := range comments {
			if t.Resolved && replies[id] {
				closed = append(closed, id)
			}
		}
		return true
	}); err != nil {
		return nil
	}
	slices.Sort(closed)
	return closed
}

// sameHand reports whether one person, or one agent, wrote both comments.
// Agents share a connection's account, so only their marks tell them apart.
func sameHand(a, b rawComment) bool {
	if a.User.Login == "" || !strings.EqualFold(a.User.Login, b.User.Login) {
		return false
	}
	x, y := ParseAgent(a.Body), ParseAgent(b.Body)
	if x == nil || y == nil {
		return x == y
	}
	return x.Work != "" && x.Work == y.Work
}

// approvalNamespace is the durable KV namespace of approvalsSince.
const approvalNamespace = "github.approvals"

// approvalsSince is when an entry began to observe approvals with no text:
// now, the first time it is asked. Earlier versions dropped them, so without
// it the first scan after an upgrade would take every one still listed for
// news and wake whoever waits on its PR. GitHub gives a review's time in whole
// seconds.
func approvalsSince(ctx context.Context, store storage.Store, now time.Time, namespace string) (since time.Time, err error) {
	key := url.PathEscape(namespace)
	err = store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		since = now.UTC().Truncate(time.Second)
		data, err := tx.Get(approvalNamespace, key)
		if errors.Is(err, storage.ErrNotFound) {
			if data, err = json.Marshal(since); err != nil {
				return err
			}
			return tx.Put(approvalNamespace, key, data)
		}
		if err != nil {
			return err
		}
		if json.Unmarshal(data, &since) != nil {
			return storage.ErrInvalid
		}
		return nil
	})
	return since, err
}

// registeredBefore reports whether the entry with namespace has been
// registered at any time: every registration leaves approvalsSince's record.
func registeredBefore(tx storage.Tx, namespace string) (bool, error) {
	_, err := tx.Get(approvalNamespace, url.PathEscape(namespace))
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// metBy is the Event that met a wait, from the TypeDependencyMet Event that
// ended it, "" for any other Event.
func metBy(met domain.Event) domain.ID {
	var alias struct {
		Event domain.ID `json:"event"`
	}
	if met.Type != TypeDependencyMet || json.Unmarshal(met.Data.Data, &alias) != nil {
		return ""
	}
	return alias.Event
}

// reviewThatMet is the review that met a wait, from the TypeDependencyMet
// Event that ended it, or nil when something else did.
func reviewThatMet(tx storage.Tx, met domain.Event) (*CommentPayload, error) {
	id := metBy(met)
	if id == "" {
		return nil, nil
	}
	source, err := tx.Event(id)
	if err != nil {
		return nil, err
	}
	var p CommentPayload
	if source.Event.Data.Schema != SchemaComment || json.Unmarshal(source.Event.Data.Data, &p) != nil || p.Kind != KindReview {
		return nil, nil
	}
	return &p, nil
}

func reviewKey(namespace, item string) string {
	return url.PathEscape(namespace) + "/" + url.PathEscape(item)
}

// settleReviews marks each review that differs from the version of it
// already accepted as edited, so routes and waits skip it as they do an
// edited comment. A version recorded but never accepted (its page failed, or
// the host stopped first) doesn't count: the current one takes its place and
// is delivered. It runs before the copies are made, so a copy says the same
// as its original, and records before the host can accept what it returns.
func (g *Ingress) settleReviews(ctx context.Context, n *normalizer, obs []extension.Observation) ([]extension.Observation, error) {
	if g.o.Store == nil {
		return obs, nil
	}
	type seen struct {
		at      int
		key     string
		payload CommentPayload
		first   firstReview
	}
	var reviews []seen
	for i, o := range obs {
		var p CommentPayload
		if o.Event.Data.Schema != SchemaComment || json.Unmarshal(o.Event.Data.Data, &p) != nil || p.Kind != KindReview {
			continue
		}
		reviews = append(reviews, seen{at: i, key: reviewKey(n.s.Namespace, o.ID), payload: p,
			first: firstReview{Payload: digest(string(o.Event.Data.Data)), Delivery: o.Event.DeliveryID, Closes: p.Closes}})
	}
	if len(reviews) == 0 {
		return obs, nil
	}
	var edited []seen
	var record []seen
	// settle sorts the reviews into those to mark edited and those to record.
	settle := func(tx storage.Tx) error {
		edited, record = nil, nil
		for _, r := range reviews {
			data, err := tx.Get(reviewNamespace, r.key)
			if errors.Is(err, storage.ErrNotFound) {
				record = append(record, r)
				continue
			}
			if err != nil {
				return err
			}
			var first firstReview
			if json.Unmarshal(data, &first) != nil {
				return storage.ErrInvalid
			}
			if first.Payload == r.first.Payload {
				continue
			}
			_, err = tx.EventByDelivery(n.s.Namespace, first.Delivery)
			switch {
			case err == nil:
				edited = append(edited, r)
			case errors.Is(err, storage.ErrNotFound):
				record = append(record, r)
			default:
				return err
			}
		}
		return nil
	}
	// Most scans see only reviews already recorded, and write nothing.
	if err := storage.View(ctx, g.o.Store, g.now(), settle); err != nil {
		return nil, err
	}
	if len(record) > 0 {
		if err := g.o.Store.Transact(ctx, storage.Guard{Now: g.now()}, func(tx storage.Tx) error {
			if err := settle(tx); err != nil {
				return err
			}
			for _, r := range record {
				data, err := json.Marshal(r.first)
				if err != nil {
					return err
				}
				if err := tx.Put(reviewNamespace, r.key, data); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	for _, r := range edited {
		o := obs[r.at]
		r.payload.Edited = true
		marked, err := n.observation(o.ID, o.Event.Type, domain.CorrelationKey{Source: o.Event.CorrelationKey.Source, ExternalID: o.Event.CorrelationKey.ExternalID}, o.Event.OccurredAt, SchemaComment, r.payload)
		if err != nil {
			return nil, err
		}
		marked.Event.RouteOnly = o.Event.RouteOnly
		obs[r.at] = marked
	}
	return obs, nil
}
