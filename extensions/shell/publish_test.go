package shell_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/shell"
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

func faulty(down int64) *faultyArtifacts {
	s := &faultyArtifacts{memoryArtifacts: &memoryArtifacts{data: map[string][]byte{}}}
	s.down.Store(down)
	return s
}

func publishing(t *testing.T, dir string, art storage.Artifacts) *shell.Executor {
	t.Helper()
	e, err := shell.New(shell.Options{StateDir: dir, Artifacts: art, PublishRetry: storage.RetryPolicy{Attempts: 3}, Environ: func() []string { return nil }, Grace: 300 * time.Millisecond, PollInterval: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

const writesOutput = `{"command":"echo logged; echo kept > \"$OS_OUTPUT_DIR/a.txt\""}`

func whole(t *testing.T, art *faultyArtifacts, res extension.Result) {
	t.Helper()
	f := data(t, res)
	if res.Outcome.Kind != domain.OutcomeCompleted || res.OutputError != "" || len(res.Artifacts) != 2 || art.content(f.Log) != "logged\n" || art.content(f.Outputs["a.txt"]) != "kept\n" {
		t.Fatalf("result %+v, data %s", res, res.Outcome.Data.Data)
	}
	if res.Artifacts[0].ID != f.Log {
		t.Fatalf("the log isn't first: %+v", res.Artifacts)
	}
}

// #1177: a fault of the artifact store that passes costs a run nothing.
func TestOutputOutlastsAPassingFault(t *testing.T) {
	art := faulty(2)
	r, _ := request("exec-fault", 1, writesOutput)
	whole(t, art, run(t, publishing(t, stateDir(t), art), r))
}

// #1177: a daemon that stops while a run's output is being published records
// nothing, and the next one publishes it all.
func TestCutOffPublishingIsFinishedLater(t *testing.T) {
	dir, art := stateDir(t), faulty(1000)
	ctx, cancel := context.WithCancel(context.Background())
	art.failed = cancel
	r, saved := request("exec-cut", 1, writesOutput)
	h, err := publishing(t, dir, art).Run(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if res, err := h.Wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cut-off wait gave %+v, %v", res, err)
	}
	art.down.Store(0)
	whole(t, art, recovered(t, publishing(t, dir, art), r, saved))
}

func recovered(t *testing.T, e *shell.Executor, r extension.RunRequest, saved *domain.Payload) extension.Result {
	t.Helper()
	h, err := e.Recover(context.Background(), r, *saved)
	if err != nil {
		t.Fatal(err)
	}
	res, err := h.Wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// #1177: a store that stays down doesn't lose the outcome; the result says
// what is missing, and a later recovery adds what the store then takes.
func TestLostOutputIsNamedAndPublishedLater(t *testing.T) {
	dir, art := stateDir(t), faulty(1000)
	r, saved := request("exec-down", 1, writesOutput)
	res := run(t, publishing(t, dir, art), r)
	if res.Outcome.Kind != domain.OutcomeCompleted || res.OutputError != "the log, a.txt could not be stored: the artifact store failed" {
		t.Fatalf("outcome %+v, output error %q", res.Outcome, res.OutputError)
	}
	// Still down: the same result.
	if again := recovered(t, publishing(t, dir, art), r, saved); !reflect.DeepEqual(again, res) {
		t.Fatalf("a recovery with nothing more to add changed the result:\n%+v\n%+v", res, again)
	}
	// It takes one of the two, then the other.
	art.down.Store(3)
	part := recovered(t, publishing(t, dir, art), r, saved)
	if len(part.Artifacts) != 1 || !strings.HasPrefix(part.OutputError, "the log could not") {
		t.Fatalf("part published: %+v, %q", part.Artifacts, part.OutputError)
	}
	first := data(t, part).Outputs["a.txt"]
	res = recovered(t, publishing(t, dir, art), r, saved)
	whole(t, art, res)
	if data(t, res).Outputs["a.txt"] != first {
		t.Fatal("an output already stored was stored again")
	}
	if again := recovered(t, publishing(t, dir, art), r, saved); !reflect.DeepEqual(again, res) {
		t.Fatal("a whole result changed")
	}
}

// A segment that never started a process has a log too (its workspace's
// setup): cut off while it is published, it is finished later as it ended.
func TestCutOffPresetIsFinishedLater(t *testing.T) {
	dir, art := stateDir(t), faulty(1000)
	ctx, cancel := context.WithCancel(context.Background())
	art.failed = cancel
	r, saved := request("exec-preset", 1, `{"command":"true"}`)
	r.Context.Resources = failingSetup{}
	if _, err := publishing(t, dir, art).Run(ctx, r); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cut-off launch: %v", err)
	}
	art.down.Store(0)
	res := recovered(t, publishing(t, dir, art), r, saved)
	if f := data(t, res); f.Reason != "workspace_setup_failed" || art.content(f.Log) != "npm ERR!\n" {
		t.Fatalf("result %+v, log %q", res.Outcome, art.content(f.Log))
	}
}

type failingSetup struct{ extension.ResourceBroker }

func (failingSetup) Acquire(_ context.Context, r extension.ResourceRequest) (extension.Resource, error) {
	_, _ = r.Log.Write([]byte("npm ERR!\n"))
	return extension.Resource{}, extension.ErrResourceSetup
}
