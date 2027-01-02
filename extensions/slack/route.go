package slack

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// WorkKind is the kind of Work a thread creates: PRD workflow B's
// `conversation`, namespaced as B02 requires of every Work kind.
const WorkKind = "slack.conversation"

// Route is the deterministic `slack` route handler: the start policy for an
// unowned thread and the input selection for its conversation. It decides
// from the detached Event, Scope and Work snapshot, its own route config,
// whose channels narrow the threads it claims, and Book. The thread key is
// the Work's identity, so every later message of the thread reaches the same
// Work through its owned correlation, across any number of messages and
// restarts.
//
// Book is where the route reads the entry's start points and the threads
// found with replies marked by Work this daemon has no record of (the
// extension's durable claim records). A channel with none recorded is
// evaluated as if it registers before the thread (claimRefusal).
//
// Names is what a person in the entry's workspace is called, as ingress last
// read it, "" when it isn't known; nil knows nobody. It decides only what a
// Work's display says (extension.RouteDecision.Display).
type Route struct {
	Book  StartBook
	Names func(namespace, user string) string
}

var _ extension.RouteHandler = Route{}

// scopeExtensions decodes the extension list from the effective scope
// metadata (core.config.scope.v1), ignoring everything else in it.
func scopeExtensions(scope domain.Scope) []struct {
	Type   string          `json:"type"`
	Config json.RawMessage `json:"config"`
} {
	var meta struct {
		Extensions []struct {
			Type   string          `json:"type"`
			Config json.RawMessage `json:"config"`
		} `json:"extensions"`
	}
	if len(scope.Config.Data) == 0 || json.Unmarshal(scope.Config.Data, &meta) != nil {
		return nil
	}
	return meta.Extensions
}

// settingsFor finds the slack entry whose namespace produced the event.
func settingsFor(scope domain.Scope, source string) (Settings, bool) {
	for _, x := range scopeExtensions(scope) {
		if x.Type != Type {
			continue
		}
		s, err := parseSettings(x.Config, nil, false)
		if err == nil && s.Namespace == source && s.Scope == string(scope.ID) {
			return s, true
		}
	}
	return Settings{}, false
}

// started is s with the start that holds for what user writes in channel, and
// the route that sets it ("" for the entry). The first slack route that takes
// the two decides, whatever route is asked: otherwise what a mention-only route
// refuses would start a conversation on the catch-all after it.
func (s Settings) started(in extension.RouteInput, channel, user string) (Settings, string) {
	for _, route := range append(slices.Clone(in.Scope.Routes), in.Route) {
		if route.Handler != Type {
			continue
		}
		rc, err := ParseRoute(route.Config.Data)
		if err != nil || !rc.Selects(channel) || !rc.Hears(user) {
			continue
		}
		if rc.Start == "" {
			return s, ""
		}
		s.Start = rc.Start
		return s, route.Name
	}
	return s, ""
}

// keptBy is the route a live conversation stays on when route, whose users
// limit what starts there, isn't the one it began on: "" when it is, or when
// config no longer has that route for the channel. Without it, the next message
// of a conversation that fell through to a later route would move it here.
func keptBy(in extension.RouteInput, rc RouteConfig, channel string) string {
	if len(rc.Users) == 0 || in.Work.Route == in.Route.Name {
		return ""
	}
	for _, route := range in.Scope.Routes {
		if route.Handler != Type || route.Name != in.Work.Route {
			continue
		}
		if its, err := ParseRoute(route.Config.Data); err == nil && its.Selects(channel) {
			return route.Name
		}
	}
	return ""
}

// Starts is the start policy for a message in a thread no Work owns: a human
// message that is not deleted, was first received within start_window of
// when it was written (so a first reconcile does not turn history into Work),
// and is a top-level message (start all) or mentions the bot (start mention).
// In a direct message nobody mentions the app, so every top-level message
// starts one, whatever start says, when direct_messages admits its sender.
// Its author must be one the entry admits (Admits).
func (s Settings) Starts(e domain.Event, p MessagePayload) bool {
	return s.untimely(e, p) == "" && s.asks(p)
}

// mayStart is Starts for ingress, which doesn't know the routes: a route may
// set its own start, so a message that either start admits counts.
func (s Settings) mayStart(e domain.Event, p MessagePayload) bool {
	mention, all := s, s
	mention.Start, all.Start = StartMention, StartAll
	return mention.Starts(e, p) || all.Starts(e, p)
}

// untimely says why a message may start nothing whatever it says ("" when it
// may): it isn't a person's, was deleted, or was first received later than
// start_window after it was written.
func (s Settings) untimely(e domain.Event, p MessagePayload) string {
	if e.Type != TypeMessageHuman {
		return "only a person's message starts a conversation"
	}
	if p.Deleted {
		return "the message was deleted"
	}
	written, ok := TSTime(p.TS)
	if !ok {
		return "the message has no readable time"
	}
	if e.ReceivedAt.Sub(written) > s.StartWindow {
		return "the message is older than the start window"
	}
	return ""
}

// Reopens is the start policy for a message in the thread of a conversation
// that has ended: a person's new message that asks the app for something. In a
// channel that is one that mentions the app, whatever start says, so a "cheers"
// starts no agent. In a direct message, where nobody mentions the app, it is
// any. Who may ask, and how late their message may be found, is as for Starts.
func (s Settings) Reopens(e domain.Event, p MessagePayload) bool {
	return s.reopenRefusal(e, p) == ""
}

// reopenRefusal says why Reopens refuses the message ("" when it admits it).
func (s Settings) reopenRefusal(e domain.Event, p MessagePayload) string {
	if refusal := s.untimely(e, p); refusal != "" {
		return refusal
	}
	direct := IsDirect(p.Channel)
	switch {
	case e.Revises:
		return "the message was seen before, and an edit asks for nothing new"
	case !direct && s.BotUser == "":
		return "the entry has no bot_user_id, so it can't tell whether the message mentions the app"
	case !direct && !s.mentioned(p):
		return "the message does not mention the app"
	case !s.Admits(p):
		return s.notAdmitted(p) + " to start conversations for them"
	case direct:
		return s.directRefusal(p.User)
	}
	return ""
}

// mentioned reports whether p mentions the app: never when the entry doesn't
// say which user the app is.
func (s Settings) mentioned(p MessagePayload) bool {
	return s.BotUser != "" && slices.Contains(p.Mentions, s.BotUser)
}

// asks reports whether a person's message is one the start policy starts a
// conversation for: of the kind that does (invites), by someone the entry
// admits.
func (s Settings) asks(p MessagePayload) bool { return s.invites(p) && s.Admits(p) }

// invites reports whether a message is of the kind that starts a
// conversation: a top-level message (start all) or one that mentions the bot
// (start mention); in a direct message, a top-level message from a sender
// direct_messages names or, with anyone, from anyone.
func (s Settings) invites(p MessagePayload) bool {
	if p.Deleted || p.Agent != nil {
		return false
	}
	if IsDirect(p.Channel) {
		return p.Root && s.AdmitsDirect(p.User)
	}
	if s.Start == StartMention {
		return s.mentioned(p)
	}
	return p.Root
}

// Match selects input for an existing conversation and starts one for an
// admitted message.
//
//   - Human messages (including edits) are input, by people the entry
//     admits. Anyone else's is kept in the Work's history (DeliverNone). One by
//     a person the entry lets start the Work also renews its spent retries
//     (renews).
//   - Agent replies marked by another Work are input; the Work's own replies,
//     unmarked app messages, other bots' messages and Slack's own notices
//     never are, so a reply cannot start an event loop. The Work's own
//     replies are kept in its history (DeliverNone).
//   - Deletions are recorded but are not input. Nor is a message that comes
//     again only because a file of it was deleted (MessagePayload.lostFile): it
//     starts nothing and is kept in the Work's history (DeliverNone).
//   - What was written before a conversation joined its thread is kept in
//     its history (DeliverNone), however late it is found (predates).
//   - Once a conversation has ended, a person's new message that asks the app
//     for something (Reopens) opens another in its thread (reopen).
//
// A thread a Work posted (TypeThreadOpened, which the projector accepts when a post is made) is
// attached to that Work without being its input. Later messages in a thread
// owned by Work that is not a conversation (a job that posted its report)
// are input on the binding that Work runs on, not this route's, so the
// agent that wrote the post answers; once that Work has finished, a
// person's message opens its successor (followUp).
//
// A successor answers the thread it was opened in, not every thread that the
// Work it succeeds held. That Work's keys all lead to it, so a message in
// another of them only joins its history.
func (r Route) Match(_ context.Context, in extension.RouteInput) (extension.RouteDecision, error) {
	e := in.Event.Event
	if e.Type == TypeThreadOpened {
		return opened(in)
	}
	if e.Type == TypeFeedback {
		return feedback(in)
	}
	if e.Type == TypeRefused {
		return refused(in)
	}
	if !strings.HasPrefix(e.Type, "slack.message.") {
		return extension.Skip("not a Slack message"), nil
	}
	if e.CorrelationKey == nil || e.CorrelationKey.Source != e.Source {
		return extension.Skip("the message names no thread of its own source"), nil
	}
	s, ok := settingsFor(in.Scope, e.Source)
	if !ok {
		return extension.Skip("no slack entry in this scope reads " + e.Source), nil
	}
	channel, thread, ok := ParseThreadKey(e.CorrelationKey.ExternalID)
	if !ok {
		return extension.Skip("the key is not a Slack thread"), nil
	}
	if !s.Reaches(channel) {
		// Accepted before the channel was taken off the entry's list.
		return extension.Skip("the entry no longer watches channel " + channel), nil
	}
	// A route's channels choose the binding a conversation runs on. A
	// thread a posting Work owns runs on that Work's binding instead, so
	// every slack route takes its messages.
	posted := in.Work != nil && in.Work.Kind != WorkKind
	var rc RouteConfig
	if len(in.Route.Config.Data) > 0 && !posted {
		var err error
		if rc, err = ParseRoute(in.Route.Config.Data); err != nil {
			return extension.Skip("the route config is unreadable"), nil
		}
		if !rc.Selects(channel) {
			if IsDirect(channel) {
				return extension.Skip("a direct message, which this route does not select (direct_messages)"), nil
			}
			return extension.Skip("channel " + channel + " is not one this route selects"), nil
		}
	}
	if e.Type == TypeMessageRemoved || e.Type == TypeMessageDeleted || e.Type == TypeMessageBot {
		return extension.Skip("a removed or deleted message, or one by a bot or by Slack itself, is not input"), nil
	}
	var p MessagePayload
	if e.Data.Schema != SchemaMessage {
		return extension.Skip("not a Slack message payload"), nil
	}
	if json.Unmarshal(e.Data.Data, &p) != nil {
		return extension.Skip("the message data is unreadable"), nil
	}
	if e.Revises && p.lostFile() {
		const reason = "a message already seen, which has only lost a file"
		if in.Work == nil {
			return extension.Skip(reason), nil
		}
		// Not a skip, which the Wait of Work that is parked would take.
		return extension.RouteDecision{Match: true, Deliver: extension.DeliverNone, Reason: reason}, nil
	}
	if (in.Work == nil || in.Work.State.Terminal()) && e.Type == TypeMessageHuman && !rc.Hears(p.User) {
		return extension.Skip("user " + p.User + " is not one this route's users list"), nil
	}
	if in.Work == nil {
		s, by := s.started(in, channel, p.User)
		if !s.Starts(e, p) {
			refusal := s.startRefusal(e, p)
			if by != "" && s.Admits(p) && s.untimely(e, p) == "" && !IsDirect(channel) {
				refusal += " (start " + s.Start + ", which route " + by + " sets for channel " + channel + ")"
			}
			return extension.Skip(refusal), nil
		}
		refusal, note := s.claimRefusal(r.Book, channel, thread, p)
		if refusal != "" {
			return extension.Skip(refusal), nil
		}
		reason := s.startReason(channel)
		if note != "" {
			reason += " (" + note + ")"
		}
		d := extension.RouteDecision{Match: true, Kind: WorkKind, RequestedBy: extension.Person(Type, p.User), Reason: reason, Display: Display(p, r.name(e.Source, p.User))}
		if !p.Root {
			d.AttachKeys = []domain.CorrelationKey{{Source: e.Source, ExternalID: JoinedKey(channel, thread, p.TS)}}
		}
		return d, nil
	}
	answers, poster := holds(*in.Work, e.Source, channel, thread)
	if !answers {
		// The Slack tools act in a thread the Work itself holds a key for, so
		// this would be answered in the wrong one. Not a skip, which the Wait
		// of Work that is parked would take.
		return extension.RouteDecision{Match: true, Deliver: extension.DeliverNone, Reason: "a thread of the Work this one succeeds, which it does not answer"}, nil
	}
	if !posted && !in.Work.State.Terminal() {
		if kept := keptBy(in, rc, channel); kept != "" {
			return extension.Skip("the thread's conversation began on route " + kept), nil
		}
	}
	before := predates(p, *in.Work, e.Source, channel, thread)
	switch e.Type {
	case TypeMessageHuman:
		if p.Deleted {
			return extension.Skip("the message was deleted"), nil
		}
		if in.Work.State.Terminal() {
			if posted {
				return s.followUp(in.Work, e, channel, thread, poster, p, r.name(e.Source, p.User)), nil
			}
			return s.reopen(in.Work, e, channel, thread, p, before, r.name(e.Source, p.User)), nil
		}
		d := extension.RouteDecision{Match: true, Renew: s.renews(p, posted, poster) && rc.Hears(p.User), Reason: "a person wrote in the thread"}
		if posted {
			d.Reason, d.Deliver = "a person replied to a post of this Work", extension.DeliverCurrent
		}
		if before {
			d.Reason, d.Deliver, d.Renew = beforeJoining, extension.DeliverNone, false
		} else if !s.Admits(p) {
			// Not a skip, which the Wait of Work that is parked would take.
			d.Reason, d.Deliver, d.Renew = s.notAdmitted(p)+" to hear them. The message starts no turn and ends no wait; it stays in the Work's history", extension.DeliverNone, false
		}
		// The thread's first message says what the Work is when it was
		// edited, or when the Work has no display yet: Work from before
		// displays, which the router's backfill replays.
		name := r.name(e.Source, p.User)
		if p.Root && (p.Edited != "" || in.Work.Display == nil) {
			if name == "" && in.Work.Display != nil {
				name = in.Work.Display.Requester
			}
			d.Display = Display(p, name)
		} else if was := in.Work.Display; name != "" && was != nil && was.Requester == p.User {
			// The Work went by the person's ID, for want of their name.
			named := *was
			named.Requester = name
			d.Display = &named
		}
		return d, nil
	case TypeMessageAgent:
		self := p.Agent == nil || p.Agent.Work == "" || p.Agent.Work == string(in.Work.ID)
		if self {
			if p.Agent != nil && p.Agent.Work != "" && e.Type == TypeMessageAgent {
				// Part of the Work's history, never its input.
				return extension.RouteDecision{Match: true, Deliver: extension.DeliverNone, Reason: "the conversation's own reply"}, nil
			}
			return extension.Skip("the app's own message"), nil
		}
		if before {
			return extension.RouteDecision{Match: true, Deliver: extension.DeliverNone, Reason: beforeJoining}, nil
		}
		d := extension.RouteDecision{Match: true, Reason: "another Work's reply in the thread"}
		if posted {
			d.Deliver = extension.DeliverCurrent
		}
		return d, nil
	}
	return extension.Skip(e.Type + " is not passed to the agent"), nil
}

// beforeJoining is why a message that predates its conversation is no input.
const beforeJoining = "written before the conversation joined the thread"

// predates reports whether message p was last written, or edited, before
// conversation w joined the thread partway (JoinedKey). Its agent read the
// thread as it stood when it joined, so the message is no news to it, though
// a scan that reads the thread for the first time finds it only now (issue
// #1419). Slack's own times decide, never when the Work was made: a mention
// can be taken in long after it was written, and what followed it is input.
//
// Nothing predates a conversation its thread's first message started, or
// Work in a thread it posted, and neither has the key. Nor does a
// conversation from before the key was recorded, which hears everything.
func predates(p MessagePayload, w domain.Work, source, channel, thread string) bool {
	said := p.TS
	if p.Edited != "" {
		said = p.Edited
	}
	for _, k := range w.CorrelationKeys {
		if c, t, joined, ok := ParseJoinedKey(k.ExternalID); ok && k.Source == source && c == channel && t == thread {
			return tsAfter(joined, said)
		}
	}
	return false
}

// renews reports whether a person's message p, input for live Work, gives it
// a fresh retry budget once its retries are spent (RouteDecision.Renew).
// Starting spent Work again takes the authority to start it: to be one of the
// route's users, if it lists any (RouteConfig.Hears); in a direct
// message, a sender direct_messages admits; in the thread of a post
// (posted), the follow_up of the binding that posted it, as for a finished
// Work's successor. In a watched channel, anyone the entry admits has it.
func (s Settings) renews(p MessagePayload, posted bool, binding string) bool {
	if posted {
		_, ok := s.FollowsUp(binding, p.Channel)
		return ok
	}
	return !IsDirect(p.Channel) || s.AdmitsDirect(p.User)
}

// followUp opens the next generation of a finished Work that posted the
// thread a person has now written in (RouteDecision.Successor), when the
// post config of the binding that posted it opts in (follow_up): without
// it, a message lets nobody start that binding, and the Event stays
// terminal. The successor is Work of the same kind and context with only
// the grants follow_up names, run where the finished Work ran (deliver
// current), so the job that wrote the post answers questions about it. Its
// generation key names the thread and the binding, so the Slack tools act
// on the thread and the next generation is checked against the same post
// config; the thread's own key reaches it through the Work it succeeds.
// The post is its handoff: it is the thread's first message, which
// slack.thread reads, marked with the Work that wrote it. An edit of an
// earlier reply opens nothing: only a new message is a question. A
// conversation (slack.conversation) that has ended is reopen's.
func (s Settings) followUp(w *domain.Work, e domain.Event, channel, thread, binding string, p MessagePayload, name string) extension.RouteDecision {
	if p.Edited != "" {
		return extension.Skip("an edit in the thread of a finished Work's post")
	}
	if !s.Admits(p) {
		return extension.Skip(s.notAdmitted(p) + " to let their replies follow up")
	}
	if binding == "" {
		return extension.Skip("the thread's post names no binding whose config allows follow-ups")
	}
	grants, ok := s.FollowsUp(binding, channel)
	if !ok {
		return extension.Skip("binding " + binding + "'s post config does not let a reply follow up once its Work has finished")
	}
	next, n := nextGeneration(w.ID)
	return extension.RouteDecision{Match: true, Successor: true, CreateID: next, Kind: w.Kind, Context: w.Context, Grants: grants,
		AttachKeys: []domain.CorrelationKey{{Source: e.Source, ExternalID: GenerationKey(channel, thread, binding, n)}},
		Display:    Display(p, name), RequestedBy: extension.Person(Type, p.User), Deliver: extension.DeliverCurrent, Reason: "a person replied to a post of Work that has finished"}
}

// reopen opens a new conversation in the thread of conversation w, which has
// ended (finished, failed or cancelled), when a person's new message there asks
// the app for something (Reopens). A person ended w, or an operator did, and
// that is a reason to ignore a "cheers" and none to ignore somebody who asks
// again.
//
// It is started as any conversation is, on this route's binding and with none
// of w's context or grants, and joins the thread partway (JoinedKey): its agent
// reads what came before, and hears what follows. That key is the one it owns.
// The thread's own stays with w and leads to it, so it hears a later reply
// without a mention, and once it has ended too, the next is opened in the same
// way.
//
// Only w's own thread is opened again. One that w posted elsewhere stays as
// w left it, as a post does whose binding has no follow_up: a Work has one
// successor, and one opened there would take w's own thread from whoever
// asks in it.
func (s Settings) reopen(w *domain.Work, e domain.Event, channel, thread string, p MessagePayload, before bool, name string) extension.RouteDecision {
	const ended = "the conversation has ended, and "
	if home(*w, heldThreads(*w, e.Source)) != (heldThread{e.Source, channel, thread}) {
		return extension.Skip(ended + "this is a thread it posted, not its own")
	}
	if before {
		return extension.Skip(beforeJoining)
	}
	if refusal := s.reopenRefusal(e, p); refusal != "" {
		return extension.Skip(ended + refusal)
	}
	what := "a mention"
	if IsDirect(channel) {
		what = "a direct message"
	}
	return extension.RouteDecision{Match: true, Successor: true, Kind: WorkKind,
		AttachKeys: []domain.CorrelationKey{{Source: e.Source, ExternalID: JoinedKey(channel, thread, p.TS)}},
		Display:    Display(p, name), RequestedBy: extension.Person(Type, p.User), Reason: what + " in the thread of a conversation that has ended"}
}

// holds reports whether Work w holds a key for the thread (ParseOwnedKey), and
// the binding whose Work posted it when a key says.
func holds(w domain.Work, source, channel, thread string) (bool, string) {
	held, binding := false, ""
	for _, k := range w.CorrelationKeys {
		if k.Source != source {
			continue
		}
		if c, t, ok := ParseOwnedKey(k.ExternalID); !ok || c != channel || t != thread {
			continue
		}
		held = true
		if _, _, b, _, ok := ParsePostedKey(k.ExternalID); ok {
			binding = b
		}
	}
	return held, binding
}

// nextGeneration is the ID and number of the Work that succeeds finished
// Work id: <id>/g2 for the first, then /g3 and on.
func nextGeneration(id domain.ID) (domain.ID, int) {
	base, n := string(id), 1
	if i := strings.LastIndex(base, "/g"); i >= 0 {
		if g, err := strconv.Atoi(base[i+2:]); err == nil && g > 1 && base[i+2:] == strconv.Itoa(g) {
			base, n = base[:i], g
		}
	}
	return domain.ID(base + "/g" + strconv.Itoa(n+1)), n + 1
}

// opened attaches the thread of a message a Work posted to that Work. Only
// the projector accepts it, from the entry's own source, for a post
// slack.post checked against the post config; the family is sealed, so no
// executor can emit it, and the source and channel are checked again here.
// The attachment is not input: nobody has replied yet, and the post's own
// turn may still be running. The route's channel selection is not
// consulted, since no binding takes the Event.
func opened(in extension.RouteInput) (extension.RouteDecision, error) {
	e := in.Event.Event
	if in.Work == nil {
		return extension.Skip("a posted thread is attached only to the Work that posted it"), nil
	}
	var p ThreadOpened
	if e.Data.Schema != SchemaThreadOpened || json.Unmarshal(e.Data.Data, &p) != nil {
		return extension.Skip("not a posted thread payload"), nil
	}
	if e.Source != p.Namespace {
		return extension.Skip("a posted thread comes only from its entry's own source"), nil
	}
	s, ok := settingsFor(in.Scope, p.Namespace)
	if !ok {
		return extension.Skip("no slack entry in this scope reads " + p.Namespace), nil
	}
	if !s.Posts(p.Channel) || !tsPattern.MatchString(p.TS) {
		return extension.Skip("channel " + p.Channel + " is not one the entry lets any binding post in"), nil
	}
	keys := []domain.CorrelationKey{{Source: s.Namespace, ExternalID: ThreadKey(p.Channel, p.TS)}}
	if p.Binding != "" && s.MayPost(p.Binding, p.Channel) {
		// Which binding posted it, so a reply after the Work finishes is
		// checked against that binding's post config (followUp).
		keys = append(keys, domain.CorrelationKey{Source: s.Namespace, ExternalID: PostedKey(p.Channel, p.TS, p.Binding)})
	}
	return extension.RouteDecision{Match: true, AttachKeys: keys, Deliver: extension.DeliverNone, Reason: "a thread this Work posted"}, nil
}

// feedback keeps a press of a reply's feedback buttons in the history of
// the Work that posted the reply, without making it input: no wait matches
// it, no run wakes for it, and finished Work opens no successor for it (the
// router files it as terminal, still on that Work). Only the projector
// accepts it, from the entry's own source; the family is sealed. As for a
// posted thread, the route's channel selection is not consulted, since no
// binding takes the Event.
func feedback(in extension.RouteInput) (extension.RouteDecision, error) {
	e := in.Event.Event
	if in.Work == nil {
		return extension.Skip("feedback is recorded only on the Work whose reply it is"), nil
	}
	var p Feedback
	if e.Data.Schema != SchemaFeedback || json.Unmarshal(e.Data.Data, &p) != nil {
		return extension.Skip("not a feedback payload"), nil
	}
	if e.Source != p.Namespace {
		return extension.Skip("feedback comes only from its entry's own source"), nil
	}
	if _, ok := settingsFor(in.Scope, p.Namespace); !ok {
		return extension.Skip("no slack entry in this scope reads " + p.Namespace), nil
	}
	if held, _ := holds(*in.Work, p.Namespace, p.Channel, p.Thread); !held {
		return extension.Skip("feedback on a reply in a thread this Work does not hold"), nil
	}
	return extension.RouteDecision{Match: true, Deliver: extension.DeliverNone, Reason: p.Value + " feedback from slack:" + p.User + " on a reply"}, nil
}

// refused keeps a message Slack refused in the history of the Work it was
// for, as feedback keeps a press: nothing wakes for it, since it is for the
// operator. The Work may hold no thread it was for: a child's prompt is posted
// in its conversation's, and a request message or a post in none.
func refused(in extension.RouteInput) (extension.RouteDecision, error) {
	e := in.Event.Event
	if in.Work == nil {
		return extension.Skip("a refused message is recorded only on the Work it was for"), nil
	}
	var p Refused
	if e.Data.Schema != SchemaRefused || json.Unmarshal(e.Data.Data, &p) != nil {
		return extension.Skip("not a refused message payload"), nil
	}
	if e.Source != p.Namespace {
		return extension.Skip("a refused message comes only from its entry's own source"), nil
	}
	if _, ok := settingsFor(in.Scope, p.Namespace); !ok {
		return extension.Skip("no slack entry in this scope reads " + p.Namespace), nil
	}
	return extension.RouteDecision{Match: true, Deliver: extension.DeliverNone, Reason: "Slack refused the " + refusedWords(p.Message) + ": " + p.Code}, nil
}

// startReason says what let a message start a conversation.
func (s Settings) startReason(channel string) string {
	if IsDirect(channel) {
		return "a direct message to the app"
	}
	if s.Start == StartMention {
		return "a mention in a watched channel"
	}
	return "a new top-level message"
}

// startRefusal says why Starts refuses the message ("" when it admits it).
func (s Settings) startRefusal(e domain.Event, p MessagePayload) string {
	if refusal := s.untimely(e, p); refusal != "" {
		return refusal
	}
	if s.invites(p) && !s.Admits(p) {
		return s.notAdmitted(p) + " to start conversations for them"
	}
	if IsDirect(p.Channel) {
		if !p.Root {
			return "a reply, not a top-level message"
		}
		return s.directRefusal(p.User)
	}
	if s.Start == StartMention && s.BotUser == "" {
		return "the entry has no bot_user_id, so it can't tell whether the message mentions the app"
	}
	if s.Start == StartMention {
		return "the message does not mention the bot"
	}
	return "a reply, not a top-level message"
}

// directRefusal says why user may not start Work by direct message ("" when
// they may, AdmitsDirect).
func (s Settings) directRefusal(user string) string {
	switch {
	case !s.DirectMessages:
		return "the entry does not turn direct messages on"
	case !s.AdmitsDirect(user):
		return "user " + user + " is not one direct_messages admits"
	}
	return ""
}

// mentionRe matches Slack's user, channel and group mention tokens.
var mentionRe = regexp.MustCompile(`<[@#!][^>]*>`)

// Display says what a thread's Work is (issue #123): the first line of its
// first message without mention tokens, who wrote it (name, or their user ID
// when it isn't known) and a link to the thread. nil when the message has no
// text to show.
func Display(p MessagePayload, name string) *domain.WorkDisplay {
	title := extension.Clip(strings.Join(strings.Fields(mentionRe.ReplaceAllString(firstLine(p.Text), " ")), " "), extension.MaxDisplayTitle)
	if title == "" {
		return nil
	}
	if name == "" {
		name = extension.Clip(p.User, extension.MaxDisplayRequester)
	}
	d := &domain.WorkDisplay{Title: title, Requester: name}
	d.Links = threadLinks(p.Team, p.Channel, p.Thread, p.TS)
	return d
}

// name is what the person user goes by, as a display says it, "" when it
// isn't known.
func (r Route) name(namespace, user string) string {
	if r.Names == nil || user == "" {
		return ""
	}
	return extension.Clip(r.Names(namespace, user), extension.MaxDisplayRequester)
}

func firstLine(s string) string {
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) != "" {
			return l
		}
	}
	return ""
}
