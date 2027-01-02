package claudecode_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/claudecode"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
)

func TestSharedExecutorConformance(t *testing.T) {
	h := newHarness(t)
	h.mode("review")
	r, _ := h.request("work/c", "exec-conformance", 1, nil)
	conformance.RunExecutor(t, func() extension.Executor { return h.executor() }, r)
}

// TestSharedUsageConformance: claude counts input read from and written to
// the prompt cache apart from the rest, and a session's running totals.
func TestSharedUsageConformance(t *testing.T) {
	h := newHarness(t)
	h.mode("review")
	env := map[string]any{"env": map[string]string{"FAKE_DIR": h.fake, "FAKE_USAGE": fmt.Sprint(conformance.UsageUncached, conformance.UsageOutput, conformance.UsageCacheRead, conformance.UsageCacheWrite)}}
	var turns []extension.RunRequest
	for i := range 3 {
		r, _ := h.request("work/u", "exec-usage-"+strconv.Itoa(i), 1, env)
		turns = append(turns, r)
	}
	conformance.RunExecutorUsage(t, conformance.UsageFixture{Executor: func() extension.Executor { return h.executor() }, Requests: turns})
}

// TestProviderRefusals: a brief rate limit is retried on the runtime's
// delays and holds no other turn; no credit and a bad key are for a person,
// so they say so and spend no retries; a provider that didn't answer is an
// outage. Versions of claude that don't give the HTTP status name the error
// instead, and none does for a connection that was cut off.
func TestProviderRefusals(t *testing.T) {
	for _, old := range []string{"", "1"} {
		for _, c := range []struct {
			mode, reason, summary string
			permanent             bool
		}{
			{"ratelimit", "rate_limit", "The model provider's rate limit was reached", false},
			{"credit", "no_credit", "The model provider's account is out of credit or at its spending limit", true},
			{"spendlimit", "no_credit", "The model provider's account is out of credit or at its spending limit", true},
			{"spendcap", "no_credit", "The model provider's account is out of credit or at its spending limit", true},
			{"badkey", "auth", "The model provider refused the API key", true},
			{"blocked", "endpoint_blocked", "The agent's sandbox blocked its connection to models.test, where the model is", true},
			{"overloaded", "provider_unavailable", "The model provider didn't answer", false},
			{"down", "provider_unavailable", "The model provider didn't answer", false},
			{"timeout", "provider_unavailable", "The model provider didn't answer", false},
			{"cut", "provider_unavailable", "The model provider didn't answer", false},
		} {
			if (c.mode == "timeout" || c.mode == "blocked" || c.mode == "spendcap") && old != "" {
				continue // Only the status, or the code beside it, says what it was.
			}
			t.Run(c.mode+old, func(t *testing.T) {
				h := newHarness(t)
				h.mode(c.mode)
				e := h.executor()
				env := map[string]any{"env": map[string]string{"FAKE_DIR": h.fake, "FAKE_OLD": old}}
				r, _ := h.request("work/r", "exec-r", 1, env)
				r.Answered = func() { t.Error("it said the provider answered") }
				res := h.run(e, r)
				if (res.Outage != nil) != (c.reason == "provider_unavailable") || res.Outage != nil && res.Outage.Service != "Anthropic" {
					t.Fatalf("outage %+v for %s", res.Outage, c.reason)
				}
				var d struct{ Reason, Detail, Remedy string }
				if err := json.Unmarshal(res.Outcome.Data.Data, &d); err != nil {
					t.Fatal(err)
				}
				if res.Outcome.Kind != domain.OutcomeFailed || res.Outcome.Summary != c.summary || d.Reason != c.reason || d.Detail == "" || d.Remedy == "" || res.RetryHint != nil || res.Permanent != c.permanent {
					t.Fatalf("%+v %s, hint %v, permanent %v", res.Outcome, res.Outcome.Data.Data, res.RetryHint, res.Permanent)
				}
				h.mode("review")
				next, _ := h.request("work/other", "exec-other", 1, env)
				if res := h.run(e, next); res.Outcome.Kind != domain.OutcomeHandoff {
					t.Fatalf("the refusal held another turn: %+v", res.Outcome)
				}
			})
		}
	}
}

// TestAnsweredAtTheFirstMessage: the host hears that the provider answered while
// the turn goes on, from the segment's own executor and from one that adopted it.
func TestAnsweredAtTheFirstMessage(t *testing.T) {
	for _, adopted := range []bool{false, true} {
		t.Run(fmt.Sprintf("adopted %v", adopted), func(t *testing.T) {
			h := newHarness(t)
			h.mode("review")
			tidy := `echo '{"type":"assistant","parent_tool_use_id":null,"message":{"model":"claude-x","content":[{"type":"text","text":"Looking."}]}}'
echo $$ > "$f/pid"
while [ ! -e "$f/release" ]; do [ -e "$f" ] || exit 1; sleep 0.05; done
`
			if err := os.WriteFile(filepath.Join(h.fake, "tidy"), []byte(tidy), 0o600); err != nil {
				t.Fatal(err)
			}
			answered := make(chan struct{}, 4)
			r, saved := h.request("work/a", "exec-a", 1, nil)
			if !adopted {
				r.Answered = func() { answered <- struct{}{} }
			}
			handle, err := h.executor().Run(context.Background(), r)
			if err != nil {
				t.Fatal(err)
			}
			waitFor(t, "the first message", func() bool { _, err := os.Stat(filepath.Join(h.fake, "pid")); return err == nil })
			if adopted {
				again, _ := h.request("work/a", "exec-a", 2, nil)
				again.Answered = func() { answered <- struct{}{} }
				if handle, err = h.executor().Recover(context.Background(), again, *saved); err != nil {
					t.Fatal(err)
				}
			}
			ended := make(chan extension.Result, 1)
			go func() { ended <- h.wait(handle) }()
			select {
			case <-answered:
			case res := <-ended:
				t.Fatalf("the turn ended first: %+v", res.Outcome)
			case <-time.After(20 * time.Second):
				t.Fatal("the host never heard")
			}
			if err := os.WriteFile(filepath.Join(h.fake, "release"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if res := <-ended; res.Outcome.Kind != domain.OutcomeHandoff || res.Outage != nil {
				t.Fatalf("%+v outage %+v", res.Outcome, res.Outage)
			}
			if len(answered) != 0 {
				t.Fatal("it said so again")
			}
		})
	}
}

// TestOtherBadRequestsAreRetried: a 400 that isn't about the account's credit
// or spend limit is an ordinary error, whether or not claude gives the status.
func TestOtherBadRequestsAreRetried(t *testing.T) {
	for _, old := range []string{"", "1"} {
		t.Run("badrequest"+old, func(t *testing.T) {
			h := newHarness(t)
			h.mode("badrequest")
			r, _ := h.request("work/b", "exec-b", 1, map[string]any{"env": map[string]string{"FAKE_DIR": h.fake, "FAKE_OLD": old}})
			res := h.run(h.executor(), r)
			var d struct{ Reason string }
			if err := json.Unmarshal(res.Outcome.Data.Data, &d); err != nil {
				t.Fatal(err)
			}
			if res.Outcome.Kind != domain.OutcomeFailed || d.Reason != "error" || res.Permanent {
				t.Fatalf("%+v %s, permanent %v", res.Outcome, res.Outcome.Data.Data, res.Permanent)
			}
		})
	}
}

// TestSharedStateSweeperConformance: a segment directory of an execution
// the host doesn't know is released, and a known one is kept.
func TestSharedStateSweeperConformance(t *testing.T) {
	h := newHarness(t)
	h.mode("review")
	known, _ := h.request("work/sk", "exec-sweep-known", 1, nil)
	unknown, _ := h.request("work/su", "exec-sweep-unknown", 1, nil)
	conformance.RunStateSweeper(t, func() conformance.StateSweepFixture {
		return conformance.StateSweepFixture{Executor: h.executor(), Known: known, Unknown: unknown}
	})
}

// TestSharedInjectConformance runs the generic inject acknowledgement case:
// the fake claude echoes the injected message (consumption), a retried
// dispatch is not written twice, a finished turn takes nothing more and the
// recorded proof survives recovery.
func TestSharedInjectConformance(t *testing.T) {
	h := newHarness(t)
	h.mode("wait")
	r, _ := h.request("work/ci", "exec-inject-conformance", 1, map[string]any{"env": map[string]string{"FAKE_DIR": h.fake, "FAKE_MESSAGES": "2"}})
	conformance.RunInjectExecutor(t, func() conformance.InjectFixture {
		return conformance.InjectFixture{Executor: h.executor(), Request: r,
			Ready: func() error {
				waitFor(t, "the turn started", func() bool { _, err := os.Stat(filepath.Join(h.fake, "started")); return err == nil })
				return nil
			},
			Finish: func() error {
				waitFor(t, "the echo", func() bool { _, err := os.Stat(filepath.Join(h.fake, "pid")); return err == nil })
				return os.WriteFile(filepath.Join(h.fake, "release"), nil, 0o600)
			}}
	})
}

func TestCapabilitiesAndBinding(t *testing.T) {
	h := newHarness(t)
	e := h.executor()
	caps := e.Capabilities()
	if !caps.Interrupt || !caps.Inject || !caps.Resume || !caps.Workspace || caps.Toolbelt != extension.ToolbeltMCP {
		t.Fatalf("capabilities %+v", caps)
	}
	if err := extension.ValidateBinding(domain.Binding{Name: "agent", Requires: domain.Capabilities{Toolbelt: "mcp", Inject: true, Workspace: true}}, e); err != nil {
		t.Fatal(err)
	}
	if err := extension.ValidateBinding(domain.Binding{Name: "agent", Requires: domain.Capabilities{Toolbelt: "cli"}}, e); err == nil {
		t.Fatal("a cli requirement bound to the MCP executor")
	}
}

func TestConfigValidation(t *testing.T) {
	e := newHarness(t).executor()
	for _, bad := range []string{
		`{"unknown":1}`, `{"permission_mode":"yolo"}`, `{"playbook":"../x"}`, `{"plugin_dir":"rel"}`,
		`{"env":{"OS_TOKEN":"x"}}`, `{"pass_env":["OS_ENDPOINT"]}`, `{"cold_turns":"draw"}`, `{"handoff_minutes":-1}`, `{"handoff_tokens":-1}`, `{"auto_compact_tokens":-5}`,
		`{"extra_args":["--mcp-config","x"]}`, `{"extra_args":["--resume"]}`, `{} {}`, `{"dir":"rel"}`, `{"dir":"/a/../b"}`,
	} {
		if err := e.ValidateConfig(json.RawMessage(bad), nil); !errors.Is(err, claudecode.ErrConfig) {
			t.Errorf("%s accepted: %v", bad, err)
		}
	}
	// Each refusal names its field and why (issue #576).
	for _, c := range []struct {
		config  string
		secrets []string
		path    string
		code    string
	}{
		{`{"extra_args":["--verbose","--mcp-config=/x.json"]}`, nil, "/extra_args/1", "reserved_argument"},
		{`{"secret_env":{"key":"ANTHROPIC_API_KEY"}}`, nil, "/secret_env/key", "secret_not_selected"},
		{`{"permision_mode":"plan"}`, nil, "/permision_mode", "unknown_field"},
		{`{"handoff_minutes":"55"}`, nil, "/handoff_minutes", "invalid_type"},
		{`{"env":{"OS_TOKEN":"x"}}`, nil, "/env/OS_TOKEN", "reserved_env"},
		{`{"cold_turns":"draw"}`, nil, "/cold_turns", "unknown_cold_turns"},
	} {
		err := e.ValidateConfig(json.RawMessage(c.config), c.secrets)
		ds := extension.ConfigDiagnostics(err)
		if !errors.Is(err, claudecode.ErrConfig) || len(ds) != 1 || ds[0].Path != c.path || ds[0].Code != c.code || strings.Contains(ds[0].Message, "/x.json") {
			t.Errorf("%s: %v %+v; want %s %s", c.config, err, ds, c.path, c.code)
		}
	}
	if e.ResourceMode(json.RawMessage(`{}`)) != "work" || e.ResourceMode(json.RawMessage(`{"workspace_mode":"clone"}`)) != "clone" {
		t.Error("the requested resource mode is not workspace_mode, work by default")
	}
	if err := e.ValidateConfig(json.RawMessage(`{"secret_env":{"key":"ANTHROPIC_API_KEY"}}`), nil); err == nil {
		t.Error("secret_env naming an unselected secret accepted")
	}
	if err := e.ValidateConfig(json.RawMessage(`{"secret_env":{"key":"ANTHROPIC_API_KEY"},"model":"sonnet","cold_turns":"resume"}`), []string{"key"}); err != nil {
		t.Errorf("valid config rejected: %v", err)
	}
	// The removed experiment's setting is still accepted for one release.
	if err := e.ValidateConfig(json.RawMessage(`{"handoff_share":0.5}`), nil); err != nil {
		t.Errorf("handoff_share rejected: %v", err)
	}
	if err := e.ValidateConfig(nil, nil); err != nil {
		t.Errorf("an empty config takes every default: %v", err)
	}
	// A turn is declared under the core schema; source-named schemas from
	// earlier setups read as it, and other schemas are kept.
	for in, want := range map[string]string{`{}`: domain.TurnSchema, `{"status_schema":"github.status.v1"}`: domain.TurnSchema, `{"status_schema":"linear.status.v1"}`: domain.TurnSchema, `{"status_schema":"acme.result.v2"}`: "acme.result.v2"} {
		if c, err := claudecode.ParseConfig([]byte(in)); err != nil || c.StatusSchema != want {
			t.Errorf("%s: status schema %q (%v), want %q", in, c.StatusSchema, err, want)
		}
	}
	if c, err := claudecode.ParseConfig([]byte(`{"asks":{"review":""}}`)); err != nil || c.Asks["review"] != "" || c.Asks["help"] != "an answer" {
		t.Errorf("asks: %v (%v)", c.Asks, err)
	}
	if err := e.ValidateConfig(json.RawMessage(`{"asks":{"Not a status":"x"}}`), nil); err == nil {
		t.Error("asks of no possible status accepted")
	}
}

// TestHostTokenFile points the MCP server at the host-kept token file and
// leaves that file to the host.
func TestHostTokenFile(t *testing.T) {
	h := newHarness(t)
	h.mode("review")
	e := h.executor()
	r, _ := h.request("work/1", "exec-1", 1, nil)
	file := filepath.Join(t.TempDir(), "token", "token")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("tok-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.Context.ToolbeltEndpoint, r.Context.ToolbeltToken, r.Context.ToolbeltTokenFile = "unix:///tmp/x.sock", "tok-1", file
	h.run(e, r)
	inv := h.invocations()
	b, err := os.ReadFile(strings.TrimPrefix(inv[0][strings.Index(inv[0], "mcp="):], "mcp="))
	if err != nil {
		t.Fatal(err)
	}
	var mcp struct {
		Servers map[string]struct{ Env map[string]string } `json:"mcpServers"`
	}
	if err = json.Unmarshal(b, &mcp); err != nil {
		t.Fatal(err)
	}
	if got := mcp.Servers[claudecode.MCPServerName].Env["OS_TOKEN_FILE"]; got != file {
		t.Fatalf("OS_TOKEN_FILE = %q, want the host's %q", got, file)
	}
	if _, err = os.Stat(file); err != nil {
		t.Fatalf("the executor removed the host's token file: %v", err)
	}
}

// TestPlaybookDefault checks that a binding naming no playbook (or "-")
// starts its turns on the rendered input alone, with no skill. The control:
// a binding that names one starts on it.
func TestPlaybookDefault(t *testing.T) {
	for _, c := range []struct {
		name, playbook, want, setting string
	}{
		{"none", "", "12\n\n## Already waiting", "-"},
		{"dash", "-", "12\n\n## Already waiting", "-"},
		{"named", "review-pr", "/open-conduit:review-pr 12\n\n## Already waiting", "review-pr"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			h.mode("review")
			e := h.executorWith(func(*claudecode.Options) {})
			r, _ := h.request("work/1", "exec-1", 1, map[string]any{"playbook": c.playbook})
			h.run(e, r)
			if p := h.prompts(); len(p) != 1 || !strings.HasPrefix(p[0], c.want) {
				t.Fatalf("prompt %q, want prefix %q", p, c.want)
			}
			if got := settingOf(e.Settings(r.Context.Config.Data), "playbook"); got != c.setting {
				t.Fatalf("playbook setting %v", got)
			}
		})
	}
}

func settingOf(s []extension.Setting, name string) any {
	for _, x := range s {
		if x.Name == name {
			return x.Value
		}
	}
	return nil
}

// TestTurnInvocationEnvironmentAndResult checks the first turn: a fresh
// session on the work-issue playbook with the rendered input, the MCP
// toolbelt configuration (credential in a replaceable file, never in
// claude's environment), the sanitized environment with the API key only
// from a selected secret, and the structured outcome, usage and artifacts.
func TestTurnInvocationEnvironmentAndResult(t *testing.T) {
	h := newHarness(t)
	h.mode("review")
	e := h.executor()
	r, saved := h.request("work/1", "exec-1", 1, map[string]any{"secret_env": map[string]string{"key": "ANTHROPIC_API_KEY"}})
	r.Context.Secrets = map[string]string{"key": "sk-from-secret"}
	r.Context.ToolbeltEndpoint, r.Context.ToolbeltToken = "unix:///tmp/x.sock", "tok-1"
	res := h.run(e, r)
	if saved.Schema != claudecode.RecoverySchema {
		t.Fatalf("recovery metadata %+v", saved)
	}
	if res.Outcome.Kind != domain.OutcomeHandoff || res.Outcome.Summary != "turn 1" || res.Outcome.Data.Schema != domain.TurnSchema {
		t.Fatalf("outcome %+v", res.Outcome)
	}
	d := dataOf(t, res)
	if d.Status != "review" || d.Asks != "a review" || d.Reason != "status" || d.Kind != "start" || d.ToolCalls != 2 || d.ModelCalls != 2 || d.Models[0] != "claude-x" {
		t.Fatalf("data %+v", d)
	}
	if strings.Contains(string(res.Outcome.Data.Data), "note 1") || strings.Contains(string(res.Outcome.Data.Data), "session") {
		t.Fatalf("private continuity leaked into the outcome: %s", res.Outcome.Data.Data)
	}
	if res.Usage.Cost == nil || *res.Usage.Cost != 0.5 || res.Usage.Currency != "USD" || *res.Usage.InputTokens != 113 || *res.Usage.CachedTokens != 100 {
		t.Fatalf("usage %+v", res.Usage)
	}
	if d.Transcript == "" || len(res.Artifacts) == 0 || !strings.Contains(string(h.art.data[d.Transcript]), `"type":"result"`) {
		t.Fatalf("transcript artifact %q %+v", d.Transcript, res.Artifacts)
	}
	inv := h.invocations()
	if len(inv) != 1 || !strings.Contains(inv[0], "resume=0") || !strings.Contains(inv[0], "mcp="+h.state) {
		t.Fatalf("invocation %v", inv)
	}
	prompts := h.prompts()
	if len(prompts) != 1 || !strings.HasPrefix(prompts[0], "/open-conduit:work-issue 12\n\n## Already waiting\n\n### github.comment.human (issue) #12 by alice") || !strings.Contains(prompts[0], "please fix") {
		t.Fatalf("prompt %q", prompts)
	}
	env, _ := os.ReadFile(filepath.Join(h.fake, "env"))
	got := string(env)
	if !strings.Contains(got, "ANTHROPIC_API_KEY=sk-from-secret") || strings.Contains(got, "ambient") || strings.Contains(got, "CLAUDECODE") || strings.Contains(got, "CLAUDE_CODE_ENTRYPOINT") || strings.Contains(got, "UNRELATED") {
		t.Fatalf("environment:\n%s", got)
	}
	if strings.Contains(got, "OS_TOKEN") || strings.Contains(got, "OS_ENDPOINT") || !strings.Contains(got, "OS_WORK_ID=work/1") || !strings.Contains(got, "OS_EXECUTION_ID=exec-1") {
		t.Fatalf("toolbelt credentials or identity in claude's environment:\n%s", got)
	}
	// The MCP server definition names `os mcp`, the endpoint and the credential
	// file, never the token itself.
	mcpPath := strings.TrimPrefix(inv[0][strings.Index(inv[0], "mcp="):], "mcp=")
	b, err := os.ReadFile(mcpPath)
	if err != nil {
		t.Fatal(err)
	}
	var mcp struct {
		Servers map[string]struct {
			Command string
			Args    []string
			Env     map[string]string
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(b, &mcp); err != nil {
		t.Fatal(err)
	}
	srv := mcp.Servers[claudecode.MCPServerName]
	if filepath.Base(srv.Command) != "os" || len(srv.Args) != 1 || srv.Args[0] != "mcp" || srv.Env["OS_ENDPOINT"] != "unix:///tmp/x.sock" || srv.Env["OS_TOKEN_FILE"] == "" || strings.Contains(string(b), "tok-1") {
		t.Fatalf("mcp config %s", b)
	}
	if _, err := os.Stat(srv.Env["OS_TOKEN_FILE"]); !os.IsNotExist(err) {
		t.Fatalf("the token file outlived the segment: %v", err)
	}
	rec := h.store.record(t, "work/1")
	if rec["session"] == "" || rec["handoff"] != "note 1" || rec["turns"] != float64(1) {
		t.Fatalf("continuity %v", rec)
	}
}

// TestLargeSessionHandsOff: a warm session whose last turn ended with more
// context than handoff_tokens starts afresh from the note, a smaller one
// resumes, and handoff_tokens 0 turns the size handoff off. Only the main
// thread's last call counts, not a subagent's.
func TestLargeSessionHandsOff(t *testing.T) {
	h := newHarness(t)
	h.mode("review")
	e := h.executor()
	cfg := map[string]any{}
	turn := func(n int) {
		t.Helper()
		r, _ := h.request("work/9", "exec-9-"+strconv.Itoa(n), 1, cfg)
		h.run(e, r)
		h.clock.Advance(5 * time.Minute)
	}
	session := func() string { return h.store.record(t, "work/9")["session"].(string) }
	last := func() map[string]any {
		turns := h.reports.named("agent_turn")
		return turns[len(turns)-1]
	}

	h.context(300_000)
	turn(1)
	first := session()
	if last()["context_tokens"] != float64(300_000) && last()["context_tokens"] != int64(300_000) {
		t.Fatalf("context telemetry %v", last())
	}
	// Under the default 400k: the warm session resumes.
	h.context(450_000)
	turn(2)
	if session() != first || !strings.Contains(h.invocations()[1], "resume=1") {
		t.Fatalf("a small warm session didn't resume: %v", h.invocations())
	}
	// Over it: a fresh session from the note, though the cache is warm.
	h.context(1000)
	turn(3)
	fresh := session()
	if fresh == first || !strings.Contains(h.invocations()[2], "session="+fresh+" resume=0") {
		t.Fatalf("a large session didn't hand off: %v", h.invocations())
	}
	if p := h.prompts()[2]; !strings.HasPrefix(p, "/open-conduit:work-issue 12 handoff\n\n## Handoff from your last session\n\nnote 2") {
		t.Fatalf("handoff prompt %q", p)
	}
	if l := last(); l["handoff"] != true || l["handoff_reason"] != "size" {
		t.Fatalf("handoff telemetry %v", l)
	}
	// handoff_tokens 0 turns it off.
	cfg["handoff_tokens"] = 0
	h.context(900_000)
	turn(4)
	turn(5)
	if session() != fresh || !strings.Contains(h.invocations()[4], "session="+fresh+" resume=1") {
		t.Fatalf("handoff_tokens 0 still handed off: %v", h.invocations())
	}
}

// TestAutoCompactTokens: auto_compact_tokens reaches claude as
// CLAUDE_CODE_AUTO_COMPACT_WINDOW (600000 by default), 0 leaves Claude
// Code's own, and the binding's env overrides it.
func TestAutoCompactTokens(t *testing.T) {
	h := newHarness(t)
	h.mode("review")
	e := h.executor()
	for i, c := range []struct {
		cfg  map[string]any
		want string
	}{
		{map[string]any{}, "CLAUDE_CODE_AUTO_COMPACT_WINDOW=600000"},
		{map[string]any{"auto_compact_tokens": 250000}, "CLAUDE_CODE_AUTO_COMPACT_WINDOW=250000"},
		{map[string]any{"auto_compact_tokens": 0}, ""},
		{map[string]any{"env": map[string]string{"FAKE_DIR": h.fake, "CLAUDE_CODE_AUTO_COMPACT_WINDOW": "123"}}, "CLAUDE_CODE_AUTO_COMPACT_WINDOW=123"},
	} {
		r, _ := h.request("work/ac"+strconv.Itoa(i), "exec-ac-"+strconv.Itoa(i), 1, c.cfg)
		h.run(e, r)
		env, _ := os.ReadFile(filepath.Join(h.fake, "env"))
		got := ""
		for _, line := range strings.Split(string(env), "\n") {
			if strings.HasPrefix(line, "CLAUDE_CODE_AUTO_COMPACT_WINDOW=") {
				got = line
			}
		}
		if got != c.want {
			t.Errorf("%v: got %q, want %q", c.cfg, got, c.want)
		}
	}
}

// TestResumedFreshAndColdTurns checks, through the executor, that a warm turn
// resumes with its own cumulative usage delta; a cold turn starts a fresh
// session from the note and keeps the old one (cold_turns: handoff, the
// default); with cold_turns: resume a cold turn resumes; attaching forces the
// next turn to resume; and terminal Work's continuity is released.
func TestResumedFreshAndColdTurns(t *testing.T) {
	h := newHarness(t)
	h.mode("review")
	e := h.executor()
	cfg := map[string]any{}
	turn := func(n int) extension.Result {
		t.Helper()
		r, _ := h.request("work/8", "exec-8-"+strconv.Itoa(n), 1, cfg)
		return h.run(e, r)
	}
	cold := func() { h.clock.Advance(2 * time.Hour) }
	session := func() string { return h.store.record(t, "work/8")["session"].(string) }

	turn(1)
	first := session()
	if h.store.record(t, "work/8")["handoff"] != "note 1" {
		t.Fatal("the handoff note wasn't kept")
	}

	// A warm session resumes, measuring its own turn.
	h.clock.Advance(10 * time.Minute)
	warm := turn(2)
	if inv := h.invocations(); !strings.Contains(inv[1], "session="+first+" resume=1") {
		t.Fatalf("a warm turn didn't resume: %v", inv)
	}
	if d := dataOf(t, warm); d.Kind != "events" || d.Tokens.CacheRead != 100 || d.Tokens.Input != 10 || math.Abs(*warm.Usage.Cost-0.5) > 1e-9 {
		t.Fatalf("a resumed turn's usage is not its own: %+v %+v", d.Tokens, warm.Usage)
	}
	if !strings.HasPrefix(h.prompts()[1], "/open-conduit:work-issue 12 events\n\n## Since your last turn") {
		t.Fatalf("warm prompt %q", h.prompts()[1])
	}

	// A cold one starts afresh from the note.
	cold()
	turn(3)
	fresh := session()
	if fresh == first || !strings.Contains(h.invocations()[2], "session="+fresh+" resume=0") {
		t.Fatalf("a cold turn didn't start a fresh session: %v", h.invocations())
	}
	p := h.prompts()[2]
	if !strings.HasPrefix(p, "/open-conduit:work-issue 12 handoff\n\n## Handoff from your last session\n\nnote 2") || !strings.Contains(p, "please fix") {
		t.Fatalf("the fresh session lacks the handoff or the events:\n%s", p)
	}
	rec := h.store.record(t, "work/8")
	if past := rec["past_sessions"].([]any); len(past) != 1 || past[0] != first {
		t.Fatalf("earlier sessions %v", past)
	}
	turns := h.reports.named("agent_turn")
	if last := turns[len(turns)-1]; last["handoff"] != true || last["session"] != fresh {
		t.Fatalf("turn telemetry %v", last)
	}

	// With cold_turns: resume, a cold one resumes.
	cfg["cold_turns"] = "resume"
	cold()
	turn(4)
	if session() != fresh || !strings.Contains(h.invocations()[3], "session="+fresh+" resume=1") {
		t.Fatalf("a cold turn set to resume: %v", h.invocations())
	}
	delete(cfg, "cold_turns")

	// Attach is the public optional executor surface; Work without a
	// session has nothing to attach to.
	var attacher extension.AttachExecutor = e
	if _, err := attacher.Attach(context.Background(), "work/none"); !errors.Is(err, extension.ErrNothingToAttach) {
		t.Fatalf("attach without a session: %v", err)
	}
	// After the operator attaches, the next turn resumes even when cold.
	spec, err := e.Attach(context.Background(), "work/8")
	if err != nil || spec.Argv[0] != h.binary || spec.Argv[1] != "--resume" || spec.Argv[2] != fresh || spec.Dir == "" {
		t.Fatalf("attach %+v %v", spec, err)
	}
	cold()
	turn(5)
	if !strings.Contains(h.invocations()[4], "session="+fresh+" resume=1") {
		t.Fatalf("a turn after attaching didn't resume: %v", h.invocations())
	}

	h.mode("finished")
	res := turn(6)
	if res.Outcome.Kind != domain.OutcomeCompleted || dataOf(t, res).Status != "finished" {
		t.Fatalf("a finished turn %+v", res.Outcome)
	}
	// Terminal Work's continuity is released.
	if _, err := e.Maintain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rec := h.store.record(t, "work/8"); len(rec) == 0 {
		t.Fatal("a live Work's continuity was released")
	}
	h.store.setWork(domain.Work{ID: "work/8", ScopeID: "eng", State: domain.WorkCompleted})
	if _, err := e.Maintain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rec := h.store.record(t, "work/8"); len(rec) != 0 {
		t.Fatalf("continuity outlived its Work: %v", rec)
	}
}

// TestColdSessionWithoutANote (#1986): a session whose last turn left no note is
// left for a fresh one when it is cold or large, if that turn left nothing
// pending. A daily job, which has nothing to pass on, would otherwise resume the
// same ever-longer session every day.
func TestColdSessionWithoutANote(t *testing.T) {
	for _, tc := range []struct {
		name, mode, context string
		idle                time.Duration
		attach              bool
		reason              string
	}{
		{name: "finished and cold", mode: "finished", idle: 24 * time.Hour, reason: "cold"},
		{name: "done and cold", mode: "done", idle: 24 * time.Hour, reason: "cold"},
		{name: "finished and large", mode: "finished", context: "500000", reason: "size"},
		{name: "finished and warm", mode: "finished"},
		{name: "still in review", mode: "review", idle: 24 * time.Hour},
		{name: "attached to since", mode: "finished", idle: 24 * time.Hour, attach: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.mode(tc.mode)
			for name, text := range map[string]string{"nonote": "", "context": tc.context} {
				if name == "nonote" || text != "" {
					if err := os.WriteFile(filepath.Join(h.fake, name), []byte(text), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			e := h.executor()
			turn := func(n int) {
				r, _ := h.request("work/daily", "exec-daily-"+strconv.Itoa(n), 1, nil)
				h.run(e, r)
			}
			turn(1)
			if tc.attach {
				if _, err := e.Attach(context.Background(), "work/daily"); err != nil {
					t.Fatal(err)
				}
			}
			h.clock.Advance(tc.idle)
			turn(2)
			want, start := " resume=1", "/open-conduit:work-issue 12 events\n\n## Since your last turn"
			if tc.reason != "" {
				want, start = " resume=0", "/open-conduit:work-issue 12 handoff\n\n## Handoff from your last session\n\n(Your last session finished what it had to do and left no note.)\n\n## Since your last turn"
			}
			if inv := h.invocations(); !strings.Contains(inv[1], want) {
				t.Fatalf("invocations %v, want%s", inv, want)
			}
			if p := h.prompts()[1]; !strings.HasPrefix(p, start) || !strings.Contains(p, "please fix") {
				t.Fatalf("prompt %q, want prefix %q", p, start)
			}
		})
	}
}

// TestColdDecisionSurvivesRestart covers continuity across restart: the
// decision is recorded before launch, so an executor restarted while a cold
// handoff turn runs adopts it; and a decision whose launch never finished is
// taken over by the next segment instead of deciding again.
func TestColdDecisionSurvivesRestart(t *testing.T) {
	h := newHarness(t)
	h.mode("review")
	first := h.executor()
	r, _ := h.request("work/9", "exec-9-1", 1, nil)
	h.run(first, r)
	original := h.store.record(t, "work/9")["session"].(string)

	// The cold turn hands off and still runs when the daemon goes away.
	h.clock.Advance(2 * time.Hour)
	h.mode("wait")
	r2, saved := h.request("work/9", "exec-9-2", 1, nil)
	if _, err := first.Run(context.Background(), r2); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the cold turn running", func() bool { _, err := os.Stat(filepath.Join(h.fake, "pid")); return err == nil })
	pending := h.store.record(t, "work/9")["pending"].(map[string]any)
	if pending["kind"] != "handoff" || pending["session"] == original {
		t.Fatalf("decision not recorded before launch: %v", pending)
	}

	// A new instance adopts at a higher epoch.
	second := h.executor()
	r2.Execution.Lease.Epoch = 2
	r2.Context.ToolbeltToken = "tok-2"
	adopted, err := second.Recover(context.Background(), r2, *saved)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.fake, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	res := h.wait(adopted)
	if res.Outcome.Kind != domain.OutcomeHandoff {
		t.Fatalf("adopted outcome %+v", res.Outcome)
	}
	rec := h.store.record(t, "work/9")
	if rec["session"] != pending["session"] || rec["turns"] != float64(2) || rec["pending"] != nil {
		t.Fatalf("continuity after adoption %v", rec)
	}

	// A decision whose launch never finished (a crash after recording it) is
	// reused: the same session resumes though the turn is cold.
	os.Remove(filepath.Join(h.fake, "release"))
	os.Remove(filepath.Join(h.fake, "pid"))
	h.mode("review")
	h.store.edit(t, "work/9", func(m map[string]any) {
		m["pending"] = map[string]any{"execution": "exec-9-crashed", "segment": "x", "session": rec["session"], "kind": "events", "started_at": h.clock.Now()}
	})
	h.clock.Advance(2 * time.Hour)
	third := h.executor()
	r3, _ := h.request("work/9", "exec-9-3", 1, nil)
	h.run(third, r3)
	if inv := h.invocations(); !strings.Contains(inv[len(inv)-1], "session="+rec["session"].(string)+" resume=1") {
		t.Fatalf("taken-over decision did not resume its session: %v", inv)
	}
}

// TestExperimentRecordsAreIgnored: continuity written while the handoff
// experiment ran (a trial, feedback questions, a drawn arm) still loads, and
// a Work that ends releases it.
func TestExperimentRecordsAreIgnored(t *testing.T) {
	h := newHarness(t)
	h.mode("review")
	e := h.executor()
	r, _ := h.request("work/d", "exec-d-1", 1, nil)
	h.run(e, r)
	h.store.edit(t, "work/d", func(m map[string]any) {
		m["trial"] = map[string]any{"id": "work/d-2", "arm": "resume", "started_at": h.clock.Now(), "turns": 1}
		m["feedback"] = []any{map[string]any{"intent": "claude-code/handoff-feedback/x/y", "arm": "resume", "state": "watching", "ref": "comment-1"}}
	})
	h.clock.Advance(10 * time.Minute)
	r2, _ := h.request("work/d", "exec-d-2", 1, nil)
	if res := h.run(e, r2); res.Outcome.Kind != domain.OutcomeHandoff {
		t.Fatalf("a turn on an experiment record: %+v", res.Outcome)
	}
	if inv := h.invocations(); !strings.Contains(inv[1], "resume=1") {
		t.Fatalf("the warm turn didn't resume: %v", inv)
	}
	h.store.setWork(domain.Work{ID: "work/d", ScopeID: "eng", State: domain.WorkCancelled})
	if _, err := e.Maintain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rec := h.store.record(t, "work/d"); len(rec) != 0 {
		t.Fatalf("continuity outlived its cancelled Work: %v", rec)
	}
}

// TestInterjection hands an accepted input to the running turn; claude echoes
// it back, which is recorded as consumed. A finished turn takes no more.
func TestInterjection(t *testing.T) {
	h := newHarness(t)
	h.mode("review")
	e := h.executor()
	cfg := map[string]any{"env": map[string]string{"FAKE_DIR": h.fake, "FAKE_MESSAGES": "2"}}
	r, _ := h.request("work/i", "exec-i", 1, cfg)
	r.Render = func(_ context.Context, e domain.Event) (string, bool) {
		return "### In its owner's words: " + string(e.Data.Data), true
	}
	handle, err := e.Run(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the turn started", func() bool { _, err := os.Stat(filepath.Join(h.fake, "started")); return err == nil })
	ev := domain.Event{ID: "ev-more", Type: "github.comment.human", Data: domain.Payload{Data: json.RawMessage(`{"author":"bob","body":"also the footer"}`)}}
	if err := e.Inject(context.Background(), "exec-i", ev); err != nil {
		t.Fatal(err)
	}
	res := h.wait(handle)
	d := dataOf(t, res)
	if d.Injected == nil || d.Injected.Accepted != 1 || d.Injected.Consumed != 1 {
		t.Fatalf("injection %+v", d.Injected)
	}
	if !slices.Equal(res.ConsumedInputs, []domain.ID{"ev-exec-i", "ev-more"}) {
		t.Fatalf("consumption proof %+v", res.ConsumedInputs)
	}
	if p := h.prompts(); len(p) != 2 || !strings.HasPrefix(p[1], "## Arrived during this turn") || !strings.HasSuffix(p[1], "\n\n### In its owner's words: "+string(ev.Data.Data)) {
		t.Fatalf("interjection %q", p)
	}
	if err := e.Inject(context.Background(), "exec-i", ev); !errors.Is(err, claudecode.ErrNotAccepting) {
		t.Fatalf("a finished turn took a message: %v", err)
	}
	if err := e.Inject(context.Background(), "unknown", ev); !errors.Is(err, claudecode.ErrUnknownExecution) {
		t.Fatalf("an unknown execution took a message: %v", err)
	}
}

// TestInterjectionEchoedAsTheTurnEnds: claude echoes an injected input and
// ends its turn at once, before the follower polls its output again (the
// follower is held back here, so this is deterministic). Settling the turn
// still finds the echo, so the input is reported consumed and core does not
// start another attempt to present it (hosted CI run 40293639876).
func TestInterjectionEchoedAsTheTurnEnds(t *testing.T) {
	release := make(chan struct{})
	defer claudecode.HoldFollowers(release)()
	defer close(release)
	h := newHarness(t)
	h.mode("review")
	e := h.executor()
	cfg := map[string]any{"env": map[string]string{"FAKE_DIR": h.fake, "FAKE_MESSAGES": "2"}}
	r, _ := h.request("work/e", "exec-e", 1, cfg)
	handle, err := e.Run(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the turn started", func() bool { _, err := os.Stat(filepath.Join(h.fake, "started")); return err == nil })
	ev := domain.Event{ID: "ev-last", Type: "github.comment.human", Data: domain.Payload{Data: json.RawMessage(`{"author":"bob","body":"one last thing"}`)}}
	if err := e.Inject(context.Background(), "exec-e", ev); err != nil {
		t.Fatal(err)
	}
	res := h.wait(handle)
	if d := dataOf(t, res); d.Injected == nil || d.Injected.Accepted != 1 || d.Injected.Consumed != 1 {
		t.Fatalf("injection %+v", d.Injected)
	}
	if !slices.Equal(res.ConsumedInputs, []domain.ID{"ev-exec-e", "ev-last"}) {
		t.Fatalf("consumption proof %+v", res.ConsumedInputs)
	}
}

// TestTakenIn (#1146): what a running turn has echoed is known at once, without
// waiting for the follower (held back here), and only once claude echoes it.
func TestTakenIn(t *testing.T) {
	release := make(chan struct{})
	defer claudecode.HoldFollowers(release)()
	defer close(release)
	h := newHarness(t)
	h.mode("wait")
	e := h.executor()
	cfg := map[string]any{"env": map[string]string{"FAKE_DIR": h.fake, "FAKE_MESSAGES": "2"}}
	r, _ := h.request("work/t", "exec-t", 1, cfg)
	handle, err := e.Run(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the turn started", func() bool { _, err := os.Stat(filepath.Join(h.fake, "started")); return err == nil })
	takenIn := func(id domain.ID) []domain.ID {
		ids, err := e.TakenIn(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		return ids
	}
	if ids := takenIn("exec-t"); len(ids) != 0 {
		t.Fatalf("took in %v before anything was injected", ids)
	}
	for _, id := range []domain.ID{"ev-seen", "ev-unread"} {
		ev := domain.Event{ID: id, Type: "github.comment.human", Data: domain.Payload{Data: json.RawMessage(`{"author":"bob","body":"` + string(id) + `"}`)}}
		if err := e.Inject(context.Background(), "exec-t", ev); err != nil {
			t.Fatal(err)
		}
	}
	// The fake reads one injected message, then holds the turn open.
	waitFor(t, "the turn holds", func() bool { _, err := os.Stat(filepath.Join(h.fake, "pid")); return err == nil })
	if ids := takenIn("exec-t"); len(ids) != 1 || ids[0] != "ev-seen" {
		t.Fatalf("took in %v, want only what was echoed", ids)
	}
	if ids := takenIn("unknown"); len(ids) != 0 {
		t.Fatalf("an unknown execution took in %v", ids)
	}
	if err := os.WriteFile(filepath.Join(h.fake, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if res := h.wait(handle); !slices.Equal(res.ConsumedInputs, []domain.ID{"ev-exec-t", "ev-seen"}) {
		t.Fatalf("consumption proof %v", res.ConsumedInputs)
	}
}

func TestFailedTurnsAndInterrupt(t *testing.T) {
	h := newHarness(t)
	h.mode("error")
	e := h.executor()
	r, _ := h.request("work/f", "exec-f-1", 1, nil)
	res := h.run(e, r)
	if res.Outcome.Kind != domain.OutcomeFailed || !strings.Contains(res.Outcome.Summary, "claude exited 1 without a result: boom") || res.RetryHint != nil {
		t.Fatalf("failure %+v", res)
	}
	// An unparseable binding config fails without a process.
	bad, _ := h.request("work/f", "exec-f-2", 1, nil)
	bad.Context.Config.Data = json.RawMessage(`{"nope":true}`)
	if res := h.run(e, bad); res.Outcome.Kind != domain.OutcomeFailed || dataOf(t, res).Reason != "invalid_config" {
		t.Fatalf("invalid config %+v", res.Outcome)
	}
	// A missing binary is a structured failure too.
	missing, _ := h.request("work/f", "exec-f-3", 1, map[string]any{"binary": filepath.Join(h.root, "no-such-claude")})
	if res := h.run(e, missing); res.Outcome.Kind != domain.OutcomeFailed || !strings.Contains(res.Outcome.Summary, "without a result") {
		t.Fatalf("missing binary %+v", res.Outcome)
	}
	// Interrupt stops a running turn and reports it.
	h.mode("wait")
	r4, _ := h.request("work/f", "exec-f-4", 1, nil)
	handle, err := e.Run(context.Background(), r4)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "running", func() bool { _, err := os.Stat(filepath.Join(h.fake, "pid")); return err == nil })
	b, _ := os.ReadFile(filepath.Join(h.fake, "pid"))
	// Kill(0, 0) signals the test's own group and always succeeds, so a
	// pid that didn't parse would wait out the deadline below.
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 1 {
		t.Fatalf("fake claude pid %q: %v", b, err)
	}
	if err := e.Interrupt(context.Background(), "exec-f-4"); err != nil {
		t.Fatal(err)
	}
	res = h.wait(handle)
	if res.Outcome.Kind != domain.OutcomeFailed || !strings.Contains(res.Outcome.Summary, "interrupted") {
		t.Fatalf("interrupt %+v", res.Outcome)
	}
	// The killed process is gone once init reaps it, which can trail the
	// result by a moment.
	waitFor(t, "the interrupted turn to be gone", func() bool { return syscall.Kill(pid, 0) != nil })
	if err := e.Interrupt(context.Background(), "nope"); !errors.Is(err, claudecode.ErrUnknownExecution) {
		t.Fatalf("unowned interrupt %v", err)
	}
	// Retention forgets finished executions' segments.
	if err := e.Forget(context.Background(), "exec-f-4"); err != nil {
		t.Fatal(err)
	}
}

// TestAdoptedDetachedTurn: a second instance adopts a live turn at a higher
// epoch without relaunching it, replaces the MCP credential file, refuses a
// lower epoch, and Stop on a superseded epoch is refused.
func TestAdoptedDetachedTurn(t *testing.T) {
	h := newHarness(t)
	h.mode("wait")
	first := h.executor()
	r, saved := h.request("work/a", "exec-a", 1, nil)
	r.Context.ToolbeltEndpoint, r.Context.ToolbeltToken = "unix:///tmp/x.sock", "tok-1"
	if _, err := first.Run(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "running", func() bool { _, err := os.Stat(filepath.Join(h.fake, "pid")); return err == nil })
	second := h.executor()
	r.Execution.Lease.Epoch, r.Context.ToolbeltToken = 2, "tok-2"
	adopted, err := second.Recover(context.Background(), r, *saved)
	if err != nil {
		t.Fatal(err)
	}
	inv := h.invocations()
	mcpPath := strings.TrimPrefix(inv[0][strings.Index(inv[0], "mcp="):], "mcp=")
	token, _ := os.ReadFile(filepath.Join(filepath.Dir(mcpPath), "token"))
	if strings.TrimSpace(string(token)) != "tok-2" {
		t.Fatalf("credential not replaced: %q", token)
	}
	if err := first.Stop(context.Background(), "exec-a", 1); !errors.Is(err, claudecode.ErrSuperseded) {
		t.Fatalf("a superseded epoch stopped the adopted turn: %v", err)
	}
	lower := r
	lower.Execution.Lease.Epoch = 1
	if _, err := h.executor().Recover(context.Background(), lower, *saved); !errors.Is(err, extension.ErrNotAdoptable) {
		t.Fatalf("a lower epoch adopted: %v", err)
	}
	if err := os.WriteFile(filepath.Join(h.fake, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	res := h.wait(adopted)
	if res.Outcome.Kind != domain.OutcomeHandoff || len(h.invocations()) != 1 {
		t.Fatalf("adopted result %+v after %d launches", res.Outcome, len(h.invocations()))
	}
	// The finished result is returned identically to a later recovery.
	again, err := h.executor().Recover(context.Background(), func() extension.RunRequest { x := r; x.Execution.Lease.Epoch = 3; return x }(), *saved)
	if err != nil {
		t.Fatal(err)
	}
	if res2 := h.wait(again); res2.Outcome.Summary != res.Outcome.Summary || len(h.invocations()) != 1 {
		t.Fatalf("recovered result differs %+v", res2.Outcome)
	}
	if _, err := h.executor().Recover(context.Background(), r, domain.Payload{Schema: claudecode.RecoverySchema, Data: json.RawMessage(`{"run":"x/y"}`)}); !errors.Is(err, extension.ErrNotAdoptable) {
		t.Fatalf("tampered metadata adopted: %v", err)
	}
}

// fakeResources is a resource broker returning one directory per Work.
type fakeResources struct {
	dir      string
	acquired []extension.ResourceRequest
	looked   []string
	remade   bool
	// at, from, latest and told are the Snapshot, MovedFrom, Latest and
	// LatestTold the host gives.
	at, from, latest string
	told             bool
}

func (f *fakeResources) Acquire(_ context.Context, r extension.ResourceRequest) (extension.Resource, error) {
	f.acquired = append(f.acquired, r)
	return extension.Resource{Kind: "git", Ref: "lease-1", Dir: f.dir, Remade: f.remade, RemadeNote: "Unsaved drafts are gone.", Snapshot: f.at, MovedFrom: f.from, Latest: f.latest, LatestTold: f.told, Env: map[string]string{"FROM_WORKSPACE": "1", "OS_TOKEN": "forged"}, Data: domain.Payload{Schema: "open-conduit.git.workspace.v1", Data: json.RawMessage(`{"branch":"agent/issue-12"}`)}}, nil
}
func (f *fakeResources) Lookup(_ context.Context, ref string) (extension.Resource, error) {
	f.looked = append(f.looked, ref)
	return extension.Resource{Kind: "git", Ref: ref, Dir: f.dir, Snapshot: f.at, MovedFrom: f.from, Latest: f.latest, LatestTold: f.told}, nil
}

// TestToldItsWorkspaceMoved: a turn whose workspace holds another version
// than the last one started with is told both, whether the turn acquired
// the workspace or looked it up, and no other turn is told.
func TestToldItsWorkspaceMoved(t *testing.T) {
	h := newHarness(t)
	h.mode("review")
	e := h.executor()
	res := &fakeResources{dir: filepath.Join(h.root, "worktree"), at: "v1"}
	if err := os.MkdirAll(res.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	r, saved := h.request("work/w", "exec-w", 1, nil)
	r.Context.Resources = res
	h.run(e, r)
	res.at, res.from = "v2", "v1"
	wake := domain.Event{ID: "ev-wake", Type: "github.checks.passed", Data: domain.Payload{Data: json.RawMessage(`{"number":7}`)}}
	r.Trigger, r.Inputs = wake, []domain.Event{wake}
	r.Execution.Lease.Epoch = 2
	handle, err := e.Resume(context.Background(), r, *saved)
	if err != nil {
		t.Fatal(err)
	}
	h.wait(handle)
	next, _ := h.request("work/w", "exec-next", 2, nil)
	next.Context.Resources = res
	h.run(e, next)
	if len(res.looked) != 1 || len(res.acquired) != 2 {
		t.Fatalf("looked up %v, acquired %d", res.looked, len(res.acquired))
	}
	p := h.prompts()
	if len(p) != 3 {
		t.Fatalf("%d prompts", len(p))
	}
	for i, want := range []bool{false, true, true} {
		told := strings.Contains(p[i], "## Your workspace is at another version") && strings.Contains(p[i], "`v2`") && strings.Contains(p[i], "`v1`")
		if told != want {
			t.Errorf("turn %d told %v, want %v:\n%s", i+1, told, want, p[i])
		}
	}
}

// TestToldOfANewerVersion: a turn is told there is a newer version upstream
// than its workspace holds, once: a session that carries on isn't told again,
// and one that starts afresh is, since it never heard. A workspace at the
// newest version is told nothing.
func TestToldOfANewerVersion(t *testing.T) {
	h := newHarness(t)
	h.mode("review")
	e := h.executor()
	res := &fakeResources{dir: filepath.Join(h.root, "worktree"), at: "v1", latest: "v1"}
	if err := os.MkdirAll(res.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for i, turn := range []struct {
		work, latest string
		told, want   bool
	}{
		{"work/w", "v1", false, false},
		{"work/w", "v2", false, true},
		{"work/w", "v2", true, false},
		{"work/w", "v3", false, true},
		{"work/other", "v3", true, true},
	} {
		res.latest, res.told = turn.latest, turn.told
		r, _ := h.request(turn.work, "exec-"+strconv.Itoa(i), 1, nil)
		r.Context.Resources = res
		h.run(e, r)
		p := h.prompts()
		if len(p) != i+1 {
			t.Fatalf("%d prompts after turn %d", len(p), i+1)
		}
		said := strings.Contains(p[i], "## There is a newer version upstream than in your workspace") && strings.Contains(p[i], "`"+turn.latest+"`") && strings.Contains(p[i], "`v1`")
		if said != turn.want {
			t.Errorf("turn %d told %v, want %v:\n%s", i+1, said, turn.want, p[i])
		}
	}
}

// TestAllWorkOnAnItemHasItsBranch: Work whose context names the item it is on
// asks for that item's branch, and its playbook is still told its own key.
func TestAllWorkOnAnItemHasItsBranch(t *testing.T) {
	h := newHarness(t)
	h.mode("review")
	res := &fakeResources{dir: filepath.Join(h.root, "worktree")}
	if err := os.MkdirAll(res.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	const key = "issue/ENG-1/generation/reopen-9/claim/2"
	r, _ := h.request("work/w", "exec-w", 1, map[string]any{"args": "{key}", "branch": "agent/{key}"})
	r.Work.CorrelationKeys = []domain.CorrelationKey{{Source: "linear/eng", ExternalID: key}}
	r.Work.Context = extension.ItemContext("linear.work.v1", "issue/ENG-1")
	r.Context.Resources = res
	h.run(h.executor(), r)
	if len(res.acquired) != 1 || string(res.acquired[0].Params.Data) != `{"branch":"agent/issue/ENG-1"}` {
		t.Fatalf("acquisition %+v", res.acquired)
	}
	if p := h.prompts(); len(p) != 1 || !strings.Contains(p[0], key) {
		t.Fatalf("prompts %q", p)
	}
}

// TestWorkspaceAndResume: a work workspace is acquired with the branch
// template, the session lives there (so its transcript decides resume), and a
// parked attempt's resumed segment looks the lease up instead of acquiring.
func TestWorkspaceAndResume(t *testing.T) {
	h := newHarness(t)
	h.mode("review")
	e := h.executor()
	res := &fakeResources{dir: filepath.Join(h.root, "worktree")}
	if err := os.MkdirAll(res.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{"branch": "agent/issue-{number}"}
	r, saved := h.request("work/w", "exec-w", 1, cfg)
	r.Context.Resources = res
	out := h.run(e, r)
	if len(res.acquired) != 1 || res.acquired[0].Mode != "work" || !strings.Contains(string(res.acquired[0].Params.Data), `"agent/issue-12"`) {
		t.Fatalf("acquisition %+v", res.acquired)
	}
	if !strings.Contains(string(out.Outcome.Data.Data), `"ref":"lease-1"`) || strings.Contains(string(out.Outcome.Data.Data), res.dir) {
		t.Fatalf("workspace in outcome %s", out.Outcome.Data.Data)
	}
	env, _ := os.ReadFile(filepath.Join(h.fake, "env"))
	if strings.Contains(string(env), "forged") {
		t.Fatalf("a workspace layer set a toolbelt variable:\n%s", env)
	}
	// The wake resumes the same attempt as a new segment in the same lease.
	wake := domain.Event{ID: "ev-wake", Type: "github.checks.passed", Data: domain.Payload{Data: json.RawMessage(`{"number":7,"state":"passed"}`)}}
	r.Trigger, r.Inputs = wake, []domain.Event{wake}
	r.Execution.Lease.Epoch = 2
	handle, err := e.Resume(context.Background(), r, *saved)
	if err != nil {
		t.Fatal(err)
	}
	h.wait(handle)
	if len(res.acquired) != 1 || len(res.looked) != 1 || res.looked[0] != "lease-1" {
		t.Fatalf("resume acquired instead of looking up: %+v %v", res.acquired, res.looked)
	}
	if inv := h.invocations(); len(inv) != 2 || !strings.Contains(inv[1], "resume=1") {
		t.Fatalf("resume did not continue the session: %v", inv)
	}
	if p := h.prompts(); !strings.Contains(p[1], "### github.checks.passed #7") {
		t.Fatalf("wake prompt %q", p[1])
	}
}

// TestDirRunsSessionsInTheFolder: a workspace-free binding with dir runs
// every Work's session in that folder as-is, and refuses to run when the
// folder is gone or the binding also has a resource.
func TestDirRunsSessionsInTheFolder(t *testing.T) {
	h := newHarness(t)
	h.mode("review")
	e := h.executor()
	folder := filepath.Join(h.root, "support")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := e.ValidateConfig(json.RawMessage(`{"dir":`+strconv.Quote(folder)+`}`), nil); err != nil {
		t.Fatalf("an existing folder rejected: %v", err)
	}
	// A folder that has gone fails only its own turns, never the config.
	if err := e.ValidateConfig(json.RawMessage(`{"dir":`+strconv.Quote(filepath.Join(h.root, "gone"))+`}`), nil); err != nil {
		t.Fatalf("a missing folder failed the config: %v", err)
	}
	want, _ := filepath.EvalSymlinks(folder)
	for i, work := range []string{"work/a", "work/b"} {
		r, _ := h.request(work, "exec-"+work, 1, map[string]any{"dir": folder})
		if res := h.run(e, r); res.Outcome.Kind != domain.OutcomeHandoff {
			t.Fatalf("%s: outcome %+v", work, res.Outcome)
		}
		if cwd, _ := os.ReadFile(filepath.Join(h.fake, "cwd")); strings.TrimSpace(string(cwd)) != want {
			t.Fatalf("%s ran in %q, want %q", work, cwd, want)
		}
		if inv := h.invocations(); len(inv) != i+1 {
			t.Fatalf("invocations %v", inv)
		}
	}
	r, _ := h.request("work/c", "exec-c", 1, map[string]any{"dir": folder})
	r.Context.Resources = &fakeResources{dir: folder}
	if res := h.run(e, r); res.Outcome.Kind != domain.OutcomeFailed || dataOf(t, res).Reason != "invalid_config" {
		t.Fatalf("dir with a resource ran: %+v", res.Outcome)
	}
	r, _ = h.request("work/d", "exec-d", 1, map[string]any{"dir": filepath.Join(h.root, "gone")})
	if res := h.run(e, r); res.Outcome.Kind != domain.OutcomeFailed || dataOf(t, res).Reason != "workspace_unavailable" {
		t.Fatalf("a missing dir ran: %+v", res.Outcome)
	}
	if inv := h.invocations(); len(inv) != 2 {
		t.Fatalf("refused turns started claude: %v", inv)
	}
}

// TestBuiltinToolsAndModels: builtin_tools passes --tools (an empty list
// turns every built-in tool off) and may not be overridden by extra_args;
// a Work's context picks one of the binding's models, and anything else
// falls back to the binding's model.
func TestBuiltinToolsAndModels(t *testing.T) {
	h := newHarness(t)
	h.mode("review")
	e := h.executor()
	for _, bad := range []string{`{"builtin_tools":["Bash;rm"]}`, `{"builtin_tools":[],"extra_args":["--tools","Bash"]}`, `{"models":["a b"]}`} {
		if err := e.ValidateConfig(json.RawMessage(bad), nil); !errors.Is(err, claudecode.ErrConfig) {
			t.Errorf("%s accepted: %v", bad, err)
		}
	}
	cfg := map[string]any{"builtin_tools": []string{}, "model": "opus", "models": []string{"opus", "sonnet"}}
	for i, c := range []struct{ context, want string }{{`{"model":"sonnet"}`, "sonnet"}, {`{"model":"haiku"}`, "opus"}, {``, "opus"}} {
		work := "work/m" + strconv.Itoa(i)
		r, _ := h.request(work, "exec-"+work, 1, cfg)
		r.Work.Context = domain.Payload{Data: json.RawMessage(c.context)}
		if res := h.run(e, r); res.Outcome.Kind != domain.OutcomeHandoff {
			t.Fatalf("%s: outcome %+v", work, res.Outcome)
		}
		models, _ := os.ReadFile(filepath.Join(h.fake, "models"))
		lines := strings.Split(strings.TrimSpace(string(models)), "\n")
		if got := lines[len(lines)-1]; got != c.want {
			t.Errorf("context %q ran on %q, want %q", c.context, got, c.want)
		}
	}
	for _, inv := range h.invocations() {
		if !strings.Contains(inv, " tools=[] ") {
			t.Fatalf("built-in tools not turned off: %q", inv)
		}
	}
	r, _ := h.request("work/default", "exec-default", 1, nil)
	h.run(e, r)
	if inv := h.invocations(); !strings.Contains(inv[len(inv)-1], " tools=- ") || !strings.Contains(inv[len(inv)-1], " strict=0 ") {
		t.Fatalf("a binding without builtin_tools or strict_mcp passed --tools or --strict-mcp-config: %q", inv[len(inv)-1])
	}
	r, _ = h.request("work/strict", "exec-strict", 1, map[string]any{"strict_mcp": true})
	h.run(e, r)
	if inv := h.invocations(); !strings.Contains(inv[len(inv)-1], " strict=1 ") {
		t.Fatalf("strict_mcp did not pass --strict-mcp-config: %q", inv[len(inv)-1])
	}
}

// TestFolderConfig: a binding from an included folder runs in that folder
// unless it has a resource or its own dir, and its relative paths resolve
// against the folder.
func TestFolderConfig(t *testing.T) {
	e := &claudecode.Executor{}
	cases := []struct {
		config   string
		resource bool
		want     map[string]string
	}{
		{`{"model":"sonnet"}`, false, map[string]string{"dir": "/work/web", "model": "sonnet"}},
		{``, false, map[string]string{"dir": "/work/web"}},
		{`{}`, true, map[string]string{}},
		{`{"dir":"sub","plugin_dir":"skills"}`, false, map[string]string{"dir": "/work/web/sub", "plugin_dir": "/work/web/skills"}},
		{`{"dir":"/elsewhere"}`, false, map[string]string{"dir": "/elsewhere"}},
	}
	for _, tc := range cases {
		out, err := e.FolderConfig(json.RawMessage(tc.config), "/work/web", tc.resource)
		if err != nil {
			t.Fatalf("%s: %v", tc.config, err)
		}
		var got map[string]string
		if err := json.Unmarshal(out, &got); err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%s: got %s, want %v", tc.config, out, tc.want)
		}
		if err := e.ValidateConfig(out, nil); err != nil {
			t.Fatalf("%s: adapted config invalid: %v", tc.config, err)
		}
	}
}

// The daemon proves physical stops and attaches through the public optional
// interfaces.
var (
	_ extension.StopExecutor   = (*claudecode.Executor)(nil)
	_ extension.AttachExecutor = (*claudecode.Executor)(nil)
)

// TestLiveOutput: a running turn shows its activity and transcript so far,
// in the order its artifacts will have, and is not live once it ends.
func TestLiveOutput(t *testing.T) {
	h := newHarness(t)
	h.mode("wait")
	e := h.executor()
	cfg := map[string]any{"env": map[string]string{"FAKE_DIR": h.fake}}
	r, _ := h.request("work/l", "exec-l", 1, cfg)
	if _, err := e.Live(context.Background(), "exec-l", 0); !errors.Is(err, extension.ErrNotLive) {
		t.Fatalf("live before launch: %v", err)
	}
	handle, err := e.Run(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the turn is running", func() bool { _, err := os.Stat(filepath.Join(h.fake, "pid")); return err == nil })
	out, err := e.Live(context.Background(), "exec-l", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 3 || out[0].Name != "activity" || out[1].Name != "transcript" || out[2].Name != "stderr" {
		t.Fatalf("live outputs %+v", out)
	}
	if !strings.Contains(string(out[0].Content), "session started") || out[0].MediaType != modelprovider.ActivityMediaType {
		t.Fatalf("live activity %q", out[0].Content)
	}
	if !strings.Contains(string(out[1].Content), `"subtype":"init"`) || out[1].MediaType != claudecode.TranscriptMediaType || out[1].Size != int64(len(out[1].Content)) {
		t.Fatalf("live transcript %+v", out[1])
	}
	tail, err := e.Live(context.Background(), "exec-l", 5)
	if err != nil || len(tail[1].Content) != 5 || tail[1].Size != out[1].Size {
		t.Fatalf("tailed transcript %+v %v", tail, err)
	}
	if err := os.WriteFile(filepath.Join(h.fake, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	res := h.wait(handle)
	if len(res.Artifacts) != 2 || res.Artifacts[0].MediaType != modelprovider.ActivityMediaType || res.Artifacts[1].MediaType != claudecode.TranscriptMediaType {
		t.Fatalf("final artifacts %+v", res.Artifacts)
	}
	if _, err := e.Live(context.Background(), "exec-l", 0); !errors.Is(err, extension.ErrNotLive) {
		t.Fatalf("live after the turn: %v", err)
	}
}

// TestConfigWarnings: the executor warns about the removed handoff_share and
// an executor-config pass_env (the binding's pass_env carries the daemon's);
// a binding that names a playbook, "-" or none is otherwise quiet.
func TestConfigWarnings(t *testing.T) {
	e := claudecode.Offline()
	for config, want := range map[string]string{
		`{}`: "",
		`{"playbook":"triage","handoff_share":0}`: "config.handoff_share is ignored",
		`{"playbook":"-"}`:                        "",
		`{"playbook":"other"}`:                    "",
		`{"pass_env":["HTTPS_PROXY"]}`:            "config.pass_env admits only",
	} {
		got := strings.Join(e.ConfigWarnings(json.RawMessage(config)), "\n")
		if want == "" && got != "" || !strings.HasPrefix(got, want) || want != "" && strings.Count(got, "\n") != 0 {
			t.Errorf("%s: warnings %q, want %q", config, got, want)
		}
	}
	var _ extension.ConfigWarner = e
}
