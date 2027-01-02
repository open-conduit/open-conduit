package extension_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

const testImage = "ghcr.io/acme/agent@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// fakeContainers is a container provider kept in memory, so the contract
// is tested without a container daemon.
type fakeContainers struct {
	daemon     string
	containers map[string]*extension.ContainerState
	listErr    error
	inspectErr error
	created    []map[string]string
	removed    []string
	stopped    []string
	// stopFails leaves a container running after Stop.
	stopFails bool
	planned   struct {
		needs  extension.SandboxNeeds
		policy extension.ContainerPolicy
	}
	n int
	// size is the size Create reports, nil for none.
	size *extension.ContainerSize
}

func newFakeContainers() *fakeContainers {
	return &fakeContainers{daemon: "daemon-1", containers: map[string]*extension.ContainerState{}}
}

func (f *fakeContainers) Plan(_ context.Context, _ extension.ResourceOwner, p extension.ContainerPolicy, n extension.SandboxNeeds, _ extension.SandboxLaunch) (extension.ContainerPlan, error) {
	f.planned.needs, f.planned.policy = n, p
	cfg, err := extension.ParseContainerConfig(p.Config.Data)
	if err != nil {
		return extension.ContainerPlan{}, err
	}
	return extension.ContainerPlan{Image: cfg.Image, Summary: "fake " + cfg.Image[:10], Data: domain.Payload{Schema: "fake.v1", Data: json.RawMessage(`{"mounts":1}`)}}, nil
}

func (f *fakeContainers) Create(_ context.Context, p extension.ContainerPlan, labels map[string]string) (extension.ContainerCreated, error) {
	f.n++
	id := "c" + string(rune('0'+f.n))
	f.created = append(f.created, labels)
	f.containers[id] = &extension.ContainerState{Ref: extension.ContainerRef{ID: id, Labels: labels}, Daemon: f.daemon, Image: p.Image}
	return extension.ContainerCreated{Ref: extension.ContainerRef{ID: id, Labels: labels}, Daemon: f.daemon, Argv: []string{"open-conduit", "container", "run", id}, Size: f.size}, nil
}

// start is what the wrapper's helper does: it starts the container.
func (f *fakeContainers) start(id string, at time.Time) {
	f.containers[id].Running, f.containers[id].StartedAt = true, at
}

func (f *fakeContainers) Signal(context.Context, extension.ContainerRef, string) error { return nil }

func (f *fakeContainers) Stop(_ context.Context, ref extension.ContainerRef, _ time.Duration) error {
	f.stopped = append(f.stopped, ref.ID)
	if c := f.containers[ref.ID]; c != nil && !f.stopFails {
		c.Running, c.ExitCode = false, 143
	}
	return nil
}

func (f *fakeContainers) Inspect(_ context.Context, ref extension.ContainerRef) (extension.ContainerState, error) {
	if f.inspectErr != nil {
		return extension.ContainerState{}, f.inspectErr
	}
	c := f.containers[ref.ID]
	if c == nil {
		return extension.ContainerState{Ref: ref, Daemon: f.daemon, Gone: true}, nil
	}
	return *c, nil
}

func (f *fakeContainers) List(_ context.Context, o extension.ResourceOwner) ([]extension.ContainerState, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []extension.ContainerState
	for _, c := range f.containers {
		if o.ExecutionID == "" || c.Ref.Labels[extension.ContainerLabelExecution] == string(o.ExecutionID) {
			out = append(out, *c)
		}
	}
	return out, nil
}

func (f *fakeContainers) Remove(_ context.Context, ref extension.ContainerRef) error {
	f.removed = append(f.removed, ref.ID)
	delete(f.containers, ref.ID)
	return nil
}

type containerHost struct {
	*sandboxHost
	home string
	pins []extension.ContainerPin
	now  time.Time
}

func newContainerHost(t *testing.T) *containerHost {
	h := &containerHost{sandboxHost: newSandboxHost(t), now: time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)}
	h.records = filepath.Join(h.state, "runs", "k", "container")
	h.home = filepath.Join(filepath.Dir(h.state), "home")
	_ = os.MkdirAll(h.home, 0o700)
	return h
}

func containerConfig(image string, extra string) domain.Payload {
	return domain.Payload{Schema: extension.ContainerConfigSchema, Data: json.RawMessage(`{"image":"` + image + `","write":["{workspace}"],"read":["~/.gitconfig"],"network":{"allow":["api.anthropic.com","*.github.com"]}` + extra + `}`)}
}

func (h *containerHost) bind(p extension.ContainerProvider, cfg domain.Payload, pinned *extension.ContainerPin) *extension.BoundContainer {
	return h.bindAs(extension.ContainerHosts{Host: "host-a"}, p, cfg, pinned)
}

// bindAs binds as a daemon owning hosts' labels.
func (h *containerHost) bindAs(hosts extension.ContainerHosts, p extension.ContainerProvider, cfg domain.Payload, pinned *extension.ContainerPin) *extension.BoundContainer {
	return extension.BindContainer(extension.ContainerBinding{Provider: p, Name: "pool", Owner: extension.ResourceOwner{ScopeID: "s", WorkID: "w", ExecutionID: "x"},
		Config: cfg, Host: hosts.Host, FormerHosts: hosts.Former, Segment: 1, Protected: []string{h.state}, Shared: []string{filepath.Dir(h.toolbelt)}, RunRoot: h.runRoot,
		Toolbelt: h.toolbelt, Records: h.records, Home: h.home, Pinned: pinned, Now: func() time.Time { return h.now },
		Pin: func(p extension.ContainerPin) error { h.pins = append(h.pins, p); return nil }})
}

func (h *containerHost) needs() extension.SandboxNeeds {
	return extension.SandboxNeeds{Write: []string{h.ws}, Read: []string{filepath.Join(h.home, ".gitconfig")}, Hosts: []string{"api.anthropic.com"}, Sockets: []string{h.toolbelt}}
}

// fullCreate refuses Create for capacity, with a reason and a code.
type fullCreate struct {
	*fakeContainers
	reason, code string
}

func (f fullCreate) Create(context.Context, extension.ContainerPlan, map[string]string) (extension.ContainerCreated, error) {
	return extension.ContainerCreated{}, fmt.Errorf("pool: %w", &extension.NoCapacityError{Reason: f.reason, ReasonCode: f.code, InUse: true, Provider: "another"})
}

// TestContainerLaunchKeepsANoCapacityRefusal: Create's refusal reaches the
// host through Refusal even when wrapped, and stays typed for the executor.
func TestContainerLaunchKeepsANoCapacityRefusal(t *testing.T) {
	h := newContainerHost(t)
	b := h.bind(fullCreate{newFakeContainers(), "all nodes full", "nodes"}, containerConfig(testImage, ""), nil)
	_, err := b.Launch(context.Background(), h.needs(), h.launch())
	if !errors.Is(err, extension.ErrNoCapacity) || extension.ContainerReason(err) != "no_capacity" {
		t.Fatalf("launch: %v", err)
	}
	if r := b.Refusal(); r == nil || r.Reason != "all nodes full" || r.ReasonCode != "nodes" || !r.InUse || r.Provider != "pool" {
		t.Fatalf("refusal %+v", r)
	}
	if len(h.pins) != 0 {
		t.Fatalf("a refused launch pinned %+v", h.pins)
	}
}

// stoppingEngine is a provider whose calls named in err fail.
type stoppingEngine struct {
	*fakeContainers
	err map[string]error
}

func (s stoppingEngine) List(ctx context.Context, o extension.ResourceOwner) ([]extension.ContainerState, error) {
	if err := s.err["list"]; err != nil {
		return nil, err
	}
	return s.fakeContainers.List(ctx, o)
}

func (s stoppingEngine) Plan(ctx context.Context, o extension.ResourceOwner, p extension.ContainerPolicy, n extension.SandboxNeeds, l extension.SandboxLaunch) (extension.ContainerPlan, error) {
	if err := s.err["plan"]; err != nil {
		return extension.ContainerPlan{}, err
	}
	return s.fakeContainers.Plan(ctx, o, p, n, l)
}

func (s stoppingEngine) Create(ctx context.Context, p extension.ContainerPlan, labels map[string]string) (extension.ContainerCreated, error) {
	if err := s.err["create"]; err != nil {
		return extension.ContainerCreated{}, err
	}
	return s.fakeContainers.Create(ctx, p, labels)
}

func (s stoppingEngine) Remove(ctx context.Context, ref extension.ContainerRef) error {
	if err := s.err["remove"]; err != nil {
		return err
	}
	return s.fakeContainers.Remove(ctx, ref)
}

// placingEngine is one that places launches, and can't.
type placingEngine struct {
	stoppingEngine
	extension.ContainerPlacer
}

func (p placingEngine) Place(context.Context, extension.ResourceOwner, extension.ContainerPolicy, string) (extension.Placement, error) {
	return extension.Placement{}, p.err["place"]
}

// TestContainerLaunchKeepsAnOutage (#2072): whichever call of a launch the
// engine doesn't answer, the host is told which engine of which provider it
// was. One that names no engine is the refusal any other failure is, and a
// reason that carries a credential isn't passed on.
func TestContainerLaunchKeepsAnOutage(t *testing.T) {
	launch := func(t *testing.T, call string, err error) error {
		h := newContainerHost(t)
		f := newFakeContainers()
		f.containers["old"] = &extension.ContainerState{Ref: extension.ContainerRef{ID: "old", Labels: map[string]string{extension.ContainerLabelExecution: "x"}}, Daemon: f.daemon}
		var p extension.ContainerProvider = stoppingEngine{f, map[string]error{call: err}}
		if call == "place" {
			p = placingEngine{stoppingEngine: p.(stoppingEngine)}
		}
		b := extension.BindContainer(extension.ContainerBinding{Provider: p, Name: "pool", Owner: extension.ResourceOwner{ScopeID: "s", WorkID: "w", ExecutionID: "x"},
			Config: containerConfig(testImage, ""), Host: "host-a", Segment: 1, Protected: []string{h.state}, Shared: []string{filepath.Dir(h.toolbelt)}, RunRoot: h.runRoot,
			Toolbelt: h.toolbelt, Records: h.records, Home: h.home, Withheld: func() []string { return []string{"registry-token"} },
			Pin: func(extension.ContainerPin) error { t.Error("a launch that failed pinned a container"); return nil }})
		_, err = b.Launch(context.Background(), h.needs(), h.launch())
		return err
	}
	for _, call := range []string{"place", "list", "plan", "create", "remove"} {
		t.Run(call, func(t *testing.T) {
			err := launch(t, call, fmt.Errorf("%w: %w", extension.ErrContainerFailed, &extension.OutageError{Service: "Docker", Reason: "no answer", Provider: "another"}))
			var outage *extension.OutageError
			if !errors.As(err, &outage) || *outage != (extension.OutageError{Service: "Docker", Reason: "no answer", Provider: "pool"}) || extension.ContainerReason(err) != extension.ReasonOutage {
				t.Errorf("launch: %v (%+v), want Docker's outage", err, outage)
			}
			if err = launch(t, call, &extension.OutageError{Service: "Docker", Reason: "registry-token refused"}); errors.Is(err, extension.ErrOutage) || !errors.Is(err, extension.ErrSandboxDenied) || strings.Contains(err.Error(), "registry-token") {
				t.Errorf("a reason with a credential: %v", err)
			}
		})
	}
	// A host that asks before it binds (Forward) is given the same answers.
	token := []string{"registry-token"}
	var outage *extension.OutageError
	if err := extension.ContainerOutage("pool", token, fmt.Errorf("forward: %w", &extension.OutageError{Service: "Docker"})); !errors.As(err, &outage) || outage.Provider != "pool" {
		t.Errorf("before it is bound: %v, want Docker's outage", err)
	}
	if err := extension.ContainerOutage("pool", token, &extension.OutageError{Service: "registry-token@engine"}); !errors.Is(err, extension.ErrSandboxDenied) || strings.Contains(err.Error(), "registry-token") {
		t.Errorf("an engine's name with a credential: %v", err)
	}
	if err := extension.ContainerOutage("pool", token, errors.New("refused")); err != nil {
		t.Errorf("a failure that is no outage: %v", err)
	}
	for _, call := range []string{"list", "create"} {
		if err := launch(t, call, &extension.OutageError{Reason: "no answer"}); errors.Is(err, extension.ErrOutage) || !errors.Is(err, extension.ErrSandboxUnavailable) {
			t.Errorf("%s with no engine named: %v, want sandbox_unavailable", call, err)
		}
	}
}

func TestContainerLaunchCreatesAndPins(t *testing.T) {
	h := newContainerHost(t)
	f := newFakeContainers()
	p, err := h.bind(f, containerConfig(testImage, ""), nil).Launch(context.Background(), h.needs(), h.launch())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(p.Argv, " ") != "open-conduit container run c1" || p.Signals != extension.SandboxTerm {
		t.Errorf("plan %+v, want the provider's start argv with term", p)
	}
	if p.Digest != extension.ContainerDigest(testImage, p.Data) {
		t.Errorf("digest %q does not pin the image and policy", p.Digest)
	}
	if len(h.pins) != 1 {
		t.Fatalf("pins %+v", h.pins)
	}
	pin := h.pins[0]
	if pin.ID != "c1" || pin.Image != testImage || pin.Daemon != "daemon-1" || pin.Digest != p.Digest || pin.Run != h.run || !pin.At.Equal(h.now) {
		t.Errorf("pin %+v, want the container, image, daemon and plan", pin)
	}
	if pin.CPUs != 0 || pin.Memory != "" {
		t.Errorf("pin %+v records limits the binding did not set", pin)
	}
	sized := newContainerHost(t)
	if _, err := sized.bind(newFakeContainers(), containerConfig(testImage, `,"limits":{"cpus":4,"memory":"8g"}`), nil).Launch(context.Background(), sized.needs(), sized.launch()); err != nil {
		t.Fatal(err)
	}
	if got := sized.pins[0]; got.CPUs != 4 || got.Memory != "8g" || got.Size != nil {
		t.Errorf("pin %+v, want the planned cpus and memory and no reported size", got)
	}
	l := f.created[0]
	if l[extension.ContainerLabelHost] != "host-a" || l[extension.ContainerLabelExecution] != "x" || l[extension.ContainerLabelSegment] != "1" || l[extension.ContainerLabelDigest] != p.Digest {
		t.Errorf("labels %v", l)
	}
	if f.containers["c1"].Running {
		t.Error("Launch started the container; only the wrapper may")
	}
	if !contains(f.planned.needs.Deny, h.state) || !contains(f.planned.needs.Read, filepath.Dir(h.toolbelt)) {
		t.Errorf("needs %+v, want the protected set and the shared paths merged", f.planned.needs)
	}
}

// A provider that reports the size it provisioned has it pinned beside the
// limits the binding asked for; one that reports an incomplete size has its
// container removed and the launch refused.
func TestContainerLaunchPinsTheReportedSize(t *testing.T) {
	const gib = int64(1) << 30
	h := newContainerHost(t)
	f := newFakeContainers()
	f.size = &extension.ContainerSize{CPUs: 4, MemoryBytes: 16 * gib}
	if _, err := h.bind(f, containerConfig(testImage, `,"limits":{"cpus":3,"memory":"12g"}`), nil).Launch(context.Background(), h.needs(), h.launch()); err != nil {
		t.Fatal(err)
	}
	got := h.pins[0]
	if got.Size == nil || *got.Size != *f.size || got.Size == f.size || got.CPUs != 3 || got.Memory != "12g" {
		t.Errorf("pin %+v (size %+v), want the reported size copied beside the planned limits", got, got.Size)
	}
	for _, bad := range []extension.ContainerSize{{CPUs: 4}, {MemoryBytes: gib}, {CPUs: -1, MemoryBytes: gib}} {
		h := newContainerHost(t)
		f := newFakeContainers()
		f.size = &bad
		_, err := h.bind(f, containerConfig(testImage, ""), nil).Launch(context.Background(), h.needs(), h.launch())
		if !errors.Is(err, extension.ErrSandboxUnavailable) || len(h.pins) != 0 || len(f.removed) != 1 {
			t.Errorf("size %+v: err %v, pins %+v, removed %v; want refused, unpinned and removed", bad, err, h.pins, f.removed)
		}
	}
}

func TestParseMemory(t *testing.T) {
	const kib, mib, gib = int64(1) << 10, int64(1) << 20, int64(1) << 30
	for in, want := range map[string]int64{"512": 512, "512b": 512, "64k": 64 * kib, "8192m": 8 * gib, "8g": 8 * gib, "8G": 8 * gib, "8gb": 8 * gib, "8GiB": 8 * gib, "1t": 1024 * gib, "300Mi": 300 * mib,
		"1.5g": 3 * gib / 2, "0.5G": gib / 2, "512 m": 512 * mib, "8 GiB": 8 * gib, "1p": 1 << 50, "1.0000000001k": kib} {
		if got, err := extension.ParseMemory(in); err != nil || got != want {
			t.Errorf("ParseMemory(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "g", "8x", "8 gigs", "1.5.2g", "-1g", "8  g", ".5g", "99999999999p"} {
		if _, err := extension.ParseMemory(bad); err == nil {
			t.Errorf("ParseMemory(%q) accepted", bad)
		}
	}
}

func TestContainerLaunchRefuses(t *testing.T) {
	cases := []struct {
		name  string
		cfg   domain.Payload
		setup func(h *containerHost, f *fakeContainers, l *extension.SandboxLaunch, n *extension.SandboxNeeds)
		want  error
	}{
		{"image_not_pinned_by_digest", containerConfig("ghcr.io/acme/agent:latest", ""), nil, extension.ErrSandboxUnavailable},
		{"listing_fails", containerConfig(testImage, ""), func(_ *containerHost, f *fakeContainers, _ *extension.SandboxLaunch, _ *extension.SandboxNeeds) {
			f.listErr = errors.New("daemon unreachable")
		}, extension.ErrSandboxUnavailable},
		{"second_container", containerConfig(testImage, ""), func(_ *containerHost, f *fakeContainers, _ *extension.SandboxLaunch, _ *extension.SandboxNeeds) {
			f.containers["old"] = &extension.ContainerState{Ref: extension.ContainerRef{ID: "old", Labels: map[string]string{extension.ContainerLabelExecution: "x"}}, Running: true}
		}, extension.ErrContainerRunning},
		{"write_outside_the_grant", containerConfig(testImage, ""), func(h *containerHost, _ *fakeContainers, _ *extension.SandboxLaunch, n *extension.SandboxNeeds) {
			n.Write = append(n.Write, filepath.Join(h.home, ".ssh"))
		}, extension.ErrSandboxDenied},
		{"read_outside_the_grant", containerConfig(testImage, ""), func(h *containerHost, _ *fakeContainers, _ *extension.SandboxLaunch, n *extension.SandboxNeeds) {
			n.Read = append(n.Read, filepath.Join(h.home, ".ssh", "id_ed25519"))
		}, extension.ErrSandboxDenied},
		{"host_outside_the_grant", containerConfig(testImage, ""), func(_ *containerHost, _ *fakeContainers, _ *extension.SandboxLaunch, n *extension.SandboxNeeds) {
			n.Hosts = append(n.Hosts, "evil.example")
		}, extension.ErrSandboxDenied},
		{"socket_other_than_the_toolbelt", containerConfig(testImage, ""), func(h *containerHost, _ *fakeContainers, _ *extension.SandboxLaunch, n *extension.SandboxNeeds) {
			n.Sockets = append(n.Sockets, filepath.Join(h.home, "docker.sock"))
		}, extension.ErrSandboxDenied},
		{"grant_reaching_the_state", domain.Payload{Data: json.RawMessage(`{"image":"` + testImage + `","write":["{workspace}","{workspace}/../.."]}`)}, nil, extension.ErrSandboxDenied},
		// The shared launch checks (GuardLaunch), as for a process sandbox.
		{"need_inside_the_state", containerConfig(testImage, ""), func(h *containerHost, _ *fakeContainers, _ *extension.SandboxLaunch, n *extension.SandboxNeeds) {
			n.Read = append(n.Read, filepath.Join(h.state, "private", "operator.token"))
		}, extension.ErrSandboxDenied},
		{"hard_link_to_a_protected_file", containerConfig(testImage, ""), func(h *containerHost, _ *fakeContainers, _ *extension.SandboxLaunch, _ *extension.SandboxNeeds) {
			_ = os.Link(filepath.Join(h.state, "private", "operator.token"), filepath.Join(h.ws, "token"))
		}, extension.ErrSandboxDenied},
		{"run_dir_outside_the_executor", containerConfig(testImage, ""), func(h *containerHost, _ *fakeContainers, l *extension.SandboxLaunch, _ *extension.SandboxNeeds) {
			l.RunDir = filepath.Join(h.state, "runs", "k")
		}, extension.ErrSandboxDenied},
		// A mount over a symlink would hold its target, not the link.
		{"read_only_need_is_a_symlink", containerConfig(testImage, ""), func(h *containerHost, _ *fakeContainers, _ *extension.SandboxLaunch, n *extension.SandboxNeeds) {
			_ = os.Symlink(filepath.Join(h.ws, "elsewhere"), filepath.Join(h.ws, "config"))
			n.ReadOnly = append(n.ReadOnly, filepath.Join(h.ws, "config"))
		}, extension.ErrSandboxUnavailable},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newContainerHost(t)
			f := newFakeContainers()
			l, n := h.launch(), h.needs()
			if c.setup != nil {
				c.setup(h, f, &l, &n)
			}
			_, err := h.bind(f, c.cfg, nil).Launch(context.Background(), n, l)
			if !errors.Is(err, c.want) {
				t.Fatalf("err %v, want %v", err, c.want)
			}
			if len(h.pins) != 0 || len(f.created) != 0 {
				t.Error("a refused launch created or pinned a container")
			}
		})
	}
}

func TestContainerLaunchRemovesStoppedContainers(t *testing.T) {
	h := newContainerHost(t)
	f := newFakeContainers()
	f.containers["old"] = &extension.ContainerState{Ref: extension.ContainerRef{ID: "old", Labels: map[string]string{extension.ContainerLabelExecution: "x"}}, ExitCode: 1}
	if _, err := h.bind(f, containerConfig(testImage, ""), nil).Launch(context.Background(), h.needs(), h.launch()); err != nil {
		t.Fatal(err)
	}
	if !contains(f.removed, "old") {
		t.Errorf("removed %v, want the stopped container removed before the launch", f.removed)
	}
}

func TestContainerReason(t *testing.T) {
	if extension.ContainerReason(extension.ErrContainerRunning) != "container_running" || extension.ContainerReason(extension.ErrSandboxDenied) != "sandbox_denied" ||
		extension.ContainerReason(errors.New("x")) != "sandbox_unavailable" {
		t.Fatal("reasons")
	}
}

func TestParseContainerConfig(t *testing.T) {
	for _, bad := range []string{
		`{"image":"alpine"}`,
		`{"image":"alpine:3.20"}`,
		`{"image":"alpine@sha256:abc"}`,
		`{"image":"` + testImage + `","write":["relative"]}`,
		`{"image":"` + testImage + `","network":{"allow":["http://x"]}}`,
		`{"image":"` + testImage + `","limits":{"cpus":-1}}`,
		`{"image":"` + testImage + `","unknown":1}`,
		`{"image":"` + testImage + `","connection":"Cloud Account"}`,
	} {
		if _, err := extension.ParseContainerConfig([]byte(bad)); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
	if _, err := extension.ParseContainerConfig(containerConfig(testImage, `,"limits":{"cpus":4,"memory":"8g","pids":2048}`).Data); err != nil {
		t.Errorf("good config: %v", err)
	}
	// limits.memory is the provider's to read: the host loads one it
	// can't convert rather than refuse a config the provider runs.
	for _, mem := range []string{"1.5g", "512 m", "lots"} {
		if c, err := extension.ParseContainerConfig(containerConfig(testImage, `,"limits":{"memory":"`+mem+`"}`).Data); err != nil || c.Limits.Memory != mem {
			t.Errorf("memory %q: %+v %v", mem, c, err)
		}
	}
	if c, err := extension.ParseContainerConfig(containerConfig(testImage, `,"connection":"cloud-a"`).Data); err != nil || c.Connection != "cloud-a" {
		t.Errorf("a config naming a connection: %+v %v", c, err)
	}
}

// launched launches a container, starts it as the wrapper would, and
// returns the pin a recovering segment carries.
func launched(t *testing.T, h *containerHost, f *fakeContainers) *extension.ContainerPin {
	t.Helper()
	if _, err := h.bind(f, containerConfig(testImage, ""), nil).Launch(context.Background(), h.needs(), h.launch()); err != nil {
		t.Fatal(err)
	}
	f.start("c1", h.now.Add(time.Second))
	pin := h.pins[0]
	return &pin
}

func TestContainerRecover(t *testing.T) {
	ctx := context.Background()
	cfg := containerConfig(testImage, "")
	t.Run("wrapper_alive_adopts_the_pinned_container", func(t *testing.T) {
		h, f := newContainerHost(t), newFakeContainers()
		pin := launched(t, h, f)
		if exit, err := h.bind(f, cfg, pin).Adopt(ctx, true); err != nil || exit.Exited {
			t.Fatalf("adopt: %+v %v", exit, err)
		}
	})
	// #1180: StartedAt is by the container daemon's clock and the pin's time
	// by this host's, so a daemon whose clock is behind has its runs taken
	// back all the same.
	t.Run("a_daemon_with_a_slow_clock_has_its_container_adopted", func(t *testing.T) {
		h, f := newContainerHost(t), newFakeContainers()
		pin := launched(t, h, f)
		f.containers["c1"].StartedAt = pin.At.Add(-time.Hour)
		if exit, err := h.bind(f, cfg, pin).Adopt(ctx, true); err != nil || exit.Exited {
			t.Fatalf("adopt: %+v %v", exit, err)
		}
	})
	// #724: a daemon upgraded mid-run labels new containers with its
	// installation's ID, and adopts the one it made under its path hash.
	// The control: without the former label it is not the daemon's.
	t.Run("upgraded_daemon_adopts_its_container_under_a_former_label", func(t *testing.T) {
		h, f := newContainerHost(t), newFakeContainers()
		pin := launched(t, h, f)
		upgraded := extension.ContainerHosts{Host: "installation-id", Former: []string{"host-a"}}
		if exit, err := h.bindAs(upgraded, f, cfg, pin).Adopt(ctx, true); err != nil || exit.Exited {
			t.Fatalf("adopt under the former label: %+v %v", exit, err)
		}
		if _, err := h.bindAs(extension.ContainerHosts{Host: "installation-id"}, f, cfg, pin).Adopt(ctx, true); !errors.Is(err, extension.ErrNotAdoptable) {
			t.Fatalf("control: adopted without the former label: %v", err)
		}
	})
	t.Run("wrapper_alive_refuses_an_unproven_container", func(t *testing.T) {
		for name, change := range map[string]func(*extension.ContainerState){
			"labels": func(c *extension.ContainerState) {
				c.Ref.Labels = map[string]string{extension.ContainerLabelExecution: "x"}
			},
			"image":         func(c *extension.ContainerState) { c.Image = "ghcr.io/acme/other@sha256:" + strings.Repeat("f", 64) },
			"never_started": func(c *extension.ContainerState) { c.StartedAt = time.Time{} },
		} {
			h, f := newContainerHost(t), newFakeContainers()
			pin := launched(t, h, f)
			change(f.containers["c1"])
			if _, err := h.bind(f, cfg, pin).Adopt(ctx, true); !errors.Is(err, extension.ErrNotAdoptable) {
				t.Errorf("%s: %v, want ErrNotAdoptable", name, err)
			}
		}
	})
	t.Run("wrapper_dead_container_exited_returns_its_code", func(t *testing.T) {
		h, f := newContainerHost(t), newFakeContainers()
		pin := launched(t, h, f)
		f.containers["c1"].Running, f.containers["c1"].ExitCode = false, 3
		exit, err := h.bind(f, cfg, pin).Adopt(ctx, false)
		if err != nil || !exit.Exited || exit.ExitCode != 3 || exit.Interrupted {
			t.Fatalf("adopt: %+v %v, want exit code 3", exit, err)
		}
	})
	t.Run("wrapper_dead_container_running_is_stopped_before_a_retry", func(t *testing.T) {
		h, f := newContainerHost(t), newFakeContainers()
		pin := launched(t, h, f)
		if _, err := h.bind(f, cfg, pin).Adopt(ctx, false); !errors.Is(err, extension.ErrNotAdoptable) {
			t.Fatalf("adopt: %v, want ErrNotAdoptable", err)
		}
		if err := extension.StopContainer(ctx, f, pin, h.records, time.Second); err != nil {
			t.Fatalf("stop: %v", err)
		}
		if !contains(f.stopped, "c1") || f.containers["c1"].Running {
			t.Error("the container still runs")
		}
		if !extension.ContainerSignalled(h.records, "c1") {
			t.Error("the host's stop was not recorded")
		}
	})
	t.Run("stop_confirms_only_once_not_running", func(t *testing.T) {
		h, f := newContainerHost(t), newFakeContainers()
		pin := launched(t, h, f)
		f.stopFails = true
		if err := extension.StopContainer(ctx, f, pin, h.records, time.Second); !errors.Is(err, extension.ErrContainerUnconfirmed) {
			t.Fatalf("stop: %v, want ErrContainerUnconfirmed", err)
		}
	})
	t.Run("container_gone_on_the_same_daemon_lets_replacement_go_ahead", func(t *testing.T) {
		h, f := newContainerHost(t), newFakeContainers()
		pin := launched(t, h, f)
		delete(f.containers, "c1")
		if _, err := h.bind(f, cfg, pin).Adopt(ctx, false); !errors.Is(err, extension.ErrNotAdoptable) {
			t.Fatalf("adopt: %v, want ErrNotAdoptable", err)
		}
		if err := extension.StopContainer(ctx, f, pin, h.records, time.Second); err != nil {
			t.Fatalf("stop: %v, want gone confirmed as not running", err)
		}
	})
	t.Run("daemon_unreachable_blocks_replacement_and_decides_nothing", func(t *testing.T) {
		h, f := newContainerHost(t), newFakeContainers()
		pin := launched(t, h, f)
		f.inspectErr = errors.New("cannot connect")
		for _, alive := range []bool{true, false} {
			if _, err := h.bind(f, cfg, pin).Adopt(ctx, alive); !extension.AdoptionUnavailable(err) || !errors.Is(err, extension.ErrContainerUnconfirmed) {
				t.Fatalf("adopt: %v, want ErrAdoptionUnavailable, unconfirmed", err)
			}
		}
		if err := extension.StopContainer(ctx, f, pin, h.records, time.Second); !errors.Is(err, extension.ErrContainerUnconfirmed) {
			t.Fatalf("stop: %v, want ErrContainerUnconfirmed", err)
		}
	})
	t.Run("different_daemon_blocks_replacement", func(t *testing.T) {
		h, f := newContainerHost(t), newFakeContainers()
		pin := launched(t, h, f)
		f.daemon = "daemon-2"
		delete(f.containers, "c1")
		if _, err := h.bind(f, cfg, pin).Adopt(ctx, false); !errors.Is(err, extension.ErrNotAdoptable) || extension.AdoptionUnavailable(err) {
			t.Fatalf("adopt: %v, want ErrNotAdoptable: another daemon will never know the container", err)
		}
		if err := extension.StopContainer(ctx, f, pin, h.records, time.Second); !errors.Is(err, extension.ErrContainerUnconfirmed) {
			t.Fatalf("stop: %v, want ErrContainerUnconfirmed: gone from another daemon proves nothing", err)
		}
	})
	t.Run("no_pin_no_adoption", func(t *testing.T) {
		h, f := newContainerHost(t), newFakeContainers()
		if _, err := h.bind(f, cfg, nil).Adopt(ctx, true); !errors.Is(err, extension.ErrNotAdoptable) {
			t.Fatalf("adopt: %v, want ErrNotAdoptable", err)
		}
	})
}

func TestContainerUnrequestedTerm(t *testing.T) {
	ctx := context.Background()
	h, f := newContainerHost(t), newFakeContainers()
	b := h.bind(f, containerConfig(testImage, ""), nil)
	if _, err := b.Launch(ctx, h.needs(), h.launch()); err != nil {
		t.Fatal(err)
	}
	done := extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted, Summary: "exit status 0", Data: domain.Payload{Schema: "x.v1", Data: json.RawMessage(`{}`)}}}
	if got := b.Settle(done); got.Outcome.Kind != domain.OutcomeCompleted {
		t.Fatalf("no TERM: %+v", got.Outcome)
	}
	// A link the run made to a file of the host's is no marker.
	outside := filepath.Join(t.TempDir(), "host")
	if err := os.WriteFile(outside, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(h.run, extension.ContainerTermMarker)); err != nil {
		t.Fatal(err)
	}
	if got := b.Settle(done); got.Outcome.Kind != domain.OutcomeCompleted {
		t.Fatalf("a link in the marker's place: %+v", got.Outcome)
	}
	if err := os.Remove(filepath.Join(h.run, extension.ContainerTermMarker)); err != nil {
		t.Fatal(err)
	}
	// The entry stub saw a TERM nobody in Open Conduit sent.
	if err := os.WriteFile(filepath.Join(h.run, extension.ContainerTermMarker), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got := b.Settle(done)
	if got.Outcome.Kind != domain.OutcomeFailed || !strings.Contains(got.Outcome.Summary, "interrupted") || got.Outcome.Data.Schema != "x.v1" {
		t.Fatalf("unrequested TERM: %+v, want interrupted with the executor's data kept", got.Outcome)
	}
	// The same exit, recovered without its wrapper, is interrupted too.
	f.start("c1", h.now.Add(time.Second))
	f.containers["c1"].Running = false
	exit, err := h.bind(f, containerConfig(testImage, ""), &h.pins[0]).Adopt(ctx, false)
	if err != nil || !exit.Interrupted {
		t.Fatalf("recovered exit %+v %v, want interrupted", exit, err)
	}
	// A TERM the host sent is the host's.
	if err := extension.RecordContainerSignal(h.records, "c1", "term"); err != nil {
		t.Fatal(err)
	}
	if got := b.Settle(done); got.Outcome.Kind != domain.OutcomeCompleted {
		t.Fatalf("host TERM: %+v, want the executor's result", got.Outcome)
	}
}

func TestReconcileContainers(t *testing.T) {
	f := newFakeContainers()
	add := func(id, host, exec string) {
		f.containers[id] = &extension.ContainerState{Ref: extension.ContainerRef{ID: id, Labels: map[string]string{extension.ContainerLabelHost: host, extension.ContainerLabelExecution: exec}}}
	}
	add("live", "host-a", "x1")
	add("terminal", "host-a", "x2")
	add("gone", "host-a", "x3")
	add("other-host", "host-b", "x2")
	n, err := extension.ReconcileContainers(context.Background(), f, "host-a", func(ids []domain.ID) (map[domain.ID]bool, error) {
		return map[domain.ID]bool{"x1": true, "x2": false}, nil
	})
	if err != nil || n != 2 {
		t.Fatalf("reconcile removed %d: %v, want 2", n, err)
	}
	if len(f.removed) != 2 || !contains(f.removed, "terminal") || !contains(f.removed, "gone") {
		t.Errorf("removed %v, want the terminal and gone executions' containers only", f.removed)
	}
	f.listErr = errors.New("unreachable")
	if _, err := extension.ReconcileContainers(context.Background(), f, "host-a", nil); err == nil {
		t.Error("a failed listing reconciled")
	}
}

// TestReconcileFormerHostContainers (#724): under a former label (the path
// hash older versions used, which another installation at the same path
// shares) reconcile removes only what belongs to an execution the daemon
// knows and is over, never one it doesn't know. Under its own label an unknown execution is gone, as before.
func TestReconcileFormerHostContainers(t *testing.T) {
	f := newFakeContainers()
	add := func(id, host, exec string) {
		f.containers[id] = &extension.ContainerState{Ref: extension.ContainerRef{ID: id, Labels: map[string]string{extension.ContainerLabelHost: host, extension.ContainerLabelExecution: exec}}}
	}
	add("former-live", "path-hash", "x1")
	add("former-ended", "path-hash", "x2")
	add("former-unknown", "path-hash", "x-theirs")
	add("own-unknown", "installation-id", "x3")
	add("someone-else", "other-id", "x2")
	hosts := extension.ContainerHosts{Host: "installation-id", Former: []string{"path-hash"}}
	n, err := extension.ReconcileHostContainers(context.Background(), f, hosts, func(ids []domain.ID) (map[domain.ID]extension.ContainerKeep, error) {
		return map[domain.ID]extension.ContainerKeep{"x1": extension.ContainerKeepAll, "x2": extension.ContainerKeepNone}, nil
	})
	if err != nil || n != 2 {
		t.Fatalf("reconcile removed %d: %v, want 2", n, err)
	}
	if len(f.removed) != 2 || !contains(f.removed, "former-ended") || !contains(f.removed, "own-unknown") {
		t.Errorf("removed %v, want the ended execution's under the former label and the unknown one's under its own", f.removed)
	}
	// Without the former label, none of those are the daemon's.
	f.removed = nil
	if n, err := extension.ReconcileHostContainers(context.Background(), f, extension.ContainerHosts{Host: "installation-id"}, func([]domain.ID) (map[domain.ID]extension.ContainerKeep, error) {
		return nil, nil
	}); err != nil || n != 0 || len(f.removed) != 0 {
		t.Fatalf("no former label: removed %d %v %v", n, err, f.removed)
	}
}

func TestRemoveAndMountsFailClosed(t *testing.T) {
	ctx := context.Background()
	owner := extension.ResourceOwner{ExecutionID: "x"}
	f := newFakeContainers()
	f.containers["run"] = &extension.ContainerState{Ref: extension.ContainerRef{ID: "run", Labels: map[string]string{extension.ContainerLabelExecution: "x"}}, Running: true, Mounts: []string{"/ws"}}
	if m, err := extension.ContainerMounts(ctx, f, owner); err != nil || len(m) != 1 || m[0] != "/ws" {
		t.Errorf("mounts %v %v", m, err)
	}
	if err := extension.RemoveContainers(ctx, f, owner); !errors.Is(err, extension.ErrContainerRunning) {
		t.Errorf("remove a running container: %v", err)
	}
	f.containers["run"].Running = false
	if err := extension.RemoveContainers(ctx, f, owner); err != nil || len(f.containers) != 0 {
		t.Errorf("remove: %v, left %v", err, f.containers)
	}
	f.listErr = errors.New("unreachable")
	if _, err := extension.ContainerMounts(ctx, f, owner); err == nil {
		t.Error("mounts from a failed listing")
	}
	if err := extension.RemoveContainers(ctx, f, owner); err == nil {
		t.Error("remove after a failed listing")
	}
}

func TestGuardLaunchIsShared(t *testing.T) {
	h := newSandboxHost(t)
	guard := extension.LaunchGuard{Protected: []string{h.state}, Shared: []string{filepath.Dir(h.toolbelt)}, RunRoot: h.runRoot, Toolbelt: h.toolbelt,
		Records: h.records, Dir: h.ws, RunDir: h.run, Needs: extension.SandboxNeeds{Write: []string{h.ws}, Sockets: []string{h.toolbelt}}}
	g, err := extension.GuardLaunch(guard)
	if err != nil || g.Workspace != h.ws || g.Run != h.run || !contains(g.Protected, h.state) {
		t.Fatalf("guard %+v %v", g, err)
	}
	link := filepath.Join(h.ws, "token")
	if err := os.Link(filepath.Join(h.state, "private", "operator.token"), link); err != nil {
		t.Fatal(err)
	}
	if _, err := extension.GuardLaunch(guard); !errors.Is(err, extension.ErrSandboxDenied) {
		t.Fatalf("hard link: %v, want ErrSandboxDenied", err)
	}
	// The same refusal reaches both brokers.
	if _, err := extension.WrapLaunch(context.Background(), h.bind(&fakeSandbox{}, ""), guard.Needs, h.launch()); !errors.Is(err, extension.ErrSandboxDenied) {
		t.Errorf("sandbox: %v", err)
	}
	ch := &containerHost{sandboxHost: h, home: h.ws, now: time.Now()}
	if _, err := ch.bind(newFakeContainers(), containerConfig(testImage, ""), nil).Launch(context.Background(), guard.Needs, h.launch()); !errors.Is(err, extension.ErrSandboxDenied) {
		t.Errorf("container: %v", err)
	}
	_ = os.Remove(link)
	guard.Needs.Read = []string{filepath.Join(h.state, "private")}
	if _, err := extension.GuardLaunch(guard); !errors.Is(err, extension.ErrSandboxDenied) {
		t.Fatalf("protected read: %v, want ErrSandboxDenied", err)
	}
}

// TestGuardLaunchAtSiteUnderALink: a workspace at the launch's site has
// no host directory, so its path is compared as written. A need inside it
// passes even when the host's state directory is reached through a link
// (macOS's /tmp), and one beside it in the state is still refused.
func TestGuardLaunchAtSiteUnderALink(t *testing.T) {
	h := newSandboxHost(t)
	link := filepath.Join(t.TempDir(), "state-link")
	if err := os.Symlink(h.state, link); err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(link, "resources", "git", "workspaces", "clone-1")
	guard := extension.LaunchGuard{Protected: []string{h.state}, Shared: []string{filepath.Dir(h.toolbelt)}, RunRoot: h.runRoot, Toolbelt: h.toolbelt,
		Records: h.records, Dir: ws, RunDir: h.run, AtSite: true, Needs: extension.SandboxNeeds{Write: []string{ws, filepath.Join(ws, "src")}}}
	if _, err := extension.GuardLaunch(guard); err != nil {
		t.Fatalf("a need in the site's workspace: %v", err)
	}
	guard.Needs.Write = append(guard.Needs.Write, filepath.Join(link, "private"))
	if _, err := extension.GuardLaunch(guard); !errors.Is(err, extension.ErrSandboxDenied) {
		t.Fatalf("a need beside the site's workspace in the state: %v, want ErrSandboxDenied", err)
	}
}

// TestContainerShortfall: the needs a grant can be seen never to satisfy
// before any launch, and none where only the attempt's paths could tell.
func TestContainerShortfall(t *testing.T) {
	needs := extension.SandboxNeeds{Write: []string{"{workspace}", "~/.config/tool", "relative"}, Read: []string{"{run}/mcp.json", "/opt/tool"}, Hosts: []string{"api.anthropic.com"}}
	for _, tc := range []struct {
		name string
		cfg  extension.ContainerConfig
		want []string
	}{
		// ~ and relative needs are outside the vocabulary: the Work's home
		// is always granted, and ~ in a grant is the daemon's own.
		{"empty", extension.ContainerConfig{}, []string{"host api.anthropic.com", "read /opt/tool", "write {workspace}"}},
		{"covered", func() extension.ContainerConfig {
			c := extension.ContainerConfig{Write: []string{"{workspace}"}, Read: []string{"/opt"}}
			c.Network.Allow = []string{"*.anthropic.com"}
			return c
		}(), nil},
		{"only {workspace} beneath", extension.ContainerConfig{Write: []string{"{workspace}/src"}}, []string{"host api.anthropic.com", "write {workspace}"}},
		{"an absolute entry might hold the workspace", extension.ContainerConfig{Write: []string{"/srv"}}, []string{"host api.anthropic.com", "read /opt/tool"}},
		{"a ~ entry might hold either", extension.ContainerConfig{Write: []string{"~/work"}}, []string{"host api.anthropic.com"}},
		{"{run} entries hold neither", extension.ContainerConfig{Write: []string{"{run}/x"}}, []string{"host api.anthropic.com", "read /opt/tool", "write {workspace}"}},
	} {
		if got := extension.ContainerShortfall(tc.cfg, needs); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestHostAllowed(t *testing.T) {
	allow := []string{"api.anthropic.com", "*.github.com", "proxy.local:8080"}
	for host, want := range map[string]bool{
		"api.anthropic.com": true, "API.anthropic.com": true, "codeload.github.com": true, "github.com": false,
		"proxy.local:8080": true, "proxy.local:9090": false, "proxy.local": false, "evil.example": false,
	} {
		if got := extension.HostAllowed(host, allow); got != want {
			t.Errorf("%s: %v, want %v", host, got, want)
		}
	}
}

// TestContainerWorkHome: the Work's home is granted read-write and is an
// exception to the protected set for that launch only: it reaches the
// provider's paths, a need inside it passes, and the same need without it
// is refused as inside Open Conduit's state.
func TestContainerWorkHome(t *testing.T) {
	h := newContainerHost(t)
	home := filepath.Join(h.state, "homes", "abc")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	needs := h.needs()
	needs.Write = append(needs.Write, home, filepath.Join(home, "projects"))
	bind := func(f *fakeContainers, workHome string) *extension.BoundContainer {
		return extension.BindContainer(extension.ContainerBinding{Provider: f, Owner: extension.ResourceOwner{ScopeID: "s", WorkID: "w", ExecutionID: "x"},
			Config: containerConfig(testImage, ""), Host: "host-a", Segment: 1, Protected: []string{h.state}, Shared: []string{filepath.Dir(h.toolbelt)},
			RunRoot: h.runRoot, Toolbelt: h.toolbelt, Records: h.records, Home: h.home, WorkHome: workHome, Now: func() time.Time { return h.now },
			Pin: func(extension.ContainerPin) error { return nil }})
	}
	f := newFakeContainers()
	if _, err := bind(f, home).Launch(context.Background(), needs, h.launch()); err != nil {
		t.Fatalf("a need in the Work's home: %v", err)
	}
	if f.planned.policy.Paths.Home != home {
		t.Errorf("the provider's home is %q, want %q", f.planned.policy.Paths.Home, home)
	}
	if _, err := bind(newFakeContainers(), "").Launch(context.Background(), needs, h.launch()); !errors.Is(err, extension.ErrSandboxDenied) {
		t.Errorf("the home without being the Work's: %v, want sandbox_denied", err)
	}
	// A home holding what Open Conduit protects is refused.
	if _, err := bind(newFakeContainers(), h.state).Launch(context.Background(), h.needs(), h.launch()); !errors.Is(err, extension.ErrSandboxDenied) {
		t.Errorf("a home over the state directory: %v, want sandbox_denied", err)
	}
}

// TestContainerAttachLabels: an attach container is labelled as one; a
// segment's launch removes a running one rather than refusing, and
// reconcile leaves a running one beside its finished execution.
func TestContainerAttachLabels(t *testing.T) {
	h := newContainerHost(t)
	f := newFakeContainers()
	b := extension.BindContainer(extension.ContainerBinding{Provider: f, Owner: extension.ResourceOwner{ScopeID: "s", WorkID: "w", ExecutionID: "x"},
		Config: containerConfig(testImage, ""), Host: "host-a", Attach: true, Protected: []string{h.state}, Shared: []string{filepath.Dir(h.toolbelt)},
		RunRoot: h.runRoot, Records: h.records, Home: h.home, Now: func() time.Time { return h.now },
		Pin: func(p extension.ContainerPin) error { h.pins = append(h.pins, p); return nil }})
	if _, err := b.Launch(context.Background(), extension.SandboxNeeds{Write: []string{h.ws}}, h.launch()); err != nil {
		t.Fatal(err)
	}
	if len(f.created) != 1 || f.created[0][extension.ContainerLabelSegment] != extension.ContainerSegmentAttach || len(h.pins) != 1 {
		t.Fatalf("created %v, pins %v", f.created, h.pins)
	}
	f.start("c1", h.now.Add(time.Second))
	_, err := extension.ReconcileContainers(context.Background(), f, "host-a", func([]domain.ID) (map[domain.ID]bool, error) { return map[domain.ID]bool{}, nil })
	if err != nil || len(f.removed) != 0 {
		t.Fatalf("reconcile removed a running attach: %v, %v", f.removed, err)
	}
	if _, err := h.bind(f, containerConfig(testImage, ""), nil).Launch(context.Background(), h.needs(), h.launch()); err != nil {
		t.Fatalf("a segment beside a running attach: %v", err)
	}
	if !contains(f.removed, "c1") {
		t.Errorf("the attach container was not removed: %v", f.removed)
	}
}

// TestContainerLaunchCanonicalPaths: a container mounts canonical paths, so
// a launch's argv and environment naming its directories through a
// symbolic link (macOS's /tmp) reach the provider canonical.
func TestContainerLaunchCanonicalPaths(t *testing.T) {
	h := newContainerHost(t)
	link := filepath.Join(filepath.Dir(h.state), "linked-state")
	if err := os.Symlink(h.state, link); err != nil {
		t.Fatal(err)
	}
	via := func(p string) string { return link + strings.TrimPrefix(p, h.state) }
	f := &argvRecorder{fakeContainers: newFakeContainers()}
	run := h.run
	h.runRoot = via(h.runRoot)
	l := h.launch()
	l.Dir, l.RunDir = via(h.ws), via(run)
	l.Argv = []string{"claude", "--mcp-config", via(filepath.Join(run, "mcp.json")), "--other", "/elsewhere"}
	l.Env = []string{"HOME=" + via(run), "OS_ENDPOINT=unix://" + via(run) + "/x.sock", "KEEP=x"}
	needs := h.needs()
	needs.Write = []string{via(h.ws)}
	if _, err := h.bind(f, containerConfig(testImage, ""), nil).Launch(context.Background(), needs, l); err != nil {
		t.Fatal(err)
	}
	if got := f.launch.Argv; got[2] != filepath.Join(run, "mcp.json") || got[4] != "/elsewhere" {
		t.Errorf("argv %v", got)
	}
	if got := strings.Join(f.launch.Env, " "); got != "HOME="+run+" OS_ENDPOINT=unix://"+run+"/x.sock KEEP=x" {
		t.Errorf("env %s", got)
	}
	if f.launch.Dir != h.ws || f.launch.RunDir != run {
		t.Errorf("dirs %s %s", f.launch.Dir, f.launch.RunDir)
	}
}

// argvRecorder keeps the launch the provider was asked to plan.
type argvRecorder struct {
	*fakeContainers
	launch extension.SandboxLaunch
}

func (r *argvRecorder) Plan(ctx context.Context, o extension.ResourceOwner, p extension.ContainerPolicy, n extension.SandboxNeeds, l extension.SandboxLaunch) (extension.ContainerPlan, error) {
	r.launch = l
	return r.fakeContainers.Plan(ctx, o, p, n, l)
}
