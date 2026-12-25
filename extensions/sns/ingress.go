package sns

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
)

// Event families: an alarm going into each of its states, and any other
// notification a topic carries.
const (
	TypeAlarmFired        = "sns.alarm.fired"
	TypeAlarmOK           = "sns.alarm.ok"
	TypeAlarmInsufficient = "sns.alarm.insufficient_data"
	TypeMessage           = "sns.message"
)

// Payload schemas.
const (
	SchemaAlarm   = "sns.alarm.v1"
	SchemaMessage = "sns.message.v1"
)

// Loss is every family's declared loss limitation.
const Loss = "SNS sends a message once and keeps no history to read it back from. While the daemon can't be reached it tries again under the subscription's delivery policy (by default three times in about a minute, at most for an hour), and then drops it."

// Families declares the ingress's families.
func Families() []extension.EventFamily {
	var out []extension.EventFamily
	for _, t := range []string{TypeAlarmFired, TypeAlarmOK, TypeAlarmInsufficient, TypeMessage} {
		out = append(out, extension.EventFamily{Type: t, Loss: Loss})
	}
	return out
}

// AlarmPayload is SchemaAlarm. State, Title, URL and Body are the fields
// every executor's own renderer shows, so an agent reads the whole alarm
// whichever one runs it; the rest are for a route, a script or a query.
type AlarmPayload struct {
	State string `json:"state"`
	// Title is the alarm's name.
	Title string `json:"title"`
	// URL is the alarm in the CloudWatch console.
	URL string `json:"url,omitempty"`
	// Body describes the alarm in Markdown (alarm.text).
	Body      string `json:"body"`
	ARN       string `json:"arn"`
	Region    string `json:"region"`
	Account   string `json:"account"`
	OldState  string `json:"old_state,omitempty"`
	ChangedAt string `json:"changed_at"`
	Topic     string `json:"topic"`
	MessageID string `json:"message_id"`
	// Alarm is what CloudWatch sent, whole.
	Alarm json.RawMessage `json:"alarm"`
}

// MessagePayload is SchemaMessage: a notification that isn't an alarm (a
// budget, an EventBridge rule, plain text).
type MessagePayload struct {
	// Title is the notification's subject, or else names its topic.
	Title string `json:"title"`
	// Body is the message, cut at maxMessageBody.
	Body string `json:"body"`
	// Message is the whole message when Body is cut.
	Message   string `json:"message,omitempty"`
	Topic     string `json:"topic"`
	MessageID string `json:"message_id"`
}

// maxMessageBody bounds what a turn is shown of a message, which may be
// 256 KB.
const maxMessageBody = 16 << 10

// ContentType wraps a verified notification at the HTTP boundary.
const ContentType = "application/vnd.open-conduit.sns-notification+json"

// notification is a verified Notification, as the handler hands it to
// ingress.
type notification struct {
	Topic   string `json:"topic"`
	Subject string `json:"subject,omitempty"`
	Message string `json:"message"`
	SentAt  string `json:"sent_at"`
}

// Ingress is an entry's push ingress. Its families are one-shot, so
// Reconcile returns an empty complete snapshot.
type Ingress struct {
	Namespace string
	Now       func() time.Time
}

var _ extension.Ingress = (*Ingress)(nil)

func (in *Ingress) Spec() extension.IngressSpec { return extension.IngressSpec{Families: Families()} }

// Push turns one verified notification into its Event. Its delivery ID is
// SNS's MessageId, which every retry repeats, so a retry is the first
// delivery again.
func (in *Ingress) Push(_ context.Context, src extension.Source, d extension.Delivery) (extension.PushResult, error) {
	var n notification
	if src.Namespace != in.Namespace || d.ContentType != ContentType || !messageIDPattern.MatchString(d.ID) ||
		strictJSON(d.Body, &n) != nil || !topicPattern.MatchString(n.Topic) {
		return extension.PushResult{}, extension.ErrInvalid
	}
	received := d.ReceivedAt
	if received.IsZero() {
		received = in.Now()
	}
	received = received.UTC()
	sent := received
	if t, err := time.Parse(time.RFC3339, n.SentAt); err == nil {
		sent = t.UTC()
	}
	e := domain.Event{ID: domain.ID("sns-" + digest(in.Namespace, d.ID)[:40]), Source: in.Namespace, DeliveryID: d.ID, OccurredAt: sent, ReceivedAt: received}
	thread, payload := "", any(nil)
	if a, ok := parseAlarm(n.Message); ok {
		e.Type = map[string]string{stateAlarm: TypeAlarmFired, stateOK: TypeAlarmOK, stateInsufficient: TypeAlarmInsufficient}[a.NewStateValue]
		e.OccurredAt, e.Data.Schema = a.changed(sent), SchemaAlarm
		_, region, account := a.place()
		thread = AlarmThread(a.AlarmARN)
		p := AlarmPayload{State: a.NewStateValue, Title: a.AlarmName, URL: a.consoleURL(), Body: a.text(e.OccurredAt), ARN: a.AlarmARN, Region: region, Account: account,
			OldState: a.OldStateValue, ChangedAt: e.OccurredAt.Format(time.RFC3339Nano), Topic: n.Topic, MessageID: d.ID, Alarm: json.RawMessage(n.Message)}
		if !extension.DisplayURL(p.URL) {
			p.URL = ""
		}
		payload = p
	} else {
		e.Type, e.Data.Schema = TypeMessage, SchemaMessage
		thread = "message/" + d.ID
		p := MessagePayload{Title: strings.TrimSpace(n.Subject), Body: clip(n.Message, maxMessageBody), Topic: n.Topic, MessageID: d.ID}
		if p.Title == "" {
			p.Title = "A message from the " + topicName(n.Topic) + " topic"
		}
		if p.Body != n.Message {
			p.Message = n.Message
		}
		payload = p
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return extension.PushResult{}, extension.ErrInvalid
	}
	e.CorrelationKey = &domain.CorrelationKey{Source: in.Namespace, ExternalID: thread}
	e.Data.Data = data
	return extension.PushResult{Events: []domain.Event{e}}, nil
}

// maxThread bounds an ARN used as a correlation key as it is. A longer one
// (an alarm's name may be 255 characters of up to four bytes) goes by its
// digest.
const maxThread = 512

// AlarmThread is the correlation external ID of an alarm's Events: its ARN,
// which stays the same however often the alarm fires.
func AlarmThread(arn string) string {
	if len(arn) > maxThread {
		return "alarm/" + digest(arn)[:32]
	}
	return arn
}

// topicName is the last part of a topic's ARN.
func topicName(arn string) string { return arn[strings.LastIndex(arn, ":")+1:] }

// Reconcile has nothing to read: SNS keeps no history of what it sent.
func (in *Ingress) Reconcile(_ context.Context, scan extension.Scan) (extension.Snapshot, error) {
	if scan.Source.Namespace != in.Namespace {
		return extension.Snapshot{}, extension.ErrInvalid
	}
	return extension.Snapshot{ScanID: "none", Complete: true}, nil
}

// Token is an entry's URL token: an HMAC of its webhook secret over its
// namespace, so it is the same across restarts and rotating the secret
// revokes the URL. SNS's signature proves that AWS sent a message and not
// whose topic it is from (anyone with an AWS account can subscribe a URL
// they know to a topic of their own), so the token is what keeps other
// people's topics out.
func Token(secret, namespace string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(namespace))
	return hex.EncodeToString(mac.Sum(nil))[:32]
}

// digest is a hex SHA-256 of the parts, each length-prefixed.
func digest(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = fmt.Fprintf(h, "%d:%s", len(p), p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// MaxBody bounds a request's body. SNS sends at most 256 KB of message,
// which its JSON can escape to more.
const MaxBody = 1 << 20

// ErrCredential reports an unavailable webhook secret.
var ErrCredential = errors.New("sns: webhook secret unavailable")

// Handler serves POST /<token> for one entry (the caller strips the entry's
// mount). It checks the token before it reads the body or asks SNS for
// anything, then the message's signature, and only then acts on it.
type Handler struct {
	Namespace string
	Client    *Client
	// Secret is the entry's webhook secret.
	Secret func(context.Context) (string, error)
	// Push accepts a notification durably.
	Push func(context.Context, extension.Delivery) error
	// Subscribed records that a topic's subscription was confirmed (true)
	// or that the topic was unsubscribed.
	Subscribed func(ctx context.Context, topic string, confirmed bool) error
	// DryRun confirms no subscription, since that changes something in AWS.
	DryRun bool
	Log    *slog.Logger
	Now    func() time.Time
}

// ServeHTTP answers 200 once a notification is durably accepted or a
// subscription confirmed; 404 for a wrong token; 400 for a body that isn't
// an SNS message; 401 for one AWS didn't sign; 422 for one the host will
// never accept. SNS drops a message on those, and sends it again on a 503:
// the secret or SNS itself was unavailable, or the host didn't accept it.
func (h Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	secret, err := h.Secret(extension.WithDeliveryCheck(r.Context()))
	if err != nil || secret == "" {
		http.Error(w, "webhook secret unavailable", http.StatusServiceUnavailable)
		return
	}
	if !hmac.Equal([]byte(strings.Trim(r.URL.Path, "/")), []byte(Token(secret, h.Namespace))) {
		http.NotFound(w, r)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxBody+1))
	if err != nil {
		http.Error(w, "unreadable body", http.StatusBadRequest)
		return
	}
	if len(body) > MaxBody {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return
	}
	if r.Header.Get("X-Amz-Sns-Rawdelivery") == "true" {
		// A raw message has no envelope and so no signature to check.
		h.refuse(w, errors.New("raw message delivery is on: turn it off for this subscription, since raw messages aren't signed"), http.StatusBadRequest)
		return
	}
	m, err := ParseMessage(body)
	if err != nil {
		h.refuse(w, err, http.StatusBadRequest)
		return
	}
	if err := h.Client.Verify(r.Context(), m); err != nil {
		h.refuse(w, err, statusOf(err))
		return
	}
	switch m.Type {
	case messageSubscribe:
		if h.DryRun {
			h.refuse(w, fmt.Errorf("dry run: the subscription of %s isn't confirmed", m.TopicARN), http.StatusServiceUnavailable)
			return
		}
		if err := h.Client.Confirm(r.Context(), m); err != nil {
			h.refuse(w, fmt.Errorf("could not confirm the subscription of %s: %w", m.TopicARN, err), statusOf(err))
			return
		}
		h.Log.Info("confirmed a topic's subscription", "source", h.Namespace, "topic", m.TopicARN)
		h.record(r.Context(), m.TopicARN, true)
	case messageUnsubscribe:
		// Its SubscribeURL would subscribe the topic again, which whoever
		// unsubscribed it didn't ask for.
		h.Log.Info("a topic was unsubscribed", "source", h.Namespace, "topic", m.TopicARN)
		h.record(r.Context(), m.TopicARN, false)
	case messageNotification:
		n := notification{Topic: m.TopicARN, Message: m.Message, SentAt: m.Timestamp}
		if m.Subject != nil {
			n.Subject = *m.Subject
		}
		raw, _ := json.Marshal(n)
		if err := h.Push(r.Context(), extension.Delivery{ID: m.MessageID, ReceivedAt: extension.WebhookReceivedAt(r, h.Now), ContentType: ContentType, Body: raw}); err != nil {
			http.Error(w, notAccepted(err), extension.WebhookRefusal(err))
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

// record keeps what doctor shows of a topic. The subscription itself is
// SNS's, so failing to keep it is logged and changes no answer.
func (h Handler) record(ctx context.Context, topic string, confirmed bool) {
	if err := h.Subscribed(ctx, topic, confirmed); err != nil {
		h.Log.Warn("a topic's subscription wasn't recorded, so doctor won't show it", "source", h.Namespace, "topic", topic, "error", err)
	}
}

// refuse answers a message this doesn't take, and logs why: SNS shows its
// sender nothing, so the log is where someone setting a topic up can look.
func (h Handler) refuse(w http.ResponseWriter, err error, status int) {
	h.Log.Warn("refused an SNS message", "source", h.Namespace, "status", status, "reason", err.Error())
	http.Error(w, err.Error(), status)
}

func statusOf(err error) int {
	if errors.Is(err, ErrSignature) {
		return http.StatusUnauthorized
	}
	return http.StatusServiceUnavailable
}

// notAccepted is the body answering a notification the host didn't accept:
// its protocol code when the host authored one, which is safe to show.
func notAccepted(err error) string {
	if code := protocol.ErrorCode(err); code != "" {
		return "not accepted: " + code
	}
	return "not accepted"
}
