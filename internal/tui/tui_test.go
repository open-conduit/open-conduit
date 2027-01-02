package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/charmbracelet/x/ansi"

	"github.com/open-conduit/open-conduit/client"
)

type fakeSource struct {
	runs    []client.Run
	queries []url.Values
	content string
	// contents, when set, is each artifact's content by ID.
	contents map[string]string
	// live is a running run's output; nil answers not_live.
	live *client.LiveRun
	fail error
}

func (f *fakeSource) Runs(_ context.Context, q url.Values) (client.Page[client.Run], error) {
	f.queries = append(f.queries, q)
	if f.fail != nil {
		return client.Page[client.Run]{}, f.fail
	}
	var out []client.Run
	for _, r := range f.runs {
		if (q.Get("state") == "" || r.State == q.Get("state")) && (q.Get("work_id") == "" || r.WorkID == q.Get("work_id")) {
			out = append(out, r)
		}
	}
	return client.Page[client.Run]{Items: out}, nil
}
func (f *fakeSource) Run(_ context.Context, id string) (client.Run, error) {
	for _, r := range f.runs {
		if r.ID == id {
			return r, nil
		}
	}
	return client.Run{}, errors.New("not found")
}
func (f *fakeSource) ArtifactContent(_ context.Context, id, byteRange string, w io.Writer) error {
	content := f.content
	if c, ok := f.contents[id]; ok {
		content = c
	}
	_, err := io.WriteString(w, content)
	return err
}
func (f *fakeSource) RunLive(_ context.Context, id string, tail int64) (client.LiveRun, error) {
	if f.live == nil {
		return client.LiveRun{}, &client.Error{Status: 409, Code: "not_live"}
	}
	return *f.live, nil
}

func run(id, state, kind string, attempt uint32, created string) client.Run {
	return client.Run{Execution: client.Execution{ID: id, WorkID: "w-" + kind, State: state, Attempt: attempt, ExecutorBinding: "b", CreatedAt: created, Artifacts: []client.Artifact{{ID: "art-" + id, MediaType: "text/plain", Size: 10}}, Outcome: &client.Outcome{Kind: state}}, WorkKind: kind, Executor: "x", Trigger: &client.Trigger{Type: "t." + kind}, Retention: client.Retention{State: "retained"}}
}

func exec(t *testing.T, m tea.Model, cmd tea.Cmd) tea.Model {
	t.Helper()
	if cmd == nil {
		t.Fatal("expected a command")
	}
	m, _ = m.Update(cmd())
	return m
}

func TestModelFilterDetailLogAndErrors(t *testing.T) {
	src := &fakeSource{runs: []client.Run{run("r1", "failed", "job", 1, "1"), run("r2", "completed", "job", 2, "2"), run("r3", "running", "chat", 1, "3")}}
	for i := 0; i < 100; i++ {
		src.content += fmt.Sprintf("line %d\n", i)
	}
	var m tea.Model = New(src, time.Hour)
	m, _ = m.Update(tea.WindowSizeMsg{Width: 140, Height: 20})
	m = exec(t, m, m.(Model).fetch())
	view := m.View().Content
	if !strings.Contains(view, "3 turn(s)") || strings.Index(view, "t.chat") > strings.Index(view, "t.job") {
		t.Fatalf("newest first list:\n%s", view)
	}
	// f cycles to the running filter and refetches with it.
	m, cmd := m.Update(tea.KeyPressMsg{Code: 'f', Text: "f"})
	m = exec(t, m, cmd)
	if q := src.queries[len(src.queries)-1]; q.Get("state") != "running" || !strings.Contains(m.View().Content, "1 turn(s)") {
		t.Fatalf("filter query %v", q)
	}
	for range Filters[1:] {
		m, cmd = m.Update(tea.KeyPressMsg{Code: 'f', Text: "f"})
		m = exec(t, m, cmd)
	}
	// Detail lists every attempt of the Work through the same row renderer.
	m, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m, cmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = exec(t, m, cmd)
	if view = m.View().Content; !strings.Contains(view, "Run r2") || strings.Count(view, "t.job") < 3 {
		t.Fatalf("detail:\n%s", view)
	}
	// The log opens at its tail and scrolls.
	m, cmd = m.Update(tea.KeyPressMsg{Code: 'l', Text: "l"})
	m = exec(t, m, cmd)
	if view = m.View().Content; !strings.Contains(view, "line 99") || strings.Contains(view, "line 10\n") {
		t.Fatalf("log tail:\n%s", view)
	}
	m, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyPgUp})
	if !strings.Contains(m.View().Content, "line 70") {
		t.Fatalf("scroll:\n%s", m.View().Content)
	}
	m, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	if !strings.Contains(m.View().Content, "Run r2") {
		t.Fatal("esc from log returns to detail")
	}
	src.fail = errors.New("management unavailable")
	m, cmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	m = exec(t, m, cmd)
	if !strings.Contains(m.View().Content, "error: management unavailable") {
		t.Fatalf("error not shown:\n%s", m.View().Content)
	}
	if _, cmd = m.Update(tea.KeyPressMsg{Code: 'q', Text: "q"}); cmd == nil {
		t.Fatal("q must quit")
	}
}

func TestExpiredLogIsReportedNotFetched(t *testing.T) {
	r := run("r1", "failed", "job", 1, "1")
	r.Retention.State = "expired"
	src := &fakeSource{runs: []client.Run{r}, content: "must not be read"}
	var m tea.Model = New(src, time.Hour)
	m = exec(t, m, m.(Model).fetch())
	m, cmd := m.Update(tea.KeyPressMsg{Code: 'l', Text: "l"})
	m = exec(t, m, cmd)
	if !strings.Contains(m.View().Content, "expired under the retention policy") {
		t.Fatalf("expired log:\n%s", m.View().Content)
	}
}

// TestJobAndTurnShareTheView checks the one run view (05-02): a shell job run
// and an agent turn are listed by the same rows, and a job's detail shows its
// trigger, outcome, workspace and log through the same renderer as the turn's
// usage.
func TestJobAndTurnShareTheView(t *testing.T) {
	job := run("job-1", "failed", "schedule.job", 1, "1")
	job.Executor, job.ExecutorBinding = "shell", "post-reels"
	job.Trigger = &client.Trigger{ID: "t1", Type: "schedule.event", Source: "schedule/demo"}
	job.Outcome = &client.Outcome{Kind: "failed", Summary: "exit status 1"}
	job.Workspace = &client.RunWorkspace{Kind: "workspace", Ref: "fresh-1", Dir: "/tmp/ws/fresh-1", Summary: "fresh worktree at origin/main 1a2b3c4"}
	turn := run("turn-1", "completed", "github.issue", 1, "2")
	turn.Executor, turn.ExecutorBinding = "claude-code", "agent"
	cost, in := 0.0123, uint64(42)
	turn.Usage = &client.Usage{Cost: &cost, Currency: "USD", InputTokens: &in}
	src := &fakeSource{runs: []client.Run{job, turn}, content: "posting 2 reels\nfailed: 401\n"}
	var m tea.Model = New(src, time.Hour)
	m, _ = m.Update(tea.WindowSizeMsg{Width: 160, Height: 30})
	m = exec(t, m, m.(Model).fetch())
	view := m.View().Content
	for _, want := range []string{"shell", "claude-code", "schedule.job", "github.issue", "schedule.event"} {
		if !strings.Contains(view, want) {
			t.Fatalf("list lacks %q:\n%s", want, view)
		}
	}
	// The newest (the turn) is first; the job's detail is one row down.
	m, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = exec(t, m, cmd)
	view = m.View().Content
	for _, want := range []string{"Run job-1", "schedule.event from schedule/demo", "failed: exit status 1", "workspace", "/tmp/ws/fresh-1 (fresh worktree at origin/main 1a2b3c4)"} {
		if !strings.Contains(view, want) {
			t.Fatalf("job detail lacks %q:\n%s", want, view)
		}
	}
	m, cmd = m.Update(tea.KeyPressMsg{Code: 'l', Text: "l"})
	m = exec(t, m, cmd)
	if !strings.Contains(m.View().Content, "failed: 401") {
		t.Fatalf("job log:\n%s", m.View().Content)
	}
	m, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	m, cmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	m = exec(t, m, cmd)
	m, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	m, cmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = exec(t, m, cmd)
	if view = m.View().Content; !strings.Contains(view, "Run turn-1") || !strings.Contains(view, "cost 0.0123 USD") || strings.Contains(view, "workspace") {
		t.Fatalf("turn detail:\n%s", view)
	}
}

// A running turn's log follows its live output, t steps to its transcript,
// and once it ends the view settles on its artifacts.
func TestRunningRunLogFollows(t *testing.T) {
	r := run("r1", "running", "github.issue", 1, "1")
	r.Artifacts = nil
	src := &fakeSource{runs: []client.Run{r}}
	setLive := func(activity string) {
		src.live = &client.LiveRun{RunID: "r1", Outputs: []client.LiveOutput{
			{Name: "activity", MediaType: "text/plain; charset=utf-8", Content: activity},
			{Name: "transcript", MediaType: "application/x-ndjson", Content: `{"type":"system"}`},
			{Name: "stderr", MediaType: "text/plain; charset=utf-8"},
		}}
	}
	setLive("session started\nassistant: reading the issue\n")
	var m tea.Model = New(src, time.Hour)
	m = exec(t, m, m.(Model).fetch())
	if !strings.Contains(m.View().Content, "t transcript") {
		t.Fatalf("list footer lacks t:\n%s", m.View().Content)
	}
	m, cmd := press(m, "l")
	m = exec(t, m, cmd)
	if v := m.View().Content; !strings.Contains(v, "assistant: reading the issue") || !strings.Contains(v, "following") {
		t.Fatalf("live log:\n%s", v)
	}
	// A tick refetches while the view follows.
	if _, cmd = m.Update(tickMsg{}); cmd == nil {
		t.Fatal("a tick must refetch a followed log")
	}
	setLive("session started\nassistant: reading the issue\n  tool Bash ls\n")
	m = exec(t, m, m.(Model).refreshLog())
	if !strings.Contains(m.View().Content, "tool Bash ls") {
		t.Fatalf("followed log:\n%s", m.View().Content)
	}
	m, cmd = press(m, "t")
	m = exec(t, m, cmd)
	if v := m.View().Content; !strings.Contains(v, `{"type":"system"}`) || !strings.Contains(v, "r1 transcript") {
		t.Fatalf("live transcript:\n%s", v)
	}
	// The turn ends: the view settles on the published transcript.
	src.live = nil
	src.runs[0].State = "completed"
	src.runs[0].Artifacts = []client.Artifact{{ID: "act", MediaType: "text/plain; charset=utf-8", Size: 5}, {ID: "tr", MediaType: "application/x-ndjson", Size: 5}}
	src.contents = map[string]string{"act": "final activity", "tr": "final transcript"}
	m = exec(t, m, m.(Model).refreshLog())
	if v := m.View().Content; !strings.Contains(v, "final transcript") || strings.Contains(v, "following") {
		t.Fatalf("ended log:\n%s", v)
	}
	if _, cmd = m.Update(tickMsg{}); cmd == nil {
		t.Fatal("tick keeps ticking")
	}
	if m.(Model).live {
		t.Fatal("an ended run is not followed")
	}
}

// t from a run's detail opens its transcript; a run without one says so.
func TestTranscriptKey(t *testing.T) {
	turn := run("turn-1", "completed", "github.issue", 1, "2")
	turn.Artifacts = []client.Artifact{{ID: "act", MediaType: "text/plain; charset=utf-8", Size: 5}, {ID: "tr", MediaType: "application/x-ndjson", Size: 5}, {ID: "err", MediaType: "text/plain; charset=utf-8", Size: 5}}
	job := run("job-1", "failed", "schedule.job", 1, "1")
	src := &fakeSource{runs: []client.Run{turn, job}, contents: map[string]string{"act": "activity", "tr": "transcript lines", "err": "stderr"}}
	var m tea.Model = New(src, time.Hour)
	m = exec(t, m, m.(Model).fetch())
	m, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = exec(t, m, cmd)
	if !strings.Contains(m.View().Content, "t transcript") {
		t.Fatalf("detail footer lacks t:\n%s", m.View().Content)
	}
	m, cmd = press(m, "t")
	m = exec(t, m, cmd)
	if !strings.Contains(m.View().Content, "transcript lines") {
		t.Fatalf("transcript:\n%s", m.View().Content)
	}
	// t in the log view steps on to stderr, then wraps to the activity.
	m, cmd = press(m, "t")
	m = exec(t, m, cmd)
	if !strings.Contains(m.View().Content, "stderr") {
		t.Fatalf("next output:\n%s", m.View().Content)
	}
	m, cmd = press(m, "t")
	m = exec(t, m, cmd)
	if !strings.Contains(m.View().Content, "activity") {
		t.Fatalf("wrapped output:\n%s", m.View().Content)
	}
	m, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	m, cmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	m = exec(t, m, cmd)
	m, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m, cmd = press(m, "t")
	m = exec(t, m, cmd)
	if !strings.Contains(m.View().Content, "run has no transcript") {
		t.Fatalf("job transcript:\n%s", m.View().Content)
	}
}

// A log's own escape sequences aren't sent to the terminal, nor a panel's.
func TestShownTextIsPlain(t *testing.T) {
	src := &fakeSource{runs: []client.Run{run("r1", "completed", "job", 1, "1")}, content: "one\x1b]52;c;cHduZWQ=\x07\x1b[2J two\n"}
	var m tea.Model = New(src, time.Hour)
	m = exec(t, m, m.(Model).fetch())
	m, cmd := m.Update(tea.KeyPressMsg{Code: 'l', Text: "l"})
	m = exec(t, m, cmd)
	if view := m.View().Content; !strings.Contains(view, "one two") || strings.Contains(view, "\x1b]52") || strings.Contains(view, "\x1b[2J") {
		t.Fatalf("log: %q", view)
	}
	panel := PanelText([]client.Panel{{Title: "T\x1b[2J", Sections: []client.PanelSection{{Text: "a\x1b]0;x\x07b", Table: &client.PanelTable{Columns: []string{"c"}, Rows: [][]string{{"\x1b[2Jv"}}}}}}}, nil)
	if strings.Contains(panel, "\x1b[2J") || strings.Contains(panel, "\x1b]0") || !strings.Contains(panel, "ab") {
		t.Fatalf("panel: %q", panel)
	}
	said := PanelText([]client.Panel{{Sections: []client.PanelSection{{Messages: []client.PanelMessage{{From: "note", Author: "ada", Label: "Changes", Text: "Approved c1"}, {From: "operator", Own: true, Text: "hi"}}}}}}, nil)
	if !strings.Contains(said, "Changes · ada") || !strings.Contains(said, "You") {
		t.Fatalf("who said it: %q", said)
	}
}

// answered is a finished turn that ended with data, on a Work of its own.
func answered(id, data string) client.Run {
	r := run(id, "completed", id, 1, "1")
	r.Outcome.Summary, r.Outcome.Data = "Counted the bees", &client.Payload{Schema: "core.turn.v1", Data: []byte(data)}
	return r
}

// openDetail opens the detail of a source's only run on a screen of a size.
func openDetail(t *testing.T, src Source, width, height int) tea.Model {
	t.Helper()
	var m tea.Model = New(src, time.Hour)
	m, _ = m.Update(tea.WindowSizeMsg{Width: width, Height: height})
	m = exec(t, m, m.(Model).fetch())
	m, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	return drain(t, m, cmd)
}

// A run's detail shows what the agent handed back, chosen as `open-conduit
// try` chooses it, and says nothing of an answer when there is none.
func TestDetailShowsTheAnswer(t *testing.T) {
	for name, c := range map[string]struct{ data, want, not string }{
		"a result":              {`{"result":"Two bees.\n\nBoth asleep."}`, "\n  Two bees.\n  \n  Both asleep.\n", "How I counted"},
		"a result and a report": {`{"result":"Two bees.","report":"How I counted."}`, "\n  Two bees.\n", "How I counted"},
		"a report":              {`{"report":"How I counted."}`, "\n  How I counted.\n", "Two bees"},
		"an object":             {`{"result":{"bees":2}}`, "\n  {\n    \"bees\": 2\n  }\n", "How I counted"},
		"escapes":               {`{"result":"Two\u001b[2J bees."}`, "\n  Two bees.\n", "\x1b[2J"},
		"neither":               {`{"status":"done"}`, "Run r1", "Answer"},
	} {
		view := openDetail(t, &fakeSource{runs: []client.Run{answered("r1", c.data)}}, 100, 60).View().Content
		if !strings.Contains(view, c.want) || strings.Contains(view, c.not) || strings.Contains(view, "Answer") != (name != "neither") {
			t.Errorf("%s:\n%s", name, view)
		}
	}
}

// An answer longer and wider than the terminal opens at its start, whatever
// is above it, and scrolls to its end with no word cut off.
func TestLongAnswerIsReadInFull(t *testing.T) {
	const width, height = 60, 16
	var words, paragraphs []string
	for i := range 400 {
		words = append(words, fmt.Sprintf("word%d", i))
		if i%80 == 79 {
			paragraphs = append(paragraphs, strings.Join(words[i-79:], " "))
		}
	}
	data := fmt.Sprintf(`{"result":%q}`, strings.Join(paragraphs, "\n"))
	src := &controlSource{fakeSource: fakeSource{runs: []client.Run{answered("r1", data)}}, work: client.Work{ID: "w-r1", State: "completed"},
		workActions: []client.Action{{Provider: "p", ID: "again", Label: "Ask again"}}}
	m := openDetail(t, src, width, height)
	screenOf := func() []string {
		lines := strings.Split(m.View().Content, "\n")
		if len(lines) != height || !strings.Contains(lines[height-1], "esc back") || !strings.Contains(lines[height-3], "1 Ask again") {
			t.Fatalf("%d lines, without the keys and actions under them:\n%s", len(lines), m.View().Content)
		}
		return lines
	}
	first := screenOf()
	if ansi.Strip(first[0]) != "Answer" || !strings.HasPrefix(first[1], "  word0 word1 ") || !strings.Contains(m.View().Content, "more line(s) below") {
		t.Fatalf("opens at:\n%s", m.View().Content)
	}
	var seen []string
	for range 200 {
		line := screenOf()[1]
		if w := ansi.StringWidth(line); w > width {
			t.Fatalf("a line of %d cells: %q", w, line)
		}
		if !strings.Contains(m.View().Content, "more line(s) below") {
			break
		}
		seen = append(seen, strings.Fields(line)...)
		m, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	}
	// The last screen holds the rest, above the blank line's hint.
	for _, line := range screenOf()[1 : height-4] {
		seen = append(seen, strings.Fields(line)...)
	}
	if strings.Join(seen, " ") != strings.Join(words, " ") {
		t.Fatalf("read %d words of %d: %q", len(seen), len(words), seen)
	}
	// It goes no further than its ends, so one key back moves it.
	last := m.View().Content
	m, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyPgDown})
	if m.View().Content != last {
		t.Fatalf("scrolled past the end:\n%s", m.View().Content)
	}
	m, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	if m.View().Content == last {
		t.Fatal("up from the end did not move")
	}
	for range 100 {
		m, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyPgUp})
	}
	if !strings.HasPrefix(m.View().Content, "Run r1\n") {
		t.Fatalf("top:\n%s", m.View().Content)
	}
	// Opened again, it is back at the answer.
	m, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	m = drain(t, m, cmd)
	m, cmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = drain(t, m, cmd)
	if got := screenOf(); got[1] != first[1] {
		t.Fatalf("reopened at:\n%s", m.View().Content)
	}
}
