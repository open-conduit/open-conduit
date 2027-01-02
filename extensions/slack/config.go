// Package slack is the first-party Slack extension: an ingress pair (Events
// API push and conversation-history reconcile) that normalizes channel and
// thread messages into canonical observations correlated by thread; a
// deterministic route handler that starts `slack.conversation` Work for a thread and
// selects its later input; a projector that publishes marked replies exactly
// once through durable intents; and the reply tools agents call.
//
// It depends only on public contracts. It has no workspace, repository or
// tracker concept. Credentials are resolved lazily through an injected secret
// function and never form identity, payloads or errors.
package slack

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// Type is the registered connection, extension and route handler name.
const Type = "slack"

// Connection secrets (keys of a connection's secret_refs).
const (
	// SecretBotToken holds the bot token (xoxb-…) for Web API calls.
	SecretBotToken = "bot_token"
	// SecretAppToken holds the app-level token (xapp-…, connections:write)
	// that opens Socket Mode connections.
	SecretAppToken = "app_token"
	// SecretSigning holds the app's signing secret, which verifies the
	// callbacks to the connection's own Events API Request URL (POST
	// /slack/<connection>): one URL for every entry of the app.
	SecretSigning = "signing_secret"
)

var (
	idPattern      = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)
	slackIDPattern = regexp.MustCompile(`^[A-Z0-9]{2,32}$`)
)

// ConnectionConfig is the nonsecret config of a `slack` connection. The bot
// token comes only from the connection's secret_refs (`bot_token`).
type ConnectionConfig struct {
	APIURL string `json:"api_url,omitempty"`
}

func strict(data []byte, out any) error {
	if len(bytes.TrimSpace(data)) == 0 {
		data = []byte("{}")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return err
	}
	if d.More() {
		return errors.New("trailing data")
	}
	return nil
}

// What a refused config is of, before what is wrong with it.
var (
	errConnection = errors.New("slack connection")
	errExtension  = errors.New("slack extension")
	errRoute      = errors.New("slack route")
)

// ParseConnection decodes and defaults connection config. Its refusal is an
// *extension.ConfigError naming every field that is wrong.
func ParseConnection(data []byte) (ConnectionConfig, error) {
	var c ConnectionConfig
	if err := extension.DecodeConfig(data, &c); err != nil {
		return c, fmt.Errorf("%w: %w", errConnection, err)
	}
	if c.APIURL == "" {
		c.APIURL = "https://slack.com/api"
	}
	c.APIURL = strings.TrimRight(c.APIURL, "/")
	u, err := url.Parse(c.APIURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil {
		return c, extension.Invalid("/api_url", "invalid_url", "api_url must be an http(s) URL without credentials").RefusedAs(errConnection)
	}
	return c, nil
}

// ValidateConnection is the config.Registry connection validator.
func ValidateConnection(data json.RawMessage) error {
	_, err := ParseConnection(data)
	return err
}

// Receivers: how push deliveries arrive.
const (
	ReceiverSocket = "socket"
	ReceiverHTTP   = "http"
	ReceiverNone   = "none"
)

// Start policies: which unowned messages start a conversation.
const (
	// StartAll starts a conversation for every human top-level message.
	StartAll = "all"
	// StartMention starts one for a human message (top-level or in a thread
	// no Work owns) that mentions bot_user_id.
	StartMention = "mention"
)

// Start points (claim_from): which threads no Work owns an entry may claim.
const (
	// ClaimRegistration claims threads begun at or after the channel's
	// first registration on this daemon.
	ClaimRegistration = "registration"
	// ClaimAll claims any thread, however old.
	ClaimAll = "all"
)

// Projection controls reply publication.
type Projection struct {
	Disabled bool `json:"disabled,omitempty"`
	DryRun   bool `json:"dry_run,omitempty"`
	// Format is how a message's text is laid out: markdown (default) sends
	// it as a markdown block, so it is read as standard markdown; mrkdwn
	// sends it as plain message text, read as Slack's own mrkdwn.
	Format string `json:"format,omitempty"`
}

// Text formats (projection.format).
const (
	FormatMarkdown = "markdown"
	FormatMrkdwn   = "mrkdwn"
)

// ExtensionConfig is the opaque config of a `slack` extension entry: one
// Slack app installation in one workspace, observing a set of channels.
type ExtensionConfig struct {
	Namespace string   `json:"namespace"`
	Scope     string   `json:"scope"`
	Team      string   `json:"team"`
	Channels  []string `json:"channels"`
	// Start is all (default) or mention.
	Start string `json:"start,omitempty"`
	// BotUserID is the app's bot user (required for mention starts; also
	// recognizes the app's own unmarked messages).
	BotUserID string `json:"bot_user_id,omitempty"`
	// StartWindowHours bounds how old a message may be, when first
	// received, and still start a conversation (default 24), so a first
	// reconcile does not turn history into Work.
	StartWindowHours int `json:"start_window_hours,omitempty"`
	// ClaimFrom is the entry's start point: which threads no Work owns it
	// may claim. registration (default) claims only threads begun at or
	// after the time this daemon first registered the entry's channel (a
	// durable record, so a restart does not move it and a restored backup
	// keeps it); an RFC 3339 time claims threads begun from then; all
	// claims any thread reconcile reads.
	ClaimFrom string `json:"claim_from,omitempty"`
	// EarlierDaemonStoppedAt is when the daemon that ran the app before this
	// one stopped for good, its state gone (RFC 3339). A thread it replied in
	// may then be claimed by a message written after that time, as claim_from
	// allows, unless a reply by unknown Work was posted since. Without it,
	// such a thread is never claimed: two daemons would answer in it.
	EarlierDaemonStoppedAt string `json:"earlier_daemon_stopped_at,omitempty"`
	// HistoryHours is the reconcile horizon for top-level messages and their
	// threads (default 336, 14 days).
	HistoryHours int `json:"history_hours,omitempty"`
	// RefreshMinutes bounds how long an unchanged thread's replies are taken
	// from memory instead of re-read (default 60).
	RefreshMinutes int `json:"refresh_minutes,omitempty"`
	// ReconcileSeconds is how often this entry reconciles (default
	// settings.reconcile_seconds), from 1 up to history_hours.
	ReconcileSeconds int `json:"reconcile_seconds,omitempty"`
	// HistoryPageSize is how many messages one history or replies call
	// asks for, 1-200 (default 200). Slack's limit for commercially
	// distributed non-Marketplace apps is 15.
	HistoryPageSize int `json:"history_page_size,omitempty"`
	// Receiver is how push deliveries and button presses arrive: socket
	// (default; Socket Mode with the connection's app_token, no public
	// endpoint), http (the Events API and interactivity Request URLs on the
	// webhook listener: the entry's own, verified with signing_secret, or
	// the connection's, verified with the connection's signing_secret) or
	// none (reconcile only, and no buttons: see Settings.Presses).
	Receiver string `json:"receiver,omitempty"`
	// SigningSecret names a selected scope secret: the app's signing secret
	// used to verify HTTP Events API deliveries to the entry's own route
	// (receiver http). Without it, the entry receives only through its
	// connection's route.
	SigningSecret string     `json:"signing_secret,omitempty"`
	Projection    Projection `json:"projection,omitempty"`
	// Post lists the bindings whose Work may post a new top-level message
	// (slack.post) and the channels each may post in. A channel must be one
	// the entry watches, so replies in the new thread are observed.
	Post []PostGrant `json:"post,omitempty"`
	// Identities give the messages of named bindings' Work their own name
	// and icon (chat.postMessage username and icon_emoji or icon_url, which
	// need the chat:write.customize scope). A binding without one posts as
	// the app.
	Identities []BindingIdentity `json:"identities,omitempty"`
	// Admit is whose messages start conversations and are heard in them
	// (default: the people of the workspace the entry is installed in).
	Admit *Admit `json:"admit,omitempty"`
	// DirectMessages, when set, makes a direct message with the app a
	// place where Work starts: every person's top-level message there
	// starts a conversation, whatever start says, if the limit admits its
	// sender.
	DirectMessages *DirectMessages `json:"direct_messages,omitempty"`
	// Uploads, when set, lets slack.upload put files into a Work's thread
	// within its limits. Without it every upload is refused.
	Uploads *UploadsConfig `json:"uploads,omitempty"`
	// Progress, when enabled, puts a reaction on each person's message that
	// follows the run it starts or wakes, and keeps one progress message in
	// the thread for a run with something to show or that goes on for a
	// while, updated from the run's durable state. Off by default.
	Progress *ProgressConfig `json:"progress,omitempty"`
	// Feedback, when enabled, puts Slack's thumbs up and down below the
	// replies of the bindings it names (every binding when it names none).
	// A press is recorded on the Work as slack.feedback. Off by default.
	Feedback *FeedbackConfig `json:"feedback,omitempty"`
	// ChildRequests, when set, shows the requests of a conversation's
	// child Work, at any depth (an approval its gated call waits on, a
	// question it asked), in the conversation's thread: as a task of the
	// run's progress message, and, when the request's responders include
	// a Slack person, as a prompt with its buttons. Off by default.
	ChildRequests bool `json:"child_requests,omitempty"`
	// RequestMessages, when enabled, sends each Slack person a request
	// names as a responder (slack:<member ID>) a direct message with the
	// request and its buttons, for any Work in the scope, and changes it to
	// how the request ended once it settles. Off by default.
	RequestMessages *RequestMessagesConfig `json:"request_messages,omitempty"`
	// FailureReplies, when enabled, posts one reply in the thread for a
	// person's message whose run failed and won't be tried again soon. Off
	// by default.
	FailureReplies *FailureRepliesConfig `json:"failure_replies,omitempty"`
}

// FailureRepliesConfig turns on replies for failed runs and gives their
// text.
type FailureRepliesConfig struct {
	Enabled bool `json:"enabled"`
	// Text is the reply for a failure Reasons doesn't list; default
	// DefaultFailureText.
	Text string `json:"text,omitempty"`
	// Reasons is the reply by the failure's reason code
	// (domain.FailureReason): the host's, such as secret_unavailable, or
	// the executor's own, such as chat-completions' auth and no_credit. A
	// message that waits is told by usage_limit, by secret_unavailable until
	// a secret its run needs is stored, by provider_unavailable while a
	// service its run needs isn't answering, or by the code a container
	// provider refused its launch with.
	Reasons map[string]string `json:"reasons,omitempty"`
}

// DefaultFailureText is the reply for a failed run when the entry gives no
// text of its own.
const DefaultFailureText = "Something went wrong and I couldn't finish this. The people who run me can see why."

// maxFailureText bounds a failure reply's text, in characters.
const maxFailureText = 3000

// RequestMessagesConfig turns on direct messages to a request's named
// Slack responders.
type RequestMessagesConfig struct {
	Enabled bool `json:"enabled"`
}

// FeedbackConfig turns on feedback buttons below replies.
type FeedbackConfig struct {
	Enabled bool `json:"enabled"`
	// Bindings narrows the buttons to these bindings' replies; empty is
	// every binding's.
	Bindings []string `json:"bindings,omitempty"`
}

// ProgressConfig turns on the reaction and the progress message, and says
// who may stop a run from it.
type ProgressConfig struct {
	Enabled bool `json:"enabled"`
	// AfterSeconds is how long a run with nothing to show but that it is
	// working goes on before it gets a progress message: 0 for at once, at
	// most maxProgressAfter, DefaultProgressAfter when unset.
	AfterSeconds *int `json:"after_seconds,omitempty"`
	// Stop lists who may press the progress message's Stop button, each
	// slack:<user ID>, the form a gate's responders take. Empty shows no
	// Stop button.
	Stop []string `json:"stop,omitempty"`
	// Titles replaces the message's title by the state it shows
	// (progressTitles), such as done; a state it doesn't name keeps the
	// built-in one.
	Titles map[string]string `json:"titles,omitempty"`
}

// DefaultProgressAfter is how long a run with nothing to show goes without a
// progress message when the entry doesn't say. A coding agent's CLI can take
// half a minute to start, so a shorter time would post for plain questions.
const DefaultProgressAfter = time.Minute

const maxProgressAfter = 24 * time.Hour

// UploadsConfig is the host's limits on slack.upload, checked before
// anything is sent to Slack.
type UploadsConfig struct {
	// MaxBytes is the largest file accepted, at most MaxUpload; default
	// MaxUpload.
	MaxBytes int `json:"max_bytes,omitempty"`
	// MediaTypes lists the media types accepted, each exact (image/png),
	// a type's every subtype (image/*) or anything (*/*). A file's type
	// is the one its content sniffs as, not its name.
	MediaTypes []string `json:"media_types"`
}

// MaxUpload bounds a file slack.upload accepts: the most Slack takes in
// one file. The file reaches the extension by reference
// (extension.ToolbeltFiles) and is streamed to Slack, so neither the
// protocol nor memory bounds it.
const MaxUpload = 1 << 30

// FilesScope is the bot scope slack.upload needs.
const FilesScope = "files:write"

// FilesReadScope is the bot scope slack.file needs.
const FilesReadScope = "files:read"

var mediaTypePattern = regexp.MustCompile(`^([a-z0-9][a-z0-9!#$&^_.+-]{0,126}|\*)/([a-z0-9][a-z0-9!#$&^_.+-]{0,126}|\*)$`)

// DirectMessages is who may start Work by direct message. Exactly one of
// Users and Anyone is set, so turning DMs on always says who they admit.
type DirectMessages struct {
	// Users lists the Slack user IDs (U… or W…) whose direct messages
	// start Work.
	Users []string `json:"users,omitempty"`
	// Anyone admits every person of the workspace the entry is installed
	// in. Someone of another workspace can message the app too, and is
	// admitted by Users or by the entry's admit.
	Anyone bool `json:"anyone,omitempty"`
}

// BindingIdentity is the name and icon a binding's Work posts under: its replies,
// posts and the prompts of its runs. At least one field besides Binding is
// set, and at most one icon.
type BindingIdentity struct {
	Binding   string `json:"binding"`
	Username  string `json:"username,omitempty"`
	IconEmoji string `json:"icon_emoji,omitempty"`
	IconURL   string `json:"icon_url,omitempty"`
}

// CustomizeScope is the bot scope that lets a message carry its own name
// and icon (BindingIdentity).
const CustomizeScope = "chat:write.customize"

var emojiPattern = regexp.MustCompile(`^:[a-z0-9_+'-]{1,100}:$`)

// PostGrant lets Work running on Binding post to Channels (slack.post).
type PostGrant struct {
	Binding  string   `json:"binding"`
	Channels []string `json:"channels"`
	// FollowUp, when set, lets a person's message in the thread of a post
	// made by this binding's Work, once that Work has finished, open its
	// successor on the binding. Without it such a message starts nothing.
	FollowUp *FollowUpGrant `json:"follow_up,omitempty"`
}

// FollowUpGrant is what a successor a reply opens may use: only the
// binding grants it names (domain.Binding.Grants), none by default, never
// the finished Work's own.
type FollowUpGrant struct {
	Grants []string `json:"grants,omitempty"`
}

// Settings is a parsed, defaulted extension entry.
type Settings struct {
	Namespace, Scope, Team string
	Channels               []string
	Start, BotUser         string
	Receiver               string
	StartWindow            time.Duration
	// Claim is ClaimRegistration, ClaimAll or "" with ClaimSince set (an
	// explicit start point).
	Claim      string
	ClaimSince time.Time
	// EarlierStopped is earlier_daemon_stopped_at, zero when it isn't set.
	EarlierStopped   time.Time
	History, Refresh time.Duration
	// Reconcile is the entry's own interval (zero: the host's); PageSize
	// the messages asked for per history or replies call.
	Reconcile     time.Duration
	PageSize      int
	SigningSecret string
	Projection    Projection
	// Post maps each binding that may post (slack.post) to the sorted
	// channels it may post in.
	Post map[string][]string
	// FollowUp maps each binding whose posts' replies open a successor
	// once its Work has finished to the grants that successor gets.
	FollowUp map[string][]string
	// Identities maps each binding that posts under its own name and icon
	// to that identity.
	Identities map[string]BindingIdentity
	// DirectMessages turns on direct messages with the app. DMUsers (sorted)
	// is who may start Work by one; DMAnyone admits everyone instead.
	DirectMessages bool
	// AdmitExternal admits people of other workspaces (Admit).
	AdmitExternal bool
	DMUsers       []string
	DMAnyone      bool
	// Uploads turns slack.upload on, up to UploadMax bytes of the
	// UploadTypes media types.
	Uploads     bool
	UploadMax   int
	UploadTypes []string
	// Progress turns on the reaction and the progress message, which a run
	// with nothing to show gets once it has gone on for ProgressAfter;
	// StopUsers (sorted) are the Slack users who may press its Stop button,
	// and ProgressTitles the entry's own titles for it by state.
	Progress       bool
	ProgressAfter  time.Duration
	StopUsers      []string
	ProgressTitles map[string]string
	// Feedback turns on feedback buttons below replies; FeedbackBindings
	// (sorted) narrows them to those bindings' replies, empty for all.
	Feedback         bool
	FeedbackBindings []string
	// ChildRequests shows child Work's requests in the conversation's
	// thread.
	ChildRequests bool
	// RequestMessages sends a request's named Slack responders a direct
	// message.
	RequestMessages bool
	// FailureReplies turns on replies for failed runs; FailureTexts is
	// their text by reason code, and FailureText any other's.
	FailureReplies bool
	FailureText    string
	FailureTexts   map[string]string
}

// FailureReply is the reply for a run that failed for reason ("" when it
// gave none): the operator's text, never anything of the run's.
func (s Settings) FailureReply(reason string) string {
	if t, ok := s.FailureTexts[reason]; ok {
		return t
	}
	return s.FailureText
}

// Presses reports whether the entry can receive a button press: over
// Socket Mode, or over its HTTP interactivity Request URL (receiver http).
// An entry that can't (receiver none) posts no buttons: a prompt asks for a
// reply in its thread instead, and a progress message's Stop, a reply's
// feedback buttons and request messages are left out.
func (s Settings) Presses() bool { return s.Receiver != ReceiverNone }

// TakesPress reports whether a press in channel of team is the entry's: its
// workspace, and a channel it observes or, with request messages on, a DM.
func (s Settings) TakesPress(team, channel string) bool {
	return (s.Team == "" || team == s.Team) && (s.Observes(channel) || s.RequestMessages && IsDirect(channel))
}

// AsksFeedback reports whether a reply posted on binding carries feedback
// buttons.
func (s Settings) AsksFeedback(binding string) bool {
	if !s.Feedback || !s.Presses() {
		return false
	}
	if len(s.FeedbackBindings) == 0 {
		return true
	}
	_, ok := slices.BinarySearch(s.FeedbackBindings, binding)
	return ok && binding != ""
}

// MayStop reports whether user may press a progress message's Stop button.
func (s Settings) MayStop(user string) bool {
	if !s.Progress || user == "" {
		return false
	}
	i := sort.SearchStrings(s.StopUsers, user)
	return i < len(s.StopUsers) && s.StopUsers[i] == user
}

// MayUpload reports whether a file of size bytes that sniffs as
// mediaType (its parameters are ignored) is within the entry's uploads.
func (s Settings) MayUpload(size int, mediaType string) bool {
	if !s.Uploads || size <= 0 || size > s.UploadMax {
		return false
	}
	return s.UploadsType(mediaType)
}

// UploadsType reports whether the entry's uploads accept mediaType.
func (s Settings) UploadsType(mediaType string) bool {
	mt, _, _ := strings.Cut(mediaType, ";")
	mt = strings.ToLower(strings.TrimSpace(mt))
	major, _, _ := strings.Cut(mt, "/")
	for _, want := range s.UploadTypes {
		if want == "*/*" || want == mt || strings.HasSuffix(want, "/*") && strings.TrimSuffix(want, "/*") == major {
			return true
		}
	}
	return false
}

// IsDirect reports whether channel is a direct message conversation (D…).
func IsDirect(channel string) bool {
	return strings.HasPrefix(channel, "D") && slackIDPattern.MatchString(channel)
}

// Observes reports whether messages in channel are observed: a watched
// channel, or a direct message with the app when the entry turns them on.
func (s Settings) Observes(channel string) bool {
	return s.Watches(channel) || s.DirectMessages && IsDirect(channel)
}

// AdmitsDirect reports whether direct_messages lets user start Work by direct
// message, if they are one of the workspace's own people (Admits).
func (s Settings) AdmitsDirect(user string) bool {
	if !s.DirectMessages || user == "" {
		return false
	}
	return s.DMAnyone || s.namesDirect(user)
}

// namesDirect reports whether direct_messages lists user by ID.
func (s Settings) namesDirect(user string) bool {
	i := sort.SearchStrings(s.DMUsers, user)
	return i < len(s.DMUsers) && s.DMUsers[i] == user
}

// IdentityOf is the name and icon Work running on binding posts under, if
// the entry gives it one.
func (s Settings) IdentityOf(binding string) (BindingIdentity, bool) {
	id, ok := s.Identities[binding]
	return id, ok && binding != ""
}

// FollowsUp reports whether a reply to binding's post in channel, once
// the posting Work has finished, opens a successor, and with which grants.
func (s Settings) FollowsUp(binding, channel string) ([]string, bool) {
	grants, ok := s.FollowUp[binding]
	if !ok || !s.MayPost(binding, channel) {
		return nil, false
	}
	return slices.Clone(grants), true
}

// MayPost reports whether Work running on binding may post to channel.
func (s Settings) MayPost(binding, channel string) bool {
	return slices.Contains(s.Post[binding], channel)
}

// Posts reports whether any binding may post to channel.
func (s Settings) Posts(channel string) bool {
	for _, chs := range s.Post {
		if slices.Contains(chs, channel) {
			return true
		}
	}
	return false
}

// Watches reports whether channel is observed.
func (s Settings) Watches(channel string) bool {
	i := sort.SearchStrings(s.Channels, channel)
	return i < len(s.Channels) && s.Channels[i] == channel
}

func validNamespace(ns string) bool {
	return ns != "" && len(ns) <= 1024 && !strings.HasPrefix(ns, "core.") && !strings.ContainsAny(ns, " \t\r\n")
}

// ParseExtension decodes, validates and defaults an extension entry. Its
// refusal is an *extension.ConfigError naming every field that is wrong.
func ParseExtension(data []byte, secretNames []string) (Settings, error) {
	return parseSettings(data, secretNames, true)
}

func parseSettings(data []byte, secretNames []string, checkSecrets bool) (Settings, error) {
	var c ExtensionConfig
	if err := extension.DecodeConfig(data, &c); err != nil {
		return Settings{}, fmt.Errorf("%w: %w", errExtension, err)
	}
	ce := &extension.ConfigError{}
	s := Settings{Namespace: c.Namespace, Scope: c.Scope, Team: c.Team, SigningSecret: c.SigningSecret, Projection: c.Projection,
		ChildRequests: c.ChildRequests, RequestMessages: c.RequestMessages != nil && c.RequestMessages.Enabled}
	if !validNamespace(c.Namespace) {
		ce.Add("/namespace", "invalid_namespace", "namespace must be a stable secret-free identifier outside core.*")
	}
	if !idPattern.MatchString(c.Scope) {
		ce.Add("/scope", "invalid_scope", "scope must be a scope id")
	}
	if !slackIDPattern.MatchString(c.Team) {
		ce.Add("/team", "invalid_team", "team must be a Slack team ID (T…)")
	}
	s.AdmitExternal = c.Admit.external(ce)
	s.readPeople(ce, c)
	s.readFailureReplies(ce, c.FailureReplies)
	s.readUploads(ce, c.Uploads)
	if len(c.Channels) > 100 || len(c.Channels) == 0 && !s.DirectMessages {
		ce.Add("/channels", "invalid_channels", "channels must list 1-100 channel IDs (or none, with direct_messages)")
	}
	s.Channels = sortedOnce(ce, "/channels", c.Channels, channelRule)
	switch s.Projection.Format {
	case "":
		s.Projection.Format = FormatMarkdown
	case FormatMarkdown, FormatMrkdwn:
	default:
		ce.Add("/projection/format", "unknown_format", "projection.format must be markdown or mrkdwn")
	}
	s.readStart(ce, c)
	s.readTimes(ce, c)
	s.readPosts(ce, c.Post)
	s.readIdentities(ce, c.Identities)
	s.Receiver = c.Receiver
	switch s.Receiver {
	case "":
		s.Receiver = ReceiverSocket
	case ReceiverSocket, ReceiverHTTP, ReceiverNone:
	default:
		ce.Add("/receiver", "unknown_receiver", "receiver must be socket, http or none")
	}
	if c.SigningSecret != "" && checkSecrets && !slices.Contains(secretNames, c.SigningSecret) {
		ce.Add("/signing_secret", "secret_not_selected", "signing_secret must name a selected secret (secret_names)")
	}
	return s, ce.RefusedAs(errExtension)
}

// rule is what a list of the entry's config takes.
type rule struct {
	ok         func(string) bool
	code, says string
}

var (
	channelRule = rule{func(ch string) bool { return slackIDPattern.MatchString(ch) && !IsDirect(ch) }, "invalid_channel", "channels must be Slack channel IDs (C… or G…)"}
	userRule    = rule{isUser, "invalid_user", "direct_messages.users must be Slack user IDs (U… or W…)"}
	// routeUserRule is a route's users.
	routeUserRule = rule{isUser, "invalid_user", "users must be Slack user IDs (U… or W…)"}
	stopRule      = rule{func(r string) bool { u, ok := strings.CutPrefix(r, "slack:"); return ok && isUser(u) }, "invalid_user", "progress.stop must be slack:<user ID> (U… or W…)"}
	namedRule     = rule{func(b string) bool { return strings.TrimSpace(b) != "" }, "empty_name", "a name must not be empty"}
	mediaRule     = rule{func(t string) bool {
		return mediaTypePattern.MatchString(t) && (!strings.HasPrefix(t, "*/") || t == "*/*")
	}, "invalid_media_type", "uploads.media_types must be lower-case media types (image/png, image/* or */*)"}
)

func isUser(id string) bool {
	return slackIDPattern.MatchString(id) && (strings.HasPrefix(id, "U") || strings.HasPrefix(id, "W"))
}

// sortedOnce is the list at path in order, and adds to ce each of its items
// that breaks r or repeats an earlier one.
func sortedOnce(ce *extension.ConfigError, path string, list []string, r rule) []string {
	seen := map[string]bool{}
	for i, v := range list {
		if !r.ok(v) {
			ce.Add(path+extension.ConfigPointer(i), r.code, r.says)
		} else if seen[v] {
			ce.Add(path+extension.ConfigPointer(i), "duplicate_item", "this is already in the list; list each once")
		}
		seen[v] = true
	}
	out := slices.Clone(list)
	sort.Strings(out)
	return out
}

// readPeople reads who may start Work by direct message, who may stop a run
// from its progress message and whose replies ask for feedback.
func (s *Settings) readPeople(ce *extension.ConfigError, c ExtensionConfig) {
	if dm := c.DirectMessages; dm != nil {
		if dm.Anyone == (len(dm.Users) > 0) {
			ce.Add("/direct_messages", "users_or_anyone", "direct_messages must list users or set anyone, not both")
		}
		if len(dm.Users) > 1000 {
			ce.Add("/direct_messages/users", "too_many_users", "direct_messages.users must list at most 1000 user IDs")
		}
		s.DirectMessages, s.DMAnyone = true, dm.Anyone
		s.DMUsers = sortedOnce(ce, "/direct_messages/users", dm.Users, userRule)
	}
	if pc := c.Progress; pc != nil {
		if len(pc.Stop) > 1000 {
			ce.Add("/progress/stop", "too_many_users", "progress.stop must list at most 1000 people")
		}
		for _, r := range sortedOnce(ce, "/progress/stop", pc.Stop, stopRule) {
			s.StopUsers = append(s.StopUsers, strings.TrimPrefix(r, "slack:"))
		}
		if len(pc.Stop) > 0 && !pc.Enabled {
			ce.Add("/progress/stop", "progress_not_enabled", "progress.stop needs progress enabled")
		}
		s.ProgressAfter = DefaultProgressAfter
		if n := pc.AfterSeconds; n != nil {
			if *n < 0 || *n > int(maxProgressAfter/time.Second) {
				ce.Add("/progress/after_seconds", "out_of_range", fmt.Sprintf("progress.after_seconds must be between 0 and %d", int(maxProgressAfter/time.Second)))
			}
			if !pc.Enabled {
				ce.Add("/progress/after_seconds", "progress_not_enabled", "progress.after_seconds needs progress enabled")
			}
			s.ProgressAfter = time.Duration(*n) * time.Second
		}
		if len(pc.Titles) > 0 && !pc.Enabled {
			ce.Add("/progress/titles", "progress_not_enabled", "progress.titles needs progress enabled")
		}
		for _, state := range slices.Sorted(maps.Keys(pc.Titles)) {
			at := extension.ConfigPointer("progress", "titles", state)
			if _, ok := progressTitles[state]; !ok {
				ce.Add(at, "unknown_state", "progress.titles is keyed by the states "+strings.Join(slices.Sorted(maps.Keys(progressTitles)), ", "))
			} else if !validProgressTitle(pc.Titles[state]) {
				ce.Add(at, "invalid_title", fmt.Sprintf("a progress title must be one line of 1-%d characters", maxProgressTitle))
			}
		}
		s.Progress, s.ProgressTitles = pc.Enabled, pc.Titles
	}
	if fc := c.Feedback; fc != nil {
		if len(fc.Bindings) > 1000 {
			ce.Add("/feedback/bindings", "too_many_bindings", "feedback.bindings must list at most 1000 bindings")
		}
		if len(fc.Bindings) > 0 && !fc.Enabled {
			ce.Add("/feedback/bindings", "feedback_not_enabled", "feedback.bindings needs feedback enabled")
		}
		s.Feedback, s.FeedbackBindings = fc.Enabled, sortedOnce(ce, "/feedback/bindings", fc.Bindings, namedRule)
	}
}

// readFailureReplies reads the replies for failed runs.
func (s *Settings) readFailureReplies(ce *extension.ConfigError, fr *FailureRepliesConfig) {
	if fr == nil {
		return
	}
	if !fr.Enabled && (fr.Text != "" || len(fr.Reasons) > 0) {
		ce.Add("/failure_replies", "failure_replies_not_enabled", "failure_replies.text and reasons need failure_replies enabled")
	}
	if len(fr.Reasons) > 100 {
		ce.Add("/failure_replies/reasons", "too_many_reasons", "failure_replies.reasons must list at most 100 reasons")
	}
	s.FailureReplies, s.FailureText, s.FailureTexts = fr.Enabled, DefaultFailureText, map[string]string{}
	says := fmt.Sprintf("a failure reply must be 1-%d characters", maxFailureText)
	if fr.Text != "" {
		if !validFailureText(fr.Text) {
			ce.Add("/failure_replies/text", "invalid_text", says)
		}
		s.FailureText = fr.Text
	}
	for _, reason := range slices.Sorted(maps.Keys(fr.Reasons)) {
		at := extension.ConfigPointer("failure_replies", "reasons", reason)
		if !domain.ValidTurnStatus(reason) {
			ce.Add(at, "invalid_reason", "failure_replies.reasons is keyed by reason codes, each a lower-case word such as secret_unavailable")
		}
		if !validFailureText(fr.Reasons[reason]) {
			ce.Add(at, "invalid_text", says)
		}
		s.FailureTexts[reason] = fr.Reasons[reason]
	}
}

// readUploads reads what slack.upload accepts.
func (s *Settings) readUploads(ce *extension.ConfigError, u *UploadsConfig) {
	if u == nil {
		return
	}
	s.Uploads, s.UploadMax = true, MaxUpload
	if u.MaxBytes != 0 {
		if u.MaxBytes < 1 || u.MaxBytes > MaxUpload {
			ce.Add("/uploads/max_bytes", "out_of_range", fmt.Sprintf("uploads.max_bytes must be 1-%d", MaxUpload))
		}
		s.UploadMax = u.MaxBytes
	}
	if len(u.MediaTypes) == 0 || len(u.MediaTypes) > 100 {
		ce.Add("/uploads/media_types", "invalid_media_types", "uploads.media_types must list 1-100 media types (*/* accepts any)")
	}
	s.UploadTypes = sortedOnce(ce, "/uploads/media_types", u.MediaTypes, mediaRule)
}

// readStart reads which messages start a conversation, and from when.
func (s *Settings) readStart(ce *extension.ConfigError, c ExtensionConfig) {
	s.Start, s.BotUser = c.Start, c.BotUserID
	switch s.Start {
	case "":
		s.Start = StartAll
	case StartAll, StartMention:
	default:
		ce.Add("/start", "unknown_start", "start must be all or mention")
	}
	if c.BotUserID != "" && !slackIDPattern.MatchString(c.BotUserID) {
		ce.Add("/bot_user_id", "invalid_user", "bot_user_id must be a Slack user ID (U…)")
	}
	if s.Start == StartMention && s.BotUser == "" {
		ce.Add("/bot_user_id", "missing_bot_user", "start mention needs bot_user_id")
	}
	switch c.ClaimFrom {
	case "", ClaimRegistration:
		s.Claim = ClaimRegistration
	case ClaimAll:
		s.Claim = ClaimAll
	default:
		t, err := time.Parse(time.RFC3339, c.ClaimFrom)
		if err != nil {
			ce.Add("/claim_from", "invalid_time", "claim_from must be registration, all or an RFC 3339 time")
		}
		s.ClaimSince = t.UTC()
	}
	if c.EarlierDaemonStoppedAt != "" {
		t, err := time.Parse(time.RFC3339, c.EarlierDaemonStoppedAt)
		if err != nil {
			ce.Add("/earlier_daemon_stopped_at", "invalid_time", "earlier_daemon_stopped_at must be an RFC 3339 time")
		}
		s.EarlierStopped = t.UTC()
	}
}

// readTimes reads how far back the entry looks and how often.
func (s *Settings) readTimes(ce *extension.ConfigError, c ExtensionConfig) {
	s.History = 336 * time.Hour
	if c.HistoryHours != 0 {
		if c.HistoryHours < 1 || c.HistoryHours > 24*90 {
			ce.Add("/history_hours", "out_of_range", "history_hours must be 1-2160")
		} else {
			s.History = time.Duration(c.HistoryHours) * time.Hour
		}
	}
	s.StartWindow = 24 * time.Hour
	if c.StartWindowHours != 0 {
		if c.StartWindowHours < 1 || time.Duration(c.StartWindowHours)*time.Hour > s.History {
			ce.Add("/start_window_hours", "out_of_range", "start_window_hours must be at least 1 and within history_hours")
		}
		s.StartWindow = time.Duration(c.StartWindowHours) * time.Hour
	}
	if s.StartWindow > s.History {
		s.StartWindow = s.History
	}
	s.Refresh = time.Hour
	if c.RefreshMinutes != 0 {
		if c.RefreshMinutes < 1 || c.RefreshMinutes > 24*60 {
			ce.Add("/refresh_minutes", "out_of_range", "refresh_minutes must be 1-1440")
		}
		s.Refresh = time.Duration(c.RefreshMinutes) * time.Minute
	}
	if c.ReconcileSeconds != 0 {
		// A pass reads only the window, so a longer gap would never be read.
		if c.ReconcileSeconds < 1 || c.ReconcileSeconds > 365*24*3600 || time.Duration(c.ReconcileSeconds)*time.Second > s.History {
			ce.Add("/reconcile_seconds", "out_of_range", "reconcile_seconds must be at least 1 and within history_hours")
		}
		s.Reconcile = time.Duration(c.ReconcileSeconds) * time.Second
	}
	s.PageSize = 200
	if c.HistoryPageSize != 0 {
		if c.HistoryPageSize < 1 || c.HistoryPageSize > 200 {
			ce.Add("/history_page_size", "out_of_range", "history_page_size must be 1-200")
		}
		s.PageSize = c.HistoryPageSize
	}
}

// readPosts reads which bindings may post, where, and what a reply to a post
// opens.
func (s *Settings) readPosts(ce *extension.ConfigError, post []PostGrant) {
	if len(post) > 100 {
		ce.Add("/post", "too_many_bindings", "post must list at most 100 bindings")
	}
	for i, g := range post {
		at := extension.ConfigPointer("post", i)
		if !idPattern.MatchString(g.Binding) {
			ce.Add(at+"/binding", "invalid_binding", "each post entry must name a binding")
		} else if _, dup := s.Post[g.Binding]; dup {
			ce.Add(at+"/binding", "duplicate_binding", "another post entry names this binding; give each binding one")
		}
		if len(g.Channels) == 0 || len(g.Channels) > 100 {
			ce.Add(at+"/channels", "invalid_channels", "a post entry must list 1-100 channels")
		}
		watched := rule{s.Watches, "channel_not_watched", "the entry's channels doesn't list this channel; a posted thread's replies are only seen in a watched channel"}
		if s.Post == nil {
			s.Post = map[string][]string{}
		}
		s.Post[g.Binding] = sortedOnce(ce, at+"/channels", g.Channels, watched)
		if g.FollowUp != nil {
			if len(g.FollowUp.Grants) > 100 {
				ce.Add(at+"/follow_up/grants", "too_many_grants", "follow_up.grants must list at most 100 grants")
			}
			if s.FollowUp == nil {
				s.FollowUp = map[string][]string{}
			}
			s.FollowUp[g.Binding] = append([]string{}, sortedOnce(ce, at+"/follow_up/grants", g.FollowUp.Grants, namedRule)...)
		}
	}
}

// readIdentities reads the names and icons bindings post under.
func (s *Settings) readIdentities(ce *extension.ConfigError, ids []BindingIdentity) {
	if len(ids) > 100 {
		ce.Add("/identities", "too_many_bindings", "identities must list at most 100 bindings")
	}
	for i, id := range ids {
		at := extension.ConfigPointer("identities", i)
		if !idPattern.MatchString(id.Binding) {
			ce.Add(at+"/binding", "invalid_binding", "each identities entry must name a binding")
		} else if _, dup := s.Identities[id.Binding]; dup {
			ce.Add(at+"/binding", "duplicate_binding", "another identities entry names this binding; give each binding one")
		}
		ce.Merge(at, id.check())
		if s.Identities == nil {
			s.Identities = map[string]BindingIdentity{}
		}
		s.Identities[id.Binding] = id
	}
}

func validProgressTitle(s string) bool {
	return strings.TrimSpace(s) != "" && utf8.RuneCountInString(s) <= maxProgressTitle && !strings.ContainsFunc(s, func(r rune) bool {
		return unicode.IsControl(r) || r == '\u2028' || r == '\u2029'
	})
}

func validFailureText(s string) bool {
	return strings.TrimSpace(s) != "" && utf8.RuneCountInString(s) <= maxFailureText
}

// check is what is wrong with the identity, each at its field's JSON pointer
// within it.
func (id BindingIdentity) check() *extension.ConfigError {
	ce := &extension.ConfigError{}
	if id.Username == "" && id.IconEmoji == "" && id.IconURL == "" {
		ce.Add("", "empty_identity", "set a username, an icon_emoji or an icon_url")
	}
	if id.Username != "" && (strings.TrimSpace(id.Username) != id.Username || len([]rune(id.Username)) > 80 || strings.ContainsAny(id.Username, "\r\n\t")) {
		ce.Add("/username", "invalid_username", "username must be 1-80 characters on one line, without surrounding spaces")
	}
	if id.IconEmoji != "" && id.IconURL != "" {
		ce.Add("/icon_url", "conflicting_fields", "set icon_emoji or icon_url, not both")
	}
	if id.IconEmoji != "" && !emojiPattern.MatchString(id.IconEmoji) {
		ce.Add("/icon_emoji", "invalid_emoji", "icon_emoji must be an emoji code between colons (:wrench:)")
	}
	if id.IconURL != "" {
		u, err := url.Parse(id.IconURL)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || len(id.IconURL) > 2000 {
			ce.Add("/icon_url", "invalid_url", "icon_url must be an https URL without credentials")
		}
	}
	return ce
}

// ValidateExtension is the config.Registry extension validator.
func ValidateExtension(data json.RawMessage, secretNames []string) error {
	_, err := ParseExtension(data, secretNames)
	return err
}

// entryBindings are the bindings an entry names, each once: those that post,
// have an identity or ask for feedback (inproc.ConfigType.Bindings).
func entryBindings(data json.RawMessage) []string {
	s, err := parseSettings(data, nil, false)
	if err != nil {
		return nil
	}
	names := slices.Concat(slices.Collect(maps.Keys(s.Post)), slices.Collect(maps.Keys(s.Identities)), s.FeedbackBindings)
	slices.Sort(names)
	return slices.Compact(names)
}

// RouteConfig is the opaque config of a `slack` route. Channels narrows the
// threads the route claims to those in the listed channels, and
// DirectMessages to direct messages with the app; with neither, the route
// claims every thread the entry observes. One entry can so serve several
// routes, each with its own binding and playbook; first match wins as usual.
type RouteConfig struct {
	Channels       []string `json:"channels,omitempty"`
	DirectMessages bool     `json:"direct_messages,omitempty"`
	// Start, all or mention, is what starts a conversation in the channels the
	// route takes, in place of the entry's start. Like that, it says nothing of
	// direct messages.
	Start string `json:"start,omitempty"`
	// Users are the Slack user IDs whose messages start a conversation on the
	// route; anyone else's is the next route's. It narrows whom the entry
	// admits (admit, direct_messages) and never adds to them.
	Users []string `json:"users,omitempty"`
}

// ParseRoute decodes and validates a route config. Its refusal is an
// *extension.ConfigError naming every field that is wrong.
func ParseRoute(data []byte) (RouteConfig, error) {
	var r RouteConfig
	if err := extension.DecodeConfig(data, &r); err != nil {
		return r, fmt.Errorf("%w: %w", errRoute, err)
	}
	ce := &extension.ConfigError{}
	if len(r.Channels) > 100 {
		ce.Add("/channels", "too_many_channels", "channels must list at most 100 channel IDs")
	}
	sortedOnce(ce, "/channels", r.Channels, channelRule)
	switch r.Start {
	case "", StartAll, StartMention:
		if r.Start != "" && r.DirectMessages && len(r.Channels) == 0 {
			ce.Add("/start", "start_without_channels", "start says nothing of direct messages, and this route takes nothing else: remove it, or list channels")
		}
	default:
		ce.Add("/start", "unknown_start", "start must be all or mention")
	}
	if len(r.Users) > 1000 {
		ce.Add("/users", "too_many_users", "users must list at most 1000 user IDs")
	}
	sortedOnce(ce, "/users", r.Users, routeUserRule)
	return r, ce.RefusedAs(errRoute)
}

// ValidateRoute is the config.Registry route-config validator.
func ValidateRoute(data json.RawMessage) error {
	_, err := ParseRoute(data)
	return err
}

// Selects reports whether the route claims a thread in channel.
func (r RouteConfig) Selects(channel string) bool {
	if len(r.Channels) == 0 && !r.DirectMessages {
		return true
	}
	if IsDirect(channel) {
		return r.DirectMessages
	}
	return slices.Contains(r.Channels, channel)
}

// Hears reports whether user's message may start a conversation on the route,
// as far as the route says (Users).
func (r RouteConfig) Hears(user string) bool {
	return len(r.Users) == 0 || slices.Contains(r.Users, user)
}
