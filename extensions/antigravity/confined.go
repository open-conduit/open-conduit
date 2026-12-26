package antigravity

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/open-conduit/open-conduit/extension"
)

// A container binding (ExecutionContext.Container) runs the segment in a
// container the host owns, with the Work's home as HOME, where the CLI keeps
// its conversations. A sandboxed one (ExecutionContext.Sandbox, B09) runs it
// in the host's process sandbox, with a HOME of the binding's own: the
// operator's holds their sign-in, and one that the operator's CLI also reads
// would carry an MCP server or a hook the agent planted out of the sandbox.
// Neither reaches the operator's sign-in, so both sign in with a selected
// secret.

// The variables the CLI signs in with, and the endpoint of the Gemini API it
// calls with a key.
const (
	apiKeyVar  = "GEMINI_API_KEY"
	baseURLVar = "GOOGLE_GEMINI_BASE_URL"
	// adcVar has the CLI use Google Cloud's application default credentials.
	adcVar     = "AGY_ADC_AUTH"
	geminiHost = "generativelanguage.googleapis.com"
	geminiAPI  = "https://" + geminiHost
)

// containerPath is a container's PATH unless the binding's env sets one:
// the daemon's own names host directories.
const containerPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// credentialSuffixes mark a variable as a credential by its name.
var credentialSuffixes = []string{"_TOKEN", "_API_KEY", "_SECRET", "_PASSWORD"}

func credentialVar(name string) bool {
	for _, s := range credentialSuffixes {
		if strings.HasSuffix(strings.ToUpper(name), s) {
			return true
		}
	}
	return false
}

// containerHome points a container launch's CLI at the Work's home and a
// Linux PATH, and moves every credential out of env into the secrets the
// provider keeps in a file: each selected secret and any variable named as a
// credential (credentialVar).
func containerHome(cfg Config, home string, env []string, selected map[string]string) ([]string, []string, error) {
	if home == "" || !filepath.IsAbs(home) {
		return nil, nil, fmt.Errorf("%w: the host gave the container no home for the Work", extension.ErrSandboxUnavailable)
	}
	if err := os.MkdirAll(filepath.Join(home, stateDir), 0o700); err != nil {
		return nil, nil, fmt.Errorf("%w: could not prepare the Work's home: %v", extension.ErrSandboxUnavailable, err)
	}
	secret := map[string]bool{}
	for name := range selected {
		secret[cfg.secretVariable(name)] = true
	}
	var out, secrets []string
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		switch {
		case k == "HOME" || k == "TMPDIR" || k == "PATH" && cfg.Env["PATH"] == "":
		case secret[k] || credentialVar(k):
			secrets = append(secrets, kv)
		default:
			out = append(out, kv)
		}
	}
	out = append(out, "HOME="+home)
	if cfg.Env["PATH"] == "" {
		out = append(out, "PATH="+containerPath)
	}
	sort.Strings(out)
	sort.Strings(secrets)
	return out, secrets, nil
}

// The reasons a sandboxed binding's home is refused. They name no configured
// value.
const (
	errOwnHome    = "a sandboxed antigravity binding needs a HOME of its own: set env HOME to an absolute path, and grant it in the sandbox's write list"
	errSharedHome = "a sandboxed antigravity binding's HOME must not be the operator's own, hold it, or sit inside its ~/.gemini"
)

// sandboxedHome checks a sandboxed launch before anything runs and returns
// its home and the operator's CLI state to deny: the binding's env must set a
// HOME, absolute and not the operator's.
func (e *Executor) sandboxedHome(cfg Config, r extension.RunRequest) (home string, deny []string, err error) {
	home = cfg.Env["HOME"]
	if home == "" || !filepath.IsAbs(home) {
		return "", nil, errors.New(errOwnHome)
	}
	own := extension.CanonicalPath(home)
	for _, h := range e.operatorHomes(r) {
		state := filepath.Join(h, stateDir)
		if p := extension.CanonicalPath(h); extension.Within(p, []string{own}) || extension.Within(own, []string{extension.CanonicalPath(state)}) {
			return "", nil, errors.New(errSharedHome)
		}
		deny = append(deny, state)
	}
	return home, deny, nil
}

// operatorHomes are the homes the operator's own CLI may use: the user's, and
// the HOME the daemon runs with (its own environment's, or the one the
// binding's pass_env names).
func (e *Executor) operatorHomes(r extension.RunRequest) []string {
	var out []string
	add := func(p string) {
		if p != "" && filepath.IsAbs(p) && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	home, _ := os.UserHomeDir()
	add(home)
	add(envValue(e.o.Environ(), "HOME"))
	add(r.Context.HostEnv["HOME"])
	return out
}

// envValue is the last value a KEY=VALUE list gives name.
func envValue(env []string, name string) string {
	value := ""
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, name+"="); ok {
			value = v
		}
	}
	return value
}

// apiHosts are the hosts a confined binding's turns reach with a Gemini API
// key: the endpoint its env names, else Google's. Google Cloud's depend on
// the project and location, so with those credentials the binding's own
// policy is all that says.
func (c Config) apiHosts() []string {
	if c.Env[adcVar] != "" {
		return nil
	}
	u, err := url.Parse(c.Env[baseURLVar])
	if err != nil || u.Hostname() == "" {
		return []string{geminiHost}
	}
	if port := u.Port(); port != "" {
		return []string{net.JoinHostPort(u.Hostname(), port)}
	}
	return []string{u.Hostname()}
}

// SessionPaths are what resuming a session reads from the Work's container
// home (extension.SessionKeeper): the CLI's conversations, and nothing else
// there, such as a sign-in.
func SessionPaths() []string { return []string{conversationsDir} }

// LaunchNeeds is what every confined launch of a binding config needs
// (extension.LaunchNeeder): to write its working directory, to reach its
// model's API, to open the terminals the CLI runs commands in and to listen on
// the loopback port it talks to itself over; none for a config the executor
// refuses.
func LaunchNeeds(raw json.RawMessage) extension.SandboxNeeds {
	c, err := ParseConfig(raw)
	if err != nil {
		return extension.SandboxNeeds{}
	}
	return extension.SandboxNeeds{Write: []string{"{workspace}"}, Hosts: c.apiHosts(), Terminal: true, Loopback: true}
}

// VersionProbe is `<binary> --version` with the PATH a container launch
// runs it with (extension.VersionProber), so a container binding's CLI is
// checked in its image; none for a config the executor refuses.
func VersionProbe(raw json.RawMessage) ([]string, []string) {
	c, err := ParseConfig(raw)
	if err != nil {
		return nil, nil
	}
	path := c.Env["PATH"]
	if path == "" {
		path = containerPath
	}
	return []string{c.Binary, "--version"}, []string{"PATH=" + path}
}
