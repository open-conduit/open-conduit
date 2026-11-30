package extension

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestContainerGrantAtSiteUnderALink: a workspace at the site is the
// site's, compared as written. A grant of {workspace} and a need inside it
// pass even when the host's state directory is reached through a link
// (macOS's /tmp), and the grant still refuses a path beside the workspace
// in what Open Conduit protects (the control).
func TestContainerGrantAtSiteUnderALink(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, "state")
	if err := os.MkdirAll(filepath.Join(state, "executors", "x", "runs", "k", "n"), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(state, link); err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(link, "resources", "git", "workspaces", "clone-1")
	run := CanonicalPath(filepath.Join(state, "executors", "x", "runs", "k", "n"))
	g := GuardedLaunch{Workspace: ws, Run: run, Protected: []string{CanonicalPath(state)}}
	grant := func(write ...string) ContainerConfig {
		raw, _ := json.Marshal(map[string]any{"image": "i@sha256:" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", "write": write})
		cfg, err := ParseContainerConfig(raw)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	needs := SandboxNeeds{Write: []string{ws, filepath.Join(ws, "src")}}
	if err := containerGrant(grant("{workspace}"), g, ContainerBinding{}, needs, true); err != nil {
		t.Fatalf("the site's workspace granted: %v", err)
	}
	if err := containerGrant(grant("{workspace}", filepath.Join(link, "private")), g, ContainerBinding{}, needs, true); !errors.Is(err, ErrSandboxDenied) {
		t.Fatalf("a grant beside the site's workspace in the state: %v, want ErrSandboxDenied", err)
	}
}
