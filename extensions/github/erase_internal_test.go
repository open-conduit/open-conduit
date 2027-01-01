package github

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/storage"
)

// What a Work posted is taken out of the records of its comments and issues,
// for a repository only a binding grants too, and other Work's stays. What is
// left names what was posted and says it is done with, so nothing is posted
// again, or at last, whatever a later pass derives.
func TestEraseWork(t *testing.T) {
	ctx, now := context.Background(), func() time.Time { return time.Unix(1, 0) }
	store := &conformance.Records{}
	x := New()
	if err := x.Start(ctx, inproc.Host{Store: store, Now: now}); err != nil {
		t.Fatal(err)
	}
	const source, word = "github/octo/widgets", "zanzibar"
	g := grant{Scope: "eng", Connection: "bot", Host: "github.com", Repo: "octo/other"}
	granted, removed := projectionNamespace(g.digest()), projectionNamespace(digest(source))
	keep := func(ns, key string, record any) {
		t.Helper()
		if err := store.Keep(ns, key, record); err != nil {
			t.Fatal(err)
		}
	}
	keep(grantsNS, g.key(), keptGrant{grant: g, Post: "intent/a", Done: true})
	comment, issue := conformance.Said[intentRecord](word), conformance.Said[issueRecord](word)
	comment.Work, issue.Work = "work", "work"
	for _, ns := range []string{granted, removed} {
		comment.State, issue.State = intentPosted, intentPosted
		keep(ns, "intent/posted", comment)
		keep(ns, "issue-intent/posted", issue)
		comment.State, issue.State = intentAttempted, intentAttempted
		keep(ns, "intent/unsent", comment)
		keep(ns, "issue-intent/unsent", issue)
	}
	other := intentRecord{ID: "theirs", Work: "other", Body: word, BodyDigest: "d", State: intentAttempted}
	keep(removed, "intent/theirs", other)

	erased := extension.WorkErasure{Work: "work", Scope: "eng", Keys: []domain.CorrelationKey{{Source: source, ExternalID: "issue/1"}}}
	for range 2 {
		if keys, err := x.EraseWork(ctx, erased); err != nil || len(keys) != 0 {
			t.Fatal(keys, err)
		}
	}
	var want []string
	for _, kind := range []string{"intent/posted", "intent/unsent"} {
		for _, field := range []string{"id", "repo", "stopped", "url", "writer"} {
			want = append(want, kind+": "+field)
		}
	}
	want = append(want, "intent/theirs: body")
	for _, kind := range []string{"issue-intent/posted", "issue-intent/unsent"} {
		for _, field := range []string{"execution", "id", "repo", "url"} {
			want = append(want, kind+": "+field)
		}
	}
	slices.Sort(want)
	if got := store.Saying(word); !reflect.DeepEqual(got, want) {
		t.Fatalf("still said:\n%q\nwant only what names something:\n%q", got, want)
	}

	p := &Projector{o: ProjectorOptions{Store: store, Now: now}, s: live(Settings{}), ns: removed}
	if err := p.transact(ctx, func(tx storage.Tx) error {
		var r intentRecord
		var i issueRecord
		if _, err := p.get(tx, "intent/unsent", &r); err != nil {
			return err
		}
		if _, due := r.due(); due || r.State != intentRefused {
			return errors.New("a comment that never went out still may")
		}
		if _, err := p.get(tx, "issue-intent/unsent", &i); err != nil {
			return err
		}
		if i.unfinished() {
			return errors.New("an issue that wasn't opened still may be")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The outcome's comment, derived again from the erased Work, says something
	// else under the same ID. It is neither posted nor a conflict.
	again := Intent{ID: "outcome/1", Work: "work", Number: 1, Body: "Erased"}
	posted := intentRecord{ID: again.ID, Work: "work", State: intentPosted, Erased: true}
	keep(removed, "intent/"+digest(again.ID)[:40], posted)
	if state, err := p.Deliver(ctx, again); state != intentPosted || err != nil {
		t.Fatalf("an erased comment derived again: %q %v", state, err)
	}
}
