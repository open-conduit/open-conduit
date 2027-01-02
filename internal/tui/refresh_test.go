package tui

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/open-conduit/open-conduit/client"
)

// tickRead is what a tick starts reading, or nil when it only waits for the
// next one.
func tickRead(m tea.Model) (tea.Model, tea.Cmd) {
	soon := m.(Model)
	soon.interval = 1 // the next tick comes at once, should it be run
	m, cmd := soon.Update(tickMsg{})
	if batch, ok := cmd().(tea.BatchMsg); ok {
		return m, batch[0]
	}
	return m, nil
}

// ticked is the model after a tick and the read it starts.
func ticked(t *testing.T, m tea.Model) tea.Model {
	t.Helper()
	m, read := tickRead(m)
	if read == nil {
		t.Fatal("the tick read nothing")
	}
	m, _ = m.Update(read())
	return m
}

// running is a run of its own Work that has not ended.
func running(id string) client.Run {
	r := run(id, "running", id, 1, "1")
	r.Outcome, r.Artifacts = nil, nil
	return r
}

func runningSource(ids ...string) *controlSource {
	src := &controlSource{}
	for _, id := range ids {
		src.runs = append(src.runs, running(id))
	}
	src.work = client.Work{ID: "w-" + ids[0], State: "running", Revision: "1"}
	return src
}

func longAnswer() string {
	var lines []string
	for i := range 40 {
		lines = append(lines, fmt.Sprintf("bee %d", i))
	}
	return fmt.Sprintf(`{"result":%q}`, strings.Join(lines, "\n"))
}

func firstLine(m tea.Model) string {
	line, _, _ := strings.Cut(m.View().Content, "\n")
	return line
}

// An open detail shows its run's end, its answer and its Work's state with no
// key pressed, with or without controls.
func TestOpenDetailUpdatesItself(t *testing.T) {
	controls := runningSource("r1")
	plain := &fakeSource{runs: []client.Run{running("r1")}}
	for name, c := range map[string]struct {
		src  Source
		runs *[]client.Run
	}{"controls": {controls, &controls.runs}, "history only": {plain, &plain.runs}} {
		m := openDetail(t, c.src, 100, 60)
		m = ticked(t, m)
		if v := m.View().Content; !strings.Contains(v, "running") || strings.Contains(v, "Answer") {
			t.Fatalf("%s, running:\n%s", name, v)
		}
		*c.runs = []client.Run{answered("r1", `{"result":"Two bees."}`)}
		controls.work.State = "completed"
		m = ticked(t, m)
		v := m.View().Content
		if !strings.Contains(v, "\n  Two bees.\n") || !strings.Contains(v, "completed: Counted the bees") || strings.Contains(v, "running") {
			t.Fatalf("%s, ended:\n%s", name, v)
		}
		if name == "controls" && !strings.Contains(v, "Work w-r1  completed") {
			t.Fatalf("the Work is as it was:\n%s", v)
		}
	}
}

// A read that arrives once its detail was left, or for a run other than the
// one opened last, changes nothing on the screen.
func TestLateDetailIsDropped(t *testing.T) {
	esc, enter, down := tea.KeyPressMsg{Code: tea.KeyEsc}, tea.KeyPressMsg{Code: tea.KeyEnter}, tea.KeyPressMsg{Code: tea.KeyDown}
	for name, read := range map[string]func(tea.Model) (tea.Model, tea.Cmd){
		"tick": tickRead,
		"r":    func(m tea.Model) (tea.Model, tea.Cmd) { return press(m, "r") },
	} {
		for _, fails := range []bool{false, true} {
			src := runningSource("r1", "r2")
			m := openDetail(t, src, 100, 40)
			m, late := read(m)
			m, cmd := m.Update(esc)
			m = drain(t, m, cmd)
			list := m.View().Content
			if fails {
				src.fail = errors.New("management unavailable")
			}
			if got := drain(t, m, late).View().Content; got != list || !strings.Contains(got, "Open Conduit runs") {
				t.Fatalf("%s (fails %v) after esc:\n%s", name, fails, got)
			}
			src.fail = nil

			// With another run's detail open by then, neither the run nor its
			// Work takes its place.
			m, _ = m.Update(down)
			m, cmd = m.Update(enter)
			src.work.ID = "w-r2"
			m = drain(t, m, cmd)
			src.work.ID = "w-r1"
			if got := drain(t, m, late).View().Content; !strings.Contains(got, "Run r2") || !strings.Contains(got, "Work w-r2") {
				t.Fatalf("%s over another detail:\n%s", name, got)
			}
		}
	}

	// Of two opened one after the other, the last is the one that shows.
	src := &fakeSource{runs: []client.Run{running("r1"), running("r2")}}
	m := openList(t, src)
	m, first := m.Update(enter)
	m, _ = m.Update(down)
	m, second := m.Update(enter)
	m = drain(t, m, second)
	if got := drain(t, m, first).View().Content; !strings.Contains(got, "Run r2") {
		t.Fatalf("the first opened came last:\n%s", got)
	}
}

func openList(t *testing.T, src Source) tea.Model {
	t.Helper()
	var m tea.Model = New(src, 0)
	return exec(t, m, m.(Model).fetch())
}

// A read that arrives while the run's log is open leaves the log there, and
// the detail under it is up to date.
func TestLateDetailStaysUnderTheLog(t *testing.T) {
	src := runningSource("r1")
	m := openDetail(t, src, 100, 60)
	m, late := tickRead(m)
	src.runs = []client.Run{answered("r1", `{"result":"Two bees."}`)}
	src.content = "the log"
	m, cmd := press(m, "l")
	m = exec(t, m, cmd)
	m = drain(t, m, late)
	if v := m.View().Content; !strings.Contains(v, "the log") {
		t.Fatalf("left the log:\n%s", v)
	}
	m, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	if v := m.View().Content; !strings.Contains(v, "Two bees.") {
		t.Fatalf("under the log:\n%s", v)
	}
}

// Someone who scrolled stays where they were when the detail grows, an error
// shows or an answer arrives; someone who didn't is shown the answer.
func TestRefreshKeepsThePlace(t *testing.T) {
	up, down := tea.KeyPressMsg{Code: tea.KeyUp}, tea.KeyPressMsg{Code: tea.KeyDown}
	src := runningSource("r1")
	for i := range 30 {
		src.work.Annotations = append(src.work.Annotations, client.Annotation{Name: fmt.Sprintf("note%d", i), Value: "v"})
	}
	still := openDetail(t, src, 100, 16)
	scrolled := still
	for range 5 {
		scrolled, _ = scrolled.Update(up)
	}
	place := firstLine(scrolled)
	same := func(when string) {
		t.Helper()
		if got := firstLine(scrolled); got != place {
			t.Fatalf("%s: moved from %q to %q", when, place, got)
		}
	}
	scrolled = ticked(t, scrolled)
	same("nothing new")
	src.work.Annotations = append(src.work.Annotations, client.Annotation{Name: "more", Value: "v"})
	scrolled = ticked(t, scrolled)
	same("a line more")
	src.fail = errors.New("management unavailable")
	scrolled = ticked(t, scrolled)
	if !strings.Contains(scrolled.View().Content, "management unavailable") {
		t.Fatalf("no error:\n%s", scrolled.View().Content)
	}
	same("an error")
	src.fail = nil
	scrolled = ticked(t, scrolled)
	same("the error gone")

	src.runs[0].Outcome = answered("r1", longAnswer()).Outcome
	_, at, _, _ := scrolled.(Model).detailView()
	scrolled = ticked(t, scrolled)
	if _, now, _, _ := scrolled.(Model).detailView(); now != at {
		t.Fatalf("the answer moved someone from line %d to %d", at, now)
	}

	still = ticked(t, still)
	if v := still.View().Content; !strings.Contains(firstLine(still), "Answer") || !strings.Contains(v, "bee 0\n") {
		t.Fatalf("the answer isn't in view:\n%s", v)
	}
	// Reading on in the answer, they stay on its line though lines come above.
	for range 7 {
		still, _ = still.Update(down)
	}
	place = firstLine(still)
	src.work.Annotations = append(src.work.Annotations, client.Annotation{Name: "last", Value: "v"})
	if still = ticked(t, still); firstLine(still) != place || !strings.Contains(place, "bee 6") {
		t.Fatalf("reading %q, now %q", place, firstLine(still))
	}
}

// One read of the detail is under way at a time, and one that fails part way
// says so and takes nothing off the screen.
func TestDetailRefreshIsOneAtATime(t *testing.T) {
	src := &refusingSource{controlSource: *runningSource("r1")}
	src.panels = []client.Panel{{Title: "Question", Provider: "p"}}
	m := openDetail(t, src, 100, 60)
	m, read := tickRead(m)
	if _, again := tickRead(m); again != nil {
		t.Fatal("a second read started before the first was answered")
	}
	src.workErr = errors.New("no such work")
	m = drain(t, m, read)
	if v := m.View().Content; !strings.Contains(v, "error: no such work") || !strings.Contains(v, "Question") {
		t.Fatalf("failed part way:\n%s", v)
	}
	src.workErr = nil
	if v := ticked(t, m).View().Content; strings.Contains(v, "error:") {
		t.Fatalf("the error outlasts the next read:\n%s", v)
	}
}
