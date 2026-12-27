package introspection

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// What a Work's agents wrote is taken out of its reports, notes and fixes, and
// of the report or fix it was itself for, whoever filed that. Other Work's
// stay, and the keys that come back are those of the reports' and fixes'
// Events.
func TestErase(t *testing.T) {
	ctx, now := context.Background(), func() time.Time { return time.Unix(1, 0) }
	store := &conformance.Records{}
	const word = "zanzibar"
	filed, itself, theirs := conformance.Said[Report](word), conformance.Said[Report](word), Report{Work: "other", Title: word, Resolution: &Resolution{Work: "work", Summary: word}}
	filed.Work, filed.Key, filed.Resolution.Work = "work", ReportKey("eng", "r1"), "other"
	itself.Work, itself.Key, itself.Resolution = "other", ReportKey("eng", "r2"), nil
	fix, note, handled := conformance.Said[Fix](word), conformance.Said[Note](word), conformance.Said[handledNote](word)
	fix.Work, fix.Key, note.Work, handled.Work = "work", FixKey("eng", "f1"), "work", "work"
	for _, r := range []struct {
		ns, key string
		record  any
	}{
		{Namespace, "report/filed", filed}, {Namespace, "report/itself", itself}, {Namespace, "report/theirs", theirs},
		{FixNamespace, "fix/ours", fix}, {FixNamespace, "fix/theirs", Fix{Work: "other", Title: word}},
		{NotesNamespace, "correction/ours", note}, {NotesNamespace, "problem/theirs", Note{Work: "other", Body: word}},
		{HandledNamespace, "handled/ours", handled}, {HandledNamespace, "handled/theirs", handledNote{Work: "other", Summary: word}},
	} {
		if err := store.Keep(r.ns, r.key, r.record); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		keys, err := Erase(ctx, store, now, extension.WorkErasure{Work: "work", Scope: "eng", Keys: []domain.CorrelationKey{itself.Key}})
		slices.SortFunc(keys, func(a, b domain.CorrelationKey) int {
			return len(b.ExternalID)*100 - len(a.ExternalID)*100 + slices.Compare([]byte(a.ExternalID), []byte(b.ExternalID))
		})
		if want := []domain.CorrelationKey{filed.Key, itself.Key, fix.Key}; err != nil || !reflect.DeepEqual(keys, want) {
			t.Fatalf("keys %v %v, want %v", keys, err, want)
		}
	}
	want := []string{"report/theirs: title", "fix/theirs: title", "problem/theirs: body", "handled/theirs: summary",
		"report/filed: resolution.link", "report/filed: resolution.summary", "report/filed: resolution.execution", // another Work's words
		"handled/ours: execution"}
	names := func(key string, fields ...string) {
		for _, f := range fields {
			want = append(want, key+": "+f)
		}
	}
	for _, r := range []string{"report/filed", "report/itself"} {
		names(r, "event", "execution", "fix", "id", "kind", "origin", "root", "scope", "state", "trigger")
	}
	names("fix/ours", "cause", "event", "execution", "fix_work", "id", "notes", "report_events", "reports", "root", "scope", "trigger")
	names("correction/ours", "area", "execution", "id", "key.ExternalID", "key.Source", "kind", "origin.trigger", "origin.trigger_source", "origin.trigger_type", "scope")
	slices.Sort(want)
	if got := store.Saying(word); !reflect.DeepEqual(got, want) {
		t.Fatalf("still said:\n%q\nwant only what names something:\n%q", got, want)
	}
}
