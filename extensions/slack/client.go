package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SecretFunc resolves a connection secret by name (a key of the connection's
// secret_refs). It must never log or return the reference.
type SecretFunc func(ctx context.Context, name string) (string, error)

// ErrCredential is returned for a missing, invalid or revoked bot token. It
// never carries the reference or the value.
var ErrCredential = errors.New("slack credential unavailable")

// RateLimitError means Slack rate limited a Web API method for this app; calls
// to that method are refused locally until Until, without reaching the network.
type RateLimitError struct {
	Method string
	Until  time.Time
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("slack rate limit on %s until %s", e.Method, e.Until.UTC().Format(time.RFC3339))
}

// APIError is a Slack Web API refusal (`ok: false`). Code is Slack's error
// name, sanitized; Detail is what Slack said about it (its
// response_metadata messages, such as which block it refused and why),
// sanitized and bounded. The response body itself is never retained.
type APIError struct{ Method, Code, Detail string }

func (e *APIError) Error() string { return "slack " + e.Method + ": " + e.Code }

// saidOf is a refusal in one line: Slack's error name and, when it gave one,
// its reason.
func saidOf(code, detail string) string {
	if detail == "" {
		return code
	}
	return code + " (" + detail + ")"
}

// The Web API methods that post a message and change one in place.
const (
	methodPost   = "chat.postMessage"
	methodUpdate = "chat.update"
)

// messageGone reports whether Slack refused a call because the message it
// names, or its channel, was deleted: nothing is left to change, and asking
// again changes nothing.
func messageGone(err error) bool {
	var a *APIError
	return errors.As(err, &a) && (a.Code == "message_not_found" || a.Code == "channel_not_found")
}

// ambiguousCodes are the errors Slack documents as a passing fault of its
// own, not an answer to the request: internal_error and fatal_error may
// come after part of the operation succeeded. no_ts is this client's, for a
// post Slack accepted without saying where it is.
var ambiguousCodes = map[string]bool{"service_unavailable": true, "internal_error": true, "fatal_error": true, "no_ts": true}

// refusedBy returns Slack's definitive refusal of a call: nothing was done,
// and asking again changes nothing. A passing fault (ambiguousCodes) is not
// one: whether the call took effect is unknown, as when its answer is lost.
func refusedBy(err error) (*APIError, bool) {
	var a *APIError
	if !errors.As(err, &a) || ambiguousCodes[a.Code] {
		return nil, false
	}
	return a, true
}

// StatusError is a non-2xx HTTP answer that was not a rate limit.
type StatusError struct {
	Method string
	Status int
}

func (e *StatusError) Error() string { return fmt.Sprintf("slack %s: http %d", e.Method, e.Status) }

// IsCode reports whether err is a Slack refusal with that error name.
func IsCode(err error, code string) bool {
	var a *APIError
	return errors.As(err, &a) && a.Code == code
}

var safeCode = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)

// detail keeps what Slack said about a refusal: at most five messages,
// each printable ASCII and at most 300 bytes.
func detail(messages []string) string {
	var out []string
	for _, m := range messages {
		if len(out) == 5 {
			break
		}
		m = strings.Map(func(r rune) rune {
			if r < 0x20 || r > 0x7e {
				return -1
			}
			return r
		}, m)
		if len(m) > 300 {
			m = m[:300]
		}
		if m = strings.TrimSpace(m); m != "" {
			out = append(out, m)
		}
	}
	return strings.Join(out, "; ")
}

// ClientOptions tune the client.
type ClientOptions struct {
	HTTP *http.Client
	Now  func() time.Time
}

// Client calls the Slack Web API with the connection's bot token. A method
// Slack rate limits (HTTP 429 with Retry-After) is paused for this client;
// its calls then fail locally with RateLimitError until the limit lifts.
type Client struct {
	api     string
	secrets SecretFunc
	http    *http.Client
	now     func() time.Time

	mu     sync.Mutex
	tokens map[string]string // by secret name
	paused map[string]time.Time
	// self is the last auth.test answer and when it was read (Self).
	self   Identity
	selfAt time.Time
	// selfRetry is when identity may ask again after a failure.
	selfRetry time.Time
	// names are people's names as UserName last read them.
	names map[string]userName
}

// selfTTL bounds how long Self answers from memory.
const selfTTL = 10 * time.Minute

// nameTTL bounds how long UserName answers from memory, and nameRetry how
// long a failed lookup waits before it is tried again.
const (
	nameTTL   = time.Hour
	nameRetry = 5 * time.Minute
)

// userName is what users.info last said of a person: their name, and
// whether the latest read, at at, failed. A failed read keeps the name an
// earlier one gave.
type userName struct {
	name   string
	at     time.Time
	failed bool
}

// NewClient binds connection config to a secret resolver.
func NewClient(c ConnectionConfig, secrets SecretFunc, o ClientOptions) (*Client, error) {
	if secrets == nil || c.APIURL == "" {
		return nil, errors.New("slack client: config and secrets are required")
	}
	if o.HTTP == nil {
		o.HTTP = &http.Client{Timeout: 30 * time.Second}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Client{api: c.APIURL, secrets: secrets, http: o.HTTP, now: o.Now, tokens: map[string]string{}, paused: map[string]time.Time{}}, nil
}

func (c *Client) bearer(ctx context.Context, name string, refresh bool) (string, error) {
	c.mu.Lock()
	if t := c.tokens[name]; !refresh && t != "" {
		c.mu.Unlock()
		return t, nil
	}
	c.mu.Unlock()
	t, err := c.secrets(ctx, name)
	if err != nil || strings.TrimSpace(t) == "" {
		return "", ErrCredential
	}
	t = strings.TrimSpace(t)
	c.mu.Lock()
	c.tokens[name] = t
	c.mu.Unlock()
	return t, nil
}

func (c *Client) pausedFor(method string) *RateLimitError {
	c.mu.Lock()
	defer c.mu.Unlock()
	until, ok := c.paused[method]
	if !ok {
		return nil
	}
	if !c.now().Before(until) {
		delete(c.paused, method)
		return nil
	}
	return &RateLimitError{Method: method, Until: until}
}

func (c *Client) pause(method string, until time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if prev, ok := c.paused[method]; ok && !until.After(prev) {
		return
	}
	c.paused[method] = until
}

// PausedUntil reports the latest active method pause (for doctor).
func (c *Client) PausedUntil() (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var until time.Time
	for _, u := range c.paused {
		if c.now().Before(u) && u.After(until) {
			until = u
		}
	}
	return until, !until.IsZero()
}

// credentialCodes are Slack refusals meaning the token cannot be used. Any
// of them may be a token replaced since it was read, so each has the
// reference read again.
var credentialCodes = map[string]bool{"invalid_auth": true, "not_authed": true, "token_revoked": true, "token_expired": true, "account_inactive": true}

// call invokes a Web API method. Reads send form fields; writes send JSON.
// A credential refusal re-resolves the token once, so a rotated reference
// takes effect without a restart.
func (c *Client) call(ctx context.Context, method string, form url.Values, body any, out any) error {
	return c.callWith(ctx, SecretBotToken, method, form, body, out)
}

func (c *Client) callWith(ctx context.Context, secret, method string, form url.Values, body any, out any) error {
	return c.callHeaders(ctx, secret, method, form, body, out, nil)
}

// callHeaders is callWith that also returns the successful response's
// headers (auth.test reports granted scopes in X-OAuth-Scopes).
func (c *Client) callHeaders(ctx context.Context, secret, method string, form url.Values, body any, out any, headers *http.Header) error {
	if limit := c.pausedFor(method); limit != nil {
		return limit
	}
	refused := ""
	for attempt := 0; attempt < 2; attempt++ {
		token, err := c.bearer(ctx, secret, attempt > 0)
		if err != nil {
			return err
		}
		if token == refused {
			return ErrCredential // the reference still holds the token Slack refused
		}
		var req *http.Request
		if body != nil {
			data, err := json.Marshal(body)
			if err != nil {
				return err
			}
			req, err = http.NewRequestWithContext(ctx, http.MethodPost, c.api+"/"+method, bytes.NewReader(data))
			if err != nil {
				return err
			}
			req.Header.Set("Content-Type", "application/json; charset=utf-8")
		} else {
			req, err = http.NewRequestWithContext(ctx, http.MethodPost, c.api+"/"+method, strings.NewReader(form.Encode()))
			if err != nil {
				return err
			}
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := c.http.Do(req)
		if err != nil {
			return err
		}
		data, err := io.ReadAll(io.LimitReader(res.Body, 32<<20))
		res.Body.Close()
		if err != nil {
			return err
		}
		if res.StatusCode == http.StatusTooManyRequests {
			return c.limited(method, res.Header)
		}
		if res.StatusCode < 200 || res.StatusCode > 299 {
			return &StatusError{Method: method, Status: res.StatusCode}
		}
		var envelope struct {
			OK               bool   `json:"ok"`
			Error            string `json:"error"`
			ResponseMetadata struct {
				Messages []string `json:"messages"`
			} `json:"response_metadata"`
		}
		if err := json.Unmarshal(data, &envelope); err != nil {
			return &StatusError{Method: method, Status: res.StatusCode}
		}
		if !envelope.OK {
			code := envelope.Error
			if !safeCode.MatchString(code) {
				code = "unknown"
			}
			if code == "ratelimited" {
				until := c.now().Add(time.Minute)
				c.pause(method, until)
				return &RateLimitError{Method: method, Until: until}
			}
			if credentialCodes[code] {
				refused = token
				continue
			}
			return &APIError{Method: method, Code: code, Detail: detail(envelope.ResponseMetadata.Messages)}
		}
		if headers != nil {
			*headers = res.Header.Clone()
		}
		if out != nil {
			return json.Unmarshal(data, out)
		}
		return nil
	}
	return ErrCredential
}

// Metadata is Slack message metadata. An agent reply carries the
// discoverable marker here (MarkerEventType), invisible to readers.
type Metadata struct {
	EventType    string          `json:"event_type"`
	EventPayload json.RawMessage `json:"event_payload,omitempty"`
}

// File is all that a message's Event keeps of a shared file (SharedFile is the
// file as Slack gives it).
type File struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
	// NotFound is that Slack can't find the file, as once it is deleted. It is
	// left out for any other, whose message stays the observation it was before
	// this was kept.
	NotFound bool `json:"not_found,omitempty"`
}

// Message is a Slack message as the Web API and the Events API present it.
type Message struct {
	Type    string `json:"type,omitempty"`
	Subtype string `json:"subtype,omitempty"`
	User    string `json:"user,omitempty"`
	// UserTeam is the author's own workspace, and Team theirs too when
	// UserTeam is left out (external).
	UserTeam    string `json:"user_team,omitempty"`
	Team        string `json:"team,omitempty"`
	BotID       string `json:"bot_id,omitempty"`
	Text        string `json:"text,omitempty"`
	TS          string `json:"ts"`
	ThreadTS    string `json:"thread_ts,omitempty"`
	ReplyCount  int    `json:"reply_count,omitempty"`
	LatestReply string `json:"latest_reply,omitempty"`
	Edited      *struct {
		User string `json:"user,omitempty"`
		TS   string `json:"ts"`
	} `json:"edited,omitempty"`
	Files    []SharedFile `json:"files,omitempty"`
	Metadata *Metadata    `json:"metadata,omitempty"`
	// Username is the name a bot message was posted under, when it set
	// one. It is display only: it never says who posted the message.
	Username string `json:"username,omitempty"`
	// Blocks are the message's layout (a prompt's buttons), as posted.
	Blocks []map[string]any `json:"blocks,omitempty"`
}

type listing struct {
	Messages         []Message `json:"messages"`
	HasMore          bool      `json:"has_more"`
	ResponseMetadata struct {
		NextCursor string `json:"next_cursor"`
	} `json:"response_metadata"`
}

// History reads one page of a channel's top-level messages in [oldest,
// latest], newest first, with message metadata. next is empty on the last page.
func (c *Client) History(ctx context.Context, channel, oldest, latest, cursor string, limit int) ([]Message, string, error) {
	form := url.Values{"channel": {channel}, "inclusive": {"true"}, "include_all_metadata": {"true"}, "limit": {strconv.Itoa(limit)}}
	if oldest != "" {
		form.Set("oldest", oldest)
	}
	if latest != "" {
		form.Set("latest", latest)
	}
	if cursor != "" {
		form.Set("cursor", cursor)
	}
	var out listing
	if err := c.call(ctx, "conversations.history", form, nil, &out); err != nil {
		return nil, "", err
	}
	next := out.ResponseMetadata.NextCursor
	if !out.HasMore {
		next = ""
	}
	return out.Messages, next, nil
}

// Replies reads one page of a thread (its parent first), with metadata.
func (c *Client) Replies(ctx context.Context, channel, thread, oldest, latest, cursor string, limit int) ([]Message, string, error) {
	form := url.Values{"channel": {channel}, "ts": {thread}, "inclusive": {"true"}, "include_all_metadata": {"true"}, "limit": {strconv.Itoa(limit)}}
	if oldest != "" {
		form.Set("oldest", oldest)
	}
	if latest != "" {
		form.Set("latest", latest)
	}
	if cursor != "" {
		form.Set("cursor", cursor)
	}
	var out listing
	if err := c.call(ctx, "conversations.replies", form, nil, &out); err != nil {
		return nil, "", err
	}
	next := out.ResponseMetadata.NextCursor
	if !out.HasMore {
		next = ""
	}
	return out.Messages, next, nil
}

// maxThreadPages bounds one thread read (200 messages a page), and
// maxThreadMessages the same read at any page size.
const (
	maxThreadPages    = 50
	maxThreadMessages = maxThreadPages * 200
)

// ErrThreadTooLong means a thread exceeded the bounded read.
var ErrThreadTooLong = errors.New("slack thread exceeds the bounded read")

// Thread reads a whole thread up to latest (inclusive), following cursors.
// It returns the number of API calls made. An unfinished read is an error,
// never a short success; the messages beside it are those read before it.
func (c *Client) Thread(ctx context.Context, channel, thread, oldest, latest string) ([]Message, int, error) {
	var out []Message
	cursor := ""
	for calls := 1; calls <= maxThreadPages; calls++ {
		page, next, err := c.Replies(ctx, channel, thread, oldest, latest, cursor, 200)
		if err != nil {
			return out, calls, err
		}
		out = append(out, page...)
		if next == "" {
			return out, calls, nil
		}
		cursor = next
	}
	return out, maxThreadPages, ErrThreadTooLong
}

// Post is chat.postMessage into a thread with metadata.
type Post struct {
	Channel   string    `json:"channel"`
	ThreadTS  string    `json:"thread_ts,omitempty"`
	Text      string    `json:"text"`
	Broadcast bool      `json:"reply_broadcast,omitempty"`
	Metadata  *Metadata `json:"metadata,omitempty"`
	// Blocks, when set, lay the message out (a prompt's buttons); Text is
	// then its notification and accessibility text.
	Blocks []json.RawMessage `json:"blocks,omitempty"`
	// Links are not unfurled: a reply never creates follow-up previews.
	UnfurlLinks bool `json:"unfurl_links"`
	UnfurlMedia bool `json:"unfurl_media"`
	// Username and IconEmoji or IconURL post the message under a binding's
	// own name and icon (chat:write.customize); empty posts as the app.
	Username  string `json:"username,omitempty"`
	IconEmoji string `json:"icon_emoji,omitempty"`
	IconURL   string `json:"icon_url,omitempty"`
}

// PostMessage posts and returns the new message's ts.
func (c *Client) PostMessage(ctx context.Context, p Post) (string, error) {
	_, ts, err := c.PostMessageIn(ctx, p)
	return ts, err
}

// PostMessageIn posts and returns the channel the message is in and its
// ts. Posted to a person's user ID, the message goes to the app's direct
// message with them, and the channel is that DM's (D…).
func (c *Client) PostMessageIn(ctx context.Context, p Post) (channel, ts string, err error) {
	var out struct {
		Channel string `json:"channel"`
		TS      string `json:"ts"`
	}
	if err := c.call(ctx, methodPost, nil, p, &out); err != nil {
		return "", "", err
	}
	if out.TS == "" {
		return "", "", &APIError{Method: methodPost, Code: "no_ts"}
	}
	if out.Channel == "" {
		out.Channel = p.Channel
	}
	return out.Channel, out.TS, nil
}

// Permalink is a link to a message (chat.getPermalink), for a person to
// open it from elsewhere.
func (c *Client) Permalink(ctx context.Context, channel, ts string) (string, error) {
	var out struct {
		Permalink string `json:"permalink"`
	}
	if err := c.call(ctx, "chat.getPermalink", url.Values{"channel": {channel}, "message_ts": {ts}}, nil, &out); err != nil {
		return "", err
	}
	return out.Permalink, nil
}

// Update is a new text and layout for a message the app posted
// (chat.update). Its metadata (the marker) is kept, since it is omitted.
type Update struct {
	Channel string            `json:"channel"`
	TS      string            `json:"ts"`
	Text    string            `json:"text"`
	Blocks  []json.RawMessage `json:"blocks"`
}

// UpdateMessage replaces a posted message's text and blocks.
func (c *Client) UpdateMessage(ctx context.Context, u Update) error {
	return c.call(ctx, methodUpdate, nil, u, nil)
}

type reaction struct {
	Channel   string `json:"channel"`
	Timestamp string `json:"timestamp"`
	Name      string `json:"name"`
}

// AddReaction adds the app's reaction name to a message (reactions.add).
// One already there is not an error.
func (c *Client) AddReaction(ctx context.Context, channel, ts, name string) error {
	err := c.call(ctx, "reactions.add", nil, reaction{channel, ts, name}, nil)
	var a *APIError
	if errors.As(err, &a) && a.Code == "already_reacted" {
		return nil
	}
	return err
}

// RemoveReaction removes the app's reaction name from a message
// (reactions.remove). One not there is not an error.
func (c *Client) RemoveReaction(ctx context.Context, channel, ts, name string) error {
	err := c.call(ctx, "reactions.remove", nil, reaction{channel, ts, name}, nil)
	var a *APIError
	if errors.As(err, &a) && a.Code == "no_reaction" {
		return nil
	}
	return err
}

// Ephemeral is a message only User sees, in a channel's thread.
type Ephemeral struct {
	Channel  string `json:"channel"`
	User     string `json:"user"`
	ThreadTS string `json:"thread_ts,omitempty"`
	Text     string `json:"text"`
}

// PostEphemeral shows one person a message in a channel (chat.postEphemeral).
func (c *Client) PostEphemeral(ctx context.Context, e Ephemeral) error {
	return c.call(ctx, "chat.postEphemeral", nil, e, nil)
}

// Identity is what auth.test reports for the bot token. Scopes are the
// token's granted scopes (the X-OAuth-Scopes header); nil when Slack did not
// report them.
type Identity struct {
	Team   string `json:"team_id"`
	User   string `json:"user_id"`
	BotID  string `json:"bot_id"`
	TeamNm string `json:"team"`
	// Enterprise is the Enterprise Grid organisation of the workspace, ""
	// for none.
	Enterprise string   `json:"enterprise_id"`
	Scopes     []string `json:"-"`
}

// OpenConnection asks for a Socket Mode WebSocket URL with the app-level
// token (apps.connections.open, scope connections:write).
func (c *Client) OpenConnection(ctx context.Context) (string, error) {
	var out struct {
		URL string `json:"url"`
	}
	if err := c.callWith(ctx, SecretAppToken, "apps.connections.open", url.Values{}, nil, &out); err != nil {
		return "", err
	}
	if out.URL == "" {
		return "", &APIError{Method: "apps.connections.open", Code: "no_url"}
	}
	return out.URL, nil
}

// AuthTest verifies the token (doctor's connection test).
func (c *Client) AuthTest(ctx context.Context) (Identity, error) {
	var out Identity
	var headers http.Header
	err := c.callHeaders(ctx, SecretBotToken, "auth.test", url.Values{}, nil, &out, &headers)
	if err == nil && headers != nil {
		if raw := headers.Get("X-OAuth-Scopes"); raw != "" {
			out.Scopes = []string{}
			for _, s := range strings.Split(raw, ",") {
				if s = strings.TrimSpace(s); s != "" {
					out.Scopes = append(out.Scopes, s)
				}
			}
		}
	}
	return out, err
}

// Self is the bot token's identity and granted scopes, read with auth.test
// and kept for selfTTL, so a post that needs a scope is checked before it
// is made without a call per post.
func (c *Client) Self(ctx context.Context) (Identity, error) { return c.selfWithin(ctx, selfTTL) }

// selfWithin is Self from an answer less than ttl old; 0 always asks Slack.
func (c *Client) selfWithin(ctx context.Context, ttl time.Duration) (Identity, error) {
	c.mu.Lock()
	if !c.selfAt.IsZero() && c.now().Sub(c.selfAt) < ttl {
		id := c.self
		c.mu.Unlock()
		return id, nil
	}
	c.mu.Unlock()
	return c.readSelf(ctx)
}

// readSelf is Self asked of Slack now, and kept.
func (c *Client) readSelf(ctx context.Context) (Identity, error) {
	id, err := c.AuthTest(ctx)
	if err != nil {
		return id, err
	}
	c.mu.Lock()
	c.self, c.selfAt = id, c.now()
	c.mu.Unlock()
	return id, nil
}

// UserName is the name a person goes by in the workspace (users.info, with
// users:read): their display name, else their full name, else their user
// name. It is kept for nameTTL. When it can't be read, the name last read
// ("" for none) stands for nameRetry, so a person nobody can name costs one
// call in a while.
func (c *Client) UserName(ctx context.Context, user string) string {
	c.mu.Lock()
	known, ok := c.names[user]
	c.mu.Unlock()
	keep := nameTTL
	if known.failed {
		keep = nameRetry
	}
	if ok && c.now().Sub(known.at) < keep {
		return known.name
	}
	var out struct {
		User struct {
			Name     string `json:"name"`
			RealName string `json:"real_name"`
			Profile  struct {
				DisplayName string `json:"display_name"`
				RealName    string `json:"real_name"`
			} `json:"profile"`
		} `json:"user"`
	}
	name := ""
	if err := c.call(ctx, "users.info", url.Values{"user": {user}}, nil, &out); err == nil {
		for _, n := range []string{out.User.Profile.DisplayName, out.User.Profile.RealName, out.User.RealName, out.User.Name} {
			if n = strings.TrimSpace(n); n != "" {
				name = n
				break
			}
		}
	}
	c.mu.Lock()
	if c.names == nil {
		c.names = map[string]userName{}
	}
	failed := name == ""
	if failed {
		name = known.name
	}
	c.names[user] = userName{name: name, at: c.now(), failed: failed}
	c.mu.Unlock()
	return name
}

// KnownName is the name UserName last read for a person, "" for none. It
// calls nothing.
func (c *Client) KnownName(user string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.names[user].name
}

// Grants reports whether the identity's token was granted scope. Scopes
// Slack did not report are not granted.
func (id Identity) Grants(scope string) bool {
	for _, s := range id.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// Channel is a conversation the bot is a member of.
type Channel struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	IsPrivate bool   `json:"is_private"`
}

// Channels lists the public and private channels the bot is a member of
// (users.conversations; channels:read and groups:read), at most 1000.
// truncated says the bot is in more than that: what was read is returned,
// not an error.
func (c *Client) Channels(ctx context.Context) (all []Channel, truncated bool, err error) {
	cursor := ""
	for page := 0; page < 5; page++ {
		form := url.Values{"types": {"public_channel,private_channel"}, "exclude_archived": {"true"}, "limit": {"200"}}
		if cursor != "" {
			form.Set("cursor", cursor)
		}
		var out struct {
			Channels []Channel `json:"channels"`
			Meta     struct {
				Next string `json:"next_cursor"`
			} `json:"response_metadata"`
		}
		if err := c.call(ctx, "users.conversations", form, nil, &out); err != nil {
			return nil, false, err
		}
		all = append(all, out.Channels...)
		if cursor = out.Meta.Next; cursor == "" {
			return all, false, nil
		}
	}
	return all, true, nil
}

// DirectMessage is one of the app's direct messages and the person it is
// with.
type DirectMessage struct {
	ID   string `json:"id"`
	User string `json:"user"`
}

// DirectMessages lists the app's open direct messages (users.conversations
// of type im; im:read), following cursors for at most maxPages pages of
// 200, and the number of API calls made. truncated says the listing went
// on past maxPages: what was read is returned, not an error.
func (c *Client) DirectMessages(ctx context.Context, maxPages int) (out []DirectMessage, calls int, truncated bool, err error) {
	cursor := ""
	for calls = 1; calls <= maxPages; calls++ {
		form := url.Values{"types": {"im"}, "exclude_archived": {"true"}, "limit": {"200"}}
		if cursor != "" {
			form.Set("cursor", cursor)
		}
		var page struct {
			Channels []DirectMessage `json:"channels"`
			Meta     struct {
				Next string `json:"next_cursor"`
			} `json:"response_metadata"`
		}
		if err := c.call(ctx, "users.conversations", form, nil, &page); err != nil {
			return nil, calls, false, err
		}
		out = append(out, page.Channels...)
		if cursor = page.Meta.Next; cursor == "" {
			return out, calls, false, nil
		}
	}
	return out, maxPages, true, nil
}

// UploadURL reserves a file upload (files.getUploadURLExternal; files:write):
// the URL to send its content to and the file's ID. A reserved file nobody
// completes is never shared.
func (c *Client) UploadURL(ctx context.Context, filename string, length int) (uploadURL, fileID string, err error) {
	var out struct {
		UploadURL string `json:"upload_url"`
		FileID    string `json:"file_id"`
	}
	form := url.Values{"filename": {filename}, "length": {strconv.Itoa(length)}}
	if err := c.call(ctx, "files.getUploadURLExternal", form, nil, &out); err != nil {
		return "", "", err
	}
	u, perr := url.Parse(out.UploadURL)
	if perr != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" || !slackIDPattern.MatchString(out.FileID) {
		return "", "", &APIError{Method: "files.getUploadURLExternal", Code: "no_upload_url"}
	}
	return out.UploadURL, out.FileID, nil
}

// SendUpload sends a reserved file's content to its upload URL. The URL is
// already signed, so it is sent no token.
func (c *Client) SendUpload(ctx context.Context, uploadURL string, content io.Reader, size int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL, content)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", "application/octet-stream")
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16))
	res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return &StatusError{Method: "upload", Status: res.StatusCode}
	}
	return nil
}

// CompleteUpload shares a reserved, sent file in a thread under title
// (files.completeUploadExternal; files:write).
func (c *Client) CompleteUpload(ctx context.Context, fileID, title, channel, thread string) error {
	files, err := json.Marshal([]map[string]string{{"id": fileID, "title": title}})
	if err != nil {
		return err
	}
	form := url.Values{"files": {string(files)}, "channel_id": {channel}, "thread_ts": {thread}}
	return c.call(ctx, "files.completeUploadExternal", form, nil, nil)
}
