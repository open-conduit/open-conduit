package web

import (
	"slices"
	"strings"
	"testing"

	"golang.org/x/net/html"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extension"
)

// toolUsed is a transcript's line for a call of a tool with one input, and
// toolReturned the line for its result.
func toolUsed(id, name, key, value string) string {
	return `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + id + `","name":"` + name + `","input":{"` + key + `":"` + value + `"}}]}}`
}

func toolReturned(id string) string {
	return `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"` + id + `","content":"ok"}]}}`
}

// unopened is the text a page shows with nothing on it opened: of each closed
// <details>, only the summary.
func unopened(t *testing.T, page string) string {
	t.Helper()
	doc, err := html.Parse(strings.NewReader(page))
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.TextNode {
			b.WriteString(n.Data + " ")
		}
		closed := n.Data == "details" && !slices.ContainsFunc(n.Attr, func(a html.Attribute) bool { return a.Key == "open" })
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if !closed || c.Data == "summary" {
				walk(c)
			}
		}
	}
	walk(doc)
	return strings.Join(strings.Fields(b.String()), " ")
}

// TestLiveActivityShowsTheCallThatIsRunning: however many calls a running turn
// has made in a row, the page says what it is doing without anything being
// opened (#1948). Once the turn has ended, they fold together.
func TestLiveActivityShowsTheCallThatIsRunning(t *testing.T) {
	f, s, h := setup(t)
	bash := func(id string) string { return toolUsed(id, "Bash", "command", "sleep 12; echo "+id) }
	calls := []string{bash("a"), toolReturned("a"), bash("b"), toolReturned("b"), bash("c"), toolReturned("c"), bash("d")}
	live := func(lines ...string) string {
		f.live["exe_3"] = client.LiveRun{RunID: "exe_3", Outputs: []client.LiveOutput{{Name: "conversation", MediaType: extension.ConversationMediaType, Content: strings.Join(lines, "\n")}}}
		return unopened(t, activityAt(t, h, s, "/run/activity?run=exe_3").HTML)
	}
	for _, c := range []struct {
		name  string
		lines []string
		want  string
	}{
		{"the last call is running", calls, "▸ 3 tool calls Bash ×3 ▸ Bash sleep 12; echo d running Running"},
		{"between calls", append(slices.Clone(calls), toolReturned("d")), "▸ 3 tool calls Bash ×3 ▸ Bash sleep 12; echo d Running"},
		{"the next call", append(slices.Clone(calls), toolReturned("d"), toolUsed("e", "Read", "file_path", "a.go")), "▸ 4 tool calls Bash ×4 ▸ Read a.go running Running"},
		{"too few to fold", calls[:5], "▸ Bash sleep 12; echo a ▸ Bash sleep 12; echo b ▸ Bash sleep 12; echo c running Running"},
		// The first of several made at once is the slowest.
		{"calls at the same time", []string{bash("a"), bash("b"), bash("c"), bash("d"), bash("e"), toolReturned("b"), toolReturned("c"), toolReturned("d"), toolReturned("e")},
			"▸ 3 tool calls Bash ×3 ▸ Bash sleep 12; echo a running ▸ Bash sleep 12; echo e Running"},
		// What came after the calls is in view itself.
		{"the agent has gone on", append(slices.Clone(calls), toolReturned("d"), toolUsed("w", "mcp__open-conduit__wait", "reason", "x")), "▸ 4 tool calls Bash ×4 · wait x running Running"},
	} {
		if got := live(c.lines...); !strings.HasPrefix(got, c.want) {
			t.Errorf("%s:\n%s\nwant\n%s", c.name, got, c.want)
		}
	}

	f.runs[1].Artifacts = []client.Artifact{{ID: "art_said", MediaType: extension.ConversationMediaType, Size: 1}}
	f.content["art_said"] = strings.Join(append(calls, toolReturned("d")), "\n")
	if got := unopened(t, activityAt(t, h, s, "/run/activity?run=exe_2").HTML); got != "▸ 4 tool calls Bash ×4" {
		t.Errorf("an ended turn shows %q", got)
	}
}

// TestLiveGroupKeepsItsKey: a group is the same one while the call that names
// it is still running below it, so a redraw keeps it open.
func TestLiveGroupKeepsItsKey(t *testing.T) {
	lines := []string{toolUsed("a", "Bash", "command", "ls")}
	for _, id := range []string{"b", "c", "d", "e"} {
		lines = append(lines, toolUsed(id, "Bash", "command", "ls"), toolReturned(id))
	}
	for _, more := range []string{"", toolReturned("a")} {
		ch := buildChat(parseConversation(strings.Join(append(slices.Clone(lines), more), "\n"), 0, ""), client.Run{}, true)
		if b := ch.Blocks[0]; b.Kind != "tools" || b.Key != "group-a" {
			t.Errorf("group %q is a %s block", b.Key, b.Kind)
		}
	}
}
