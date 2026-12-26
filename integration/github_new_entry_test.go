package integration_test

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	githubext "github.com/open-conduit/open-conduit/extensions/github/pkg"
	"github.com/open-conduit/open-conduit/internal/extproc"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/protocol/sdk"
	"github.com/open-conduit/open-conduit/storage"
)

// A repository added to a daemon that has recorded 20,000 Events of another,
// 2,000 of them people's comments, has its own comments and "/answer"s
// acknowledged on the first pass after they are routed, and the GitHub
// extension, reading through the protocol as its process does, is sent none
// of the history that isn't comments (#1698).
func TestGitHubAcknowledgesANewRepositoryOverALongLog(t *testing.T) {
	const history = 20000
	e := newGitHubEnv(t)
	fk, ctx := e.fake, context.Background()
	now := e.clock.Now()
	e.read(func(tx storage.Tx) error {
		for i := range history {
			id, typ := "first-"+strconv.Itoa(i), gh.TypeDelivery
			if i%10 == 0 {
				typ = gh.TypeCommentHuman
			}
			if _, _, err := runtime.AcceptInTx(tx, ghScope, domain.Event{ID: domain.ID(id), Type: typ, Source: "github/github.com/octo/first", DeliveryID: id, OccurredAt: now, ReceivedAt: now}); err != nil {
				return err
			}
			if err := tx.MarkRouted(domain.ID(id), "", "test"); err != nil {
				return err
			}
		}
		return nil
	})

	sent := sentEvents{}
	acts := 0
	e.act = func(_ context.Context, r extension.ActRequest) (extension.ActResult, error) {
		if r.Action != "answer" || r.Input != "approve" {
			return extension.ActResult{}, &extension.OperationError{Code: extension.CodeNoAction, Message: "nothing here"}
		}
		acts++
		return extension.ActResult{Added: true}, nil
	}
	// projector is an entry's, as the extension's process has it.
	projector := func(s gh.Settings) *gh.Projector {
		t.Helper()
		svc, err := extproc.NewService(githubext.Manifest(), extproc.Deps{Store: e.store, Now: e.clock.Now, Scopes: func() []domain.ID { return []domain.ID{ghScope} }})
		if err != nil {
			t.Fatal(err)
		}
		p, err := gh.NewProjector(gh.ProjectorOptions{Store: storage.Retry(sdk.NewStore(pipeHandler(t, sent.count(svc.Handle))), storage.DefaultRetry),
			Client: e.client, Settings: s, Now: e.clock.Now, SearchDelay: 30 * time.Second, Writers: e.writers, Scope: ghScope,
			Act: func(ctx context.Context, r extension.ActRequest) (extension.ActResult, error) { return e.act(ctx, r) }})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	cheap := func(what string) {
		t.Helper()
		if others := sent.total() - sent[gh.TypeCommentHuman]; others > 100 {
			t.Errorf("%s: the extension was sent %d events that aren't comments: %v", what, others, sent)
		}
		clear(sent)
	}

	// An entry nobody has commented in yet has nothing to do, and says so
	// without reading the log.
	settings, err := gh.ParseExtension([]byte(strings.ReplaceAll(ghExtensionConfig(), ghRepo, "octo/untouched")), []string{"hook"})
	if err != nil {
		t.Fatal(err)
	}
	untouched := projector(settings)
	for _, pass := range []string{"the first pass", "the next pass"} {
		if res, err := untouched.Converge(ctx, 50); err != nil || len(res.Codes) != 0 {
			t.Fatalf("%s: %+v %v", pass, res, err)
		}
		if quiet, next, err := untouched.Quiet(ctx); err != nil || !quiet || !next.IsZero() {
			t.Fatalf("after %s: quiet %v until %v (%v)", pass, quiet, next, err)
		}
		if pass == "the next pass" && sent.total() != 0 {
			t.Errorf("%s read the log again: %v", pass, sent)
		}
		cheap(pass)
	}

	// Comments made before the new entry's first pass.
	n := fk.OpenIssue("Deploy", "", ghAlice)
	e.reconcile()
	e.route()
	comment := func(id, body string) int64 {
		c := fk.AddComment(n, ghAlice, body)
		e.deliver("issue_comment", id, fk.CommentHook("created", c))
		return c
	}
	plain, answer := comment("d-1", "please"), comment("d-2", "/answer approve")
	e.route()
	e.projector = projector(e.settings)
	if res := e.converge(); res.Reacted != 2 || fk.Reactions(plain)["+1"] != 1 || fk.Reactions(answer)["+1"] != 1 || acts != 1 {
		t.Errorf("the first pass: %+v, reactions %v and %v, %d actions", res, fk.Reactions(plain), fk.Reactions(answer), acts)
	}
	cheap("the first pass with comments")

	// One the router hasn't reached yet holds the cursor, whatever other
	// repositories' comments follow it.
	unrouted := comment("d-3", "and another")
	e.read(func(tx storage.Tx) error {
		_, _, err := runtime.AcceptInTx(tx, ghScope, domain.Event{ID: "first-late", Type: gh.TypeCommentHuman, Source: "github/github.com/octo/first", DeliveryID: "first-late", OccurredAt: now, ReceivedAt: now})
		return err
	})
	if res := e.converge(); res.Reacted != 0 {
		t.Errorf("acknowledged before it was routed: %+v", res)
	}
	e.read(func(tx storage.Tx) error { return tx.MarkRouted("first-late", "", "test") })
	e.route()
	if e.converge(); fk.Reactions(unrouted)["+1"] != 1 {
		t.Error("a comment that waited for the router was never acknowledged")
	}

	// One set aside until its route answers holds up no other, and is
	// acknowledged once it is routed.
	w, _ := e.workFor("issue/" + strconv.Itoa(n))
	aside := comment("d-5", "this one waits")
	var id domain.ID
	for _, a := range e.events() {
		if !a.Routed && a.Event.Type == gh.TypeCommentHuman {
			id = a.Event.ID
		}
	}
	e.read(func(tx storage.Tx) error { return tx.SetAside(id, w.ID) })
	after := comment("d-6", "this one doesn't")
	for _, a := range e.events() {
		if !a.Routed && a.Event.ID != id {
			if err := e.router.Route(ctx, a.Event.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if e.converge(); fk.Reactions(after)["+1"] != 1 || len(fk.Reactions(aside)) != 0 {
		t.Errorf("past a comment set aside: reactions %v, and %v on it", fk.Reactions(after), fk.Reactions(aside))
	}
	e.read(func(tx storage.Tx) error { return tx.MarkRouted(id, w.ID, "queue") })
	if e.converge(); fk.Reactions(aside)["+1"] != 1 {
		t.Error("a comment set aside was never acknowledged once routed")
	}

	// The daemon stops with one comment routed and unanswered, and another
	// is made while it is down.
	before := comment("d-4", "one more")
	e.route()
	during := fk.AddComment(n, ghAlice, "are you there?")
	e.reopen()
	e.clock.Add(time.Hour)
	e.reconcile()
	e.route()
	e.projector = projector(e.settings)
	if e.converge(); fk.Reactions(before)["+1"] != 1 || fk.Reactions(during)["+1"] != 1 {
		t.Errorf("after a restart: reactions %v and %v", fk.Reactions(before), fk.Reactions(during))
	}
	cheap("the passes after")
}
