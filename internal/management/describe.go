package management

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// wireEventDescription is what an Event says to a person reading its Work's
// history (extension.EventDescription): the words of the extension that owns
// its family, or the host's for its own.
type wireEventDescription struct {
	Speaker string     `json:"speaker,omitempty"`
	Author  string     `json:"author,omitempty"`
	Summary string     `json:"summary"`
	Text    string     `json:"text,omitempty"`
	Links   []wireLink `json:"links,omitempty"`
}

func toEventDescription(d extension.EventDescription) *wireEventDescription {
	out := &wireEventDescription{Speaker: string(d.Speaker), Author: d.Author, Summary: d.Summary, Text: d.Text}
	for _, l := range d.Links {
		out.Links = append(out.Links, wireLink{Label: l.Label, URL: l.URL})
	}
	return out
}

// describeEvents adds to each listed Event what it says to a person, asking
// each owning extension once for each Work's Events. An Event of no Work, or
// one nobody describes, has none: a view falls back to its type. items and
// events are the same Events in the same order.
func (s *Server) describeEvents(ctx context.Context, items []wireEventWith, events []domain.AcceptedEvent) error {
	works := map[domain.ID]domain.Work{}
	of := func(a domain.AcceptedEvent) domain.ID {
		if a.RoutedWorkID != "" {
			return a.RoutedWorkID
		}
		return a.Event.WorkID
	}
	if err := s.read(ctx, func(tx storage.Tx) error {
		clear(works)
		for _, a := range events {
			id := of(a)
			if _, ok := works[id]; ok || id == "" {
				continue
			}
			w, err := tx.Work(id)
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			works[id] = w
		}
		return nil
	}); err != nil {
		return err
	}
	var describers map[string]extension.EventDescriber
	if s.o.Describers != nil {
		describers = s.o.Describers()
	}
	type group struct {
		owner  string
		work   domain.ID
		events []domain.Event
		at     []int
	}
	groups := map[[2]string]*group{}
	for i, a := range events {
		w, ok := works[of(a)]
		if !ok {
			continue
		}
		if d, ok := hostDescription(a.Event, w); ok {
			if d.Validate() == nil {
				items[i].Description = toEventDescription(d)
			}
			continue
		}
		owner, _, _ := strings.Cut(a.Event.Type, ".")
		if describers[owner] == nil {
			continue
		}
		k := [2]string{owner, string(w.ID)}
		if groups[k] == nil {
			groups[k] = &group{owner: owner, work: w.ID}
		}
		groups[k].events, groups[k].at = append(groups[k].events, a.Event), append(groups[k].at, i)
	}
	if len(groups) == 0 {
		return nil
	}
	v, cancel := s.viewer(ctx)
	defer cancel()
	var wg sync.WaitGroup
	slots := make(chan struct{}, viewWorkers)
	for _, g := range groups {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			w := works[g.work]
			t := extension.ActionTarget{Scope: domain.Scope{ID: w.ScopeID}, Work: &w}
			got, ok := providerCall(v, t, g.owner, "descriptions", func(ctx context.Context) (map[domain.ID]extension.EventDescription, error) {
				return describers[g.owner].DescribeEvents(ctx, w, g.events)
			})
			if !ok {
				return
			}
			for n, e := range g.events {
				if d, ok := got[e.ID]; ok && d.Validate() == nil {
					items[g.at[n]].Description = toEventDescription(d)
				}
			}
		}()
	}
	wg.Wait()
	return nil
}

// hostDescription is what one of the host's own Events says: a Work's
// creation, an operator's message, and the timers and controls that start
// runs. ok is false for any other.
func hostDescription(e domain.Event, w domain.Work) (extension.EventDescription, bool) {
	d := extension.EventDescription{}
	if e.Source == extension.ManualSource {
		d.Speaker, d.Author = extension.SpeakerPerson, actorName(e.Actor)
	}
	switch {
	case e.Type == "core.work.created":
		d.Text = extension.ClipText(taskOf(w.Context), extension.MaxEventText)
		if d.Speaker == extension.SpeakerNone {
			if w.ParentID == "" {
				return d, false
			}
			d.Speaker, d.Author = extension.SpeakerOther, "Another Work"
		}
		d.Summary = "asked for this"
	case e.Type == extension.TypeOperatorMessage && e.Source == extension.ManualSource:
		var m extension.OperatorMessage
		if json.Unmarshal(e.Data.Data, &m) != nil || strings.TrimSpace(m.Text) == "" {
			return d, false
		}
		d.Summary, d.Text = "sent a message", extension.ClipText(m.Text, extension.MaxEventText)
	case e.Type == "core.manual.retry":
		d.Summary = "asked for another run"
	case e.Type == "core.retry.due":
		d.Summary = "Tried again after the last run failed"
	case e.Type == "core.wait.timeout":
		d.Summary = "The wait reached its time limit"
	case e.Type == domain.TypeExecutionTimeout:
		d.Summary = "The run reached its time limit"
	case e.Type == domain.TypeSourceMoved:
		m, ok := domain.SourceMovedOf(e)
		if !ok {
			return d, false
		}
		d.Summary, d.Text = "Ended: what it came from moved to another scope", extension.ClipText(m.Reason, extension.MaxEventText)
	case e.Type == domain.TypeSourceUnheard:
		u, ok := domain.SourceUnheardOf(e)
		if !ok {
			return d, false
		}
		d.Summary, d.Text = "Something it followed moved to another scope", extension.ClipText(strings.Join(u.Items, ", ")+": "+u.Reason, extension.MaxEventText)
	case e.Type == domain.TypeInputFailed:
		f, ok := domain.InputFailedOf(e)
		if !ok {
			return d, false
		}
		d.Summary, d.Text = "An event didn't reach this Work", fmt.Sprintf("%s (event %d) was given up on, as its route failed: %s", f.Type, f.Sequence, f.Reason)
	default:
		return d, false
	}
	return d, true
}

// actorName is what an Event's Actor is called: an operator's name, and
// for the owner's own credential, which names nobody, "The operator".
func actorName(actor string) string {
	_, id, ok := strings.Cut(actor, ":")
	if !ok || id == "" || actor == extension.LocalOperator.String() {
		return "The operator"
	}
	return extension.Clip(id, extension.MaxEventAuthor)
}

// taskOf is what a Work's context asks for, in the fields executors read a
// task from: its task, body or text, else its title.
func taskOf(p domain.Payload) string {
	var fields map[string]any
	if json.Unmarshal(p.Data, &fields) != nil {
		return ""
	}
	for _, k := range []string{"task", "body", "text", "title"} {
		if v, ok := fields[k].(string); ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
