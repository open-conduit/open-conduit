package github

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
)

// ConfigCheckName is what in the GitHub configuration is valid and does
// nothing.
const ConfigCheckName = "github_config"

// configCheck notes the settings of a scope's entries, routes and bindings that
// are valid and can't do what they say: one of two that need each other, a label
// that shuts every issue out, or a list that leaves out what it is for.
func configCheck() inproc.Check {
	c := inproc.ConfigCheck(func(cfg protocol.CheckConfig, scope protocol.CheckScope, n *inproc.ConfigNotes) {
		r := configReview{cfg: cfg, scope: scope, n: n}
		for _, x := range scope.Entries {
			if s, err := ParseExtension(x.Config, x.SecretNames); x.Type == Type && err == nil {
				r.entries = append(r.entries, checkedEntry{x, s})
			}
		}
		r.reviewEntries()
		r.reviewRoutes()
		r.reviewBindings()
	})
	run := c.Run
	c.Run = func(ctx context.Context, cfg protocol.CheckConfig) inproc.CheckResult {
		res := run(ctx, cfg)
		res.Name = ConfigCheckName
		return res
	}
	return c
}

type checkedEntry struct {
	protocol.CheckEntry
	s Settings
}

// configReview is the review of one scope.
type configReview struct {
	cfg     protocol.CheckConfig
	scope   protocol.CheckScope
	entries []checkedEntry
	n       *inproc.ConfigNotes
}

func (r configReview) add(format string, a ...any) { r.n.Add(r.scope.ID, format, a...) }

// claims are the claims of the scope's github routes.
func claims(scope protocol.CheckScope) map[string]bool {
	out := map[string]bool{}
	for _, route := range inproc.Routed(scope, Type) {
		if rc, err := ParseRoute(route.Config); err == nil {
			out[rc.Claim] = true
		}
	}
	return out
}

func (r configReview) reviewEntries() {
	apps := map[string]bool{}
	for _, c := range r.cfg.Connections {
		if conn, err := ParseConnection(c.Config); c.Type == Type && err == nil {
			apps[c.ID] = conn.Auth == "app" || conn.BotAppID != ""
		}
	}
	claimed := claims(r.scope)
	for _, e := range r.entries {
		if e.s.TrackPulls && !claimed[TrackPullRequests] {
			r.add("entry %s has track_pull_requests, and no github route in the scope has \"claim\": \"pull_requests\", so a pull request gets no agent of its own; add the route, or remove track_pull_requests", e.Name)
		}
		if e.s.AckIssues && !claimed[ClaimAcks] {
			r.add("entry %s has acknowledge_issues, and no github route in the scope has \"claim\": \"acknowledgements\", so nothing answers those issues; add the route, or remove acknowledge_issues", e.Name)
		}
		for _, l := range e.s.Labels.Require {
			if namesLogin(e.s.Labels.Skip, l) && len(e.s.Labels.Require) == 1 {
				r.add("entry %s has the label %s in both labels.require and labels.skip, so it picks up no issue; remove it from one", e.Name, l)
			}
		}
		if known, ok := apps[e.Connection]; len(e.s.ReadRepos) > 0 && ok && !known {
			r.add("entry %s has read_repos, and its connection %s has no GitHub App to give a run a token for them, so the list does nothing; give the connection an App, or remove read_repos", e.Name, e.Connection)
		}
	}
}

func (r configReview) reviewRoutes() {
	for _, route := range inproc.Routed(r.scope, Type) {
		rc, err := ParseRoute(route.Config)
		if route.Inherited || err != nil {
			continue
		}
		entries := r.taken(route)
		if len(entries) == 0 {
			r.add("route %s takes GitHub issues and pull requests, and the scope has no github entry to read any, so it takes nothing; add a github entry to the scope, or remove the route", route.Name)
			continue
		}
		all := func(off func(Settings) bool) bool {
			return !slices.ContainsFunc(entries, func(s Settings) bool { return !off(s) })
		}
		switch {
		case rc.Claim == TrackPullRequests && all(func(s Settings) bool { return !s.TrackPulls }):
			r.add("route %s claims pull requests, and the scope's github entry doesn't read them for it, so it takes nothing; set \"track_pull_requests\": true on the entry", route.Name)
		case rc.Claim == ClaimAcks && all(func(s Settings) bool { return !s.AckIssues }):
			r.add("route %s claims acknowledgements, and the scope's github entry doesn't read them for it, so it takes nothing; set \"acknowledge_issues\": true on the entry", route.Name)
		case rc.Claim == ClaimIssues && len(rc.Match.Labels) > 0 && all(func(s Settings) bool {
			return !slices.ContainsFunc(rc.Match.Labels, func(l string) bool {
				return !namesLogin(s.Labels.Skip, strings.TrimSpace(l)) && !namesLogin(s.Labels.Statuses(), strings.TrimSpace(l))
			})
		}):
			r.add("route %s matches only labels that keep an issue from being picked up (the entry's labels.skip and the ones Open Conduit sets), so it takes nothing; match another label", route.Name)
		}
	}
}

// taken are the settings of the entries whose news the scope's route can take:
// the scope's own, and those of the scopes below that have the route from it.
func (r configReview) taken(route protocol.CheckRoute) []Settings {
	var out []Settings
	for _, s := range r.cfg.Scopes {
		if s.ID != r.scope.ID && !slices.ContainsFunc(s.Routes, func(o protocol.CheckRoute) bool {
			return o.Inherited && o.Name == route.Name && o.Handler == route.Handler && o.Binding == route.Binding
		}) {
			continue
		}
		for _, x := range s.Entries {
			if e, err := ParseExtension(x.Config, x.SecretNames); x.Type == Type && err == nil {
				out = append(out, e)
			}
		}
	}
	return out
}

// onlyOwn are the operations that act on the Work's own issue and nothing else.
var onlyOwn = []string{OpIssueClose, OpUpload, OpHold, OpHoldStatus}

func (r configReview) reviewBindings() {
	routed := map[string]bool{}
	for _, route := range inproc.Routed(r.scope, Type) {
		routed[route.Binding] = true
	}
	for _, b := range r.scope.Bindings {
		access, err := ParseAccess(b.Access)
		has := b.Access != nil && err == nil
		granted := slices.Concat(b.Operations, b.OfferedOperations)
		if slices.Contains(granted, OpWorkflowRun) && len(r.entries) > 0 && !b.Inherited &&
			!slices.ContainsFunc(r.entries, func(e checkedEntry) bool { return len(e.s.Workflows) > 0 }) &&
			!(has && slices.ContainsFunc(access.Repos, func(a AccessRepo) bool { return len(a.Workflows) > 0 })) {
			r.add("binding %s is granted %s, and no workflows are listed for it, so every call is refused; list the files it may start in the entry's workflows, or in the binding's access.github", b.Name, OpWorkflowRun)
		}
		if routed[b.Name] && len(r.entries) == 1 {
			r.reviewBase(b, r.entries[0])
		}
		if has {
			r.reviewAccess(b, access, granted, routed[b.Name])
		}
	}
}

// reviewBase notes a base branch that only one of the entry, which pull requests
// go by, and the binding's git workspace, which work starts from, names.
func (r configReview) reviewBase(b protocol.CheckBinding, e checkedEntry) {
	if b.Resource == nil || b.Resource.Provider != "git" {
		return
	}
	var git struct {
		BaseBranch string `json:"base_branch"`
	}
	if json.Unmarshal(b.Resource.Config, &git) != nil || git.BaseBranch == e.s.BaseBranch {
		return
	}
	or := func(branch string) string {
		if branch == "" {
			return "the repository's default branch"
		}
		return branch
	}
	r.add("binding %s starts work from %s and opens its pull requests into %s; set the same base_branch in the config of its git resource and of entry %s", b.Name, or(git.BaseBranch), or(e.s.BaseBranch), e.Name)
}

func (r configReview) reviewAccess(b protocol.CheckBinding, access RepoAccess, granted []string, routed bool) {
	var own []string
	for _, e := range r.entries {
		own = append(own, e.s.Repo, e.s.TrackerRepo)
		if routed && access.of(e.s.Repo) == nil {
			r.add("binding %s is started by %s, which its access.github doesn't list, so its runs may do nothing on the issue or pull request they are for; list that repository too", b.Name, e.s.Repo)
		}
	}
	for _, a := range access.Repos {
		var missing, useless []string
		for _, op := range a.named {
			switch {
			case !slices.Contains(granted, op):
				if b.Inherited {
					break // said where the binding is written
				}
				missing = append(missing, op)
			case slices.Contains(onlyOwn, op) && len(own) > 0 && !namesRepo(own, a.Repo):
				useless = append(useless, op)
			}
		}
		if len(missing) > 0 {
			r.add("binding %s: its access.github allows %s in %s, but the binding isn't granted it, so its runs can't use it; add it to the binding's operations and the scope's authorization.operations", b.Name, strings.Join(missing, ", "), a.Repo)
		}
		if len(useless) > 0 {
			r.add("binding %s: its access.github allows %s in %s, where it does nothing: it acts only on the issue the work is on; take it out there", b.Name, strings.Join(useless, ", "), a.Repo)
		}
	}
}
