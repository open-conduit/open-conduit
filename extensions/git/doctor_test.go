package git

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/protocol"
)

// checkBindings is a doctor view of scope eng with one binding for each
// resource config, named by its key.
func checkBindings(dir string, resources map[string]map[string]any) protocol.CheckConfig {
	s := protocol.CheckScope{ID: "eng", Bindings: []protocol.CheckBinding{{Name: "plain"}, {Name: "other", Resource: &protocol.CheckResource{Provider: "other", Config: json.RawMessage(`{"checkout":"/nowhere"}`)}}}}
	for name, config := range resources {
		raw, _ := json.Marshal(config)
		s.Bindings = append(s.Bindings, protocol.CheckBinding{Name: name, Resource: &protocol.CheckResource{Provider: Type, Config: raw}})
	}
	return protocol.CheckConfig{Dir: dir, Scopes: []protocol.CheckScope{s}}
}

func TestCheckNamesACheckoutNoRunCanUse(t *testing.T) {
	f := newFixture(t)
	write(t, f.dir, "plain/a.txt", "not a clone")
	write(t, f.root, "sub/a.txt", "inside the clone")
	write(t, f.dir, "file", "not a folder")
	if err := os.Symlink(filepath.Join(f.dir, "gone"), filepath.Join(f.dir, "dangling")); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, checkout, code, says string
	}{
		{"missing", filepath.Join(f.dir, "nope"), CodeCheckoutMissing, "doesn't exist"},
		{"missing, relative to the config", "nope", CodeCheckoutMissing, "doesn't exist"},
		{"dangling link", filepath.Join(f.dir, "dangling"), CodeCheckoutMissing, "doesn't exist"},
		{"not a repository", filepath.Join(f.dir, "plain"), CodeCheckoutNotClone, "isn't the root of a git clone"},
		{"inside a clone", filepath.Join(f.root, "sub"), CodeCheckoutNotClone, "isn't the root of a git clone"},
		{"bare", f.origin, CodeCheckoutNotClone, "isn't the root of a git clone"},
		{"a file", filepath.Join(f.dir, "file"), CodeCheckoutNotClone, "isn't the root of a git clone"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := Check(context.Background(), checkBindings(f.dir, map[string]map[string]any{"agent": {"checkout": c.checkout, "mode": "work"}}))
			if got.OK || got.Status != "fail" || got.Code != c.code || got.Detail == "" || len(got.Items) != 1 {
				t.Fatalf("check %+v", got)
			}
			dir := c.checkout
			if !filepath.IsAbs(dir) {
				dir = filepath.Join(f.dir, dir)
			}
			for _, want := range []string{"eng/agent: ", dir, c.says, "clone the repository there, or change checkout"} {
				if !strings.Contains(got.Items[0], want) {
					t.Errorf("item %q lacks %q", got.Items[0], want)
				}
			}
			// Doctor agrees with what a run meets.
			cfg := Config{Checkout: c.checkout}
			if _, err := f.provider.checkout(context.Background(), cfg); err == nil {
				t.Error("a run would be given a workspace from it")
			}
		})
	}
}

func TestCheckPassesAClone(t *testing.T) {
	f := newFixture(t)
	for _, checkout := range []string{f.root, "repo"} {
		got := Check(context.Background(), checkBindings(f.dir, map[string]map[string]any{"agent": {"checkout": checkout}}))
		if !got.OK || got.Status != "ok" || len(got.Items) != 1 || !strings.Contains(got.Items[0], "eng/agent: workspaces come from "+f.root) {
			t.Fatalf("checkout %s: %+v", checkout, got)
		}
	}
	// One bad checkout fails the check and leaves the good one's line alone.
	got := Check(context.Background(), checkBindings(f.dir, map[string]map[string]any{"good": {"checkout": "repo"}, "bad": {"checkout": "nope"}}))
	if got.Status != "fail" || got.Code != CodeCheckoutMissing || len(got.Items) != 2 || !strings.Contains(strings.Join(got.Items, "\n"), "eng/good: workspaces come from ") {
		t.Fatalf("check %+v", got)
	}
}

// A repository is cloned where the run executes, so nothing of it is here to
// check.
func TestCheckNotConfigured(t *testing.T) {
	for _, resources := range []map[string]map[string]any{nil, {"agent": {"repository": "https://github.com/example/repo"}}} {
		if got := Check(context.Background(), checkBindings(t.TempDir(), resources)); !got.OK || got.Status != "info" || got.Code != "not_configured" {
			t.Fatalf("check %+v", got)
		}
	}
}

// Git that was cut off says nothing against the checkout.
func TestCheckWarnsWhenGitDoesNotAnswer(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got := Check(ctx, checkBindings(f.dir, map[string]map[string]any{"agent": {"checkout": "repo"}}))
	if got.Status != "warn" || got.Code != CodeCheckoutUnreadable || !strings.Contains(got.Items[0], "wasn't checked") {
		t.Fatalf("check %+v", got)
	}
}

// What git itself says is passed on: without git no run gets a workspace.
func TestCheckSaysWhyGitCannotReadACheckout(t *testing.T) {
	f := newFixture(t)
	t.Setenv("PATH", t.TempDir())
	got := Check(context.Background(), checkBindings(f.dir, map[string]map[string]any{"agent": {"checkout": "repo"}}))
	if got.Status != "fail" || got.Code != CodeCheckoutUnreadable || !strings.Contains(got.Items[0], "executable file not found") {
		t.Fatalf("check %+v", got)
	}
}
