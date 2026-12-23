package integration_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk"
)

// envPackageCommand is the command of a package this test binary serves
// (TestMain): it records its process environment in env.txt in its
// directory, where the host starts it, and serves the protocol. A package's
// environment is sanitized, so the command's name is what selects it. It
// also offers envPackageActions, and answers one with the opening it was given.
const envPackageCommand = "envpkg-extension"

func envPackage() *sdk.Extension {
	ext := sdk.New("envpkg", sdk.Version("1.0.0")).Family(protocol.Family{Type: "envpkg.started", ReDerivable: true})
	ext.Manifest.Provides.Actions = true
	ext.Manifest.Provides.SecretActions = true
	ext.Actions = func(context.Context, *sdk.Host, extension.ActionTarget) ([]extension.Action, error) {
		return envPackageActions, nil
	}
	ext.Act = func(_ context.Context, _ *sdk.Host, c extension.ActionCall) (extension.ActionPlan, error) {
		return extension.ActionPlan{Event: domain.Event{Type: "envpkg.started"}, Message: c.Opening}, nil
	}
	return ext
}

// envPackageActions set every field of an action between them.
var envPackageActions = []extension.Action{
	{ID: "start", Label: "Start", Prompt: "Which one?", Choices: []string{"new", "existing"}, Detail: "Starts a session.", Awaited: true, Opening: "What do you want to set up?"},
	{ID: "token", Label: "Give a token", Prompt: "token", Secret: "envpkg-token"},
}

func envPackageMain() int {
	if err := os.WriteFile("env.txt", []byte(strings.Join(os.Environ(), "\n")), 0o600); err != nil {
		return 1
	}
	if err := sdk.Serve(envPackage()); err != nil {
		return 1
	}
	return 0
}

// recordedEnv is the environment the package last started with.
func recordedEnv(t *testing.T, dir string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "env.txt"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(string(raw), "\n")
}

// TestPackageProcessEnvironment: the operator's grant
// (settings.extensions.<name>.pass_env, given to the host as
// Options.PassEnv) adds the daemon variables it names to the package's own
// process environment, on top of the sanitized baseline, and never a
// reserved one. An ungranted variable doesn't reach it (the negative
// control), and a changed grant is taken at the package's next start.
func TestPackageProcessEnvironment(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	e := newExtEnv(t)
	m := envPackage().Manifest
	m.Command = []string{envPackageCommand}
	f := e.install(m, self)
	environ := []string{"PATH=" + os.Getenv("PATH"), "SSH_AUTH_SOCK=/agent.sock", "DOCKER_HOST=tcp://d", "OS_TOKEN=secret", "GITHUB_TOKEN=secret"}

	// Negative control: with no grant, none of the daemon's variables
	// beyond the baseline reach the package.
	o := e.options(m.Name)
	o.Environ, o.Configure = environ, func() protocol.ConfigureParams { return protocol.ConfigureParams{} }
	plain := e.load(f, e.deps(), o)
	env := recordedEnv(t, f.Dir)
	for _, kv := range env {
		if strings.HasPrefix(kv, "SSH_AUTH_SOCK=") || strings.HasPrefix(kv, "DOCKER_HOST=") || strings.HasPrefix(kv, "OS_TOKEN=") || strings.HasPrefix(kv, "GITHUB_TOKEN=") {
			t.Fatalf("ungranted %s reached the package", kv)
		}
	}
	if got := plain.Process().PassedEnv(); len(got) != 0 {
		t.Fatalf("passed %v without a grant", got)
	}
	_ = plain.Process().Close()

	var grant atomic.Pointer[[]string]
	grant.Store(&[]string{"SSH_AUTH_SOCK", "OS_TOKEN", "UNSET_VARIABLE"})
	o.PassEnv = func() []string { return *grant.Load() }
	r := e.load(f, e.deps(), o)
	env = recordedEnv(t, f.Dir)
	if !slices.Contains(env, "SSH_AUTH_SOCK=/agent.sock") {
		t.Fatalf("the granted variable did not reach the package: %v", env)
	}
	for _, kv := range env {
		if strings.HasPrefix(kv, "DOCKER_HOST=") || strings.HasPrefix(kv, "OS_TOKEN=") || strings.HasPrefix(kv, "GITHUB_TOKEN=") || strings.HasPrefix(kv, "UNSET_VARIABLE=") {
			t.Fatalf("%s reached the package without a valid grant", kv)
		}
	}
	if got := r.Process().PassedEnv(); !slices.Equal(got, []string{"SSH_AUTH_SOCK"}) {
		t.Fatalf("passed %v, want SSH_AUTH_SOCK", got)
	}

	// A changed grant reaches the package at its next start, here a
	// restart after a crash.
	grant.Store(&[]string{"DOCKER_HOST"})
	crash(t, r)
	env = recordedEnv(t, f.Dir)
	if !slices.Contains(env, "DOCKER_HOST=tcp://d") || slices.Contains(env, "SSH_AUTH_SOCK=/agent.sock") {
		t.Fatalf("the restart did not take the current grant: %v", env)
	}
	if got := r.Process().PassedEnv(); !slices.Equal(got, []string{"DOCKER_HOST"}) {
		t.Fatalf("passed %v after the restart, want DOCKER_HOST", got)
	}
}

// TestPackageActionsArriveWhole: the host sees every field of the actions a
// package process lists, the opening message it asks for among them, and
// the package gets the opening a person gave (#1144).
func TestPackageActionsArriveWhole(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	e := newExtEnv(t)
	m := envPackage().Manifest
	m.Command = []string{envPackageCommand}
	o := e.options(m.Name)
	o.Configure = func() protocol.ConfigureParams { return protocol.ConfigureParams{} }
	p, ok := e.load(e.install(m, self), e.deps(), o).Actions()
	if !ok {
		t.Fatal("the package declares no actions")
	}
	target := extension.ActionTarget{Scope: domain.Scope{ID: extensionScope}}
	got, err := p.Actions(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, envPackageActions) {
		t.Fatalf("listed:\n got %+v\nwant %+v", got, envPackageActions)
	}
	opening := strings.Repeat("é", extension.MaxActionOpening)
	plan, err := p.Invoke(context.Background(), extension.ActionCall{Target: target, Action: "start", Input: "new", Opening: opening, Caller: extension.LocalOperator})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Message != opening {
		t.Fatalf("the package got an opening of %d bytes, want %d", len(plan.Message), len(opening))
	}
}
