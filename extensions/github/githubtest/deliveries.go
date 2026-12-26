package githubtest

import (
	"bytes"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"time"
)

// HookTry is one try to deliver an event to a webhook, as GitHub lists them.
type HookTry struct {
	ID          int64
	GUID, Event string
	At          time.Time
	Again       bool // another try of an event sent before
	Code        int
	Status      string
	body        []byte
}

// SendHooks has the webhooks deliver over c from now on: what Deliver is
// given, the pings and the tries asked for again. Until it is called a hook
// only counts its pings.
func (s *Server) SendHooks(c *http.Client) { s.mu.Lock(); s.hookClient = c; s.mu.Unlock() }

// LoseHooks makes every try fail on its way, answered code and never reaching
// the hook's URL, until it is called with 0.
func (s *Server) LoseHooks(code int) { s.mu.Lock(); s.loseHooks = code; s.mu.Unlock() }

// Deliver sends event to every active hook that subscribes to it, once.
func (s *Server) Deliver(event, guid string, body []byte) {
	s.mu.Lock()
	for _, h := range s.hooks {
		if h.Active && slices.Contains(h.Events, event) {
			s.sendHook(h, HookTry{GUID: guid, Event: event, body: body})
		}
	}
	s.mu.Unlock()
	s.HooksSent()
}

// HooksSent waits for the tries under way to end.
func (s *Server) HooksSent() { s.sending.Wait() }

// sendHook makes a try in the background, as GitHub does. s.mu is held.
func (s *Server) sendHook(h *Hook, t HookTry) {
	if s.hookClient == nil {
		return
	}
	c, target, secret, lose := s.hookClient, h.URL, h.Secret, s.loseHooks
	t.ID, t.At = s.id(), s.now
	s.sending.Add(1)
	go func() {
		defer s.sending.Done()
		t.Code, t.Status = lose, "lost on its way"
		if lose == 0 {
			t.Code, t.Status = post(c, target, Sign(secret, t.Event, t.GUID, t.body), t.body)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		h.Tries = append(h.Tries, t)
		h.LastCode, h.LastMessage = t.Code, t.Status
	}()
}

func post(c *http.Client, target string, h http.Header, body []byte) (code int, status string) {
	req, err := http.NewRequest(http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return http.StatusBadGateway, "invalid URL"
	}
	req.Header = h
	res, err := c.Do(req)
	if err != nil {
		return http.StatusBadGateway, "failed to connect to host"
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, res.Body)
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		return res.StatusCode, "OK"
	}
	return res.StatusCode, "Invalid HTTP Response: " + strconv.Itoa(res.StatusCode)
}

var reHookTries = regexp.MustCompile(`^/hooks/([0-9]+)/deliveries(?:/([0-9]+)/attempts)?$`)

// triesKept is how long GitHub lists a try and can repeat it.
const triesKept = 72 * time.Hour

// hookTries answers for a hook's deliveries: the list, newest first, by
// cursor, and a request to repeat one. GitHub documents a 400 and a 422 for the
// list and not what a cursor it no longer has is answered: here it is a 422.
// s.mu is held.
func (s *Server) hookTries(r *http.Request, m []string) (int, any) {
	missing := map[string]any{"message": "Not Found"}
	at := slices.IndexFunc(s.hooks, func(h *Hook) bool { return strconv.FormatInt(h.ID, 10) == m[1] })
	if at < 0 {
		return http.StatusNotFound, missing
	}
	h := s.hooks[at]
	kept := slices.DeleteFunc(slices.Clone(h.Tries), func(t HookTry) bool { return s.now.Sub(t.At) >= triesKept })
	if m[2] != "" {
		n := slices.IndexFunc(kept, func(t HookTry) bool { return strconv.FormatInt(t.ID, 10) == m[2] })
		if r.Method != http.MethodPost || n < 0 {
			return http.StatusNotFound, missing
		}
		if s.refuseRepeats {
			return http.StatusForbidden, map[string]any{"message": "Resource not accessible by personal access token"}
		}
		t := kept[n]
		s.sendHook(h, HookTry{GUID: t.GUID, Event: t.Event, Again: true, body: t.body})
		return http.StatusAccepted, map[string]any{}
	}
	q := r.URL.Query()
	per, _ := strconv.Atoi(q.Get("per_page"))
	if per <= 0 {
		per = 30
	}
	if cursor := q.Get("cursor"); cursor != "" {
		n := slices.IndexFunc(kept, func(t HookTry) bool { return "v1_"+strconv.FormatInt(t.ID, 10) == cursor })
		if n < 0 {
			return http.StatusUnprocessableEntity, map[string]any{"message": "Validation Failed"}
		}
		kept = kept[:n+1]
	}
	list := []map[string]any{}
	for _, t := range slices.Backward(kept) {
		if len(list) == per {
			next := url.Values{"per_page": {strconv.Itoa(per)}, "cursor": {"v1_" + strconv.FormatInt(t.ID, 10)}}
			s.header = http.Header{"Link": {`<` + s.URL + r.URL.Path + "?" + next.Encode() + `>; rel="next"`}}
			break
		}
		list = append(list, map[string]any{"id": t.ID, "guid": t.GUID, "delivered_at": t.At, "redelivery": t.Again, "duration": 0.3, "status": t.Status, "status_code": t.Code, "event": t.Event, "action": nil})
	}
	return http.StatusOK, list
}

// RefuseRepeats makes asking for a delivery again forbidden, as for a token
// that may read a hook but not write it.
func (s *Server) RefuseRepeats(v bool) { s.mu.Lock(); s.refuseRepeats = v; s.mu.Unlock() }
