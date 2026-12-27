package slack

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// Event families. Author class is in the type, so a Wait can filter out the
// agent's own and other bots' messages without a payload predicate.
const (
	TypeMessageHuman = "slack.message.human"
	// TypeMessageBot is another bot's message, or Slack's own (systemUsers).
	TypeMessageBot   = "slack.message.bot"
	TypeMessageAgent = "slack.message.agent"
	// TypeMessageDeleted is a deleted message Slack still shows as a
	// tombstone (a thread parent with replies): recoverable observed state.
	TypeMessageDeleted = "slack.message.deleted"
	// TypeMessageRemoved is a push-only deletion notice for a message Slack
	// no longer shows at all. It is not re-derivable.
	TypeMessageRemoved = "slack.message.removed"
	// TypeThreadOpened is a new top-level message Work posted (slack.post):
	// the route attaches its thread to that Work. The projector accepts it
	// when the post is made; the family is sealed, so no executor can emit
	// one with the builtin emit and claim a thread.
	TypeThreadOpened = "slack.thread.opened"
	// TypeFeedback is a person's press of the feedback buttons below a
	// reply (Feedback). The projector accepts it on the Work that posted
	// the reply; the route keeps it in that Work's history without making
	// it input. The family is sealed, so no executor can emit one.
	TypeFeedback = "slack.feedback"
	// TypeRefused is Slack refusing a message the projector sent for a Work,
	// with no tool call waiting to be told (Refused). The projector accepts it
	// on that Work; like TypeFeedback it is history, never input, and sealed.
	TypeRefused = "slack.refused"
)

// Payload schemas.
const (
	SchemaMessage = "slack.message.v1"
	SchemaRemoved = "slack.message.removed.v1"
	// SchemaThreadOpened is TypeThreadOpened's payload (ThreadOpened).
	SchemaThreadOpened = "slack.thread.opened.v1"
	// SchemaFeedback is TypeFeedback's payload (Feedback).
	SchemaFeedback = "slack.feedback.v1"
	// SchemaRefused is TypeRefused's payload (Refused).
	SchemaRefused = "slack.refused.v1"
)

// FeedbackLoss is the declared loss limitation of TypeFeedback.
const FeedbackLoss = "a press arrives only as an interactive payload; Slack keeps no history of feedback presses, so one the daemon could not accept is lost and the person is asked to press again"

// Feedback values: which button was pressed.
const (
	FeedbackPositive = "positive"
	FeedbackNegative = "negative"
)

// Feedback is the SchemaFeedback payload: who pressed which feedback
// button on which reply. Every press is its own Event, so a change of mind
// is a later Event, and a person's latest press on a reply is what counts.
type Feedback struct {
	Namespace string `json:"namespace"`
	Team      string `json:"team,omitempty"`
	Channel   string `json:"channel"`
	// Thread is the thread's root ts; Message the reply's ts.
	Thread  string `json:"thread"`
	Message string `json:"message"`
	// User is the Slack user who pressed; Value is FeedbackPositive or
	// FeedbackNegative.
	User  string `json:"user"`
	Value string `json:"value"`
	// Execution and Intent are the attempt that wrote the reply and the
	// reply's marker (MarkerID), as its metadata carries them.
	Execution string `json:"execution,omitempty"`
	Intent    string `json:"intent,omitempty"`
	// PressedAt is the press's action_ts.
	PressedAt string `json:"pressed_at"`
}

// RefusedLoss is the declared loss limitation of TypeRefused.
const RefusedLoss = "accepted by the projector as Slack answers its call; Slack keeps no record of a call it refused, so nothing upstream re-derives it"

// Refused.Message values: what the message was.
const (
	// RefusedProgress is a run's progress message.
	RefusedProgress = "progress"
	// RefusedReply is a reply an outcome declared, or a slack.reply that a
	// pass finished after the call had been told it was pending.
	RefusedReply = "reply"
	// RefusedFailure is the reply for a failed run (failure_replies).
	RefusedFailure = "failure_reply"
	// RefusedPrompt is an approval or a question posted in a thread, and
	// RefusedRequest one sent to a person (request_messages).
	RefusedPrompt  = "prompt"
	RefusedRequest = "request_message"
	// RefusedPost and RefusedUpload are a slack.post and a slack.upload that
	// a pass finished, as for RefusedReply.
	RefusedPost   = "post"
	RefusedUpload = "upload"
)

// refusedWords is a Refused.Message as it is said to a person.
func refusedWords(message string) string {
	if message == RefusedProgress {
		return "progress message"
	}
	return strings.ReplaceAll(message, "_", " ")
}

// Refused is the SchemaRefused payload: which message Slack refused, where it
// was for, and what Slack said.
type Refused struct {
	Namespace string `json:"namespace"`
	Team      string `json:"team,omitempty"`
	// Channel is the channel the message was for, or the person's user ID for
	// a direct message; Thread is "" when it was for no thread.
	Channel string `json:"channel"`
	Thread  string `json:"thread"`
	// Message is what the message was (RefusedReply and the rest).
	Message string `json:"message"`
	// Method is the Web API method Slack refused, Code its error and Detail
	// what it said about it, sanitized (APIError).
	Method string `json:"method"`
	Code   string `json:"code"`
	Detail string `json:"detail,omitempty"`
}

// ThreadOpenedLoss is the declared loss limitation of TypeThreadOpened.
const ThreadOpenedLoss = "accepted by the projector when a post it made is confirmed; Slack's history does not say which Work posted a message, so nothing upstream re-derives it"

// ThreadOpened is the SchemaThreadOpened payload: the entry (by namespace)
// and the channel and ts of the message a Work posted, which is its
// thread's root.
type ThreadOpened struct {
	Namespace string `json:"namespace"`
	Team      string `json:"team"`
	Channel   string `json:"channel"`
	TS        string `json:"ts"`
	// Binding is the binding the posting attempt ran on.
	Binding string `json:"binding,omitempty"`
}

// RemovedLoss is the declared loss limitation of TypeMessageRemoved.
const RemovedLoss = "a message deleted without a remaining tombstone is only announced by push; reconcile shows it as generic core.ingress.absent within history_hours, without its deletion time"

// Families declares every ingress family.
func Families() []extension.EventFamily {
	return []extension.EventFamily{
		{Type: TypeMessageHuman, ReDerivable: true},
		{Type: TypeMessageBot, ReDerivable: true},
		{Type: TypeMessageAgent, ReDerivable: true},
		{Type: TypeMessageDeleted, ReDerivable: true},
		{Type: TypeMessageRemoved, Loss: RemovedLoss},
	}
}

// Agent is the provenance an agent reply's marker carries: the Work and
// Execution that wrote it and the marker form of its intent.
type Agent struct {
	Work      string `json:"work,omitempty"`
	Execution string `json:"execution,omitempty"`
	Intent    string `json:"intent,omitempty"`
}

// MessagePayload is the normalized SchemaMessage payload. Thread is the
// thread's parent ts (equal to TS for a top-level message). Reply counts and
// latest-reply times are deliberately omitted, so a reply never changes its
// parent's observation and push equals reconcile.
type MessagePayload struct {
	Team     string   `json:"team"`
	Channel  string   `json:"channel"`
	Thread   string   `json:"thread_ts"`
	TS       string   `json:"ts"`
	Root     bool     `json:"root"`
	User     string   `json:"user,omitempty"`
	BotID    string   `json:"bot_id,omitempty"`
	Subtype  string   `json:"subtype,omitempty"`
	Text     string   `json:"text,omitempty"`
	Mentions []string `json:"mentions,omitempty"`
	Files    []File   `json:"files,omitempty"`
	// Edited is the edit's ts when the message was edited.
	Edited  string `json:"edited,omitempty"`
	Deleted bool   `json:"deleted,omitempty"`
	Agent   *Agent `json:"agent,omitempty"`
	// External is that the author belongs to another workspace than the
	// entry's. It is left out for everyone else, so an ordinary message is
	// the observation it was before entries had admit.
	External bool `json:"external,omitempty"`
}

// lostFile reports whether Slack can't find a file the message carried, and the
// author hasn't edited the message. Deleting a file changes its message without
// marking it as edited (issue #1601), so such a message may be an old one. An
// edited one can't be told from an edit.
func (p MessagePayload) lostFile() bool {
	return p.Edited == "" && slices.ContainsFunc(p.Files, func(f File) bool { return f.NotFound })
}

// RemovedPayload is the SchemaRemoved payload.
type RemovedPayload struct {
	Team    string `json:"team"`
	Channel string `json:"channel"`
	Thread  string `json:"thread_ts"`
	TS      string `json:"ts"`
}

var (
	tsPattern      = regexp.MustCompile(`^[0-9]{1,12}\.[0-9]{1,9}$`)
	mentionPattern = regexp.MustCompile(`<@([A-Z0-9]{2,32})(?:\|[^>]*)?>`)
	threadKey      = regexp.MustCompile(`^channel/([A-Z0-9]{2,32})/thread/([0-9]{1,12}\.[0-9]{1,9})$`)
	joinedKey      = regexp.MustCompile(`^(channel/[A-Z0-9]{2,32}/thread/[0-9]{1,12}\.[0-9]{1,9})/joined/([0-9]{1,12}\.[0-9]{1,9})$`)
	postedKey      = regexp.MustCompile(`^(channel/[A-Z0-9]{2,32}/thread/[0-9]{1,12}\.[0-9]{1,9})/posted/([a-z][a-z0-9_-]{0,62})(?:/generation/([2-9]|[1-9][0-9]{1,8}))?$`)
)

// ThreadKey is the correlation identity of a thread within a namespace.
func ThreadKey(channel, thread string) string { return "channel/" + channel + "/thread/" + thread }

// ParseThreadKey splits a ThreadKey.
func ParseThreadKey(key string) (channel, thread string, ok bool) {
	m := threadKey.FindStringSubmatch(key)
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// JoinedKey says that a conversation joined its thread partway, at the reply
// ts that started it (a mention): the conversation holds it beside the
// thread's key, or alone when it succeeds one that ended in the thread, whose
// Work keeps the thread's key and leads there. No message carries it.
func JoinedKey(channel, thread, ts string) string {
	return ThreadKey(channel, thread) + "/joined/" + ts
}

// ParseJoinedKey splits a JoinedKey.
func ParseJoinedKey(key string) (channel, thread, ts string, ok bool) {
	m := joinedKey.FindStringSubmatch(key)
	if m == nil {
		return "", "", "", false
	}
	channel, thread, ok = ParseThreadKey(m[1])
	return channel, thread, m[2], ok
}

// PostedKey says that Work on binding posted the thread: the posting Work
// holds it beside the thread's key. No message carries it.
func PostedKey(channel, thread, binding string) string {
	return ThreadKey(channel, thread) + "/posted/" + binding
}

// GenerationKey is the key of the nth generation (n from 2) of Work that
// answers a thread binding's Work posted: Work that succeeds the thread's
// finished owner. No message carries it; the thread's own key reaches
// that Work through the Work it succeeds.
func GenerationKey(channel, thread, binding string, n int) string {
	return PostedKey(channel, thread, binding) + "/generation/" + strconv.Itoa(n)
}

// ParsePostedKey splits a PostedKey or GenerationKey: the thread, the
// binding whose Work posted it, and the generation (1 for a PostedKey).
func ParsePostedKey(key string) (channel, thread, binding string, generation int, ok bool) {
	m := postedKey.FindStringSubmatch(key)
	if m == nil {
		return "", "", "", 0, false
	}
	channel, thread, ok = ParseThreadKey(m[1])
	generation = 1
	if m[3] != "" {
		generation, _ = strconv.Atoi(m[3])
	}
	return channel, thread, m[2], generation, ok
}

// ParseOwnedKey is the thread a key of a thread's owner names: a
// ThreadKey, a PostedKey, or a successor's GenerationKey or JoinedKey.
func ParseOwnedKey(key string) (channel, thread string, ok bool) {
	if channel, thread, _, _, ok = ParsePostedKey(key); ok {
		return channel, thread, true
	}
	if channel, thread, _, ok = ParseJoinedKey(key); ok {
		return channel, thread, true
	}
	return ParseThreadKey(key)
}

func itemID(channel, thread, ts string) string {
	return ThreadKey(channel, thread) + "/message/" + ts
}

// TSTime parses a Slack ts ("seconds.micros") into a time.
func TSTime(ts string) (time.Time, bool) {
	if !tsPattern.MatchString(ts) {
		return time.Time{}, false
	}
	sec, frac, _ := strings.Cut(ts, ".")
	s, err := strconv.ParseInt(sec, 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	frac = (frac + "000000000")[:9]
	n, err := strconv.ParseInt(frac, 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(s, n).UTC(), true
}

// TS formats a time as a Slack ts bound (for oldest/latest parameters).
func TS(t time.Time) string {
	t = t.UTC()
	return fmt.Sprintf("%d.%06d", t.Unix(), t.Nanosecond()/1000)
}

func digest(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		fmt.Fprintf(h, "%d:%s|", len(p), p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// observed lists the subtypes that are conversation content. Everything else
// (joins, topic changes, pins…) is ignored by push and reconcile alike.
var observed = map[string]bool{"": true, "thread_broadcast": true, "file_share": true, "me_message": true, "bot_message": true, "tombstone": true}

// systemUsers are the users Slack itself writes as, such as when it tells an
// app that it was removed from a channel. Their messages have no bot_id and no
// subtype, so only the user says that no person wrote them (issue #1815).
// Notices come from USLACK since 17 June 2026, and came from Slackbot before:
// https://docs.slack.dev/changelog/2026/06/17/system-notifications/
var systemUsers = map[string]bool{"USLACK": true, "USLACKBOT": true}

// maxText bounds a normalized message body (Slack caps text at 40,000).
const maxText = 40000

// errSkip means the message is not conversation content.
var errSkip = errors.New("not observed")

// MarkerEventType is the metadata event_type an agent reply carries.
const MarkerEventType = "open_conduit_reply"

// markerOf decodes an agent marker from message metadata.
func markerOf(m *Metadata) *Agent {
	if m == nil || m.EventType != MarkerEventType || len(m.EventPayload) == 0 {
		return nil
	}
	var a Agent
	if json.Unmarshal(m.EventPayload, &a) != nil || a.Intent == "" {
		return nil
	}
	return &a
}

func mentions(text string) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range mentionPattern.FindAllStringSubmatch(text, -1) {
		if !seen[m[1]] {
			seen[m[1]] = true
			out = append(out, m[1])
		}
	}
	sort.Strings(out)
	return out
}

// normalize turns one message into its canonical observation. Push and
// reconcile both call it, so equal external state yields equal identity: the
// version hashes the whole normalized envelope (type, key, occurrence time,
// payload) and the delivery ID is item@version. from is m's origin.
func normalize(s Settings, channel string, m Message, from origin, received time.Time) (extension.Observation, error) {
	if !observed[m.Subtype] || !tsPattern.MatchString(m.TS) {
		return extension.Observation{}, errSkip
	}
	thread := m.ThreadTS
	if thread == "" {
		thread = m.TS
	}
	if !tsPattern.MatchString(thread) {
		return extension.Observation{}, errSkip
	}
	p := MessagePayload{Team: s.Team, Channel: channel, Thread: thread, TS: m.TS, Root: thread == m.TS, User: m.User, BotID: m.BotID}
	occurred, _ := TSTime(m.TS)
	typ := TypeMessageHuman
	switch {
	case m.Subtype == "tombstone":
		typ, p.Deleted, p.User, p.BotID = TypeMessageDeleted, true, "", ""
	default:
		p.Text = m.Text
		if len(p.Text) > maxText {
			p.Text = p.Text[:maxText]
		}
		p.Mentions = mentions(p.Text)
		// Not file_share: Slack says it when it pushes a new message with a
		// file, and not when the message is read, so with it the scan after
		// a push handed the message on again (issue #1827). Files says it.
		if m.Subtype == "me_message" || m.Subtype == "thread_broadcast" {
			p.Subtype = m.Subtype
		}
		for i, f := range m.Files {
			if i >= 20 {
				break
			}
			p.Files = append(p.Files, f.inEvent())
		}
		if m.Edited != nil && tsPattern.MatchString(m.Edited.TS) {
			p.Edited = m.Edited.TS
			if t, ok := TSTime(m.Edited.TS); ok {
				occurred = t
			}
		}
		mark := markerOf(m.Metadata)
		switch {
		case mark != nil && from.ours:
			typ, p.Agent = TypeMessageAgent, mark
		case s.BotUser != "" && m.User == s.BotUser:
			// The app's own message without a marker (posted by other
			// tooling with this token): an agent note of no known Work.
			typ, p.Agent = TypeMessageAgent, &Agent{}
		case mark != nil || m.BotID != "" || m.Subtype == "bot_message" || systemUsers[m.User]:
			// Any app can send the marker; another's is a bot's message.
			typ = TypeMessageBot
		case m.User == "":
			return extension.Observation{}, errSkip
		}
		p.External = typ == TypeMessageHuman && from.external
	}
	data, err := json.Marshal(p)
	if err != nil {
		return extension.Observation{}, err
	}
	key := ThreadKey(channel, thread)
	item := itemID(channel, thread, m.TS)
	version := digest(typ, key, occurred.Format(time.RFC3339Nano), SchemaMessage, string(data))[:32]
	delivery := item + "@" + version
	e := domain.Event{ID: domain.ID("slack-" + digest(s.Namespace, delivery)[:40]), Type: typ, Source: s.Namespace, DeliveryID: delivery,
		OccurredAt: occurred, ReceivedAt: received.UTC(), CorrelationKey: &domain.CorrelationKey{Source: s.Namespace, ExternalID: key},
		Data: domain.Payload{Schema: SchemaMessage, Data: data}, RouteOnly: !s.Admits(p)}
	return extension.Observation{ID: item, Version: version, Event: e}, nil
}

// removedEvent is the direct, non-re-derivable deletion notice.
func removedEvent(s Settings, channel, thread, ts string, at, received time.Time) domain.Event {
	data, _ := json.Marshal(RemovedPayload{Team: s.Team, Channel: channel, Thread: thread, TS: ts})
	delivery := "removed/" + channel + "/" + ts
	return domain.Event{ID: domain.ID("slack-" + digest(s.Namespace, delivery)[:40]), Type: TypeMessageRemoved, Source: s.Namespace, DeliveryID: delivery,
		OccurredAt: at.UTC(), ReceivedAt: received.UTC(), CorrelationKey: &domain.CorrelationKey{Source: s.Namespace, ExternalID: ThreadKey(channel, thread)},
		Data: domain.Payload{Schema: SchemaRemoved, Data: data}}
}
