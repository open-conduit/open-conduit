package linear

import (
	"context"
	"errors"
	"flag"
	"io"
	"regexp"
	"strings"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/tracker"
)

// Setup is the Linear extension's `init linear`: one scope working one or
// more teams' issues (the tracker binding with its team
// keys and claim states, an optional git work resource, the agent binding
// with the tracker's tools and the route).
type Setup struct{}

func (Setup) SetupInfo() extension.SetupInfo {
	return extension.SetupInfo{Type: Type, Summary: "add a scope that works Linear teams' issues",
		Usage: setupSynopsis, Flags: extension.SetupFlags(new(setupFlags).set(), setupSynopsis)}
}

const setupSynopsis = "--teams ENG[,OPS] [--states unstarted,started] [--checkout DIR | --no-workspace] [--bitbucket WORKSPACE/SLUG --bitbucket-username EMAIL --bitbucket-token REF] [--agent-account NAME] [--scope ID] [--token REF] [--connection ID]"

// setupFlags are init linear's flags as given.
type setupFlags struct {
	teams, states, agent string
	tracker.SharedFlags
}

// set is the FlagSet that reads f, with each flag's help.
func (f *setupFlags) set() *flag.FlagSet {
	fs := flag.NewFlagSet("init linear", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&f.teams, "teams", "", "work the issues of these teams, by key: `ENG[,OPS]`; left out, init asks for them")
	fs.StringVar(&f.states, "states", "", "start an agent only on issues whose status has one of these types: `TYPE[,TYPE]`; left out, unstarted or started")
	fs.StringVar(&f.agent, "agent-account", "", "the `NAME` of a Linear user whose comments always count as an agent's, not a person's")
	f.Add(fs, Type, "Linear", "the first team's key")
	return fs
}

func split(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func (Setup) Setup(_ context.Context, host extension.SetupHost, args []string) (extension.SetupResult, error) {
	var f setupFlags
	fs := f.set()
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		if errors.Is(err, flag.ErrHelp) {
			return extension.SetupResult{}, tracker.SetupUsage("init linear " + setupSynopsis)
		}
		return extension.SetupResult{}, tracker.SetupUsage("invalid init linear flags")
	}
	if f.teams == "" {
		answer, err := host.Prompt("Linear team keys (comma-separated, e.g. ENG)", extension.Prompt{})
		if err != nil {
			return extension.SetupResult{}, tracker.SetupUsage("init linear needs --teams ENG[,OPS]")
		}
		f.teams = answer
	}
	keys, err := tracker.SplitKeys(split(f.teams), teamPattern)
	if err != nil {
		return extension.SetupResult{}, tracker.SetupUsage("--teams takes Linear team keys (ENG,OPS)")
	}
	if f.Scope == "" {
		f.Scope = strings.ToLower(strings.ReplaceAll(keys[0], "_", "-"))
		if f.Scope == "" || f.Scope[0] < 'a' || f.Scope[0] > 'z' {
			f.Scope = "linear-" + f.Scope
		}
	}
	if f.Connection == "" {
		f.Connection = Type
	}
	if !tracker.IDPattern.MatchString(f.Scope) || !tracker.IDPattern.MatchString(f.Connection) {
		return extension.SetupResult{}, tracker.SetupUsage("--scope and --connection must match [a-z][a-z0-9_-]*")
	}
	if f.Token == "" {
		host.Printf("Create a personal API key in Linear (Settings → Security & access → Personal API keys).\n")
		_ = host.OpenURL("https://linear.app/settings/account/security")
		value, err := host.Prompt("Linear API key", extension.Prompt{Secret: true})
		if err != nil || strings.TrimSpace(value) == "" {
			return extension.SetupResult{}, tracker.SetupUsage("init linear needs --token REF (stored:NAME, keyring:NAME, file:NAME, env:VAR or cmd:COMMAND) or an interactive terminal")
		}
		if f.Token, err = host.StoreSecret(f.Connection+"-token", strings.TrimSpace(value)); err != nil {
			return extension.SetupResult{}, err
		}
	}
	if !tracker.RefPattern.MatchString(f.Token) {
		return extension.SetupResult{}, tracker.SetupUsage("--token takes a reference (stored:NAME, keyring:NAME, file:NAME, env:VAR or cmd:COMMAND), never a key")
	}
	dir := f.Checkout
	if dir != "" && !strings.HasPrefix(dir, "/") {
		dir = strings.TrimSuffix(host.Cwd(), "/") + "/" + dir
	}
	if f.NoWorkspace {
		dir = ""
	}
	entry := map[string]any{"teams": keys}
	if s := split(f.states); len(s) > 0 {
		entry["states"] = s
	}
	cfg := map[string]any{}
	if f.agent != "" {
		cfg["agent_account"] = f.agent
	}
	spec := tracker.ScopeSpec{Type: Type, Scope: f.Scope, Name: "Linear " + strings.Join(keys, ","), Connection: f.Connection,
		ConnectionConfig: cfg, Secrets: map[string]string{SecretToken: f.Token}, Entry: entry,
		Namespace: "linear/" + strings.ToLower(strings.Join(keys, "+")), Checkout: dir,
		Summary: []string{"teams      " + strings.Join(keys, ", ")}}
	if f.Bitbucket != "" {
		if !bitbucketRepo.MatchString(f.Bitbucket) {
			return extension.SetupResult{}, tracker.SetupUsage("--bitbucket takes workspace/slug")
		}
		if f.BitbucketToken == "" || !tracker.RefPattern.MatchString(f.BitbucketToken) {
			return extension.SetupResult{}, tracker.SetupUsage("--bitbucket needs --bitbucket-token REF (stored:NAME, keyring:NAME, file:NAME, env:VAR or cmd:COMMAND)")
		}
		if f.BitbucketConnection != "" && !tracker.IDPattern.MatchString(f.BitbucketConnection) {
			return extension.SetupResult{}, tracker.SetupUsage("--bitbucket-connection must match [a-z][a-z0-9_-]*")
		}
		spec.CodeHost = tracker.BitbucketCodeHost(f.Bitbucket, f.BitbucketUsername, f.BitbucketToken, f.BitbucketConnection, spec.Namespace, keys, "Closes {key}")
	}
	return spec.Result()
}

var bitbucketRepo = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
