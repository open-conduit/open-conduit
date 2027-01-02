package claudecode_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/extensions/claudecode"
	"github.com/open-conduit/open-conduit/protocol"
)

// TestCheck: claude_code runs --version once per binding binary, fails
// naming the bindings of one that doesn't run, and reads usage only for
// the logins of bindings that set usage, warning at 90%.
func TestCheck(t *testing.T) {
	x := claudecode.NewExtension()
	var reads []string
	x.StubChecks(func(_ context.Context, dir string) ([]claudecode.UsageWindow, error) {
		reads = append(reads, dir)
		if dir == "/broken" {
			return nil, errors.New("unreachable")
		}
		return []claudecode.UsageWindow{{Name: "5h", Used: 93, ResetsAt: time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)}}, nil
	}, func(_ context.Context, bin string) (string, error) {
		if bin == "/opt/missing" {
			return "", errors.New("not runnable")
		}
		return "2.1.0 (Claude Code)", nil
	})
	checks := x.Checks()
	if len(checks) < 2 || !checks[0].Offline || checks[0].Deep || !checks[1].Deep || checks[1].Offline {
		t.Fatalf("checks %+v, want an offline check and a deep one", checks)
	}
	binding := func(name, executor string, cfg map[string]any) protocol.CheckBinding {
		raw, _ := json.Marshal(cfg)
		return protocol.CheckBinding{Name: name, Executor: executor, Config: raw}
	}
	cfg := protocol.CheckConfig{Scopes: []protocol.CheckScope{{ID: "eng", Bindings: []protocol.CheckBinding{
		binding("agent", claudecode.Name, map[string]any{}),
		binding("watched", claudecode.Name, map[string]any{"usage": true}),
		binding("other", claudecode.Name, map[string]any{"usage": true, "env": map[string]string{"CLAUDE_CONFIG_DIR": "/broken"}}),
		binding("shell", "shell", map[string]any{"usage": true}),
	}}}}
	got := checks[0].Run(context.Background(), cfg)
	if got.Name != "claude-code" || got.Status != inproc.CheckWarn || got.Code != "usage_high" {
		t.Fatalf("check %+v, want a usage_high warning", got)
	}
	if !slices.Equal(reads, []string{"", "/broken"}) {
		t.Errorf("usage read for %q, want the default login and /broken", reads)
	}
	want := []string{"claude: 2.1.0 (Claude Code)", "usage 5h: 93% (resets 2026-11-03T12:00:00Z)", "usage (/broken) unknown"}
	if !slices.Equal(got.Items, want) {
		t.Errorf("items %q, want %q", got.Items, want)
	}

	cfg.Scopes[0].Bindings = []protocol.CheckBinding{binding("agent", claudecode.Name, map[string]any{"binary": "/opt/missing"})}
	got = checks[0].Run(context.Background(), cfg)
	if got.Status != inproc.CheckFail || got.Code != "claude_missing" || len(got.Items) != 1 || !strings.Contains(got.Items[0], "eng/agent") || !strings.Contains(got.Items[0], "install Claude Code") {
		t.Errorf("missing binary: %+v", got)
	}

	got = checks[0].Run(context.Background(), protocol.CheckConfig{})
	if got.Status != inproc.CheckInfo || got.Code != "not_configured" {
		t.Errorf("no bindings: %+v", got)
	}
}

// TestCheckContainerBindings: a binding whose container provider runs its
// version probe (Probed) is not looked for on the host, so with no host
// claude and only such bindings the check is info, not claude_missing; a
// host binding beside it is still run. A binding in a container whose
// provider runs no probe (ssh, a runner) is never looked for on the host
// either, since the host's claude says nothing about that machine: it is
// named as not checked. The control: the same binding on the host fails
// as missing.
func TestCheckContainerBindings(t *testing.T) {
	x := claudecode.NewExtension()
	var ran []string
	x.StubChecks(nil, func(_ context.Context, bin string) (string, error) {
		ran = append(ran, bin)
		if bin == "/opt/missing" {
			return "", errors.New("not runnable")
		}
		return "2.1.0 (Claude Code)", nil
	})
	check := x.Checks()[0]
	binding := func(name, isolation string, cfg map[string]any) protocol.CheckBinding {
		raw, _ := json.Marshal(cfg)
		return protocol.CheckBinding{Name: name, Executor: claudecode.Name, Config: raw, Isolation: isolation, Probed: isolation == protocol.IsolationContainer}
	}
	cfg := func(bs ...protocol.CheckBinding) protocol.CheckConfig {
		return protocol.CheckConfig{Scopes: []protocol.CheckScope{{ID: "eng", Bindings: bs}}}
	}

	got := check.Run(context.Background(), cfg(binding("boxed", protocol.IsolationContainer, map[string]any{"binary": "/opt/missing"})))
	if got.Status != inproc.CheckInfo || got.Code != "in_container" || len(ran) != 0 {
		t.Fatalf("container binding only: %+v, ran %q", got, ran)
	}
	if !slices.Equal(got.Items, []string{"in their container images, not on the host: eng/boxed"}) {
		t.Errorf("items %q", got.Items)
	}

	got = check.Run(context.Background(), cfg(binding("boxed", protocol.IsolationContainer, map[string]any{"binary": "/opt/missing"}), binding("agent", "", map[string]any{})))
	if got.Status != inproc.CheckOK || !slices.Equal(ran, []string{"claude"}) {
		t.Errorf("mixed: %+v, ran %q", got, ran)
	}

	got = check.Run(context.Background(), cfg(binding("boxed", "", map[string]any{"binary": "/opt/missing"})))
	if got.Status != inproc.CheckFail || got.Code != "claude_missing" {
		t.Errorf("control: the binding on the host is %+v, want claude_missing", got)
	}
	unprobed := binding("remote", protocol.IsolationContainer, map[string]any{"binary": "/opt/missing"})
	unprobed.Probed = false
	ran = nil
	got = check.Run(context.Background(), cfg(unprobed))
	if got.Status != inproc.CheckInfo || got.Code != "in_container" || len(ran) != 0 {
		t.Errorf("a container binding no provider probes is %+v, ran %q; want in_container without a host run", got, ran)
	}
	if !slices.Equal(got.Items, []string{"not checked: in containers whose provider tests no version, not on the host: eng/remote"}) {
		t.Errorf("unprobed items %q", got.Items)
	}
}

// TestLaunchNeeds: every confined launch writes its working directory and
// reaches the model's API, the provider's when the binding names one; a
// refused config needs nothing.
func TestLaunchNeeds(t *testing.T) {
	e := claudecode.Offline()
	if n := e.LaunchNeeds(json.RawMessage(`{}`)); !slices.Equal(n.Write, []string{"{workspace}"}) || !slices.Equal(n.Hosts, []string{"api.anthropic.com"}) {
		t.Errorf("default needs %+v", n)
	}
	if n := e.LaunchNeeds(json.RawMessage(`{"provider":{"base_url":"https://openrouter.ai/api","auth_token_secret":"router"}}`)); !slices.Equal(n.Hosts, []string{"openrouter.ai"}) {
		t.Errorf("provider needs %+v", n)
	}
	for _, name := range []string{"CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX"} {
		// Only the launch knows what the daemon's own variable says.
		if n := e.LaunchNeeds(json.RawMessage(`{"pass_env":["` + name + `"]}`)); len(n.Hosts) != 0 || !slices.Equal(n.Write, []string{"{workspace}"}) {
			t.Errorf("passing %s needs %+v", name, n)
		}
		if n := e.LaunchNeedsPassing(json.RawMessage(`{}`), []string{name}); len(n.Hosts) != 0 || !slices.Equal(n.Write, []string{"{workspace}"}) {
			t.Errorf("the binding passing %s needs %+v", name, n)
		}
	}
	// A launch asks for the API's own host whatever ANTHROPIC_BASE_URL says.
	if n := e.LaunchNeedsPassing(json.RawMessage(`{}`), []string{"HTTPS_PROXY", "ANTHROPIC_BASE_URL"}); !slices.Equal(n.Hosts, []string{"api.anthropic.com"}) {
		t.Errorf("the binding passing other variables needs %+v", n)
	}
	if n := e.LaunchNeeds(json.RawMessage(`{"pass_env":["HTTPS_PROXY"]}`)); !slices.Equal(n.Hosts, []string{"api.anthropic.com"}) {
		t.Errorf("passing another variable needs %+v", n)
	}
	if n := e.LaunchNeeds(json.RawMessage(`{"model":`)); len(n.Write)+len(n.Hosts) != 0 {
		t.Errorf("a refused config needs %+v", n)
	}
}

// TestVersionProbe: the probe is the binding's binary with --version and
// the PATH a container launch gives it, the binding's own when it sets one.
func TestVersionProbe(t *testing.T) {
	e := claudecode.Offline()
	argv, env := e.VersionProbe(json.RawMessage(`{}`))
	if !slices.Equal(argv, []string{"claude", "--version"}) || len(env) != 1 || !strings.HasPrefix(env[0], "PATH=/usr/local/sbin:") {
		t.Errorf("default probe %q %q", argv, env)
	}
	argv, env = e.VersionProbe(json.RawMessage(`{"binary":"/opt/claude/bin/claude","env":{"PATH":"/opt/claude/bin"}}`))
	if !slices.Equal(argv, []string{"/opt/claude/bin/claude", "--version"}) || !slices.Equal(env, []string{"PATH=/opt/claude/bin"}) {
		t.Errorf("configured probe %q %q", argv, env)
	}
	if argv, _ := e.VersionProbe(json.RawMessage(`{"model":`)); argv != nil {
		t.Errorf("a refused config probes %q", argv)
	}
}
