package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/internal/cli/runview"
)

// runRedirect sends the old run URL to its Work and turn.
func (s *Server) runRedirect(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := call(r)
	defer cancel()
	run, err := s.src.Run(ctx, r.URL.Query().Get("id"))
	if err != nil {
		http.Error(w, errText(err), statusOf(err))
		return
	}
	http.Redirect(w, r, "/work?"+url.Values{"id": {run.WorkID}, "turn": {itoa(int(run.Attempt))}}.Encode(), http.StatusSeeOther)
}

// activity is what an agent did in one stretch of a run, from its
// transcript. Conv is nil when there is none to read, and Missing says why.
type activity struct {
	Run     client.Run
	Live    bool
	Conv    *conversation
	Chat    chat
	Missing string
	// AtEnd is that the run is going and its executor shows nothing until
	// it ends.
	AtEnd bool
	// Lost says what the stretch wrote that wasn't kept, and why.
	Lost string
}

// activityOf reads what the agent did in run's segment n (from 1), or in its
// latest when n is 0. The latest is live while it runs; a run's own
// artifacts are its latest segment's, and each earlier one keeps its own.
func (s *Server) activityOf(ctx context.Context, run client.Run, n int) activity {
	a := activity{Run: run, Live: runview.Running(run)}
	var (
		out output
		err error
	)
	if segs := run.Segments; n > 0 && n < len(segs) {
		a.Live = false
		run.Segments, run.Artifacts = segs[n-1:n], segs[n-1].Artifacts
		a.Lost = run.OutputError()
		out, err = s.artifactOutput(ctx, run, pickConversation, TranscriptTail)
	} else {
		if len(segs) > 1 {
			run.Segments = segs[len(segs)-1:]
		}
		a.Lost = run.OutputError()
		out, err = s.fetchOutput(ctx, run.ID, pickConversation, TranscriptTail)
	}
	if err != nil {
		a.Missing, a.AtEnd = errText(err), errors.Is(err, errAtEnd)
		return a
	}
	head, skipped, tail := out.Text, int64(0), ""
	if cut := out.Size - int64(len(out.Text)); cut > 0 && out.Artifact != "" {
		// An ended transcript that is too long to read whole: its start
		// too, to show what the agent was told.
		var b strings.Builder
		if err := s.src.ArtifactContent(ctx, out.Artifact, "bytes=0-"+strconv.FormatInt(min(cut, TranscriptHead)-1, 10), &b); err == nil {
			head, skipped, tail = b.String(), cut-int64(b.Len()), out.Text
			if skipped <= 0 {
				head, skipped, tail = head+out.Text, 0, ""
			}
		}
	}
	c := parseConversation(head, skipped, tail)
	if head == out.Text && out.Size > int64(len(out.Text)) {
		c.Trimmed = out.Size - int64(len(out.Text))
	}
	if !out.Live {
		settle(c.Entries)
	}
	a.Live, a.Conv = out.Live, &c
	a.Chat = buildChat(c, run, out.Live)
	return a
}

// activityJSON is a stretch's activity as the Work page shows it: HTML the
// server escaped, and what the page says about it.
type activityJSON struct {
	HTML    string         `json:"html"`
	Live    bool           `json:"live"`
	Model   string         `json:"model,omitempty"`
	Calls   int            `json:"calls"`
	Tools   int            `json:"tools"`
	Errors  int            `json:"errors"`
	Filters []activityKind `json:"filters"`
}

// activityKind is one kind of activity the page can hide.
type activityKind struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	N     int    `json:"n"`
}

// runActivity is what an agent did in one stretch, /run/activity?run=…&segment=N,
// read when a person opens it and again while it runs.
func (s *Server) runActivity(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := call(r)
	defer cancel()
	q := r.URL.Query()
	run, err := s.src.Run(ctx, q.Get("run"))
	if err != nil {
		http.Error(w, errText(err), statusOf(err))
		return
	}
	n, _ := strconv.Atoi(q.Get("segment"))
	a := s.activityOf(ctx, run, n)
	var b strings.Builder
	if err := s.template("view", r).ExecuteTemplate(&b, "conversation", a); err != nil {
		http.Error(w, "render failed", http.StatusInternalServerError)
		return
	}
	out := activityJSON{HTML: b.String(), Live: a.Live, Model: a.Chat.Model, Calls: a.Chat.Calls, Tools: a.Chat.Tools, Errors: a.Chat.Errors, Filters: []activityKind{}}
	for _, f := range chatFilters {
		if c := a.Chat.Counts[f]; c > 0 {
			out.Filters = append(out.Filters, activityKind{ID: f, Label: filterNames[f], N: c})
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}
