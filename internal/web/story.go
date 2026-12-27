package web

import (
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extension"
)

// A Work's page reads as a conversation: what people said, what the Work's
// agent replied and made, its runs, and the waits between, oldest first. What
// an Event says comes from the extension that sent it (Event.Description);
// one nobody describes is shown only when it started a run, by its type's
// words. The Events tab has them all.

// storyItem is one entry. Kind is said (someone wrote or did something),
// note (something happened), run or wait.
type storyItem struct {
	Kind string `json:"kind"`
	At   int64  `json:"at"`
	// Event is the Event behind a said or note entry, and Type its type.
	Event string `json:"event,omitempty"`
	Type  string `json:"type,omitempty"`
	// Speaker is whose doing it was: person, work or other; Who their name.
	Speaker string `json:"speaker,omitempty"`
	Who     string `json:"who,omitempty"`
	// Text is what happened, in words.
	Text string `json:"text"`
	// Body is what they wrote, as HTML the server escaped.
	Body  string               `json:"body,omitempty"`
	Links []client.DisplayLink `json:"links,omitempty"`
	// Turn and Segment name a run entry's stretch (detailView.Runs).
	Turn    int `json:"turn,omitempty"`
	Segment int `json:"segment,omitempty"`
}

// askedView is what was asked, first.
type askedView struct {
	Who  string `json:"who,omitempty"`
	At   int64  `json:"at,omitempty"`
	Text string `json:"text,omitempty"`
	Body string `json:"body,omitempty"`
	// More is how many messages people have sent since.
	More int `json:"more,omitempty"`
}

// cameView is what came of the Work so far.
type cameView struct {
	At int64 `json:"at,omitempty"`
	// Text says what the agent did, when it did it by an Event; Body is
	// what it wrote, as HTML the server escaped.
	Text string `json:"text,omitempty"`
	Body string `json:"body,omitempty"`
	// Summary is the run's own line about Body, when that is its result.
	Summary string `json:"summary,omitempty"`
	// Since is what the latest run came to, when that was after At.
	Since string `json:"since,omitempty"`
	// Failed is that the latest run failed, and Since says how.
	Failed bool `json:"failed,omitempty"`
	// Links are what the agent made and where it answered, latest first.
	Links []client.DisplayLink `json:"links,omitempty"`
}

// messageView offers a box to write to the Work.
type messageView struct {
	// Note says when it is read.
	Note string `json:"note"`
}

// story is the Work's conversation, from its Events and runs.
func (m rowMaker) story(w workView, runs []stretch) []storyItem {
	turns := eventTurns(w)
	out := []storyItem{}
	seen := map[string]bool{}
	for _, e := range w.Events {
		at := parseTime(e.OccurredAt)
		if at.IsZero() {
			at = parseTime(e.ReceivedAt)
		}
		it := storyItem{Kind: "note", At: millis(at), Event: e.ID, Type: e.Type}
		if d := e.Description; d != nil {
			it.Speaker, it.Who, it.Text, it.Links = d.Speaker, d.Author, d.Summary, d.Links
			if d.Text != "" {
				it.Body = string(prose(d.Text))
			}
			if d.Speaker != "" {
				it.Kind = "said"
			}
			// A source that reports a thing's state again says the same of
			// it (a pull request open after another push).
			key := strings.Join([]string{e.Type, it.Speaker, it.Who, it.Text, it.Body}, "\x00")
			if e.Erased != nil {
				key = e.ID // nothing is left to tell two apart by
			}
			if len(it.Links) > 0 {
				key += "\x00" + it.Links[0].URL
			}
			if d.Speaker == string(extension.SpeakerWork) && seen[key] {
				continue
			}
			seen[key] = true
		} else if turns[e.ID] == 0 {
			continue
		} else {
			it.Text = m.woke(e.Type)
		}
		if e.Erased != nil {
			it.Who, it.Text, it.Body, it.Links = "", e.Erased.String(), "", nil
		}
		out = append(out, it)
	}
	told := map[string]bool{}
	for _, it := range out {
		told[it.Event] = true
	}
	retried := map[string]bool{}
	for i, s := range runs {
		// A run says itself when it was tried again after it.
		again := i > 0 && (runs[i-1].Tone == "fail" || runs[i-1].Refused)
		if again && s.Type == "core.retry.due" {
			// The failed run already says it was tried again, and when.
			retried[s.event] = true
		}
		if i > 0 && !again && runs[i-1].B > 0 && s.A-runs[i-1].B >= time.Minute.Milliseconds() {
			wait := strings.TrimPrefix(runs[i-1].Then, "Waiting")
			out = append(out, storyItem{Kind: "wait", At: runs[i-1].B, Text: "Waited " + spell(time.Duration(s.A-runs[i-1].B)*time.Millisecond) + wait})
		}
		it := storyItem{Kind: "run", At: s.A, Turn: s.Turn, Segment: s.Segment}
		// One tried again after a refusal has the same reason to start.
		same := i > 0 && runs[i-1].Refused && s.event != "" && s.event == runs[i-1].event
		if (s.event == "" || !told[s.event]) && !(again && s.Type == "core.retry.due") && !same {
			it.Text = s.Woke
		}
		out = append(out, it)
	}
	out = slices.DeleteFunc(out, func(it storyItem) bool { return it.Event != "" && retried[it.Event] })
	rank := map[string]int{"wait": 0, "said": 1, "note": 1, "run": 2}
	slices.SortStableFunc(out, func(a, b storyItem) int {
		if a.At != b.At {
			return int(max(-1, min(1, a.At-b.At)))
		}
		return rank[a.Kind] - rank[b.Kind]
	})
	return out
}

// askedOf is the first thing anyone asked, else what the Work's display says.
func askedOf(w workView, story []storyItem) askedView {
	var a askedView
	found := false
	for _, it := range story {
		if it.Kind != "said" || it.Speaker == string(extension.SpeakerWork) {
			continue
		}
		if !found && it.Body != "" {
			found = true
			a = askedView{Who: it.Who, At: it.At, Text: it.Text, Body: it.Body}
		} else if found && it.Speaker == string(extension.SpeakerPerson) && it.Body != "" {
			a.More++
		}
	}
	if !found {
		a.Text = w.Title
		if w.Display != nil {
			a.Who = w.Display.Requester
		}
	}
	return a
}

// cameOf is the latest thing the agent said, and what its latest run came to
// when nothing was said after it. A result in words is something it said, as
// its run ended; any other value was meant for a program, so it leads only
// when the agent left no words but its summary.
func cameOf(story []storyItem, runs []stretch) cameView {
	var c cameView
	linked := map[string]bool{}
	for _, it := range slices.Backward(story) {
		if it.Kind != "said" || it.Speaker != string(extension.SpeakerWork) {
			continue
		}
		if c.Body == "" && it.Body != "" {
			c.At, c.Text, c.Body = it.At, it.Text, it.Body
		}
		for _, l := range it.Links {
			// The latest under each name: one comment, and every PR.
			if !linked[l.Label] {
				linked[l.Label] = true
				c.Links = append(c.Links, l)
			}
		}
	}
	for _, s := range slices.Backward(runs) {
		if s.worded {
			if s.B > c.At {
				c.At, c.Text, c.Summary, c.Body = s.B, "", s.lead, s.Result
			}
			break
		}
	}
	latest := true
	for _, s := range slices.Backward(runs) {
		// A failure that a later run got past is no outcome, and nor is a
		// run that never started or that a usage limit or an outage stopped.
		if s.B == 0 || s.Refused || s.Tone == "fail" && !latest {
			continue
		}
		c.Failed, latest = s.Tone == "fail", false
		switch {
		case c.At > s.A && !c.Failed:
		case c.Body == "" && s.Report != "":
			c.At, c.Body = s.B, s.Report
		case c.Body == "" && s.Result != "" && !c.Failed:
			c.At, c.Summary, c.Body = s.B, s.lead, s.Result
		case c.Body == "" && s.Summary != "" && !c.Failed:
			c.At, c.Body = s.B, string(prose(s.Summary))
		default:
			c.Since = s.Summary
		}
		if c.Since != "" || c.Body != "" || c.Failed {
			break
		}
	}
	return c
}

// ask is what w's last turn left a person to do, and what came of the Work
// besides. The agent's words for it are the last thing it wrote in its latest
// stretch, else the comment the turn declared; they are told once, as what
// happens next.
func (m rowMaker) ask(w workView, story []storyItem, runs []stretch) (*askView, cameView) {
	d := w.Last().declared()
	a := &askView{For: d.Asked(), Dismiss: m.dismissal(w)}
	if len(runs) > 0 {
		from := runs[len(runs)-1].A
		for i, it := range slices.Backward(story) {
			if it.At < from {
				break
			}
			if it.Kind == "said" && it.Speaker == string(extension.SpeakerWork) && it.Body != "" {
				a.Text, a.Body, a.At, a.Links = it.Text, it.Body, it.At, it.Links
				story = slices.Delete(slices.Clone(story), i, i+1)
				break
			}
		}
	}
	if a.Body == "" && d.Comment != "" {
		a.Body = string(prose(d.Comment))
	}
	if len(a.Links) == 0 && w.Display != nil {
		a.Links = w.Display.Links
	}
	return a, cameOf(story, runs)
}

// followed says whether a run that failed mattered: what the next one to
// start did. One refused, by want of a runner, a usage limit or an outage, says
// when it was tried again.
func followed(runs []stretch) {
	for i := range runs {
		if runs[i].Tone != "fail" && !runs[i].Refused || i+1 == len(runs) {
			continue
		}
		next := runs[i+1]
		if !runs[i].Refused {
			for _, later := range runs[i+2:] {
				if !next.Refused {
					break
				}
				next = later
			}
		}
		after := spell(time.Duration(next.A-runs[i].B) * time.Millisecond)
		switch {
		case runs[i].Refused:
			runs[i].Followed = "It was tried again " + after + " later."
		case next.Refused:
			runs[i].Followed = "It is to be tried again when " + next.until + "."
		case next.B == 0:
			runs[i].Followed = "It was tried again " + after + " later and is running now."
		case next.Tone == "fail":
			runs[i].Followed = "It was tried again " + after + " later, and that failed too."
		default:
			runs[i].Followed = "It was tried again " + after + " later, and that run finished."
		}
	}
}

// messageTo says whether a person can write to the Work now, and when it
// reads what they write. An answer it is waiting for goes in the question's
// own form, and an extension's own box takes the place of this one.
func messageTo(w workView) *messageView {
	if !w.Open() || w.Hold != nil {
		return nil
	}
	for _, a := range w.Actions {
		if a.Awaited || takesText(a) {
			return nil
		}
	}
	last := w.Last()
	switch {
	case last == nil && w.State != "ready":
		return nil
	case last != nil && last.State == "cancelled" && w.Disp.Kind == "repair":
		// Only running it again lifts an operator's cancellation.
		return nil
	case last != nil && last.Live():
		return &messageView{Note: "The agent reads it when this run ends."}
	case w.Disp.Group == "queued":
		return &messageView{Note: "The agent reads it when its next run starts."}
	}
	return &messageView{Note: "It starts a run, and the agent reads it then."}
}

// takesText says whether an action a person may take at any time asks for
// words of their own: a box to write to the Work, by its extension.
func takesText(a client.Action) bool {
	return !a.Awaited && a.Prompt != "" && len(a.Choices) == 0 && a.Secret == ""
}

// spell is a duration in words: "45 seconds", "7 hours 40 minutes", "11 days".
func spell(d time.Duration) string {
	unit := func(n int64, s string) string { return plural(int(n), s) }
	m := int64(d.Round(time.Minute) / time.Minute)
	switch {
	case d < time.Minute:
		return unit(int64(max(d, 0)/time.Second), "second")
	case m < 60:
		return unit(m, "minute")
	case m < 600 && m%60 > 0:
		return unit(m/60, "hour") + " " + unit(m%60, "minute")
	case m < 2880:
		return unit((m+30)/60, "hour")
	}
	return unit((m+720)/1440, "day")
}
