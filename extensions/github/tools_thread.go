package github

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// An issue's or a PR's thread: its body and every comment on it. One that
// fits a reply is given whole. A longer one comes in parts, first the body
// and the newest comments, then with next the comments before those, and so
// on to the first.

const (
	// maxThreadReply bounds a reply, in bytes of the indented JSON an agent
	// is shown (never fewer than its characters). Claude Code (2.1.358)
	// moves a tool result past 50,000 characters into a file, which an agent
	// without file tools can't read, and Codex (0.164.0) cuts the middle out
	// of one past 10,000 tokens, about 40,000 bytes.
	maxThreadReply = 36000
	// threadNotes is what a part's next, note and counts take of it.
	threadNotes = 1000
)

// thread is a thread to read. about is what its first reply says besides
// the body and comments.
type thread struct {
	op, repo string
	number   int
	about    map[string]any
	body     string
	comments []commentView
}

// threadKept is what each later part repeats of about.
var threadKept = []string{"repo", "number", "title", "url", "state", "head"}

// threadMark is how far a thread has been read.
type threadMark struct {
	// body is how many bytes of the body were given, 0 once all were.
	body int
	// at, kind and id place the oldest comment given. Those before it are
	// left, whatever has been added or deleted since.
	at   string
	kind int
	id   int64
	// off is how many bytes of that comment were given, 0 once all were.
	off int
}

// afterAll is after any comment's time: a mark there has every comment left.
const afterAll = "~"

// commentKinds orders comments made in the same second: a review comes
// after its inline comments.
var commentKinds = []string{KindIssue, KindPullRequest, KindReviewComment, KindReview}

func markOf(c commentView) threadMark {
	return threadMark{at: c.At, kind: slices.Index(commentKinds, c.Kind), id: c.ID}
}

func (m threadMark) compare(o threadMark) int {
	return cmp.Or(strings.Compare(m.at, o.at), cmp.Compare(m.kind, o.kind), cmp.Compare(m.id, o.id))
}

// next is the value that reads on from m. Its key is of the thread and of
// any text m is part-way through, so it reads on only in the same text.
func (t *thread) next(m threadMark) string {
	return strings.Join([]string{t.key(m), strconv.Itoa(m.body), m.at, strconv.Itoa(m.kind), strconv.FormatInt(m.id, 10), strconv.Itoa(m.off)}, "/")
}

func (t *thread) key(m threadMark) string {
	body, comment := "", ""
	if m.body > 0 {
		body = t.body
	}
	if m.off > 0 {
		for _, c := range t.comments {
			if markOf(c).compare(m) == 0 {
				comment = c.Body
			}
		}
	}
	return digest(t.op, t.repo, strconv.Itoa(t.number), body, comment)[:12]
}

func (t *thread) parseNext(s string) (threadMark, error) {
	invalid := refuse("invalid_input", "next must be the next value %s returned", t.op)
	parts := strings.Split(strings.TrimSpace(s), "/")
	if len(parts) != 6 {
		return threadMark{}, invalid
	}
	id, err := strconv.ParseInt(parts[4], 10, 64)
	if err != nil {
		return threadMark{}, invalid
	}
	m := threadMark{at: parts[2], id: id}
	for i, to := range map[int]*int{1: &m.body, 3: &m.kind, 5: &m.off} {
		if *to, err = strconv.Atoi(parts[i]); err != nil || *to < 0 {
			return threadMark{}, invalid
		}
	}
	if parts[0] != t.key(m) {
		return threadMark{}, refuse("thread_changed", "that next is from another thread, or the text it was part-way through has been edited or deleted since; read the thread again without next")
	}
	if m.body > len(t.body) {
		return threadMark{}, invalid
	}
	return m, nil
}

// reply is the thread whole, or the part of it that next (empty for the
// first) reads.
func (t *thread) reply(next string) (map[string]any, error) {
	slices.SortStableFunc(t.comments, func(a, b commentView) int { return markOf(a).compare(markOf(b)) })
	out, left, bodyLeft := map[string]any{}, slices.Clone(t.comments), t.body
	m := threadMark{at: afterAll}
	if next == "" {
		maps.Copy(out, t.about)
		out["body"], out["comments"] = t.body, t.comments
		size := jsonSize(out, 1)
		if size <= maxThreadReply {
			return out, nil
		}
		if changes, ok := out["changes"].(map[string]any); ok {
			// The files listed give way to the thread, down to a quarter
			// of the reply: github.pr.diff lists them all.
			out["changes"] = fitFiles(changes, max(maxThreadReply/4, maxThreadReply-threadNotes-(size-jsonSize(changes, 2))))
		}
		delete(out, "body")
		delete(out, "comments")
	} else {
		var err error
		if m, err = t.parseNext(next); err != nil {
			return nil, err
		}
		for _, k := range threadKept {
			if v, ok := t.about[k]; ok {
				out[k] = v
			}
		}
		n, found := slices.BinarySearchFunc(t.comments, m, func(c commentView, m threadMark) int { return markOf(c).compare(m) })
		if found && m.off > 0 {
			n++
		}
		left = left[:n]
		if m.off > 0 {
			if m.off > len(left[n-1].Body) {
				return nil, refuse("invalid_input", "next must be the next value %s returned", t.op)
			}
			left[n-1] = left[n-1].part(m.off, len(left[n-1].Body))
		}
		bodyLeft = ""
		if m.body > 0 {
			bodyLeft = t.body[m.body:]
		}
	}
	roomLeft := func() int { return maxThreadReply - threadNotes - jsonSize(out, 1) }

	// The body has the room the comments don't need, and at least half.
	if next == "" || bodyLeft != "" {
		commentsSize := 0
		for _, c := range left {
			commentsSize += jsonSize(c, 3)
		}
		start, whole := m.body, len(t.body)
		out["body"], out["body_part"] = "", partOf(whole, whole, whole)
		room := roomLeft()
		end := start + fitText(bodyLeft, room-min(room/2, commentsSize))
		out["body"], out["body_part"], m.body = t.body[start:end], partOf(start, end, whole), end
		if end == whole {
			m.body = 0
			if start == 0 {
				delete(out, "body_part")
			}
		}
	}

	// The comments, newest first until one doesn't fit. The newest is given
	// in part when it has to be, so a comment of any length can be read. One
	// is given only with some of its text, or it would be passed over unread.
	n, room := len(left), roomLeft()
	for n > 0 {
		c := left[n-1]
		mark, size := markOf(c), jsonSize(c, 3)
		if size > room {
			if n < len(left) {
				break
			}
			whole := len(t.comments[n-1].Body)
			start := whole - len(c.Body)
			bare := c
			bare.Body, bare.BodyPart = "", partOf(whole, whole, whole)
			fits := fitText(c.Body, room-jsonSize(bare, 3))
			if fits == 0 {
				break
			}
			mark.off = start + fits
			left[n-1] = t.comments[n-1].part(start, mark.off)
		}
		mark.body = m.body
		m = mark
		room -= size
		n--
		if m.off > 0 {
			break
		}
	}
	shown := left[n:]
	out["comments"], out["total_comments"] = shown, len(t.comments)

	var rest []string
	if m.body > 0 {
		rest = append(rest, "the rest of the body")
	}
	whole := n // the comments none of which has been given
	if m.off > 0 {
		rest = append(rest, fmt.Sprintf("the rest of comment %d", m.id))
		if len(shown) == 0 {
			whole--
		}
	}
	if whole == 1 {
		rest = append(rest, "1 more comment")
	} else if whole > 1 {
		rest = append(rest, fmt.Sprintf("%d more comments", whole))
	}
	has := "part of its body and no comments"
	if len(shown) > 0 {
		has = fmt.Sprintf("comments %d to %d of %d, oldest first", n+1, len(left), len(t.comments))
	}
	switch {
	case len(rest) > 0:
		out["next"] = t.next(m)
		out["note"] = fmt.Sprintf("this thread is too long for one reply, and this one has %s. Still to read: %s. Call %s again with the same input and this next to read on", has, strings.Join(rest, ", "), t.op)
	case next != "":
		out["note"] = fmt.Sprintf("this reply has %s. It is the last: nothing older is left to read", has)
	}
	return out, nil
}

// part is c with only the bytes of its body from start to end.
func (c commentView) part(start, end int) commentView {
	c.BodyPart = partOf(start, end, len(c.Body))
	c.Body = c.Body[start:end]
	return c
}

func partOf(start, end, whole int) string {
	return fmt.Sprintf("bytes %d-%d of %d", start+1, end, whole)
}

// jsonSize is what v takes of a reply, as the indented JSON an agent is
// shown, nested depth deep.
func jsonSize(v any, depth int) int {
	prefix := strings.Repeat("  ", depth)
	b, _ := json.MarshalIndent(v, prefix, "  ")
	return len(prefix) + len(b) + len(",\n")
}

// fitText is how many bytes of s, in whole characters, take at most room as
// JSON, which escapes some.
func fitText(s string, room int) int {
	for i, r := range s {
		size := utf8.RuneLen(r)
		switch {
		case r == '\n', r == '\r', r == '\t', r == '"', r == '\\':
			size = 2
		case r < ' ', r == '<', r == '>', r == '&', r == '\u2028', r == '\u2029', r == utf8.RuneError:
			size = 6
		}
		if room -= size; room < 0 {
			return i
		}
	}
	return len(s)
}
