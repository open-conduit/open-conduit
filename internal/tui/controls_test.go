package tui

import (
	"context"
	"errors"
	"io"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/open-conduit/open-conduit/client"
)

// controlSource adds operator controls to the history fake and records
// every call with the revision it used.
type controlSource struct {
	fakeSource
	work         client.Work
	waits        []client.Wait
	calls        []string
	retryReasons []string
	scopeActions map[string][]client.Action
	workActions  []client.Action
	panels       []client.Panel
	events       []client.Event
}

func (c *controlSource) Work(context.Context, string) (client.Work, error) { return c.work, nil }
func (c *controlSource) Waits(context.Context, url.Values) (client.Page[client.Wait], error) {
	return client.Page[client.Wait]{Items: c.waits}, nil
}
func (c *controlSource) rec(op, id, rev string) (client.ControlResult, error) {
	c.calls = append(c.calls, op+" "+id+" "+rev)
	return client.ControlResult{EventID: "manual/" + op}, nil
}
func (c *controlSource) CancelExecution(_ context.Context, id, rev, _, _ string) (client.ControlResult, error) {
	return c.rec("cancel-execution", id, rev)
}
func (c *controlSource) CancelWork(_ context.Context, id, rev, _, _ string) (client.ControlResult, error) {
	return c.rec("cancel-work", id, rev)
}
func (c *controlSource) RetryWork(_ context.Context, id, rev, reason, _ string) (client.ControlResult, error) {
	c.retryReasons = append(c.retryReasons, reason)
	return c.rec("retry", id, rev)
}
func (c *controlSource) HoldWork(_ context.Context, id, rev, reason, _ string) (client.ControlResult, error) {
	c.work.Hold = &client.Hold{EventID: "h", Reason: reason}
	return c.rec("hold", id, rev)
}
func (c *controlSource) InterruptWork(_ context.Context, id, rev, _, _ string) (client.ControlResult, error) {
	return c.rec("interrupt", id, rev)
}
func (c *controlSource) ReleaseWork(_ context.Context, id, rev, _, _ string) (client.ControlResult, error) {
	c.work.Hold = nil
	return c.rec("release", id, rev)
}
func (c *controlSource) EventsWithRoutes(context.Context, url.Values) (client.Page[client.Event], error) {
	return client.Page[client.Event]{Items: c.events}, nil
}
func (c *controlSource) SkipEvent(_ context.Context, id, _, _ string) (client.ControlResult, error) {
	return c.rec("skip-event", id, "")
}
func (c *controlSource) RerouteEvent(_ context.Context, id, _, _ string) (client.ControlResult, error) {
	res, err := c.rec("reroute-event", id, "")
	res.RoutedEventID = id
	return res, err
}
func (c *controlSource) Scopes(context.Context, url.Values) (client.Page[client.Scope], error) {
	var out client.Page[client.Scope]
	for id := range c.scopeActions {
		out.Items = append(out.Items, client.Scope{ID: id})
	}
	return out, nil
}
func (c *controlSource) Actions(_ context.Context, t client.ActionTarget) ([]client.Action, error) {
	if t.WorkID != "" {
		return c.workActions, nil
	}
	return c.scopeActions[t.ScopeID], nil
}

func (c *controlSource) Panels(_ context.Context, t client.ActionTarget) ([]client.Panel, error) {
	if t.WorkID == "" {
		return nil, nil
	}
	return c.panels, nil
}

// InvokeAction records the call; input "refuse" is refused like a provider.
func (c *controlSource) InvokeAction(_ context.Context, t client.ActionTarget, provider, id, input, _ string) (client.ActionResult, error) {
	c.calls = append(c.calls, "action "+t.ScopeID+t.WorkID+" "+provider+" "+id+" "+input)
	if input == "refuse" {
		return client.ActionResult{}, &client.Error{Status: 422, Code: "not_allowed", Message: "you are not the one asked"}
	}
	return client.ActionResult{Event: client.Event{ID: "action/" + id}, Message: id + " done"}, nil
}
func (c *controlSource) AttachCommand(id string) tea.ExecCommand { return &fakeAttach{c: c, id: id} }

type fakeAttach struct {
	c  *controlSource
	id string
}

// refusingSource refuses an execution cancel, and every read of a Work while
// workErr is set.
type refusingSource struct {
	controlSource
	workErr error
}

func (r *refusingSource) CancelExecution(context.Context, string, string, string, string) (client.ControlResult, error) {
	return client.ControlResult{}, errors.New("refused: already ended")
}

func (r *refusingSource) Work(ctx context.Context, id string) (client.Work, error) {
	if r.workErr != nil {
		return client.Work{}, r.workErr
	}
	return r.controlSource.Work(ctx, id)
}

func (f *fakeAttach) Run() error          { f.c.calls = append(f.c.calls, "attach "+f.id); return nil }
func (f *fakeAttach) SetStdin(io.Reader)  {}
func (f *fakeAttach) SetStdout(io.Writer) {}
func (f *fakeAttach) SetStderr(io.Writer) {}

func press(m tea.Model, keys string) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	for _, k := range keys {
		m, cmd = m.Update(tea.KeyPressMsg{Code: k, Text: string(k)})
	}
	return m, cmd
}

// drain runs a command and its batches, feeding every message back.
func drain(t *testing.T, m tea.Model, cmd tea.Cmd) tea.Model {
	t.Helper()
	if cmd == nil {
		return m
	}
	msg := cmd()
	if batch, ok := msg.(tea.BatchMsg); ok {
		for _, c := range batch {
			m = drain(t, m, c)
		}
		return m
	}
	m, _ = m.Update(msg)
	return m
}

// settle is drain that also runs the commands the messages lead to, for a
// control that first reads the Work and then acts.
func settle(t *testing.T, m tea.Model, cmd tea.Cmd) tea.Model {
	t.Helper()
	for depth := 0; cmd != nil && depth < 5; depth++ {
		msg := cmd()
		if _, ok := msg.(tea.BatchMsg); ok {
			return drain(t, m, cmd)
		}
		m, cmd = m.Update(msg)
	}
	return m
}

func TestOperatorControls(t *testing.T) {
	live := run("r1", "running", "github.issue", 1, "1")
	live.Revision = "4"
	src := &controlSource{fakeSource: fakeSource{runs: []client.Run{live}}, work: client.Work{ID: "w-github.issue", State: "running", Revision: "9",
		CorrelationKeys: []client.Key{{Source: "github/github.com/o/r", ExternalID: "issue/12"}},
		Annotations:     []client.Annotation{{Source: "github/eng/r", Name: "url", Value: "https://github.com/o/r/issues/12"}}},
		waits:        []client.Wait{{ID: "wait-1", State: "active", Match: client.Match{Types: []string{"github.pull_request.merged"}}}},
		scopeActions: map[string][]client.Action{"eng": {{Provider: "github/eng/r", ID: "claim", Label: "Claim an issue by hand", Prompt: "issue number"}}},
		workActions:  []client.Action{{Provider: "human", ID: "approve", Label: "Approve"}, {Provider: "human", ID: "answer", Label: "Answer the question", Prompt: "answer"}},
		panels: []client.Panel{{Provider: "human", ID: "question", Title: "The agent asks", Sections: []client.PanelSection{
			{Text: "Ship tonight?\nThe migration is ready."},
			{Title: "Options", Table: &client.PanelTable{Columns: []string{"#", "Option"}, Rows: [][]string{{"1", "yes"}, {"10", "not yet"}}}},
			{Fields: []client.PanelField{{Name: "for", Value: "operator"}}, Links: []client.PanelLink{{Label: "Thread", URL: "https://example.com/t"}}, Actions: []client.Action{{Provider: "human", ID: "answer", Label: "Answer the question", Prompt: "answer"}}},
		}}}}
	var m tea.Model = New(src, time.Hour)
	m, _ = m.Update(tea.WindowSizeMsg{Width: 200, Height: 60})
	m = drain(t, m, m.(Model).fetch())
	if !strings.Contains(m.View().Content, "c scope actions") {
		t.Fatalf("control keys not offered:\n%s", m.View().Content)
	}
	// x asks before cancelling the live attempt at its revision.
	m, _ = press(m, "x")
	if !strings.Contains(m.View().Content, "cancel execution r1? y/n") {
		t.Fatalf("no confirmation:\n%s", m.View().Content)
	}
	m, cmd := press(m, "n")
	if cmd != nil || len(src.calls) != 0 {
		t.Fatal("declined cancel ran")
	}
	m, _ = press(m, "x")
	m, cmd = press(m, "y")
	m = drain(t, m, cmd)
	if len(src.calls) != 1 || src.calls[0] != "cancel-execution r1 4" || !strings.Contains(m.View().Content, "accepted (event manual/cancel-execution)") {
		t.Fatalf("cancel: %v\n%s", src.calls, m.View().Content)
	}
	// R asks before retrying, since a retry starts a new turn.
	m, cmd = press(m, "R")
	if cmd != nil || len(src.calls) != 1 || !strings.Contains(m.View().Content, "run or retry work w-github.issue (starts a new turn)? y/n") {
		t.Fatalf("R did not ask: %v\n%s", src.calls, m.View().Content)
	}
	m, _ = press(m, "n")
	if len(src.calls) != 1 {
		t.Fatal("declined retry ran")
	}
	m, _ = press(m, "R")
	m, cmd = press(m, "y")
	m = drain(t, m, cmd)
	// The agent reads a retry's reason, so none is made up for it (#1725).
	if len(src.retryReasons) != 1 || src.retryReasons[0] != "" {
		t.Fatalf("retry reasons: %q", src.retryReasons)
	}
	// H asks for a reason and records it; enter alone records the default.
	// Held Work is released without asking. Each is at the Work's revision.
	m, cmd = press(m, "H")
	m = settle(t, m, cmd)
	if !strings.Contains(m.View().Content, "hold work w-github.issue, reason (optional): ") {
		t.Fatalf("H did not ask for a reason:\n%s", m.View().Content)
	}
	m, _ = press(m, "needs a decision")
	m, cmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = settle(t, m, cmd)
	if src.work.Hold == nil || src.work.Hold.Reason != "needs a decision" {
		t.Fatalf("hold reason: %+v", src.work.Hold)
	}
	m, cmd = press(m, "H")
	m = settle(t, m, cmd)
	m, cmd = press(m, "H")
	m = settle(t, m, cmd)
	m, cmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = settle(t, m, cmd)
	if src.work.Hold == nil || src.work.Hold.Reason != "operator (tui)" {
		t.Fatalf("default hold reason: %+v", src.work.Hold)
	}
	if strings.Join(src.calls[1:], ",") != "retry w-github.issue 9,hold w-github.issue 9,release w-github.issue 9,hold w-github.issue 9" {
		t.Fatalf("calls: %v", src.calls)
	}
	// c lists the scopes' actions; a number picks one, its prompt takes
	// the input, and enter invokes it by name.
	m, cmd = press(m, "c")
	m = drain(t, m, cmd)
	if !strings.Contains(m.View().Content, "1 eng: Claim an issue by hand") {
		t.Fatalf("menu:\n%s", m.View().Content)
	}
	m, _ = press(m, "1")
	m, _ = press(m, "12")
	if !strings.Contains(m.View().Content, "Claim an issue by hand (eng) issue number: 12") {
		t.Fatalf("prompt:\n%s", m.View().Content)
	}
	m, cmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = drain(t, m, cmd)
	if src.calls[len(src.calls)-1] != "action eng github/eng/r claim 12" || !strings.Contains(m.View().Content, "claim done (event action/claim)") {
		t.Fatalf("claim: %v\n%s", src.calls, m.View().Content)
	}
	// Detail shows extension context as data: keys, annotations, waits.
	m, cmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = drain(t, m, cmd)
	view := ansi.Strip(m.View().Content)
	for _, want := range []string{"Run r1", "issue/12", "https://github.com/o/r/issues/12", "wait wait-1", "github.pull_request.merged",
		// The panel renders as text, its button as the number that picks it.
		"The agent asks", "  Ship tonight?\n  The migration is ready.", "  1   yes\n  10  not yet\n", "for                operator", "Thread  https://example.com/t", "  2 Answer the question\n"} {
		if !strings.Contains(view, want) {
			t.Fatalf("detail lacks %q:\n%s", want, view)
		}
	}
	// Detail lists the Work's actions; one without a prompt asks y/n, and
	// a refusal shows the provider's code and message.
	if !strings.Contains(view, "1 Approve · 2 Answer the question") {
		t.Fatalf("detail lacks actions:\n%s", view)
	}
	m, _ = press(m, "1")
	m, cmd = press(m, "y")
	m = drain(t, m, cmd)
	if src.calls[len(src.calls)-1] != "action w-github.issue human approve " {
		t.Fatalf("approve: %v", src.calls)
	}
	m, _ = press(m, "2")
	m, _ = press(m, "refuse")
	m, cmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = drain(t, m, cmd)
	if !strings.Contains(m.View().Content, "not_allowed: you are not the one asked") {
		t.Fatalf("refusal not shown:\n%s", m.View().Content)
	}
	if _, cmd = press(m, "a"); cmd == nil {
		t.Fatal("a must attach")
	}
	// q in a detail goes back to the list rather than quitting.
	m, cmd = press(m, "q")
	if cmd != nil {
		if _, quit := cmd().(tea.QuitMsg); quit {
			t.Fatal("q quit from the detail")
		}
	}
	if !strings.Contains(m.View().Content, "Open Conduit runs") {
		t.Fatalf("q did not go back:\n%s", m.View().Content)
	}
}

// TestStuckEventControls: the Work detail lists the Events routing is stuck
// on or gave up on; S skips the first unrouted one after a confirmation and
// E routes the first again. A routed Event is not listed (issue #342).
func TestStuckEventControls(t *testing.T) {
	live := run("r1", "running", "github.issue", 1, "1")
	src := &controlSource{fakeSource: fakeSource{runs: []client.Run{live}}, work: client.Work{ID: "w-github.issue", State: "running", Revision: "9"},
		events: []client.Event{
			{ID: "evt-ok", Type: "github.issue.open", Routed: true, Disposition: "queue"},
			{ID: "evt-failed", Type: "github.issue.comment", Routed: true, Disposition: "failed", Route: &client.EventRoute{Reason: "handler_panic", Attempts: 1}},
			{ID: "evt-stuck", Type: "github.issue.comment", Route: &client.EventRoute{Reason: "handler_timeout", Attempts: 2}},
		}}
	var m tea.Model = New(src, time.Hour)
	m = drain(t, m, m.(Model).fetch())
	m, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = drain(t, m, cmd)
	view := m.View().Content
	for _, want := range []string{"S skip event", "E route again", "Events routing is stuck on", "evt-failed failed: handler_panic after 1 attempt(s)", "evt-stuck unrouted: handler_timeout after 2 attempt(s)"} {
		if !strings.Contains(view, want) {
			t.Fatalf("detail lacks %q:\n%s", want, view)
		}
	}
	if strings.Contains(view, "evt-ok") {
		t.Fatalf("a routed event is listed as stuck:\n%s", view)
	}
	m, _ = press(m, "S")
	if !strings.Contains(m.View().Content, "skip event evt-stuck?") {
		t.Fatalf("no confirmation:\n%s", m.View().Content)
	}
	m, cmd = press(m, "y")
	m = drain(t, m, cmd)
	m, cmd = press(m, "E")
	drain(t, m, cmd)
	if got := strings.Join(src.calls, ","); got != "skip-event evt-stuck ,reroute-event evt-failed " {
		t.Fatalf("calls: %s", got)
	}
}

// TestRefusedControlStaysShown: why a control was refused outlasts the
// refreshes after it, until the next key; a failed fetch's error goes once a
// fetch works.
func TestRefusedControlStaysShown(t *testing.T) {
	const refused = "error: refused: already ended"
	shows := func(t *testing.T, m tea.Model, text string, want bool) {
		t.Helper()
		if view := m.View().Content; strings.Contains(view, text) != want {
			t.Fatalf("shows %q: want %v\n%s", text, want, view)
		}
	}
	open := func(t *testing.T, detail bool) (*refusingSource, tea.Model) {
		t.Helper()
		r := run("e1", "running", "github.issue", 1, "2026-09-14T10:00:00Z")
		src := &refusingSource{controlSource: controlSource{
			fakeSource: fakeSource{runs: []client.Run{r}},
			work:       client.Work{ID: r.WorkID, State: "active", Revision: "9"},
		}}
		var m tea.Model = New(src, time.Hour)
		m = drain(t, m, m.(Model).fetch())
		if detail {
			next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
			m = drain(t, next, cmd)
		}
		return src, m
	}
	for name, detail := range map[string]bool{"list": false, "detail": true} {
		t.Run(name, func(t *testing.T) {
			src, m := open(t, detail)
			refresh := func(m tea.Model) tea.Model {
				if detail {
					d := m.(Model).detail
					return drain(t, m, m.(Model).fetchDetail(d.ID, d.WorkID))
				}
				return drain(t, m, m.(Model).fetch())
			}

			m, cmd := press(m, "xy")
			m, cmd = m.Update(cmd())
			shows(t, m, refused, true)
			if cmd == nil {
				t.Fatal("the refusal started no refresh")
			}
			m = drain(t, m, cmd)
			shows(t, m, refused, true)

			// A fetch that fails is told beside it, and goes once one works.
			src.fail = errors.New("management unavailable")
			m = refresh(m)
			shows(t, m, "error: management unavailable", true)
			shows(t, m, refused, true)
			src.fail = nil
			m = refresh(m)
			shows(t, m, "management unavailable", false)
			shows(t, m, refused, true)

			m, _ = press(m, "j")
			shows(t, m, refused, false)
		})
	}
	t.Run("hold that can't read the work", func(t *testing.T) {
		src, m := open(t, false)
		src.workErr = errors.New("no such work")
		m, cmd := press(m, "H")
		m = drain(t, m, cmd)
		m = drain(t, m, m.(Model).fetch())
		shows(t, m, "error: no such work", true)
	})
}

// TestInterruptKey: i asks before interrupting the running turn, at the
// Work's revision, and refuses a turn that isn't running.
func TestInterruptKey(t *testing.T) {
	live := run("r1", "running", "github.issue", 1, "1")
	src := &controlSource{fakeSource: fakeSource{runs: []client.Run{live}}, work: client.Work{ID: "w-github.issue", State: "running", Revision: "9"}}
	var m tea.Model = New(src, time.Hour)
	m = drain(t, m, m.(Model).fetch())
	if !strings.Contains(m.View().Content, "i interrupt") {
		t.Fatalf("interrupt not offered:\n%s", m.View().Content)
	}
	m, _ = press(m, "i")
	if !strings.Contains(m.View().Content, "interrupt the running turn of w-github.issue? its queued input starts the next turn y/n") {
		t.Fatalf("no confirmation:\n%s", m.View().Content)
	}
	m, cmd := press(m, "n")
	if cmd != nil || len(src.calls) != 0 {
		t.Fatal("declined interrupt ran")
	}
	m, _ = press(m, "i")
	m, cmd = press(m, "y")
	m = drain(t, m, cmd)
	if len(src.calls) != 1 || src.calls[0] != "interrupt w-github.issue 9" {
		t.Fatalf("interrupt: %v\n%s", src.calls, m.View().Content)
	}

	done := &controlSource{fakeSource: fakeSource{runs: []client.Run{run("r2", "completed", "github.issue", 1, "1")}}, work: client.Work{ID: "w-github.issue", State: "ready", Revision: "3"}}
	m = New(done, time.Hour)
	m = drain(t, m, m.(Model).fetch())
	if m, cmd = press(m, "i"); cmd != nil || len(done.calls) != 0 || !strings.Contains(m.View().Content, "only a running turn can be interrupted") {
		t.Fatalf("interrupt of a finished turn: %v\n%s", done.calls, m.View().Content)
	}
}

func TestNoControlsWithoutASource(t *testing.T) {
	var m tea.Model = New(&fakeSource{runs: []client.Run{run("r1", "running", "job", 1, "1")}}, time.Hour)
	m = drain(t, m, m.(Model).fetch())
	if strings.Contains(m.View().Content, "c scope actions") {
		t.Fatal("controls offered by a read-only source")
	}
	if _, cmd := press(m, "x"); cmd != nil {
		t.Fatal("x acted without controls")
	}
}

// labelSource answers each Work by its ID.
type labelSource struct {
	controlSource
	works map[string]client.Work
	looks int
}

func (l *labelSource) Work(_ context.Context, id string) (client.Work, error) {
	l.looks++
	return l.works[id], nil
}

// TestListGroupsTurnsByWork: a later turn of an issue is not a new row; the
// row names the issue and counts its turns, and g lists every turn.
func TestListGroupsTurnsByWork(t *testing.T) {
	first := run("r1", "completed", "github.issue", 1, "1")
	first.WorkID = "w-issue"
	second := run("r2", "running", "github.issue", 2, "3")
	second.WorkID = "w-issue"
	second.Trigger = &client.Trigger{Type: "github.checks.failed"}
	thread := run("r3", "completed", "slack.thread", 1, "2")
	src := &labelSource{controlSource: controlSource{fakeSource: fakeSource{runs: []client.Run{first, second, thread}}}, works: map[string]client.Work{
		"w-issue":        {ID: "w-issue", Annotations: []client.Annotation{{Source: "runtime", Name: "waiting", Value: "limit reached: jobs (settings.job_concurrency) 1/1 running"}, {Name: "issue", Value: "open-conduit/open-conduit#1"}, {Name: "url", Value: "https://github.com/x"}}},
		"w-slack.thread": {ID: "w-slack.thread", CorrelationKeys: []client.Key{{Source: "slack", ExternalID: "thread/C1/17"}}},
	}}
	var m tea.Model = New(src, time.Hour)
	m, _ = m.Update(tea.WindowSizeMsg{Width: 200, Height: 40})
	for range 2 {
		var cmd tea.Cmd
		m, cmd = m.Update(m.(Model).fetch()())
		m = drain(t, m, cmd)
	}
	view := m.View().Content
	if src.looks != 2 {
		t.Fatalf("each Work is looked up once, got %d", src.looks)
	}
	if !strings.Contains(view, "2 work · 3 turn(s)") || strings.Count(view, "open-conduit#1") != 1 || strings.Contains(view, "open-conduit/open-conduit") || !strings.Contains(view, "slack thread/C1/17") {
		t.Fatalf("by work:\n%s", view)
	}
	for _, l := range strings.Split(view, "\n") {
		if strings.Contains(l, "open-conduit#1") && (!strings.Contains(l, "running") || !strings.Contains(l, " 2 ")) {
			t.Fatalf("issue row shows its latest turn and count: %q", l)
		}
	}
	// g lists every turn, each placed among its Work's turns, and keeps the
	// selection on the same Work.
	m, _ = press(m, "g")
	view = m.View().Content
	if strings.Count(view, "open-conduit#1") != 2 || !strings.Contains(view, "1/2") || !strings.Contains(view, "2/2") || !strings.Contains(view, "every turn") {
		t.Fatalf("every turn:\n%s", view)
	}
	m, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = drain(t, m, cmd)
	if !strings.Contains(m.View().Content, "Run r2") {
		t.Fatalf("selection moved:\n%s", m.View().Content)
	}
}

// TestListCountsResumedTurns: a run that waited and was resumed is two turns, as
// `open-conduit try` and the Work's page count it, and g gives each a row (#1767).
func TestListCountsResumedTurns(t *testing.T) {
	r := run("r1", "completed", "task", 1, "1")
	r.Trigger = &client.Trigger{ID: "e1", Type: "core.work.created"}
	r.CurrentTrigger = &client.Trigger{ID: "e2", Type: "core.wait.timeout"}
	r.Segments = []client.RunSegment{
		{StartedAt: "2026-12-26T10:00:00Z", EndedAt: "2026-12-26T10:00:05Z", Parked: true, Artifacts: []client.Artifact{{ID: "log-1", MediaType: "text/plain"}}},
		{StartedAt: "2026-12-26T10:00:20Z", EndedAt: "2026-12-26T10:00:27Z", WakeEventID: "e2"},
	}
	r.Artifacts = []client.Artifact{{ID: "log-2", MediaType: "text/plain"}}
	// Another Work's turn, between those two.
	between := run("r2", "completed", "other", 1, "2")
	between.Segments = []client.RunSegment{{StartedAt: "2026-12-26T10:00:10Z", EndedAt: "2026-12-26T10:00:11Z"}}
	var m tea.Model = New(&fakeSource{runs: []client.Run{r, between}}, time.Hour)
	m, _ = m.Update(tea.WindowSizeMsg{Width: 200, Height: 40})
	m, _ = m.Update(m.(Model).fetch()())
	rows := func() (out [][]string) {
		for _, l := range strings.Split(ansi.Strip(m.View().Content), "\n") {
			if strings.HasPrefix(l, "w-") {
				out = append(out, strings.Fields(l))
			}
		}
		return out
	}
	if view := m.View().Content; !strings.Contains(view, "2 work · 3 turn(s)") {
		t.Fatalf("heading:\n%s", view)
	}
	for _, x := range rows() {
		if want := map[string]string{"w-task": "2", "w-other": "1"}[x[0]]; x[1] != want {
			t.Errorf("by work: %v, want %s turns", x, want)
		}
	}
	for m.(Model).mustSelect(t).run.ID != "r1" {
		m, _ = press(m, "j")
	}
	m, _ = press(m, "g")
	got := rows()
	if len(got) != 3 || got[0][0] != "w-task" || got[0][1] != "2/2" || got[0][2] != "completed" || got[1][0] != "w-other" || got[2][0] != "w-task" || got[2][1] != "1/2" || got[2][2] != "waited" {
		t.Fatalf("every turn: %v", got)
	}
	for i, want := range map[int]string{0: "core.wait.timeout", 2: "core.work.created"} {
		if !slices.Contains(got[i], want) {
			t.Errorf("row %v lacks %s", got[i], want)
		}
	}
	// g keeps to the Work's latest turn, and a refresh to the turn chosen.
	if it := m.(Model).mustSelect(t); it.n != 2 || it.run.ID != "r1" {
		t.Fatalf("g moved to turn %d of %s", it.n, it.run.ID)
	}
	m, _ = press(m, "j")
	m, _ = press(m, "j")
	m, _ = m.Update(m.(Model).fetch()())
	if it := m.(Model).mustSelect(t); it.n != 1 || it.run.ID != "r1" {
		t.Fatalf("a refresh moved to turn %d of %s", it.n, it.run.ID)
	}
	// Its log is that turn's, not the run's last.
	m, cmd := press(m, "l")
	m = drain(t, m, cmd)
	if title := m.(Model).logTitle; title != "log-1" {
		t.Errorf("the log of turn 1 is %q", title)
	}
}

func (m Model) mustSelect(t *testing.T) item {
	t.Helper()
	it, ok := m.selected()
	if !ok {
		t.Fatal("no row is selected")
	}
	return it
}

// TestFooterStuckKeys: S and E are offered in a detail's footer only when the
// Work has Events routing is stuck on.
func TestFooterStuckKeys(t *testing.T) {
	if got := footer(inDetail, true, false, false, false); strings.Contains(got, "S skip event") || strings.Contains(got, "E route again") {
		t.Fatalf("footer offers S/E with nothing stuck: %s", got)
	}
	if got := footer(inDetail, true, false, true, false); !strings.Contains(got, "S skip event") || !strings.Contains(got, "E route again") {
		t.Fatalf("footer lacks S/E with stuck events: %s", got)
	}
}
