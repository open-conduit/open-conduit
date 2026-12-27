package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// askingSetup is an init flow that fails as its first flag says.
type askingSetup struct{}

func (askingSetup) SetupInfo() extension.SetupInfo {
	return extension.SetupInfo{Type: "chat", Usage: "[--bot-token REF] [--team T…]"}
}

func (askingSetup) Setup(ctx context.Context, host extension.SetupHost, args []string) (extension.SetupResult, error) {
	switch {
	case len(args) == 0:
		if _, err := host.Prompt("Bot token (xoxb-…)", extension.Prompt{Secret: true}); err != nil {
			return extension.SetupResult{}, err
		}
	case args[0] == "--user":
		if _, err := host.Prompt("Password for "+args[1], extension.Prompt{Secret: true}); err != nil {
			return extension.SetupResult{}, err
		}
	case args[0] == "--bad":
		return extension.SetupResult{}, fmt.Errorf("%w: --bad is no flag of init chat", extension.ErrSetupUsage)
	case args[0] == "--login":
		if err := host.Run(ctx, "/", "chat", "login"); err != nil {
			return extension.SetupResult{}, fmt.Errorf("chat login: %w", err)
		}
	case args[0] == "--slow":
		<-ctx.Done()
		return extension.SetupResult{}, fmt.Errorf("chat: %w", ctx.Err())
	case args[0] == "--team":
		return extension.SetupResult{Scope: []byte(`{"id":"chat"}`)}, nil
	}
	return extension.SetupResult{}, errors.New("the workspace is archived")
}

// TestInitProbeSaysWhatTheFlowNeeds: the init probe answers each way an
// init flow fails with a code and a reason the agent can act on: the
// question it couldn't answer, named, any quote in it escaped, with init's
// usage (needs_input), a
// usage error with that usage (invalid_input), running out of time
// (timeout), and anything else as
// failed with the flow's reason. The control: a flow given what it needs
// answers its scope.
func TestInitProbeSaysWhatTheFlowNeeds(t *testing.T) {
	ctx := context.Background()
	expired, cancel := context.WithDeadline(ctx, time.Unix(0, 0))
	defer cancel()
	_, err := probeSetup(expired, askingSetup{}, nil, t.TempDir(), []string{"--slow"})
	if extension.ProbeCode(err) != extension.ProbeTimeout || !strings.HasPrefix(err.Error(), "the probe timed out") {
		t.Errorf("a flow out of time: %s %v", extension.ProbeCode(err), err)
	}
	for _, c := range []struct {
		flags      []string
		code, want string
	}{
		{nil, extension.ProbeNeedsInput, `init chat asked "Bot token (xoxb-…)", which the probe can't answer: give it in flags, as in init chat [--bot-token REF] [--team T…]`},
		{[]string{"--user", `ana" or "bo`}, extension.ProbeNeedsInput, `init chat asked "Password for ana\" or \"bo", which the probe can't answer`},
		{[]string{"--login"}, extension.ProbeNeedsInput, "init chat needs an answer the probe can't ask for: give it in flags"},
		{[]string{"--bad"}, extension.ProbeInvalidInput, "--bad is no flag of init chat; usage: init chat [--bot-token REF] [--team T…]"},
		{[]string{"--archived"}, extension.ProbeFailed, "init chat failed: the workspace is archived"},
	} {
		_, err := probeSetup(ctx, askingSetup{}, nil, t.TempDir(), c.flags)
		if got := extension.ProbeCode(err); got != c.code || err == nil || !strings.HasPrefix(err.Error(), c.want) {
			t.Errorf("%q: %s %v, want %s %q", c.flags, got, err, c.code, c.want)
		}
	}
	r, err := probeSetup(ctx, askingSetup{}, nil, t.TempDir(), []string{"--team", "T1"})
	if err != nil || string(r.Scope) != `{"id":"chat"}` {
		t.Fatalf("a flow with its flags: %v %s", err, r.Scope)
	}
}
