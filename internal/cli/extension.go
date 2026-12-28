package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extension"
)

// Extension packages (07-03): install, update, rollback, removal, listing,
// inspection and the conformance runner. The work is the open-conduit
// entrypoint's (ExtensionOps); this package only parses and prints.

// ExtensionPackage describes one installed or inspected package.
type ExtensionPackage struct {
	Name     string   `json:"name"`
	Version  string   `json:"version"`
	Summary  string   `json:"summary,omitempty"`
	Protocol []int    `json:"protocol"`
	Dir      string   `json:"dir"`
	Digest   string   `json:"digest,omitempty"`
	Provides []string `json:"provides,omitempty"`
	// Permissions are the host services beyond its own surfaces the
	// package may use, each with what it allows.
	Permissions []ExtensionPermission `json:"permissions,omitempty"`
	// Previous is the release kept for rollback.
	Previous string `json:"previous,omitempty"`
	// Bundled marks a package that ships with the binary; one installed
	// under the same name replaces it.
	Bundled bool `json:"bundled,omitempty"`
	// Running is whether the daemon runs the package, when a daemon
	// answers (`extension list`): it runs the packages its configuration
	// uses. Absent when none does.
	Running *bool `json:"running,omitempty"`
	// Publisher is who the install record says published an installed
	// package: "signed by IDENTITY", "pinned digest", "unverified" or "no
	// install record". Refused is why settings.extension_trust refuses it,
	// and Warning a problem no policy refuses (it changed on disk).
	Publisher string `json:"publisher,omitempty"`
	Refused   string `json:"refused,omitempty"`
	Warning   string `json:"warning,omitempty"`
}

// ExtensionPermission is one permission a package declares.
type ExtensionPermission struct {
	Name    string `json:"name"`
	Summary string `json:"summary"`
}

// ExtensionList is `extension list`.
type ExtensionList struct {
	Root     string             `json:"root"`
	Packages []ExtensionPackage `json:"packages"`
	Problems []string           `json:"problems,omitempty"`
}

// ExtensionChange reports an install, update, rollback or removal.
type ExtensionChange struct {
	Action   string `json:"action"`
	Name     string `json:"name"`
	Version  string `json:"version,omitempty"`
	Previous string `json:"previous,omitempty"`
	Dir      string `json:"dir"`
	// Publisher is who install recorded as the release's publisher.
	Publisher string `json:"publisher,omitempty"`
	// Permissions are those the installed release declares.
	Permissions []ExtensionPermission `json:"permissions,omitempty"`
	Notes       []string              `json:"notes,omitempty"`
}

// InstallRequest installs or updates a package from Source: a package
// directory, or a release archive (.tar.gz) given as a path or an http(s)
// URL, checked against SHA256 when set. Signature is the archive's Sigstore
// bundle as a path or URL, when it isn't beside the archive.
type InstallRequest struct {
	Source    string
	SHA256    string
	Signature string
	Update    bool
}

// CertifyRequest runs the conformance runner on a package directory.
type CertifyRequest struct {
	Dir string
	// Progress receives a line per criterion (nil: quiet).
	Progress interface{ Write([]byte) (int, error) }
}

// CertifyResult is a certification report: Text for a terminal, Report for
// --json and --report files.
type CertifyResult struct {
	Certified bool
	Text      string
	Report    any
}

// ExtensionCheck is `extension check`: every problem found in a package
// directory, each with what to change.
type ExtensionCheck struct {
	Dir      string         `json:"dir"`
	Name     string         `json:"name,omitempty"`
	Version  string         `json:"version,omitempty"`
	Protocol []int          `json:"protocol,omitempty"`
	OK       bool           `json:"ok"`
	Findings []CheckFinding `json:"findings"`
	Notes    []string       `json:"notes,omitempty"`
}

// CheckFinding is one problem: the check it came from, a stable code, what
// is wrong, the change that fixes it and the docs section on it. A warning
// does not stop install or start.
type CheckFinding struct {
	Check   string `json:"check"`
	Code    string `json:"code"`
	Problem string `json:"problem"`
	Fix     string `json:"fix"`
	Docs    string `json:"docs"`
	Warning bool   `json:"warning,omitempty"`
}

// NewRequest is `extension new`: a package repository named Name in Dir,
// written in Lang ("go", the default, or "ts"), with Go module path Module
// (default example.com/<name>; Go only). Replace, when set, is an Open
// Conduit checkout the package builds against: go.mod's replace for Go,
// the checkout's sdk/typescript for TypeScript.
type NewRequest struct {
	Name    string
	Dir     string
	Lang    string
	Module  string
	Replace string
}

// NewResult is the repository `extension new` wrote.
type NewResult struct {
	Name   string `json:"name"`
	Dir    string `json:"dir"`
	Module string `json:"module"`
	// Lang is the language the package is written in ("go" or "ts").
	Lang string `json:"lang"`
	// Requires is the Open Conduit version go.mod requires, or the
	// @open-conduit/sdk a TypeScript package.json depends on.
	Requires string   `json:"requires"`
	Files    []string `json:"files"`
	Notes    []string `json:"notes,omitempty"`
}

// ExtensionOps are supplied by the open-conduit entrypoint.
type ExtensionOps struct {
	List    func(configPath string) (ExtensionList, error)
	Inspect func(dir string) (ExtensionPackage, error)
	// Check lints a package directory offline; allow are names its
	// playbooks may mention that are not visible offline.
	Check    func(dir string, allow []string) ExtensionCheck
	Install  func(configPath string, r InstallRequest) (ExtensionChange, error)
	Rollback func(configPath, name string) (ExtensionChange, error)
	Remove   func(configPath, stateDir, name string, force bool) (ExtensionChange, error)
	Certify  func(ctx context.Context, r CertifyRequest) (CertifyResult, error)
	// New writes a package repository (extension new).
	New func(r NewRequest) (NewResult, error)
	// Dev runs a package against a throwaway daemon until ctx ends (dev).
	Dev func(ctx context.Context, r DevRequest) error
	// Throwaway runs a daemon on a config and state of its own, calls use
	// with it and stops it, with everything it started, once use returns.
	Throwaway func(ctx context.Context, r ThrowawayRequest, use func(context.Context, ThrowawayDaemon) error) error
	// Trials returns the setups that need no service, the one to prefer first (try).
	Trials func(configPath, stateDir string) []Trial
	// Setups returns the installed packages' setup flows (init TYPE).
	Setups func(configPath, stateDir string) []extension.Setup
}

const extensionHelp = `Usage: open-conduit extension COMMAND [--config PATH]
  new NAME [--lang go|ts] [--dir DIR] [--module PATH] [--replace DIR] [--json]
                                start a package repository in DIR (default ./NAME) whose make check
                                passes first time: one operation, NAME.hello, its tests, a Makefile,
                                CI, a playbook and a README; it requires this release of
                                open-conduit (Go) or @open-conduit/sdk (--lang ts); --replace builds
                                against a checkout instead
  list [--json]                 installed packages (in <config dir>/extensions)
  inspect DIR [--json]          check a package directory offline
  check DIR [--json] [--allow NAME,…]
                                lint a package without starting it: manifest, compatibility with
                                this binary, the operations its playbooks name, certification.json;
                                says what to change for each problem
  install SOURCE | update SOURCE [--sha256 HEX] [--signature PATH|URL]
                                install a package, or replace an installed one (the old release is
                                kept for rollback); SOURCE is a package directory, or a release
                                .tar.gz as a path or URL (plain http needs --sha256); under
                                settings.extension_trust, a trusted publisher must have signed the
                                archive (its bundle is SOURCE.sigstore.json unless --signature names
                                it) or its digest be pinned
  rollback NAME                 swap back the release the last update replaced
  remove NAME [--force]         remove a package (refused while the config uses its types; its state
                                is kept)
  probe NAME [ARG=VALUE …] [--secret NAME=REFERENCE …] [--scope ID]
                                have the daemon run a read-only probe of one of its extensions, and
                                print what it found as JSON; --secret gives the probe a secret its
                                arguments name, as a reference, never a value; needs admin
                                  extension probe mcp.server url=https://mcp.example.com/mcp \
                                    bearer_secret=crm_token --secret crm_token=stored:crm_token
                                lists the tools an MCP server offers, as an entry takes them
  sign-in NAME [KIND] [ARG=VALUE …] [--secret NAME=REFERENCE …] [--port PORT]
                                sign in to an outside service in your browser, for an extension to
                                act with as you, and keep it as the stored secret NAME; needs admin
                                  extension sign-in linear mcp.server url=https://mcp.linear.app/mcp
                                signs in to an MCP server; extension sign-in linear does it again.
                                --port fixes the port of the address the browser comes back to,
                                http://127.0.0.1:PORT/callback, for a client registered with one
  sign-ins                      list the sign-ins, and which have to be made again
  sign-out NAME                 revoke a sign-in and forget it, unless the config uses it
  certify DIR [--json] [--report FILE]   run the conformance runner on a package
Changes take effect at the next open-conduit serve.
`

// boolFlags removes the named boolean flags from args.
func boolFlags(args []string, names ...string) ([]string, map[string]bool) {
	set := map[string]bool{}
	var rest []string
	for _, a := range args {
		matched := false
		for _, n := range names {
			if a == "--"+n || a == "-"+n {
				set[n], matched = true, true
			}
		}
		if !matched {
			rest = append(rest, a)
		}
	}
	return rest, set
}

func (o *operator) extension(args []string) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" {
		fmt.Fprint(o.out, extensionHelp)
		return 0
	}
	ops := o.env.Extensions
	if ops == nil {
		fmt.Fprintln(o.errOut, "open-conduit: extension packages are not available in this binary")
		return 1
	}
	sub := args[0]
	switch sub {
	case "probe":
		return o.probe(args[1:])
	case "sign-in":
		return o.signIn(args[1:])
	case "sign-ins":
		return o.signIns(args[1:])
	case "sign-out":
		return o.signOut(args[1:])
	}
	rest, bools := boolFlags(args[1:], "json", "force")
	f := newFlags(sub, "config", "report", "sha256", "signature", "allow", "dir", "module", "replace", "lang")
	pos, err := f.parse(rest)
	if err != nil {
		return usageError(o.errOut, "invalid extension flags")
	}
	path := o.configPath(f.get("config"))
	one := func(what string) (string, bool) {
		if len(pos) != 1 {
			return "", false
		}
		if what == "DIR" {
			return o.abs(pos[0]), true
		}
		return pos[0], true
	}
	switch sub {
	case "new":
		name, ok := one("NAME")
		if !ok {
			return usageError(o.errOut, "expected extension new NAME [--lang go|ts] [--dir DIR] [--module PATH] [--replace DIR]")
		}
		r := NewRequest{Name: name, Dir: o.abs(name), Lang: f.get("lang"), Module: f.get("module")}
		switch r.Lang {
		case "", "go", "ts":
		default:
			return usageError(o.errOut, "--lang is go or ts")
		}
		if d := f.get("dir"); d != "" {
			r.Dir = o.abs(d)
		}
		if d := f.get("replace"); d != "" {
			r.Replace = o.abs(d)
		}
		if ops.New == nil {
			fmt.Fprintln(o.errOut, "open-conduit: extension new is not available in this binary")
			return 1
		}
		res, err := ops.New(r)
		if err != nil || bools["json"] {
			return o.emit(res, err)
		}
		if res.Lang == "ts" {
			fmt.Fprintf(o.out, "Created the %s package in %s (TypeScript, @open-conduit/sdk %s)\n", res.Name, res.Dir, res.Requires)
		} else {
			fmt.Fprintf(o.out, "Created the %s package in %s (module %s, open-conduit %s)\n", res.Name, res.Dir, res.Module, res.Requires)
		}
		for _, n := range res.Notes {
			fmt.Fprintf(o.out, "  %s\n", n)
		}
		next := "make check"
		if res.Lang == "ts" {
			next = "npm install && make check"
		}
		fmt.Fprintf(o.out, "Next: cd %s && %s, then see its README for what to change first.\n", res.Dir, next)
		return 0
	case "list":
		l, err := ops.List(path)
		if err == nil {
			o.markRunning(l.Packages)
		}
		if err != nil || bools["json"] {
			return o.emit(l, err)
		}
		fmt.Fprintf(o.out, "Extension packages in %s\n", l.Root)
		if len(l.Packages) == 0 {
			fmt.Fprintln(o.out, "  none installed")
		}
		w := tabwriter.NewWriter(o.out, 2, 4, 2, ' ', 0)
		for _, p := range l.Packages {
			prev := ""
			if p.Previous != "" {
				prev = " (rollback to " + p.Previous + ")"
			}
			if p.Bundled {
				prev = " (bundled with open-conduit)"
			}
			state := ""
			if p.Running != nil {
				state = "\tnot running"
				if *p.Running {
					state = "\trunning"
				}
			}
			fmt.Fprintf(w, "  %s\t%s%s%s\tprotocol %v\t%s\n", p.Name, p.Version, prev, state, p.Protocol, strings.Join(p.Provides, ", "))
			if len(p.Permissions) > 0 {
				fmt.Fprintf(w, "  \t\t\tpermissions: %s\n", permissionNames(p.Permissions))
			}
			if p.Publisher != "" {
				fmt.Fprintf(w, "  \t\t\tpublisher: %s\n", p.Publisher)
			}
			if p.Refused != "" {
				fmt.Fprintf(w, "  \t\t\trefused: %s\n", p.Refused)
			}
			if p.Warning != "" {
				fmt.Fprintf(w, "  \t\t\twarning: %s\n", p.Warning)
			}
		}
		_ = w.Flush()
		for _, p := range l.Problems {
			fmt.Fprintf(o.out, "  problem: %s\n", p)
		}
		return 0
	case "inspect":
		dir, ok := one("DIR")
		if !ok {
			return usageError(o.errOut, "expected extension inspect DIR")
		}
		p, err := ops.Inspect(dir)
		if err != nil || bools["json"] {
			return o.emit(p, err)
		}
		fmt.Fprintf(o.out, "%s %s (protocol %v): valid package\n  %s\n  provides: %s\n  digest sha256:%s\n", p.Name, p.Version, p.Protocol, p.Summary, strings.Join(p.Provides, ", "), p.Digest)
		o.permissions(p.Permissions)
		return 0
	case "check":
		dir, ok := one("DIR")
		if !ok {
			return usageError(o.errOut, "expected extension check DIR [--json] [--allow NAME,…]")
		}
		var allow []string
		for _, a := range strings.Split(f.get("allow"), ",") {
			if a = strings.TrimSpace(a); a != "" {
				allow = append(allow, a)
			}
		}
		c := ops.Check(dir, allow)
		if bools["json"] {
			o.emit(c, nil)
		} else {
			o.printCheck(c)
		}
		if !c.OK {
			return 1
		}
		return 0
	case "install", "update":
		if len(pos) != 1 {
			return usageError(o.errOut, "expected extension "+sub+" DIR|ARCHIVE|URL [--sha256 HEX] [--signature PATH|URL]")
		}
		source := pos[0]
		if !strings.Contains(source, "://") {
			source = o.abs(source)
		}
		signature := f.get("signature")
		if signature != "" && !strings.Contains(signature, "://") {
			signature = o.abs(signature)
		}
		c, err := ops.Install(path, InstallRequest{Source: source, SHA256: f.get("sha256"), Signature: signature, Update: sub == "update"})
		return o.change(c, err, bools["json"])
	case "rollback":
		name, ok := one("NAME")
		if !ok {
			return usageError(o.errOut, "expected extension rollback NAME")
		}
		c, err := ops.Rollback(path, name)
		return o.change(c, err, bools["json"])
	case "remove":
		name, ok := one("NAME")
		if !ok {
			return usageError(o.errOut, "expected extension remove NAME [--force]")
		}
		c, err := ops.Remove(path, o.stateDir(), name, bools["force"])
		return o.change(c, err, bools["json"])
	case "certify":
		dir, ok := one("DIR")
		if !ok {
			return usageError(o.errOut, "expected extension certify DIR")
		}
		cx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()
		req := CertifyRequest{Dir: dir}
		if !bools["json"] {
			req.Progress = o.errOut
		}
		res, err := ops.Certify(cx, req)
		if err != nil {
			return o.emit(nil, err)
		}
		if file := f.get("report"); file != "" {
			if err := writeJSONFile(o.abs(file), res.Report); err != nil {
				return o.emit(nil, fmt.Errorf("cannot write the report: %w", err))
			}
		}
		if bools["json"] {
			o.emit(res.Report, nil)
		} else {
			fmt.Fprint(o.out, res.Text)
		}
		if !res.Certified {
			return 1
		}
		return 0
	}
	return usageError(o.errOut, "unknown extension subcommand")
}

// probe is `extension probe`: it has the daemon run a probe and prints what
// the probe found.
func (o *operator) probe(args []string) int {
	const usage = "expected extension probe NAME [ARG=VALUE …] [--secret NAME=REFERENCE …] [--scope ID]"
	f := newFlags("probe", "scope")
	given := f.repeated("secret")
	pos, err := f.parse(args)
	if err != nil || len(pos) == 0 || strings.Contains(pos[0], "=") {
		return usageError(o.errOut, usage)
	}
	r := client.ProbeRequest{Args: map[string]string{}, Secrets: map[string]string{}, ScopeID: f.get("scope")}
	if !pairs(pos[1:], r.Args) || !pairs(*given, r.Secrets) {
		return usageError(o.errOut, usage)
	}
	c, _, err := o.client()
	if err != nil {
		return o.emit(nil, err)
	}
	cx, cancel := ctx()
	defer cancel()
	res, err := c.RunProbe(cx, pos[0], r)
	if err != nil {
		return o.emit(nil, err)
	}
	// A description to compare by eye keeps its < and &, which the API's own
	// JSON escapes.
	var out any
	d := json.NewDecoder(bytes.NewReader(res.Output))
	d.UseNumber()
	if err := d.Decode(&out); err != nil {
		return o.emit(nil, err)
	}
	enc := json.NewEncoder(o.out)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	_ = enc.Encode(out)
	return 0
}

func (o *operator) printCheck(c ExtensionCheck) {
	what := c.Dir
	if c.Name != "" {
		what = c.Name + " " + c.Version + " (" + c.Dir + ")"
	}
	errs, warns := 0, 0
	for _, f := range c.Findings {
		level := "error"
		if f.Warning {
			level, warns = "warning", warns+1
		} else {
			errs++
		}
		fmt.Fprintf(o.out, "%s %s: %s (%s)\n  Fix: %s\n  Docs: %s\n", level, f.Check, f.Problem, f.Code, f.Fix, f.Docs)
	}
	for _, n := range c.Notes {
		fmt.Fprintf(o.out, "note: %s\n", n)
	}
	switch {
	case errs == 0 && warns == 0:
		fmt.Fprintf(o.out, "%s: no problems found\n", what)
	case errs == 0:
		fmt.Fprintf(o.out, "%s: %d warning(s), nothing that stops install\n", what, warns)
	default:
		fmt.Fprintf(o.out, "%s: %d error(s), %d warning(s)\n", what, errs, warns)
	}
}

func (o *operator) change(c ExtensionChange, err error, asJSON bool) int {
	if err != nil || asJSON {
		return o.emit(c, err)
	}
	switch c.Action {
	case "removed":
		fmt.Fprintf(o.out, "Removed %s %s from %s\n", c.Name, c.Version, c.Dir)
	case "rolled back":
		fmt.Fprintf(o.out, "Rolled %s back to %s (from %s)\n", c.Name, c.Version, c.Previous)
	default:
		if c.Previous != "" {
			fmt.Fprintf(o.out, "Updated %s %s → %s in %s (the previous release is kept for rollback)\n", c.Name, c.Previous, c.Version, c.Dir)
		} else {
			fmt.Fprintf(o.out, "Installed %s %s in %s\n", c.Name, c.Version, c.Dir)
		}
	}
	if c.Publisher != "" {
		fmt.Fprintf(o.out, "  publisher: %s\n", c.Publisher)
	}
	if c.Action != "removed" {
		o.permissions(c.Permissions)
	}
	for _, n := range c.Notes {
		fmt.Fprintf(o.out, "  %s\n", n)
	}
	return 0
}

// permissions lists what a package may use beyond its own surfaces.
func (o *operator) permissions(ps []ExtensionPermission) {
	if len(ps) == 0 {
		return
	}
	fmt.Fprintln(o.out, "  permissions:")
	for _, p := range ps {
		fmt.Fprintf(o.out, "    %s: %s\n", p.Name, p.Summary)
	}
}

func permissionNames(ps []ExtensionPermission) string {
	names := make([]string, len(ps))
	for i, p := range ps {
		names[i] = p.Name
	}
	return strings.Join(names, ", ")
}

func writeJSONFile(path string, v any) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	o := &operator{out: f}
	o.emit(v, nil)
	return f.Close()
}

// validateConfig validates a config document offline, knowing the
// packages installed beside path when the entrypoint supports it.
func (o *operator) validateConfig(path string, data []byte) ([]client.Detail, error) {
	if o.env.ValidateConfigAt != nil {
		return o.env.ValidateConfigAt(path, data)
	}
	if o.env.ValidateConfig != nil {
		return o.env.ValidateConfig(data)
	}
	return nil, nil
}

// markRunning sets which of the packages the daemon runs, when a daemon
// answers; with none, the list stays as the files on disk give it.
func (o *operator) markRunning(pkgs []ExtensionPackage) {
	c, _, err := o.client()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	listed, err := c.Extensions(ctx)
	if err != nil {
		return
	}
	running := map[string]bool{}
	for _, x := range listed {
		running[x.Name] = x.Running
	}
	for i := range pkgs {
		r := running[pkgs[i].Name]
		pkgs[i].Running = &r
	}
}
