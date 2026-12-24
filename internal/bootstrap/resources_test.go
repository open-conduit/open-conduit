package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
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
