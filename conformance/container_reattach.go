package conformance

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// ReattachHost is one host's side of a reattach: its state directory
// (which Open Conduit protects), the root of its executor's run
// directories and the segment's run directory beneath it, the
// execution's toolbelt socket, token file and container records, the
// Work's home ("" for none) and the host's identity
// (ContainerBinding.Instance).
type ReattachHost struct {
	State, RunRoot, Run          string
	Toolbelt, TokenFile, Records string
	Home, Instance               string
}

// ReattacherFixture is a container provider that reattaches
// (extension.ContainerReattacher) to check, with a launch on host A and
// another host, B, to reattach from.
//
// Once started, the launch's run writes Out to its standard output and
// Err to its standard error, waits for Release, then writes Later to its
// standard output, writes Content to File (a path relative to its run
// directory, beneath a write grant) and exits with Code. Its workspace
// (Launch.Dir) is in its run directory, so it can carry on from another
// host.
type ReattacherFixture struct {
	Provider interface {
		extension.ContainerProvider
		extension.ContainerReattacher
	}
	// Host is the ContainerLabelHost value both hosts share, as hosts
	// sharing state do.
	Host string
	// Name is the binding's provider name, which a provider that places
	// (extension.ContainerPlacer) needs.
	Name string
	// Config is the binding's container config; Needs and Launch a
	// launch on host A (Launch.RunDir is A.Run).
	Config domain.Payload
	Needs  extension.SandboxNeeds
	Launch extension.SandboxLaunch
	A, B   ReattachHost
	// What the run writes and does.
	Out, Err, Later string
	File, Content   string
	Code            int
	// Release lets the run that is waiting go on; Hold makes the next run
	// wait again.
	Release, Hold func() error
	// Orphan starts host A's wrapper (plan, as the broker gave it) and
	// returns once the run has written Out and Err, with the wrapper
	// killed, as its host going takes it, and the run still running.
	Orphan func(plan extension.SandboxPlan) error
	// Wrap runs a wrapper's argv and environment to its end and returns
	// its exit status and everything it wrote to its standard output and
	// error.
	Wrap func(plan extension.SandboxPlan) (int, string)
	// Old is host A's wrapper acting once more, as one whose host was cut
	// off rather than gone would: it relays a TERM to the run and, its
	// connection lost, ends as it would. It returns once it has ended.
	Old func(plan extension.SandboxPlan) error
	// Kill ends the run on its machine behind every wrapper's back (an
	// out-of-memory kill, the machine restarting).
	Kill func(ref extension.ContainerRef) error
	// Ended is how long a killed run may take to be reported ended (30s
	// when zero).
	Ended time.Duration
}

// CheckContainerReattacher checks that a run whose wrapper went with its
// host carries on under a wrapper another host starts (#1016): the
// provider proves it, and the new wrapper exits with the run's status,
// relays what the run writes to its standard output from the reattach on
// (everything it wrote to each of its standard output and error from its
// start, when the provider says it replays: ContainerCreated.Replays), and
// brings what it wrote back to the new host's paths, not the old one's. Once a new wrapper is attached, the old one neither
// signals, stops nor collects the run. A run killed on its machine is
// never reported running, so a reattach to it ends at once without its
// result, and one removed is refused (ErrNotAdoptable).
func CheckContainerReattacher(f ReattacherFixture) error {
	ctx := context.Background()
	if r, ok := f.Provider.(extension.ContainerReattaching); ok && !r.Reattaching() {
		return errors.New("the provider doesn't reattach (Reattaching is false)")
	}
	if f.A.Instance == "" || f.A.Instance == f.B.Instance {
		return errors.New("the fixture's hosts need identities of their own")
	}
	if f.Launch.RunDir != f.A.Run || !extension.Within(f.Launch.Dir, []string{f.A.Run}) {
		return errors.New("the fixture's launch must run in host A's run directory, with its workspace there")
	}
	fileA, fileB := filepath.Join(f.A.Run, f.File), filepath.Join(f.B.Run, f.File)
	// launch launches on host A for execution, and loses its wrapper.
	launch := func(execution string) (extension.ResourceOwner, extension.ContainerPin, extension.SandboxPlan, error) {
		owner := extension.ResourceOwner{ScopeID: "conformance-scope", WorkID: domain.ID("work-" + execution), ExecutionID: domain.ID(execution)}
		for _, p := range []string{fileA, fileB} {
			if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
				return owner, extension.ContainerPin{}, extension.SandboxPlan{}, err
			}
		}
		var pins []extension.ContainerPin
		a := extension.BindContainer(extension.ContainerBinding{Provider: f.Provider, Name: f.Name, Owner: owner, Config: f.Config, Host: f.Host, Segment: 1,
			Protected: []string{f.A.State}, Shared: []string{filepath.Dir(f.A.Toolbelt)}, RunRoot: f.A.RunRoot, Toolbelt: f.A.Toolbelt, TokenFile: f.A.TokenFile,
			Records: f.A.Records, Home: f.A.Home, WorkHome: f.A.Home, Instance: f.A.Instance, Now: time.Now,
			Pin: func(p extension.ContainerPin) error { pins = append(pins, p); return nil }})
		plan, err := a.Launch(ctx, f.Needs, f.Launch)
		if err != nil {
			return owner, extension.ContainerPin{}, plan, fmt.Errorf("launch on host A: %v", err)
		}
		if len(pins) != 1 {
			return owner, extension.ContainerPin{}, plan, errors.New("the launch pinned no container")
		}
		pin := pins[0]
		if pin.Record == nil {
			return owner, pin, plan, errors.New("the provider gave the host no record of the container to pin (ContainerCreated.Record): another host has nothing to reattach from")
		}
		if err := f.Orphan(plan); err != nil {
			return owner, pin, plan, fmt.Errorf("start the run and lose its wrapper: %v", err)
		}
		st, err := f.Provider.Inspect(ctx, extension.ContainerRef{ID: pin.ID})
		if err != nil || !st.Running {
			return owner, pin, plan, fmt.Errorf("the run whose wrapper went must still run: %+v %v", st, err)
		}
		return owner, pin, plan, nil
	}
	successor := func(owner extension.ResourceOwner, pin extension.ContainerPin) *extension.BoundContainer {
		return extension.BindContainer(extension.ContainerBinding{Provider: f.Provider, Name: f.Name, Owner: owner, Config: f.Config, Host: f.Host, Segment: 2,
			Protected: []string{f.B.State}, RunRoot: f.B.RunRoot, Toolbelt: f.B.Toolbelt, TokenFile: f.B.TokenFile, Records: f.B.Records,
			Home: f.B.Home, WorkHome: f.B.Home, Instance: f.B.Instance, Pinned: &pin, Now: time.Now})
	}
	type wrapped struct {
		code int
		out  string
	}
	wrap := func(plan extension.SandboxPlan) <-chan wrapped {
		done := make(chan wrapped, 1)
		go func() { c, o := f.Wrap(plan); done <- wrapped{c, o} }()
		return done
	}
	within := func(done <-chan wrapped, what string) (wrapped, error) {
		select {
		case w := <-done:
			return w, nil
		case <-time.After(2 * time.Minute):
			return wrapped{}, fmt.Errorf("%s never ended", what)
		}
	}

	// A run killed on its machine is not reported running, and a reattach
	// to it ends at once without the run's result; removed, it is refused.
	if err := f.Hold(); err != nil {
		return err
	}
	owner, pin, _, err := launch("conformance-reattach-dead")
	if err != nil {
		return err
	}
	if err := f.Kill(extension.ContainerRef{ID: pin.ID}); err != nil {
		return fmt.Errorf("kill the run: %v", err)
	}
	if f.Ended == 0 {
		f.Ended = 30 * time.Second
	}
	for deadline := time.Now().Add(f.Ended); ; {
		st, err := f.Provider.Inspect(ctx, extension.ContainerRef{ID: pin.ID})
		if err != nil {
			return fmt.Errorf("inspect a killed run: %v", err)
		}
		if !st.Running {
			break
		}
		if time.Now().After(deadline) {
			return errors.New("the run was killed on its machine and its provider still reports it running: a successor would reattach to a dead run")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	if plan, err := successor(owner, pin).Reattach(ctx, f.B.Run); err == nil {
		w, err := within(wrap(plan), "the wrapper a reattach gave a killed run")
		if err != nil {
			return err
		}
		if w.code == f.Code || strings.Contains(w.out, f.Later) {
			return fmt.Errorf("the wrapper a reattach gave a killed run reported it finished (exit %d): %s", w.code, w.out)
		}
	} else if !errors.Is(err, extension.ErrNotAdoptable) {
		return fmt.Errorf("a reattach to a killed run failed with %v, not ErrNotAdoptable", err)
	}
	if err := f.Provider.Remove(ctx, extension.ContainerRef{ID: pin.ID}); err != nil {
		return fmt.Errorf("remove the killed run: %v", err)
	}
	if _, err := successor(owner, pin).Reattach(ctx, f.B.Run); !errors.Is(err, extension.ErrNotAdoptable) {
		return fmt.Errorf("a reattach to a removed run: %v, want ErrNotAdoptable", err)
	}

	// A run carries on under host B's wrapper.
	if err := f.Hold(); err != nil {
		return err
	}
	owner, pin, planA, err := launch("conformance-reattach")
	if err != nil {
		return err
	}
	planB, err := successor(owner, pin).Reattach(ctx, f.B.Run)
	if err != nil {
		return fmt.Errorf("reattach a running run from host B: %v", err)
	}
	done := wrap(planB)
	// The old wrapper, its host cut off rather than gone, acts once more:
	// it must leave the run alone.
	if err := f.Old(planA); err != nil {
		return fmt.Errorf("the old wrapper: %v", err)
	}
	if st, err := f.Provider.Inspect(ctx, extension.ContainerRef{ID: pin.ID}); err != nil || !st.Running {
		return fmt.Errorf("once another wrapper was attached, the old one stopped or signalled the run: %+v %v", st, err)
	}
	if _, err := os.Stat(fileA); err == nil {
		return errors.New("once another wrapper was attached, the old one collected the run to host A")
	}
	if err := f.Release(); err != nil {
		return err
	}
	w, err := within(done, "the reattached wrapper")
	if err != nil {
		return err
	}
	if w.code != f.Code {
		return fmt.Errorf("the reattached wrapper exited %d, not the run's %d: %s", w.code, f.Code, w.out)
	}
	if !strings.Contains(w.out, f.Later) {
		return fmt.Errorf("the reattached wrapper's output lacks what the run wrote to its stdout after the takeover (%q)\n%s", f.Later, w.out)
	}
	if planB.Replays {
		for _, want := range []struct{ text, what string }{{f.Out, "stdout"}, {f.Err, "stderr"}} {
			if !strings.Contains(w.out, want.text) {
				return fmt.Errorf("the reattached wrapper's output lacks what the run wrote to its %s before the takeover (%q): a provider that says it replays relays the run's whole output from its start\n%s", want.what, want.text, w.out)
			}
		}
	}
	if raw, err := os.ReadFile(fileB); err != nil || string(raw) != f.Content {
		return fmt.Errorf("what the run wrote is %q (%v) at host B's path %s, want %q: it comes back to the reattaching host's paths (ContainerReattach.Map)", raw, err, fileB, f.Content)
	}
	if _, err := os.Stat(fileA); err == nil {
		return fmt.Errorf("what the run wrote came back to host A's path %s, which went with its host", fileA)
	}
	if st, err := f.Provider.Inspect(ctx, extension.ContainerRef{ID: pin.ID}); err != nil || st.Running || st.ExitCode != f.Code {
		return fmt.Errorf("the reattached run must have exited %d: %+v %v", f.Code, st, err)
	}
	return f.Provider.Remove(ctx, extension.ContainerRef{ID: pin.ID})
}
