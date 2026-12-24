package runview

import (
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/open-conduit/open-conduit/client"
)

// TestWorkLabel checks what names a Work: its source's annotation, else a
// correlation key other than its lineage, else the title its context
// gives, else its ID.
func TestWorkLabel(t *testing.T) {
	titled := &client.Payload{Schema: "operator.task.v1", Data: []byte(`{"title":" Check the build ","body":"Run it."}`)}
	for _, c := range []struct {
		name string
		w    client.Work
		want string
	}{
		{"annotation", client.Work{ID: "w1", Context: titled, Annotations: []client.Annotation{{Source: "github", Name: "issue", Value: "acme/web#12"}}}, "web#12"},
		{"key", client.Work{ID: "w2", Context: titled, CorrelationKeys: []client.Key{{Source: "slack", ExternalID: "C1/2"}}}, "slack C1/2"},
		{"title", client.Work{ID: "manual/3", Context: titled, CorrelationKeys: []client.Key{{Source: "core.work", ExternalID: "manual/3"}}}, "Check the build"},
		{"untitled", client.Work{ID: "manual/4", Context: &client.Payload{Data: []byte(`{"body":"x"}`)}}, "manual/4"},
		{"not an object", client.Work{ID: "manual/5", Context: &client.Payload{Data: []byte(`"text"`)}}, "manual/5"},
		{"no context", client.Work{ID: "manual/6"}, "manual/6"},
	} {
		if got := WorkLabel(c.w); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// #1177: a run's detail says what output it could not keep.
func TestDetailSaysWhatWasLost(t *testing.T) {
	r := client.Run{Execution: client.Execution{ID: "r"}, Segments: []client.RunSegment{{OutputError: "the log could not be stored"}, {}}}
	if got := Detail(r, nil, time.Now()); !strings.Contains(got, "missing output     the log could not be stored\n") {
		t.Errorf("detail:\n%s", got)
	}
}

// A launch's line names what a phase's own runner said it was doing.
func TestLaunchLineNamesItsSteps(t *testing.T) {
	now := time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	started := now.Add(-9 * time.Second).Format(time.RFC3339)
	got := LaunchPhases([]client.LaunchPhase{{Name: "workspace", StartedAt: started}, {Name: "workspace", Step: "cloning the repository", StartedAt: started}}, now)
	if got != "workspace 9s (running), workspace: cloning the repository 9s (running)" {
		t.Fatal(got)
	}
}

// Text from an agent or a service is printed as text: no escape sequence or
// control character of it reaches the terminal, and it can't add a row.
func TestAgentTextIsPlain(t *testing.T) {
	bad := "ok\x1b]52;c;cHduZWQ=\x07\x1b[2J\x1b]0;title\x07 done\u009b31m\r\nforged row"
	r := client.Run{Execution: client.Execution{ID: "r1", State: "failed", ExecutorBinding: "b\nforged", Outcome: &client.Outcome{Kind: "failed", Summary: bad}}, WorkKind: "k\x1b[31m",
		Workspace: &client.RunWorkspace{Kind: "workspace", Dir: "/tmp", Summary: bad}, Retry: &client.RetryStatus{Blocked: true, BlockedReason: bad}}
	now := time.Now()
	for name, out := range map[string]string{"outcome": Outcome(r), "row": Row(r, now), "detail": Detail(r, []client.Run{r}, now)} {
		if i := strings.IndexFunc(out, func(c rune) bool { return c != '\n' && unicode.IsControl(c) }); i >= 0 {
			t.Errorf("%s has a control character: %q", name, out)
		}
		if name != "detail" && strings.Contains(out, "\n") || strings.Contains(out, "\nforged") {
			t.Errorf("%s has a forged row: %q", name, out)
		}
		if !strings.Contains(out, "ok done") {
			t.Errorf("%s lost the text: %q", name, out)
		}
	}
	if got := Printable("\t\x1b[1mbold\x1b[0m\x07"); got != " bold" {
		t.Errorf("printable: %q", got)
	}
}

// TestOutcomeOfARefusedRun: a run no runner was free for says so, where its
// state alone reads as cancelled. The control: a cancelled run says nothing.
func TestOutcomeOfARefusedRun(t *testing.T) {
	r := client.Run{Execution: client.Execution{State: "cancelled"}, LaunchState: "no_capacity"}
	if got := Outcome(r); got != NoCapacity {
		t.Fatalf("outcome %q", got)
	}
	r.LaunchState = "cancelled"
	if got := Outcome(r); got != "" {
		t.Fatalf("control: outcome %q", got)
	}
}
