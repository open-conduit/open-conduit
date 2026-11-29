package codex

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/extension"
)

// A sandboxed binding (ExecutionContext.Sandbox, B09) runs the segment's
// driver, the same /bin/sh loop a container runs (shellDriver), inside the
// host's process sandbox: the executor's own binary may sit where the
// sandbox can't read it (an installed package's directory is protected),
// and in /bin/sh the sandbox holds only the driver and codex. Codex keeps
// its sessions, config and any login in a CODEX_HOME of the binding's own:
// one the operator's codex reads would carry an MCP server or a notify
// hook the agent planted out of the sandbox, and its auth.json is the
// operator's login. The operator's ~/.codex, and any CODEX_HOME the daemon
// runs with, are denied whatever the policy grants.

// The reasons a sandboxed binding's codex home is refused. They name no
// configured value.
const (
	errOwnHome    = "a sandboxed codex binding needs a CODEX_HOME of its own: set env CODEX_HOME to an absolute path no host-side codex uses, and grant it in the sandbox's write list"
	errSharedHome = "a sandboxed codex binding's CODEX_HOME must not be, hold or sit inside the operator's own ~/.codex or the daemon's CODEX_HOME"
	// errNestedSandbox refuses Codex's own sandbox inside a process
	// sandbox on macOS, where Seatbelt can't apply a second profile.
	errNestedSandbox = "codex's own sandbox can't start inside a process sandbox on macOS (Seatbelt refuses a nested profile, so every command the agent ran would fail): set the binding's sandbox to danger-full-access, and let the process sandbox be the boundary"
)

// nestedSandbox reports whether Codex's own sandbox works inside a process
// sandbox on goos. On macOS sandbox_apply refuses a profile inside another
// (srt's), for codex's Seatbelt as for any sandbox-exec; on Linux it is
// assumed to run inside srt's, not yet verified: TestSandboxCodexOwnSandbox
// tries it wherever codex is installed.
func nestedSandbox(goos string) bool { return goos != "darwin" }

// sandboxedCodex checks a sandboxed launch before anything runs and
// returns its codex home and the operator's codex homes to deny: env's
// CODEX_HOME must be the binding's own (its env sets it, absolute) and
// apart from the operator's, and Codex's own sandbox must work nested.
func (e *Executor) sandboxedCodex(cfg Config, r extension.RunRequest, env []string) (string, []string, string, error) {
	if cfg.Sandbox != "danger-full-access" && !nestedSandbox(runtime.GOOS) {
		return "", nil, "invalid_config", errors.New(errNestedSandbox)
	}
	operator := e.operatorCodex(r, env)
	home := cfg.Env["CODEX_HOME"]
	if home == "" || !filepath.IsAbs(home) || codexHome(env) != home {
		return "", nil, "sandbox_denied", errors.New(errOwnHome)
	}
	h := extension.CanonicalPath(home)
	for _, p := range operator {
		p = extension.CanonicalPath(p)
		if extension.Within(h, []string{p}) || extension.Within(p, []string{h}) {
			return "", nil, "sandbox_denied", errors.New(errSharedHome)
		}
	}
	return home, operator, "", nil
}

// operatorCodex are the codex homes the operator's own codex uses: ~/.codex
// under the daemon's home and any HOME the binding's env sets in its place,
// and the CODEX_HOME the daemon runs with (its own environment's, or the
// one the binding's pass_env names).
func (e *Executor) operatorCodex(r extension.RunRequest, env []string) []string {
	var out []string
	add := func(p string) {
		if p != "" && filepath.IsAbs(p) && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	home, _ := os.UserHomeDir()
	for _, env := range [][]string{e.o.Environ(), env} {
		for _, kv := range env {
			if v, ok := strings.CutPrefix(kv, "HOME="); ok && v != "" {
				home = v
			}
		}
		add(filepath.Join(home, ".codex"))
	}
	for _, kv := range e.o.Environ() {
		if v, ok := strings.CutPrefix(kv, "CODEX_HOME="); ok {
			add(v)
		}
	}
	add(r.Context.HostEnv["CODEX_HOME"])
	return out
}
