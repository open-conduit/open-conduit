package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// What the issues probe may take, which keeps it within the 20 seconds a setup
// session gives a probe. A busier repository's count stops early and says so.
const (
	issuesProbeFor      = 15 * time.Second
	maxProbeIssuePages  = 10
	maxProbePermissions = 20
	probeIssuesPerPage  = 100
)

// probedIssues is what the issues probe answers: how many of a repository's
// open issues a new scope's first start would pick up, and how many it would
// leave, by the first reason that applies. It holds counts alone, so nothing a
// stranger wrote in an issue reaches the setup session's agent.
type probedIssues struct {
	Open          int `json:"open"`
	PickedUp      int `json:"picked_up"`
	LeftForLabels int `json:"left_for_labels"`
	LeftForAuthor int `json:"left_for_author"`
	// Truncated says the count stopped early: there may be more to pick up.
	Truncated bool `json:"truncated,omitempty"`
}

// issueReader reads a repository's open issues and its people's permissions,
// through gh or a connection.
type issueReader interface {
	// openIssues is page n (from 1) of the open issues and PRs, and whether
	// another follows.
	openIssues(ctx context.Context, repo string, n int) ([]rawIssue, bool, error)
	permission(ctx context.Context, repo, login string) (string, error)
	// writer is the bot login the connection's own issues are opened by, "" when
	// it has none.
	writer(ctx context.Context, repo string) string
}

func (p Probes) issues(ctx context.Context, args map[string]string) (extension.ProbeResult, error) {
	repo, require := args["repo"], strings.TrimSpace(args["require"])
	owner, name, _ := strings.Cut(repo, "/")
	if !repoPattern.MatchString(repo) || strings.Trim(owner, ".") == "" || strings.Trim(name, ".") == "" {
		return extension.ProbeResult{}, fmt.Errorf("%w: repo is owner/name", extension.ErrProbeInput)
	}
	if strings.Contains(require, ",") {
		return extension.ProbeResult{}, fmt.Errorf("%w: require is one label's name", extension.ErrProbeInput)
	}
	client, id, ok, err := p.client(ctx, args)
	if err != nil {
		return extension.ProbeResult{}, err
	}
	var from issueReader = ghIssues{p}
	command := "gh api repos/" + repo + "/issues"
	if ok {
		from, command = connectionIssues{client}, "GitHub API through connection "+id+": open issues of "+repo
	}
	labels := DefaultLabels()
	if require != "" {
		labels.Require = []string{require}
	}
	out, err := countIssues(ctx, from, repo, labels)
	if err != nil {
		return extension.ProbeResult{}, err
	}
	return extension.ProbeResult{Command: command, Output: out}, nil
}

// countIssues counts repo's open issues by what a scope with labels, and the
// default admit.authors, does with each. The rules are the route's own
// (Settings.issueRefusal), so the count can't come to differ from them.
func countIssues(ctx context.Context, from issueReader, repo string, labels Labels) (probedIssues, error) {
	cx, cancel := context.WithTimeout(ctx, issuesProbeFor)
	defer cancel()
	s := Settings{Authors: DefaultAdmitAuthors}
	var out probedIssues
	permissions := map[string]string{}
	writer := sync.OnceValue(func() string { return from.writer(cx, repo) })
	for n := 1; ; n++ {
		if n > maxProbeIssuePages {
			out.Truncated = true
			return out, nil
		}
		items, more, err := from.openIssues(cx, repo, n)
		if err != nil {
			// Out of time, what was counted still says there are at least so many.
			if cx.Err() == nil {
				return out, err
			}
			if n == 1 || ctx.Err() != nil {
				return out, cx.Err()
			}
			out.Truncated = true
			return out, nil
		}
		for _, i := range items {
			if i.PullRequest != nil {
				continue
			}
			out.Open++
			issue := IssuePayload{State: "open", Author: i.User.Login, AuthorType: i.User.Type, AuthorAssociation: i.Association}
			for _, l := range i.Labels {
				issue.Labels = append(issue.Labels, l.Name)
			}
			if labels.refusal(issue) != "" {
				out.LeftForLabels++
				continue
			}
			if issue.AuthorType == "Bot" {
				issue.ByConnection = namesLogin([]string{issue.Author}, writer())
			} else if s.issueRefusal(labels, issue) != "" && issue.Author != "" {
				// GitHub may show a member whose membership is private as a
				// CONTRIBUTOR, so, as the daemon does, ask what they may do. A
				// read that fails admits nobody.
				login := strings.ToLower(issue.Author)
				level, read := permissions[login]
				switch {
				case read:
				case len(permissions) == maxProbePermissions || cx.Err() != nil:
					out.Truncated = true
				default:
					level, _ = from.permission(cx, repo, issue.Author)
					permissions[login] = level
				}
				issue.AuthorPermission = level
			}
			if s.issueRefusal(labels, issue) != "" {
				out.LeftForAuthor++
				continue
			}
			out.PickedUp++
		}
		if !more {
			return out, nil
		}
	}
}

// connectionIssues reads through an applied connection.
type connectionIssues struct{ c *Client }

func (r connectionIssues) openIssues(ctx context.Context, repo string, n int) ([]rawIssue, bool, error) {
	items, more, err := page[rawIssue](ctx, r.c, repo, repoPath(repo, "/issues?state=open"), n, probeIssuesPerPage)
	switch {
	case err == nil:
		return items, more, nil
	case IsStatus(err, http.StatusNotFound), IsStatus(err, http.StatusGone), IsStatus(err, http.StatusMovedPermanently):
		return nil, false, errors.New("GitHub found no issues to read there through the connection: check the repository's name, that the connection can see it, and that its issues are turned on")
	}
	return nil, false, probeError(err)
}

func (r connectionIssues) permission(ctx context.Context, repo, login string) (string, error) {
	return r.c.CollaboratorPermission(ctx, repo, login)
}

func (r connectionIssues) writer(ctx context.Context, repo string) string {
	login, err := r.c.WriterBot(ctx, repo)
	if err != nil {
		return ""
	}
	return login
}

// ghIssues reads through gh.
type ghIssues struct{ p Probes }

func (r ghIssues) openIssues(ctx context.Context, repo string, n int) ([]rawIssue, bool, error) {
	raw, err := r.p.gh(ctx, "api", fmt.Sprintf("repos/%s/issues?state=open&per_page=%d&page=%d", repo, probeIssuesPerPage, n))
	if err != nil {
		return nil, false, errors.New("gh couldn't read the repository's issues: check its name, that its issues are turned on, and that gh is installed and signed in (gh auth login) as someone who can see it, or name a connection this scope is authorized for")
	}
	var items []rawIssue
	if err = json.Unmarshal(raw, &items); err != nil {
		return nil, false, errors.New("gh api gave output this probe can't read: upgrade gh")
	}
	return items, len(items) >= probeIssuesPerPage, nil
}

func (r ghIssues) permission(ctx context.Context, repo, login string) (string, error) {
	raw, err := r.p.gh(ctx, "api", "repos/"+repo+"/collaborators/"+url.PathEscape(login)+"/permission")
	if err != nil {
		return "", err
	}
	var out struct {
		Permission string `json:"permission"`
	}
	err = json.Unmarshal(raw, &out)
	return out.Permission, err
}

// gh signs in as a person, so nothing opens issues as a bot of its own.
func (ghIssues) writer(context.Context, string) string { return "" }

// issuesProbe is `github.issues`.
func (p Probes) issuesProbe() extension.SetupProbe {
	defaults := DefaultLabels()
	left := append(slices.Clone(defaults.Skip), defaults.Scheduled, defaults.Claimed)
	return extension.SetupProbe{Name: "issues", Summary: "how many of a repository's open issues a new scope would pick up at its first start, through gh or a named connection: open is all of them; left_for_labels carry " + strings.Join(left, ", ") + ", or lack the label require names; left_for_author were opened by someone who isn't the repository's owner, a member, a collaborator or the connection's own bot; picked_up is the rest. truncated means the count stopped early, so there may be more. Counts alone, no titles",
		Args: []extension.ProbeArg{{Name: "repo", Summary: "owner/name", Required: true},
			{Name: "require", Summary: "count as picked up only the issues that carry this label, as init github's --require LABEL would"}, connectionArg}, Run: p.issues}
}
