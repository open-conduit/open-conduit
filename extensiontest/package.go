package extensiontest

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"

	"github.com/open-conduit/open-conduit/extensiontest/devscope"
	"github.com/open-conduit/open-conduit/protocol"
)

// ScopeID is the scope Daemon generates for the packages it is given, and
// AgentBinding the binding in it that runs the scripted agent.
const (
	ScopeID      = devscope.ScopeID
	AgentBinding = devscope.AgentBinding
)

// docs is where the generated config is described, named in each failure
// so the test's author knows what to change.
const docs = devscope.Docs

// Option configures Daemon: Options, Package, Secret, Entry, EntrySandbox,
// Grant, Webhooks or UseFakeClaude.
type Option interface{ apply(*settings) }

type settings struct {
	opts     Options
	packages []string
	secrets  []secret
	entries  map[string]any
	sandbox  map[string]any
	grants   []string
	claude   bool
	webhooks map[string]any
}

type secret struct{ name, value string }

func (o Options) apply(s *settings) {
	pkgs := append(s.opts.Packages, o.Packages...)
	s.opts = o
	s.opts.Packages = pkgs
}

type optionFunc func(*settings)

func (f optionFunc) apply(s *settings) { f(s) }

// Package is a package to install and test. src is either a built package
// directory (one holding an open-conduit-extension.json) or a Go main
// package, as a directory: Daemon builds it, as `make packages` would,
// asking the binary for its manifest and certification with
// package-manifest and package-certification, and copies the manifest's
// playbooks directory from src or its module's root. A directory that is
// not a main package but has exactly one under cmd/ builds that one, so
// Package(".") works from a package repository's root.
//
// Without Options.Config, Daemon generates one scope, ScopeID, for the
// packages: an entry for each extension type a manifest declares (named
// after its type, with config {} unless Entry gives one, and every Secret
// selected), a binding AgentBinding running the scripted agent (Agent: a
// ScriptedShell on the shell executor, or a FakeClaude with UseFakeClaude)
// granted every operation the manifests declare plus read_context, wait and
// declare_outcome, a route for each route handler they declare, and a
// manual route last. Options.Config is the escape hatch when a test needs
// more.
func Package(src string) Option {
	return optionFunc(func(s *settings) { s.packages = append(s.packages, src) })
}

// Secret adds a secret to the generated scope: its secret_refs name it,
// every generated entry selects it, and it resolves to value, so the
// package's secret.resolve returns it as it would an operator's. Use it to
// point a package at an httptest fake of its service.
func Secret(name, value string) Option {
	return optionFunc(func(s *settings) { s.secrets = append(s.secrets, secret{name, value}) })
}

// Entry sets the config of the generated entry for an extension type the
// package declares (a JSON-marshalable value; {} when not given).
func Entry(typ string, config any) Option {
	return optionFunc(func(s *settings) {
		if s.entries == nil {
			s.entries = map[string]any{}
		}
		s.entries[typ] = config
	})
}

// EntrySandbox gives the generated entry for an extension type the
// package declares a sandbox: the provider (a sandbox type an installed
// package declares) and its config, for an entry type that declares one
// (provides.extensions[].sandbox).
func EntrySandbox(typ, provider string, config any) Option {
	return optionFunc(func(s *settings) {
		if s.sandbox == nil {
			s.sandbox = map[string]any{}
		}
		s.sandbox[typ] = map[string]any{"provider": provider, "config": config}
	})
}

// Grant grants the generated binding, and the scope, operations beyond
// those the manifests declare: the operations a generated entry's config
// declares (<package>.<entry>.<name>, the entry named after its type), or
// a toolset of them as @<name>.
func Grant(operations ...string) Option {
	return optionFunc(func(s *settings) { s.grants = append(s.grants, operations...) })
}

// Webhooks starts the daemon's webhook listener with the generated config's
// settings.webhooks: the given fields (public_url, probe, forwarder, as in
// the configuration reference) and, unless they name one, an addr on a local
// port the daemon picks each time it starts. Instance.WebhookURL is where it
// listens now, so a test can post a package's webhook requests to it as its
// service, or a forwarder, would.
func Webhooks(fields map[string]any) Option {
	return optionFunc(func(s *settings) {
		if s.webhooks == nil {
			s.webhooks = map[string]any{}
		}
		for k, v := range fields {
			s.webhooks[k] = v
		}
	})
}

// UseFakeClaude runs the generated scope's agent as a FakeClaude on a
// claude-code binding (the MCP toolbelt, inject and resume) instead of the
// default ScriptedShell on a shell binding. Use it to test a package
// against an LLM executor's turns: Ends then takes the structured status
// each turn ends with.
func UseFakeClaude() Option {
	return optionFunc(func(s *settings) { s.claude = true })
}

var (
	packagesMu sync.Mutex
	packages   = map[string]builtPackage{}
)

type builtPackage struct {
	dir string
	m   protocol.Manifest
	err error
}

// buildPackage is src's package directory and manifest, built once per
// test binary.
func buildPackage(src string) (string, protocol.Manifest, error) {
	abs, err := filepath.Abs(src)
	if err != nil {
		return "", protocol.Manifest{}, err
	}
	packagesMu.Lock()
	defer packagesMu.Unlock()
	if p, ok := packages[abs]; ok {
		return p.dir, p.m, p.err
	}
	var p builtPackage
	p.dir, p.m, p.err = build(abs)
	packages[abs] = p
	return p.dir, p.m, p.err
}

// build is devscope.Build, its errors named as extensiontest's. A package
// it compiles is kept in the cache, keyed by its content, rather than in a
// new temporary directory nothing would remove.
func build(src string) (string, protocol.Manifest, error) {
	root, err := openCache()
	if err != nil {
		return "", protocol.Manifest{}, err
	}
	dir, m, err := devscope.BuildIn(src, root)
	if err != nil {
		return "", m, fmt.Errorf("extensiontest: %w", err)
	}
	built := filepath.Dir(dir)
	if filepath.Dir(built) != root {
		// src was a built package directory, used where it is.
		return dir, m, nil
	}
	key, err := treeKey(built)
	if err != nil {
		_ = os.RemoveAll(built)
		return "", m, fmt.Errorf("extensiontest: %w", err)
	}
	entry, err := settleEntry(built, filepath.Join(root, "pkg-"+key))
	if err != nil {
		return "", m, err
	}
	return filepath.Join(entry, filepath.Base(dir)), m, nil
}

// scope is what Daemon generated: the scope's agent.
type scope struct{ agent *Agent }

// generate writes the config of one scope for the manifests into d.opts
// (devscope.Generate), its agent the scripted one.
func (d *Instance) generate(set *settings, manifests []protocol.Manifest) {
	d.t.Helper()
	var o devscope.Options
	dir := filepath.Join(d.root, "agent")
	if set.claude {
		claude, err := FakeClaude(dir)
		if err != nil {
			d.t.Fatal(err)
		}
		o.Agent, o.AgentEnv = claude.Path, map[string]string{"CLAUDE_CONFIG_DIR": filepath.Join(d.root, "claude-config")}
	} else {
		shell, err := ScriptedShell(dir)
		if err != nil {
			d.t.Fatal(err)
		}
		o.Shell = []string{shell.Path}
	}
	for _, s := range set.secrets {
		o.Secrets = append(o.Secrets, devscope.Secret{Name: s.name, Value: s.value})
	}
	for typ, config := range set.entries {
		b, err := json.Marshal(config)
		if err != nil {
			d.t.Fatalf("extensiontest: Entry(%q): %v", typ, err)
		}
		if o.Entries == nil {
			o.Entries = map[string]json.RawMessage{}
		}
		o.Entries[typ] = b
	}
	for typ, sb := range set.sandbox {
		b, err := json.Marshal(sb)
		if err != nil {
			d.t.Fatalf("extensiontest: EntrySandbox(%q): %v", typ, err)
		}
		if o.Sandboxes == nil {
			o.Sandboxes = map[string]json.RawMessage{}
		}
		o.Sandboxes[typ] = b
	}
	o.Operations = set.grants
	if set.webhooks != nil {
		hooks := map[string]any{}
		for k, v := range set.webhooks {
			hooks[k] = v
		}
		// The daemon binds the port and says which (start): one found free
		// here and released can be another process's before the daemon,
		// which is built and has its config checked first, binds it.
		if _, ok := hooks["addr"]; !ok {
			hooks["addr"] = "127.0.0.1:0"
			d.webhookAsk = true
		}
		d.webhookAddr, _ = hooks["addr"].(string)
		b, err := json.Marshal(hooks)
		if err != nil {
			d.t.Fatalf("extensiontest: Webhooks: %v", err)
		}
		o.Webhooks = b
	}
	cfg, env, err := devscope.Generate(manifests, o)
	if err != nil {
		d.t.Fatalf("extensiontest: %v", err)
	}
	d.opts.Config, d.opts.Env = cfg, append(append([]string{}, d.opts.Env...), env...)
	d.scope = &scope{agent: &Agent{d: d, dir: dir}}
}

// check runs `config check` on the generated config, so a refusal names
// its reason before the daemon starts.
func (d *Instance) check() {
	d.t.Helper()
	dir, err := binaries()
	if err != nil {
		d.t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(dir, "open-conduit"), "--data-dir", filepath.Join(d.root, "check-state"), "config", "check", "--file", d.config)
	cmd.Env = append(os.Environ(), d.opts.Env...)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		d.t.Fatalf("extensiontest: the config generated from the package's manifest is refused:\n%s\nGive the entry the config its package needs with extensiontest.Entry, or pass the whole config as Options.Config; %s\nThe generated config:\n%s", out, docs, d.opts.Config)
	} else if err != nil {
		d.t.Fatal(err)
	}
}
