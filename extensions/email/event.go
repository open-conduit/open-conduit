package email

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// Event families. Whose a message is is in the type, so a Wait can leave out
// automatic mail and the entry's own without a payload predicate.
const (
	// TypeMessageHuman is a person's message, heard or not.
	TypeMessageHuman = "email.message.human"
	// TypeMessageAuto is an automatic answer, a bounce, a mailing list's
	// message: mail no person wrote to the entry. It is heard only when the
	// entry hears automatic mail (Admit.Automatic).
	TypeMessageAuto = "email.message.auto"
	// TypeMessageAgent is the entry's own: an agent's answer, or anything
	// else sent from one of its addresses.
	TypeMessageAgent = "email.message.agent"
)

// SchemaMessage is every family's payload (MessagePayload).
const SchemaMessage = "email.message.v1"

// Loss is the families' declared loss limitation. A message never changes, so
// there is no state to reconcile: each is taken in once, from where the last
// one was, and kept until the host has accepted it.
const Loss = "a mailbox is read on from the last message taken in, so what arrives while the daemon is down is read when it is back, unless it is deleted or moved out of the folder first; a platform sends a message again until the daemon accepts it, for as long as the platform keeps trying"

// Families declares every ingress family.
func Families() []extension.EventFamily {
	return []extension.EventFamily{{Type: TypeMessageHuman, Loss: Loss}, {Type: TypeMessageAuto, Loss: Loss}, {Type: TypeMessageAgent, Loss: Loss}}
}

// Agent is which attempt wrote an answer.
type Agent struct {
	Work      string `json:"work,omitempty"`
	Execution string `json:"execution,omitempty"`
}

// MessagePayload is the SchemaMessage payload: a message, and what the entry
// made of it when it was taken in.
type MessagePayload struct {
	// Message names it to the email tools.
	Message string `json:"message"`
	// MessageID is its Message-ID, without the angle brackets.
	MessageID string `json:"message_id,omitempty"`
	Thread    string `json:"thread"`
	// First is that it began the thread.
	First bool `json:"first,omitempty"`
	// Address is the entry's address it was sent to, or from.
	Address string   `json:"address"`
	From    Person   `json:"from"`
	To      []Person `json:"to,omitempty"`
	Cc      []Person `json:"cc,omitempty"`
	Subject string   `json:"subject,omitempty"`
	// SentAt is when the sender says they wrote it.
	SentAt string `json:"sent_at,omitempty"`
	Text   string `json:"text,omitempty"`
	// TextBytes is how long the text is when Text is only its beginning.
	TextBytes int    `json:"text_bytes,omitempty"`
	Files     []File `json:"files,omitempty"`
	// Heard is that it may start Work and wake it. Reason and Detail say why
	// not.
	Heard  bool   `json:"heard"`
	Reason string `json:"reason,omitempty"`
	Detail string `json:"detail,omitempty"`
	// TiedBy is the check that ties it to its sender's domain, dkim or spf,
	// "" when none did.
	TiedBy string `json:"tied_by,omitempty"`
	// Agent is set on an answer an agent of this daemon wrote.
	Agent *Agent `json:"agent,omitempty"`
}

var (
	threadKey      = regexp.MustCompile(`^thread/([0-9a-f]{32})$`)
	reopenedKey    = regexp.MustCompile(`^(thread/[0-9a-f]{32})/reopened/m-[0-9a-f]{24}$`)
	messagePattern = regexp.MustCompile(`^m-[0-9a-f]{24}$`)
)

// ThreadKey is the correlation identity of a thread within a namespace.
func ThreadKey(thread string) string { return "thread/" + thread }

// ParseThreadKey is the thread a ThreadKey names.
func ParseThreadKey(key string) (thread string, ok bool) {
	m := threadKey.FindStringSubmatch(key)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// ReopenedKey is the one key of a conversation that message opened in a thread
// whose last one had ended. The thread's own key stays with the Work that ended
// and leads to this one. No message carries it.
func ReopenedKey(thread, message string) string { return ThreadKey(thread) + "/reopened/" + message }

// ParseOwnedKey is the thread a key of a conversation's names: a ThreadKey or
// a ReopenedKey.
func ParseOwnedKey(key string) (thread string, ok bool) {
	if m := reopenedKey.FindStringSubmatch(key); m != nil {
		key = m[1]
	}
	return ParseThreadKey(key)
}

// event is a message's Event. It is made from the entry's record of the
// message alone, so it is the same however often it is made.
func event(namespace string, r record) (domain.Event, error) {
	data, err := json.Marshal(r.MessagePayload)
	if err != nil {
		return domain.Event{}, err
	}
	return domain.Event{ID: eventID(namespace, r.Message), Type: r.Kind, Source: namespace, DeliveryID: "message/" + r.Message,
		OccurredAt: r.Arrived, ReceivedAt: r.Arrived, CorrelationKey: &domain.CorrelationKey{Source: namespace, ExternalID: ThreadKey(r.Thread)},
		Data: domain.Payload{Schema: SchemaMessage, Data: data}, RouteOnly: !r.Heard || r.Erased}, nil
}

// eventID is the ID of a message's Event.
func eventID(namespace, message string) domain.ID {
	return domain.ID("email-" + digest(namespace, message)[:40])
}

func digest(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		fmt.Fprintf(h, "%d:%s|", len(p), p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func stamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
