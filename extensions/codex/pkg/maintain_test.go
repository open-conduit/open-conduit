package codexext_test

import (
	"context"
	"encoding/json"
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
// Work that isn't, and of Work it can't tell from gone: Work whose scope is
// hidden from the package (the host answers not found for both), and Work it
// can't read whose record, from an earlier version, names no scope. A record
// without one gains it while its Work can be read.
func TestMaintainReleasesThreads(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	work := func(id string, s domain.WorkState) domain.Work {
		return domain.Work{ID: domain.ID(id), ScopeID: "eng", State: s}
	}
	record := []byte(`{"thread":"thread-1","handoff":"note","scope":"eng"}`)
	hidden := []byte(`{"thread":"thread-1","handoff":"note","scope":"paused"}`)
	unscoped := []byte(`{"thread":"thread-1","handoff":"note"}`)
	h := sdktest.New(t, codexext.Build(func() string { return dir }),
		sdktest.WithScopes(domain.Scope{ID: "eng"}),
		sdktest.WithWorks(work("ready", domain.WorkReady), work("old", domain.WorkReady), work("done", domain.WorkCompleted)),
		sdktest.WithKV("codex", "work/ready", record),
		sdktest.WithKV("codex", "work/done", record),
		sdktest.WithKV("codex", "work/gone", record),
		sdktest.WithKV("codex", "work/hidden", hidden),
		sdktest.WithKV("codex", "work/old", unscoped),
		sdktest.WithKV("codex", "work/unknown", unscoped))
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
	slices.Sort(left)
	if want := []string{"work/hidden", "work/old", "work/ready", "work/unknown"}; !slices.Equal(left, want) {
		t.Fatalf("left %v, want %v", left, want)
	}
	var old struct{ Thread, Handoff, Scope string }
	if err := json.Unmarshal(h.KV("codex")["work/old"], &old); err != nil {
		t.Fatal(err)
	}
	if old.Scope != "eng" || old.Thread != "thread-1" || old.Handoff != "note" {
		t.Fatalf("the earlier version's record is %+v, want it kept with its Work's scope", old)
	}
}
