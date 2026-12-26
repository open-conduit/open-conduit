package antigravityext_test

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	antigravityext "github.com/open-conduit/open-conduit/extensions/antigravity/pkg"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk/sdktest"
)

// TestMaintainReleasesConversations: the package's housekeeping task deletes the
// conversations of Work that is finished or gone from its KV and keeps those of
// Work that isn't, and of Work it can't tell from gone: Work whose scope is
// hidden from the package, for which the host answers not found too.
func TestMaintainReleasesConversations(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	work := func(id string, s domain.WorkState) domain.Work {
		return domain.Work{ID: domain.ID(id), ScopeID: "eng", State: s}
	}
	record := []byte(`{"thread":"conversation-1","handoff":"note","scope":"eng"}`)
	hidden := []byte(`{"thread":"conversation-1","handoff":"note","scope":"paused"}`)
	h := sdktest.New(t, antigravityext.Build(), sdktest.WithStateDir(dir),
		sdktest.WithScopes(domain.Scope{ID: "eng"}),
		sdktest.WithWorks(work("ready", domain.WorkReady), work("done", domain.WorkCompleted)),
		sdktest.WithKV("antigravity", "work/ready", record),
		sdktest.WithKV("antigravity", "work/done", record),
		sdktest.WithKV("antigravity", "work/gone", record),
		sdktest.WithKV("antigravity", "work/hidden", hidden))
	if _, err := h.Configure(context.Background(), protocol.ConfigureParams{}); err != nil {
		t.Fatal(err)
	}
	if err := h.RunTask(context.Background(), "antigravity-maintain"); err != nil {
		t.Fatal(err)
	}
	var left []string
	for k := range h.KV("antigravity") {
		left = append(left, k)
	}
	slices.Sort(left)
	if want := []string{"work/hidden", "work/ready"}; !slices.Equal(left, want) {
		t.Fatalf("left %v, want %v", left, want)
	}
}
