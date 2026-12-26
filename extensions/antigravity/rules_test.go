package antigravity_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/antigravity"
)

// TestRulesTheCLIWouldIgnore: 1.6.4 ignores each of these and says nothing, so
// config check refuses them, for what the agent may do and what it may not.
func TestRulesTheCLIWouldIgnore(t *testing.T) {
	for _, rule := range []string{"", "command", "command()", "command( )", "command(touch", "command(touch) x", " command(touch)", "command (touch)", "Command(touch)",
		"Bash(rm:*)", "shell(touch)", "command(regex:to(uch)", "command(regex:git (push|pull --force))"} {
		for field, mode := range map[string]string{"allow": antigravity.AcceptEdits, "deny": antigravity.AlwaysProceed} {
			config, _ := json.Marshal(map[string]any{"permission_mode": mode, field: []string{"command(git)", rule}})
			told := extension.ConfigDiagnostics(antigravity.ValidateConfig(config, nil))
			if len(told) != 1 || told[0].Path != "/"+field+"/1" || told[0].Code != "invalid_rule" || !strings.HasPrefix(told[0].Message, field+" ") {
				t.Errorf("%s %q: %+v", field, rule, told)
			}
		}
	}
}

// settingsOf are the settings a recorded launch was given.
func settingsOf(t *testing.T, call string) (s struct {
	Permissions *struct{ Allow, Deny []string }
}) {
	t.Helper()
	lines := strings.SplitN(call, "\n", 3)
	if lines[0] != "--settings" || json.Unmarshal([]byte(lines[1]), &s) != nil {
		t.Fatalf("no settings in\n%s", call)
	}
	return s
}

// TestDenyRules: the binding's deny rules reach the CLI in every mode, and don't
// cost a person those in the settings.json of the home the run has, whose place
// --settings takes. Where that file can't be read, nothing runs. An agent in a
// sandbox can't have the host read a file outside its home, and a container's
// home holds nobody's rules but the agent's own.
func TestDenyRules(t *testing.T) {
	t.Parallel()
	const theirs = `{"model":"m","permissions":{"allow":["command(ls)"],"deny":["command(sudo)","command(rm)"]}}`
	ours := []string{"command(git push)", "command(rm)"}
	both := append(slices.Clone(ours), "command(sudo)")
	for _, c := range []struct {
		name, settings string
		// where the run is: "", "sandbox" or "container".
		where string
		// linked has settings.json lead to a file elsewhere.
		linked bool
		config map[string]any
		want   []string
		allow  []string
		fails  bool
	}{
		{name: "none of the binding's", settings: theirs, config: map[string]any{}},
		{name: "no settings file", config: map[string]any{"deny": ours}, want: ours},
		{name: "an empty one", settings: "\n", config: map[string]any{"deny": ours}, want: ours},
		{name: "the operator's as well", settings: theirs, config: map[string]any{"deny": ours}, want: both},
		{name: "a file kept elsewhere", settings: theirs, linked: true, config: map[string]any{"deny": ours}, want: both},
		{name: "in another mode", settings: theirs, config: map[string]any{"deny": ours, "permission_mode": "accept-edits", "allow": []string{"command(git)"}}, want: both, allow: []string{"command(git)"}},
		{name: "comments", settings: "{ // mine\n" + theirs[1:], config: map[string]any{"deny": ours}, fails: true},
		{name: "comments and none of the binding's", settings: "{ // mine\n" + theirs[1:], config: map[string]any{}},
		{name: "sandboxed", settings: theirs, where: "sandbox", config: map[string]any{"deny": ours}, want: both},
		{name: "sandboxed, with a link out", settings: theirs, where: "sandbox", linked: true, config: map[string]any{"deny": ours}, fails: true},
		{name: "in a container", settings: theirs, where: "container", config: map[string]any{"deny": ours}, want: ours},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			home := filepath.Join(f.fake, "agy-home")
			file := filepath.Join(filepath.Dir(conversationsIn(t, home)), "settings.json")
			if c.linked {
				elsewhere := filepath.Join(f.fake, "elsewhere.json")
				if err := os.Symlink(elsewhere, file); err != nil {
					t.Fatal(err)
				}
				file = elsewhere
			}
			if c.settings != "" {
				if err := os.WriteFile(file, []byte(c.settings), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			r := request("work-d", "exec-d", f.config(c.config, map[string]string{"HOME": home}))
			switch c.where {
			case "sandbox":
				r.Context.Sandbox = &fakeSandbox{}
			case "container":
				r.Context.Container, r.Context.ContainerHome = &fakeBroker{}, home
			}
			res := run(t, f.executor(), r)
			if c.fails {
				if res.Outcome.Kind != domain.OutcomeFailed || !res.Permanent || data(t, res).Reason != "invalid_config" || !strings.Contains(res.Outcome.Summary, "settings.json") {
					t.Fatalf("%+v permanent %v", res.Outcome, res.Permanent)
				}
				if _, err := os.Stat(filepath.Join(f.fake, "call-1")); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("a turn ran")
				}
				return
			}
			if res.Outcome.Kind != domain.OutcomeHandoff {
				t.Fatalf("%+v", res.Outcome)
			}
			var allow, deny []string
			if p := settingsOf(t, f.read("call-1")).Permissions; p != nil {
				allow, deny = p.Allow, p.Deny
			}
			if !slices.Equal(deny, c.want) || !slices.Equal(allow, c.allow) {
				t.Fatalf("deny %q, allow %q, want %q and %q", deny, allow, c.want, c.allow)
			}
		})
	}
}

// TestDenyRulesHoldForAFollowUp: news that arrives mid-turn starts another turn
// under the same rules.
func TestDenyRulesHoldForAFollowUp(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	e, barrier := f.executor(), filepath.Join(f.fake, "go")
	h, err := e.Run(t.Context(), request("work-e", "exec-e", f.config(map[string]any{"deny": []string{"command(git push)"}}, map[string]string{"FAKE_BARRIER": barrier})))
	if err != nil {
		t.Fatal(err)
	}
	if err = waitFile(filepath.Join(f.fake, "started-1")); err != nil {
		t.Fatal(err)
	}
	if err = e.Inject(t.Context(), "exec-e", domain.Event{ID: "late", Type: "x.note", Data: domain.Payload{Data: []byte(`{"body":"more"}`)}}); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(barrier, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = h.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	if p := settingsOf(t, f.read("call-2")).Permissions; p == nil || !slices.Equal(p.Deny, []string{"command(git push)"}) {
		t.Fatalf("the follow-up turn has the rules %+v", p)
	}
}
