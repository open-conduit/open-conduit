package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extensiontest/devscope"
	"github.com/open-conduit/open-conduit/internal/cli"
	"github.com/open-conduit/open-conduit/internal/web"
	"github.com/open-conduit/open-conduit/protocol"
)

// devSession is one `open-conduit dev`: a throwaway daemon and the package it
// runs, which are built again as the package's files change.
type devSession struct {
	*throwaway
	r     cli.DevRequest
	agent string
	m     protocol.Manifest
}

// devRun is `open-conduit dev` (cli.ExtensionOps.Dev).
func devRun(ctx context.Context, version string, r cli.DevRequest) (err error) {
	if r.Watch <= 0 {
		r.Watch = 500 * time.Millisecond
	}
	if r.Out == nil {
		r.Out = io.Discard
	}
	if fi, err := os.Stat(r.Dir); err != nil || !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", r.Dir)
	}
	s := &devSession{r: r}
	if s.agent = r.Agent; s.agent == "" {
		if s.agent, err = exec.LookPath("claude"); err != nil {
			return errors.New("no claude on PATH: install Claude Code, or give the agent's binary with --agent PATH")
		}
	}
	root, err := cli.ShortTempDir("oc-dev-")
	if err != nil {
		return err
	}
	// The view's address is taken before the package is built.
	if s.throwaway, err = newThrowaway(root, r.WebAddr); err != nil {
		os.RemoveAll(root)
		return err
	}
	defer func() {
		s.close()
		os.RemoveAll(root)
		if s.cmd != nil {
			fmt.Fprintln(r.Out, "Stopped the daemon and removed", root)
		}
	}()
	if err := s.openLog(); err != nil {
		return err
	}
	snap := devSnapshot(r.Dir)
	if err := s.build(); err != nil {
		return err
	}
	if err := UsageNotice(r.Out, Options{Version: version, StateDir: s.state, NoTelemetry: r.NoTelemetry}); err != nil {
		return err
	}
	if err := s.start(ctx); err != nil {
		return err
	}
	if err := s.serveView(); err != nil {
		return err
	}
	s.announce()
	//duty:dev_watch
	tick := time.NewTicker(r.Watch)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-s.viewEnded:
			s.viewEnded = nil
			return fmt.Errorf("the web view on %s stopped: %v", s.webAddr, err)
		case <-tick.C:
		}
		next := devSnapshot(r.Dir)
		if next.equal(snap) {
			continue
		}
		snap = next
		fmt.Fprintf(r.Out, "%s changed: rebuilding %s\n", r.Dir, s.m.Name)
		if err := s.rebuild(ctx); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			fmt.Fprintf(r.Out, "The rebuild failed; fix it and save again:\n%s\n", indent(err.Error()))
			continue
		}
		fmt.Fprintf(r.Out, "Restarted the daemon with %s %s\n", s.m.Name, s.m.Version)
	}
}

// build builds the package, installs it under extensions/ and writes the
// scope generated from its manifest, refusing a config that does not
// validate.
func (s *devSession) build() error {
	dir, m, err := devscope.Build(s.r.Dir)
	if err != nil {
		return err
	}
	if dir != s.r.Dir {
		defer os.RemoveAll(filepath.Dir(dir))
	}
	extensions := filepath.Join(s.root, "extensions")
	if err := os.MkdirAll(extensions, 0o755); err != nil {
		return err
	}
	if s.m.Name != "" && s.m.Name != m.Name {
		os.RemoveAll(filepath.Join(extensions, s.m.Name))
	}
	if err := devscope.Install(dir, extensions); err != nil {
		return err
	}
	o := devscope.Options{Agent: s.agent, Entries: s.r.Entries}
	// The author's own Claude Code sign-in, wherever they keep it.
	if v := os.Getenv("CLAUDE_CONFIG_DIR"); v != "" {
		o.AgentEnv = map[string]string{"CLAUDE_CONFIG_DIR": v}
	}
	for _, sec := range s.r.Secrets {
		o.Secrets = append(o.Secrets, devscope.Secret{Name: sec.Name, Value: sec.Value, Ref: sec.Ref})
	}
	cfg, env, err := devscope.Generate([]protocol.Manifest{m}, o)
	if err != nil {
		return err
	}
	if err := os.WriteFile(s.config, cfg, 0o600); err != nil {
		return err
	}
	diags, err := ValidateConfigAt(s.config, cfg)
	if err != nil {
		return err
	}
	if len(diags) > 0 {
		var b strings.Builder
		fmt.Fprintf(&b, "the config generated from %s's manifest is refused:\n", m.Name)
		for _, d := range diags {
			fmt.Fprintf(&b, "  %s: %s (%s)\n", d.Path, d.Message, d.Code)
		}
		fmt.Fprintf(&b, "Give the entry the config its package needs with --entry TYPE=JSON, or its secrets with --secret; %s\nThe generated config:\n%s", devscope.Docs, cfg)
		return errors.New(b.String())
	}
	s.m, s.env = m, env
	return nil
}

// rebuild builds the package again and, when that works, restarts the
// daemon on it. A failed build leaves the running daemon as it was.
func (s *devSession) rebuild(ctx context.Context) error {
	prev := s.m
	prevConfig, _ := os.ReadFile(s.config)
	if err := s.build(); err != nil {
		if prevConfig != nil {
			_ = os.WriteFile(s.config, prevConfig, 0o600)
		}
		s.m = prev
		return err
	}
	s.stop()
	return s.start(ctx)
}

// announce prints where the web view is and how to start a Work.
func (s *devSession) announce() {
	out := s.r.Out
	fmt.Fprintf(out, "Running %s %s from %s against a throwaway daemon\n", s.m.Name, s.m.Version, s.r.Dir)
	if urls := s.signInURLs(); len(urls) > 1 {
		fmt.Fprintf(out, "  Web view:   %s\n          or: %s\n              (%s)\n", urls[0], urls[1], web.AddressWarning)
	}
	for _, p := range s.m.Provides.Pages {
		fmt.Fprintf(out, "  Page:       http://%s/pages/%s (%s)\n", s.webAddr, p.ID, p.Title)
	}
	kind := "dev.try"
	if len(s.m.Provides.WorkKinds) > 0 {
		kind = s.m.Provides.WorkKinds[0].Kind
	}
	fmt.Fprintf(out, "  Start Work: open-conduit --data-dir %s work create --scope-id %s --kind %s --binding %s\n", s.state, devscope.ScopeID, kind, devscope.AgentBinding)
	fmt.Fprintf(out, "  State:      %s\n  Config:     %s\n  Daemon log: %s\n", s.state, s.config, s.log.Name())
	fmt.Fprintf(out, "Watching %s for changes; Ctrl-C stops everything.\n", s.r.Dir)
}

// devFiles is each watched file's size and modification time.
type devFiles map[string][2]int64

func (a devFiles) equal(b devFiles) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// devSnapshot lists the package's files, leaving out hidden directories
// (.git), dependencies and build output.
func devSnapshot(dir string) devFiles {
	files := devFiles{}
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if path != dir && (strings.HasPrefix(d.Name(), ".") || d.Name() == "node_modules" || d.Name() == "dist" || d.Name() == "bin") {
				return filepath.SkipDir
			}
			return nil
		}
		if fi, err := d.Info(); err == nil {
			files[path] = [2]int64{fi.Size(), fi.ModTime().UnixNano()}
		}
		return nil
	})
	return files
}

func tail(path string, n int) string {
	b, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func indent(s string) string {
	return "  " + strings.ReplaceAll(strings.TrimRight(s, "\n"), "\n", "\n  ")
}
