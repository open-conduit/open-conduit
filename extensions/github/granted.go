package github

import (
	"encoding/json"
	"net/url"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// Which repositories an execution may use is apart from which events start
// Work in its scope. An entry registers a repository and brings its events
// to the scope; a binding that names a `github` connection and a `git`
// resource whose repository is on that connection's host may use that
// repository too, with no entry: an agent started from Slack, a job or
// child Work can then clone it, push, and use the PR and issue operations
// on it. Both are the operator's choice in config; the prompt never picks
// the repository. The allowed set is the scope's entries' repositories and
// the binding's.

// ResourceRepository is the repository a binding's `git` resource clones,
// as host and owner/name, from its config's repository URL (https, ssh or
// scp-style). ok is false for any other provider, a checkout, or a URL that
// names no owner/name repository.
func ResourceRepository(provider string, config json.RawMessage) (host, repo string, ok bool) {
	if provider != "git" || len(config) == 0 {
		return "", "", false
	}
	var cfg struct {
		Repository string `json:"repository"`
	}
	if json.Unmarshal(config, &cfg) != nil || cfg.Repository == "" {
		return "", "", false
	}
	return repositoryOf(cfg.Repository)
}

// repositoryOf splits a git remote URL into its host and owner/name.
func repositoryOf(raw string) (host, repo string, ok bool) {
	raw = strings.TrimSpace(raw)
	var path string
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return "", "", false
		}
		switch u.Scheme {
		case "https", "http", "ssh", "git":
		default:
			return "", "", false
		}
		host, path = u.Hostname(), u.Path
	} else {
		h, p, found := strings.Cut(raw, ":")
		if !found {
			return "", "", false
		}
		if _, after, at := strings.Cut(h, "@"); at {
			h = after
		}
		host, path = h, p
	}
	repo = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	if host == "" || !repoPattern.MatchString(repo) {
		return "", "", false
	}
	return strings.ToLower(host), repo, true
}

// granted is the repository the calling execution's binding grants it
// (ResourceRepository) as a Source, acting as the binding's connection:
// ok is false when the binding names no `github` connection the extension
// may act as in the scope, no `git` resource repository, or one on another
// host than the connection's. The Source registers nothing: it has no
// namespace, so no event of the repository reaches the scope through it.
func (t *Tools) granted(scope domain.ID, a extension.Authority) (Source, bool) {
	if a.Resource == nil || a.Connection == "" {
		return Source{}, false
	}
	host, repo, ok := ResourceRepository(a.Resource.Provider, a.Resource.Config)
	if !ok {
		return Source{}, false
	}
	// Share an entry's client on the same GitHub, when the scope has one,
	// so writes as the binding count against the same budgets they would
	// for the entry's repository.
	var entry *Client
	for _, s := range t.o.Sources() {
		if s.Settings.Scope == string(scope) && s.Client != nil && strings.EqualFold(s.Client.Host(), host) {
			entry = s.Client
			break
		}
	}
	client, err := t.o.Writers.Client(scope, a.Connection, entry)
	if err != nil || !strings.EqualFold(client.Host(), host) {
		return Source{}, false
	}
	s := Settings{Scope: string(scope), Repo: repo, TrackerRepo: repo, Labels: DefaultLabels(), Authors: DefaultAdmitAuthors}
	// No entry carries the daemon's dry run to this repository.
	s.Projection.DryRun = t.o.DryRun
	return Source{Settings: s, Connection: a.Connection, Client: client}, true
}

// scopeSources are the repositories the Work may use: its scope's entries,
// then the one its binding grants when no entry registers it.
func (t *Tools) scopeSources(b *bound) []Source {
	var out []Source
	for _, s := range t.o.Sources() {
		if s.Settings.Scope == string(b.work.ScopeID) {
			out = append(out, s)
		}
	}
	if g, ok := t.granted(b.work.ScopeID, b.a); ok && !registers(out, g.Settings.Repo) {
		out = append(out, g)
	}
	return out
}

// registers reports whether one of sources is repo's.
func registers(sources []Source, repo string) bool {
	for _, s := range sources {
		if strings.EqualFold(s.Settings.Repo, repo) {
			return true
		}
	}
	return false
}
