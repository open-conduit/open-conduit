package extproc

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/protocol"
)

// TestSandboxWarningsNeverRefuseAPolicy (#1807): a daemon validates every
// policy when it loads its config, so validating asks a provider for no
// warnings. They have a call of their own, and one that fails or gets no answer
// is an error there, told apart from having nothing to warn of.
func TestSandboxWarningsNeverRefuseAPolicy(t *testing.T) {
	p := processOver(t, func(_ context.Context, _ string, raw json.RawMessage) (any, error) {
		var v protocol.ValidateParams
		if err := json.Unmarshal(raw, &v); err != nil || v.Kind != protocol.ValidateSandbox {
			return nil, protocol.Errorf(protocol.CodeInvalid, "not a sandbox")
		}
		if !v.Warnings {
			return struct{}{}, nil
		}
		switch string(v.Config) {
		case `"fails"`:
			return nil, protocol.Errorf(protocol.CodeInternal, "ENOENT")
		case `"silent"`:
			return nil, protocol.Errorf(protocol.CodeOverloaded, "busy")
		case `"linked"`:
			return protocol.ValidateResult{Warnings: []string{"write/0 is\na link"}}, nil
		}
		return struct{}{}, nil
	}, "validate")
	p.changed, p.o.Now = make(chan struct{}), time.Now
	r := &Remote{p: p}
	for _, c := range []struct {
		policy        string
		want          []string
		fails, silent bool
	}{
		{`"linked"`, []string{"write/0 is a link"}, false, false},
		{`"fine"`, nil, false, false},
		{`"fails"`, nil, true, false},
		{`"silent"`, nil, true, true},
	} {
		policy := json.RawMessage(c.policy)
		if err := r.Validator(protocol.ValidateSandbox, "jail")(policy, nil); err != nil {
			t.Errorf("%s is refused: %v", policy, err)
		}
		got, err := r.SandboxWarnings("jail")(policy)
		if !slices.Equal(got, c.want) || (err != nil) != c.fails || errors.Is(err, ErrUnasked) != c.silent {
			t.Errorf("%s warns %q (%v), want %q, failing %v and unanswered %v", policy, got, err, c.want, c.fails, c.silent)
		}
	}
}
