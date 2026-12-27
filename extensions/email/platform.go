package email

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// platform is the transport of an entry on a hosted platform, whose own mail
// service receives and sends. It hands each message to the daemon in a signed
// request (Handover, HandoverHandler), and takes the daemon's in requests signed
// the same way: POST <url>/messages to send one (Dispatch), and GET
// <url>/messages/<id> to read one again.
type platform struct {
	url    string
	secret func(context.Context) (string, error)
	http   *http.Client
	now    func() time.Time
}

// Headers of a request between a platform and the daemon, either way.
const (
	// TimestampHeader is when the request was signed, in seconds since 1970.
	TimestampHeader = "X-Open-Conduit-Timestamp"
	// SignatureHeader is its signature (Sign).
	SignatureHeader = "X-Open-Conduit-Signature"
)

const (
	// maxSkew is how far a request's timestamp may be from when it arrived.
	maxSkew = 5 * time.Minute
	// MaxHandover bounds a platform's request, which carries the message in
	// base64: a message of about 7.4 MiB.
	MaxHandover = 10 << 20
	signVersion = "v1"
)

// Sign is a request's SignatureHeader: "v1=" and the hex HMAC-SHA256, keyed with
// the connection's signing_secret, of
//
//	v1 \n <method> \n <path> \n <timestamp> \n <body>
//
// where path is the URL's path as it is configured (/email/<scope>/<entry> for a
// request to the daemon), and timestamp the TimestampHeader's value.
func Sign(secret, method, path, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	for _, part := range []string{signVersion, method, path, timestamp} {
		mac.Write([]byte(part))
		mac.Write([]byte{'\n'})
	}
	mac.Write(body)
	return signVersion + "=" + hex.EncodeToString(mac.Sum(nil))
}

// Verify reports whether a request signed at timestamp and received at at is
// one the secret's holder made lately.
func Verify(secret, method, path, timestamp, signature string, body []byte, at time.Time) bool {
	return secret != "" && signedLately(timestamp, at) && hmac.Equal([]byte(signature), []byte(Sign(secret, method, path, timestamp, body)))
}

// signedLately reports whether a request's timestamp is about when it arrived.
func signedLately(timestamp string, at time.Time) bool {
	seconds, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return false
	}
	off := at.Sub(time.Unix(seconds, 0))
	return off <= maxSkew && off >= -maxSkew
}

// Handover is a message a platform hands to the daemon.
type Handover struct {
	// ID is the platform's own for the message: the same each time it hands it
	// over, and what the daemon asks for it again by.
	ID string `json:"id"`
	// RcptTo is the address the platform took it at: the envelope's RCPT TO.
	// It must be one of the entry's addresses.
	RcptTo string `json:"rcpt_to"`
	// MailFrom is the envelope's MAIL FROM, "" for a bounce's empty one.
	MailFrom string `json:"mail_from"`
	// ReceivedAt is when the platform took it.
	ReceivedAt time.Time `json:"received_at"`
	// Verdicts are the platform's checks. The daemon doesn't make its own.
	Verdicts
	// Message is the message as it came, headers and all, in base64.
	Message []byte `json:"message"`
}

var handoverID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,199}$`)

// HandoverDelivery is a platform's request as the entry's source takes it, once
// its signature is checked.
func HandoverDelivery(h Handover, received time.Time) (extension.Delivery, error) {
	body, err := json.Marshal(h)
	return handoverDelivery("platform:"+h.ID, body, received), err
}

func handoverDelivery(id string, body []byte, received time.Time) extension.Delivery {
	return extension.Delivery{ID: id, ReceivedAt: received, ContentType: contentMessage, Body: body}
}

// readHandover reads a platform's request whose signature has been checked.
func readHandover(body []byte, received time.Time) (arrival, error) {
	var h Handover
	if err := strict(body, &h); err != nil {
		return arrival{}, err
	}
	to := canonicalAddress(h.RcptTo)
	switch {
	case !handoverID.MatchString(h.ID):
		return arrival{}, errors.New("id must be letters, digits, dots, dashes and underscores, at most 200")
	case to == "":
		return arrival{}, errors.New("rcpt_to must be the address the message was taken at")
	case len(h.Message) == 0:
		return arrival{}, errors.New("message must be the raw message, in base64")
	}
	if h.ReceivedAt.IsZero() {
		h.ReceivedAt = received
	}
	return arrival{raw: h.Message, ref: "platform:" + h.ID, at: h.ReceivedAt, rcptTo: to, mailFrom: &h.MailFrom, verdicts: &h.Verdicts, handedOver: true}, nil
}

// HandoverAnswer is the daemon's answer to a Handover it has kept.
type HandoverAnswer struct {
	// Message is the daemon's name for the message.
	Message string `json:"message"`
	// Heard says whether it may start Work or wake it, and Reason and Detail
	// why not.
	Heard  bool   `json:"heard"`
	Reason string `json:"reason,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// handler serves a platform's POST /email/<scope>/<entry>: 202 with a
// HandoverAnswer once the message is kept, whether or not it is heard, 401 for
// a request that isn't signed as it should be, 400 for one that isn't a
// Handover, 413 for one over MaxHandover, 421 for an address the entry doesn't
// list, and 503 when the platform should hand it over again.
func (e *entry) handler(p *platform) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, MaxHandover+1))
		if err != nil {
			http.Error(w, "unreadable body", http.StatusBadRequest)
			return
		}
		if len(body) > MaxHandover {
			http.Error(w, "message too large", http.StatusRequestEntityTooLarge)
			return
		}
		received := extension.WebhookReceivedAt(r, e.x.now)
		timestamp, signature := r.Header.Get(TimestampHeader), r.Header.Get(SignatureHeader)
		// The secret is looked up only for a request that says it is signed.
		if signature == "" || !signedLately(timestamp, received) {
			http.Error(w, "the request isn't signed, or was signed over 5 minutes ago", http.StatusUnauthorized)
			return
		}
		secret, err := p.secret(extension.WithDeliveryCheck(r.Context()))
		if err != nil {
			http.Error(w, "signing secret unavailable", http.StatusServiceUnavailable)
			return
		}
		if !Verify(secret, http.MethodPost, "/"+e.name, timestamp, signature, body, received) {
			http.Error(w, "the request isn't signed with the entry's signing_secret", http.StatusUnauthorized)
			return
		}
		a, err := readHandover(body, received)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if !e.settings().Owns(a.rcptTo) {
			http.Error(w, "the entry's addresses don't list "+a.rcptTo, http.StatusMisdirectedRequest)
			return
		}
		answer, err := e.receive(r.Context(), handoverDelivery(a.ref, body, received))
		if err != nil {
			http.Error(w, "not accepted", extension.WebhookRefusal(err))
			return
		}
		out, _ := json.Marshal(answer)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write(append(out, '\n'))
	})
}

// receive delivers a platform's message to the host, which answers once its
// Event is kept.
func (e *entry) receive(ctx context.Context, d extension.Delivery) (HandoverAnswer, error) {
	var accepted []domain.AcceptedEvent
	var err error
	if e.x.h.DeliverAdded == nil {
		return HandoverAnswer{}, extension.ErrUnsupported
	}
	if accepted, _, err = e.x.h.DeliverAdded(ctx, e.name, d); err != nil {
		return HandoverAnswer{}, err
	}
	var p MessagePayload
	if len(accepted) != 1 || json.Unmarshal(accepted[0].Event.Data.Data, &p) != nil {
		return HandoverAnswer{}, errors.New("email: a message was accepted as something else")
	}
	return HandoverAnswer{Message: p.Message, Heard: p.Heard, Reason: p.Reason, Detail: p.Detail}, nil
}

// Dispatch is a message the daemon hands to a platform to send.
type Dispatch struct {
	// ID is the same each time the daemon asks for the message to be sent:
	// the platform sends it once.
	ID string `json:"id"`
	// From is the envelope's MAIL FROM and To its RCPT TO, copies included.
	From string   `json:"from"`
	To   []string `json:"to"`
	// Message is the message to send as it is, in base64.
	Message []byte `json:"message"`
}

// DispatchAnswer is a platform's answer to a Dispatch: with a 2xx, the
// Message-ID the message goes out under when the platform's mail service gives
// it another, and with a 4xx, what is wrong with it.
type DispatchAnswer struct {
	MessageID string `json:"message_id,omitempty"`
	Error     string `json:"error,omitempty"`
}

func (*platform) repeats() bool { return true }
func (*platform) close()        {}

// call makes a signed request to the platform and reads up to limit of its
// answer.
func (p *platform) call(ctx context.Context, method, path string, body []byte, limit int64) (status int, answer []byte, err error) {
	secret, err := p.secret(ctx)
	if err != nil {
		return 0, nil, err
	}
	u, err := url.Parse(p.url + path)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	at := strconv.FormatInt(p.now().Unix(), 10)
	req.Header.Set(TimestampHeader, at)
	req.Header.Set(SignatureHeader, Sign(secret, method, u.EscapedPath(), at, body))
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := p.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	answer, err = io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err == nil && int64(len(answer)) > limit {
		err = fmt.Errorf("email: the platform's answer is over %d bytes", limit)
	}
	return res.StatusCode, answer, err
}

func (p *platform) send(ctx context.Context, o outgoing, commit func() error) (sent, error) {
	d := Dispatch{ID: outKey(o.ID), From: o.From, Message: o.Raw}
	for _, to := range append(append([]Person{}, o.To...), o.Cc...) {
		d.To = append(d.To, to.Address)
	}
	body, err := json.Marshal(d)
	if err != nil {
		return sent{}, err
	}
	if err := commit(); err != nil {
		return sent{}, &notSentError{codeUnreachable, "the daemon couldn't keep a record of the message"}
	}
	status, raw, err := p.call(ctx, http.MethodPost, "/messages", body, 1<<20)
	var known *mailError
	if errors.As(err, &known) {
		return sent{}, &notSentError{known.Code, known.Detail}
	} else if err != nil {
		return sent{}, errAnswerLost
	}
	var answer DispatchAnswer
	_ = json.Unmarshal(raw, &answer)
	switch {
	case status >= 200 && status < 300:
		if ids := messageIDs("<" + strings.Trim(answer.MessageID, "<> ") + ">"); len(ids) > 0 {
			return sent{messageID: ids[0]}, nil
		}
		return sent{}, nil
	case status == http.StatusTooManyRequests || status >= 500:
		return sent{}, &notSentError{codeTemporary, fmt.Sprintf("the platform's mail service asked to try later (http %d)", status)}
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return sent{}, &notSentError{codePlatform, fmt.Sprintf("the platform's mail service refused the daemon's request (http %d): check signing_secret", status)}
	}
	if answer.Error == "" {
		answer.Error = fmt.Sprintf("http %d", status)
	}
	return sent{}, &refusedError{clean(answer.Error, 300)}
}

func (p *platform) raw(ctx context.Context, r record) ([]byte, error) {
	id, ok := strings.CutPrefix(r.Ref, "platform:")
	if !ok {
		return nil, errGone
	}
	status, raw, err := p.call(ctx, http.MethodGet, "/messages/"+id, nil, MaxMessage)
	switch {
	case err != nil:
		return nil, err
	case status == http.StatusOK:
		return raw, nil
	case status == http.StatusNotFound || status == http.StatusGone:
		return nil, errGone
	}
	return nil, &mailError{codePlatform, fmt.Sprintf("the platform's mail service didn't give the message (http %d)", status)}
}

// checkID names no message, so a platform that takes the daemon's signature
// answers that it has none.
const checkID = "open-conduit-check"

func (p *platform) check(ctx context.Context) (string, error) {
	status, _, err := p.call(ctx, http.MethodGet, "/messages/"+checkID, nil, MaxMessage)
	switch {
	case err != nil:
		return "", err
	case status == http.StatusNotFound || status == http.StatusGone || status == http.StatusOK:
		return "the platform's mail service takes the daemon's signature", nil
	}
	return "", &mailError{codePlatform, fmt.Sprintf("the platform's mail service refused the daemon's request (http %d)", status)}
}
