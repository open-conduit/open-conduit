package codex_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/codex"
)

// fakeSandbox stands in for the host's sandbox broker: its plan runs the
// launch's argv as it is, and it records what it was asked for.
type fakeSandbox struct {
	mu       sync.Mutex
	needs    []extension.SandboxNeeds
	launches []extension.SandboxLaunch
	refuse   error
	adopt    error
	adopted  []int
}

func (b *fakeSandbox) Plan(_ context.Context, n extension.SandboxNeeds, l extension.SandboxLaunch) (extension.SandboxPlan, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.needs, b.launches = append(b.needs, n), append(b.launches, l)
	if b.refuse != nil {
		return extension.SandboxPlan{}, b.refuse
	}
	return extension.SandboxPlan{Argv: l.Argv, Env: l.Env, Digest: "sha256:plan", Signals: extension.SandboxTerm}, nil
}

func (b *fakeSandbox) Adopt(_ context.Context, parent int) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.adopted = append(b.adopted, parent)
	return b.adopt
}

func (b *fakeSandbox) last() (extension.SandboxNeeds, extension.SandboxLaunch) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.needs[len(b.needs)-1], b.launches[len(b.launches)-1]
}

// TestCodexInASandbox: a sandboxed binding's segment is the /bin/sh
// driver wrapped in the host's sandbox, with codex's home the binding's
// own CODEX_HOME and its temporary files in the segment's directory, and
// needs that name the workspace and that home to write, `os` and the
// token's directory to read, the toolbelt socket and OpenAI's API, and
// deny the operator's ~/.codex. An event injected mid-turn is a follow-up
// turn on the same thread, and the next segment resumes the thread.
func TestCodexInASandbox(t *testing.T) {
	f := newFixture(t)
	e := f.executor()
	own := filepath.Join(f.fake, "codex-home")
	tokens := filepath.Join(f.fake, "tokens")
	for _, d := range []string{own, tokens} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(tokens, "token"), []byte("secret-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	barrier := filepath.Join(f.fake, "go")
	cfg := f.config(nil, map[string]string{"CODEX_HOME": own, "FAKE_BARRIER": barrier})
	b := &fakeSandbox{}
	req := func(exec string) extension.RunRequest {
		r := request("work-s", exec, cfg)
		r.Context.Sandbox = b
		r.Context.ToolbeltEndpoint, r.Context.ToolbeltToken, r.Context.ToolbeltDir = "unix:///tmp/toolbelt.sock", "secret-token", "/opt/oc"
		r.Context.ToolbeltTokenFile = filepath.Join(tokens, "token")
		return r
	}
	h, err := e.Run(context.Background(), req("exec-1"))
	if err != nil {
		t.Fatal(err)
	}
	if err := waitFile(filepath.Join(f.fake, "started-1")); err != nil {
		t.Fatal(err)
	}
	if err := e.Inject(context.Background(), "exec-1", domain.Event{ID: "ev-late", Type: "github.issue.comment", Data: domain.Payload{Data: []byte(`{"author":"alex","body":"also this"}`)}}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(barrier, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := h.Wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome.Kind != domain.OutcomeHandoff || !slices.Equal(res.ConsumedInputs, []domain.ID{"ev-late"}) {
		t.Fatalf("the sandboxed segment: %+v consumed %v\n%s", res.Outcome, res.ConsumedInputs, f.read("call-1"))
	}

	needs, launch := b.last()
	if launch.Argv[0] != "/bin/sh" || launch.Argv[3] != "codex-segment" || slices.Contains(launch.Argv, codex.SegmentCommand) {
		t.Fatalf("the sandbox runs %q, want the /bin/sh driver", launch.Argv[:4])
	}
	if !slices.Equal(launch.WrapperEnv, []string{"TMPDIR=/tmp"}) {
		t.Fatalf("srt's own environment %v", launch.WrapperEnv)
	}
	if !slices.Equal(needs.Write, []string{workdir(t, f, "work-s"), own}) || !slices.Equal(needs.Read, []string{"/opt/oc", tokens}) ||
		!slices.Equal(needs.ReadOnly, []string{filepath.Join(launch.RunDir, "inbox")}) ||
		!slices.Equal(needs.Sockets, []string{"/tmp/toolbelt.sock"}) || !slices.Equal(needs.Hosts, []string{"api.openai.com"}) ||
		!slices.Contains(needs.Deny, "/nonexistent/.codex") {
		t.Fatalf("needs %+v", needs)
	}
	env, args := f.read("env-1"), f.read("call-1")
	if !strings.Contains(env, "CODEX_HOME="+own+"\n") || !strings.Contains(env, "TMPDIR="+filepath.Join(launch.RunDir, "tmp")+"\n") {
		t.Fatalf("codex's environment:\n%s", env)
	}
	if strings.Contains(env, "secret-token") || !strings.Contains(args, `mcp_servers.open-conduit.command="/opt/oc/os"`) {
		t.Fatalf("codex's environment or args carry the token, or no toolbelt:\n%s\n%s", env, args)
	}
	if in := f.read("stdin-2"); !strings.HasPrefix(in, "## Arrived during this turn\n\n") || strings.Count(in, "also this") != 1 {
		t.Fatalf("follow-up message:\n%s", in)
	}

	// The next segment resumes the thread in a new sandbox.
	res = run(t, e, req("exec-2"))
	if d := data(t, res); res.Outcome.Kind != domain.OutcomeHandoff || d.Kind != "events" {
		t.Fatalf("second segment: %+v %+v", res.Outcome, d)
	}
	if second := f.read("call-3"); !strings.HasPrefix(second, "exec\nresume\n") || !strings.HasSuffix(second, "\nthread-1\n-\n") {
		t.Fatalf("second segment's turn:\n%s", second)
	}
	if len(b.launches) != 2 {
		t.Fatalf("%d sandbox launches, want one for each segment", len(b.launches))
	}
}

// TestCodexSandboxFailsClosed: a sandboxed binding without a CODEX_HOME of
// its own, one that shares the operator's, Codex's own sandbox where it
// can't nest, and a launch the broker refuses each run nothing and fail
// with the reason.
func TestCodexSandboxFailsClosed(t *testing.T) {
	f := newFixture(t)
	e := f.executor()
	own := filepath.Join(f.fake, "codex-home")
	daemon := filepath.Join(f.fake, "daemon-codex")
	for _, d := range []string{own, daemon} {
		_ = os.MkdirAll(d, 0o700)
	}
	nested := "sandbox_denied"
	if runtime.GOOS == "darwin" {
		nested = "invalid_config"
	}
	for _, c := range []struct {
		name, reason string
		env          map[string]string
		extra        map[string]any
		hostEnv      map[string]string
		refuse       error
	}{
		{name: "no_codex_home", reason: "sandbox_denied"},
		{name: "relative_codex_home", reason: "sandbox_denied", env: map[string]string{"CODEX_HOME": "codex-home"}},
		{name: "operator_codex", reason: "sandbox_denied", env: map[string]string{"CODEX_HOME": "/nonexistent/.codex"}},
		{name: "inside_operator_codex", reason: "sandbox_denied", env: map[string]string{"CODEX_HOME": "/nonexistent/.codex/agent"}},
		{name: "holds_operator_codex", reason: "sandbox_denied", env: map[string]string{"CODEX_HOME": "/nonexistent"}},
		{name: "daemon_codex_home", reason: "sandbox_denied", env: map[string]string{"CODEX_HOME": filepath.Join(daemon, "agent")}, hostEnv: map[string]string{"CODEX_HOME": daemon}},
		{name: "refused", reason: "sandbox_denied", env: map[string]string{"CODEX_HOME": own}, refuse: extension.ErrSandboxDenied},
		{name: "unavailable", reason: "sandbox_unavailable", env: map[string]string{"CODEX_HOME": own}, refuse: extension.ErrSandboxUnavailable},
		// Where Codex's own sandbox can't nest, workspace-write is refused
		// before anything else; elsewhere the missing home refuses it.
		{name: "nested_sandbox", reason: nested, extra: map[string]any{"sandbox": "workspace-write"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := request("work-"+c.name, "exec-"+c.name, f.config(c.extra, c.env))
			r.Context.Sandbox, r.Context.HostEnv = &fakeSandbox{refuse: c.refuse}, c.hostEnv
			res := run(t, e, r)
			if res.Outcome.Kind != domain.OutcomeFailed || data(t, res).Reason != c.reason {
				t.Fatalf("%+v %+v", res.Outcome, data(t, res))
			}
			if _, err := os.Stat(filepath.Join(f.fake, "call-1")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("codex ran")
			}
		})
	}
}

// TestCodexSandboxRecover: a restarted executor adopts a live sandboxed
// segment only once the host proves it still runs inside its sandbox.
func TestCodexSandboxRecover(t *testing.T) {
	f := newFixture(t)
	own := filepath.Join(f.fake, "codex-home")
	_ = os.MkdirAll(own, 0o700)
	barrier := filepath.Join(f.fake, "go")
	var saved domain.Payload
	req := func(epoch uint64, b *fakeSandbox) extension.RunRequest {
		r := request("work-r", "exec-r", f.config(nil, map[string]string{"CODEX_HOME": own, "FAKE_BARRIER": barrier}))
		r.Execution.Lease.Epoch = epoch
		r.Context.Sandbox = b
		r.PersistRecovery = func(p domain.Payload) error { saved = p; return nil }
		return r
	}
	if _, err := f.executor().Run(context.Background(), req(1, &fakeSandbox{})); err != nil {
		t.Fatal(err)
	}
	if err := waitFile(filepath.Join(f.fake, "started-1")); err != nil {
		t.Fatal(err)
	}
	outside := &fakeSandbox{adopt: errors.New("not in its sandbox")}
	if _, err := f.executor().Recover(context.Background(), req(2, outside), saved); !errors.Is(err, extension.ErrNotAdoptable) {
		t.Fatalf("recover outside its sandbox: %v, want ErrNotAdoptable", err)
	}
	inside := &fakeSandbox{}
	h, err := f.executor().Recover(context.Background(), req(3, inside), saved)
	if err != nil {
		t.Fatalf("recover inside its sandbox: %v", err)
	}
	if len(inside.adopted) != 1 || inside.adopted[0] <= 1 {
		t.Fatalf("the host was asked to prove %v, want the wrapper's pid", inside.adopted)
	}
	if err := os.WriteFile(barrier, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if res, err := h.Wait(context.Background()); err != nil || res.Outcome.Kind != domain.OutcomeHandoff {
		t.Fatalf("the adopted segment: %+v %v", res.Outcome, err)
	}
}

// TestCodexAdvertisesSandbox: the executor and its package declare the
// sandbox, so the host binds a binding's.
func TestCodexAdvertisesSandbox(t *testing.T) {
	if !codex.Capabilities().Sandbox {
		t.Fatal("codex does not advertise process sandboxes")
	}
}
