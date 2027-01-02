package github

import (
	"regexp"
	"strings"
)

// Agent marks a comment written by an execution or the projector: the Work
// it was written for and, for a durable intent, the intent's mark.
type Agent struct {
	Work   string `json:"work,omitempty"`
	Intent string `json:"intent,omitempty"`
}

var (
	conduitMark = regexp.MustCompile(`<!--\s*open-conduit:agent((?:\s+[a-z]+=[^\s>]+)*)\s*-->`)
	markAttr    = regexp.MustCompile(`([a-z]+)=([^\s>]+)`)
	markValue   = regexp.MustCompile(`^[A-Za-z0-9_.:/@-]{1,200}$`)
)

// ParseAgent finds the marker an agent comment carries, if any.
func ParseAgent(body string) *Agent {
	if m := conduitMark.FindStringSubmatch(body); m != nil {
		a := &Agent{}
		for _, kv := range markAttr.FindAllStringSubmatch(m[1], -1) {
			switch kv[1] {
			case "work":
				a.Work = kv[2]
			case "intent":
				a.Intent = kv[2]
			}
		}
		return a
	}
	return nil
}

// lastAgent is the marker WithMarker put on body, which is always its last: a
// body may quote another before it.
func lastAgent(body string) *Agent {
	all := conduitMark.FindAllString(body, -1)
	if len(all) == 0 {
		return nil
	}
	return ParseAgent(all[len(all)-1])
}

// WithMarker appends the discoverable agent marker. work and intent must be
// secret-free identifiers; invalid values are omitted rather than escaped.
func WithMarker(body, work, intent string) string {
	marker := "<!-- open-conduit:agent"
	if markValue.MatchString(work) {
		marker += " work=" + work
	}
	if markValue.MatchString(intent) {
		marker += " intent=" + intent
	}
	return strings.TrimRight(body, "\n") + "\n\n" + marker + " -->\n"
}

// withPullMarker marks a PR body as opened by work, which is how
// github.pr.edit recognises the Work's own PRs, and signs it when signs says
// to (signPull). Any Open Conduit marker or signature already in body (one
// copied from the PR, say) is dropped first, so the body carries at most one
// of each. A PR body takes no intent: it is not a comment, and it can become a
// squash commit's message.
func withPullMarker(body, work string, signs, agent bool) string {
	body = unmarked(body)
	if signs {
		body = signPull(body, agent)
	}
	if !markValue.MatchString(work) {
		return body
	}
	return body + "\n\n<!-- open-conduit:agent work=" + work + " -->\n"
}

// unmarked is body without its signature or any Open Conduit marker.
func unmarked(body string) string {
	return strings.TrimRight(conduitMark.ReplaceAllString(unsigned(body), ""), "\n ")
}

// hasIntent reports whether body carries the marker for intent.
func hasIntent(body, intent string) bool {
	a := ParseAgent(body)
	return a != nil && a.Intent == intent
}
