package extension_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// reattaching is a provider whose containers outlive their wrapper: it
// records each reattach it is asked for and keeps a record of each
// container it creates.
type reattaching struct {
	*fakeContainers
	asked  []extension.ContainerReattach
	record *domain.Payload
	// refuse fails every reattach.
	refuse error
}

func (r *reattaching) Create(ctx context.Context, p extension.ContainerPlan, labels map[string]string) (extension.ContainerCreated, error) {
	c, err := r.fakeContainers.Create(ctx, p, labels)
	c.Record = r.record
	return c, err
}

func (r *reattaching) Reattach(_ context.Context, ref extension.ContainerRef, at extension.ContainerReattach) (extension.ContainerCreated, error) {
	if r.refuse != nil {
		return extension.ContainerCreated{}, r.refuse
	}
	r.asked = append(r.asked, at)
	return extension.ContainerCreated{Ref: ref, Daemon: r.daemon, Argv: []string{"open-conduit", "container", "attach", ref.ID}}, nil
}

// notReattaching declares it can't reattach, as a package does whose type
// isn't declared with reattach.
type notReattaching struct{ *reattaching }

func (notReattaching) Reattaching() bool { return false }

// successor is another host's binding of the same execution: a state
// directory of its own, a run directory there for the segment, and the
// segment's pin from the host that launched it.
func successor(t *testing.T, p extension.ContainerProvider, pin *extension.ContainerPin) (*extension.BoundContainer, *containerHost, string) {
	t.Helper()
	b := newContainerHost(t)
	token := filepath.Join(filepath.Dir(b.toolbelt), "token", "token")
	if err := os.MkdirAll(filepath.Dir(token), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(token, []byte("epoch-2-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return extension.BindContainer(extension.ContainerBinding{Provider: p, Owner: extension.ResourceOwner{ScopeID: "s", WorkID: "w", ExecutionID: "x"},
		Config: containerConfig(testImage, ""), Host: "host-a", Segment: 2, Protected: []string{b.state}, RunRoot: b.runRoot,
		Toolbelt: b.toolbelt, TokenFile: token, Records: b.records, Home: b.home, WorkHome: b.home, Instance: "host-b-instance", Pinned: pin, Now: func() time.Time { return b.now }}), b, token
}

// launchedIn launches on host h, with the workspace in the run directory as
// the shell executor's own is, and starts the container.
func launchedIn(t *testing.T, h *containerHost, p *reattaching) *extension.ContainerPin {
	t.Helper()
	ws := filepath.Join(h.run, "work")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	l := h.launch()
	l.Dir = ws
	b := extension.BindContainer(extension.ContainerBinding{Provider: p, Owner: extension.ResourceOwner{ScopeID: "s", WorkID: "w", ExecutionID: "x"},
		Config: containerConfig(testImage, ""), Host: "host-a", Segment: 1, Protected: []string{h.state}, Shared: []string{filepath.Dir(h.toolbelt)}, RunRoot: h.runRoot,
		Toolbelt: h.toolbelt, TokenFile: filepath.Join(filepath.Dir(h.toolbelt), "token", "token"), Records: h.records, Home: h.home, WorkHome: h.home, Instance: "host-a-instance", Now: func() time.Time { return h.now },
		Pin: func(p extension.ContainerPin) error { h.pins = append(h.pins, p); return nil }})
	needs := h.needs()
	needs.Write = []string{ws}
	if _, err := b.Launch(context.Background(), needs, l); err != nil {
		t.Fatal(err)
	}
	p.start("c1", h.now.Add(time.Second))
	pin := h.pins[0]
	return &pin
}

// #953: a successor on another state directory gives a running container
// whose wrapper went with the old host a new wrapper, and tells the
// provider where each path the run was launched with is here.
func TestContainerReattach(t *testing.T) {
	ctx := context.Background()
	record := &domain.Payload{Schema: "fake.run.v1", Data: []byte(`{"id":"c1"}`)}
	t.Run("pins_the_launch_paths_and_the_providers_record", func(t *testing.T) {
		a, p := newContainerHost(t), &reattaching{fakeContainers: newFakeContainers(), record: record}
		pin := launchedIn(t, a, p)
		if pin.Paths == nil || pin.Paths.Run != a.run || pin.Paths.Toolbelt != a.toolbelt || pin.Paths.Records != a.records || pin.Paths.Home != a.home {
			t.Fatalf("pinned paths %+v", pin.Paths)
		}
		if pin.TokenFile == "" || pin.Record == nil || string(pin.Record.Data) != `{"id":"c1"}` || pin.Instance != "host-a-instance" {
			t.Fatalf("pin %+v", pin)
		}
	})
	t.Run("another_host_reattaches_with_its_own_paths", func(t *testing.T) {
		a, p := newContainerHost(t), &reattaching{fakeContainers: newFakeContainers(), record: record}
		pin := launchedIn(t, a, p)
		b, bh, token := successor(t, p, pin)
		run := filepath.Join(bh.runRoot, "k", "n")
		plan, err := b.Reattach(ctx, run)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Join(plan.Argv, " ") != "open-conduit container attach c1" || plan.Signals != extension.SandboxTerm || plan.Digest != pin.Digest {
			t.Fatalf("plan %+v", plan)
		}
		if len(p.asked) != 1 {
			t.Fatalf("asked %d times", len(p.asked))
		}
		at := p.asked[0]
		if at.Pin.Record == nil || at.Paths.Run != run || at.Paths.Toolbelt != bh.toolbelt || at.Paths.Records != bh.records || at.TokenFile != token || at.SameHost {
			t.Fatalf("reattach %+v", at)
		}
		for from, want := range map[string]string{
			filepath.Join(a.run, "outputs", "x"):   filepath.Join(run, "outputs", "x"),
			filepath.Join(a.home, ".claude"):       filepath.Join(bh.home, ".claude"),
			a.toolbelt:                             bh.toolbelt,
			pin.TokenFile:                          token,
			filepath.Join(a.records, "ssh-run-c1"): filepath.Join(bh.records, "ssh-run-c1"),
		} {
			if got, ok := at.Map(from); !ok || got != want {
				t.Errorf("Map(%s) = %s %v, want %s", from, got, ok, want)
			}
		}
		if got, ok := at.Map("/etc/hosts"); ok || got != "/etc/hosts" {
			t.Errorf("Map of a path the host didn't name: %s %v", got, ok)
		}
		if at.Paths.Workspace != filepath.Join(run, "work") {
			t.Errorf("workspace %s, want it in this host's run directory", at.Paths.Workspace)
		}
		// The TERM marker the host reads is this host's copy.
		if err := os.WriteFile(filepath.Join(run, extension.ContainerTermMarker), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if r := b.Settle(extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}); r.Outcome.Kind != domain.OutcomeFailed {
			t.Errorf("settle read the old host's marker: %+v", r.Outcome)
		}
	})
	t.Run("an_exited_container_is_reattached_to_be_collected", func(t *testing.T) {
		a, p := newContainerHost(t), &reattaching{fakeContainers: newFakeContainers(), record: record}
		pin := launchedIn(t, a, p)
		p.containers["c1"].Running, p.containers["c1"].ExitCode = false, 3
		b, bh, _ := successor(t, p, pin)
		if _, err := b.Reattach(ctx, filepath.Join(bh.runRoot, "k", "n")); err != nil {
			t.Fatal(err)
		}
	})
	// The negative controls: what the host can't prove, or the provider
	// can't do, is not adoptable, so the segment is stopped and retried.
	t.Run("refuses", func(t *testing.T) {
		for name, tc := range map[string]struct {
			change   func(a *containerHost, p *reattaching, pin *extension.ContainerPin) extension.ContainerProvider
			wantNone bool
		}{
			"a_provider_that_cant_reattach": {change: func(_ *containerHost, p *reattaching, _ *extension.ContainerPin) extension.ContainerProvider {
				return p.fakeContainers
			}, wantNone: true},
			"a_type_not_declared_with_reattach": {change: func(_ *containerHost, p *reattaching, _ *extension.ContainerPin) extension.ContainerProvider {
				return notReattaching{p}
			}, wantNone: true},
			"a_pin_without_its_paths": {change: func(_ *containerHost, p *reattaching, pin *extension.ContainerPin) extension.ContainerProvider {
				pin.Paths = nil
				return p
			}, wantNone: true},
			"a_container_gone": {change: func(_ *containerHost, p *reattaching, _ *extension.ContainerPin) extension.ContainerProvider {
				delete(p.containers, "c1")
				return p
			}, wantNone: true},
			"a_container_on_another_daemon": {change: func(_ *containerHost, p *reattaching, _ *extension.ContainerPin) extension.ContainerProvider {
				p.containers["c1"].Daemon = "daemon-2"
				return p
			}, wantNone: true},
			"a_container_not_the_executions": {change: func(_ *containerHost, p *reattaching, _ *extension.ContainerPin) extension.ContainerProvider {
				p.containers["c1"].Ref.Labels = map[string]string{extension.ContainerLabelHost: "host-a", extension.ContainerLabelExecution: "y"}
				return p
			}, wantNone: true},
			"a_container_never_started": {change: func(_ *containerHost, p *reattaching, _ *extension.ContainerPin) extension.ContainerProvider {
				p.containers["c1"].StartedAt = time.Time{}
				return p
			}, wantNone: true},
			"a_workspace_on_the_old_host": {change: func(a *containerHost, p *reattaching, pin *extension.ContainerPin) extension.ContainerProvider {
				pin.Paths.Workspace = a.ws
				return p
			}, wantNone: true},
			"the_providers_refusal": {change: func(_ *containerHost, p *reattaching, _ *extension.ContainerPin) extension.ContainerProvider {
				p.refuse = errors.New("the remote doesn't know the run")
				return p
			}},
		} {
			t.Run(name, func(t *testing.T) {
				a, p := newContainerHost(t), &reattaching{fakeContainers: newFakeContainers(), record: record}
				pin := launchedIn(t, a, p)
				provider := tc.change(a, p, pin)
				b, bh, _ := successor(t, provider, pin)
				if _, err := b.Reattach(ctx, filepath.Join(bh.runRoot, "k", "n")); !errors.Is(err, extension.ErrNotAdoptable) {
					t.Fatalf("reattach: %v, want ErrNotAdoptable", err)
				}
				if tc.wantNone && len(p.asked) != 0 {
					t.Errorf("the provider was asked to reattach: %+v", p.asked)
				}
			})
		}
	})
	// A provider that couldn't answer, or says it couldn't reattach just then,
	// decides nothing: the same reattach is good once it can.
	t.Run("a_provider_that_cant_tell_decides_nothing", func(t *testing.T) {
		for name, fail := range map[string]func(*reattaching, error){
			"inspect":  func(p *reattaching, err error) { p.inspectErr = err },
			"reattach": func(p *reattaching, err error) { p.refuse = err },
		} {
			t.Run(name, func(t *testing.T) {
				a, p := newContainerHost(t), &reattaching{fakeContainers: newFakeContainers(), record: record}
				b, bh, _ := successor(t, p, launchedIn(t, a, p))
				run := filepath.Join(bh.runRoot, "k", "n")
				fail(p, fmt.Errorf("%w: the machine is unreachable", extension.ErrAdoptionUnavailable))
				if _, err := b.Reattach(ctx, run); !extension.AdoptionUnavailable(err) {
					t.Fatalf("reattach: %v, want ErrAdoptionUnavailable", err)
				}
				fail(p, nil)
				if _, err := b.Reattach(ctx, run); err != nil {
					t.Fatalf("reattach once the provider answers: %v", err)
				}
			})
		}
	})
	t.Run("refuses_a_run_directory_not_this_hosts", func(t *testing.T) {
		a, p := newContainerHost(t), &reattaching{fakeContainers: newFakeContainers(), record: record}
		pin := launchedIn(t, a, p)
		b, _, _ := successor(t, p, pin)
		if _, err := b.Reattach(ctx, a.run); !errors.Is(err, extension.ErrNotAdoptable) {
			t.Fatalf("reattach into the old host's run directory: %v", err)
		}
	})
	// The same host is the one whose identity the pin names, not one whose
	// state directory has the same path: two machines from one image share
	// every path. The control is the launching host itself.
	t.Run("a_host_workspace_needs_the_launching_host", func(t *testing.T) {
		for name, tc := range map[string]struct {
			instance string
			ok       bool
		}{"another_machine_at_the_same_paths": {"host-b-instance", false}, "the_launching_host": {"host-a-instance", true}} {
			t.Run(name, func(t *testing.T) {
				a, p := newContainerHost(t), &reattaching{fakeContainers: newFakeContainers(), record: record}
				pin := launchedIn(t, a, p)
				pin.Paths.Workspace = a.ws
				b := extension.BindContainer(extension.ContainerBinding{Provider: p, Owner: extension.ResourceOwner{ScopeID: "s", WorkID: "w", ExecutionID: "x"},
					Config: containerConfig(testImage, ""), Host: "host-a", Segment: 2, Protected: []string{a.state}, RunRoot: a.runRoot,
					Toolbelt: a.toolbelt, Records: a.records, Home: a.home, WorkHome: a.home, Instance: tc.instance, Pinned: pin, Now: func() time.Time { return a.now }})
				_, err := b.Reattach(ctx, a.run)
				if !tc.ok {
					if !errors.Is(err, extension.ErrNotAdoptable) || len(p.asked) != 0 {
						t.Fatalf("reattach on another machine with the same paths: %v, asked %d", err, len(p.asked))
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if !p.asked[0].SameHost || p.asked[0].Paths.Workspace != a.ws {
					t.Errorf("reattach %+v", p.asked[0])
				}
			})
		}
	})
	t.Run("a_record_over_the_limit_refuses_the_launch", func(t *testing.T) {
		a, p := newContainerHost(t), &reattaching{fakeContainers: newFakeContainers(), record: &domain.Payload{Schema: "fake.run.v1", Data: []byte(`"` + strings.Repeat("x", extension.MaxContainerRecord) + `"`)}}
		if _, err := a.bind(p, containerConfig(testImage, ""), nil).Launch(ctx, a.needs(), a.launch()); !errors.Is(err, extension.ErrSandboxUnavailable) {
			t.Fatalf("launch: %v", err)
		}
		if len(p.containers) != 0 {
			t.Error("the container was kept")
		}
	})
}
