package claudecode

import (
	"path/filepath"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
)

// #1177: an input claude echoes before it is recorded as accepted is kept
// all the same, so a later session can be shown it.
func TestAnInputEchoedBeforeItIsRecordedIsKept(t *testing.T) {
	rn := &run{records: t.TempDir()}
	ev := domain.Event{ID: "ev-early", Type: "github.comment.human"}
	for _, consumed := range []bool{true, false} {
		if err := rn.recordInjected(ev, consumed); err != nil {
			t.Fatal(err)
		}
		var in injected
		if err := readJSON(filepath.Join(rn.records, "injected.json"), &in); err != nil {
			t.Fatal(err)
		}
		if got := in.taken(); len(got) != 1 || got[0].ID != ev.ID {
			t.Fatalf("after consumed=%v the turn took in %+v", consumed, got)
		}
	}
}
