package claudecodeext_test

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	claudecodeext "github.com/open-conduit/open-conduit/extensions/claudecode/pkg"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk/sdktest"
)

// TestMaintainReleasesContinuity: the package's housekeeping task deletes
// the continuity of Work that is finished or gone and keeps that of Work
// that isn't, and of Work whose scope is hidden from the package, which the
// host answers not found for too.
func TestMaintainReleasesContinuity(t *testing.T) {
	work := func(id string, s domain.WorkState) domain.Work {
		return domain.Work{ID: domain.ID(id), ScopeID: "eng", State: s}
	}
	record := func(id, scope string) sdktest.Option {
		return sdktest.WithKV("claude-code", "work/"+id, []byte(`{"work":"`+id+`","scope":"`+scope+`","session":"s-1","handoff":"note","turns":1}`))
	}
	b, err := claudecodeext.New()
	if err != nil {
		t.Fatal(err)
	}
	h := sdktest.New(t, b.Extension(), sdktest.WithExecutorDirs(map[string]string{claudecodeext.Name: filepath.Join(t.TempDir(), "state")}),
		sdktest.WithScopes(domain.Scope{ID: "eng"}),
		sdktest.WithWorks(work("ready", domain.WorkReady), work("done", domain.WorkCompleted)),
		record("ready", "eng"), record("done", "eng"), record("gone", "eng"), record("hidden", "paused"))
	b.Attach(h.Server())
	if _, err := h.Configure(context.Background(), protocol.ConfigureParams{}); err != nil {
		t.Fatal(err)
	}
	if err := h.RunTask(context.Background(), "claude-code-maintain"); err != nil {
		t.Fatal(err)
	}
	var left []string
	for k := range h.KV("claude-code") {
		left = append(left, k)
	}
	slices.Sort(left)
	if want := []string{"work/hidden", "work/ready"}; !slices.Equal(left, want) {
		t.Fatalf("left %v, want %v", left, want)
	}
}
