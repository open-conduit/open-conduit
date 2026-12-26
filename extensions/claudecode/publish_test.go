package claudecode_test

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
	"github.com/open-conduit/open-conduit/extensions/claudecode"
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
// nothing, and one whose store stays down says what is missing. Either way
// the output is still there for a later recovery to publish, and the turn is
// applied to the Work's continuity once.
func TestTurnOutputPublishedLater(t *testing.T) {
	for _, cut := range []bool{true, false} {
		h := newHarness(t)
		h.mode("review")
		art := &faultyArtifacts{memoryArtifacts: h.art}
		art.down.Store(1000)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if cut {
			art.failed = cancel
		}
		with := func(o *claudecode.Options) {
			o.Artifacts, o.PublishRetry = art, storage.RetryPolicy{Attempts: 2}
		}
		r, saved := h.request("work/p", "exec-p", 1, nil)
		handle, err := h.executorWith(with).Run(context.Background(), r)
		if err != nil {
			t.Fatal(err)
		}
		res, err := handle.Wait(ctx)
		if cut {
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("a cut-off wait gave %+v, %v", res, err)
			}
		} else if err != nil || dataOf(t, res).Status != "review" || res.OutputError != "the activity, the transcript could not be stored: the artifact store failed" {
			t.Fatalf("%v, outcome %+v, output error %q", err, res.Outcome, res.OutputError)
		}
		art.down.Store(0)
		again, err := h.executorWith(with).Recover(context.Background(), r, *saved)
		if err != nil {
			t.Fatal(err)
		}
		res = h.wait(again)
		d := dataOf(t, res)
		if d.Status != "review" || res.OutputError != "" || strings.Contains(string(res.Outcome.Data.Data), "artifact_error") || len(res.Artifacts) != 2 || res.Artifacts[1].ID != d.Transcript || !strings.Contains(string(h.art.data[d.Transcript]), `"type":"result"`) {
			t.Fatalf("recovered result %+v, data %s", res, res.Outcome.Data.Data)
		}
		if turns := h.store.record(t, "work/p")["turns"]; turns != float64(1) {
			t.Fatalf("%v turns recorded, want 1", turns)
		}
	}
}

// #1177, #1409: what a turn took in before it failed, what it was started
// with included, is core's no longer. A session the next attempt starts afresh
// is shown it again, until a turn ends; one it resumes has it already.
func TestFreshSessionIsShownWhatAFailedTurnTookIn(t *testing.T) {
	h := newHarness(t)
	h.mode("review")
	e := h.executor()
	cfg := map[string]any{}
	first, _ := h.request("work/k", "exec-k1", 1, cfg)
	h.run(e, first)

	// The session is lost along with the turn that took the message in.
	h.mode("error")
	_ = os.Remove(filepath.Join(h.fake, "started"))
	r, _ := h.request("work/k", "exec-k2", 1, map[string]any{"env": map[string]string{"FAKE_DIR": h.fake, "FAKE_MESSAGES": "2"}})
	handle, err := e.Run(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the turn started", func() bool { _, err := os.Stat(filepath.Join(h.fake, "started")); return err == nil })
	more := domain.Event{ID: "ev-more", Type: "github.comment.human", Data: domain.Payload{Data: json.RawMessage(`{"author":"bob","body":"also the footer"}`)}}
	if err := e.Inject(context.Background(), "exec-k2", more); err != nil {
		t.Fatal(err)
	}
	if res := h.wait(handle); res.Outcome.Kind != domain.OutcomeFailed || !slices.Equal(res.ConsumedInputs, []domain.ID{"ev-exec-k2", "ev-more"}) {
		t.Fatalf("the failed turn: %+v, consumed %v", res.Outcome, res.ConsumedInputs)
	}

	h.mode("review")
	last := func(execution string) string {
		t.Helper()
		retry, _ := h.request("work/k", execution, 1, cfg, domain.Event{ID: domain.ID("due-" + execution), Type: extension.TypeRetryDue, Source: extension.RetrySource})
		retry.Execution.Attempt = 2
		h.run(e, retry)
		p := h.prompts()
		return p[len(p)-1]
	}
	keep := h.store.record(t, "work/k")
	if p := last("exec-k3"); strings.Contains(p, "also the footer") || strings.Contains(p, "please fix") {
		t.Fatalf("a resumed session was told twice: %q", p)
	}
	h.store.edit(t, "work/k", func(m map[string]any) {
		clear(m)
		for k, v := range keep {
			m[k] = v
		}
	})
	if err := os.RemoveAll(filepath.Join(h.config, "projects")); err != nil {
		t.Fatal(err)
	}
	if p := last("exec-k4"); !strings.Contains(p, "handoff") || strings.Count(p, "also the footer") != 1 || strings.Count(p, "please fix") != 1 {
		t.Fatalf("the fresh session's prompt: %q", p)
	}
	if err := os.RemoveAll(filepath.Join(h.config, "projects")); err != nil {
		t.Fatal(err)
	}
	if p := last("exec-k5"); strings.Contains(p, "also the footer") {
		t.Fatalf("shown again after a turn ended: %q", p)
	}
}

var _ extension.IntakeExecutor = (*claudecode.Executor)(nil)
