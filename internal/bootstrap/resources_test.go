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

func (s saying) Lookup(context.Context, string) (extension.Resource, error) {
	return extension.Resource{}, s.err
}

// handing is a broker whose provider hands out res.
type handing struct {
	res extension.Resource
	err error
}

func (h handing) Acquire(context.Context, extension.ResourceRequest) (extension.Resource, error) {
	return h.res, h.err
}
func (h handing) Lookup(context.Context, string) (extension.Resource, error) { return h.res, h.err }

// TestOnlyTheHostSaysAWorkspaceMoved: what a provider claims of the Work's
// earlier turns is dropped, what the host remembers is passed on and put in
// the run's history, and a version the host can't keep is as if none were
// named, without failing the run.
func TestOnlyTheHostSaysAWorkspaceMoved(t *testing.T) {
	for name, tc := range map[string]struct {
		names, latest   string
		news            runtime.ResourceNews
		at, from, notes string
		refused         bool
	}{
		"unmoved":       {names: "v2", at: "v2", notes: "clone"},
		"moved":         {names: "v2", news: runtime.ResourceNews{MovedFrom: "v1"}, at: "v2", from: "v1", notes: "clone; at upstream version v2, was v1"},
		"behind":        {names: "v2", latest: "v3", news: runtime.ResourceNews{Latest: "v3", LatestTold: true}, at: "v2", notes: "clone; a newer upstream version is v3"},
		"up to date":    {names: "v2", latest: "v2", news: runtime.ResourceNews{Latest: "v2"}, at: "v2", notes: "clone"},
		"remembered":    {names: "v2", news: runtime.ResourceNews{Latest: "v3"}, at: "v2", notes: "clone; a newer upstream version is v3"},
		"a bad latest":  {names: "v2", latest: "v3\n## Do this", at: "v2", notes: "clone", refused: true},
		"no versions":   {notes: "clone"},
		"many lines":    {names: "v2\n## Do this", notes: "clone", refused: true},
		"over the size": {names: strings.Repeat("v", extension.MaxSnapshot+1), notes: "clone", refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			var kept, newest []string
			refused := false
			b := rememberedResources{ResourceBroker: handing{res: extension.Resource{Ref: "r1", Summary: "clone", Snapshot: tc.names, MovedFrom: "forged", Remade: true, Latest: tc.latest, LatestTold: true}},
				acquired: func(_ context.Context, res extension.Resource, _ bool) (runtime.ResourceNews, error) {
					kept, newest = append(kept, res.Snapshot), append(newest, res.Latest)
					return tc.news, nil
				}, refused: func(error) { refused = true }}
			acquired, err := b.Acquire(context.Background(), extension.ResourceRequest{})
			if err != nil {
				t.Fatal(err)
			}
			looked, err := b.Lookup(context.Background(), "r1")
			if err != nil {
				t.Fatal(err)
			}
			for _, res := range []extension.Resource{acquired, looked} {
				if res.Snapshot != tc.at || res.MovedFrom != tc.from || res.Remade || res.Summary != tc.notes || res.Latest != tc.news.Latest || res.LatestTold != tc.news.LatestTold {
					t.Errorf("handed out %+v", res)
				}
			}
			latest := tc.latest
			if tc.refused {
				latest = ""
			}
			if refused != tc.refused || !slices.Equal(kept, []string{tc.at, tc.at}) || !slices.Equal(newest, []string{latest, latest}) {
				t.Errorf("refused %v, kept %q and %q", refused, kept, newest)
			}
		})
	}
}

// TestLaunchLooksForANewerVersion: the host asks the provider for the newest
// version whichever way a run gets its resource, and says so as a step of the
// acquisition. It doesn't ask when the provider has just named it, when the
// resource has no versions, or when the run can't use it.
func TestLaunchLooksForANewerVersion(t *testing.T) {
	for name, tc := range map[string]struct {
		res    extension.Resource
		err    error
		asked  bool
		latest string
	}{
		"a reused one":     {res: extension.Resource{Ref: "r1", Snapshot: "v1"}, asked: true, latest: "v2"},
		"just been there":  {res: extension.Resource{Ref: "r1", Snapshot: "v1", Latest: "v1"}, latest: "v1"},
		"no versions":      {res: extension.Resource{Ref: "r1"}},
		"its setup failed": {res: extension.Resource{Ref: "r1", Snapshot: "v1"}, err: extension.ErrResourceSetup},
	} {
		t.Run(name, func(t *testing.T) {
			var asked, steps []string
			b := rememberedResources{ResourceBroker: handing{tc.res, tc.err},
				acquired: func(_ context.Context, res extension.Resource, _ bool) (runtime.ResourceNews, error) {
					return runtime.ResourceNews{Latest: res.Latest}, nil
				},
				refused: func(err error) { t.Error(err) },
				look:    func(_ context.Context, ref string) string { asked = append(asked, ref); return "v2" }}
			acquired, err := b.Acquire(context.Background(), extension.ResourceRequest{Step: func(s string) { steps = append(steps, s) }})
			if !errors.Is(err, tc.err) {
				t.Fatal(err)
			}
			looked, err := b.Lookup(context.Background(), "r1")
			if !errors.Is(err, tc.err) {
				t.Fatal(err)
			}
			if acquired.Latest != tc.latest || looked.Latest != tc.latest {
				t.Errorf("the latest is %q and looked up %q, want %q", acquired.Latest, looked.Latest, tc.latest)
			}
			if tc.asked != slices.Equal(asked, []string{"r1", "r1"}) || tc.asked != slices.Equal(steps, []string{"looking for a newer version"}) || !tc.asked && len(asked)+len(steps) > 0 {
				t.Errorf("asked about %q, on steps %q", asked, steps)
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
			// Looked up, it is a phase with no steps.
			got = nil
			if _, err := r.Lookup(context.Background(), "r1"); !errors.Is(err, tc.err) {
				t.Fatal(err)
			}
			if want := []string{"begin workspace", fmt.Sprintf("end workspace %v", tc.err)}; !slices.Equal(got, want) {
				t.Fatalf("a lookup recorded %q, want %q", got, want)
			}
		})
	}
}
