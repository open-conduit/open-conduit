package antigravity_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/antigravity"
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

// TestInASandbox: a sandboxed binding's segment is the driver wrapped in the
// host's sandbox, with the CLI's home the binding's own and its temporary files
// in the segment's directory, and needs that name the workspace and that home
// to write, `os` and the token's directory to read, the toolbelt socket, the
// Gemini API and a terminal, and deny the operator's ~/.gemini. An event
// injected mid-turn is a follow-up turn on the same conversation, and the next
// segment resumes it.
func TestInASandbox(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	e := f.executor()
	own := filepath.Join(f.fake, "agy-home")
	tokens := filepath.Join(f.fake, "tokens")
	for _, d := range []string{own, tokens} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(tokens, "token"), []byte("secret-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.set("tidy", `cat "$RUN/toolbelt/.agents/mcp_config.json" > "$d/mcp"`+"\n")
	barrier := filepath.Join(f.fake, "go")
	cfg := f.config(nil, map[string]string{"HOME": own, "FAKE_BARRIER": barrier})
	b := &fakeSandbox{}
	req := func(exec string) extension.RunRequest {
		r := request("work-s", exec, cfg)
		r.Context.Sandbox = b
		r.Context.ToolbeltEndpoint, r.Context.ToolbeltToken, r.Context.ToolbeltDir = "unix:///tmp/toolbelt.sock", "secret-token", osDir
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
	if launch.Argv[0] != "/bin/sh" || launch.Argv[3] != "antigravity-segment" {
		t.Fatalf("the sandbox runs %q, want the /bin/sh driver", launch.Argv[:4])
	}
	if !slices.Equal(launch.WrapperEnv, []string{"TMPDIR=/tmp"}) {
		t.Fatalf("srt's own environment %v", launch.WrapperEnv)
	}
	if !slices.Equal(needs.Write, []string{workdir(t, f, "work-s"), own}) || !slices.Equal(needs.Read, []string{osDir, tokens}) ||
		!slices.Equal(needs.ReadOnly, []string{filepath.Join(launch.RunDir, "inbox")}) ||
		!slices.Equal(needs.Sockets, []string{"/tmp/toolbelt.sock"}) || !slices.Equal(needs.Hosts, []string{geminiHost}) || !needs.Terminal || !needs.Loopback ||
		!slices.Contains(needs.Deny, "/nonexistent/.gemini") {
		t.Fatalf("needs %+v", needs)
	}
	env, args, mcp := f.read("env-1"), f.read("call-1"), f.read("mcp")
	if !strings.Contains(env, "HOME="+own+"\n") || !strings.Contains(env, "TMPDIR="+filepath.Join(launch.RunDir, "tmp")+"\n") {
		t.Fatalf("the CLI's environment:\n%s", env)
	}
	if strings.Contains(env+args+mcp, "secret-token") || !strings.Contains(mcp, filepath.Join(osDir, "os")) {
		t.Fatalf("the token is where the agent can read it, or there is no toolbelt:\n%s\n%s\n%s", env, args, mcp)
	}
	if in := f.read("stdin-2"); !strings.HasPrefix(in, "## Arrived during this turn\n\n") || strings.Count(in, "also this") != 1 {
		t.Fatalf("follow-up message:\n%s", in)
	}

	// The next segment resumes the conversation in a new sandbox.
	res = run(t, e, req("exec-2"))
	if d := data(t, res); res.Outcome.Kind != domain.OutcomeHandoff || d.Kind != "events" {
		t.Fatalf("second segment: %+v %+v", res.Outcome, d)
	}
	if second := f.read("call-3"); resumes(second) != "conversation-1" {
		t.Fatalf("second segment's turn:\n%s", second)
	}
	if len(b.launches) != 2 {
		t.Fatalf("%d sandbox launches, want one for each segment", len(b.launches))
	}
}

// TestSandboxFailsClosed: a sandboxed binding without a HOME of its own, one
// that shares the operator's sign-in, and a launch the broker refuses each run
// nothing and fail with the reason.
func TestSandboxFailsClosed(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	e := f.executor()
	own := filepath.Join(f.fake, "agy-home")
	daemon := filepath.Join(f.fake, "daemon")
	for _, d := range []string{own, filepath.Join(daemon, ".gemini")} {
		_ = os.MkdirAll(d, 0o700)
	}
	for _, c := range []struct {
		name, reason, says string
		env                map[string]string
		hostEnv            map[string]string
		refuse             error
	}{
		{name: "no_home", reason: "sandbox_denied", says: "HOME of its own"},
		{name: "relative_home", reason: "sandbox_denied", says: "absolute path", env: map[string]string{"HOME": "agy-home"}},
		{name: "operators_home", reason: "sandbox_denied", says: "operator's own", env: map[string]string{"HOME": "/nonexistent"}},
		{name: "inside_operators_state", reason: "sandbox_denied", says: "operator's own", env: map[string]string{"HOME": "/nonexistent/.gemini/agent"}},
		{name: "holds_operators_home", reason: "sandbox_denied", says: "operator's own", env: map[string]string{"HOME": "/"}},
		{name: "daemons_home", reason: "sandbox_denied", says: "operator's own", env: map[string]string{"HOME": daemon}, hostEnv: map[string]string{"HOME": daemon}},
		{name: "refused", reason: "sandbox_denied", env: map[string]string{"HOME": own}, refuse: extension.ErrSandboxDenied},
		{name: "unavailable", reason: "sandbox_unavailable", env: map[string]string{"HOME": own}, refuse: extension.ErrSandboxUnavailable},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := request("work-"+c.name, "exec-"+c.name, f.config(nil, c.env))
			r.Context.Sandbox, r.Context.HostEnv = &fakeSandbox{refuse: c.refuse}, c.hostEnv
			res := run(t, e, r)
			if res.Outcome.Kind != domain.OutcomeFailed || data(t, res).Reason != c.reason || !strings.Contains(res.Outcome.Summary, c.says) {
				t.Fatalf("%+v %+v", res.Outcome, data(t, res))
			}
			if _, err := os.Stat(filepath.Join(f.fake, "call-1")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("a turn ran")
			}
		})
	}
}

// TestSandboxRecover: a restarted executor adopts a live sandboxed
// segment only once the host proves it still runs inside its sandbox.
func TestSandboxRecover(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	own := filepath.Join(f.fake, "agy-home")
	_ = os.MkdirAll(own, 0o700)
	barrier := filepath.Join(f.fake, "go")
	var saved domain.Payload
	req := func(epoch uint64, b *fakeSandbox) extension.RunRequest {
		r := request("work-r", "exec-r", f.config(nil, map[string]string{"HOME": own, "FAKE_BARRIER": barrier}))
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

// TestAdvertisesSandbox: the executor and its package declare the
// sandbox, so the host binds a binding's.
func TestAdvertisesSandbox(t *testing.T) {
	if !antigravity.Capabilities().Sandbox {
		t.Fatal("the executor does not advertise process sandboxes")
	}
}
