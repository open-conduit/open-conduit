package github

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extension"
)

func testThread(body string, comments ...string) *thread {
	t := &thread{op: OpIssueView, repo: "acme/web", number: 7, body: body, admits: func(commentView) bool { return true },
		about: map[string]any{"number": 7, "title": "Header wobbles", "url": "https://github.com/acme/web/issues/7", "state": "open", "labels": []string{"bug"}}}
	for i, c := range comments {
		t.comments = append(t.comments, commentView{ID: int64(100 + i), Kind: KindIssue, Author: "alice", At: stamp(time.Unix(int64(1000+i), 0)), Body: c})
	}
	return t
}

// readPart is one reply, which must be no longer than an agent can read.
func readPart(t *testing.T, th *thread, next string) map[string]any {
	t.Helper()
	out, err := th.reply(next)
	if err != nil {
		t.Fatal(err)
	}
	shown, err := json.MarshalIndent(map[string]any{"schema": SchemaTool, "data": out}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if n, limit := len(client.PlainJSON(shown)), maxReply+100; n > limit {
		t.Fatalf("a reply of %d bytes, over %d", n, limit)
	}
	return out
}

// readAll reads a thread to its end and puts the parts together again.
func readAll(t *testing.T, th *thread) (body string, comments map[int64]string, replies int) {
	t.Helper()
	comments = map[int64]string{}
	next := ""
	for {
		out := readPart(t, th, next)
		if b, ok := out["body"].(string); ok {
			body += b
		}
		for _, c := range out["comments"].([]commentView) {
			if _, given := comments[c.ID]; given && c.BodyPart == "" {
				t.Fatalf("comment %d was given twice", c.ID)
			}
			if c.BodyPart != "" && c.Body == "" {
				t.Fatalf("comment %d was given with none of its text: %s", c.ID, c.BodyPart)
			}
			comments[c.ID] += c.Body
		}
		replies++
		next, _ = out["next"].(string)
		if next == "" {
			return body, comments, replies
		}
		if !strings.Contains(out["note"].(string), OpIssueView) {
			t.Fatalf("more to read, and the note doesn't say how: %v", out["note"])
		}
		if replies > 200 {
			t.Fatal("the thread never ends")
		}
	}
}

func TestThreadRepliesFitAndReachEveryComment(t *testing.T) {
	long := strings.Repeat("A line of <b>an answer</b> with \"quotes\" & more.\n", 1300) // GitHub takes 65,536 characters
	japanese := strings.Repeat("見出しが揺れる。", 8000)
	many := func(n int, c string) (out []string) {
		for i := range n {
			out = append(out, fmt.Sprintf("%d: %s", i, c))
		}
		return out
	}
	for name, th := range map[string]*thread{
		"many short":                    testThread("It wobbles.", many(2500, "Also here.")...),
		"many medium":                   testThread("It wobbles.", many(400, strings.Repeat("word ", 300))...),
		"a long body alone":             testThread(long),
		"all long":                      testThread(long, long, long, japanese),
		"long then short":               testThread(long, append([]string{long}, many(50, "ok")...)...),
		"newest long":                   testThread("It wobbles.", append(many(50, "ok"), japanese)...),
		"no body":                       testThread("", many(100, strings.Repeat("word ", 200))...),
		"long body, one short comment":  testThread(strings.Repeat("It wobbles. ", 3400), "LGTM, thanks!"),
		"long body, few short comments": testThread(long, "Hold on.", "Don't merge yet.", "", "OK now."),
		"short comment after the rest of a long body": testThread(long, "Don't merge yet.", long),
	} {
		t.Run(name, func(t *testing.T) {
			first := readPart(t, th, "")
			if n := len(th.comments); n > 0 {
				shown := first["comments"].([]commentView)
				if len(shown) == 0 || shown[len(shown)-1].ID != th.comments[n-1].ID {
					t.Fatalf("the first reply doesn't have the newest comment: %v", first["note"])
				}
			}
			if first["next"] == nil || first["body"] == nil || first["body"] == "" && th.body != "" {
				t.Fatalf("first reply: next %v, note %v", first["next"], first["note"])
			}
			body, comments, _ := readAll(t, th)
			if body != th.body {
				t.Fatalf("read %d bytes of a body of %d", len(body), len(th.body))
			}
			if len(comments) != len(th.comments) {
				t.Fatalf("reached %d of %d comments", len(comments), len(th.comments))
			}
			for _, c := range th.comments {
				if comments[c.ID] != c.Body {
					t.Fatalf("read %d bytes of comment %d's %d", len(comments[c.ID]), c.ID, len(c.Body))
				}
			}
		})
	}
}

// Whatever a body and a short comment leave of a reply between them, neither
// loses any of its text.
func TestThreadKeepsAShortCommentBesideALongBody(t *testing.T) {
	for size := 33000; size < 37500; size += 53 {
		for _, n := range []int{1, 13, 45, 60, 300} {
			for _, given := range [][]string{{strings.Repeat("c", n)}, {"First.", strings.Repeat("c", n)}} {
				th := testThread(strings.Repeat("b", size), given...)
				body, comments, _ := readAll(t, th)
				if body != th.body || len(comments) != len(given) {
					t.Fatalf("a body of %d and a comment of %d: read %d and %d comments", size, n, len(body), len(comments))
				}
				for i, c := range given {
					if comments[int64(100+i)] != c {
						t.Fatalf("a body of %d: read %q of comment %q", size, comments[int64(100+i)], c)
					}
				}
			}
		}
	}
}

// A thread that fits one reply is given as it always was: whole, with
// nothing about parts.
func TestShortThreadComesWhole(t *testing.T) {
	th := testThread("It wobbles.", "Also on mobile.", "And in Safari.")
	out := readPart(t, th, "")
	var keys []string
	for k := range out {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if want := []string{"body", "comments", "labels", "number", "state", "title", "url"}; !slices.Equal(keys, want) {
		t.Fatalf("keys %v, want %v", keys, want)
	}
	if c := out["comments"].([]commentView); out["body"] != "It wobbles." || len(c) != 2 || c[0].Body != "Also on mobile." || c[1].BodyPart != "" {
		t.Fatalf("reply: %v", out)
	}
}

// Reading on carries on from the same comment whatever is added or deleted
// meanwhile, and refuses to carry on in text that was edited, or in another
// thread.
func TestThreadChangesWhileRead(t *testing.T) {
	word := strings.Repeat("word ", 300)
	var bodies []string
	for i := range 60 {
		bodies = append(bodies, fmt.Sprintf("%d: %s", i, word))
	}
	th := testThread("It wobbles.", bodies...)
	first := readPart(t, th, "")
	next, oldest := first["next"].(string), first["comments"].([]commentView)[0].ID
	th.comments = slices.DeleteFunc(th.comments, func(c commentView) bool { return c.ID == oldest || c.ID == oldest-1 })
	th.comments = append(th.comments, commentView{ID: 900, Kind: KindIssue, At: stamp(time.Unix(9000, 0)), Body: "New."})
	second := readPart(t, th, next)["comments"].([]commentView)
	if got := second[len(second)-1].ID; got != oldest-2 {
		t.Fatalf("read on at comment %d, want %d", got, oldest-2)
	}

	refused := func(th *thread, next, code string) {
		t.Helper()
		_, err := th.reply(next)
		var op *extension.OperationError
		if !errors.As(err, &op) || op.Code != code {
			t.Fatalf("reading on from %q: %v, want %s", next, err, code)
		}
	}
	other := testThread("It wobbles.", bodies...)
	other.number = 8
	refused(other, next, "thread_changed")
	for _, bad := range []string{"2", "a/b/c/d/e/f", next + "/1", strings.Replace(next, "/0/", "/-1/", 1)} {
		refused(th, bad, "invalid_input")
	}

	long := strings.Repeat("A long line of it.\n", 3000)
	th = testThread(long, "ok", long)
	next = readPart(t, th, "")["next"].(string)
	th.body = "Edited. " + th.body
	refused(th, next, "thread_changed")
	th.body = long
	th.comments[1].Body = "Edited. " + th.comments[1].Body
	refused(th, next, "thread_changed")
	th.comments = th.comments[:1]
	refused(th, next, "thread_changed")
}

// A PR's list of files gives way to its thread, and says so.
func TestThreadShortensTheFilesListed(t *testing.T) {
	var files []diffFile
	for i := range maxViewFiles {
		files = append(files, diffFile{Path: fmt.Sprintf("%s/%d.go", strings.Repeat("long/", 40), i), Status: "modified", Additions: 1})
	}
	changes := map[string]any{"total": len(files), "files": files, "read": "call " + OpPRDiff}
	th := testThread("It wobbles.", "Also on mobile.", strings.Repeat("word ", 5000))
	th.about["changes"] = changes
	out := readPart(t, th, "")
	got := out["changes"].(map[string]any)
	if n := len(got["files"].([]diffFile)); n == 0 || n >= len(files) || got["total"] != len(files) || got["note"] != someFiles(n) {
		t.Fatalf("%d files, total %v, note %v", n, got["total"], got["note"])
	}
	if len(changes["files"].([]diffFile)) != len(files) {
		t.Fatal("the listing itself was cut")
	}
	if c := out["comments"].([]commentView); len(c) == 0 || c[len(c)-1].ID != 101 {
		t.Fatalf("comments: %v", out["note"])
	}
	th.comments = th.comments[:1]
	if n := len(readPart(t, th, "")["changes"].(map[string]any)["files"].([]diffFile)); n < len(files)/2 {
		t.Fatalf("a short thread leaves room for only %d files", n)
	}
}
