package codexext_test

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	codexext "github.com/open-conduit/open-conduit/extensions/codex/pkg"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk/sdktest"
)

// TestMaintainReleasesThreads: the package's housekeeping task deletes the
// threads of Work that is finished or gone from its KV and keeps those of
// Work that isn't.
func TestMaintainReleasesThreads(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	work := func(id string, s domain.WorkState) domain.Work {
		return domain.Work{ID: domain.ID(id), ScopeID: "eng", State: s}
	}
	record := []byte(`{"thread":"thread-1","handoff":"note"}`)
	h := sdktest.New(t, codexext.Build(func() string { return dir }),
		sdktest.WithScopes(domain.Scope{ID: "eng"}),
		sdktest.WithWorks(work("ready", domain.WorkReady), work("done", domain.WorkCompleted)),
		sdktest.WithKV("codex", "work/ready", record),
		sdktest.WithKV("codex", "work/done", record),
		sdktest.WithKV("codex", "work/gone", record))
	if _, err := h.Configure(context.Background(), protocol.ConfigureParams{}); err != nil {
		t.Fatal(err)
	}
	if err := h.RunTask(context.Background(), "codex-maintain"); err != nil {
		t.Fatal(err)
	}
	var left []string
	for k := range h.KV("codex") {
		left = append(left, k)
	}
	if !slices.Equal(left, []string{"work/ready"}) {
		t.Fatalf("left %v, want only the unfinished Work's", left)
	}
}
