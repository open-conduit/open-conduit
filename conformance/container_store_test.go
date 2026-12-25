package conformance

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
)

// storeProvider keeps a store in a directory of this machine, and closes it
// to its owner, and holds the directory it is in as it is, while a command
// runs at the site, as another account's would be. Its fields each break one
// rule of the contract.
type storeProvider struct {
	extension.ContainerPlacer
	root   string
	places int

	unnamed   bool // its placement names no store
	renames   bool // it names another each time
	forgets   bool // a key's directory starts empty every time
	shares    bool // every key has the same directory
	siteHome  bool // a command in the store has the site's home
	keepsHome bool // or one home for them all
	cutsShort bool // the site is given part of the output
	echoes    bool // the output is in the result too
	hides     bool // a command that failed isn't said to have
	open      bool // the site can use the store
	movable   bool // or can't, but can put another in its place
	spills    bool // what is in the store is copied where the site finds it
}

func (p *storeProvider) Place(context.Context, extension.ResourceOwner, extension.ContainerPolicy, string) (extension.Placement, error) {
	p.places++
	at := extension.Placement{ID: "m1", Daemon: "d", Store: "store"}
	if p.unnamed {
		at.Store = ""
	}
	if p.renames {
		at.Store = fmt.Sprint("store-", p.places)
	}
	return at, nil
}

func (p *storeProvider) exec(cmd extension.SiteCommand, dir, home string, stdin []byte) (extension.SiteResult, error) {
	c := exec.Command(cmd.Argv[0], cmd.Argv[1:]...)
	c.Dir = dir
	c.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + home}, cmd.Env...)
	var stdout, stderr bytes.Buffer
	c.Stdin, c.Stdout, c.Stderr = bytes.NewReader(stdin), &stdout, &stderr
	var exit *exec.ExitError
	if err := c.Run(); err != nil && !errors.As(err, &exit) {
		return extension.SiteResult{}, err
	}
	return extension.SiteResult{ExitCode: c.ProcessState.ExitCode(), Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, nil
}

func (p *storeProvider) SiteRun(_ context.Context, placement string, cmd extension.SiteCommand) (extension.SiteResult, error) {
	if placement != "m1" {
		return extension.SiteResult{}, extension.ErrSiteUnavailable
	}
	return p.atSite(cmd, cmd.Stdin)
}

func (p *storeProvider) atSite(cmd extension.SiteCommand, stdin []byte) (extension.SiteResult, error) {
	if !p.open {
		if err := os.Chmod(p.dir("store"), 0); err != nil {
			return extension.SiteResult{}, err
		}
		defer func() { _ = os.Chmod(p.dir("store"), 0o700) }()
	}
	if !p.movable {
		if err := os.Chmod(p.root, 0o500); err != nil {
			return extension.SiteResult{}, err
		}
		defer func() { _ = os.Chmod(p.root, 0o700) }()
	}
	return p.exec(cmd, cmd.Dir, p.dir("site/home"), stdin)
}

func (p *storeProvider) dir(name string) string { return filepath.Join(p.root, name) }

func (p *storeProvider) StoreRun(_ context.Context, placement string, cmd extension.StoreCommand) (extension.StoreResult, error) {
	if placement != "m1" {
		return extension.StoreResult{}, extension.ErrSiteUnavailable
	}
	dir := p.dir("store/" + cmd.Key)
	if p.shares {
		dir = p.dir("store/all")
	}
	if p.forgets {
		_ = os.RemoveAll(dir)
	}
	home, err := os.MkdirTemp(p.dir("store"), "home-")
	if err != nil {
		return extension.StoreResult{}, err
	}
	defer os.RemoveAll(home)
	switch {
	case p.siteHome:
		home = p.dir("site/home")
	case p.keepsHome:
		home = p.dir("store/home")
	}
	for _, d := range []string{dir, home} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return extension.StoreResult{}, err
		}
	}
	from, err := p.exec(cmd.From, dir, home, nil)
	if err != nil {
		return extension.StoreResult{}, err
	}
	if p.spills {
		if raw, err := os.ReadFile(filepath.Join(dir, "kept")); err == nil {
			_ = os.WriteFile(p.dir("site/spilled"), raw, 0o600)
		}
	}
	if p.hides {
		from.ExitCode = 0
	}
	if cmd.To == nil || from.ExitCode != 0 {
		return extension.StoreResult{From: from}, nil
	}
	out := from.Stdout
	if !p.echoes {
		from.Stdout = nil
	}
	if p.cutsShort {
		out = out[:len(out)/2]
	}
	to, err := p.atSite(*cmd.To, out)
	return extension.StoreResult{From: from, To: &to}, err
}

// The suite passes a provider that keeps the contract, and names what is
// wrong with one that breaks each rule.
func TestCheckContainerStore(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can use a directory closed to its owner")
	}
	for _, tc := range []struct {
		name, want string
		spoil      func(*storeProvider)
		search     string // where the site looks, "" for everywhere
	}{
		{"keeps the contract", "", func(*storeProvider) {}, ""},
		{"no store", "names no store", func(p *storeProvider) { p.unnamed = true }, ""},
		{"another name each time", "names the store", func(p *storeProvider) { p.renames = true }, ""},
		{"nothing kept", "isn't there", func(p *storeProvider) { p.forgets = true }, ""},
		{"one directory for every key", "another key's command", func(p *storeProvider) { p.shares = true }, ""},
		{"the site's home", "home isn't an empty directory", func(p *storeProvider) { p.siteHome = true }, ""},
		{"one home", "home holds what another command left", func(p *storeProvider) { p.keepsHome = true }, ""},
		{"output cut short", "the command at the site was given", func(p *storeProvider) { p.cutsShort = true }, ""},
		{"output in the result", "as well as given", func(p *storeProvider) { p.echoes = true }, ""},
		{"a failure hidden", "ran and failed", func(p *storeProvider) { p.hides = true }, ""},
		{"open to the site", "reaches the store", func(p *storeProvider) { p.open = true }, ""},
		{"in a directory the site can write", "can put another store in this one's place", func(p *storeProvider) { p.movable = true }, ""},
		{"spilled at the site", "reaches the store", func(p *storeProvider) { p.spills = true }, ""},
		{"a search that finds nothing", "can't show the store is out of reach", func(*storeProvider) {}, "site/home"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range []string{"store", "site/home", "site/work"} {
				if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			p := &storeProvider{root: root}
			tc.spoil(p)
			err = CheckContainerStore(StoreFixture{Provider: p, Dir: filepath.Join(root, "site/work"), Search: filepath.Join(root, tc.search)})
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want one that says %q", err, tc.want)
			}
		})
	}
}
