package github

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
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
// It has a Projector all the same, for what agents post there.
func (t *Tools) granted(scope domain.ID, a extension.Authority) (Source, bool) {
	if a.Resource == nil || a.Connection == "" {
		return Source{}, false
	}
	host, repo, ok := ResourceRepository(a.Resource.Provider, a.Resource.Config)
	if !ok {
		return Source{}, false
	}
	return t.grantSource(grant{Scope: scope, Connection: a.Connection, Host: host, Repo: repo})
}

// grant is a repository only a binding grants, and the connection it is
// acted on as.
type grant struct {
	Scope      domain.ID `json:"scope"`
	Connection string    `json:"connection"`
	Host       string    `json:"host"`
	Repo       string    `json:"repo"`
}

// grantsNS keeps the grants under which a post may be unfinished, so that a
// pass finishes it though no entry leads there and the execution that made
// it is gone, in another process or this one.
const grantsNS = "github.grants"

// keptGrant is a grant's record. Post is the key of the newest post made
// under it, so that each new post changes the record (Projector.release).
type keptGrant struct {
	grant
	Post string `json:"post"`
	// Done: nothing under it is unfinished, so no pass reads it. The record
	// stays, since it alone says where those posts' records are (EraseWork).
	Done bool `json:"done,omitempty"`
}

func (g grant) digest() string {
	return digest("grant", string(g.Scope), g.Connection, g.Host, g.Repo)
}

// name is g as the log and doctor name it.
func (g grant) name() string {
	return g.Repo + " (granted by a binding in " + string(g.Scope) + ", as " + g.Connection + ")"
}

func (g grant) key() string { return "grant/" + g.digest()[:40] }

// keep records g with a new post's record, in the same transaction.
func (g grant) keep(tx storage.Tx, post string) error {
	data, err := json.Marshal(keptGrant{grant: g, Post: post})
	if err != nil {
		return err
	}
	return tx.Put(grantsNS, g.key(), data)
}

// grantsKept are the grants under which a post may be unfinished; all adds
// those under which every post is done.
func (t *Tools) grantsKept(ctx context.Context, all bool) ([]grant, error) {
	var out []grant
	err := storage.View(ctx, t.o.Store, t.o.Now(), func(tx storage.Tx) error {
		out = nil
		rows, err := tx.List(grantsNS, "grant/")
		for _, row := range rows {
			var k keptGrant
			if json.Unmarshal(row.Value, &k) == nil && (all || !k.Done) {
				out = append(out, k.grant)
			}
		}
		return err
	})
	return out, err
}

// finishGrant makes one bounded pass over what agents posted under the
// projector's grant, and is done with the grant once nothing there is
// unfinished.
func (p *Projector) finishGrant(ctx context.Context, limit int) (ProjectionResult, error) {
	var res ProjectionResult
	if err := p.finishPosts(ctx, limit, 0, &res); err != nil {
		return res, err
	}
	return res, p.release(ctx)
}

// release marks the grant done when no post under it is unfinished. A post made
// meanwhile has changed the grant's record, which this read, so the grant
// stays: the store runs this again rather than drop it.
func (p *Projector) release(ctx context.Context) error {
	return p.transact(ctx, func(tx storage.Tx) error {
		data, err := tx.Get(grantsNS, p.o.grant.key())
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		var kept keptGrant
		if err = errors.Join(err, json.Unmarshal(data, &kept)); err != nil {
			return err
		}
		if due, next, err := p.unfinished(tx); err != nil || due || !next.IsZero() {
			return err
		}
		kept.Done = true
		if data, err = json.Marshal(kept); err != nil {
			return err
		}
		return tx.Put(grantsNS, p.o.grant.key(), data)
	})
}

// grantSource is g as a Source, or ok false when the extension may not act
// as g's connection in g's scope, or it reaches another host than g's.
func (t *Tools) grantSource(g grant) (Source, bool) {
	// Share an entry's client on the same GitHub, when the scope has one,
	// so writes as the binding count against the same budgets they would
	// for the entry's repository.
	var entry *Client
	for _, s := range t.o.Sources() {
		if s.Settings.Scope == string(g.Scope) && s.Client != nil && strings.EqualFold(s.Client.Host(), g.Host) {
			entry = s.Client
			break
		}
	}
	client, err := t.o.Writers.Client(g.Scope, g.Connection, entry)
	if err != nil || !strings.EqualFold(client.Host(), g.Host) {
		return Source{}, false
	}
	s := Settings{Scope: string(g.Scope), Repo: g.Repo, TrackerRepo: g.Repo, Labels: DefaultLabels(), Authors: DefaultAdmitAuthors}
	// No entry carries the daemon's dry run to this repository.
	s.Projection.DryRun = t.o.DryRun
	projector, err := NewProjector(ProjectorOptions{Store: t.o.Store, Client: client, Settings: s, Now: t.o.Now, Writers: t.o.Writers, Scope: g.Scope, Wake: t.o.WakePosts, Opened: t.o.opened(), grant: &g})
	if err != nil {
		return Source{}, false
	}
	return Source{Settings: s, Connection: g.Connection, Client: client, Projector: projector}, true
}

// grantedOnly reports whether src is a repository only a binding grants:
// nothing in the project takes its events, so none of its issues is worked.
func (src Source) grantedOnly() bool { return src.Settings.Namespace == "" }

// scopeSources are the repositories the Work may use: its scope's entries,
// then the one its binding grants when no entry registers it. A binding with
// access has those that allow the operation instead.
func (t *Tools) scopeSources(b *bound) []Source {
	var out []Source
	if b.access != nil {
		for _, r := range b.access.allowing(b.op) {
			if s, err := t.accessSource(b, r); err == nil {
				out = append(out, s)
			}
		}
		return out
	}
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
