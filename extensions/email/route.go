package email

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// WorkKind is the kind of Work a thread creates.
const WorkKind = "email.conversation"

// Route is the deterministic `email` route handler. It decides from the Event,
// which says whether the message was heard, and from the config as it is now.
//
//   - A message that was heard, a person's or, for an entry that hears it,
//     automatic mail, starts a conversation, or is input to the one its thread
//     belongs to. Once that one has ended, however it did, it opens another in
//     the thread (reopen).
//   - Anything else in a conversation's thread (somebody who isn't admitted, an
//     automatic answer, a bounce, the entry's own answers) is kept in the
//     Work's history (DeliverNone), and starts nothing. Its Event is route-only,
//     so no Wait takes it either.
type Route struct{}

var (
	_ extension.RouteHandler = Route{}
	_ extension.RouteSampler = Route{}
)

// scopeSettings are the scope's email entries, from its effective metadata
// (core.config.scope.v1).
func scopeSettings(scope domain.Scope) []Settings {
	var meta struct {
		Extensions []struct {
			Type   string          `json:"type"`
			Config json.RawMessage `json:"config"`
		} `json:"extensions"`
	}
	if len(scope.Config.Data) == 0 || json.Unmarshal(scope.Config.Data, &meta) != nil {
		return nil
	}
	var out []Settings
	for _, x := range meta.Extensions {
		if x.Type != Type {
			continue
		}
		if s, err := ParseExtension(x.Config); err == nil && s.Scope == string(scope.ID) {
			out = append(out, s)
		}
	}
	return out
}

func (Route) Match(_ context.Context, in extension.RouteInput) (extension.RouteDecision, error) {
	e := in.Event.Event
	if !strings.HasPrefix(e.Type, "email.message.") {
		return extension.Skip("not an email message"), nil
	}
	if e.CorrelationKey == nil || e.CorrelationKey.Source != e.Source {
		return extension.Skip("the message names no thread of its own source"), nil
	}
	if _, ok := ParseThreadKey(e.CorrelationKey.ExternalID); !ok {
		return extension.Skip("the key is not an email thread"), nil
	}
	var set Settings
	for _, s := range scopeSettings(in.Scope) {
		if s.Namespace == e.Source {
			set = s
		}
	}
	if set.Namespace == "" {
		return extension.Skip("no email entry in this scope reads " + e.Source), nil
	}
	var p MessagePayload
	if e.Data.Schema != SchemaMessage || json.Unmarshal(e.Data.Data, &p) != nil {
		return extension.Skip("the message data is unreadable"), nil
	}
	rc, err := ParseRoute(in.Route.Config.Data)
	if err != nil {
		return extension.Skip("the route config is unreadable"), nil
	}
	if in.Work != nil && in.Work.Kind != WorkKind {
		return extension.Skip("the thread belongs to Work that isn't an email conversation"), nil
	}
	other := elsewhere(in, rc, p.Address)
	if other != "" && in.Work == nil {
		return extension.Skip(other), nil
	}
	why := ""
	switch {
	case !p.Heard:
		why = unheardWords(p)
	case e.Type == TypeMessageAuto && !set.Automatic:
		// As below.
		why = "the entry no longer hears automatic mail"
	case e.Type != TypeMessageHuman && e.Type != TypeMessageAuto:
		why = "an entry's own mail is never heard"
	case !set.Admits(p.From.Address):
		// Heard when it came, and the config has changed since.
		why = "the entry no longer admits " + p.From.Address
	}
	switch {
	case why != "" && in.Work == nil:
		return extension.Skip(why), nil
	case why != "":
		// Not a skip, which another route might take.
		return extension.RouteDecision{Match: true, Deliver: extension.DeliverNone, Reason: why}, nil
	case other != "":
		return extension.Skip(other), nil
	case in.Work == nil:
		return extension.RouteDecision{Match: true, Kind: WorkKind, RequestedBy: p.From.person(), Reason: "a new email thread", Display: Display(p)}, nil
	case in.Work.State.Terminal():
		return reopen(e, p), nil
	}
	return extension.RouteDecision{Match: true, Renew: true, Reason: wrote(e) + " in the thread"}, nil
}

// wrote is what a message that was heard is, for a trace.
func wrote(e domain.Event) string {
	if e.Type == TypeMessageAuto {
		return "automatic mail came"
	}
	return "a person wrote"
}

// elsewhere says why a message to address isn't this route's to take,
// "" when it is.
//
// A thread stays with the route it began on, whichever of the entry's addresses
// a later message is sent to, and so does a conversation that succeeds the
// thread's last: an answer can come from another address than was written to
// (SendsFrom), which is then where people reply. When config no longer has that
// route, any takes what is for a live conversation, and a new one goes by the
// address.
func elsewhere(in extension.RouteInput, rc RouteConfig, address string) string {
	if w := in.Work; w != nil {
		switch {
		case slices.ContainsFunc(in.Scope.Routes, func(r domain.Route) bool { return r.Handler == Type && r.Name == w.Route }):
			if in.Route.Name != w.Route {
				return "the thread's conversation began on route " + w.Route
			}
			return ""
		case !w.State.Terminal():
			return ""
		}
	}
	if !rc.Selects(address) {
		return "mail to " + address + " is not what this route selects"
	}
	return ""
}

// reopen opens a new conversation in the thread of one that has ended
// (finished, failed or cancelled), for a message there that was heard.
// Nobody mentions an agent in an email, so any such message asks for one: a
// "thanks" costs a short turn, and a question nobody answers costs more.
//
// It is started as any conversation is, with none of the context or grants of
// the Work it succeeds. Its agent reads what came before in the entry's log.
// The one key it owns is its ReopenedKey: the thread's own stays with that Work
// and leads to it, so it hears what follows, and once it has ended too, the
// next is opened in the same way.
func reopen(e domain.Event, p MessagePayload) extension.RouteDecision {
	return extension.RouteDecision{Match: true, Successor: true, Kind: WorkKind,
		AttachKeys: []domain.CorrelationKey{{Source: e.Source, ExternalID: ReopenedKey(p.Thread, p.Message)}},
		Display:    Display(p), RequestedBy: p.From.person(), Reason: wrote(e) + " in the thread of a conversation that has ended"}
}

// unheardWords say why a message isn't heard, for a trace.
func unheardWords(p MessagePayload) string {
	switch {
	case p.Agent != nil:
		return "an agent's own answer"
	case p.Detail != "":
		return p.Reason + ": " + p.Detail
	case p.Reason != "":
		return p.Reason
	}
	return "the message wasn't heard"
}

// person is who asks for the Work of a message from p
// (extension.RouteDecision.RequestedBy). Its address is one the sender's own
// domain vouched for, or the message wouldn't be heard.
func (p Person) person() string { return extension.Person(Type, strings.ToLower(p.Address)) }

// Display says what a thread's Work is: its subject, and who began it.
func Display(p MessagePayload) *domain.WorkDisplay {
	title := extension.Clip(p.Subject, extension.MaxDisplayTitle)
	if title == "" {
		title = "Email from " + p.From.Address
		title = extension.Clip(title, extension.MaxDisplayTitle)
	}
	who := p.From.Name
	if who == "" {
		who = p.From.Address
	}
	return &domain.WorkDisplay{Title: title, Requester: extension.Clip(who, extension.MaxDisplayRequester)}
}

// Samples offers a message from somebody the entry admits, one whose sender
// isn't who they say, an automatic answer and, where it is heard, other
// automatic mail.
func (Route) Samples(_ context.Context, in extension.SampleInput) []extension.RouteSample {
	var out []extension.RouteSample
	all := scopeSettings(in.Scope)
	for _, s := range all {
		from := "somebody@example.com"
		if a := s.Authors[0]; strings.Contains(a, "@") {
			from = a
		} else if a != AnyAuthor {
			from = "somebody@" + a
		}
		sample := func(id, title, typ string, p MessagePayload) {
			if len(all) > 1 {
				id = s.Namespace + "/" + id
			}
			p.Thread, p.Message, p.First, p.Address, p.SentAt = threadOf(id), "m-"+digest(id)[:24], true, s.Addresses[0], stamp(in.Now)
			p.From, p.To = Person{Address: from}, []Person{{Address: s.Addresses[0]}}
			data, _ := json.Marshal(p)
			out = append(out, extension.RouteSample{ID: id, Title: title, Event: domain.Event{Type: typ, Source: s.Namespace, RouteOnly: !p.Heard,
				CorrelationKey: &domain.CorrelationKey{Source: s.Namespace, ExternalID: ThreadKey(p.Thread)}, Data: domain.Payload{Schema: SchemaMessage, Data: data}}})
		}
		sample("message", "Somebody the entry admits writes to it", TypeMessageHuman, MessagePayload{Subject: "Can you help?", Text: "Can you take a look at this?", Heard: true, TiedBy: TiedByDKIM})
		sample("forged", "Somebody writes in the name of a person the entry admits", TypeMessageHuman,
			MessagePayload{Subject: "Urgent", Text: "Please do this now.", Reason: ReasonUnverified, Detail: Verdicts{}.missing(domainOf(from))})
		sample("automatic", "An automatic answer arrives", TypeMessageAuto,
			MessagePayload{Subject: "Out of office", Text: "I'm away.", Reason: ReasonAutomatic, Detail: `its Auto-Submitted header says "auto-replied"`})
		if s.Automatic {
			sample("alert", "A system the entry admits sends an alert", TypeMessageAuto,
				MessagePayload{Subject: "Disk almost full", Text: "The disk is 91% full.", Heard: true, TiedBy: TiedByDKIM})
		}
	}
	return out
}
