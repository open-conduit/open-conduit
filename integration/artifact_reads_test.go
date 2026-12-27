package integration_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/storage/postgres"
	"github.com/open-conduit/open-conduit/storage"
)

// seededArtifact is what an artifact in the history is told apart by.
type seededArtifact struct{ id, run, work, scope, kind string }

// seedArtifactRuns gives h a history of 2400 finished runs, twelve of each
// Work, so that attempt 10 lists before attempt 2. Each holds a log and an
// answer, but every fifth, which holds none. The scopes are grantsConfig's:
// team-b has the last three Work, team-a-web one in the middle and team-a the
// rest. The artifacts are in the order the API lists them; only those of
// the first run listed and the last, attempt 9 of the last Work, have content.
func seedArtifactRuns(t *testing.T, h *managementHarness) []seededArtifact {
	t.Helper()
	const works, attempts = 200, 12
	ctx := context.Background()
	published := func(kind string) domain.ArtifactRef {
		w, err := h.artifacts.Create(ctx, kind)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = w.Write([]byte("content of " + kind)); err != nil {
			t.Fatal(err)
		}
		ref, err := w.Commit(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return ref
	}
	at := h.clock.Now()
	if err := h.store.Transact(ctx, storage.Guard{Now: at}, func(tx storage.Tx) error {
		_, _, err := tx.AcceptEvent(domain.Event{ID: "trigger", Type: "test.event", Source: "test", DeliveryID: "trigger", OccurredAt: at, ReceivedAt: at})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var held []seededArtifact
	for first := 0; first < works; first += 20 {
		if err := h.store.Transact(ctx, storage.Guard{Now: at}, func(tx storage.Tx) error {
			for i := first; i < first+20; i++ {
				w := domain.Work{ID: domain.ID(fmt.Sprintf("work/%03d", i)), Kind: "test.task", ScopeID: "team-a", State: domain.WorkReady}
				switch {
				case i >= works-3:
					w.ScopeID = "team-b"
				case i == 100:
					w.ScopeID = "team-a-web"
				}
				if err := tx.PutWork(w, 0); err != nil {
					return err
				}
				for n := uint32(1); n <= attempts; n++ {
					x := domain.Execution{ID: domain.ID(fmt.Sprintf("%s/attempt/%d", w.ID, n)), WorkID: w.ID, ExecutorBinding: "run", Executor: "fixture", Attempt: n, State: domain.ExecutionPending, TriggerID: "trigger"}
					if err := tx.PutExecution(x, 0); err != nil {
						return err
					}
					if x.State = domain.ExecutionCancelled; (i*attempts+int(n))%5 != 0 {
						for _, kind := range []string{"text/plain", "application/json"} {
							ref := domain.ArtifactRef{ID: fmt.Sprintf("file-%03d-%02d-%s", i, n, kind[:4]), Size: 1, MediaType: kind, SHA256: strings.Repeat("0", 64)}
							if i == 0 && n == 1 || i == works-1 && n == 9 {
								ref = published(kind)
							}
							x.Artifacts = append(x.Artifacts, ref)
							held = append(held, seededArtifact{ref.ID, string(x.ID), string(w.ID), string(w.ScopeID), kind})
						}
					}
					if err := tx.PutExecution(x, 1); err != nil {
						return err
					}
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	slices.SortStableFunc(held, func(a, b seededArtifact) int { return strings.Compare(a.run, b.run) })
	return held
}

// TestArtifactReadsFollowTheirRuns: opening an artifact reads the runs that
// hold it, to serve it and to check who may read it; listing one run's or
// one Work's reads that run or that Work's; and a page of every artifact
// reads a page of runs, not the 2400 there are (#1702, #1575). The pages hold
// what they always did, in run order, and nothing a reader's grants don't
// cover. The same reads from a store that answers each by reading every run
// fail the bounds.
func TestArtifactReadsFollowTheirRuns(t *testing.T) { artifactReadsFollowTheirRuns(t, nil) }

// TestPostgresArtifactReadsFollowTheirRuns is
// TestArtifactReadsFollowTheirRuns with the runs on PostgreSQL.
func TestPostgresArtifactReadsFollowTheirRuns(t *testing.T) {
	dsn := pgDSN(t)
	s, err := postgres.Open(context.Background(), pgLocation(dsn, dsn.Host, pgSchema(t, dsn), "artifact-reads"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	artifactReadsFollowTheirRuns(t, s)
}

func artifactReadsFollowTheirRuns(t *testing.T, on storage.Store) {
	readRuns, readWorks, scan := 0, 0, false
	h := newHarness(t, grantsConfig, nil, func(s storage.Store) storage.Store { return runReads{s, &readRuns, &readWorks, &scan} }, true, on)
	held := seedArtifactRuns(t, h)
	ctx := context.Background()
	path := filepath.Join(h.state, "bob.token")
	h.mustCLI(nil, "auth", "add", "bob", "--grants", "team-b=view,team-a-web=view", "--out", path)
	token, err := client.ReadTokenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := client.New(h.endpoint, token.Token)
	if err != nil {
		t.Fatal(err)
	}
	type reader struct {
		name string
		c    *client.Client
		sees []string
	}
	operator := reader{"operator", h.operatorClient(), []string{"team-a", "team-a-web", "team-b"}}
	scoped := reader{"reader of two scopes", bob, []string{"team-a-web", "team-b"}}

	refused := func(what string, err error, status int, code string) {
		t.Helper()
		var api *client.Error
		if !errors.As(err, &api) || api.Status != status || api.Code != code {
			t.Errorf("%s: %v, want %d %s", what, err, status, code)
		}
	}
	const limit = 5
	theirs, ours := held[0], held[len(held)-1]
	if theirs.scope != "team-a" || ours.scope != "team-b" {
		t.Fatalf("the history begins in %s and ends in %s", theirs.scope, ours.scope)
	}
	for _, scan = range []bool{false, true} {
		// within checks what a read took: most runs, or under scan more.
		within := func(what string, most int) {
			t.Helper()
			if over := readRuns > most || readWorks > most; over && !scan {
				t.Errorf("%s read %d runs and %d Work, want at most %d of each", what, readRuns, readWorks, most)
			} else if !over && scan {
				t.Errorf("negative control: %s read every run and still only %d; the bound catches nothing", what, readRuns)
			}
			readRuns, readWorks = 0, 0
		}
		for _, r := range []reader{operator, scoped} {
			readRuns, readWorks = 0, 0
			var content bytes.Buffer
			if err := r.c.ArtifactContent(ctx, ours.id, "", &content); err != nil || content.String() != "content of "+ours.kind {
				t.Fatalf("%s opened %q: %v", r.name, content.String(), err)
			}
			// Once to check a scoped reader may, and once to serve it.
			within(r.name+" opening a file", 2)
			refused(r.name+" opening a file nobody holds", r.c.ArtifactContent(ctx, "file-missing", "", &content), 404, "not_found")
			readRuns, readWorks = 0, 0

			for _, f := range []struct {
				filter string
				// most is the runs a page may read: a page of runs and the
				// one the last page ended in, or those of the Work named.
				most int
			}{
				{"", limit + 2},
				{"kind=text%2Fplain", 3*(limit+1) + 1}, // half the artifacts are dropped
				{"work_id=work%2F199", 12 + 1},
				{"work_id=work%2F100", 12 + 1},
				{"work_id=work%2F007", 12 + 1},
				{"work_id=", 0},
				{"work_id=missing", 0},
				{"execution_id=" + url.QueryEscape(ours.run), 1},
				{"execution_id=" + url.QueryEscape(theirs.run), 1},
				{"execution_id=", 0},
				{"execution_id=missing", 1},
				{"work_id=work%2F199&execution_id=" + url.QueryEscape(ours.run), 1},
				{"work_id=work%2F199&execution_id=" + url.QueryEscape(theirs.run), 1},
			} {
				q, err := url.ParseQuery(f.filter)
				if err != nil {
					t.Fatal(err)
				}
				name := r.name + "'s artifacts?" + f.filter
				q.Set("limit", fmt.Sprint(limit))
				if !scan || f.filter == "" || f.filter == "kind=text%2Fplain" {
					for n := 1; n <= 2; n++ {
						readRuns, readWorks = 0, 0
						p, err := r.c.Artifacts(ctx, q)
						if err != nil {
							t.Fatalf("%s: %v", name, err)
						}
						within(fmt.Sprintf("%s, page %d,", name, n), f.most)
						if p.NextCursor == "" {
							break
						}
						q.Set("cursor", p.NextCursor)
					}
				}
				if scan {
					continue
				}

				// What all its pages hold. 47 cuts pages inside a run.
				q.Set("limit", "47")
				q.Del("cursor")
				var got, want []string
				for {
					p, err := r.c.Artifacts(ctx, q)
					if err != nil {
						t.Fatalf("%s: %v", name, err)
					}
					for _, a := range p.Items {
						got = append(got, a.ExecutionID+" "+a.ID)
					}
					if p.NextCursor == "" {
						break
					}
					q.Set("cursor", p.NextCursor)
				}
				is := func(name, value string) bool { return !q.Has(name) || q.Get(name) == value }
				for _, a := range held {
					if slices.Contains(r.sees, a.scope) && is("work_id", a.work) && is("execution_id", a.run) && is("kind", a.kind) {
						want = append(want, a.run+" "+a.id)
					}
				}
				if !slices.Equal(got, want) {
					t.Errorf("%s: pages hold %d artifacts, want %d:\n%v\n%v", name, len(got), len(want), got, want)
				}
			}
		}
	}
	scan = false
	var content bytes.Buffer
	refused("bob opening team-a's file", bob.ArtifactContent(ctx, theirs.id, "", &content), 403, "forbidden_scope")
	if content.Len() != 0 {
		t.Errorf("bob was sent %q of team-a's file", content.String())
	}
	if err := operator.c.ArtifactContent(ctx, theirs.id, "", &content); err != nil {
		t.Errorf("the operator opening it: %v", err)
	}
}
