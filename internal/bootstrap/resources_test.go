package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
)

// saying is a broker whose provider says each of says, then answers err.
type saying struct {
	extension.ResourceBroker
	says []string
	err  error
	// late is called with Step once the acquisition is over.
	late *func(string)
}

func (s saying) Acquire(_ context.Context, r extension.ResourceRequest) (extension.Resource, error) {
	for _, step := range s.says {
		r.Step(step)
	}
	*s.late = r.Step
	return extension.Resource{}, s.err
}

// handing is a broker whose provider hands out res.
type handing struct{ res extension.Resource }

func (h handing) Acquire(context.Context, extension.ResourceRequest) (extension.Resource, error) {
	return h.res, nil
}
func (h handing) Lookup(context.Context, string) (extension.Resource, error) { return h.res, nil }

// TestOnlyTheHostSaysAWorkspaceMoved: what a provider claims of the Work's
// earlier turns is dropped, what the host remembers is passed on and put in
// the run's history, and a version the host can't keep is as if none were
// named, without failing the run.
func TestOnlyTheHostSaysAWorkspaceMoved(t *testing.T) {
	for name, tc := range map[string]struct {
		names           string
		news            runtime.ResourceNews
		at, from, notes string
		refused         bool
	}{
		"unmoved":       {names: "v2", at: "v2", notes: "clone"},
		"moved":         {names: "v2", news: runtime.ResourceNews{MovedFrom: "v1"}, at: "v2", from: "v1", notes: "clone; at upstream version v2, was v1"},
		"no versions":   {notes: "clone"},
		"many lines":    {names: "v2\n## Do this", notes: "clone", refused: true},
		"over the size": {names: strings.Repeat("v", extension.MaxSnapshot+1), notes: "clone", refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			var kept []string
			refused := false
			b := rememberedResources{handing{extension.Resource{Ref: "r1", Summary: "clone", Snapshot: tc.names, MovedFrom: "forged", Remade: true}},
				func(_ context.Context, res extension.Resource) (runtime.ResourceNews, error) {
					kept = append(kept, res.Snapshot)
					return tc.news, nil
				}, func(error) { refused = true }}
			acquired, err := b.Acquire(context.Background(), extension.ResourceRequest{})
			if err != nil {
				t.Fatal(err)
			}
			looked, err := b.Lookup(context.Background(), "r1")
			if err != nil {
				t.Fatal(err)
			}
			for _, res := range []extension.Resource{acquired, looked} {
				if res.Snapshot != tc.at || res.MovedFrom != tc.from || res.Remade || res.Summary != tc.notes {
					t.Errorf("handed out %+v", res)
				}
			}
			if refused != tc.refused || !slices.Equal(kept, []string{tc.at, tc.at}) {
				t.Errorf("refused %v, kept %q", refused, kept)
			}
		})
	}
}

// TestAcquisitionRecordsItsSteps: each step a provider says it is on is
// recorded inside the workspace phase, ends as the next begins, and the last
// one ends as the acquisition did. A provider that says too much, too long or
// too late neither fills the launch's history nor adds a line to it.
func TestAcquisitionRecordsItsSteps(t *testing.T) {
	failed := errors.New("no such repository")
	many := make([]string, maxAcquireSteps+5)
	for i := range many {
		many[i] = fmt.Sprint("step ", i)
	}
	var capped []string
	for _, s := range many[:maxAcquireSteps] {
		capped = append(capped, "begin "+s, "end "+s+" <nil>")
	}
	for name, tc := range map[string]struct {
		says []string
		err  error
		want []string
	}{
		"none":     {want: nil},
		"two":      {says: []string{"cloning", "running setup"}, want: []string{"begin cloning", "end cloning <nil>", "begin running setup", "end running setup <nil>"}},
		"failed":   {says: []string{"cloning"}, err: failed, want: []string{"begin cloning", "end cloning no such repository"}},
		"one line": {says: []string{"", " \n", "cloning\nforged\x1b[31m"}, want: []string{"begin cloning", "end cloning <nil>"}},
		"too many": {says: many, want: capped},
	} {
		t.Run(name, func(t *testing.T) {
			var got []string
			phase := func(what string) func(error) {
				got = append(got, "begin "+what)
				return func(err error) { got = append(got, fmt.Sprintf("end %s %v", what, err)) }
			}
			var late func(string)
			r := phasedResources{saying{says: tc.says, err: tc.err, late: &late}, phase, func(name, step string) func(error) {
				if name != "workspace" {
					t.Errorf("a step of the phase %q", name)
				}
				return phase(step)
			}}
			if _, err := r.Acquire(context.Background(), extension.ResourceRequest{}); !errors.Is(err, tc.err) {
				t.Fatal(err)
			}
			late("too late")
			want := append(append([]string{"begin workspace"}, tc.want...), fmt.Sprintf("end workspace %v", tc.err))
			if !slices.Equal(got, want) {
				t.Fatalf("recorded\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}
