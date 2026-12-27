package runtime_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

const (
	erasedWord = "correct-horse-battery-staple"
	keptWord   = "bystander-says-hello"
	eraser     = "operator:alice"
)

// dirArtifacts keeps each artifact as a file of dir, so a search of the state
// directory finds what is in one. fail has every delete refused.
type dirArtifacts struct {
	dir  string
	next int
	fail error
}

type dirWriter struct {
	bytes.Buffer
	a         *dirArtifacts
	mediaType string
}

func (w *dirWriter) Close() error { return nil }
func (w *dirWriter) Commit(context.Context) (storage.ArtifactRef, error) {
	w.a.next++
	sum := sha256.Sum256(w.Bytes())
	ref := storage.ArtifactRef{ID: fmt.Sprintf("artifact-%d", w.a.next), Size: int64(w.Len()), MediaType: w.mediaType, SHA256: hex.EncodeToString(sum[:])}
	return ref, os.WriteFile(filepath.Join(w.a.dir, ref.ID), w.Bytes(), 0o600)
}
func (a *dirArtifacts) Create(_ context.Context, mediaType string) (storage.ArtifactWriter, error) {
	return &dirWriter{a: a, mediaType: mediaType}, nil
}
func (a *dirArtifacts) Open(_ context.Context, ref storage.ArtifactRef) (io.ReadCloser, error) {
	f, err := os.Open(filepath.Join(a.dir, ref.ID))
	if errors.Is(err, os.ErrNotExist) {
		err = storage.ErrNotFound
	}
	return f, err
}
func (a *dirArtifacts) Delete(_ context.Context, ref storage.ArtifactRef) error {
	if a.fail != nil {
		return a.fail
	}
	if err := os.Remove(filepath.Join(a.dir, ref.ID)); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// eraseFixture is a runtime whose whole state is files under dir.
type eraseFixture struct {
	t       *testing.T
	dir     string
	db      *sqlite.Store
	f       conformance.RuntimeFixture
	d       *waitDriver
	files   *dirArtifacts
	archive storage.EventArchive
	belt    *runtime.Toolbelt
	host    runtime.ErasureHost
	s       *runtime.Scheduler
	// told are the erasures the fixture's one package was told of, and
	// refuses has it fail them.
	told    []extension.WorkErasure
	refuses error
}

func newEraseFixture(t *testing.T) *eraseFixture {
	t.Helper()
	ctx := context.Background()
	x := &eraseFixture{t: t, dir: t.TempDir()}
	var err error
	if x.db, err = sqlite.Open(ctx, filepath.Join(x.dir, "conduit.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = x.db.Close() })
	if x.archive, err = sqlite.ArchiveBackend.Open(ctx, filepath.Join(x.dir, "archive")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = x.archive.Close() })
	x.files = &dirArtifacts{dir: filepath.Join(x.dir, "artifacts")}
	x.must(os.Mkdir(x.files.dir, 0o700))
	// Each Work says its Event's word everywhere a route may put one.
	x.f = runtimetest.WaitFixture(t, x.db, waitOptionsWith(true, routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		e := in.Event.Event
		if e.CorrelationKey == nil || e.Type == "fixture.asked" {
			return extension.RouteDecision{Reason: "nobody asked about " + string(e.Data.Data)}, nil
		}
		out, err := routingDecision(in)
		out.Context, out.Reason = e.Data, "said "+string(e.Data.Data)
		out.Display = &domain.WorkDisplay{Title: string(e.Data.Data), Requester: e.Actor}
		return out, err
	})))
	x.d = x.f.Driver.(*waitDriver)
	x.host = runtime.ErasureHost{Archive: "sqlite", Scrub: x.db.Scrub, Packages: func() []runtime.ErasurePackage {
		return []runtime.ErasurePackage{{Name: "fixture", Erase: func(_ context.Context, e extension.WorkErasure) ([]domain.CorrelationKey, error) {
			x.told = append(x.told, e)
			return []domain.CorrelationKey{questionsOf(e.Work)}, x.refuses
		}}, {Name: "absent"}}
	}}
	x.restart()
	if x.belt, err = runtime.NewToolbelt(x.db, x.f.Clock.Now, x.d.Router, runtime.ToolbeltOptions{Artifacts: x.files}); err != nil {
		t.Fatal(err)
	}
	if err = x.belt.Register(extension.Registration{Version: extension.ContractVersion, Name: "fixture", Operations: []extension.Operation{{Name: "fixture.say", Handler: func(_ context.Context, _ extension.Authority, in domain.Payload) (domain.Payload, error) {
		return domain.Payload{Schema: "fixture.said.v1", Data: in.Data}, nil
	}}}}); err != nil {
		t.Fatal(err)
	}
	return x
}

// restart is a new scheduler over the same state.
func (x *eraseFixture) restart() {
	x.t.Helper()
	x.s = archiveScheduler(x.t, x.f, func(o *runtime.SchedulerOptions) {
		o.EventArchive, o.Artifacts, o.Erasing = x.archive, x.files, x.host
	})
	x.d.Scheduler = x.s
}

func (x *eraseFixture) must(err error) {
	x.t.Helper()
	if err != nil {
		x.t.Fatal(err)
	}
}

func (x *eraseFixture) publish(text string) domain.ArtifactRef {
	x.t.Helper()
	w, err := x.files.Create(context.Background(), "text/plain")
	x.must(err)
	_, err = w.Write([]byte(text))
	x.must(err)
	ref, err := w.Commit(context.Background())
	x.must(err)
	return ref
}

// questionsOf is the key, which no Work has, that the fixture's package asks its
// questions about a Work on.
func questionsOf(work domain.ID) domain.CorrelationKey {
	return domain.CorrelationKey{Source: "fixture/questions", ExternalID: string(work)}
}

// aside sends an Event on the key of the Work called name that no route takes,
// and returns the Work it was put down to, which is none unless that has ended.
func (x *eraseFixture) aside(delivery, name, word string) (work domain.ID) {
	x.t.Helper()
	e := routingEvent(x.f, delivery+"/"+name, &domain.CorrelationKey{Source: "fixture/account", ExternalID: name})
	e.Type, e.Actor, e.Data = "fixture.asked", "fixture:"+word, domain.Payload{Schema: "fixture.said.v1", Data: []byte(`{"text":"` + word + `"}`)}
	x.must(x.d.Accept(e))
	requireRoute(x.t, x.d, e.ID)
	routingRead(x.t, x.f, func(tx storage.Tx) error {
		a, err := tx.Event(e.ID)
		work = a.RoutedWorkID
		return err
	})
	return work
}

// work runs a Work called name to its end, with word in what came in and in
// everything it said: a Wait, a tool call, a file, an artifact, a hold and its
// outcome. No route took what came about
// the same thing before the Work was made, nor something that came while it ran.
func (x *eraseFixture) work(name, word string) (domain.ID, domain.ID) {
	ctx := context.Background()
	words := domain.Payload{Schema: "fixture.said.v1", Data: []byte(`{"text":"` + word + `"}`)}
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: name}
	// A raw delivery nobody owns, and the Event made from it.
	raw := routingEvent(x.f, "raw/"+name, nil)
	raw.Data = words
	x.must(x.d.Accept(raw))
	requireRoute(x.t, x.d, raw.ID)
	e := routingEvent(x.f, "trigger/"+name, &key)
	e.Data, e.Actor, e.CausationID = words, "fixture:"+word, raw.ID
	if before := x.aside("before", name, word); before != "" {
		x.t.Fatalf("an Event no route took went to %s", before)
	}
	x.must(x.d.Derive(e))
	requireRoute(x.t, x.d, e.ID)
	work := domain.ID("work/" + name)
	if during := x.aside("during", name, word); during != "" {
		x.t.Fatalf("an Event no route took went to %s", during)
	}
	on := questionsOf(work)
	question := routingEvent(x.f, "question/"+name, &on)
	question.Type, question.Data = "fixture.asked", words
	x.must(x.d.Accept(question))
	requireRoute(x.t, x.d, question.ID)
	attempt, err := x.s.Start(ctx, work)
	x.must(err)
	ref := attempt.Lease
	token, err := x.belt.Issue(ctx, extension.Authority{ScopeID: "routing-scope", WorkID: work, ExecutionID: ref.ExecutionID, Lease: ref, ExpiresAt: x.f.Clock.Now().Add(time.Hour), Operations: []string{"fixture.say"}})
	x.must(err)
	_, err = x.belt.CallRequest(ctx, token, "call", extension.ToolCall{Operation: "fixture.say", Input: words})
	x.must(err)
	_, err = x.belt.PutFile(ctx, token, word+".txt", "text/plain", strings.NewReader(word))
	x.must(err)
	var latest uint64
	routingRead(x.t, x.f, func(tx storage.Tx) (err error) { latest, err = tx.LatestSequence(); return err })
	wait := domain.Wait{ID: domain.ID("wait/" + name), AfterSequence: latest, Match: domain.EventMatch{Keys: []domain.CorrelationKey{key}, Types: []string{"fixture.changed"}}, Description: "until somebody says " + word}
	x.must(x.d.Wait(ref, wait, true))
	more := routingEvent(x.f, "more/"+name, &key)
	more.Data = words
	x.must(x.d.Accept(more))
	requireRoute(x.t, x.d, more.ID)
	x.must(x.d.Wake(wait.ID))
	again, err := x.s.Start(ctx, work)
	x.must(err)
	cost := 1.5
	x.must(x.s.Complete(ctx, again.Lease, extension.Result{
		Outcome:     domain.Outcome{Kind: domain.OutcomeCompleted, Summary: "they said " + word, Data: words},
		Usage:       extension.Usage{Cost: &cost, Currency: "USD"},
		Artifacts:   []domain.ArtifactRef{x.publish("a log with " + word)},
		OutputError: "couldn't keep " + word,
		Workspace:   &extension.WorkspaceRecord{Kind: "fixture", Summary: word},
	}))
	x.must(x.s.SettleCompleted(ctx))
	// One that came after it had ended, which an operator skipped.
	late := routingEvent(x.f, "skipped/"+name, &key)
	late.Data = words
	x.must(x.d.Accept(late))
	control, err := runtime.NewControl(x.db, x.f.Clock.Now, x.d.Router, x.s, runtime.CausalLimits{})
	x.must(err)
	_, err = control.SkipEvent(ctx, late.ID, "not now", "skip/"+name)
	x.must(err)
	return work, again.Lease.ExecutionID
}

// holding lists the files under the state directory whose bytes hold word.
func (x *eraseFixture) holding(word string) (out []string) {
	x.t.Helper()
	x.must(filepath.WalkDir(x.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if err == nil && (bytes.Contains(b, []byte(word)) || strings.Contains(path, word)) {
			rel, _ := filepath.Rel(x.dir, path)
			out = append(out, rel)
		}
		return err
	}))
	return out
}

func (x *eraseFixture) erase(work domain.ID, shared bool) (runtime.Erasure, error) {
	x.t.Helper()
	if _, err := x.s.RequestErasure(context.Background(), work, eraser, shared, nil); err != nil {
		return runtime.Erasure{}, err
	}
	return x.s.Erase(context.Background(), work)
}

// listed is what a Work's rows say apart from words: its record's identity and
// state, its attempts, Waits and Events in order, with their times.
func (x *eraseFixture) listed(work domain.ID) (out []string) {
	x.t.Helper()
	routingRead(x.t, x.f, func(tx storage.Tx) error {
		out = nil
		w, err := tx.Work(work)
		if err != nil {
			return err
		}
		out = append(out, fmt.Sprint("work", w.ID, w.Kind, w.State, w.CorrelationKeys, w.CreatedAt, w.UpdatedAt))
		attempts, err := tx.ListExecutions(work)
		if err != nil {
			return err
		}
		for _, a := range attempts {
			out = append(out, fmt.Sprint("attempt", a.ID, a.Attempt, a.State, a.StartedAt, a.FinishedAt, a.Outcome.Kind, a.AllArtifacts()))
			h, err := runtime.RunInTx(tx, a.ID)
			if err != nil {
				return err
			}
			cost := 0.0
			if h.Usage != nil && h.Usage.Cost != nil {
				cost = *h.Usage.Cost
			}
			out = append(out, fmt.Sprint("used", cost, len(h.Segments), h.ActiveTime))
		}
		waits, err := tx.ListWaits(work)
		if err != nil {
			return err
		}
		for _, w := range waits {
			out = append(out, fmt.Sprint("wait", w.ID, w.State, w.WakeEventID, w.UpdatedAt))
		}
		events, err := storage.EventHistory{Archive: x.archive}.WorkEvents(context.Background(), tx, work, 0, 0)
		for _, a := range events {
			line := fmt.Sprint("event", a.Sequence, a.Event.ID, a.Event.Type, a.Event.ReceivedAt, a.Disposition)
			if a.Event.Type == domain.TypeExecutionUsage {
				line += string(a.Event.Data.Data)
			}
			out = append(out, line)
		}
		return err
	})
	return out
}

// After an erasure the word is in no file the daemon keeps, with the Work's
// Events still in the live log and with them archived, and the Work is listed
// as it was. Another Work's words, said in the same places, all stay.
func TestEraseLeavesTheWordNowhere(t *testing.T) {
	for _, archived := range []bool{false, true} {
		t.Run(fmt.Sprintf("archived=%v", archived), func(t *testing.T) {
			ctx := context.Background()
			x := newEraseFixture(t)
			work, _ := x.work("mine", erasedWord)
			other, _ := x.work("other", keptWord)
			if archived {
				pass, err := x.s.ArchiveEvents(ctx, everything(x.f), 200)
				x.must(err)
				if pass.Archived == 0 {
					t.Fatalf("nothing was archived: %+v", pass)
				}
			}
			before, others := x.listed(work), x.listed(other)
			if len(x.holding(erasedWord)) < 2 {
				t.Fatalf("the word was only in %v before, so this shows little", x.holding(erasedWord))
			}
			kept := x.holding(keptWord)
			got, err := x.erase(work, false)
			x.must(err)
			if got.DoneAt.IsZero() || got.By.By != eraser {
				t.Fatalf("the erasure isn't done: %+v", got)
			}
			if left := x.holding(erasedWord); len(left) > 0 {
				t.Fatalf("the word is still in %v", left)
			}
			if after := x.listed(work); !reflect.DeepEqual(after, before) {
				t.Fatalf("the Work's rows changed:\n%s\nwere\n%s", strings.Join(after, "\n"), strings.Join(before, "\n"))
			}
			if after := x.listed(other); !reflect.DeepEqual(after, others) {
				t.Fatalf("another Work's rows changed: %v, were %v", after, others)
			}
			// The scrub moved the WAL's pages into the database, so a file may
			// drop out of the list, but the archive and the artifacts hold it.
			for _, file := range x.holding(keptWord) {
				if !slices.Contains(kept, file) && file != "conduit.db" {
					t.Fatalf("another Work's words moved to %s", file)
				}
			}
			routingRead(t, x.f, func(tx storage.Tx) error {
				w, err := tx.Work(other)
				if err != nil {
					return err
				}
				if w.Erased != nil || !strings.Contains(w.Display.Title, keptWord) {
					t.Errorf("another Work lost its words: %+v", w)
				}
				if w, err = tx.Work(work); err != nil || w.Erased == nil || w.Erased.By != eraser || w.Display != nil {
					t.Errorf("the erased Work reads %+v, %v", w, err)
				}
				return err
			})
			if len(x.told) != 1 || x.told[0].Work != work || len(x.told[0].Executions) != 1 || len(x.told[0].Keys) == 0 {
				t.Fatalf("the package was told %+v", x.told)
			}
			// The same delivery again, and a second erasure, change nothing.
			key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "mine"}
			again := routingEvent(x.f, "trigger/mine", &key)
			again.Data = domain.Payload{Schema: "fixture.said.v1", Data: []byte(`{"text":"` + erasedWord + `"}`)}
			x.must(x.d.Accept(again))
			if left := x.holding(erasedWord); len(left) > 0 {
				t.Fatalf("a redelivery brought the word back to %v", left)
			}
			second, err := x.erase(work, false)
			if err != nil || !reflect.DeepEqual(second, got) {
				t.Fatalf("erasing again: %+v, %v, want %+v", second, err, got)
			}
			// An archive pass afterwards agrees with what the archive holds.
			pass, err := x.s.ArchiveEvents(ctx, everything(x.f), 200)
			if err != nil || pass.Kept[runtime.ArchiveKeptConflict] != 0 {
				t.Fatalf("archiving after an erasure: %+v, %v", pass, err)
			}
			if left := x.holding(erasedWord); len(left) > 0 {
				t.Fatalf("archiving brought the word back to %v", left)
			}
			// Nor does routing hand out an empty copy of an Event it gave up on.
			control, err := runtime.NewControl(x.db, x.f.Clock.Now, x.d.Router, x.s, runtime.CausalLimits{})
			x.must(err)
			if _, _, err = control.RerouteEvent(ctx, "skipped/mine", "try it again", "again"); !errors.Is(err, storage.ErrConflict) {
				t.Fatalf("an erased Event was routed again: %v", err)
			}
			if _, _, err = control.RerouteEvent(ctx, "skipped/other", "try it again", "again"); err != nil {
				t.Fatalf("another Work's skipped Event: %v", err)
			}
			// What comes about it later is something new, which asking again
			// erases.
			x.aside("later", "mine", erasedWord)
			if len(x.holding(erasedWord)) == 0 {
				t.Fatal("a later Event wasn't kept, so this shows nothing")
			}
			if third, err := x.erase(work, false); err != nil || third.DoneAt.IsZero() {
				t.Fatalf("erasing what came later: %+v, %v", third, err)
			}
			if left := x.holding(erasedWord); len(left) > 0 {
				t.Fatalf("what came later is still in %v", left)
			}
		})
	}
}

// unerasing is an archive that can't erase.
type unerasing struct{ storage.EventArchive }

// A scan keeps what it read until it has published it, and one whose host died
// in between leaves that for the next. Erasing the Work takes the words out of
// it, and neither what is left of that scan nor another one brings them back:
// the item is as it was. One that has changed since is read as the news it is.
func TestEraseTakesWhatACutOffScanLeft(t *testing.T) {
	ctx := context.Background()
	x := newEraseFixture(t)
	source := extension.Source{Namespace: "fixture/account", ScopeID: "routing-scope"}
	item := fixtureObservation(source, "mine", "v1")
	item.Event.Data = domain.Payload{Schema: "fixture.said.v1", Data: []byte(`{"text":"` + erasedWord + `"}`)}
	var others []extension.Observation
	for i := range 250 {
		others = append(others, fixtureObservation(source, fmt.Sprintf("item-%04d", i), "v1"))
	}
	scan := func(store storage.Store, id string, o ...extension.Observation) (runtime.ReconcileResult, error) {
		r, err := runtime.NewIngress(store, x.f.Clock.Now, runtime.IngressOptions{})
		x.must(err)
		f := newFixtureIngress()
		f.pages[""] = extension.Snapshot{ScanID: id, Checkpoint: id, Complete: true, Observations: o}
		registerIngress(t, r, "account", source, f)
		x.f.Clock.Advance(time.Hour)
		return r.Reconcile(ctx, "account")
	}
	accepted := func(id domain.ID) (a domain.AcceptedEvent, ok bool) {
		routingRead(t, x.f, func(tx storage.Tx) (err error) {
			a, err = tx.Event(id)
			if ok = err == nil; errors.Is(err, storage.ErrNotFound) {
				err = nil
			}
			return err
		})
		return a, ok
	}
	host := &mortalStore{Store: x.db, left: 1000}
	host.after = func() {
		if _, ok := accepted(item.Event.ID); ok {
			host.left = 0
		}
	}
	_, _ = scan(host, "first", append([]extension.Observation{item}, others...)...) // more than one transaction publishes
	x.must(x.d.Route(item.Event.ID))
	work, _ := x.work("mine", "nothing")
	staged := func() (n int) {
		routingRead(t, x.f, func(tx storage.Tx) error {
			rows, err := tx.List("core.ingress."+runtime.Identity(source.Namespace), "stage/")
			n = len(rows)
			return err
		})
		return n
	}
	if staged() == 0 || len(x.holding(erasedWord)) == 0 {
		t.Fatal("the scan left nothing")
	}
	got, err := x.erase(work, false)
	x.must(err)
	if got.DoneAt.IsZero() {
		t.Fatalf("the erasure isn't done: %+v", got)
	}
	if left := x.holding(erasedWord); len(left) > 0 {
		t.Fatalf("the word is still in %v", left)
	}
	for _, id := range []string{"second", "third"} {
		if result, err := scan(x.db, id, append([]extension.Observation{item}, others...)...); err != nil || !result.Complete {
			t.Fatalf("the %s scan: %+v %v", id, result, err)
		}
		if left := x.holding(erasedWord); len(left) > 0 {
			t.Fatalf("the %s scan brought the word back to %v", id, left)
		}
	}
	if a, ok := accepted(item.Event.ID); !ok || a.Erased == nil {
		t.Fatalf("the Event: %+v", a)
	}
	changed := item
	changed.Version, changed.Event.ID, changed.Event.DeliveryID = "v2", "changed", "mine/v2"
	if _, err = scan(x.db, "fourth", changed); err != nil {
		t.Fatal(err)
	}
	if a, ok := accepted("changed"); !ok || a.Erased != nil || !strings.Contains(string(a.Event.Data.Data), erasedWord) {
		t.Fatalf("what the item says now wasn't taken in: %+v", a)
	}
}

// A refusal says why, and nothing has changed: Work that hasn't ended, an
// archive that can't erase, and an Event another Work holds too, which names
// that Work and is erased once asked for.
func TestEraseRefusesBeforeAnythingChanges(t *testing.T) {
	ctx := context.Background()
	x := newEraseFixture(t)
	work, _ := x.work("mine", erasedWord)
	other, _ := x.work("other", keptWord)
	open := seedSchedulerWork(t, x.f, "open")
	ledger := func(tx storage.Tx) error {
		_, err := tx.AppendAudit(domain.AuditRecord{Action: "erase", Outcome: domain.AuditOK})
		return err
	}
	state := func() (rows []string) {
		routingRead(t, x.f, func(tx storage.Tx) error {
			rows = nil
			works, err := tx.ListWorks()
			if err != nil {
				return err
			}
			for _, w := range works {
				b, _ := json.Marshal(w)
				rows = append(rows, string(b))
			}
			events, err := tx.Events(0, 0)
			if err != nil {
				return err
			}
			for _, e := range events {
				b, _ := json.Marshal(e)
				rows = append(rows, string(b))
			}
			audits, err := tx.AuditRecords(0, 0)
			rows = append(rows, fmt.Sprint(len(audits)))
			return err
		})
		return rows
	}
	refused := func(what string, id domain.ID, want func(error) bool) {
		t.Helper()
		before := state()
		if _, err := x.s.RequestErasure(ctx, id, eraser, false, ledger); !want(err) {
			t.Fatalf("%s: got %v", what, err)
		}
		if after := state(); !reflect.DeepEqual(after, before) {
			t.Fatalf("%s: the refusal changed something", what)
		}
		if works, err := x.s.PendingErasures(ctx); err != nil || len(works) > 0 {
			t.Fatalf("%s: the refusal left an erasure to do: %v %v", what, works, err)
		}
	}
	refused("open Work", open, func(err error) bool { return errors.Is(err, runtime.ErrWorkNotEnded) })
	refused("unknown Work", "missing", func(err error) bool { return errors.Is(err, storage.ErrNotFound) })
	able := x.archive
	x.archive = unerasing{able}
	x.restart()
	refused("an archive that can't erase", work, func(err error) bool {
		var archive *runtime.ErasureArchiveError
		return errors.As(err, &archive) && archive.Archive == "sqlite"
	})
	x.archive = able
	x.restart()

	// An Event one Work sent and the other was given.
	shared := routingEvent(x.f, "shared", nil)
	shared.WorkID, shared.Data = other, domain.Payload{Schema: "fixture.said.v1", Data: []byte(`{"text":"` + erasedWord + `"}`)}
	x.must(x.db.Transact(ctx, storage.Guard{Now: x.f.Clock.Now()}, func(tx storage.Tx) error {
		if _, _, err := tx.AcceptEvent(shared); err != nil {
			return err
		}
		return tx.MarkRouted(shared.ID, work, "attach")
	}))
	refused("an Event other Work holds", work, func(err error) bool {
		var with *runtime.ErasureSharedError
		return errors.As(err, &with) && slices.Equal(with.Works, []domain.ID{other}) && with.Events == 1
	})
	got, err := x.erase(work, true)
	if err != nil || got.DoneAt.IsZero() {
		t.Fatalf("erasing the shared Event too: %+v %v", got, err)
	}
	if left := x.holding(erasedWord); len(left) > 0 {
		t.Fatalf("the word is still in %v", left)
	}
	if len(x.holding(keptWord)) == 0 {
		t.Fatal("the other Work lost its own words")
	}
}

// An erasure that something holds up, or that a crash cut short, says what it
// waits for and is completed by a later pass over the same state.
func TestEraseIsFinishedByALaterPass(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name    string
		hold    func(*eraseFixture)
		release func(*eraseFixture)
		waiting []string
	}{
		{"a delete that fails", func(x *eraseFixture) { x.files.fail = errors.New("disk") }, func(x *eraseFixture) { x.files.fail = nil }, []string{runtime.ErasureContent}},
		{"a package that fails", func(x *eraseFixture) { x.refuses = errors.New("busy") }, func(x *eraseFixture) { x.refuses = nil }, []string{"package_failed:fixture"}},
		{"a backup", func(x *eraseFixture) {
			x.must(x.db.Transact(ctx, storage.Guard{Now: x.f.Clock.Now()}, func(tx storage.Tx) error {
				return runtime.HoldRetention(tx, "backup", x.f.Clock.Now().Add(time.Hour))
			}))
		}, func(x *eraseFixture) {
			x.must(x.db.Transact(ctx, storage.Guard{Now: x.f.Clock.Now()}, func(tx storage.Tx) error { return runtime.ReleaseRetention(tx, "backup") }))
		}, []string{runtime.ErasureContent}},
		{"a reader of an older state", func(x *eraseFixture) {
			x.host.Scrub = func(context.Context) error { return storage.ErrTransient }
		}, func(x *eraseFixture) { x.host.Scrub = x.db.Scrub }, []string{runtime.ErasureDatabase}},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := newEraseFixture(t)
			work, _ := x.work("mine", erasedWord)
			c.hold(x)
			x.restart()
			got, err := x.erase(work, false)
			if err != nil || !got.DoneAt.IsZero() || !slices.Equal(got.Waiting, c.waiting) {
				t.Fatalf("held up: %+v, %v, want waiting for %v", got, err, c.waiting)
			}
			c.release(x)
			x.restart()
			works, err := x.s.PendingErasures(ctx)
			if err != nil || !slices.Equal(works, []domain.ID{work}) {
				t.Fatalf("pending: %v, %v", works, err)
			}
			if got, err = x.s.Erase(ctx, work); err != nil || got.DoneAt.IsZero() {
				t.Fatalf("the later pass: %+v, %v", got, err)
			}
			if left := x.holding(erasedWord); len(left) > 0 {
				t.Fatalf("the word is still in %v", left)
			}
			if works, err = x.s.PendingErasures(ctx); err != nil || len(works) > 0 {
				t.Fatalf("still pending: %v, %v", works, err)
			}
		})
	}
	// Cut short anywhere: each run is stopped at one write later than the
	// last, and the next picks it up.
	t.Run("a crash at every write", func(t *testing.T) {
		x := newEraseFixture(t)
		work, _ := x.work("mine", erasedWord)
		if _, err := x.s.RequestErasure(ctx, work, eraser, false, nil); err != nil {
			t.Fatal(err)
		}
		for writes := 1; ; writes++ {
			if writes > 200 {
				t.Fatal("the erasure never ends")
			}
			store := &stoppingStore{Store: x.db, left: writes}
			options := x.d.Options
			options.EventArchive, options.Artifacts, options.Erasing = x.archive, x.files, x.host
			s, err := runtime.NewScheduler(store, x.f.Clock.Now, x.d.Router, options)
			x.must(err)
			got, err := s.Erase(ctx, work)
			if err == nil && !got.DoneAt.IsZero() {
				if writes < 5 {
					t.Fatalf("done after %d writes, so little was cut short", writes)
				}
				break
			}
			if !errors.Is(err, errStopped) {
				t.Fatalf("stopped at write %d: %+v %v", writes, got, err)
			}
		}
		if left := x.holding(erasedWord); len(left) > 0 {
			t.Fatalf("the word is still in %v", left)
		}
	})
}

var errStopped = errors.New("the daemon was killed")

// stoppingStore fails every transaction once left of them have committed.
type stoppingStore struct {
	*sqlite.Store
	left int
}

func (s *stoppingStore) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	if s.left == 0 {
		return errStopped
	}
	s.left--
	return s.Store.Transact(ctx, g, fn)
}

// Work whose process isn't known to have stopped waits for that, and a home
// saved over or dropped as the Work ended is still found and deleted.
func TestEraseWaitsForAnAttemptToStopAndFindsItsHomes(t *testing.T) {
	ctx := context.Background()
	store := &dirArtifacts{dir: t.TempDir()}
	var ref domain.ArtifactRef
	f, s := homeScheduler(t, true, func(ctx context.Context) (*domain.ArtifactRef, error) {
		w, _ := store.Create(ctx, "x")
		_, _ = w.Write([]byte(erasedWord))
		saved, err := w.Commit(ctx)
		ref = saved
		return &saved, err
	})
	work := seedSchedulerWork(t, f, "home")
	for i := range 2 {
		a, err := s.Start(ctx, work)
		if err != nil {
			t.Fatal(err)
		}
		result, err := s.Await(ctx, a)
		if err != nil {
			t.Fatal(err)
		}
		if err = s.Complete(ctx, a.Lease, result); err != nil {
			t.Fatal(err)
		}
		again := fmt.Sprint("again-", i)
		requireAccept(t, f, again, &domain.CorrelationKey{Source: "fixture/account", ExternalID: "home"})
		requireRoute(t, f.Driver, domain.ID(again))
	}
	a, err := s.Start(ctx, work)
	if err == nil {
		err = s.Cancel(ctx, work)
	}
	if err != nil {
		t.Fatal(err)
	}
	if ref.ID != "artifact-2" {
		t.Fatalf("the last home saved is %+v, want the second", ref)
	}
	executor := &schedulerExecutor{}
	o := schedulerDefaultOptions(f, executor)
	o.Artifacts = store
	s = newTestScheduler(t, f, o)
	if _, err = s.RequestErasure(ctx, work, eraser, false, nil); err != nil {
		t.Fatal(err)
	}
	got, err := s.Erase(ctx, work)
	if err != nil || !got.DoneAt.IsZero() || !slices.Equal(got.Waiting, []string{runtime.ErasureAttempt}) {
		t.Fatalf("with a process still there: %+v %v", got, err)
	}
	if err = s.ConfirmStopped(ctx, a.Lease.ExecutionID, a.Lease.Epoch); err != nil {
		t.Fatal(err)
	}
	if got, err = s.Erase(ctx, work); err != nil || got.DoneAt.IsZero() {
		t.Fatalf("once it stopped: %+v %v", got, err)
	}
	if left, _ := os.ReadDir(store.dir); len(left) > 0 {
		t.Fatalf("%d saved homes are left", len(left))
	}
}
