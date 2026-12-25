package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/protocol"
)

// asking is a broker whose provider says it was asked for a version, writes
// log and answers err.
type asking struct {
	extension.ResourceBroker
	versions *[]string
	log      string
	err      error
}

func (a asking) Acquire(_ context.Context, r extension.ResourceRequest) (extension.Resource, error) {
	*a.versions = append(*a.versions, r.Version)
	if r.Log != nil {
		_, _ = r.Log.Write([]byte(a.log))
	}
	if a.err != nil {
		return extension.Resource{}, a.err
	}
	return extension.Resource{Ref: "r1", Dir: "/w"}, nil
}

// TestOnDemandAnswersAnAsk: a launch whose Work hasn't asked has nothing made,
// and is told the version it is at. One that has gets the resource at that
// version, or is answered why not and starts anyway. What stops the launch
// itself fails it, and leaves the ask to the next. Once the Work has the
// resource, a launch gets it as it is, and fails when it can't.
func TestOnDemandAnswersAnAsk(t *testing.T) {
	refused := &extension.OperationError{Code: "workspace_failed", Message: "the remote said no"}
	for name, tc := range map[string]struct {
		demand  runtime.ResourceDemand
		err     error
		log     string
		version []string
		settled []string
		fails   bool
		problem string
	}{
		"not asked":            {},
		"asked":                {demand: runtime.ResourceDemand{Wanted: true, Asked: true, Snapshot: "v1"}, version: []string{"v1"}, settled: []string{""}},
		"held":                 {demand: runtime.ResourceDemand{Wanted: true, Snapshot: "v1"}, version: []string{""}},
		"held, and it failed":  {demand: runtime.ResourceDemand{Wanted: true, Snapshot: "v1"}, err: refused, version: []string{""}, fails: true},
		"refused":              {demand: runtime.ResourceDemand{Wanted: true, Asked: true}, err: refused, version: []string{""}, settled: []string{"refused"}, problem: "the remote said no"},
		"its version is gone":  {demand: runtime.ResourceDemand{Wanted: true, Asked: true, Snapshot: "v1"}, err: extension.ErrResourceVersion, version: []string{"v1"}, settled: []string{"version_gone"}, problem: "resource.refresh"},
		"its setup failed":     {demand: runtime.ResourceDemand{Wanted: true, Asked: true}, err: extension.ErrResourceSetup, log: strings.Repeat("x", 5000) + "no toolchain", version: []string{""}, settled: []string{"setup_failed"}, problem: "no toolchain"},
		"no room":              {demand: runtime.ResourceDemand{Wanted: true, Asked: true}, err: extension.ErrResourceExhausted, version: []string{""}, settled: []string{"no_space"}, problem: "no room"},
		"it can't be launched": {demand: runtime.ResourceDemand{Wanted: true, Asked: true}, err: extension.ErrSiteUnavailable, version: []string{""}, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			var versions, settled, looked []string
			told := ""
			b := onDemandResources{
				phasedResources: phasedResources{asking{versions: &versions, log: tc.log, err: tc.err}, runtime.LaunchPhases(context.Background()), runtime.LaunchSteps(context.Background())},
				look:            func(_ context.Context, ref string) string { looked = append(looked, ref); return "v2" },
				demand:          func(context.Context) (runtime.ResourceDemand, error) { return tc.demand, nil },
				unmade: func(_ context.Context, latest, problem string) (runtime.ResourceNews, string, error) {
					told = problem
					return runtime.ResourceNews{Latest: latest, Asked: problem != "", Problem: problem}, "v1", nil
				},
				settled: func(_ context.Context, _ time.Time, code string, _ time.Duration, _ error) {
					settled = append(settled, code)
				},
				now: time.Now,
			}
			// Whatever version an executor names is the host's to say.
			res, err := b.Acquire(context.Background(), extension.ResourceRequest{Version: "forged"})
			if (err != nil) != tc.fails || tc.fails && !errors.Is(err, tc.err) {
				t.Fatalf("the launch: %v", err)
			}
			if !slices.Equal(versions, tc.version) || !slices.Equal(settled, tc.settled) {
				t.Errorf("asked the provider for %q and settled %q, want %q and %q", versions, settled, tc.version, tc.settled)
			}
			unmade := err == nil && (!tc.demand.Wanted || tc.err != nil)
			if res.Unmade != unmade || unmade && (res.Snapshot != "v1" || res.Latest != "v2" || !slices.Equal(looked, []string{""})) || !unmade && len(looked) > 0 {
				t.Errorf("it started with %+v, having looked for %q", res, looked)
			}
			if !strings.Contains(told, tc.problem) || (tc.problem == "") != (told == "") || len(told) > extension.MaxResourceProblem {
				t.Errorf("it was told %q, want %q", told, tc.problem)
			}
		})
	}
}

// Every refusal a provider that runs as a package can give is told to the
// agent in words, without the protocol's own.
func TestResourceProblemOfAPackage(t *testing.T) {
	for _, tc := range []struct {
		err        error
		code, want string
	}{
		{extension.ErrResourceVersion, "version_gone", "The version your Work is at, `v1`, no longer exists upstream"},
		{extension.ErrResourceSetup, "setup_failed", "setup failed in it"},
		{fmt.Errorf("%w: 2 GiB is free of 100 GiB", extension.ErrResourceExhausted), "no_space", "There is no room for it: resource capacity exhausted: 2 GiB is free of 100 GiB."},
		{extension.ErrInvalid, "misconfigured", "The project's settings for it are wrong, so asking again"},
		{&extension.OperationError{Code: "workspace_failed", Message: "The remote said no."}, "refused", "The remote said no."},
		{errors.New("a path nobody should see"), "failed", "Its provider failed."},
	} {
		sent := protocol.Encode(tc.err)
		code, problem := resourceProblem(protocol.DecodeError(*sent), "v1", "")
		if code != tc.code || !strings.HasPrefix(problem, tc.want) && !strings.Contains(problem, "setup failed in it") || strings.Contains(problem, "protocol:") {
			t.Errorf("%v: %s %q, want %s %q", tc.err, code, problem, tc.code, tc.want)
		}
	}
}
