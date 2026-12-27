package github

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/protocol"
)

// A GitHub that never answers costs the probe less than a setup session's 20
// seconds, so the session hears that it couldn't be reached rather than a
// timeout. The time is shared, so that the next entry is still asked, and
// languages that never come don't lose the names.
func TestRepositoryProbeBoundsItsTime(t *testing.T) {
	x := New()
	var given []time.Duration
	add := func(scope string, answer map[string]string) {
		settings, err := ParseExtension([]byte(`{"namespace":"github/`+scope+`","scope":"`+scope+`","repo":"octo/widgets"}`), nil)
		if err != nil {
			t.Fatal(err)
		}
		client, err := NewClient(ConnectionConfig{APIURL: "https://api.github.com"}, func(context.Context, string) (string, error) { return "tok", nil },
			ClientOptions{HTTP: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				deadline, ok := r.Context().Deadline()
				if !ok {
					t.Errorf("%s has no deadline", r.URL.Path)
				}
				given = append(given, time.Until(deadline))
				body, ok := answer[strings.TrimPrefix(r.URL.Path, "/repos/octo/widgets")]
				if !ok {
					return nil, context.DeadlineExceeded // as once the time is up
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})}})
		if err != nil {
			t.Fatal(err)
		}
		x.own.entries["github/"+scope] = &entry{name: "github/" + scope + "/w", connection: scope, client: client, ingress: NewIngress(settings, client, x.now, IngressOptions{})}
		x.entries = append(x.entries, protocol.ConfigEntry{ScopeID: scope, Type: Type, Name: "w", Config: json.RawMessage(`{"namespace":"github/` + scope + `","scope":"` + scope + `","repo":"octo/widgets"}`)})
	}
	args := map[string]string{"repo": "octo/widgets"}

	add("a", nil)
	if _, err := x.probeRepository(context.Background(), args); err == nil || !strings.Contains(err.Error(), "couldn't be reached") {
		t.Fatalf("a GitHub that never answers: %v", err)
	}
	if len(given) != 1 || given[0] > 15*time.Second {
		t.Fatalf("one entry was given %v, want at most 15s once", given)
	}

	given = nil
	add("b", map[string]string{"": `{"default_branch":"trunk"}`, "/git/trees/HEAD": `{"tree":[{"path":"go.mod","type":"blob"}]}`})
	res, err := x.probeRepository(context.Background(), args)
	got, _ := json.Marshal(res.Output)
	if err != nil || !strings.Contains(string(got), `"default_branch":"trunk","languages":null,"languages_error":"GitHub`) || !strings.Contains(string(got), `"files":["go.mod"]`) {
		t.Fatalf("languages that never come: %s %v", got, err)
	}
	if len(given) != 4 || given[0] > 7500*time.Millisecond {
		t.Fatalf("two entries were given %v, want at most half of 15s for the first", given)
	}

	// The caller's own end is the caller's, not GitHub's.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := x.probeRepository(ctx, args); err != context.Canceled {
		t.Fatalf("a cancelled run: %v", err)
	}
}
