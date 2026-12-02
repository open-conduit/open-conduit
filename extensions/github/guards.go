package github

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// WorkflowGuards are the protections GitHub offers against a pushed change
// to .github/workflows doing more than the pusher could: a token with
// Workflows write can change what CI runs, and so what CI's secrets reach.
// Each is a gap GitHub reported; a read GitHub refused says nothing, so an
// empty Missing means only that none was found missing. Open Conduit
// doesn't require any of them: doctor names the gaps, and the operator
// decides.
type WorkflowGuards struct {
	// Missing names each protection found missing, in a fixed order.
	Missing []string
}

// WorkflowGuards reads, for repo's base branch, whether a code owner must
// review a pull request and the most recent push must be approved (from
// the branch's rulesets, then branch protection, whose read needs
// Administration), whether CODEOWNERS names an owner for
// .github/workflows, and whether the repository's workflows can read
// Actions secrets outside an environment (repository or organisation
// secrets, read with Secrets read).
func (c *Client) WorkflowGuards(ctx context.Context, repo, base string) (WorkflowGuards, error) {
	var g WorkflowGuards
	segs := strings.Split(base, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	branch := strings.Join(segs, "/")

	// Review rules: a ruleset's pull_request rule, else branch
	// protection's required_pull_request_reviews. Unknown (nil) when
	// neither answered for it.
	var codeOwner, lastPush *bool
	yes, no := true, false
	rules, err := all[struct {
		Type       string `json:"type"`
		Parameters struct {
			CodeOwner bool `json:"require_code_owner_review"`
			LastPush  bool `json:"require_last_push_approval"`
		} `json:"parameters"`
	}](ctx, c, repo, repoPath(repo, "/rules/branches/%s", branch))
	switch {
	case err == nil:
		codeOwner, lastPush = &no, &no
		for _, r := range rules {
			if r.Type != "pull_request" {
				continue
			}
			if r.Parameters.CodeOwner {
				codeOwner = &yes
			}
			if r.Parameters.LastPush {
				lastPush = &yes
			}
		}
	case !refusedRead(err):
		return g, err
	}
	if codeOwner == nil || !*codeOwner || !*lastPush {
		var p struct {
			CodeOwner bool `json:"require_code_owner_reviews"`
			LastPush  bool `json:"require_last_push_approval"`
		}
		_, err := c.call(ctx, false, repo, http.MethodGet, repoPath(repo, "/branches/%s/protection/required_pull_request_reviews", branch), nil, &p)
		switch {
		case err == nil:
			if codeOwner == nil || p.CodeOwner {
				codeOwner = &p.CodeOwner
			}
			if lastPush == nil || p.LastPush {
				lastPush = &p.LastPush
			}
		case IsStatus(err, http.StatusNotFound):
			// No review rules in branch protection: the rulesets' answer
			// stands.
		case IsStatus(err, http.StatusForbidden):
			// Branch protection unreadable (no Administration read): a
			// rule the rulesets lack may be there, so only what they
			// require is known.
			if codeOwner != nil && !*codeOwner {
				codeOwner = nil
			}
			if lastPush != nil && !*lastPush {
				lastPush = nil
			}
		default:
			return g, err
		}
	}

	// CODEOWNERS, where GitHub looks for it, on the base branch: the first
	// found is the one GitHub uses.
	owned, known := false, false
	for _, path := range []string{".github/CODEOWNERS", "CODEOWNERS", "docs/CODEOWNERS"} {
		var f struct {
			Content string `json:"content"`
		}
		_, err := c.call(ctx, false, repo, http.MethodGet, repoPath(repo, "/contents/%s?ref=%s", path, url.QueryEscape(base)), nil, &f)
		if IsStatus(err, http.StatusNotFound) {
			known = true
			continue
		}
		if refusedRead(err) {
			known = false
			break
		}
		if err != nil {
			return g, err
		}
		data, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(f.Content, "\n", ""))
		if err != nil {
			return g, fmt.Errorf("github: %s %s: %w", repo, path, err)
		}
		owned, known = ownsWorkflows(string(data)), true
		break
	}

	// Actions secrets any workflow in the repository can read.
	open, secretsKnown := 0, true
	for _, path := range []string{"/actions/secrets", "/actions/organization-secrets"} {
		var s struct {
			Total int `json:"total_count"`
		}
		_, err := c.call(ctx, false, repo, http.MethodGet, repoPath(repo, "%s?per_page=1", path), nil, &s)
		if refusedRead(err) {
			secretsKnown = false
			break
		}
		if err != nil {
			return g, err
		}
		open += s.Total
	}

	if known && !owned {
		g.Missing = append(g.Missing, "CODEOWNERS names no owner for .github/workflows")
	}
	if codeOwner != nil && !*codeOwner {
		g.Missing = append(g.Missing, base+" doesn't require a code owner's review")
	}
	if lastPush != nil && !*lastPush {
		g.Missing = append(g.Missing, base+" doesn't require approval of the most recent push")
	}
	if secretsKnown && open > 0 {
		g.Missing = append(g.Missing, fmt.Sprintf("%d Actions secret(s) are open to every workflow rather than kept in a protected environment", open))
	}
	return g, nil
}

// ownsWorkflows reports whether the last CODEOWNERS rule matching a file
// in .github/workflows names an owner. Patterns follow gitignore's rules
// as GitHub applies them: a leading or inner slash anchors a pattern to
// the root, * matches within one path segment, ** across segments, and a
// pattern matching a directory matches everything under it.
func ownsWorkflows(text string) bool {
	const probe = ".github/workflows/ci.yml"
	owned := false
	for _, line := range strings.Split(text, "\n") {
		if i := strings.Index(line, "#"); i >= 0 {
			line = line[:i]
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if codeownersPattern(fields[0]).MatchString(probe) {
			owned = len(fields) > 1
		}
	}
	return owned
}

// codeownersPattern compiles one CODEOWNERS pattern to a regular
// expression over a slash-separated path from the repository root.
func codeownersPattern(p string) *regexp.Regexp {
	anchored := strings.HasPrefix(p, "/") || strings.Contains(strings.TrimSuffix(p, "/"), "/")
	p = strings.Trim(p, "/")
	var b strings.Builder
	b.WriteString("^")
	if !anchored {
		b.WriteString("(?:.*/)?")
	}
	for i := 0; i < len(p); i++ {
		switch {
		case strings.HasPrefix(p[i:], "**/"):
			b.WriteString("(?:.*/)?")
			i += 2
		case strings.HasPrefix(p[i:], "**"):
			b.WriteString(".*")
			i++
		case p[i] == '*':
			b.WriteString("[^/]*")
		case p[i] == '?':
			b.WriteString("[^/]")
		default:
			b.WriteString(regexp.QuoteMeta(p[i : i+1]))
		}
	}
	b.WriteString("(?:/.*)?$")
	return regexp.MustCompile(b.String())
}
