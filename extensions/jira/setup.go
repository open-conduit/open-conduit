package jira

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

// Setup is the Jira extension's `init jira`: one scope working one or more
// projects' issues (the site and its authentication, the
// project keys, extra JQL and route fields, an optional git work resource,
// the agent binding with the tracker's tools and the route).
type Setup struct{}

func (Setup) SetupInfo() extension.SetupInfo {
	return extension.SetupInfo{Type: Type, Summary: "add a scope that works Jira projects' issues",
		Usage: setupSynopsis, Flags: extension.SetupFlags(new(setupFlags).set(), setupSynopsis)}
}

const setupSynopsis = "--site https://acme.atlassian.net --projects PROJ[,WEB] [--email E | --auth bearer] [--jql JQL] [--checkout DIR | --no-workspace] [--bitbucket WORKSPACE/SLUG --bitbucket-username EMAIL --bitbucket-token REF] [--fields customfield_1,…] [--scope ID] [--token REF] [--connection ID]"

// setupFlags are init jira's flags as given.
type setupFlags struct {
	site, projects, email, auth, jql, fields string
	tracker.SharedFlags
}

// set is the FlagSet that reads f, with each flag's help.
func (f *setupFlags) set() *flag.FlagSet {
	fs := flag.NewFlagSet("init jira", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&f.site, "site", "", "your Jira site's `URL`, such as https://acme.atlassian.net; left out, init asks for it")
	fs.StringVar(&f.projects, "projects", "", "work the issues of these projects, by key: `PROJ[,WEB]`; left out, init asks for them")
	fs.StringVar(&f.email, "email", "", "the `EMAIL` of the Atlassian account the API token belongs to; left out, init asks for it")
	fs.StringVar(&f.auth, "auth", "basic", "how to sign in, a `KIND`: basic, with an email and API token, or bearer, with a Data Center personal access token")
	fs.StringVar(&f.jql, "jql", "", "work only the issues this `JQL` also matches")
	fs.StringVar(&f.fields, "fields", "", "let routes match on these extra fields too, by ID: `customfield_1,…`")
	f.Add(fs, Type, "Jira", "the first project's key")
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
			return extension.SetupResult{}, tracker.SetupUsage("init jira " + setupSynopsis)
		}
		return extension.SetupResult{}, tracker.SetupUsage("invalid init jira flags")
	}
	ask := func(v *string, question string) error {
		if *v != "" {
			return nil
		}
		answer, err := host.Prompt(question, extension.Prompt{})
		if err != nil {
			return err
		}
		*v = strings.TrimSpace(answer)
		return nil
	}
	if ask(&f.site, "Jira site URL (https://acme.atlassian.net)") != nil || ask(&f.projects, "Jira project keys (comma-separated, e.g. PROJ)") != nil {
		return extension.SetupResult{}, tracker.SetupUsage("init jira needs --site URL and --projects PROJ")
	}
	if f.auth == "basic" && ask(&f.email, "Atlassian account email") != nil {
		return extension.SetupResult{}, tracker.SetupUsage("basic auth needs --email (or use --auth bearer)")
	}
	cfg := map[string]any{"base_url": strings.TrimRight(f.site, "/"), "auth": f.auth}
	if f.auth == "basic" {
		cfg["email"] = f.email
	}
	conn := ConnectionConfig{BaseURL: strings.TrimRight(f.site, "/"), Auth: f.auth, Email: f.email}
	if f.auth != "basic" {
		conn.Email = ""
	}
	if _, err := ParseConnection(mustJSON(conn)); err != nil {
		return extension.SetupResult{}, tracker.SetupUsage(err.Error())
	}
	keys, err := tracker.SplitKeys(split(f.projects), projectPattern)
	if err != nil {
		return extension.SetupResult{}, tracker.SetupUsage("--projects takes Jira project keys (PROJ,WEB)")
	}
	if f.Scope == "" {
		f.Scope = strings.ToLower(strings.ReplaceAll(keys[0], "_", "-"))
	}
	if f.Connection == "" {
		f.Connection = Type
	}
	if !tracker.IDPattern.MatchString(f.Scope) || !tracker.IDPattern.MatchString(f.Connection) {
		return extension.SetupResult{}, tracker.SetupUsage("--scope and --connection must match [a-z][a-z0-9_-]*")
	}
	if f.Token == "" {
		host.Printf("Create an API token for your Atlassian account (or a personal access token on Data Center).\n")
		if f.auth == "basic" {
			_ = host.OpenURL("https://id.atlassian.com/manage-profile/security/api-tokens")
		}
		value, err := host.Prompt("Jira token", extension.Prompt{Secret: true})
		if err != nil || strings.TrimSpace(value) == "" {
			return extension.SetupResult{}, tracker.SetupUsage("init jira needs --token REF (stored:NAME, keyring:NAME, file:NAME, env:VAR or cmd:COMMAND) or an interactive terminal")
		}
		if f.Token, err = host.StoreSecret(f.Connection+"-token", strings.TrimSpace(value)); err != nil {
			return extension.SetupResult{}, err
		}
	}
	if !tracker.RefPattern.MatchString(f.Token) {
		return extension.SetupResult{}, tracker.SetupUsage("--token takes a reference (stored:NAME, keyring:NAME, file:NAME, env:VAR or cmd:COMMAND), never a token")
	}
	dir := f.Checkout
	if dir != "" && !strings.HasPrefix(dir, "/") {
		dir = strings.TrimSuffix(host.Cwd(), "/") + "/" + dir
	}
	if f.NoWorkspace {
		dir = ""
	}
	entry := map[string]any{"projects": keys}
	if f.jql != "" {
		entry["jql"] = f.jql
	}
	if ids := split(f.fields); len(ids) > 0 {
		entry["fields"] = ids
	}
	host2 := strings.TrimPrefix(strings.TrimPrefix(conn.BaseURL, "https://"), "http://")
	spec := tracker.ScopeSpec{Type: Type, Scope: f.Scope, Name: "Jira " + strings.Join(keys, ","), Connection: f.Connection,
		ConnectionConfig: cfg, Secrets: map[string]string{SecretToken: f.Token}, Entry: entry,
		Namespace: "jira/" + host2 + "/" + strings.ToLower(strings.Join(keys, "+")), Checkout: dir,
		Summary: []string{"site       " + conn.BaseURL, "projects   " + strings.Join(keys, ", ")}}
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
		spec.CodeHost = tracker.BitbucketCodeHost(f.Bitbucket, f.BitbucketUsername, f.BitbucketToken, f.BitbucketConnection, spec.Namespace, keys, "{key}")
	}
	return spec.Result()
}

var bitbucketRepo = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
