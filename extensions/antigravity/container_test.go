package antigravity_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/antigravity"
)

// fakeBroker stands in for the host's container broker: its plan runs the
// launch's argv as it is, on the host, with the secrets exported as the
// container's entry stub would and an `os` on its PATH as its image has,
// unless bare, and it records what it was asked for.
type fakeBroker struct {
	mu       sync.Mutex
	needs    []extension.SandboxNeeds
	launches []extension.SandboxLaunch
	refuse   error
	adopted  []bool
	exit     extension.ContainerExit
	bare     bool
}

func (b *fakeBroker) Launch(_ context.Context, n extension.SandboxNeeds, l extension.SandboxLaunch) (extension.SandboxPlan, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.needs, b.launches = append(b.needs, n), append(b.launches, l)
	if b.refuse != nil {
		return extension.SandboxPlan{}, b.refuse
	}
	argv := append(append([]string{"env"}, l.Secrets...), l.Argv...)
	if !b.bare {
		argv = append([]string{"env", "PATH=" + osDir + ":" + containerPath}, argv...)
	}
	return extension.SandboxPlan{Argv: argv, Env: l.Env, Signals: extension.SandboxTerm}, nil
}

func (b *fakeBroker) Adopt(_ context.Context, alive bool) (extension.ContainerExit, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.adopted = append(b.adopted, alive)
	return b.exit, nil
}

func (b *fakeBroker) last() (extension.SandboxNeeds, extension.SandboxLaunch) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.needs[len(b.needs)-1], b.launches[len(b.launches)-1]
}

// containerPath is the PATH a container launch has.
const containerPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// TestInAContainer: a container binding's CLI runs with the Work's home as
// HOME, a Linux PATH, its API key as a secret of the launch and never in its
// environment, the container's own `os` as the MCP server taking its endpoint
// from the CLI's environment, and needs that name the workspace, the home, the
// token's directory, the toolbelt socket, the Gemini API and a terminal. An
// event injected mid-turn is a follow-up turn on the same conversation, and the
// next segment resumes the conversation from the home.
func TestInAContainer(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	e := f.executor()
	home := filepath.Join(f.fake, "work-home")
	tokens := filepath.Join(f.fake, "tokens")
	for _, d := range []string{home, tokens} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	barrier := filepath.Join(f.fake, "go")
	cfg := f.config(map[string]any{"secret_env": map[string]string{"gemini": "GEMINI_API_KEY"}}, map[string]string{"FAKE_BARRIER": barrier, "GH_TOKEN": "gh-secret"})
	f.set("tidy", `cat "$RUN/toolbelt/.agents/mcp_config.json" > "$d/mcp"`+"\n")
	b := &fakeBroker{}
	req := func(exec string) extension.RunRequest {
		r := request("work-c", exec, cfg)
		r.Context.Container, r.Context.ContainerHome = b, home
		r.Context.Secrets = map[string]string{"gemini": "key-test"}
		r.Context.ToolbeltEndpoint, r.Context.ToolbeltToken, r.Context.ToolbeltDir = "unix:///tmp/toolbelt.sock", "secret-token", osDir
		r.Context.ToolbeltTokenFile = filepath.Join(tokens, "token")
		return r
	}
	if err := os.WriteFile(filepath.Join(tokens, "token"), []byte("secret-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	h, err := e.Run(context.Background(), req("exec-1"))
	if err != nil {
		t.Fatal(err)
	}
	if err := waitFile(filepath.Join(f.fake, "started-1")); err != nil {
		t.Fatal(err)
	}
	if err := e.Inject(context.Background(), "exec-1", domain.Event{ID: "ev-late", Type: "github.issue.comment", Data: domain.Payload{Data: []byte(`{"author":"alex","body":"also this"}`)}}); err != nil {
		t.Fatal(err)
	}
	// What a failed Inject and its retry leave: an earlier entry for the
	// same Event with no .json, and one for another Event. Neither is
	// delivered, so the follow-up turn shows the Event once.
	records, _ := filepath.Glob(filepath.Join(f.state, "runs", "*", "*.records"))
	if len(records) != 1 {
		t.Fatalf("records %v", records)
	}
	inbox := filepath.Join(strings.TrimSuffix(records[0], ".records"), "inbox")
	sum := sha256.Sum256([]byte("ev-late"))
	late := hex.EncodeToString(sum[:12])
	orphan := sha256.Sum256([]byte("ev-orphan"))
	for name, body := range map[string]string{
		"000009-" + hex.EncodeToString(orphan[:12]) + ".md": "ORPHAN",
		"000000-" + late + ".md":                            "DUPLICATE",
	} {
		if err := os.WriteFile(filepath.Join(inbox, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(barrier, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := h.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome.Kind != domain.OutcomeHandoff || !slices.Equal(res.ConsumedInputs, []domain.ID{"ev-late"}) {
		t.Fatalf("the contained segment: %+v consumed %v\n%s", res.Outcome, res.ConsumedInputs, f.read("call-1"))
	}

	needs, launch := b.last()
	if launch.Argv[0] != "/bin/sh" || launch.Argv[3] != "antigravity-segment" {
		t.Fatalf("the container runs %q, want the /bin/sh driver", launch.Argv[:4])
	}
	if !slices.Equal(launch.Secrets, []string{"GEMINI_API_KEY=key-test", "GH_TOKEN=gh-secret"}) {
		t.Fatalf("launch secrets %v", launch.Secrets)
	}
	for _, kv := range launch.Env {
		if strings.Contains(kv, "key-test") || strings.Contains(kv, "gh-secret") || strings.Contains(kv, "secret-token") || strings.HasPrefix(kv, "TMPDIR=") {
			t.Fatalf("the launch environment holds %q", kv)
		}
	}
	if !slices.Equal(needs.Write, []string{workdir(t, f, "work-c"), home}) || !slices.Equal(needs.Read, []string{tokens}) ||
		!slices.Equal(needs.ReadOnly, []string{inbox}) || !slices.Equal(needs.Sockets, []string{"/tmp/toolbelt.sock"}) || !slices.Equal(needs.Hosts, []string{geminiHost}) || !needs.Terminal || !needs.Loopback {
		t.Fatalf("needs %+v", needs)
	}

	if !slices.Contains(launch.Env, "PATH="+containerPath) {
		t.Fatalf("the launch environment %v", launch.Env)
	}
	env, args, mcp := f.read("env-1"), f.read("call-1"), f.read("mcp")
	for _, want := range []string{"HOME=" + home + "\n", "GEMINI_API_KEY=key-test\n", "OS_ENDPOINT=unix:///tmp/toolbelt.sock\n", "OS_TOKEN_FILE=" + filepath.Join(tokens, "token") + "\n"} {
		if !strings.Contains(env, want) {
			t.Fatalf("agy's environment lacks %q:\n%s", want, env)
		}
	}
	if !strings.Contains(mcp, `"command":"os"`) || strings.Contains(mcp, `"env"`) || strings.Contains(mcp, osDir) {
		t.Fatalf("the toolbelt's server isn't the container's own: %s", mcp)
	}
	if strings.Contains(args+mcp, "secret-token") || resumes(args) != "" || !strings.HasPrefix(args, "--settings\n"+`{"modelProvider":"gemini"}`+"\n") {
		t.Fatalf("first turn's args:\n%s", args)
	}
	if follow := f.read("call-2"); resumes(follow) != "conversation-1" {
		t.Fatalf("follow-up turn:\n%s", follow)
	}
	if in := f.read("stdin-2"); !strings.HasPrefix(in, "## Arrived during this turn\n\n") || strings.Count(in, "also this") != 1 || strings.Contains(in, "ORPHAN") || strings.Contains(in, "DUPLICATE") {
		t.Fatalf("follow-up message:\n%s", in)
	}
	if _, err := os.Stat(filepath.Join(f.fake, "call-3")); err == nil {
		t.Fatal("the driver ran a third turn with nothing pending")
	}

	// The next segment resumes the conversation in a new container.
	res = run(t, e, req("exec-2"))
	if d := data(t, res); res.Outcome.Kind != domain.OutcomeHandoff || d.Kind != "events" {
		t.Fatalf("second segment: %+v %+v", res.Outcome, d)
	}
	if second := f.read("call-3"); resumes(second) != "conversation-1" {
		t.Fatalf("second segment's turn:\n%s", second)
	}
	if len(b.launches) != 2 {
		t.Fatalf("%d container launches, want one for each segment", len(b.launches))
	}
}

// workdir is the folder a workspace-free binding's Work runs in.
func workdir(t *testing.T, f *fixture, work string) string {
	t.Helper()
	matches, _ := filepath.Glob(filepath.Join(f.state, "work", "*"))
	for _, m := range matches {
		if info, err := os.Stat(m); err == nil && info.IsDir() {
			return m
		}
	}
	t.Fatalf("no folder for %s", work)
	return ""
}

// TestContainerToolbeltIsItsOwn: a host with no `os` still gives a
// contained run its toolbelt, since the container has an `os` of its own. The
// control: a run on that host gets none.
func TestContainerToolbeltIsItsOwn(t *testing.T) {
	t.Parallel()
	for _, contained := range []bool{true, false} {
		f := newFixture(t)
		r := request("work-t", "exec-t", f.config(nil, nil))
		r.Context.ToolbeltEndpoint, r.Context.ToolbeltToken = "unix:///tmp/toolbelt.sock", "secret-token"
		if contained {
			r.Context.Container, r.Context.ContainerHome = &fakeBroker{}, filepath.Join(f.fake, "home")
			if err := os.MkdirAll(r.Context.ContainerHome, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if res := run(t, f.executor(), r); res.Outcome.Kind == domain.OutcomeFailed {
			t.Fatalf("contained %v: %+v", contained, res.Outcome)
		}
		if got := strings.Contains(f.read("call-1"), "\n--add-dir\n"); got != contained {
			t.Errorf("contained %v: given the toolbelt %v:\n%s", contained, got, f.read("call-1"))
		}
		if got := strings.Contains(f.read("env-1"), "OS_ENDPOINT=unix:///tmp/toolbelt.sock\n"); got != contained {
			t.Errorf("contained %v: given its endpoint %v", contained, got)
		}
	}
}

// TestContainerFailsClosed: a launch the broker refuses, one the host gave no
// home and one whose image has no toolbelt client each run nothing and fail
// with the reason.
func TestContainerFailsClosed(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	e := f.executor()
	for _, c := range []struct {
		name, home, reason string
		refuse             error
		bare               bool
	}{
		{"refused", filepath.Join(f.fake, "home"), "sandbox_denied", extension.ErrSandboxDenied, false},
		{"running", filepath.Join(f.fake, "home"), "container_running", extension.ErrContainerRunning, false},
		{"no_home", "", "sandbox_unavailable", nil, false},
		// An image with no `os` in it.
		{"no_toolbelt", filepath.Join(f.fake, "home"), "start_failed", nil, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			_ = os.MkdirAll(filepath.Join(f.fake, "home"), 0o700)
			r := request("work-"+c.name, "exec-"+c.name, f.config(nil, nil))
			r.Context.Container, r.Context.ContainerHome = &fakeBroker{refuse: c.refuse, bare: c.bare}, c.home
			r.Context.ToolbeltEndpoint, r.Context.ToolbeltToken = "unix:///tmp/toolbelt.sock", "secret-token"
			res := run(t, e, r)
			if res.Outcome.Kind != domain.OutcomeFailed || data(t, res).Reason != c.reason {
				t.Fatalf("%+v %+v", res.Outcome, data(t, res))
			}
			if _, err := os.Stat(filepath.Join(f.fake, "call-1")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("a turn ran")
			}
		})
	}
}

// TestContainerEndpoint: a binding that points the CLI at another endpoint
// needs that host and not Google's, and one that signs in with Google Cloud's
// credentials says none, since its hosts depend on the project.
func TestContainerEndpoint(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for i, c := range []struct {
		env   map[string]string
		hosts []string
	}{
		{map[string]string{"GOOGLE_GEMINI_BASE_URL": "https://gemini.example.com/api"}, []string{"gemini.example.com"}},
		{map[string]string{"GOOGLE_GEMINI_BASE_URL": "http://127.0.0.1:8080"}, []string{"127.0.0.1:8080"}},
		{map[string]string{"AGY_ADC_AUTH": "true"}, nil},
	} {
		b := &fakeBroker{}
		id := strconv.Itoa(i)
		r := request("work-p"+id, "exec-p"+id, f.config(nil, c.env))
		r.Context.Container, r.Context.ContainerHome = b, filepath.Join(f.fake, "home")
		_ = os.MkdirAll(r.Context.ContainerHome, 0o700)
		if res := run(t, f.executor(), r); res.Outcome.Kind == domain.OutcomeFailed {
			t.Fatalf("%+v", res.Outcome)
		}
		if needs, _ := b.last(); !slices.Equal(needs.Hosts, c.hosts) {
			t.Fatalf("with %v: hosts %v, want %v", c.env, needs.Hosts, c.hosts)
		}
	}
}

// remadeWorkspace is a workspace the host says was made again.
type remadeWorkspace struct {
	dir    string
	remade bool
}

func (w remadeWorkspace) Acquire(context.Context, extension.ResourceRequest) (extension.Resource, error) {
	return extension.Resource{Kind: "workspace", Ref: "work-1", Dir: w.dir, Remade: w.remade, RemadeNote: "Unsaved drafts are gone."}, nil
}
func (w remadeWorkspace) Lookup(ctx context.Context, _ string) (extension.Resource, error) {
	return w.Acquire(ctx, extension.ResourceRequest{})
}

// TestToldItsWorkspaceWasMadeAgain: only a turn whose workspace was
// made again is told so.
func TestToldItsWorkspaceWasMadeAgain(t *testing.T) {
	t.Parallel()
	for _, remade := range []bool{true, false} {
		f := newFixture(t)
		r := request("work-r", "exec-r", f.config(nil, nil))
		r.Context.Resources = remadeWorkspace{t.TempDir(), remade}
		if res := run(t, f.executor(), r); res.Outcome.Kind == domain.OutcomeFailed {
			t.Fatalf("%+v", res.Outcome)
		}
		if told := strings.Contains(f.read("stdin-1"), "## Your workspace was made again"); told != remade || strings.Contains(f.read("stdin-1"), "Unsaved drafts are gone.") != remade {
			t.Errorf("remade %v, told %v", remade, told)
		}
	}
}

// askedWorkspace keeps what the turn asked for.
type askedWorkspace struct {
	remadeWorkspace
	asked *extension.ResourceRequest
}

func (w askedWorkspace) Acquire(ctx context.Context, r extension.ResourceRequest) (extension.Resource, error) {
	*w.asked = r
	return w.remadeWorkspace.Acquire(ctx, r)
}

// TestAllWorkOnAnItemHasItsBranch: Work whose context names the item it is
// on asks for that item's branch.
func TestAllWorkOnAnItemHasItsBranch(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	r := request("work-b", "exec-b", f.config(map[string]any{"branch": "agent/{key}"}, nil))
	r.Work.CorrelationKeys = []domain.CorrelationKey{{Source: "linear/eng", ExternalID: "issue/ENG-1/claim/2"}}
	r.Work.Context = extension.ItemContext("linear.work.v1", "issue/ENG-1")
	var asked extension.ResourceRequest
	r.Context.Resources = askedWorkspace{remadeWorkspace{dir: t.TempDir()}, &asked}
	if res := run(t, f.executor(), r); res.Outcome.Kind == domain.OutcomeFailed {
		t.Fatalf("%+v", res.Outcome)
	}
	if string(asked.Params.Data) != `{"branch":"agent/issue/ENG-1"}` {
		t.Fatalf("asked for %s", asked.Params.Data)
	}
}

// movedWorkspace is a workspace the host says holds another version than
// the Work's last turn started with.
type movedWorkspace struct{ remadeWorkspace }

func (w movedWorkspace) Acquire(context.Context, extension.ResourceRequest) (extension.Resource, error) {
	return extension.Resource{Kind: "workspace", Ref: "work-1", Dir: w.dir, Snapshot: "v2", MovedFrom: "v1"}, nil
}

// TestToldItsWorkspaceMoved: a turn whose workspace holds another
// version is told both.
func TestToldItsWorkspaceMoved(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	r := request("work-m", "exec-m", f.config(nil, nil))
	r.Context.Resources = movedWorkspace{remadeWorkspace{dir: t.TempDir()}}
	if res := run(t, f.executor(), r); res.Outcome.Kind == domain.OutcomeFailed {
		t.Fatalf("%+v", res.Outcome)
	}
	p := f.read("stdin-1")
	for _, want := range []string{"## Your workspace is at another version", "`v2`", "`v1`"} {
		if !strings.Contains(p, want) {
			t.Errorf("the prompt has no %q:\n%s", want, p)
		}
	}
}

// behindWorkspace is a workspace the host says there is a newer version than,
// which the Work's earlier turns were told of when told is set.
type behindWorkspace struct {
	remadeWorkspace
	told bool
}

func (w behindWorkspace) Acquire(context.Context, extension.ResourceRequest) (extension.Resource, error) {
	return extension.Resource{Kind: "workspace", Ref: "work-1", Dir: w.dir, Snapshot: "v1", Latest: "v2", LatestTold: w.told}, nil
}

// TestToldOfANewerVersion: a turn is told of a newer version upstream
// than its workspace holds, and one that carries on from a turn that was told
// isn't told again.
func TestToldOfANewerVersion(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	dir := t.TempDir()
	for i, told := range []bool{false, true} {
		r := request("work-n", "exec-"+strconv.Itoa(i), f.config(nil, nil))
		r.Context.Resources = behindWorkspace{remadeWorkspace{dir: dir}, told}
		if res := run(t, f.executor(), r); res.Outcome.Kind == domain.OutcomeFailed {
			t.Fatalf("%+v", res.Outcome)
		}
		p := f.read("stdin-" + strconv.Itoa(i+1))
		if said := strings.Contains(p, "## There is a newer version upstream than in your workspace") && strings.Contains(p, "`v2`"); said == told {
			t.Errorf("turn %d told %v:\n%s", i+1, said, p)
		}
	}
}

const geminiHost = "generativelanguage.googleapis.com"

// TestLaunchNeeds: every confined launch writes its working directory, reaches
// the model's API and opens terminals; a refused config needs nothing.
func TestLaunchNeeds(t *testing.T) {
	if n := antigravity.LaunchNeeds(json.RawMessage(`{}`)); !slices.Equal(n.Write, []string{"{workspace}"}) || !slices.Equal(n.Hosts, []string{geminiHost}) || !n.Terminal || !n.Loopback {
		t.Fatalf("default needs %+v", n)
	}
	if n := antigravity.LaunchNeeds(json.RawMessage(`{"sandbox":"nope"}`)); len(n.Write)+len(n.Hosts) != 0 || n.Terminal || n.Loopback {
		t.Fatalf("a refused config needs %+v", n)
	}
}

// TestVersionProbe: the probe doctor runs in a container's image is the
// binding's CLI with a container's PATH.
func TestVersionProbe(t *testing.T) {
	argv, env := antigravity.VersionProbe(json.RawMessage(`{"binary":"/opt/agy"}`))
	if !slices.Equal(argv, []string{"/opt/agy", "--version"}) || !slices.Equal(env, []string{"PATH=" + containerPath}) {
		t.Fatalf("%v %v", argv, env)
	}
	if argv, _ := antigravity.VersionProbe(json.RawMessage(`{"sandbox":"nope"}`)); argv != nil {
		t.Fatalf("a refused config probes %v", argv)
	}
}

func (*fakeBroker) Reattach(context.Context, string) (extension.SandboxPlan, error) {
	return extension.SandboxPlan{}, extension.ErrNotAdoptable
}

// siteBroker is a container at a site: the wrapper runs in the run
// directory, since the workspace isn't on the host.
type siteBroker struct{ fakeBroker }

func (b *siteBroker) Launch(ctx context.Context, n extension.SandboxNeeds, l extension.SandboxLaunch) (extension.SandboxPlan, error) {
	p, err := b.fakeBroker.Launch(ctx, n, l)
	p.Dir = l.RunDir
	return p, err
}

// siteWorkspace is a workspace at a site: its directory isn't on the host,
// and the files the run asked for come back read there.
type siteWorkspace struct {
	dir   string
	asked *[]string
}

func (w siteWorkspace) Acquire(_ context.Context, r extension.ResourceRequest) (extension.Resource, error) {
	*w.asked = r.Files
	return extension.Resource{Kind: "workspace", Ref: "lease", Dir: w.dir, Site: "ssh/runner", Files: map[string]string{
		".open-conduit/playbooks/work-issue.md": "---\nx: 1\n---\n- Read at the site.\n"}}, nil
}
func (w siteWorkspace) Lookup(ctx context.Context, _ string) (extension.Resource, error) {
	return w.Acquire(ctx, extension.ResourceRequest{})
}

// playbookPlugin is a plugin directory with a work-issue playbook.
func playbookPlugin(t *testing.T) string {
	t.Helper()
	plugins := t.TempDir()
	skill := filepath.Join(plugins, "skills", "work-issue")
	if err := os.MkdirAll(skill, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skill, "SKILL.md"), []byte("Work the issue."), 0o600); err != nil {
		t.Fatal(err)
	}
	return plugins
}

// TestWorkspaceAtSite (#1180): the host can't read a workspace at the
// container's site, so the turn asks the provider for the playbook's
// additions and takes them from what it read there.
func TestWorkspaceAtSite(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	home, plugins := t.TempDir(), playbookPlugin(t)
	var asked []string
	r := request("work-s", "exec-s", f.config(map[string]any{"playbook": "work-issue", "plugin_dir": plugins}, nil))
	r.Context.Container, r.Context.ContainerHome = &siteBroker{}, home
	r.Context.Resources = siteWorkspace{dir: filepath.Join(f.fake, "at-site", "ws"), asked: &asked}
	if res := run(t, f.executor(), r); res.Outcome.Kind == domain.OutcomeFailed {
		t.Fatalf("%+v", res.Outcome)
	}
	if !slices.Equal(asked, []string{".open-conduit/playbooks/work-issue.md"}) {
		t.Errorf("asked for %v, want the playbook's additions", asked)
	}
	if got := f.read("stdin-1"); !strings.Contains(got, "- Read at the site.") || strings.Contains(got, "x: 1") {
		t.Errorf("prompt %q, want the site's additions without frontmatter", got)
	}
}

// demandedWorkspace is a workspace made on demand: none until dir is set, and
// then the one the agent asked for.
//
// Until then files are what the project holds, or can't be read at all when
// they are nil.
type demandedWorkspace struct {
	remadeWorkspace
	problem string
	files   map[string]string
}

func (w demandedWorkspace) Acquire(_ context.Context, r extension.ResourceRequest) (extension.Resource, error) {
	if w.dir == "" {
		res := extension.Resource{Unmade: true, Snapshot: "v1", Asked: w.problem != "", Problem: w.problem, Unread: len(r.Files) > 0 && w.files == nil, Files: map[string]string{}}
		for _, name := range r.Files {
			if text, ok := w.files[name]; ok {
				res.Files[name] = text
			}
		}
		return res, nil
	}
	return extension.Resource{Kind: "workspace", Ref: "work-1", Dir: w.dir, Snapshot: "v1", Asked: true}, nil
}

// TestStartsBeforeItsWorkspace: a run whose workspace isn't made yet runs
// in the Work's own directory and is told so once. When what the agent asked
// for couldn't be made it goes on there and is told why, and when it was, the
// same session goes on in it.
func TestStartsBeforeItsWorkspace(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	dir := t.TempDir()
	const none, failed, ready = "## You have no workspace yet", "## Your workspace couldn't be made", "## Your workspace is ready"
	for i, turn := range []struct {
		w    demandedWorkspace
		want string
	}{
		{demandedWorkspace{}, none},
		{demandedWorkspace{}, ""},
		{demandedWorkspace{problem: "There is no room for it."}, failed},
		{demandedWorkspace{remadeWorkspace: remadeWorkspace{dir: dir}}, ready},
	} {
		r := request("work-d", "exec-d"+strconv.Itoa(i), f.config(nil, nil))
		r.Context.Resources = turn.w
		res := run(t, f.executor(), r)
		if res.Outcome.Kind == domain.OutcomeFailed {
			t.Fatalf("turn %d: %+v", i+1, res.Outcome)
		}
		p := f.read("stdin-" + strconv.Itoa(i+1))
		for _, note := range []string{none, failed, ready} {
			if strings.Contains(p, note) != (note == turn.want) {
				t.Errorf("turn %d, want %q:\n%s", i+1, turn.want, p)
			}
		}
		if turn.want == failed && !strings.Contains(p, "There is no room for it.") {
			t.Errorf("turn %d isn't told why:\n%s", i+1, p)
		}
		if made := turn.w.dir != ""; made != (res.Workspace != nil) {
			t.Errorf("turn %d's history has the workspace %+v", i+1, res.Workspace)
		}
	}
}

// Before it has a workspace, a run starts among the project's instructions as
// they are at its Work's version, and is given its playbook's additions. What
// can't be read is said to be missing, and leaves what an earlier run was given.
func TestHasTheProjectsInstructionsBeforeItsWorkspace(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	config := map[string]any{"playbook": "work-issue", "plugin_dir": playbookPlugin(t)}
	const additions = ".open-conduit/playbooks/work-issue.md"
	const given, unread = "You have been given the project's own instructions", "instructions couldn't be read"
	for i, turn := range []struct {
		files  map[string]string
		has    string
		prompt []string
		not    string
	}{
		{map[string]string{"AGENTS.md": "one", "README.md": "no instructions", additions: "- An addition."}, "one", []string{"- An addition.", given}, unread},
		{map[string]string{"AGENTS.md": "two"}, "two", nil, "- An addition."},
		{nil, "two", nil, given},
		{map[string]string{}, "", nil, given},
	} {
		r := request("work-r", "exec-r"+strconv.Itoa(i), f.config(config, nil))
		r.Context.Resources = demandedWorkspace{files: turn.files}
		if res := run(t, f.executor(), r); res.Outcome.Kind == domain.OutcomeFailed {
			t.Fatalf("turn %d: %+v", i+1, res.Outcome)
		}
		dirs, _ := filepath.Glob(filepath.Join(f.state, "work", "*"))
		if len(dirs) != 1 {
			t.Fatalf("turn %d ran in one of %q", i+1, dirs)
		}
		if got, _ := os.ReadFile(filepath.Join(dirs[0], "AGENTS.md")); string(got) != turn.has {
			t.Errorf("turn %d started among the instructions %q, want %q", i+1, got, turn.has)
		}
		if _, err := os.Stat(filepath.Join(dirs[0], "README.md")); err == nil {
			t.Errorf("turn %d was given another file of the project", i+1)
		}
		p := f.read("stdin-" + strconv.Itoa(i+1))
		for _, want := range turn.prompt {
			if !strings.Contains(p, want) {
				t.Errorf("turn %d wasn't told %q:\n%s", i+1, want, p)
			}
		}
		if strings.Contains(p, turn.not) {
			t.Errorf("turn %d was told %q:\n%s", i+1, turn.not, p)
		}
	}
	r := request("work-u", "exec-u", f.config(config, nil))
	r.Context.Resources = demandedWorkspace{}
	if res := run(t, f.executor(), r); res.Outcome.Kind == domain.OutcomeFailed {
		t.Fatalf("%+v", res.Outcome)
	}
	if p := f.read("stdin-5"); !strings.Contains(p, unread) {
		t.Errorf("a first turn whose project can't be read was told:\n%s", p)
	}
}
