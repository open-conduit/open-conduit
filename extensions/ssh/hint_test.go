package ssh

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
)

// TestAuthHint: a remote's refusal of the client's keys names the package
// grant when the provider has no ssh agent, and only then.
func TestAuthHint(t *testing.T) {
	refused := "user@runner.test: Permission denied (publickey)."
	if h := authHint(refused, []string{"PATH=/bin"}); !strings.Contains(h, "settings.extensions.ssh.pass_env") {
		t.Fatalf("no agent: %q", h)
	}
	if h := authHint(refused, []string{"SSH_AUTH_SOCK=/tmp/agent"}); h != "" {
		t.Fatalf("with an agent: %q", h)
	}
	if h := authHint("Connection refused", nil); h != "" {
		t.Fatalf("another failure: %q", h)
	}
}

// A remote that refuses to list its runs says why to the operator, on one
// line however many it wrote (#1810). The control: a reference no binding
// reaches is still a state that couldn't be confirmed.
func TestRemoteFailureIsForTheOperator(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "ssh")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nprintf 'no route\\nto host\\n' >&2; exit 255\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	s := Settings{Host: "runner.test", Port: 22}
	p := New(Options{SSH: bin, Dir: t.TempDir(), Host: "h", Remotes: func() []Settings { return []Settings{s} }, Environ: func() []string { return []string{"PATH=" + os.Getenv("PATH")} }})
	_, err := p.List(context.Background(), extension.ResourceOwner{})
	if want := "container operation failed: ssh " + s.Endpoint() + ": no route to host"; !errors.Is(err, extension.ErrContainerFailed) || err.Error() != want {
		t.Errorf("list: %v, want %q", err, want)
	}
	err = p.Remove(context.Background(), extension.ContainerRef{ID: "elsewhere:22/" + strings.Repeat("a", 32)})
	if !errors.Is(err, extension.ErrContainerUnconfirmed) || errors.Is(err, extension.ErrContainerFailed) {
		t.Errorf("control: remove at an unknown remote: %v", err)
	}
}
