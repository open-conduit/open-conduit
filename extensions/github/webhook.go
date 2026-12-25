package github

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// ErrSignature means a delivery failed HMAC verification. Its body is never
// parsed or retained.
var ErrSignature = errors.New("github delivery signature rejected")

// MaxDeliveryBytes bounds a webhook body (GitHub caps payloads at 25 MiB).
const MaxDeliveryBytes = 25 << 20

var (
	eventName = regexp.MustCompile(`^[a-z_]{1,64}$`)
	guid      = regexp.MustCompile(`^[A-Za-z0-9-]{1,128}$`)
)

// signatureHeader is the header GitHub signs a delivery in.
const signatureHeader = "X-Hub-Signature-256"

// signed reports whether a request carries a signature at all. One that
// doesn't is refused before its secret is looked up.
func signed(h http.Header) bool { return h.Get(signatureHeader) != "" }

// VerifySignature checks X-Hub-Signature-256 (HMAC-SHA256 of the raw body) in
// constant time. An empty secret never verifies.
func VerifySignature(secret string, body []byte, header string) bool {
	if secret == "" {
		return false
	}
	sig, ok := strings.CutPrefix(header, "sha256=")
	if !ok {
		return false
	}
	want, err := hex.DecodeString(sig)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hmac.Equal(mac.Sum(nil), want)
}

// VerifyDelivery authenticates a raw webhook request and wraps it into the
// Delivery that Push accepts. This is the transport-authentication boundary;
// Push itself trusts its caller.
func VerifyDelivery(secret string, h http.Header, body []byte, received time.Time) (extension.Delivery, error) {
	if !VerifySignature(secret, body, h.Get(signatureHeader)) {
		return extension.Delivery{}, ErrSignature
	}
	event, id := h.Get("X-GitHub-Event"), h.Get("X-GitHub-Delivery")
	if !eventName.MatchString(event) || !guid.MatchString(id) || !json.Valid(body) {
		return extension.Delivery{}, extension.ErrInvalid
	}
	wrapped, err := json.Marshal(envelope{Event: event, Delivery: id, Payload: body})
	if err != nil {
		return extension.Delivery{}, extension.ErrInvalid
	}
	return extension.Delivery{ID: id, ReceivedAt: received.UTC(), ContentType: DeliveryContentType, Body: wrapped}, nil
}

// Routed is what a webhook route made of a verified delivery.
type Routed struct {
	// Entries is how many configured entries the delivery was for, each of
	// which accepted it. None is answered 421 Misdirected Request.
	Entries int
	// Duplicate is true when every one of them had already accepted it
	// (the same source and delivery ID, a sender's redelivery).
	Duplicate bool
	// Acknowledged answers a delivery that is for no entry 202 all the
	// same: the ping GitHub sends to an App's or organisation's webhook to
	// check its URL, which carries no repository.
	Acknowledged bool
}

// receipt is the JSON body of a 202.
type receipt struct {
	Entries   int  `json:"entries"`
	Duplicate bool `json:"duplicate"`
}

// WebhookHandler serves one repository's webhook route. It verifies the
// signature before parsing, then hands the delivery to push, which must
// durably accept it before returning (202). It never mounts management APIs
// or forwards credentials; listener and tunnel exposure belong to the host.
func WebhookHandler(secret func(context.Context) (string, error), push func(context.Context, extension.Delivery) error, now func() time.Time) http.Handler {
	return RoutedHandler(secret, func(ctx context.Context, d extension.Delivery) (Routed, error) {
		return Routed{Entries: 1}, push(ctx, d)
	}, now)
}

// RoutedHandler serves a webhook route whose deliveries route decides
// among entries. It verifies the signature before parsing (401 before any
// entry sees the delivery), then hands the delivery to route, which must
// durably accept it in every entry it is for before returning. It answers
// 202 with a receipt ({"entries": n, "duplicate": bool}) once every entry
// accepted, 421 when the delivery is for no entry (so the sender's delivery
// log shows the misroute), and 503 when an entry didn't accept it, so the
// sender redelivers and the entries that had accepted deduplicate.
func RoutedHandler(secret func(context.Context) (string, error), route func(context.Context, extension.Delivery) (Routed, error), now func() time.Time) http.Handler {
	if now == nil {
		now = time.Now
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, MaxDeliveryBytes+1))
		if err != nil || len(body) > MaxDeliveryBytes {
			http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
			return
		}
		if !signed(r.Header) {
			http.Error(w, "signature rejected", http.StatusUnauthorized)
			return
		}
		key, err := secret(extension.WithDeliveryCheck(r.Context()))
		if err != nil {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		d, err := VerifyDelivery(key, r.Header, body, extension.WebhookReceivedAt(r, now))
		switch {
		case errors.Is(err, ErrSignature):
			http.Error(w, "signature rejected", http.StatusUnauthorized)
			return
		case err != nil:
			http.Error(w, "invalid delivery", http.StatusBadRequest)
			return
		}
		routed, err := route(r.Context(), d)
		switch {
		case err != nil:
			// Not acknowledged. GitHub redelivers only when asked to, so
			// reconcile recovers the state.
			http.Error(w, "not accepted", extension.WebhookRefusal(err))
			return
		case routed.Entries == 0 && !routed.Acknowledged:
			http.Error(w, "no configured entry is for this delivery", http.StatusMisdirectedRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(receipt{Entries: routed.Entries, Duplicate: routed.Duplicate})
	})
}
