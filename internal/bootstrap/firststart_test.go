package bootstrap

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/open-conduit/open-conduit/internal/cli/upgrade"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
)

// What a release publishes of its formats is enough to say, before an upgrade,
// that its first start takes a bundle.
func TestFirstStartGoesByTheReleasesFormats(t *testing.T) {
	ctx := context.Background()
	state := olderState(t)
	path := filepath.Join(t.TempDir(), "dist", upgrade.FormatsAsset)
	if err := WriteRecordFormats(path); err != nil {
		t.Fatal(err)
	}
	formats, err := recordFormats()
	if err != nil || formats["sqlite"].Records != sqlite.RecordFormat || formats["postgres"].Records == 0 {
		t.Fatalf("formats %v, %v", formats, err)
	}
	if f := FirstStart(ctx, state, formats); f != nil {
		t.Fatalf("a release at this binary's format warned: %+v", f)
	}
	if f := FirstStart(ctx, state, nil); f != nil {
		t.Fatalf("a release that doesn't say warned: %+v", f)
	}
	next := formats["sqlite"]
	next.Records++
	formats["sqlite"] = next
	f := FirstStart(ctx, state, formats)
	if f == nil || f.ToRecordFormat != sqlite.RecordFormat+1 || f.Bytes == 0 {
		t.Fatalf("a newer format: %+v", f)
	}
	if f := FirstStart(ctx, t.TempDir(), formats); f != nil {
		t.Fatalf("warned with no state: %+v", f)
	}
}
