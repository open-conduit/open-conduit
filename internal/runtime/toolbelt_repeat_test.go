package runtime

import (
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// A call is made again across an upgrade, so its hash must be the one the
// daemon before made: a change here refuses the retry as another request. The
// value is 8.0.1's.
func TestRequestHashOutlivesAnUpgrade(t *testing.T) {
	at := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	c := extension.ToolCall{Operation: "github.wait", ScopeID: "eng", WorkID: "w", ExecutionID: "x",
		Wait:  &extension.WaitRequest{Match: domain.EventMatch{Types: []string{"a.b"}}, Timeout: &at},
		Input: domain.Payload{Schema: "s.v1", Data: []byte(`{"until":"5m"}`)}}
	const want = "5624d2e993306bd45d11d945a516c4e834c63c7f1f1316037c5b76160bae31de"
	if got := requestHash(c); got != want {
		t.Fatalf("hash %s, want %s", got, want)
	}
	c.Retry = true
	if got := requestHash(c); got != want {
		t.Fatalf("a retry's hash is %s, want the first try's %s", got, want)
	}
}
