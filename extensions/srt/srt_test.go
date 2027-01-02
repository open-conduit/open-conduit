package srt_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/srt"
)

func TestParseConfig(t *testing.T) {
	ok := `{"write":["{workspace}","~/.npm","/tmp/x"],"read":{"deny":["~/.ssh"],"allow":["~/.ssh/known_hosts"]},"network":{"allow":["github.com","*.githubusercontent.com"]},"sockets":["{toolbelt}"],"unix_sockets":"all"}`
	if _, err := srt.ParseConfig(json.RawMessage(ok)); err != nil {
		t.Fatalf("valid config: %v", err)
	}
	for _, bad := range []string{
		`{"write":["relative/path"]}`,
		`{"write":["/tmp/*"]}`,
		`{"network":{"allow":["https://github.com"]}}`,
		`{"network":{"allow":"*"}}`,
		`{"unix_sockets":"some"}`,
		`{"extra":true}`,
		`{"read":{"deny":["{elsewhere}/x"]}}`,
	} {
		if err := srt.ValidateConfig(json.RawMessage(bad)); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

// lab is a state directory with an attempt's paths, and a stand-in srt that
// reports a version and runs its command.
type lab struct {
	state, ws, run, records, sock, bin string
}

func newLab(t *testing.T, srtScript string) *lab {
	t.Helper()
	root, _ := filepath.EvalSymlinks(t.TempDir())
	l := &lab{state: filepath.Join(root, "state")}
	l.ws, l.run = filepath.Join(l.state, "ws"), filepath.Join(l.state, "executors", "shell", "runs", "k", "n")
	l.records, l.sock = filepath.Join(l.state, "runs", "k", "sandbox", "r"), filepath.Join(l.state, "runs", "k", "toolbelt.sock")
	for _, d := range []string{l.ws, l.run, l.records} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if srtScript == "" {
		srtScript = `[ "$1" = --version ] && { echo 0.0.81; exit 0; }; exit 0`
	}
	l.bin = filepath.Join(root, "srt")
	if err := os.WriteFile(l.bin, []byte("#!/bin/sh\n"+srtScript+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return l
}

func (l *lab) provider(goos string) *srt.Provider {
	return srt.New(srt.Options{Binary: l.bin, GOOS: goos, LookPath: func(s string) (string, error) {
		if s == l.bin {
			return l.bin, nil
		}
		return exec.LookPath(s)
	}})
}

func (l *lab) policy(cfg string) extension.SandboxPolicy {
	return extension.SandboxPolicy{Config: domain.Payload{Data: json.RawMessage(cfg)}, Paths: extension.SandboxPaths{Workspace: l.ws, Run: l.run, Toolbelt: l.sock, Records: l.records}}
}

// needs are what the host would pass: the executor's, and the protected
// state directory with this attempt's exceptions beneath it.
func (l *lab) needs() extension.SandboxNeeds {
	return extension.SandboxNeeds{Write: []string{l.ws, filepath.Join(l.run, "outputs")}, Read: []string{filepath.Dir(l.sock)},
		ReadOnly: []string{filepath.Join(l.ws, ".git", "config")}, Deny: []string{l.state}, Hosts: []string{"api.anthropic.com"}, Sockets: []string{l.sock}}
}

func (l *lab) launch() extension.SandboxLaunch {
	return extension.SandboxLaunch{Argv: []string{"/bin/echo", "hi"}, Dir: l.ws, Env: []string{"PATH=/usr/bin:/bin", "TMPDIR=/long/child/tmp", "SECRET=s"}, WrapperEnv: []string{"TMPDIR=/tmp"}, RunDir: l.run}
}

const policy = `{"write":["{workspace}"],"read":{"deny":["~/.ssh"]},"network":{"allow":["api.anthropic.com"]},"sockets":["{toolbelt}"],"unix_sockets":"all"}`

type settings struct {
	Network struct {
		AllowedDomains      []string `json:"allowedDomains"`
		StrictAllowlist     bool     `json:"strictAllowlist"`
		AllowUnixSockets    []string `json:"allowUnixSockets"`
		AllowAllUnixSockets bool     `json:"allowAllUnixSockets"`
	} `json:"network"`
	Filesystem struct {
		DenyRead, AllowRead, AllowWrite, DenyWrite []struct {
			Path    string `json:"path"`
			Literal bool   `json:"literal"`
		}
	} `json:"filesystem"`
}

func paths(list []struct {
	Path    string `json:"path"`
	Literal bool   `json:"literal"`
}) []string {
	var out []string
	for _, p := range list {
		if !p.Literal {
			out = append(out, "pattern:"+p.Path)
		}
		out = append(out, p.Path)
	}
	return out
}

func has(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func TestPlan(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		t.Run(goos, func(t *testing.T) {
			if goos == "linux" {
				for _, dep := range []string{"bwrap", "socat", "rg"} {
					if _, err := exec.LookPath(dep); err != nil {
						t.Skip("the Linux plan looks for bwrap, socat and rg")
					}
				}
			}
			l := newLab(t, "")
			plan, err := l.provider(goos).Plan(context.Background(), extension.ResourceOwner{}, l.policy(policy), l.needs(), l.launch())
			if err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(filepath.Join(l.records, "srt.json"))
			if err != nil {
				t.Fatal(err)
			}
			var s settings
			if err := json.Unmarshal(raw, &s); err != nil {
				t.Fatal(err)
			}
			deny, allow, write, ro := paths(s.Filesystem.DenyRead), paths(s.Filesystem.AllowRead), paths(s.Filesystem.AllowWrite), paths(s.Filesystem.DenyWrite)
			home, _ := os.UserHomeDir()
			if !has(deny, l.state) || !has(deny, extension.CanonicalPath(home+"/.ssh")) {
				t.Errorf("denyRead %q, want the state dir and the policy's denies", deny)
			}
			for _, p := range []string{l.ws, l.run, filepath.Dir(l.sock)} {
				if !has(allow, p) {
					t.Errorf("allowRead %q lacks the exception %s", allow, p)
				}
			}
			if !has(write, l.ws) || !has(write, l.run) || len(write) != 2 {
				t.Errorf("allowWrite %q, want exactly the workspace and the run dir", write)
			}
			if !has(ro, filepath.Join(l.ws, ".git", "config")) {
				t.Errorf("denyWrite %q, want the read-only needs", ro)
			}
			if !s.Network.StrictAllowlist || !has(s.Network.AllowedDomains, "api.anthropic.com") || len(s.Network.AllowedDomains) != 1 {
				t.Errorf("network %+v", s.Network)
			}
			if goos == "linux" {
				if !s.Network.AllowAllUnixSockets || plan.Signals != extension.SandboxKill {
					t.Errorf("linux: sockets %+v signals %s", s.Network, plan.Signals)
				}
			} else if !has(s.Network.AllowUnixSockets, l.sock) || plan.Signals != extension.SandboxTerm {
				t.Errorf("darwin: sockets %+v signals %s", s.Network, plan.Signals)
			}
			argv := strings.Join(plan.Argv, " ")
			if !strings.Contains(argv, "TMPDIR=/tmp "+l.bin+" --settings ") || !strings.Contains(argv, "-- /usr/bin/env PATH=/usr/bin:/bin TMPDIR=/long/child/tmp /bin/echo hi") {
				t.Errorf("argv %q, want srt's own TMPDIR and the child's restored inside", argv)
			}
			if strings.Contains(argv, "SECRET") || !has(plan.Env, "SECRET=s") {
				t.Errorf("the child's environment goes in the environment, never the argv: %q %q", argv, plan.Env)
			}
			if plan.Data.Schema != srt.PolicySchema || !strings.Contains(plan.Summary, "srt 0.0.81") {
				t.Errorf("data %s summary %q", plan.Data.Schema, plan.Summary)
			}
		})
	}
}

func TestPlanRefuses(t *testing.T) {
	cases := []struct {
		name, policy, goos, script string
		needs                      func(l *lab, n *extension.SandboxNeeds)
		want                       error
	}{
		{"workspace_not_granted", `{"sockets":["{toolbelt}"]}`, "darwin", "", nil, extension.ErrSandboxDenied},
		{"host_not_granted", `{"write":["{workspace}"],"sockets":["{toolbelt}"]}`, "darwin", "", nil, extension.ErrSandboxDenied},
		{"socket_not_granted", `{"write":["{workspace}"],"network":{"allow":["api.anthropic.com"]}}`, "darwin", "", nil, extension.ErrSandboxDenied},
		{"read_denied_by_policy", `{"write":["{workspace}"],"read":{"deny":["{toolbelt}/.."]},"network":{"allow":["api.anthropic.com"]},"sockets":["{toolbelt}"]}`, "darwin", "", nil, extension.ErrSandboxDenied},
		{"grant_holds_the_state", `{"write":["{workspace}/../.."],"network":{"allow":["api.anthropic.com"]},"sockets":["{toolbelt}"]}`, "darwin", "", nil, extension.ErrSandboxDenied},
		{"grant_inside_the_state", `{"write":["{workspace}","{toolbelt}/.."],"network":{"allow":["api.anthropic.com"]},"sockets":["{toolbelt}"]}`, "darwin", "", func(l *lab, n *extension.SandboxNeeds) {
			n.Read = nil
		}, extension.ErrSandboxDenied},
		{"read_allow_inside_the_state", `{"write":["{workspace}"],"read":{"allow":["{run}/../.."]},"network":{"allow":["api.anthropic.com"]},"sockets":["{toolbelt}"]}`, "darwin", "", nil, extension.ErrSandboxDenied},
		{"read_only_holding_a_grant", policy, "darwin", "", func(l *lab, n *extension.SandboxNeeds) {
			n.ReadOnly = append(n.ReadOnly, filepath.Dir(l.ws))
		}, extension.ErrSandboxUnavailable},
		{"linux_socket_by_path", strings.Replace(policy, `,"unix_sockets":"all"`, "", 1), "linux", "", nil, extension.ErrSandboxUnavailable},
		{"unsupported_platform", policy, "windows", "", nil, extension.ErrSandboxUnavailable},
		{"old_srt", policy, "darwin", `echo 0.0.12`, nil, extension.ErrSandboxUnavailable},
		{"preflight_fails", policy, "darwin", `[ "$1" = --version ] && { echo 0.0.81; exit 0; }; exit 1`, nil, extension.ErrSandboxUnavailable},
		{"degraded", policy, "darwin", `[ "$1" = --version ] && { echo 0.0.81; exit 0; }; echo "seccomp not available - unix socket access not restricted" >&2`, nil, extension.ErrSandboxUnavailable},
		{"bad_config", `{"write":"nope"}`, "darwin", "", nil, extension.ErrSandboxUnavailable},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			l := newLab(t, c.script)
			n := l.needs()
			if c.needs != nil {
				c.needs(l, &n)
			}
			p := l.provider(c.goos)
			if c.goos == "linux" {
				p = srt.New(srt.Options{Binary: l.bin, GOOS: "linux", LookPath: func(s string) (string, error) {
					if s == l.bin {
						return l.bin, nil
					}
					return "/bin/sh", nil
				}})
			}
			if _, err := p.Plan(context.Background(), extension.ResourceOwner{}, l.policy(c.policy), n, l.launch()); !errors.Is(err, c.want) {
				t.Fatalf("err %v, want %v", err, c.want)
			}
		})
	}
}

// A grant may hold a protected path with nothing writable beneath it (the
// fallback toolbelt socket root under /tmp): it is denied inside the grant.
func TestPlanDeniesInsideAGrant(t *testing.T) {
	l := newLab(t, "")
	n := l.needs()
	short := filepath.Join(filepath.Dir(l.state), "short")
	n.Deny = append(n.Deny, short)
	pol := strings.Replace(policy, `"write":["{workspace}"]`, `"write":["{workspace}","`+filepath.Dir(l.state)+`/other","`+filepath.Dir(short)+`"]`, 1)
	// The broad grant holds the state directory too, which has writable
	// paths beneath it: refused.
	if _, err := l.provider("darwin").Plan(context.Background(), extension.ResourceOwner{}, l.policy(pol), n, l.launch()); !errors.Is(err, extension.ErrSandboxDenied) {
		t.Fatalf("a grant holding the state directory: %v, want ErrSandboxDenied", err)
	}
	n.Deny = []string{short}
	if _, err := l.provider("darwin").Plan(context.Background(), extension.ResourceOwner{}, l.policy(pol), n, l.launch()); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(filepath.Join(l.records, "srt.json"))
	var s settings
	_ = json.Unmarshal(raw, &s)
	if !has(paths(s.Filesystem.DenyWrite), short) || !has(paths(s.Filesystem.DenyRead), short) {
		t.Fatalf("the protected path inside the grant is not denied: %s", raw)
	}
}

func TestAdoptRefusesAnotherProcess(t *testing.T) {
	l := newLab(t, "")
	plan, err := l.provider("darwin").Plan(context.Background(), extension.ResourceOwner{}, l.policy(policy), l.needs(), l.launch())
	if err != nil {
		t.Fatal(err)
	}
	// The wrapper (parent) runs nothing: nothing runs outside a sandbox.
	parent := exec.Command("sleep", "30")
	if err := parent.Start(); err != nil {
		t.Fatal(err)
	}
	defer parent.Process.Kill()
	p := l.provider("")
	if err := p.Adopt(context.Background(), plan, parent.Process.Pid, 0); err != nil {
		t.Fatalf("a wrapper with nothing running: %v", err)
	}
	// A root that isn't the wrapper's child.
	other := exec.Command("sleep", "30")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	defer other.Process.Kill()
	if err := p.Adopt(context.Background(), plan, parent.Process.Pid, other.Process.Pid); err == nil {
		t.Fatal("adopted a root that is not the wrapper's child")
	}
	// A child of the wrapper that isn't the recorded root.
	wrapper := exec.Command("/bin/sh", "-c", "sleep 30 & wait")
	if err := wrapper.Start(); err != nil {
		t.Fatal(err)
	}
	defer wrapper.Process.Kill()
	if err := p.Adopt(context.Background(), plan, wrapper.Process.Pid, other.Process.Pid); err == nil {
		t.Fatal("adopted a wrapper running a process outside the sandbox")
	}
}

// The credential paths are denied by default, the keychain on macOS, and on
// Linux, where every unix socket is allowed, the operator's runtime
// directory and ssh agent; a policy lifts one through read.allow or sockets.
func TestPlanDefaultDenies(t *testing.T) {
	l := newLab(t, "")
	home := filepath.Join(filepath.Dir(l.state), "home")
	xdg, agent := filepath.Join(filepath.Dir(l.state), "xdg"), filepath.Join(filepath.Dir(l.state), "agent.sock")
	for _, d := range []string{home + "/.config", xdg} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(agent, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	plan := func(goos, pol string) settings {
		t.Helper()
		p := srt.New(srt.Options{Binary: l.bin, GOOS: goos, Environ: func() []string {
			return []string{"XDG_RUNTIME_DIR=" + xdg, "SSH_AUTH_SOCK=" + agent, "PATH=/usr/bin:/bin"}
		}, LookPath: func(s string) (string, error) {
			if s == l.bin {
				return l.bin, nil
			}
			return "/bin/sh", nil
		}})
		if _, err := p.Plan(context.Background(), extension.ResourceOwner{}, l.policy(pol), l.needs(), l.launch()); err != nil {
			t.Fatalf("%s %s: %v", goos, pol, err)
		}
		raw, _ := os.ReadFile(filepath.Join(l.records, "srt.json"))
		var s settings
		_ = json.Unmarshal(raw, &s)
		return s
	}
	creds := []string{"/.ssh", "/.aws", "/.config/gh", "/.docker/config.json", "/.netrc", "/.gnupg"}
	for _, goos := range []string{"darwin", "linux"} {
		deny := paths(plan(goos, policy).Filesystem.DenyRead)
		for _, c := range creds {
			if !has(deny, home+c) {
				t.Errorf("%s: denyRead %q lacks %s", goos, deny, home+c)
			}
		}
		if has(deny, home+"/Library/Keychains") != (goos == "darwin") {
			t.Errorf("%s: denyRead %q, want the keychain denied on macOS only", goos, deny)
		}
		// macOS allows sockets by path; Linux hides those it can't.
		if has(deny, xdg) != (goos == "linux") || has(deny, agent) != (goos == "linux") {
			t.Errorf("%s: denyRead %q, want the runtime dir and agent hidden on Linux only", goos, deny)
		}
	}
	// A policy lifts a default only by naming it: ~/.config doesn't lift
	// ~/.config/gh.
	lifted := strings.Replace(policy, `"read":{"deny":["~/.ssh"]}`, `"read":{"allow":["~/.aws","~/.config"]}`, 1)
	lifted = strings.Replace(lifted, `"sockets":["{toolbelt}"]`, `"sockets":["{toolbelt}","`+agent+`"]`, 1)
	s := plan("linux", lifted)
	deny, allow := paths(s.Filesystem.DenyRead), paths(s.Filesystem.AllowRead)
	if has(deny, home+"/.aws") || has(deny, agent) || !has(deny, home+"/.config/gh") || !has(deny, home+"/.ssh") || !has(deny, xdg) {
		t.Errorf("denyRead %q, want ~/.aws and the listed agent lifted, the rest kept", deny)
	}
	if has(allow, home+"/.aws") {
		t.Errorf("allowRead %q lists a lifted path that nothing denies", allow)
	}
	// A socket inside the runtime directory is an exception beneath it.
	inside := filepath.Join(xdg, "tool.sock")
	s = plan("linux", strings.Replace(policy, `"sockets":["{toolbelt}"]`, `"sockets":["{toolbelt}","`+inside+`"]`, 1))
	if !has(paths(s.Filesystem.DenyRead), xdg) || !has(paths(s.Filesystem.AllowRead), inside) {
		t.Errorf("a socket in the runtime dir: deny %q allow %q", paths(s.Filesystem.DenyRead), paths(s.Filesystem.AllowRead))
	}
	// A default inside a write grant stays unreadable and unwritable there.
	s = plan("darwin", strings.Replace(policy, `"write":["{workspace}"]`, `"write":["{workspace}","~/.config"]`, 1))
	if !has(paths(s.Filesystem.DenyRead), home+"/.config/gh") || !has(paths(s.Filesystem.DenyWrite), home+"/.config/gh") {
		t.Errorf("~/.config/gh inside the ~/.config grant: deny %q denyWrite %q", paths(s.Filesystem.DenyRead), paths(s.Filesystem.DenyWrite))
	}
	// An exception that holds a default the policy didn't name is refused,
	// naming how to lift it.
	n := l.needs()
	p := srt.New(srt.Options{Binary: l.bin, GOOS: "darwin"})
	_, err := p.Plan(context.Background(), extension.ResourceOwner{}, l.policy(strings.Replace(policy, `"read":{"deny":["~/.ssh"]}`, `"read":{"deny":["~"],"allow":["~/.config"]}`, 1)), n, l.launch())
	if !errors.Is(err, extension.ErrSandboxUnavailable) || !strings.Contains(err.Error(), "denied by default") {
		t.Errorf("an allow holding ~/.config/gh beneath a deny: %v, want ErrSandboxUnavailable naming the default", err)
	}
	// A need beneath a default is refused, as one beneath the policy's own denies.
	n.Read = append(n.Read, home+"/.aws/config")
	if _, err := p.Plan(context.Background(), extension.ResourceOwner{}, l.policy(policy), n, l.launch()); !errors.Is(err, extension.ErrSandboxDenied) {
		t.Errorf("a need beneath ~/.aws: %v, want ErrSandboxDenied", err)
	}
}

// What the host holds is write-denied wherever a grant reaches it, lifted only
// by a grant that names a liftable path, and is no need to read: a policy that
// denies reading it neither refuses the launch nor has its deny lifted.
func TestPlanHoldsPaths(t *testing.T) {
	l := newLab(t, "")
	config, playbooks := filepath.Join(l.ws, ".open-conduit"), filepath.Join(l.ws, "plugin")
	for _, d := range []string{config, playbooks} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	plan := func(t *testing.T, pol string, held ...extension.HeldPath) settings {
		t.Helper()
		p, n := l.policy(pol), l.needs()
		p.Held = held
		for _, h := range held {
			n.ReadOnly = append(n.ReadOnly, h.Path)
		}
		if _, err := l.provider("darwin").Plan(context.Background(), extension.ResourceOwner{}, p, n, l.launch()); err != nil {
			t.Fatal(err)
		}
		raw, _ := os.ReadFile(filepath.Join(l.records, "srt.json"))
		var s settings
		_ = json.Unmarshal(raw, &s)
		return s
	}
	for _, c := range []struct {
		name, write string
		lifted      bool
	}{
		{"workspace", `"{workspace}"`, false},
		{"playbooks_named", `"{workspace}","{workspace}/plugin"`, true},
		{"config_named", `"{workspace}","{workspace}/.open-conduit"`, false},
		{"beneath_the_config_named", `"{workspace}","{workspace}/.open-conduit/state"`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			ro := paths(plan(t, strings.Replace(policy, `"{workspace}"`, c.write, 1),
				extension.HeldPath{Path: config, Folder: l.ws}, extension.HeldPath{Path: playbooks, Folder: l.ws, Liftable: true}).Filesystem.DenyWrite)
			if !has(ro, config) || has(ro, playbooks) == c.lifted {
				t.Errorf("denyWrite %q, want the config, and the playbooks unless lifted (%v)", ro, c.lifted)
			}
		})
	}
	t.Run("reading_denied", func(t *testing.T) {
		folder := filepath.Join(filepath.Dir(l.state), "folder")
		config := filepath.Join(folder, ".open-conduit")
		if err := os.MkdirAll(config, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, write := range []string{`"{workspace}"`, `"{workspace}","` + folder + `"`} {
			pol := strings.Replace(strings.Replace(policy, `"{workspace}"`, write, 1), `"~/.ssh"`, `"`+config+`"`, 1)
			s := plan(t, pol, extension.HeldPath{Path: config, Folder: folder})
			if !has(paths(s.Filesystem.DenyRead), config) || has(paths(s.Filesystem.AllowRead), config) {
				t.Errorf("write %s: denyRead %q allowRead %q, want the policy's deny to stand", write, paths(s.Filesystem.DenyRead), paths(s.Filesystem.AllowRead))
			}
		}
	})
}

// TestPlanRefusesALinkedWrite: a write entry that is a symbolic link, or is
// reached through one the run could replace, is refused by name with the path
// to use instead, and that path is granted. A link above every entry is
// followed, as macOS's /tmp and /var must be.
func TestPlanRefusesALinkedWrite(t *testing.T) {
	l := newLab(t, "")
	root := filepath.Dir(l.state)
	at := func(p string) string { return filepath.Join(root, p) }
	for _, d := range []string{"granted", "real/deep", "state/ws/kept"} {
		if err := os.MkdirAll(at(d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for link, to := range map[string]string{"link": "real", "granted/in": "../real", "state/ws/cache": "kept"} {
		if err := os.Symlink(to, at(link)); err != nil {
			t.Fatal(err)
		}
	}
	plan := func(entries ...string) (settings, error) {
		write, _ := json.Marshal(append([]string{"{workspace}"}, entries...))
		_, err := l.provider("darwin").Plan(context.Background(), extension.ResourceOwner{}, l.policy(strings.Replace(policy, `["{workspace}"]`, string(write), 1)), l.needs(), l.launch())
		var s settings
		if err == nil {
			raw, _ := os.ReadFile(filepath.Join(l.records, "srt.json"))
			_ = json.Unmarshal(raw, &s)
		}
		return s, err
	}
	for _, c := range []struct {
		name  string
		write []string
		// link is the one the refusal names, and use the path it says to put
		// in the policy, which leads to real.
		link, use, real string
	}{
		{"a link", []string{at("link")}, at("link"), at("real"), at("real")},
		{"through a link in another entry", []string{at("granted"), at("granted/in/deep")}, at("granted/in"), at("real/deep"), at("real/deep")},
		{"a link in the workspace", []string{"{workspace}/cache"}, at("state/ws/cache"), "{workspace}/kept", at("state/ws/kept")},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := plan(c.write...)
			if !errors.Is(err, extension.ErrSandboxUnavailable) || !strings.Contains(err.Error(), "symbolic link "+c.link+";") || !strings.Contains(err.Error(), "put the real path, "+c.use+",") {
				t.Fatalf("%v, want sandbox_unavailable that names %s and says to use %s", err, c.link, c.use)
			}
			s, err := plan(append(c.write[:len(c.write)-1:len(c.write)-1], c.use)...)
			if err != nil || !has(paths(s.Filesystem.AllowWrite), c.real) {
				t.Errorf("with the real path: %v, granted %q", err, paths(s.Filesystem.AllowWrite))
			}
		})
	}
	t.Run("a link above every entry", func(t *testing.T) {
		s, err := plan(at("link/deep"))
		if err != nil || !has(paths(s.Filesystem.AllowWrite), at("real/deep")) {
			t.Errorf("%v, granted %q", err, paths(s.Filesystem.AllowWrite))
		}
	})
}

// TestPlanKeepsGrantsInPlace: on macOS the plan denies one name in each granted
// directory, which has srt keep the directory where it is. A grant nothing is at
// yet has none, since the run may be the one to make it, and nor does a file;
// on Linux, where the same deny would make the name, no grant does.
func TestPlanKeepsGrantsInPlace(t *testing.T) {
	l := newLab(t, "")
	root := filepath.Dir(l.state)
	dir, file, absent := filepath.Join(root, "dir"), filepath.Join(root, "file"), filepath.Join(root, "absent")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	pol := strings.Replace(policy, `["{workspace}"]`, `["{workspace}","`+dir+`","`+file+`","`+absent+`"]`, 1)
	for goos, kept := range map[string][]string{"darwin": {l.ws, dir, l.run}, "linux": nil} {
		p := srt.New(srt.Options{Binary: l.bin, GOOS: goos, LookPath: func(s string) (string, error) {
			if s == l.bin {
				return l.bin, nil
			}
			return "/bin/sh", nil
		}})
		if _, err := p.Plan(context.Background(), extension.ResourceOwner{}, l.policy(pol), l.needs(), l.launch()); err != nil {
			t.Fatal(err)
		}
		raw, _ := os.ReadFile(filepath.Join(l.records, "srt.json"))
		var s settings
		_ = json.Unmarshal(raw, &s)
		var got []string
		for _, d := range paths(s.Filesystem.DenyWrite) {
			if filepath.Base(d) == ".open-conduit-kept-in-place" {
				got = append(got, filepath.Dir(d))
			}
		}
		if !slices.Equal(got, kept) {
			t.Errorf("%s keeps %q in place, want %q", goos, got, kept)
		}
	}
}

// TestConfigWarnings: before a run, a write entry that every launch will refuse
// is named by its place in the list, with the path to put there. One that starts
// with a placeholder can't be told, and a policy that is refused warns of
// nothing.
func TestConfigWarnings(t *testing.T) {
	// A short root, so that a warning has room for both paths.
	root, err := os.MkdirTemp("/tmp", "ocsw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	root, _ = filepath.EvalSymlinks(root)
	t.Setenv("HOME", root)
	at := func(p string) string { return filepath.Join(root, p) }
	long := strings.Repeat("d", 160)
	for _, d := range []string{"real/deep", long} {
		if err := os.MkdirAll(at(d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for link, to := range map[string]string{"link": "real", "loop": "loop", "real/in": "deep", long + "-link": long} {
		if err := os.Symlink(to, at(link)); err != nil {
			t.Fatal(err)
		}
	}
	warnings := func(write ...string) []string {
		raw, _ := json.Marshal(map[string]any{"write": write})
		return srt.New(srt.Options{}).ConfigWarnings(raw)
	}
	for _, c := range []struct {
		write []string
		at    string
		says  []string
	}{
		{[]string{"{workspace}", at("link")}, "write/1 ", []string{at("real") + " ", at("link") + ")"}},
		{[]string{at(long + "-link")}, "write/0 ", []string{at(long)}},
		{[]string{"~/link"}, "write/0 ", []string{at("real") + " "}},
		{[]string{"{workspace}/x", at("real"), at("real/in")}, "write/2 ", []string{at("real/deep") + " "}},
		{[]string{at("loop")}, "write/0 ", []string{"can't be checked"}},
	} {
		got := warnings(c.write...)
		if len(got) != 1 || !strings.HasPrefix(got[0], c.at) {
			t.Errorf("%q warns %q, want one about %s", c.write, got, c.at)
			continue
		}
		if len(got[0]) > 300 {
			t.Errorf("%q warns with %d characters, more than are shown: %q", c.write, len(got[0]), got[0])
		}
		for _, s := range c.says {
			if !strings.Contains(got[0], s) {
				t.Errorf("%q warns %q, want it to say %q", c.write, got[0], s)
			}
		}
	}
	for _, write := range [][]string{{"{workspace}", at("real"), at("link/deep"), at("absent")}, {"relative", at("link")}} {
		if got := warnings(write...); len(got) != 0 {
			t.Errorf("%q warns %q, want nothing", write, got)
		}
	}
}

// TestPlanTerminalAndLoopback: on macOS a process that needs terminals, or to
// listen on loopback, is refused unless the policy grants it, and only that
// grant opens them. On Linux it has both of its own, so it needs no grant.
func TestPlanTerminalAndLoopback(t *testing.T) {
	needs := map[string]func(*extension.SandboxNeeds){
		"terminal":         func(n *extension.SandboxNeeds) { n.Terminal = true },
		"network.loopback": func(n *extension.SandboxNeeds) { n.Loopback = true },
	}
	for grant, c := range map[string]struct{ policy, setting string }{
		"terminal":         {strings.Replace(policy, "{", `{"terminal":true,`, 1), `"allowPty": true`},
		"network.loopback": {strings.Replace(policy, `"network":{`, `"network":{"loopback":true,`, 1), `"allowLocalBinding": true`},
	} {
		if c.policy == policy {
			t.Fatalf("the policy doesn't grant %s", grant)
		}
		for _, d := range []struct {
			name, goos, policy string
			needs, opened      bool
			want               error
		}{
			{"not granted", "darwin", policy, true, false, extension.ErrSandboxDenied},
			{"granted", "darwin", c.policy, true, true, nil},
			{"not needed", "darwin", policy, false, false, nil},
			{"linux", "linux", policy, true, false, nil},
		} {
			t.Run(grant+" "+d.name, func(t *testing.T) {
				l := newLab(t, "")
				p := srt.New(srt.Options{Binary: l.bin, GOOS: d.goos, LookPath: func(s string) (string, error) {
					if s == l.bin {
						return l.bin, nil
					}
					return "/bin/sh", nil
				}})
				n := l.needs()
				if d.needs {
					needs[grant](&n)
				}
				_, err := p.Plan(context.Background(), extension.ResourceOwner{}, l.policy(d.policy), n, l.launch())
				if !errors.Is(err, d.want) {
					t.Fatalf("err %v, want %v", err, d.want)
				}
				if d.want != nil {
					if !strings.Contains(err.Error(), grant) {
						t.Fatalf("the refusal doesn't say what is missing: %v", err)
					}
					return
				}
				raw, err := os.ReadFile(filepath.Join(l.records, "srt.json"))
				if err != nil {
					t.Fatal(err)
				}
				if got := strings.Contains(string(raw), c.setting); got != d.opened {
					t.Fatalf("%s %v, want %v:\n%s", c.setting, got, d.opened, raw)
				}
			})
		}
	}
}

// A policy falls short of a need that no attempt's paths could make it satisfy.
func TestSandboxShortfall(t *testing.T) {
	needs := extension.SandboxNeeds{Write: []string{"{workspace}"}, Read: []string{"/etc/hosts"}, Hosts: []string{"api.example.com:443"}}
	for policy, want := range map[string][]string{
		`{}`: {"host api.example.com:443", "write {workspace}"},
		`{"write":["{workspace}"],"network":{"allow":["*.example.com"]}}`:     nil,
		`{"write":["/srv"],"network":{"allow":["api.example.com"]}}`:          nil, // it might hold the workspace
		`{"write":["{workspace}"],"network":{"allow":["other.example.com"]}}`: {"host api.example.com:443"},
		`{"unknown":1}`: nil,
	} {
		if got := srt.New(srt.Options{}).SandboxShortfall(json.RawMessage(policy), needs); !slices.Equal(got, want) {
			t.Errorf("%s falls short of %q, want %q", policy, got, want)
		}
	}
}
