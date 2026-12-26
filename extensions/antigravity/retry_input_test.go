package antigravity_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/antigravity"
)

// TestRetryIsShownWhatAFailedTurnWasGiven (#1409): however a turn fails, the
// prompts that reach the retry's conversation have its input: once from core
// when the CLI never saved it, once from the conversation when it did, and once
// from the Work's record when that conversation is gone. One the CLI saved
// nothing in isn't resumed.
func TestRetryIsShownWhatAFailedTurnWasGiven(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		config map[string]any
		env    map[string]string
		// took says the CLI saved the turn's message, and lost that its conversation
		// is gone before the retry.
		took, lost bool
	}{
		{name: "the workspace isn't there", config: map[string]any{"dir": "/no/such/dir"}},
		{name: "the CLI isn't installed", config: map[string]any{"binary": "/no/such/agy"}},
		{name: "the CLI dies before it has a conversation", env: map[string]string{"FAKE_DIES": "early"}},
		{name: "the CLI dies as it begins the turn", env: map[string]string{"FAKE_DIES": "started"}},
		{name: "the CLI saved the message and died", env: map[string]string{"FAKE_DIES": "saved"}, took: true},
		{name: "the CLI began the turn and was refused", env: map[string]string{"FAKE_FAIL": "stream closed"}, took: true},
		{name: "the CLI began the turn and its conversation is gone", env: map[string]string{"FAKE_FAIL": "stream closed"}, took: true, lost: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			home := filepath.Join(f.fake, "home")
			env := map[string]string{"HOME": home}
			ok := f.config(nil, env)
			for k, v := range c.env {
				env[k] = v
			}
			asked := domain.Event{ID: "asked", Type: "github.comment.human", Data: domain.Payload{Data: json.RawMessage(`{"author":"alice","body":"please fix"}`)}}
			first, retry := request("work-r", "exec-r1", f.config(c.config, env), asked), request("work-r", "exec-r2", ok)
			retry.Execution.Attempt = 2
			runs := 0
			prompts := func() (all []string) {
				names, _ := filepath.Glob(filepath.Join(f.fake, "stdin-*"))
				for _, name := range names {
					b, err := os.ReadFile(name)
					if err != nil {
						t.Fatal(err)
					}
					all = append(all, string(b))
				}
				return all
			}
			conformance.RunRetryInput(t, conformance.RetryInputFixture{First: first, Retry: retry,
				Executor: func() extension.Executor {
					if runs++; runs == 2 && c.lost {
						if err := os.RemoveAll(home); err != nil {
							t.Fatal(err)
						}
					}
					return f.executor()
				},
				Shown: func(domain.Event) (int, error) {
					// Each conversation has what was saved in it, not what the CLI was told.
					all := prompts()
					if c.lost || c.env["FAKE_DIES"] != "" && !c.took {
						all = all[1:]
					}
					n := strings.Count(strings.Join(all, "\n"), "please fix")
					if n > 1 {
						t.Errorf("the retry's conversation was shown the message %d times: %q", n, all)
					}
					return n, nil
				}})
			calls, _ := filepath.Glob(filepath.Join(f.fake, "call-*"))
			last := "call-" + strconv.Itoa(len(calls))
			if resumed := resumes(f.read(last)) != ""; resumed != (c.took && !c.lost) {
				t.Errorf("the retry resumed: %t\n%s", resumed, f.read(last))
			}
		})
	}
}

// TestRunAgainIsToldInWords (#1725): an agent whose Work people ran again reads
// why in their words, once, or nothing of it beside the task. The first run
// failed before the CLI was there to answer.
func TestRunAgainIsToldInWords(t *testing.T) {
	t.Parallel()
	again := func(id, reason string) domain.Event {
		return domain.Event{ID: domain.ID(id), Type: extension.TypeManualRetry, Source: extension.ManualSource, Data: domain.Payload{Schema: "core.manual.retry.v1", Data: []byte(`{"reason":"` + reason + `","expected_revision":7}`)}}
	}
	f := newFixture(t)
	e := f.executor()
	asked := domain.Event{ID: "asked", Type: "github.comment.human", Data: domain.Payload{Data: json.RawMessage(`{"author":"alice","body":"please fix"}`)}}
	if res := run(t, e, request("work-r", "exec-r1", f.config(map[string]any{"binary": "/no/such/agy"}, nil), asked)); res.Outcome.Kind != domain.OutcomeFailed {
		t.Fatalf("the first run: %+v", res.Outcome)
	}
	turns := 0
	turn := func(execution string, inputs ...domain.Event) string {
		t.Helper()
		run(t, e, request("work-r", execution, f.config(nil, nil), inputs...))
		turns++
		got := strings.TrimSpace(f.read("stdin-" + strconv.Itoa(turns)))
		if strings.Contains(got, "core.manual") || strings.Contains(got, "expected_revision") {
			t.Errorf("%s was handed the raw event:\n%s", execution, got)
		}
		return got
	}
	if got, want := turn("exec-r2", asked, again("a1", ""), again("a2", "")), antigravity.RenderEvents([]domain.Event{asked}); !strings.HasSuffix(got, "## Already waiting\n\n"+want) {
		t.Errorf("a run again with no reason:\n%s", got)
	}
	if got := turn("exec-r3", again("a3", "")); !strings.HasSuffix(got, "## Since your last turn\n\n"+extension.RanAgain) {
		t.Errorf("a run again with nothing else to say:\n%s", got)
	}
	if got := turn("exec-r4", again("a4", "the key works now"), again("a5", "the key works now")); strings.Count(got, "Someone ran this again") != 1 || strings.Count(got, "> the key works now") != 1 {
		t.Errorf("a run again with a reason:\n%s", got)
	}
}

// TestAutomaticRetryIsToldInWords (#1757): an agent whose Work the host tried
// again by itself reads no more of it than one sentence, and that only when it
// has no other input. What it is told of the turn before stays: that it was cut
// off, or that it reached its time limit.
func TestAutomaticRetryIsToldInWords(t *testing.T) {
	t.Parallel()
	due := func(id string) domain.Event {
		return domain.Event{ID: domain.ID(id), Type: extension.TypeRetryDue, Source: extension.RetrySource, Data: domain.Payload{Schema: "core.retry.due.v1", Data: []byte(`{"WorkID":"work-r","FailedExecutionID":"exec-failed"}`)}}
	}
	f := newFixture(t)
	env := map[string]string{"HOME": filepath.Join(f.fake, "home")}
	ok := f.config(nil, env)
	env["FAKE_FAIL"] = "stream closed"
	fails := f.config(nil, env)
	e := f.executor()
	asked := domain.Event{ID: "asked", Type: "github.comment.human", Data: domain.Payload{Data: json.RawMessage(`{"author":"alice","body":"please fix"}`)}}
	if res := run(t, e, request("work-r", "exec-r1", f.config(map[string]any{"binary": "/no/such/agy"}, nil), asked)); res.Outcome.Kind != domain.OutcomeFailed {
		t.Fatalf("the first run: %+v", res.Outcome)
	}
	turns := 0
	turn := func(execution string, config domain.Payload, inputs ...domain.Event) string {
		t.Helper()
		run(t, e, request("work-r", execution, config, inputs...))
		turns++
		got := strings.TrimSpace(f.read("stdin-" + strconv.Itoa(turns)))
		if strings.Contains(got, "core.retry") || strings.Contains(got, "FailedExecutionID") || strings.Contains(got, "exec-failed") {
			t.Errorf("%s was handed the raw event:\n%s", execution, got)
		}
		return got
	}
	const cutOff = "## Your last turn was cut off"
	if got, want := turn("exec-r2", fails, asked, due("d1")), antigravity.RenderEvents([]domain.Event{asked}); !strings.HasSuffix(got, "## Already waiting\n\n"+want) {
		t.Errorf("a retry of a turn that never began:\n%s", got)
	}
	if got := turn("exec-r3", ok, due("d2")); !strings.Contains(got, cutOff) || !strings.HasSuffix(got, "## Since your last turn\n\n"+extension.TriedAgain) {
		t.Errorf("a retry of a turn that was cut off:\n%s", got)
	}
	if got := turn("exec-r4", ok, due("d3")); strings.Contains(got, cutOff) || !strings.HasSuffix(got, "## Since your last turn\n\n"+extension.TriedAgain) {
		t.Errorf("a retry with nothing else to say:\n%s", got)
	}
	limit := domain.Event{ID: "limit", Type: domain.TypeExecutionTimeout, Data: domain.Payload{Data: []byte(`{"TimeoutSeconds":3600}`)}}
	if got, want := turn("exec-r5", ok, limit, due("d4")), antigravity.RenderEvents([]domain.Event{limit}); !strings.Contains(want, "time limit of 1 hour") || !strings.HasSuffix(got, "## Since your last turn\n\n"+want) {
		t.Errorf("a retry after a turn that reached its time limit:\n%s", got)
	}
}

// TestResumedTurnThatDiesUnsavedIsToldAgain (#1572): a turn on the Work's own
// conversation that dies before the CLI has saved its message took nothing in,
// though the CLI said that it started, and the conversation is still the Work's
// to resume.
func TestResumedTurnThatDiesUnsavedIsToldAgain(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	env := map[string]string{"HOME": filepath.Join(f.fake, "home")}
	ok := f.config(nil, env)
	env["FAKE_RESUMED_DIES"] = "started"
	dies := f.config(nil, env)
	asked := domain.Event{ID: "asked", Type: "github.comment.human", Data: domain.Payload{Data: json.RawMessage(`{"author":"alice","body":"please \"fix\"\nthe header"}`)}}
	e := f.executor()
	run(t, e, request("work-r", "exec-r1", ok))
	if res := run(t, e, request("work-r", "exec-r2", dies, asked)); res.Outcome.Kind != domain.OutcomeFailed || len(res.ConsumedInputs) != 0 {
		t.Fatalf("a turn that never had its message: %+v, consumed %v", res.Outcome, res.ConsumedInputs)
	}
	env["FAKE_RESUMED_DIES"] = "saved"
	if res := run(t, e, request("work-r", "exec-r3", f.config(nil, env), asked)); res.Outcome.Kind != domain.OutcomeFailed || len(res.ConsumedInputs) != 1 {
		t.Fatalf("a turn whose message the CLI saved: %+v, consumed %v", res.Outcome, res.ConsumedInputs)
	}
	run(t, e, request("work-r", "exec-r4", ok))
	// Only the last is sent back to a message its conversation has unanswered.
	for n, cut := range map[string]bool{"2": false, "3": false, "4": true} {
		if resumes(f.read("call-"+n)) == "" {
			t.Fatalf("turn %s left the Work's conversation:\n%s", n, f.read("call-"+n))
		}
		if in := f.read("stdin-" + n); strings.Contains(in, "## Your last turn was cut off") != cut {
			t.Fatalf("turn %s was told that the one before it was cut off: %t\n%s", n, !cut, in)
		}
	}
}
