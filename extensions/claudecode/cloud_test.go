package claudecode_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/claudecode"
)

// TestCloudRefusals: a cloud's refusal names its permissions, model access and
// region, never an API key or a sign-in, which a binding on one doesn't have.
// The same answers from Anthropic are the control: a 403 there is still about
// the key, and a model it doesn't have is no refusal of the account's.
func TestCloudRefusals(t *testing.T) {
	bedrock, vertex := map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1", "AWS_REGION": "eu-west-2"}, map[string]string{"CLAUDE_CODE_USE_VERTEX": "1", "CLOUD_ML_REGION": "global"}
	for _, c := range []struct {
		name, mode string
		env        map[string]string
		reason     string
		permanent  bool
		summary    string
		remedy     []string
	}{
		{"bedrock denied", "clouddenied", bedrock, "auth", true, "Amazon Bedrock refused", []string{"bedrock:InvokeModelWithResponseStream", "access to the model", "AWS_REGION"}},
		{"bedrock model", "cloudnomodel", bedrock, "model_unavailable", true, "Amazon Bedrock doesn't have", []string{"bedrock:InvokeModelWithResponseStream", "access to the model", "AWS_REGION"}},
		{"bedrock credentials", "cloudnocreds", bedrock, "auth", false, "Amazon Bedrock refused", []string{"AWS credentials"}},
		{"vertex denied", "clouddenied", vertex, "auth", true, "Google Vertex AI refused", []string{"aiplatform.endpoints.predict", "access to the model", "CLOUD_ML_REGION"}},
		{"vertex model", "cloudnotfound", vertex, "model_unavailable", true, "Google Vertex AI doesn't have", []string{"access to the model", "CLOUD_ML_REGION"}},
		{"foundry denied", "clouddenied", map[string]string{"CLAUDE_CODE_USE_FOUNDRY": "1"}, "auth", true, "Microsoft Foundry refused", []string{"access to the model"}},
		{"control: anthropic denied", "clouddenied", map[string]string{"CLAUDE_CODE_USE_BEDROCK": "0"}, "auth", true, "The model provider refused the API key", []string{"Set the key or token"}},
		{"control: anthropic model", "cloudnotfound", nil, "error", false, "The model claude-x is not available", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			h.mode(c.mode)
			env := map[string]string{"FAKE_DIR": h.fake}
			for k, v := range c.env {
				env[k] = v
			}
			r, _ := h.request("work/r", "exec-r", 1, map[string]any{"env": env})
			res := h.run(h.executor(), r)
			var d struct{ Reason, Detail, Remedy string }
			if err := json.Unmarshal(res.Outcome.Data.Data, &d); err != nil {
				t.Fatal(err)
			}
			if res.Outcome.Kind != domain.OutcomeFailed || d.Reason != c.reason || res.Permanent != c.permanent || !strings.HasPrefix(res.Outcome.Summary, c.summary) {
				t.Fatalf("%+v %s, permanent %v", res.Outcome, res.Outcome.Data.Data, res.Permanent)
			}
			for _, want := range c.remedy {
				if !strings.Contains(d.Remedy, want) {
					t.Errorf("remedy %q lacks %q", d.Remedy, want)
				}
			}
			if !strings.HasPrefix(c.name, "control") && (strings.Contains(res.Outcome.Summary+d.Remedy, "API key") || strings.Contains(d.Remedy, "sign claude in")) {
				t.Errorf("it blames a key or a sign-in: %q %q", res.Outcome.Summary, d.Remedy)
			}
		})
	}
}

// grantBroker plans a launch whose hosts its grant allows, as the container
// grant does, and denies any other.
type grantBroker struct {
	allow []string
	asked [][]string
}

func (b *grantBroker) Plan(_ context.Context, needs extension.SandboxNeeds, l extension.SandboxLaunch) (extension.SandboxPlan, error) {
	b.asked = append(b.asked, needs.Hosts)
	for _, h := range needs.Hosts {
		if !extension.HostAllowed(h, b.allow) {
			return extension.SandboxPlan{}, fmt.Errorf("%w: host %s", extension.ErrSandboxDenied, h)
		}
	}
	return extension.SandboxPlan{Argv: l.Argv, Env: l.Env, Digest: "digest", Signals: "term"}, nil
}
func (b *grantBroker) Adopt(context.Context, int) error { return nil }

// TestCloudHosts: a confined launch on a cloud asks for the host claude calls
// there, or for none when its variables don't say, and never first for
// api.anthropic.com. The hosts are those claude 2.1.358 connected to.
func TestCloudHosts(t *testing.T) {
	h := newHarness(t)
	e := h.executor()
	for i, c := range []struct {
		env  map[string]string
		want []string
	}{
		{nil, []string{"api.anthropic.com"}},
		{map[string]string{"CLAUDE_CODE_USE_BEDROCK": "0", "AWS_REGION": "us-east-1"}, []string{"api.anthropic.com"}},
		{map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1", "AWS_REGION": "us-east-1"}, []string{"bedrock-runtime.us-east-1.amazonaws.com:443"}},
		{map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1", "AWS_DEFAULT_REGION": "us-gov-west-1"}, []string{"bedrock-runtime.us-gov-west-1.amazonaws.com:443"}},
		{map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1", "AWS_PROFILE": "bedrock"}, nil},
		{map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1", "AWS_REGION": "evil.test/x"}, nil},
		{map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1", "AWS_REGION": "us-east-1", "ANTHROPIC_BEDROCK_BASE_URL": "https://bedrock.internal/v1"}, []string{"bedrock.internal:443"}},
		{map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1", "ANTHROPIC_BEDROCK_BASE_URL": "http://10.0.0.4:4000"}, []string{"10.0.0.4:4000"}},
		{map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1", "CLAUDE_CODE_USE_MANTLE": "1", "AWS_REGION": "us-east-1"}, nil},
		{map[string]string{"CLAUDE_CODE_USE_MANTLE": "1", "AWS_REGION": "us-east-1"}, nil},
		{map[string]string{"CLAUDE_CODE_USE_VERTEX": "1", "CLOUD_ML_REGION": "us-east5"}, []string{"us-east5-aiplatform.googleapis.com:443"}},
		{map[string]string{"CLAUDE_CODE_USE_VERTEX": "1", "CLOUD_ML_REGION": "global"}, []string{"aiplatform.googleapis.com:443"}},
		{map[string]string{"CLAUDE_CODE_USE_VERTEX": "1", "CLOUD_ML_REGION": "eu"}, []string{"aiplatform.eu.rep.googleapis.com:443"}},
		{map[string]string{"CLAUDE_CODE_USE_VERTEX": "1", "CLOUD_ML_REGION": "global", "VERTEX_REGION_CLAUDE_HAIKU_4_5": "us-east5"}, nil},
		{map[string]string{"CLAUDE_CODE_USE_VERTEX": "1"}, nil},
		{map[string]string{"CLAUDE_CODE_USE_FOUNDRY": "1"}, nil},
	} {
		env := map[string]string{"FAKE_DIR": h.fake}
		for k, v := range c.env {
			env[k] = v
		}
		b := &recordingBroker{}
		work := fmt.Sprintf("work/%d", i)
		r, _ := h.request(work, "exec-"+work, 1, map[string]any{"env": env})
		r.Context.Sandbox = b
		if res := h.run(e, r); res.Outcome.Kind == domain.OutcomeFailed {
			t.Fatalf("%v: %+v", c.env, res.Outcome)
		}
		if len(b.needs) != 1 || !slices.Equal(b.needs[0].Hosts, c.want) {
			t.Errorf("%v asked for %+v, want %v", c.env, b.needs, c.want)
		}
	}
}

// TestCloudGrant: a grant that lists the cloud's host, with its port or
// without, is all a launch needs; one written when claude-code asked for
// api.anthropic.com still launches; and one that lists neither is refused by
// the name of the host to add. A binding on no cloud gets no second try.
func TestCloudGrant(t *testing.T) {
	const host = "bedrock-runtime.us-east-1.amazonaws.com"
	for i, c := range []struct {
		cloud   bool
		allow   []string
		asks    int
		refused string
	}{
		{true, []string{host}, 1, ""},
		{true, []string{host + ":443"}, 1, ""},
		{true, []string{"api.anthropic.com"}, 2, ""},
		{true, []string{"github.com"}, 2, "host " + host},
		{false, []string{host}, 1, "host api.anthropic.com"},
	} {
		h := newHarness(t)
		env := map[string]string{"FAKE_DIR": h.fake}
		if c.cloud {
			env["CLAUDE_CODE_USE_BEDROCK"], env["AWS_REGION"] = "1", "us-east-1"
		}
		b := &grantBroker{allow: c.allow}
		r, _ := h.request("work/g", "exec-g", 1, map[string]any{"env": env})
		r.Context.Sandbox = b
		res := h.run(h.executor(), r)
		if (res.Outcome.Kind == domain.OutcomeFailed) != (c.refused != "") || !strings.Contains(res.Outcome.Summary, c.refused) || len(b.asked) != c.asks {
			t.Errorf("case %d: %+v, asked %v", i, res.Outcome, b.asked)
		}
	}
}

// TestCloudLaunchNeeds: config check asks a cloud binding's grant for no model
// host, so it refuses none that the launch would accept.
func TestCloudLaunchNeeds(t *testing.T) {
	e := claudecode.Offline()
	for _, cfg := range []string{`{"env":{"CLAUDE_CODE_USE_BEDROCK":"1","AWS_REGION":"us-east-1"}}`, `{"env":{"CLAUDE_CODE_USE_VERTEX":"true"}}`} {
		if n := e.LaunchNeeds(json.RawMessage(cfg)); len(n.Hosts) != 0 || !slices.Equal(n.Write, []string{"{workspace}"}) {
			t.Errorf("%s needs %+v", cfg, n)
		}
	}
	if n := e.LaunchNeeds(json.RawMessage(`{"env":{"CLAUDE_CODE_USE_BEDROCK":"false"}}`)); !slices.Equal(n.Hosts, []string{"api.anthropic.com"}) {
		t.Errorf("control: switched off, it needs %+v", n)
	}
}
