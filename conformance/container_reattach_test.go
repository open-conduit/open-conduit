package conformance

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// machineRun is a run on a machine of its own: what it wrote to its
// output and to File stays there until a wrapper relays and brings it
// back.
type machineRun struct {
	st            extension.ContainerState
	launched      string // the run's File, as it was launched
	out, errs     string
	written       string
	attached      string
	killed, ended bool
	done          chan struct{}
	// dest and from are where the attached wrapper brings the file back
	// and where it starts relaying output.
	dest           string
	fromOut, fromE int
}

// machineReattacher keeps the reattach contract with runs simulated on
// machines of their own; its flags each break one rule.
type machineReattacher struct {
	mu      sync.Mutex
	runs    map[string]*machineRun
	n       int
	release chan struct{}
	f       *ReattacherFixture

	deadAlive, oldSignals, launchedPaths, laterOnly, noReplay bool
}

func (m *machineReattacher) Plan(_ context.Context, _ extension.ResourceOwner, pol extension.ContainerPolicy, _ extension.SandboxNeeds, _ extension.SandboxLaunch) (extension.ContainerPlan, error) {
	cfg, err := extension.ParseContainerConfig(pol.Config.Data)
	if err != nil {
		return extension.ContainerPlan{}, err
	}
	data, _ := json.Marshal(map[string]string{"run": pol.Paths.Run})
	return extension.ContainerPlan{Image: cfg.Image, Data: domain.Payload{Schema: "machine.plan", Data: data}}, nil
}

func (m *machineReattacher) Create(_ context.Context, p extension.ContainerPlan, labels map[string]string) (extension.ContainerCreated, error) {
	var d struct{ Run string }
	_ = json.Unmarshal(p.Data.Data, &d)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.n++
	ref := extension.ContainerRef{ID: "run-" + string(rune('a'+m.n)), Labels: labels}
	m.runs[ref.ID] = &machineRun{st: extension.ContainerState{Ref: ref, Daemon: "machine", Image: p.Image}, launched: filepath.Join(d.Run, m.f.File), done: make(chan struct{})}
	return extension.ContainerCreated{Ref: ref, Daemon: "machine", Argv: []string{"wrap", ref.ID, "first"}, Record: &domain.Payload{Schema: "machine.run", Data: json.RawMessage(`{"id":"` + ref.ID + `"}`)}}, nil
}

func (m *machineReattacher) end(r *machineRun, code int) {
	if r.ended {
		return
	}
	r.ended, r.st.Running, r.st.ExitCode = true, false, code
	close(r.done)
}

// orphan starts the run; its wrapper goes at once, the run carrying on.
func (m *machineReattacher) orphan(plan extension.SandboxPlan) error {
	m.mu.Lock()
	r, ok := m.runs[plan.Argv[1]]
	if !ok {
		m.mu.Unlock()
		return errors.New("no such run")
	}
	release := m.release
	r.st.Running, r.st.StartedAt = true, time.Now()
	r.attached, r.dest = "first", r.launched
	r.out, r.errs = m.f.Out, m.f.Err
	m.mu.Unlock()
	go func() {
		select {
		case <-release:
		case <-r.done:
			return
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if !r.ended {
			r.out += m.f.Later
			r.written = m.f.Content
			m.end(r, m.f.Code)
		}
	}()
	return nil
}

func (m *machineReattacher) Reattach(_ context.Context, ref extension.ContainerRef, at extension.ContainerReattach) (extension.ContainerCreated, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.runs[ref.ID]
	if !ok {
		return extension.ContainerCreated{}, errors.New("no such run")
	}
	m.n++
	r.attached = "wrapper-" + string(rune('a'+m.n))
	r.dest = r.launched
	if here, ok := at.Map(r.launched); ok && !m.launchedPaths {
		r.dest = here
	}
	r.fromOut, r.fromE = 0, 0
	if m.laterOnly {
		r.fromOut, r.fromE = len(r.out), len(r.errs)
	}
	return extension.ContainerCreated{Ref: ref, Daemon: "machine", Argv: []string{"wrap", ref.ID, r.attached}, Replays: !m.noReplay}, nil
}

// wrap is a wrapper: it waits for the run, relays its output and brings
// its file back, while it is the one attached.
func (m *machineReattacher) wrap(plan extension.SandboxPlan) (int, string) {
	m.mu.Lock()
	r, ok := m.runs[plan.Argv[1]]
	m.mu.Unlock()
	if !ok {
		return 125, "no such run"
	}
	<-r.done
	m.mu.Lock()
	defer m.mu.Unlock()
	if r.attached != plan.Argv[2] {
		return 125, "another wrapper attached"
	}
	if r.written != "" {
		if err := os.WriteFile(r.dest, []byte(r.written), 0o600); err != nil {
			return 125, err.Error()
		}
	}
	return r.st.ExitCode, r.out[r.fromOut:] + r.errs[r.fromE:]
}

// old is the first wrapper acting again: it relays TERM only while it is
// the one attached.
func (m *machineReattacher) old(plan extension.SandboxPlan) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.runs[plan.Argv[1]]
	if r.attached == plan.Argv[2] || m.oldSignals {
		r.killed = true
		m.end(r, 143)
	}
	return nil
}

func (m *machineReattacher) kill(ref extension.ContainerRef) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.runs[ref.ID]; ok {
		r.killed = true
		m.end(r, 137)
	}
	return nil
}

func (m *machineReattacher) Signal(context.Context, extension.ContainerRef, string) error { return nil }
func (m *machineReattacher) Stop(_ context.Context, ref extension.ContainerRef, _ time.Duration) error {
	return m.kill(ref)
}

func (m *machineReattacher) Inspect(_ context.Context, ref extension.ContainerRef) (extension.ContainerState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.runs[ref.ID]
	if !ok {
		return extension.ContainerState{Ref: ref, Daemon: "machine", Gone: true}, nil
	}
	st := r.st
	if m.deadAlive && r.killed {
		st.Running = true
	}
	return st, nil
}

func (m *machineReattacher) List(_ context.Context, o extension.ResourceOwner) ([]extension.ContainerState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []extension.ContainerState
	for _, r := range m.runs {
		if o.ExecutionID == "" || r.st.Ref.Labels[extension.ContainerLabelExecution] == string(o.ExecutionID) {
			out = append(out, r.st)
		}
	}
	return out, nil
}

func (m *machineReattacher) Remove(_ context.Context, ref extension.ContainerRef) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.runs[ref.ID]; ok {
		m.end(r, 137)
		delete(m.runs, ref.ID)
	}
	return nil
}

// reattachHost lays out a host's state directory.
func reattachHost(t *testing.T, name string) ReattachHost {
	t.Helper()
	tmp, _ := filepath.EvalSymlinks(t.TempDir())
	state := filepath.Join(tmp, "state")
	h := ReattachHost{State: state, RunRoot: filepath.Join(state, "runs"), Run: filepath.Join(state, "runs", "k", "n"),
		Toolbelt: filepath.Join(state, "x", "toolbelt.sock"), TokenFile: filepath.Join(state, "x", "token"), Records: filepath.Join(state, "x", "container"),
		Home: filepath.Join(tmp, "home"), Instance: name + "-instance"}
	for _, d := range []string{filepath.Join(h.Run, "work"), filepath.Dir(h.Toolbelt), h.Home} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(h.TokenFile, []byte(name+"-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return h
}

func reattacherFixture(t *testing.T, m *machineReattacher) ReattacherFixture {
	a, b := reattachHost(t, "a"), reattachHost(t, "b")
	f := ReattacherFixture{Provider: m, Host: "h",
		Config: domain.Payload{Schema: extension.ContainerConfigSchema, Data: json.RawMessage(`{"image":"machine@sha256:` + strings.Repeat("b", 64) + `"}`)},
		Needs:  extension.SandboxNeeds{Write: []string{filepath.Join(a.Run, "work")}},
		Launch: extension.SandboxLaunch{Argv: []string{"/bin/sh", "-c", "run"}, Dir: filepath.Join(a.Run, "work"), RunDir: a.Run},
		A:      a, B: b, Out: "before the takeover\n", Err: "an early warning\n", Later: "after it\n",
		File: "work/carried.txt", Content: "the run's work", Code: 7,
		Release: func() error { close(m.release); return nil },
		Hold:    func() error { m.release = make(chan struct{}); return nil },
		Orphan:  m.orphan, Wrap: m.wrap, Old: m.old, Kill: m.kill, Ended: time.Second}
	m.runs, m.f = map[string]*machineRun{}, &f
	return f
}

func TestCheckContainerReattacher(t *testing.T) {
	m := &machineReattacher{}
	if err := CheckContainerReattacher(reattacherFixture(t, m)); err != nil {
		t.Fatalf("a provider that keeps the contract fails: %v", err)
	}
	// One that relays only what the run writes from the reattach on, and
	// doesn't say it replays, keeps it too.
	if err := CheckContainerReattacher(reattacherFixture(t, &machineReattacher{laterOnly: true, noReplay: true})); err != nil {
		t.Fatalf("a provider that doesn't replay, and says so, fails: %v", err)
	}
	// Negative controls: each breaks one rule and must fail.
	for name, c := range map[string]struct {
		m    *machineReattacher
		want string
	}{
		"a dead run reported alive":                               {&machineReattacher{deadAlive: true}, "still reports it running"},
		"the old wrapper still signals the run":                   {&machineReattacher{oldSignals: true}, "the old one stopped or signalled"},
		"output brought back to the launched path":                {&machineReattacher{launchedPaths: true}, "host B's path"},
		"replays declared, output relayed only from the reattach": {&machineReattacher{laterOnly: true}, "before the takeover"},
	} {
		err := CheckContainerReattacher(reattacherFixture(t, c.m))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: the check passed, or failed for another reason: %v", name, err)
		}
	}
}
