package emailtest

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Platform is a hosted platform's own mail service, written from the interface
// the docs give (architecture/email-extension.md) and not from the extension's
// code: it hands messages to a daemon and sends the ones it is given.
type Platform struct {
	// URL is the entry's platform.url.
	URL    string
	secret string
	now    func() time.Time
	http   *httptest.Server

	mu       sync.Mutex
	messages map[string][]byte // handed over, by ID
	sent     map[string]Sent   // by the daemon's ID
	order    []string
	asked    int
	answer   func(Sent) (status int, body string, lost bool)
}

// Sent is a message the daemon asked for to be sent.
type Sent struct {
	ID      string   `json:"id"`
	From    string   `json:"from"`
	To      []string `json:"to"`
	Message []byte   `json:"message"`
}

// StartPlatform runs a platform until Close. now is its clock.
func StartPlatform(secret string, now func() time.Time) *Platform {
	p := &Platform{secret: secret, now: now, messages: map[string][]byte{}, sent: map[string]Sent{}}
	p.http = httptest.NewServer(http.HandlerFunc(p.serve))
	p.URL = p.http.URL + "/mail/v1"
	return p
}

// Close stops the platform.
func (p *Platform) Close() { p.http.Close() }

func sign(secret, method, path, at string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "v1\n%s\n%s\n%s\n%s", method, path, at, body)
	return "v1=" + hex.EncodeToString(mac.Sum(nil))
}

// Answer sets how the platform answers the messages it is given: lost is that
// it takes the message and closes the connection. nil has it take them all.
func (p *Platform) Answer(fn func(Sent) (status int, body string, lost bool)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.answer = fn
}

// Sent are the messages the platform sent, each once, in order.
func (p *Platform) Sent() []Sent {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []Sent
	for _, id := range p.order {
		out = append(out, p.sent[id])
	}
	return out
}

// Asked is how many times the daemon asked for a message to be sent.
func (p *Platform) Asked() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.asked
}

func (p *Platform) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	at := r.Header.Get("X-Open-Conduit-Timestamp")
	seconds, err := strconv.ParseInt(at, 10, 64)
	if off := p.now().Sub(time.Unix(seconds, 0)); err != nil || off > 5*time.Minute || off < -5*time.Minute ||
		!hmac.Equal([]byte(r.Header.Get("X-Open-Conduit-Signature")), []byte(sign(p.secret, r.Method, r.URL.EscapedPath(), at, body))) {
		http.Error(w, "bad signature", http.StatusUnauthorized)
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	id, one := strings.CutPrefix(r.URL.Path, "/mail/v1/messages/")
	switch {
	case r.Method == http.MethodGet && one:
		raw, ok := p.messages[id]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "message/rfc822")
		_, _ = w.Write(raw)
	case r.Method == http.MethodPost && r.URL.Path == "/mail/v1/messages":
		var s Sent
		if err := json.Unmarshal(body, &s); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		p.asked++
		status, out, lost := http.StatusOK, "{}", false
		if p.answer != nil {
			status, out, lost = p.answer(s)
		}
		if _, known := p.sent[s.ID]; !known && status < 300 {
			p.sent[s.ID] = s
			p.order = append(p.order, s.ID)
		}
		if lost {
			panic(http.ErrAbortHandler)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, out)
	default:
		http.NotFound(w, r)
	}
}

// Mail is a message the platform took from elsewhere.
type Mail struct {
	ID, RcptTo, MailFrom string
	// SPF and DKIM are the domains each check passed for, "" for none.
	SPF, DKIM string
	Raw       []byte
}

// HandOver gives a message to the daemon at its /email/<scope>/<entry>, and
// answers the status and the JSON it gave back.
func (p *Platform) HandOver(daemon, path string, m Mail) (int, map[string]any, error) {
	p.mu.Lock()
	p.messages[m.ID] = m.Raw
	p.mu.Unlock()
	body := map[string]any{"id": m.ID, "rcpt_to": m.RcptTo, "mail_from": m.MailFrom, "received_at": p.now().UTC().Format(time.RFC3339), "message": m.Raw}
	if m.SPF != "" {
		body["spf"] = map[string]any{"result": "pass", "domain": m.SPF}
	}
	if m.DKIM != "" {
		body["dkim"] = []any{map[string]any{"result": "pass", "domain": m.DKIM}}
	}
	data, err := json.Marshal(body)
	if err != nil {
		return 0, nil, err
	}
	return p.Post(daemon, path, data)
}

// Post makes a signed request of a body.
func (p *Platform) Post(daemon, path string, data []byte) (int, map[string]any, error) {
	u, err := url.JoinPath(daemon, path)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequest(http.MethodPost, u, bytes.NewReader(data))
	if err != nil {
		return 0, nil, err
	}
	at := strconv.FormatInt(p.now().Unix(), 10)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Open-Conduit-Timestamp", at)
	req.Header.Set("X-Open-Conduit-Signature", sign(p.secret, http.MethodPost, path, at, data))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out, nil
}
