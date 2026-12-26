package github

import (
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/open-conduit/open-conduit/client"
)

// How long a reply may be. A client shows an agent only so much of one, so a
// read that can be longer (a thread, a diff, a file, a listing, a search)
// comes in parts, each measured as the agent is shown it.

const (
	// maxReply bounds a reply, in bytes of the indented JSON an agent is
	// shown (never fewer than its characters). Claude Code (2.1.358) moves a
	// tool result past 50,000 characters into a file, which an agent without
	// file tools can't read, and Codex (0.164.0) cuts the middle out of one
	// past 10,000 tokens, about 40,000 bytes.
	maxReply = 36000
	// replyNotes is what a part's next, counts and the note that says how to
	// read on take of it.
	replyNotes = 1000
)

// replyRoom is what a reply that has out and notes so far leaves for the
// items it gives a part of.
func replyRoom(out map[string]any, notes []string) int {
	return maxReply - replyNotes - jsonSize(out, 1) - textSize(strings.Join(notes, "; "))
}

// jsonSize is what v takes of a reply, as the indented JSON an agent is
// shown, nested depth deep.
func jsonSize(v any, depth int) int {
	prefix := strings.Repeat("  ", depth)
	b, _ := json.MarshalIndent(v, prefix, "  ")
	return len(prefix) + len(client.PlainJSON(b)) + len(",\n")
}

// textSize is what s takes of a reply within a JSON string.
func textSize(s string) int {
	n := 0
	for _, r := range s {
		n += runeSize(r)
	}
	return n
}

// fitText is how many bytes of s, in whole characters, take at most room as
// JSON.
func fitText(s string, room int) int {
	for i, r := range s {
		if room -= runeSize(r); room < 0 {
			return i
		}
	}
	return len(s)
}

// runeSize is what a character takes as JSON, which escapes some. Not <, >
// and &: every client shows an agent those as themselves (client.PlainJSON).
func runeSize(r rune) int {
	switch {
	case r == '\n', r == '\r', r == '\t', r == '"', r == '\\':
		return 2
	case r < ' ', r == '\u2028', r == '\u2029', r == utf8.RuneError:
		return 6
	}
	return utf8.RuneLen(r)
}

// fitPaths is as many of paths as take at most room of a reply, listed in
// one of its fields.
func fitPaths(paths []string, room int) []string {
	for i, p := range paths {
		if room -= jsonSize(p, 3); room < 0 {
			return paths[:i]
		}
	}
	return paths
}
