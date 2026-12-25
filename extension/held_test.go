package extension_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// heldFolder is an included folder laid out as the review bot's is, beneath
// bots/, with a workspace beside it.
type heldFolder struct{ root, bots, folder, config, playbooks, elsewhere string }

func newHeldFolder(t *testing.T) heldFolder {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := heldFolder{root: root, bots: filepath.Join(root, "bots"), folder: filepath.Join(root, "bots", "review"), elsewhere: filepath.Join(root, "elsewhere")}
	f.config, f.playbooks = filepath.Join(f.folder, ".open-conduit"), filepath.Join(f.folder, "plugin")
	for _, d := range []string{f.config, filepath.Join(f.playbooks, "skills"), f.elsewhere} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{filepath.Join(f.config, "config.json"), filepath.Join(f.playbooks, "skills", "SKILL.md")} {
		if err := os.WriteFile(p, []byte("operator's\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f heldFolder) held() []extension.HeldPath {
	return []extension.HeldPath{{Path: f.config, Folder: f.folder}, {Path: f.playbooks, Folder: f.folder, Liftable: true}}
}

func TestHoldPaths(t *testing.T) {
	f := newHeldFolder(t)
	skills, inConfig := filepath.Join(f.playbooks, "skills"), filepath.Join(f.config, "playbooks")
	for _, c := range []struct {
		name   string
		grants []string
		want   []string
	}{
		{"the folder", []string{f.folder}, []string{f.config, f.playbooks}},
		{"a directory above it", []string{f.bots}, []string{f.config, f.playbooks}},
		{"out of reach", []string{f.elsewhere}, nil},
		{"playbooks named", []string{f.folder, f.playbooks}, []string{f.config}},
		{"only beneath the playbooks named", []string{f.folder, skills}, []string{f.config, f.playbooks, skills}},
		{"config named", []string{f.folder, f.config}, []string{f.config, f.playbooks}},
		{"beneath the config named", []string{inConfig}, []string{inConfig}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := extension.HoldPaths(f.held(), c.grants, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range c.want {
				if !slices.Contains(got, w) {
					t.Errorf("held %q, want %s among it", got, w)
				}
			}
			for _, p := range []string{f.config, f.playbooks} {
				if slices.Contains(got, p) && !slices.Contains(c.want, p) {
					t.Errorf("held %q, want %s left out", got, p)
				}
			}
		})
	}
}

// Where no read-only path would hold, the launch is refused, with words that
// name the folder; out of the grant's reach, each is no reason to refuse.
func TestHoldPathsFailsClosed(t *testing.T) {
	for _, c := range []struct {
		name, says string
		kind       error
		setup      func(t *testing.T, f *heldFolder) (writes []string)
	}{
		{"the config is gone", "doesn't exist", extension.ErrSandboxUnavailable, func(t *testing.T, f *heldFolder) []string {
			must(t, os.RemoveAll(f.config))
			return nil
		}},
		{"the folder is a link", "symbolic link", extension.ErrSandboxUnavailable, func(t *testing.T, f *heldFolder) []string {
			must(t, os.Rename(f.folder, filepath.Join(f.elsewhere, "real")))
			must(t, os.Symlink(filepath.Join(f.elsewhere, "real"), f.folder))
			return nil
		}},
		{"the config is a link", "symbolic link", extension.ErrSandboxUnavailable, func(t *testing.T, f *heldFolder) []string {
			must(t, os.Rename(f.config, filepath.Join(f.elsewhere, "real")))
			must(t, os.Symlink("../../elsewhere/real", f.config))
			return nil
		}},
		{"the config has another name", "hard link", extension.ErrSandboxUnavailable, func(t *testing.T, f *heldFolder) []string {
			must(t, os.Link(filepath.Join(f.config, "config.json"), filepath.Join(f.folder, "copy.json")))
			return nil
		}},
		{"the run works in the config", "works in", extension.ErrSandboxDenied, func(t *testing.T, f *heldFolder) []string {
			return []string{f.config}
		}},
		{"the run works in the playbooks", "in the policy's write", extension.ErrSandboxDenied, func(t *testing.T, f *heldFolder) []string {
			return []string{filepath.Join(f.playbooks, "skills")}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newHeldFolder(t)
			writes := c.setup(t, &f)
			_, err := extension.HoldPaths(f.held(), []string{f.bots}, writes)
			if !errors.Is(err, c.kind) || !strings.Contains(err.Error(), c.says) || !strings.Contains(err.Error(), f.folder) {
				t.Errorf("%v, want %v that says %q and names the folder", err, c.kind, c.says)
			}
			if _, err := extension.HoldPaths(f.held(), []string{filepath.Join(f.root, "unrelated")}, nil); err != nil {
				t.Errorf("a grant that reaches none of it: %v", err)
			}
		})
	}
}

// A folder whose configuration can't be read is refused to a launch that may
// write anywhere in it, since any of it could be the playbooks, and to no
// other.
func TestHoldPathsRefusesAnUnreadFolder(t *testing.T) {
	f := newHeldFolder(t)
	held := append(f.held(), extension.HeldPath{Path: f.folder, Folder: f.folder, Unread: "unexpected end of JSON input"})
	for name, grant := range map[string]string{"above it": f.bots, "the folder": f.folder, "in it": filepath.Join(f.folder, "out")} {
		_, err := extension.HoldPaths(held, []string{grant}, nil)
		if !errors.Is(err, extension.ErrSandboxUnavailable) || !strings.Contains(err.Error(), f.folder) || !strings.Contains(err.Error(), "unexpected end of JSON input") {
			t.Errorf("a grant %s: %v, want sandbox_unavailable that names the folder and says why", name, err)
		}
	}
	if got, err := extension.HoldPaths(held, []string{f.elsewhere}, nil); err != nil || len(got) != 0 {
		t.Errorf("a grant elsewhere: held %q, %v", got, err)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// The sandbox broker gives the provider the held paths as such, since only
// it can read its policy, and as read-only needs, which a provider that
// doesn't know the field holds.
func TestBindSandboxPassesHeldPaths(t *testing.T) {
	h, f := newSandboxHost(t), newHeldFolder(t)
	p := &fakeSandbox{}
	b := extension.BindSandbox(extension.SandboxBinding{Provider: p, Protected: []string{h.state}, RunRoot: h.runRoot, Records: h.records, Held: func() ([]extension.HeldPath, error) { return f.held(), nil },
		Pin: func(extension.SandboxPlan) error { return nil }})
	l := h.launch()
	l.Dir = f.folder
	if _, err := b.Plan(context.Background(), extension.SandboxNeeds{Write: []string{f.folder}}, l); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(p.policy.Held, f.held()) {
		t.Errorf("held %+v, want %+v", p.policy.Held, f.held())
	}
	if !slices.Contains(p.needs.ReadOnly, f.config) || !slices.Contains(p.needs.ReadOnly, f.playbooks) {
		t.Errorf("read-only needs %q lack the held paths", p.needs.ReadOnly)
	}
}

// Where the host can't tell what to hold, a launch is refused before the
// provider is asked for anything. Adopting what already runs doesn't ask, so a
// config file that can't be read never costs a run a daemon restart finds alive.
func TestHeldUnknownRefusesOnlyALaunch(t *testing.T) {
	asked := 0
	unknown := func() ([]extension.HeldPath, error) { asked++; return nil, errors.New("the config file can't be read") }
	refused := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, extension.ErrSandboxUnavailable) || !strings.Contains(err.Error(), "the config file can't be read") {
			t.Errorf("%v, want sandbox_unavailable that says why", err)
		}
		if asked != 1 {
			t.Errorf("asked what to hold %d times, want once, for the launch", asked)
		}
	}
	t.Run("sandbox", func(t *testing.T) {
		asked = 0
		h, p := newSandboxHost(t), &fakeSandbox{}
		b := extension.BindSandbox(extension.SandboxBinding{Provider: p, Protected: []string{h.state}, RunRoot: h.runRoot, Records: h.records, Held: unknown,
			Pin: func(extension.SandboxPlan) error { return nil }})
		_, err := b.Plan(context.Background(), extension.SandboxNeeds{Write: []string{h.ws}}, h.launch())
		if p.policy.Paths.Run != "" {
			t.Error("the provider was asked for a plan")
		}
		_ = b.Adopt(context.Background(), os.Getpid())
		refused(t, err)
	})
	t.Run("container", func(t *testing.T) {
		asked = 0
		h, p := newSandboxHost(t), newFakeContainers()
		b := extension.BindContainer(extension.ContainerBinding{Provider: p, Host: "h", Segment: 1, Protected: []string{h.state}, RunRoot: h.runRoot, Records: h.records, Held: unknown,
			Owner:  extension.ResourceOwner{ScopeID: "s", WorkID: "w", ExecutionID: "x"},
			Config: domain.Payload{Schema: extension.ContainerConfigSchema, Data: json.RawMessage(`{"image":"` + testImage + `","write":["{workspace}"]}`)}, Pin: func(extension.ContainerPin) error { return nil }})
		_, err := b.Launch(context.Background(), extension.SandboxNeeds{Write: []string{h.ws}}, h.launch())
		if len(p.created) != 0 {
			t.Errorf("%d containers created", len(p.created))
		}
		_, _ = b.Adopt(context.Background(), true)
		refused(t, err)
	})
}

// The container broker reads the grant itself: the provider is given what
// the grant reaches and doesn't lift as read-only needs, and a launch it
// can't hold one for creates nothing.
func TestBindContainerHoldsPaths(t *testing.T) {
	for _, c := range []struct {
		name, write   string
		lifted, fails bool
	}{
		{"the workspace", `"{workspace}"`, false, false},
		{"the playbooks named", `"{workspace}","{workspace}/plugin"`, true, false},
		{"the config named", `"{workspace}","{workspace}/.open-conduit"`, false, false},
		{"the config gone", `"{workspace}"`, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, f, p := newSandboxHost(t), newHeldFolder(t), newFakeContainers()
			if c.fails {
				must(t, os.RemoveAll(f.config))
			}
			b := extension.BindContainer(extension.ContainerBinding{Provider: p, Host: "h", Segment: 1, Protected: []string{h.state}, RunRoot: h.runRoot, Records: h.records, Held: func() ([]extension.HeldPath, error) { return f.held(), nil },
				Owner:  extension.ResourceOwner{ScopeID: "s", WorkID: "w", ExecutionID: "x"},
				Config: domain.Payload{Schema: extension.ContainerConfigSchema, Data: json.RawMessage(`{"image":"` + testImage + `","write":[` + c.write + `]}`)}, Pin: func(extension.ContainerPin) error { return nil }})
			l := h.launch()
			l.Dir = f.folder
			_, err := b.Launch(context.Background(), extension.SandboxNeeds{Write: []string{f.folder}}, l)
			if c.fails {
				if !errors.Is(err, extension.ErrSandboxUnavailable) || len(p.created) != 0 {
					t.Fatalf("%v with %d containers created, want sandbox_unavailable and none", err, len(p.created))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			ro := p.planned.needs.ReadOnly
			if !slices.Contains(ro, f.config) || slices.Contains(ro, f.playbooks) == c.lifted {
				t.Errorf("read-only needs %q, want the config, and the playbooks unless lifted (%v)", ro, c.lifted)
			}
		})
	}
}
