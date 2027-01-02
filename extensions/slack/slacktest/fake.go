// Package slacktest is an in-memory fake of the Slack Web API, Events API
// deliveries and interactivity requests (button presses over HTTP) for
// tests. It implements only what the Slack extension calls:
// conversations.history, conversations.replies, chat.postMessage,
// chat.update, reactions.add and reactions.remove, the external file upload,
// the download of a file from its private URL, files.info and auth.test, with
// cursor pagination, message metadata, edits, deletions
// (tombstones for parents with replies), 429 rate limits and injected faults.
// It is test support only; nothing in production imports it.
package slacktest

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/extensions/slack"
)

// Server is the fake. URL is the Web API base (a connection's api_url).
type Server struct {
	URL  string
	Team string
	srv  *httptest.Server

	mu      sync.Mutex
	now     time.Time
	tokens  map[string]bool
	refusal string
	refused int
	// unreadable is the error a channel's reads, or a thread's
	// ("channel/ts"), are refused with (RefuseReads).
	unreadable map[string]string
	// unlisted is the error listing the app's direct messages is refused
	// with (RefuseDirectList).
	unlisted string
	botUser  string
	botID    string
	// enterprise is the workspace's Enterprise Grid organisation, "" for
	// none.
	enterprise string
	channels   map[string][]*slack.Message
	calls      map[string]int
	limits     map[string][2]int // method -> {retry-after seconds, remaining 429s}
	onePage    map[string]int    // method -> messages in its last answer (OnePage)
	postMode   string
	// updateMode is the next chat.update's fault (FailNextUpdate).
	updateMode string
	events     int

	noMeta    bool
	scopes    []string          // nil: the manifest's
	members   map[string]string // channel ID -> name the bot is a member of
	appTokens map[string]bool
	sockets   []*socket
	connects  int
	envelopes int
	acks      map[string]bool
	ephemeral []slack.Ephemeral
	// posted keeps each posted message's blocks byte for byte, by ts.
	posted    map[string][]json.RawMessage
	listLimit int                 // users.conversations page size override (0: the request's)
	reactions map[string][]string // channel/ts -> the app's reactions, in order added
	updates   int

	// names are users.info's display names, by user ID.
	names map[string]string

	connected    map[string]bool    // channels shared through Slack Connect
	files        map[string]*upload // reserved and attached files by ID
	fileSeq      int
	downloads    map[string]int // by file ID
	completeMode string
	// reserveCode is the next files.getUploadURLExternal's error.
	reserveCode string
}

// upload is a file reserved with files.getUploadURLExternal, or attached by a
// person (Attach).
type upload struct {
	Name    string
	Length  int
	Content []byte
	Sent    bool
	Shared  bool
}

// FailNextComplete makes the next files.completeUploadExternal misbehave as
// FailNextPost does: "lost" shares the file and then answers 500;
// "refuse:<code>" answers ok:false without sharing it.
func (s *Server) FailNextComplete(mode string) { s.mu.Lock(); s.completeMode = mode; s.mu.Unlock() }

// FailNextReserve makes the next files.getUploadURLExternal answer ok:false
// with code.
func (s *Server) FailNextReserve(code string) { s.mu.Lock(); s.reserveCode = code; s.mu.Unlock() }

// Uploads returns the thread's messages that share a file.
func (s *Server) Uploads(channel, thread string) []slack.Message {
	var out []slack.Message
	for _, m := range s.Thread(channel, thread) {
		if len(m.Files) > 0 {
			out = append(out, m)
		}
	}
	return out
}

// FileContent is a reserved file's content as sent to its upload URL.
func (s *Server) FileContent(id string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.files[id]
	if !ok || !f.Sent {
		return nil, false
	}
	return append([]byte(nil), f.Content...), true
}

// Attach attaches a file to the message ts as its author would, and returns
// the file's ID. Its content is served at its private URL to a token with
// files:read; any other request is sent to sign in at the workspace's own
// address, as Slack was seen to do (issue #1601).
func (s *Server) Attach(channel, ts, name, mimetype string, content []byte) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.newFile(&upload{Name: name, Length: len(content), Content: content, Sent: true, Shared: true})
	s.attach(channel, ts, s.shared(id, mimetype))
	return id
}

// AttachFile attaches a file the message ts carries exactly as given, such as
// one kept outside Slack or since deleted.
func (s *Server) AttachFile(channel, ts string, f slack.SharedFile) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attach(channel, ts, f)
}

// Connect shares a channel with another workspace through Slack Connect, where
// Slack pushes a file as no more than its ID and returns the whole of it when
// its message is read: https://docs.slack.dev/apis/slack-connect/
func (s *Server) Connect(channel string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.connected == nil {
		s.connected = map[string]bool{}
	}
	s.connected[channel] = true
}

// pushed is m as an event in channel carries it.
func (s *Server) pushed(channel string, m slack.Message) slack.Message {
	if s.connected[channel] {
		m.Files = append([]slack.SharedFile(nil), m.Files...)
		for i, f := range m.Files {
			m.Files[i] = slack.SharedFile{File: slack.File{ID: f.ID}, Mode: "file_access", Access: "check_file_info"}
		}
	}
	return m
}

// fileInfo answers files.info with the file as a message carries it.
func (s *Server) fileInfo(id string) apiAnswer {
	if !s.granted(slack.FilesReadScope) {
		return apiAnswer{"ok": false, "error": "missing_scope", "needed": slack.FilesReadScope}
	}
	for _, messages := range s.channels {
		for _, m := range messages {
			for _, f := range m.Files {
				if f.ID == id && s.files[id] != nil {
					return apiAnswer{"ok": true, "file": f}
				}
			}
		}
	}
	return apiAnswer{"ok": false, "error": "file_not_found"}
}

// DeleteFile deletes a file of the message ts, which stays, and leaves what
// Slack was seen to leave (issue #1601): the file's ID and that it isn't found,
// on a message that isn't marked as edited.
func (s *Server) DeleteFile(channel, ts, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.files, id)
	m := s.find(channel, ts)
	if m == nil {
		return
	}
	m.Files = append([]slack.SharedFile(nil), m.Files...)
	for i, f := range m.Files {
		if f.ID == id {
			m.Files[i] = slack.SharedFile{File: slack.File{ID: id}, Access: "file_not_found"}
		}
	}
}

// Downloads counts the times a file's content was served.
func (s *Server) Downloads(id string) int { s.mu.Lock(); defer s.mu.Unlock(); return s.downloads[id] }

func (s *Server) attach(channel, ts string, f slack.SharedFile) {
	if m := s.find(channel, ts); m != nil {
		m.Files = append(m.Files, f)
	}
}

func (s *Server) newFile(f *upload) string {
	if s.files == nil {
		s.files = map[string]*upload{}
	}
	s.fileSeq++
	id := fmt.Sprintf("F%08d", s.fileSeq)
	s.files[id] = f
	return id
}

// shared is a file the fake holds, as a message carries it.
func (s *Server) shared(id, mimetype string) slack.SharedFile {
	f := s.files[id]
	link := strings.TrimSuffix(s.URL, "/api") + "/files-pri/" + id
	return slack.SharedFile{File: slack.File{ID: id, Name: f.Name}, Mimetype: mimetype, Size: int64(f.Length), Mode: "hosted",
		URLPrivate: link, URLPrivateDownload: link + "?download=1"}
}

// download serves a file's content at its private URL.
func (s *Server) download(w http.ResponseWriter, r *http.Request, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l, ok := s.limits["files-pri"]; ok && l[1] > 0 {
		s.limits["files-pri"] = [2]int{l[0], l[1] - 1}
		w.Header().Set("Retry-After", strconv.Itoa(l[0]))
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	if !s.tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")] || !s.granted(slack.FilesReadScope) {
		http.Redirect(w, r, "https://fake.slack.com/?redir="+url.QueryEscape(r.URL.Path), http.StatusFound)
		return
	}
	f, ok := s.files[id]
	if !ok || !f.Sent {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if s.downloads == nil {
		s.downloads = map[string]int{}
	}
	s.downloads[id]++
	w.Header().Set("Content-Type", http.DetectContentType(f.Content))
	_, _ = w.Write(f.Content)
}

// Reactions are the app's reactions on the message ts in channel.
func (s *Server) Reactions(channel, ts string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.reactions[channel+"/"+ts]...)
}

// SetUserName gives a user the display name users.info answers with.
func (s *Server) SetUserName(user, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.names == nil {
		s.names = map[string]string{}
	}
	s.names[user] = name
}

// Updates counts the chat.update calls that changed a message.
func (s *Server) Updates() int { s.mu.Lock(); defer s.mu.Unlock(); return s.updates }

// SetListLimit makes users.conversations answer at most n conversations a
// page, whatever the request's limit (0: the request's).
func (s *Server) SetListLimit(n int) { s.mu.Lock(); s.listLimit = n; s.mu.Unlock() }

// PostedBlocks are a posted message's blocks exactly as chat.postMessage
// received them.
func (s *Server) PostedBlocks(ts string) []json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.posted[ts]
}

// Ephemerals are the messages shown to one person (chat.postEphemeral).
func (s *Server) Ephemerals() []slack.Ephemeral {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]slack.Ephemeral(nil), s.ephemeral...)
}

// Press is the block_actions payload of user pressing the button
// actionID (carrying value) on the message ts in channel's thread, as
// Slack sends it over Socket Mode.
func (s *Server) Press(channel, thread, ts, user, actionID, value string) []byte {
	s.mu.Lock()
	at := s.tick()
	s.mu.Unlock()
	body, _ := json.Marshal(map[string]any{"type": "block_actions", "team": map[string]any{"id": s.Team}, "user": map[string]any{"id": user},
		"container": map[string]any{"type": "message", "channel_id": channel, "message_ts": ts, "thread_ts": thread},
		"actions":   []map[string]any{{"type": "button", "action_id": actionID, "value": value, "action_ts": at}}})
	return body
}

// New starts a fake workspace accepting the given bot tokens.
func New(team string, tokens ...string) *Server {
	s := &Server{Team: team, now: time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC), tokens: map[string]bool{}, botUser: "UBOT", botID: "BAPP",
		channels: map[string][]*slack.Message{}, calls: map[string]int{}, limits: map[string][2]int{}, onePage: map[string]int{}, appTokens: map[string]bool{}, acks: map[string]bool{}}
	for _, t := range tokens {
		s.tokens[t] = true
	}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	s.URL = s.srv.URL + "/api"
	return s
}

// grants are the bot token's scopes.
func (s *Server) grants() []string {
	if s.scopes == nil {
		return slices.Concat(slack.BotScopes, slack.DirectScopes)
	}
	return s.scopes
}

func (s *Server) granted(scope string) bool { return slices.Contains(s.grants(), scope) }

// SetScopes sets the bot token's granted scopes, which auth.test reports (nil:
// the manifest's).
func (s *Server) SetScopes(scopes []string) { s.mu.Lock(); s.scopes = scopes; s.mu.Unlock() }

// AddMember makes the bot a member of a channel (users.conversations). For
// a DM (D…), name is the user the DM is with.
func (s *Server) AddMember(channel, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.members == nil {
		s.members = map[string]string{}
	}
	s.members[channel] = name
}

// RemoveMember takes the bot out of a channel.
func (s *Server) RemoveMember(channel string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.members, channel)
}

// openDirect is the app's DM with user (D…), opened as a member listing
// it with that user when there is none yet. The caller holds s.mu.
func (s *Server) openDirect(user string) string {
	for id, who := range s.members {
		if who == user && slack.IsDirect(id) {
			return id
		}
	}
	id := "D" + strings.TrimPrefix(strings.TrimPrefix(user, "U"), "W")
	if s.members == nil {
		s.members = map[string]string{}
	}
	s.members[id] = user
	if _, ok := s.channels[id]; !ok {
		s.channels[id] = nil
	}
	return id
}

// Direct is the app's DM with user, if it has one.
func (s *Server) Direct(user string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, who := range s.members {
		if who == user && slack.IsDirect(id) {
			return id, true
		}
	}
	return "", false
}

// PermalinkOf is the link the fake gives a message (chat.getPermalink).
func PermalinkOf(channel, ts string) string {
	return "https://fake.slack.com/archives/" + channel + "/p" + strings.ReplaceAll(ts, ".", "")
}

// Close stops the server and its sockets.
func (s *Server) Close() { s.SocketDrop(); s.srv.Close() }

// Now is the fake's clock (each new message advances it by a second).
func (s *Server) Now() time.Time { s.mu.Lock(); defer s.mu.Unlock(); return s.now }

// Advance moves the fake's clock.
func (s *Server) Advance(d time.Duration) { s.mu.Lock(); s.now = s.now.Add(d); s.mu.Unlock() }

// SetClock sets the fake's clock.
func (s *Server) SetClock(t time.Time) { s.mu.Lock(); s.now = t.UTC(); s.mu.Unlock() }

// BotUser is the app's bot user ID.
func (s *Server) BotUser() string { return s.botUser }

// RevokeToken makes a token invalid.
func (s *Server) RevokeToken(t string) { s.mu.Lock(); delete(s.tokens, t); s.mu.Unlock() }

// RefuseTokensWith sets the error a token it doesn't accept is answered with
// (invalid_auth by default), and RefusedTokens counts those answers.
func (s *Server) RefuseTokensWith(code string) { s.mu.Lock(); s.refusal = code; s.mu.Unlock() }

// RefusedTokens is how many calls were refused for their token.
func (s *Server) RefusedTokens() int { s.mu.Lock(); defer s.mu.Unlock(); return s.refused }

// RefuseReads makes Slack answer code when a channel's history or threads are
// read or, given a thread, when that thread is: "not_in_channel" once the bot
// was removed, say. An empty code lets them be read again.
func (s *Server) RefuseReads(channel, thread, code string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unreadable == nil {
		s.unreadable = map[string]string{}
	}
	if thread != "" {
		channel += "/" + thread
	}
	s.unreadable[channel] = code
}

// RefuseDirectList makes Slack answer code when the app's direct messages are
// listed. An empty code lets them be, as far as the token's scopes do.
func (s *Server) RefuseDirectList(code string) { s.mu.Lock(); s.unlisted = code; s.mu.Unlock() }

// AddToken accepts another token.
func (s *Server) AddToken(t string) { s.mu.Lock(); s.tokens[t] = true; s.mu.Unlock() }

// RateLimit answers the next n calls to method with HTTP 429 and Retry-After;
// "files-pri" is a file's download.
func (s *Server) RateLimit(method string, retryAfter, n int) {
	s.mu.Lock()
	s.limits[method] = [2]int{retryAfter, n}
	s.mu.Unlock()
}

// OnePage answers the next call to a method that lists messages with at most n
// of them, and every later call with HTTP 429, as somebody meets the limit of
// one request a minute partway through a listing.
func (s *Server) OnePage(method string, n int) {
	s.mu.Lock()
	s.onePage[method] = n
	s.mu.Unlock()
}

// FailNextPost makes the next chat.postMessage misbehave: "lost" creates the
// message and then answers 500 (an ambiguous post); "refuse:<code>" answers
// ok:false without posting, and "refuse:<code>:<message>" also says why, as
// Slack's response_metadata messages do; "posted:<code>" creates the message
// and answers ok:false all the same, as Slack says internal_error may.
func (s *Server) FailNextPost(mode string) { s.mu.Lock(); s.postMode = mode; s.mu.Unlock() }

// FailNextUpdate makes the next chat.update of the app's own message refuse
// it, as FailNextPost's "refuse:" modes do.
func (s *Server) FailNextUpdate(mode string) { s.mu.Lock(); s.updateMode = mode; s.mu.Unlock() }

// WithholdMetadata makes listings omit message metadata, as for a token or
// workspace that does not return it.
func (s *Server) WithholdMetadata(on bool) { s.mu.Lock(); s.noMeta = on; s.mu.Unlock() }

// Methods lists every method called so far.
func (s *Server) Methods() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for m := range s.calls {
		out = append(out, m)
	}
	sort.Strings(out)
	return out
}

// Calls reports how many times a method was called.
func (s *Server) Calls(method string) int { s.mu.Lock(); defer s.mu.Unlock(); return s.calls[method] }

func (s *Server) tick() string {
	s.now = s.now.Add(time.Second)
	return slack.TS(s.now)
}

// Post adds a human top-level message and returns its ts.
func (s *Server) Post(channel, user, text string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ts := s.tick()
	s.channels[channel] = append(s.channels[channel], &slack.Message{Type: "message", User: user, Text: text, TS: ts})
	return ts
}

// Reply adds a human reply in a thread and returns its ts.
func (s *Server) Reply(channel, thread, user, text string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ts := s.tick()
	s.channels[channel] = append(s.channels[channel], &slack.Message{Type: "message", User: user, Text: text, TS: ts, ThreadTS: thread})
	return ts
}

// From says whose workspace a message was written from: fields sets its
// user_team and team, as Slack sends them for somebody in a channel shared
// through Slack Connect. Its callback is then also Slack's for such a person:
// team_id is theirs, and context_team_id and authorizations the workspace's.
func (s *Server) From(channel, ts, userTeam, team string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.find(channel, ts); m != nil {
		m.UserTeam, m.Team = userTeam, team
	}
}

// SetBot makes the app another: its bot user and bot ID.
func (s *Server) SetBot(user, id string) {
	s.mu.Lock()
	s.botUser, s.botID = user, id
	s.mu.Unlock()
}

// SetEnterprise puts the workspace in an Enterprise Grid organisation.
func (s *Server) SetEnterprise(id string) { s.mu.Lock(); s.enterprise = id; s.mu.Unlock() }

// AppReply adds a message in a thread by the app with bot ID botID, carrying
// metadata, such as an agent's marker. user is the app's bot user, "" for a
// message it posted under a name of its own.
func (s *Server) AppReply(channel, thread, user, botID, text string, meta *slack.Metadata) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ts := s.tick()
	m := &slack.Message{Type: "message", User: user, BotID: botID, Text: text, TS: ts, ThreadTS: thread, Metadata: meta}
	if user == "" {
		m.Subtype, m.Username = "bot_message", "Somebody"
	}
	s.channels[channel] = append(s.channels[channel], m)
	return ts
}

// BotReply adds another integration's bot message in a thread.
func (s *Server) BotReply(channel, thread, botID, text string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ts := s.tick()
	s.channels[channel] = append(s.channels[channel], &slack.Message{Type: "message", Subtype: "bot_message", BotID: botID, Text: text, TS: ts, ThreadTS: thread})
	return ts
}

// Notice adds a message Slack itself writes as user (USLACK, or USLACKBOT
// before June 2026), such as the one that tells an app it was removed from a
// channel. As in a real workspace, only its user sets it apart from a person's:
// it has no bot_id and no subtype.
func (s *Server) Notice(channel, thread, user, text string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ts := s.tick()
	s.channels[channel] = append(s.channels[channel], &slack.Message{Type: "message", User: user, Text: text, TS: ts, ThreadTS: thread,
		Blocks: []map[string]any{{"type": "rich_text", "elements": []any{map[string]any{"type": "rich_text_section", "elements": []any{map[string]any{"type": "text", "text": text}}}}}}})
	return ts
}

// Join adds a channel_join message (not conversation content).
func (s *Server) Join(channel, user string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ts := s.tick()
	s.channels[channel] = append(s.channels[channel], &slack.Message{Type: "message", Subtype: "channel_join", User: user, Text: "<@" + user + "> has joined the channel", TS: ts})
	return ts
}

func (s *Server) find(channel, ts string) *slack.Message {
	for _, m := range s.channels[channel] {
		if m.TS == ts {
			return m
		}
	}
	return nil
}

// Edit changes a message's text, as its author editing it.
func (s *Server) Edit(channel, ts, text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.find(channel, ts)
	if m == nil {
		return
	}
	m.Text = text
	m.Edited = &struct {
		User string `json:"user,omitempty"`
		TS   string `json:"ts"`
	}{User: m.User, TS: s.tick()}
}

// Delete deletes a message: a parent with replies becomes a tombstone,
// anything else disappears. It returns the message as it was.
func (s *Server) Delete(channel, ts string) slack.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.find(channel, ts)
	if m == nil {
		return slack.Message{}
	}
	prev := *m
	if s.replies(channel, ts) > 0 && (m.ThreadTS == "" || m.ThreadTS == m.TS) {
		*m = slack.Message{Type: "message", Subtype: "tombstone", User: "USLACKBOT", Text: "This message was deleted.", TS: ts, ThreadTS: ts}
		return prev
	}
	out := s.channels[channel][:0]
	for _, x := range s.channels[channel] {
		if x.TS != ts {
			out = append(out, x)
		}
	}
	s.channels[channel] = out
	return prev
}

func (s *Server) replies(channel, thread string) int {
	n := 0
	for _, m := range s.channels[channel] {
		if m.ThreadTS == thread && m.TS != thread {
			n++
		}
	}
	return n
}

// Message returns a message's current state.
func (s *Server) Message(channel, ts string) (slack.Message, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.find(channel, ts)
	if m == nil {
		return slack.Message{}, false
	}
	return s.present(channel, *m, true), true
}

// Thread returns a thread's messages, parent first.
func (s *Server) Thread(channel, thread string) []slack.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.thread(channel, thread, true)
}

func (s *Server) thread(channel, thread string, meta bool) []slack.Message {
	var out []slack.Message
	for _, m := range s.channels[channel] {
		if m.TS == thread || m.ThreadTS == thread {
			out = append(out, s.present(channel, *m, meta))
		}
	}
	sort.Slice(out, func(i, j int) bool { return tsLess(out[i].TS, out[j].TS) })
	return out
}

// present adds the derived thread summary and drops metadata unless asked.
func (s *Server) present(channel string, m slack.Message, meta bool) slack.Message {
	if !meta || s.noMeta {
		m.Metadata = nil
	}
	if m.ThreadTS == "" || m.ThreadTS == m.TS {
		if n := s.replies(channel, m.TS); n > 0 {
			m.ThreadTS, m.ReplyCount = m.TS, n
			latest := ""
			for _, x := range s.channels[channel] {
				if x.ThreadTS == m.TS && x.TS != m.TS && (latest == "" || tsLess(latest, x.TS)) {
					latest = x.TS
				}
			}
			m.LatestReply = latest
		}
	}
	return m
}

// AgentReplies returns the thread messages carrying an agent marker.
func (s *Server) AgentReplies(channel, thread string) []slack.Message {
	var out []slack.Message
	for _, m := range s.Thread(channel, thread) {
		if m.Metadata != nil && m.Metadata.EventType == slack.MarkerEventType {
			out = append(out, m)
		}
	}
	return out
}

func tsLess(a, b string) bool {
	ta, _ := slack.TSTime(a)
	tb, _ := slack.TSTime(b)
	return ta.Before(tb)
}

func inWindow(ts, oldest, latest string) bool {
	if oldest != "" && tsLess(ts, oldest) {
		return false
	}
	if latest != "" && tsLess(latest, ts) {
		return false
	}
	return true
}

type apiAnswer map[string]any

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/socket" {
		s.serveSocket(w, r)
		return
	}
	if id, ok := strings.CutPrefix(r.URL.Path, "/upload/"); ok {
		s.receive(w, r, id)
		return
	}
	if id, ok := strings.CutPrefix(r.URL.Path, "/files-pri/"); ok {
		s.download(w, r, id)
		return
	}
	method := strings.TrimPrefix(r.URL.Path, "/api/")
	s.mu.Lock()
	s.calls[method]++
	if l, ok := s.limits[method]; ok && l[1] > 0 {
		l[1]--
		s.limits[method] = l
		s.mu.Unlock()
		w.Header().Set("Retry-After", strconv.Itoa(l[0]))
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	if n := s.onePage[method]; n > 0 {
		_ = r.ParseForm()
		r.Form.Set("limit", strconv.Itoa(n))
		delete(s.onePage, method)
		s.limits[method] = [2]int{60, math.MaxInt}
	}
	if method == "apps.connections.open" {
		answer := s.openConnection(r)
		s.mu.Unlock()
		writeJSON(w, answer)
		return
	}
	auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !s.tokens[auth] {
		refusal := s.refusal
		if refusal == "" {
			refusal = "invalid_auth"
		}
		s.refused++
		s.mu.Unlock()
		writeJSON(w, apiAnswer{"ok": false, "error": refusal})
		return
	}
	var answer apiAnswer
	status := http.StatusOK
	switch method {
	case "auth.test":
		answer = apiAnswer{"ok": true, "team_id": s.Team, "team": "Fake", "user_id": s.botUser, "bot_id": s.botID, "enterprise_id": s.enterprise}
		w.Header().Set("X-OAuth-Scopes", strings.Join(s.grants(), ","))
	case "users.conversations":
		_ = r.ParseForm()
		ims := r.Form.Get("types") == "im"
		if !ims && !(s.granted("channels:read") && s.granted("groups:read")) {
			answer = apiAnswer{"ok": false, "error": "missing_scope", "needed": "channels:read,groups:read"}
			break
		}
		if ims && !s.granted("im:read") {
			answer = apiAnswer{"ok": false, "error": "missing_scope", "needed": "im:read"}
			break
		}
		if ims && s.unlisted != "" {
			answer = apiAnswer{"ok": false, "error": s.unlisted}
			break
		}
		ids := make([]string, 0, len(s.members))
		for id := range s.members {
			if slack.IsDirect(id) == ims {
				ids = append(ids, id)
			}
		}
		sort.Strings(ids)
		// Paged as Slack pages it (limit, then next_cursor).
		start, limit := offset(r.Form.Get("cursor")), len(ids)
		if n, err := strconv.Atoi(r.Form.Get("limit")); err == nil && n > 0 {
			limit = n
		}
		if s.listLimit > 0 {
			limit = s.listLimit
		}
		start = min(start, len(ids))
		end := min(start+limit, len(ids))
		next := ""
		if end < len(ids) {
			next = base64.StdEncoding.EncodeToString([]byte("offset:" + strconv.Itoa(end)))
		}
		list := []map[string]any{}
		for _, id := range ids[start:end] {
			if ims {
				// A DM's member name is the person it is with.
				list = append(list, map[string]any{"id": id, "user": s.members[id], "is_im": true})
			} else {
				list = append(list, map[string]any{"id": id, "name": s.members[id], "is_private": strings.HasPrefix(id, "G")})
			}
		}
		answer = apiAnswer{"ok": true, "channels": list, "response_metadata": map[string]any{"next_cursor": next}}
	case "conversations.history":
		_ = r.ParseForm()
		answer = s.history(r)
	case "conversations.replies":
		_ = r.ParseForm()
		answer = s.repliesAnswer(r)
	case "chat.postMessage":
		answer, status = s.post(r)
	case "chat.update":
		answer = s.update(r)
	case "users.info":
		_ = r.ParseForm()
		if name, ok := s.names[r.Form.Get("user")]; ok {
			answer = apiAnswer{"ok": true, "user": map[string]any{"id": r.Form.Get("user"), "name": strings.ToLower(name), "profile": map[string]any{"display_name": name}}}
		} else {
			answer = apiAnswer{"ok": false, "error": "user_not_found"}
		}
	case "chat.getPermalink":
		_ = r.ParseForm()
		channel, ts := r.Form.Get("channel"), r.Form.Get("message_ts")
		if s.find(channel, ts) == nil {
			answer = apiAnswer{"ok": false, "error": "message_not_found"}
		} else {
			answer = apiAnswer{"ok": true, "channel": channel, "permalink": PermalinkOf(channel, ts)}
		}
	case "reactions.add", "reactions.remove":
		answer = s.react(r, method == "reactions.add")
	case "files.info":
		_ = r.ParseForm()
		answer = s.fileInfo(r.Form.Get("file"))
	case "files.getUploadURLExternal":
		_ = r.ParseForm()
		answer = s.reserve(r)
	case "files.completeUploadExternal":
		_ = r.ParseForm()
		answer, status = s.complete(r)
	case "chat.postEphemeral":
		var e slack.Ephemeral
		if err := json.NewDecoder(r.Body).Decode(&e); err != nil || e.Text == "" || e.User == "" {
			answer = apiAnswer{"ok": false, "error": "invalid_arguments"}
		} else {
			s.ephemeral = append(s.ephemeral, e)
			answer = apiAnswer{"ok": true, "message_ts": s.tick()}
		}
	default:
		answer = apiAnswer{"ok": false, "error": "unknown_method"}
	}
	s.mu.Unlock()
	if status != http.StatusOK {
		w.WriteHeader(status)
		return
	}
	writeJSON(w, answer)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func offset(cursor string) int {
	raw, err := base64.StdEncoding.DecodeString(cursor)
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimPrefix(string(raw), "offset:"))
	return n
}

func page(all []slack.Message, cursor, limitText string) apiAnswer {
	limit, err := strconv.Atoi(limitText)
	if err != nil || limit <= 0 {
		limit = 100
	}
	start := offset(cursor)
	if start > len(all) {
		start = len(all)
	}
	end := start + limit
	more := end < len(all)
	if !more {
		end = len(all)
	}
	answer := apiAnswer{"ok": true, "messages": all[start:end], "has_more": more}
	if more {
		answer["response_metadata"] = map[string]string{"next_cursor": base64.StdEncoding.EncodeToString([]byte("offset:" + strconv.Itoa(end)))}
	}
	return answer
}

func (s *Server) history(r *http.Request) apiAnswer {
	channel := r.Form.Get("channel")
	if code := s.unreadable[channel]; code != "" {
		return apiAnswer{"ok": false, "error": code}
	}
	if _, ok := s.channels[channel]; !ok {
		return apiAnswer{"ok": false, "error": "channel_not_found"}
	}
	meta := r.Form.Get("include_all_metadata") == "true"
	var top []slack.Message
	for _, m := range s.channels[channel] {
		if m.ThreadTS != "" && m.ThreadTS != m.TS && m.Subtype != "thread_broadcast" {
			continue
		}
		if !inWindow(m.TS, r.Form.Get("oldest"), r.Form.Get("latest")) {
			continue
		}
		top = append(top, s.present(channel, *m, meta))
	}
	sort.Slice(top, func(i, j int) bool { return tsLess(top[j].TS, top[i].TS) })
	return page(top, r.Form.Get("cursor"), r.Form.Get("limit"))
}

func (s *Server) repliesAnswer(r *http.Request) apiAnswer {
	channel, thread := r.Form.Get("channel"), r.Form.Get("ts")
	for _, what := range []string{channel, channel + "/" + thread} {
		if code := s.unreadable[what]; code != "" {
			return apiAnswer{"ok": false, "error": code}
		}
	}
	if _, ok := s.channels[channel]; !ok {
		return apiAnswer{"ok": false, "error": "channel_not_found"}
	}
	if s.find(channel, thread) == nil {
		return apiAnswer{"ok": false, "error": "thread_not_found"}
	}
	var msgs []slack.Message
	for _, m := range s.thread(channel, thread, r.Form.Get("include_all_metadata") == "true") {
		if m.TS == thread || inWindow(m.TS, r.Form.Get("oldest"), r.Form.Get("latest")) {
			msgs = append(msgs, m)
		}
	}
	return page(msgs, r.Form.Get("cursor"), r.Form.Get("limit"))
}

func (s *Server) post(r *http.Request) (apiAnswer, int) {
	var p slack.Post
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil || strings.TrimSpace(p.Text) == "" {
		return apiAnswer{"ok": false, "error": "no_text"}, http.StatusOK
	}
	if strings.HasPrefix(p.Channel, "U") || strings.HasPrefix(p.Channel, "W") {
		// As Slack does for a user ID: the app's DM with that person,
		// opened if it isn't yet.
		p.Channel = s.openDirect(p.Channel)
	}
	if _, ok := s.channels[p.Channel]; !ok {
		return apiAnswer{"ok": false, "error": "channel_not_found"}, http.StatusOK
	}
	mode := s.postMode
	s.postMode = ""
	if answer := refusal(mode); answer != nil {
		return answer, http.StatusOK
	}
	ts := s.tick()
	m := &slack.Message{Type: "message", User: s.botUser, BotID: s.botID, Text: p.Text, TS: ts, ThreadTS: p.ThreadTS, Metadata: p.Metadata}
	for _, b := range p.Blocks {
		var block map[string]any
		_ = json.Unmarshal(b, &block)
		m.Blocks = append(m.Blocks, block)
	}
	if s.posted == nil {
		s.posted = map[string][]json.RawMessage{}
	}
	s.posted[ts] = p.Blocks
	if (p.Username != "" || p.IconEmoji != "" || p.IconURL != "") && s.granted(slack.CustomizeScope) {
		// As Slack shows a message posted under its own name: a bot
		// message carrying the app's bot ID and the name, with no user.
		// Without the scope Slack posts it under the app's name instead.
		m.User, m.Subtype, m.Username = "", "bot_message", p.Username
	}
	if p.Broadcast {
		m.Subtype = "thread_broadcast"
	}
	s.channels[p.Channel] = append(s.channels[p.Channel], m)
	if mode == "lost" {
		return nil, http.StatusInternalServerError
	}
	if code, ok := strings.CutPrefix(mode, "posted:"); ok {
		return apiAnswer{"ok": false, "error": code}, http.StatusOK
	}
	return apiAnswer{"ok": true, "channel": p.Channel, "ts": ts}, http.StatusOK
}

// refusal is the answer mode "refuse:<code>" or "refuse:<code>:<message>"
// asks for, nil for any other mode.
func refusal(mode string) apiAnswer {
	code, ok := strings.CutPrefix(mode, "refuse:")
	if !ok {
		return nil
	}
	code, said, _ := strings.Cut(code, ":")
	answer := apiAnswer{"ok": false, "error": code}
	if said != "" {
		answer["response_metadata"] = map[string]any{"messages": []string{said}}
	}
	return answer
}

func (s *Server) update(r *http.Request) apiAnswer {
	var u struct {
		Channel string           `json:"channel"`
		TS      string           `json:"ts"`
		Text    string           `json:"text"`
		Blocks  []map[string]any `json:"blocks"`
	}
	if err := json.NewDecoder(r.Body).Decode(&u); err != nil {
		return apiAnswer{"ok": false, "error": "invalid_arguments"}
	}
	m := s.find(u.Channel, u.TS)
	if m == nil {
		return apiAnswer{"ok": false, "error": "message_not_found"}
	}
	if m.BotID != s.botID {
		return apiAnswer{"ok": false, "error": "cant_update_message"}
	}
	mode := s.updateMode
	s.updateMode = ""
	if answer := refusal(mode); answer != nil {
		return answer
	}
	// As Slack does: text and blocks are replaced, metadata kept.
	m.Text, m.Blocks = u.Text, u.Blocks
	s.updates++
	return apiAnswer{"ok": true, "channel": u.Channel, "ts": u.TS}
}

func (s *Server) react(r *http.Request, add bool) apiAnswer {
	var in struct {
		Channel   string `json:"channel"`
		Timestamp string `json:"timestamp"`
		Name      string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Name == "" {
		return apiAnswer{"ok": false, "error": "invalid_name"}
	}
	if s.find(in.Channel, in.Timestamp) == nil {
		return apiAnswer{"ok": false, "error": "message_not_found"}
	}
	if s.reactions == nil {
		s.reactions = map[string][]string{}
	}
	key := in.Channel + "/" + in.Timestamp
	list := s.reactions[key]
	i := slices.Index(list, in.Name)
	switch {
	case add && i >= 0:
		return apiAnswer{"ok": false, "error": "already_reacted"}
	case add:
		s.reactions[key] = append(list, in.Name)
	case i < 0:
		return apiAnswer{"ok": false, "error": "no_reaction"}
	default:
		s.reactions[key] = slices.Delete(list, i, i+1)
	}
	return apiAnswer{"ok": true}
}

// reserve answers files.getUploadURLExternal.
func (s *Server) reserve(r *http.Request) apiAnswer {
	if !s.granted(slack.FilesScope) {
		return apiAnswer{"ok": false, "error": "missing_scope", "needed": slack.FilesScope}
	}
	if code := s.reserveCode; code != "" {
		s.reserveCode = ""
		return apiAnswer{"ok": false, "error": code}
	}
	length, err := strconv.Atoi(r.Form.Get("length"))
	if err != nil || length <= 0 || r.Form.Get("filename") == "" {
		return apiAnswer{"ok": false, "error": "invalid_arguments"}
	}
	id := s.newFile(&upload{Name: r.Form.Get("filename"), Length: length})
	return apiAnswer{"ok": true, "upload_url": strings.TrimSuffix(s.URL, "/api") + "/upload/" + id, "file_id": id}
}

// receive takes a reserved file's content at its upload URL.
func (s *Server) receive(w http.ResponseWriter, r *http.Request, id string) {
	body, err := io.ReadAll(r.Body)
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.files[id]
	if err != nil || !ok || f.Sent || len(body) != f.Length {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	f.Content, f.Sent = body, true
	_, _ = fmt.Fprintf(w, "OK - %d", len(body))
}

// complete answers files.completeUploadExternal: each sent file is shared
// once in the thread, as a message of the bot's carrying it.
func (s *Server) complete(r *http.Request) (apiAnswer, int) {
	var files []struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	}
	if err := json.Unmarshal([]byte(r.Form.Get("files")), &files); err != nil || len(files) == 0 {
		return apiAnswer{"ok": false, "error": "invalid_arguments"}, http.StatusOK
	}
	channel, thread := r.Form.Get("channel_id"), r.Form.Get("thread_ts")
	if _, ok := s.channels[channel]; !ok {
		return apiAnswer{"ok": false, "error": "channel_not_found"}, http.StatusOK
	}
	mode := s.completeMode
	s.completeMode = ""
	if code, ok := strings.CutPrefix(mode, "refuse:"); ok {
		return apiAnswer{"ok": false, "error": code}, http.StatusOK
	}
	var shared []slack.SharedFile
	for _, f := range files {
		up, ok := s.files[f.ID]
		if !ok || !up.Sent || up.Shared {
			return apiAnswer{"ok": false, "error": "file_not_found"}, http.StatusOK
		}
		up.Shared = true
		shared = append(shared, s.shared(f.ID, http.DetectContentType(up.Content)))
	}
	s.channels[channel] = append(s.channels[channel], &slack.Message{Type: "message", User: s.botUser, BotID: s.botID, TS: s.tick(), ThreadTS: thread, Files: shared})
	if mode == "lost" {
		return nil, http.StatusInternalServerError
	}
	return apiAnswer{"ok": true, "files": shared}, http.StatusOK
}

// ---- Events API deliveries -------------------------------------------------

// callback is an event as Slack delivers it, sent by somebody of workspace
// from, "" for the fake's own.
func (s *Server) callback(event any, from string) []byte {
	s.events++
	cb := map[string]any{"token": "unused", "team_id": s.Team, "api_app_id": "AAPP", "type": "event_callback",
		"event_id": fmt.Sprintf("Ev%08d", s.events), "event_time": s.now.Unix(), "event": event}
	if from != "" && from != s.Team {
		cb["team_id"], cb["context_team_id"], cb["is_ext_shared_channel"] = from, s.Team, true
		cb["authorizations"] = []map[string]any{{"team_id": s.Team, "user_id": s.botUser, "is_bot": true}}
	}
	body, _ := json.Marshal(cb)
	return body
}

// sender is the workspace a message's author wrote from.
func sender(m slack.Message) string {
	if m.UserTeam != "" {
		return m.UserTeam
	}
	return m.Team
}

// MessageEvent is the Events API callback for a message's current state, as
// Slack pushes a new message (without the derived thread summary). One with a
// file is pushed as a file_share, which neither a read of it nor a push of its
// change says, as was seen in a real workspace (issue #1827).
func (s *Server) MessageEvent(channel, ts string) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.find(channel, ts)
	if m == nil {
		return nil
	}
	e := map[string]any{}
	raw, _ := json.Marshal(s.pushed(channel, *m))
	_ = json.Unmarshal(raw, &e)
	e["type"], e["channel"], e["channel_type"] = "message", channel, channelType(channel)
	if m.Subtype == "" && len(m.Files) > 0 {
		e["subtype"] = "file_share"
	}
	return s.callback(e, sender(*m))
}

func channelType(channel string) string {
	if slack.IsDirect(channel) {
		return "im"
	}
	return "channel"
}

// ChangedEvent is the message_changed callback for a message's current state.
func (s *Server) ChangedEvent(channel, ts string) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.find(channel, ts)
	if m == nil {
		return nil
	}
	return s.callback(map[string]any{"type": "message", "subtype": "message_changed", "channel": channel, "hidden": true, "ts": s.tick(), "message": s.pushed(channel, *m)}, sender(*m))
}

// DeletedEvent is the message_deleted callback for a message Delete removed.
func (s *Server) DeletedEvent(channel string, previous slack.Message) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.callback(map[string]any{"type": "message", "subtype": "message_deleted", "channel": channel, "hidden": true, "ts": s.tick(), "deleted_ts": previous.TS, "previous_message": previous}, sender(previous))
}

// Headers signs an Events API body as Slack would at time at.
func Headers(secret string, body []byte, at time.Time) http.Header {
	ts := strconv.FormatInt(at.Unix(), 10)
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	h.Set("X-Slack-Request-Timestamp", ts)
	h.Set("X-Slack-Signature", slack.Sign(secret, ts, body))
	return h
}

// ---- Interactivity over HTTP -------------------------------------------------

// InteractionBody is a button press's payload (Press) as Slack posts it to
// an app's interactivity Request URL: a form whose payload field is the
// JSON.
func InteractionBody(payload []byte) []byte {
	return []byte(url.Values{"payload": {string(payload)}}.Encode())
}

// InteractionRequest is the signed POST of payload to target, an
// interactivity Request URL, as Slack sends it at time at.
func InteractionRequest(target, secret string, payload []byte, at time.Time) *http.Request {
	body := InteractionBody(payload)
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(string(body)))
	req.Header = Headers(secret, body, at)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return req
}
