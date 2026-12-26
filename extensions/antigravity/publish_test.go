package antigravity_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/antigravity"
	"github.com/open-conduit/open-conduit/storage"
)

// faultyArtifacts is a store that fails while down is above zero, once for
// each count, after calling failed.
type faultyArtifacts struct {
	*memoryArtifacts
	down   atomic.Int64
	failed func()
}

func (s *faultyArtifacts) Create(ctx context.Context, media string) (storage.ArtifactWriter, error) {
	if s.down.Load() > 0 {
		s.down.Add(-1)
		if s.failed != nil {
			s.failed()
		}
		return nil, errors.New("s3 refused the call: SlowDown (503)")
	}
	return s.memoryArtifacts.Create(ctx, media)
}

// #1177: a turn whose output is cut off while it is published records
// nothing, and one whose store stays down says what is missing. Either way a
// later recovery publishes what is still there.
func TestTurnOutputPublishedLater(t *testing.T) {
	t.Parallel()
	for _, cut := range []bool{true, false} {
		f := newFixture(t)
		art := &faultyArtifacts{memoryArtifacts: f.art}
		art.down.Store(1000)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if cut {
			art.failed = cancel
		}
		executor := func() *antigravity.Executor {
			return f.executorWith(func(o *antigravity.Options) {
				o.Artifacts, o.PublishRetry = art, storage.RetryPolicy{Attempts: 2}
			})
		}
		var saved domain.Payload
		r := request("work-p", "exec-p", f.config(nil, nil))
		r.PersistRecovery = func(p domain.Payload) error { saved = p; return nil }
		handle, err := executor().Run(context.Background(), r)
		if err != nil {
			t.Fatal(err)
		}
		res, err := handle.Wait(ctx)
		if cut {
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("a cut-off wait gave %+v, %v", res, err)
			}
		} else if err != nil || data(t, res).Status != "review" || res.OutputError != "the activity, the transcript, the conversation could not be stored: the artifact store failed" {
			t.Fatalf("%v, outcome %+v, output error %q", err, res.Outcome, res.OutputError)
		}
		art.down.Store(0)
		again, err := executor().Recover(context.Background(), r, saved)
		if err != nil {
			t.Fatal(err)
		}
		if res, err = again.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
		d := data(t, res)
		if d.Status != "review" || res.OutputError != "" || len(res.Artifacts) != 3 || !strings.Contains(string(f.art.data[d.Transcript]), `"event":"result"`) {
			t.Fatalf("recovered result %+v, data %s", res, res.Outcome.Data.Data)
		}
	}
}

// failedFollowUp runs a turn whose follow-up on an injected Event fails.
func failedFollowUp(t *testing.T, f *fixture, env map[string]string) (extension.RunRequest, extension.Result) {
	t.Helper()
	barrier := filepath.Join(f.fake, "go")
	env["FAKE_BARRIER"] = barrier
	e := f.executor()
	r := request("work-k", "exec-k1", f.config(nil, env), domain.Event{ID: "first", Type: "github.comment.human", Data: domain.Payload{Data: json.RawMessage(`{"author":"alice","body":"please fix"}`)}})
	handle, err := e.Run(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if err := waitFile(filepath.Join(f.fake, "started-1")); err != nil {
		t.Fatal(err)
	}
	more := domain.Event{ID: "more", Type: "github.comment.human", Data: domain.Payload{Data: json.RawMessage(`{"author":"bob","body":"also the footer"}`)}}
	if err := e.Inject(context.Background(), "exec-k1", more); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(barrier, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := handle.Wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome.Kind != domain.OutcomeFailed {
		t.Fatalf("the follow-up didn't fail: %+v", res.Outcome)
	}
	return r, res
}

// #1177, #1409: what a turn took in before it failed, what it was started
// with included, is core's no longer, so a new thread is shown it again, until
// a turn ends.
func TestNewThreadIsShownWhatAFailedTurnTookIn(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	home := filepath.Join(f.fake, "home")
	if err := os.WriteFile(filepath.Join(f.fake, "context"), []byte("250000"), 0o600); err != nil {
		t.Fatal(err)
	}
	r, res := failedFollowUp(t, f, map[string]string{"HOME": home, "FAKE_RESUMED_DIES": "saved"})
	if !slices.Equal(res.ConsumedInputs, []domain.ID{"first", "more"}) {
		t.Fatalf("consumed %v, want both messages", res.ConsumedInputs)
	}
	lose := func() {
		t.Helper()
		if err := os.RemoveAll(home); err != nil {
			t.Fatal(err)
		}
	}
	lose()
	r.Context.Config = f.config(nil, map[string]string{"HOME": home})
	r.Execution.ID, r.Execution.Attempt = "exec-k2", 2
	r.Inputs = []domain.Event{{ID: "due", Type: extension.TypeRetryDue, Source: extension.RetrySource}}
	run(t, f.executor(), r)
	if in := f.read("stdin-3"); resumes(f.read("call-3")) != "" || strings.Count(in, "also the footer") != 1 || strings.Count(in, "please fix") != 1 {
		t.Fatalf("the new thread's prompt:\n%s", in)
	}
	lose()
	r.Execution.ID, r.Execution.Attempt = "exec-k3", 3
	run(t, f.executor(), r)
	if in := f.read("stdin-4"); strings.Contains(in, "also the footer") {
		t.Fatalf("shown again after a turn ended:\n%s", in)
	}
}

// #1177, #1572: a CLI that fails before its turn starts, or before it has saved
// the message of one that did, has not taken the message in, so it stays core's to present. The turn before it has taken in
// what it was started with.
func TestUnsavedFollowUpConsumesNothing(t *testing.T) {
	t.Parallel()
	for _, when := range []string{"early", "started"} {
		t.Run(when, func(t *testing.T) {
			f := newFixture(t)
			if _, res := failedFollowUp(t, f, map[string]string{"HOME": filepath.Join(f.fake, "home"), "FAKE_RESUMED_DIES": when}); !slices.Equal(res.ConsumedInputs, []domain.ID{"first"}) {
				t.Fatalf("consumed %v, want nothing by a turn that never had it", res.ConsumedInputs)
			}
		})
	}
}
