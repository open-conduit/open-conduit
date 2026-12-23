package runview

import (
	"strings"
	"testing"
	"time"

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
