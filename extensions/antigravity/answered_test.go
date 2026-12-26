package antigravity_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// cutOffReply is a reply the provider cut off and the CLI's note of the try
// that failed.
const cutOffReply = `step '"step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"I will"'
step '"step_index":1,"state":"ERROR","step_type":"agent_response"'
step '"step_index":2,"state":"DONE","step_type":"error_message"'
`

// TestAnswered: the host hears once that the provider has answered, while the
// turn goes on, whether the model called a tool or finished a reply. A command
// that met another service's 503 is no outage of it.
func TestAnswered(t *testing.T) {
	t.Parallel()
	for name, says := range map[string]string{
		"a tool":  `step '"step_index":3,"state":"DONE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","output":"curl: (22) The requested URL returned error: 503"}'`,
		"a reply": `step '"step_index":3,"state":"DONE","step_type":"agent_response","text_delta":"looking"'`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			barrier := filepath.Join(f.fake, "go")
			f.set("says", cutOffReply+says+"\n")
			r := request("work-a", "exec-a", f.config(nil, map[string]string{"FAKE_BARRIER": barrier}))
			answered := make(chan struct{}, 4)
			r.Answered = func() { answered <- struct{}{} }
			h, err := f.executor().Run(context.Background(), r)
			if err != nil {
				t.Fatal(err)
			}
			type ended struct {
				res extension.Result
				err error
			}
			done := make(chan ended, 1)
			go func() {
				res, err := h.Wait(context.Background())
				done <- ended{res, err}
			}()
			select {
			case <-answered:
			case got := <-done:
				t.Fatalf("the turn ended first: %+v (%v)", got.res.Outcome, got.err)
			case <-time.After(20 * time.Second):
				t.Fatal("the host never heard")
			}
			if err = os.WriteFile(barrier, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if got := <-done; got.err != nil || got.res.Outcome.Kind != domain.OutcomeHandoff || got.res.Outage != nil {
				t.Fatalf("%+v outage %+v (%v)", got.res.Outcome, got.res.Outage, got.err)
			}
			if len(answered) != 0 {
				t.Fatal("it said so again")
			}
		})
	}
}

// TestAnOutageIsNoAnswer: a reply that was cut off and the CLI's own notes of
// the tries that failed don't tell the host that the provider is back.
func TestAnOutageIsNoAnswer(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set("says", cutOffReply+"sleep 0.3\n")
	r := request("work-n", "exec-n", f.config(nil, map[string]string{"FAKE_FAIL": awayText}))
	r.Answered = func() { t.Error("it said the provider answered") }
	res := run(t, f.executor(), r)
	if res.Outcome.Kind != domain.OutcomeFailed || data(t, res).Reason != "provider_unavailable" || res.Outage == nil {
		t.Fatalf("%+v outage %+v", res.Outcome, res.Outage)
	}
}

// TestAnOutageNamesTheProvider: what the hold says it waits for is Google's for
// a sign-in, and the endpoint's for a key, which a binding can send elsewhere.
func TestAnOutageNamesTheProvider(t *testing.T) {
	t.Parallel()
	for want, env := range map[string]map[string]string{
		"Google":             {"GOOGLE_GEMINI_BASE_URL": "https://gemini.example.com"},
		"Google Gemini":      {"GEMINI_API_KEY": "key-1"},
		"gemini.example.com": {"GEMINI_API_KEY": "key-1", "GOOGLE_GEMINI_BASE_URL": "https://gemini.example.com/"},
	} {
		t.Run(want, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			env["FAKE_FAIL"] = awayText
			res := run(t, f.executor(), request("work-w", "exec-w", f.config(nil, env)))
			if res.Outage == nil || res.Outage.Service != want {
				t.Fatalf("outage %+v, want %s's", res.Outage, want)
			}
		})
	}
}
