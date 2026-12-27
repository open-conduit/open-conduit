package github

import (
	"regexp"
	"slices"
	"strings"
)

// The line a reader sees at the end of what Open Conduit wrote, unless the
// connection it was written as turns it off (ConnectionConfig.Attribution).
// These lines stay in other people's repositories for good, so the links are
// the same for everyone and say nothing of who wrote or where. Nothing may read
// one to decide who wrote something: anyone can type it. The marks are for
// that, with the records behind them.
const (
	agentWrote   = "<sub>Written by an agent running on [Open Conduit](https://openconduit.net/written-by-an-agent/)</sub>"
	conduitWrote = "<sub>Posted by [Open Conduit](https://openconduit.net/)</sub>"
	// A PR's description can become a commit's message, which shows HTML as
	// it is, so its lines have none.
	agentOpened   = "Opened by an agent running on [Open Conduit](https://openconduit.net/written-by-an-agent/)"
	conduitOpened = "Posted by [Open Conduit](https://openconduit.net/)"
)

// signature finds the lines above where this package puts them, at the end of
// a body or straight before the mark that ends it, whatever GitHub's editor
// has since made of the line ends. One quoted or shown as an example elsewhere
// is the author's own text.
var signature = regexp.MustCompile(`(?:\A|\n)(?:[ \t]*(?:` + strings.Join([]string{
	regexp.QuoteMeta(agentWrote), regexp.QuoteMeta(conduitWrote), regexp.QuoteMeta(agentOpened), regexp.QuoteMeta(conduitOpened),
}, "|") + `)\s*)+(<!--\s*open-conduit:agent(?:\s+[a-z]+=[^\s>]+)*\s*-->|\z)`)

// unsigned is body without its signature, as agents and the web view show it.
func unsigned(body string) string { return signature.ReplaceAllString(body, "\n$1") }

// sign ends a comment, a review or an issue with its signature, once. A body
// with no text (an approval) has nothing to sign.
func sign(body string, agent bool) string {
	if strings.TrimSpace(body) == "" {
		return body
	}
	line := conduitWrote
	if agent {
		line = agentWrote
	}
	return strings.TrimRight(unsigned(body), " \t\r\n") + "\n\n" + line
}

// signPull ends a PR's description with its signature.
func signPull(body string, agent bool) string {
	line := conduitOpened
	if agent {
		line = agentOpened
	}
	return strings.TrimRight(body, " \t\r\n") + "\n\n" + line
}

// isAgent reports whether executor is one this package knows to run an agent.
// It is what lets a signature say "an agent", so any other (a script, a person,
// an extension's own) is only said to have posted, which is always true.
func isAgent(executor string) bool {
	return executor == "chat-completions" || slices.Contains(AgentExecutors, executor)
}
