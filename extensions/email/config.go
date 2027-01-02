// Package email is the first-party email extension: mail sent to an entry's
// addresses starts `email.conversation` Work, one for each thread, a reply
// wakes the Work its thread belongs to, and an agent answers in the thread
// from the address the person wrote to.
//
// Mail comes and goes one of two ways (transport.go), behind the same source
// and the same rules: a mailbox the operator already has, read over IMAP and
// sent from over SMTP submission, or a hosted platform's own mail service,
// which hands each message over in a signed request and sends the answers
// itself.
//
// Whether a message is heard is decided once, as it is taken in (judge.go),
// and kept in the entry's log of mail (book.go), which is what doctor, the
// tools and every later read answer from. The package depends only on public
// contracts.
package email

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// Type is the registered connection, extension and route handler name.
const Type = "email"

// Connection secrets (keys of a connection's secret_refs).
const (
	// SecretPassword is the mailbox's password, or an app password, for both
	// IMAP and SMTP.
	SecretPassword = "password"
	// SecretSigning signs the requests between the daemon and a hosted
	// platform, in both directions (Sign).
	SecretSigning = "signing_secret"
)

var idPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)

// How a mail server's connection is secured.
const (
	// SecurityTLS is TLS from the first byte.
	SecurityTLS = "tls"
	// SecurityStartTLS upgrades a plain connection before anything is sent
	// over it, and gives up on a server that can't.
	SecurityStartTLS = "starttls"
	// SecurityNone is no encryption, for a server on this machine only.
	SecurityNone = "none"
)

// ServerConfig is a mail server.
type ServerConfig struct {
	Host string `json:"host"`
	// Port defaults to 993 for IMAP and 465 for SMTP.
	Port int `json:"port,omitempty"`
	// Security defaults to starttls on the ports that begin in the clear
	// (143 for IMAP, 587 and 25 for SMTP), and to tls on any other.
	Security string `json:"security,omitempty"`
}

// IMAPConfig is the server mail is read from.
type IMAPConfig struct {
	ServerConfig
	// Folder is the one folder mail is taken in from; default INBOX.
	Folder string `json:"folder,omitempty"`
	// Username is what IMAP signs in as, for a provider that has it differ
	// from SMTP's; default the connection's.
	Username string `json:"username,omitempty"`
}

// PlatformConfig is a hosted platform's own mail service.
type PlatformConfig struct {
	// URL is what the daemon's requests to it are below: POST <url>/messages
	// sends one, and GET <url>/messages/<id> reads one again.
	URL string `json:"url"`
}

// ConnectionConfig is the nonsecret config of an `email` connection: a mailbox
// (username, imap and smtp) or a platform, never both.
type ConnectionConfig struct {
	Username string          `json:"username,omitempty"`
	IMAP     *IMAPConfig     `json:"imap,omitempty"`
	SMTP     *ServerConfig   `json:"smtp,omitempty"`
	Platform *PlatformConfig `json:"platform,omitempty"`
}

// What a refused config is of, before what is wrong with it.
var (
	errConnection = errors.New("email connection")
	errExtension  = errors.New("email extension")
	errRoute      = errors.New("email route")
)

// ParseConnection decodes and defaults connection config. Its refusal is an
// *extension.ConfigError naming every field that is wrong.
func ParseConnection(data []byte) (ConnectionConfig, error) {
	var c ConnectionConfig
	if err := extension.DecodeConfig(data, &c); err != nil {
		return c, fmt.Errorf("%w: %w", errConnection, err)
	}
	ce := &extension.ConfigError{}
	if c.Platform != nil {
		if c.Username != "" || c.IMAP != nil || c.SMTP != nil {
			ce.Add("/platform", "mailbox_and_platform", "platform takes the place of username, imap and smtp: give one or the other")
		}
		c.Platform.URL = strings.TrimRight(c.Platform.URL, "/")
		u, err := url.Parse(c.Platform.URL)
		if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Scheme != "https" && (u.Scheme != "http" || !loopback(u.Hostname())) {
			ce.Add("/platform/url", "invalid_url", "platform.url must be an https URL without credentials or a query (http only on this machine)")
		}
		return c, ce.RefusedAs(errConnection)
	}
	if strings.TrimSpace(c.Username) == "" || strings.ContainsAny(c.Username, "\r\n") {
		ce.Add("/username", "missing_username", "username must be what the mailbox signs in as, usually its address")
	}
	if c.IMAP == nil {
		ce.Add("/imap", "missing_imap", `imap must name the server mail is read from, such as {"host": "imap.example.com"}`)
	} else {
		c.IMAP.check(ce, "/imap", 993, 143)
		if c.IMAP.Folder == "" {
			c.IMAP.Folder = "INBOX"
		}
		if c.IMAP.Username == "" {
			c.IMAP.Username = c.Username
		} else if strings.ContainsAny(c.IMAP.Username, "\r\n") {
			ce.Add("/imap/username", "invalid_username", "imap.username must be one line")
		}
	}
	if c.SMTP == nil {
		ce.Add("/smtp", "missing_smtp", `smtp must name the server mail is sent through, such as {"host": "smtp.example.com"}`)
	} else {
		c.SMTP.check(ce, "/smtp", 465, 587, 25)
	}
	return c, ce.RefusedAs(errConnection)
}

// check validates and defaults a server. plain are the ports whose
// connections begin unencrypted.
func (s *ServerConfig) check(ce *extension.ConfigError, path string, port int, plain ...int) {
	if s.Host == "" || strings.ContainsAny(s.Host, ":/@ \t\r\n") && net.ParseIP(s.Host) == nil {
		ce.Add(path+"/host", "invalid_host", "host must be the server's name, with no scheme or port")
	}
	if s.Port == 0 {
		s.Port = port
	}
	if s.Port < 1 || s.Port > 65535 {
		ce.Add(path+"/port", "out_of_range", "port must be from 1 to 65535")
	}
	switch s.Security {
	case "":
		s.Security = SecurityTLS
		if slices.Contains(plain, s.Port) {
			s.Security = SecurityStartTLS
		}
	case SecurityTLS, SecurityStartTLS:
	case SecurityNone:
		if !loopback(s.Host) {
			ce.Add(path+"/security", "unencrypted", "security none sends the password in the clear, so it is only for a server on this machine")
		}
	default:
		ce.Add(path+"/security", "unknown_security", "security must be tls, starttls or none")
	}
}

func (s ServerConfig) addr() string { return net.JoinHostPort(s.Host, fmt.Sprint(s.Port)) }

func loopback(host string) bool {
	ip := net.ParseIP(host)
	return strings.EqualFold(host, "localhost") || ip != nil && ip.IsLoopback()
}

// ValidateConnection is the config.Registry connection validator.
func ValidateConnection(data json.RawMessage) error {
	_, err := ParseConnection(data)
	return err
}

// AnyAuthor in admit.authors admits every sender whose mail passes the check.
const AnyAuthor = "*"

// Admit is whose mail starts conversations and is heard in them.
type Admit struct {
	// Authors are addresses ("ana@example.com"), domains ("example.com",
	// that domain alone and not those below it) or AnyAuthor.
	Authors []string `json:"authors"`
	// Lists hears mail that came through a mailing list, by the same rules
	// as any other. Without it, such mail is only recorded.
	Lists bool `json:"lists,omitempty"`
	// Automatic hears mail that says a system sent it (an invoice, an alert),
	// by the same rules as any other, and nothing ever answers it. An
	// automatic answer still isn't heard (automaticAnswer).
	Automatic bool `json:"automatic,omitempty"`
}

// AcknowledgeConfig turns on a short answer to people who aren't admitted.
type AcknowledgeConfig struct {
	Enabled bool `json:"enabled"`
	// Text is what it says; default DefaultAcknowledgement.
	Text string `json:"text,omitempty"`
}

// DefaultAcknowledgement is the answer to somebody who isn't admitted when the
// entry gives no text of its own.
const DefaultAcknowledgement = "This address is read by an automated assistant that only works for people its owner has listed, and you aren't one of them. Nobody has acted on your message."

// FailureRepliesConfig turns on replies for failed runs and gives their text.
type FailureRepliesConfig struct {
	Enabled bool `json:"enabled"`
	// Text is the reply for a failure Reasons doesn't list; default
	// DefaultFailureText.
	Text string `json:"text,omitempty"`
	// Reasons is the reply by the failure's reason code
	// (domain.FailureReason): the host's, such as secret_unavailable, or the
	// executor's own, such as chat-completions' auth and no_credit. A message
	// that waits is told by usage_limit, by secret_unavailable until a secret
	// its run needs is stored, by provider_unavailable while a service its run
	// needs isn't answering, or by the code a container provider refused its
	// launch with.
	Reasons map[string]string `json:"reasons,omitempty"`
}

// DefaultFailureText is the reply for a failed run when the entry gives no text
// of its own.
const DefaultFailureText = "Something went wrong and I couldn't finish this. The people who run me can see why."

// Projection controls what the entry sends.
type Projection struct {
	DryRun bool `json:"dry_run,omitempty"`
}

// ExtensionConfig is the opaque config of an `email` extension entry.
type ExtensionConfig struct {
	// Namespace is the stable source identity and correlation-key source.
	Namespace string `json:"namespace"`
	Scope     string `json:"scope"`
	// Addresses are every address the entry answers for: the mailbox's own
	// first, then any others that reach it, by an alias or forwarded from
	// elsewhere. Mail to any other address in the same mailbox is never
	// recorded or shown to an agent. SendsFrom says which one an answer comes
	// from.
	Addresses []string `json:"addresses"`
	// Admit is required: email has no "own people" to default to.
	Admit *Admit `json:"admit"`
	// AuthenticationResults names the receiving mail server whose verdicts
	// on SPF and DKIM the entry trusts: the first word of the
	// Authentication-Results header it adds, such as mx.google.com. Without
	// it, only a DKIM signature the daemon checks itself ties mail to its
	// sender's domain.
	AuthenticationResults string `json:"authentication_results,omitempty"`
	// DailyLimit is how many messages from one sender are heard in a day
	// (default DefaultDailyLimit). It is what ends a loop with a system that
	// doesn't mark its mail as automatic (judge.go).
	DailyLimit  int                `json:"daily_limit,omitempty"`
	Acknowledge *AcknowledgeConfig `json:"acknowledge,omitempty"`
	// ReplyAll is whether an answer is copied to everyone on the message it
	// answers, as a mail client's Reply all does (default true), or goes to
	// its sender alone.
	ReplyAll *bool `json:"reply_all,omitempty"`
	// FailureReplies, when enabled, sends one answer to whoever wrote a message
	// whose run failed and won't be tried again soon. Off by default.
	FailureReplies *FailureRepliesConfig `json:"failure_replies,omitempty"`
	// Send lists the bindings whose Work may begin a thread (email.send), and
	// whom each may write to. Without it nothing is sent but answers.
	Send []SendGrant `json:"send,omitempty"`
	// Read, when given, lists the only bindings whose Work may read the entry's
	// mail outside its own thread (email.list, email.read and email.file), and
	// to which of the entry's addresses. Without it, every binding of the scope
	// that is granted those operations may read all of it; an empty list leaves
	// each Work its own thread.
	Read *[]ReadGrant `json:"read,omitempty"`
	// HistoryHours is how long the log of mail is kept, and so how far back
	// email.list reads (default 336, 14 days).
	HistoryHours int `json:"history_hours,omitempty"`
	// ReconcileSeconds is how often the mailbox is read besides when the
	// server says it has new mail (default DefaultPoll, or DefaultIdlePoll
	// while the server is telling it).
	ReconcileSeconds int        `json:"reconcile_seconds,omitempty"`
	Projection       Projection `json:"projection,omitempty"`
}

// SendGrant lets a binding's Work write to some addresses, whoever wrote first.
type SendGrant struct {
	Binding string   `json:"binding"`
	To      []string `json:"to"`
}

// ReadGrant lets a binding's Work read the mail sent to some of the entry's
// addresses, whichever thread it is in.
type ReadGrant struct {
	Binding string `json:"binding"`
	// Addresses are among the entry's own; without any, it is all of them.
	Addresses []string `json:"addresses,omitempty"`
}

// Defaults of an entry.
const (
	DefaultDailyLimit = 100
	DefaultHistory    = 14 * 24 * time.Hour
	DefaultPoll       = time.Minute
	DefaultIdlePoll   = 10 * time.Minute

	maxAddresses = 100
	// maxRecipients bounds whom a binding may write to, and whom one email is to.
	maxRecipients = 100
	maxAuthors    = 1000
	maxDailyLimit = 10000
	maxHistory    = 90 * 24 * time.Hour
	maxAckText    = 3000
	// maxFailureText bounds a failure reply's text, in characters.
	maxFailureText = 3000
)

// Settings is a parsed, defaulted extension entry.
type Settings struct {
	Namespace, Scope string
	// Addresses are the entry's own, in lower case, in the config's order.
	Addresses []string
	// Authors are the admitted addresses and domains, in lower case.
	Authors    []string
	Lists      bool
	Automatic  bool
	TrustedBy  string
	DailyLimit int
	// Acknowledgement is what somebody who isn't admitted is told, "" for
	// nothing.
	Acknowledgement string
	// SenderOnly is that answers are copied to nobody.
	SenderOnly bool
	// FailureReplies turns on replies for failed runs; FailureTexts is their
	// text by reason code, and FailureText any other's.
	FailureReplies bool
	FailureText    string
	FailureTexts   map[string]string
	// Send is whom each binding may write to first, in lower case.
	Send map[string][]string
	// Read is which of the entry's addresses each binding may read the mail of,
	// in lower case; nil is every binding, and all of them.
	Read    map[string][]string
	History time.Duration
	// Poll is the entry's own reading interval, zero for the default.
	Poll   time.Duration
	DryRun bool
}

func validNamespace(ns string) bool {
	return ns != "" && len(ns) <= 1024 && !strings.HasPrefix(ns, "core.") && !strings.ContainsAny(ns, " \t\r\n")
}

// ParseExtension decodes, validates and defaults an extension entry. Its
// refusal is an *extension.ConfigError naming every field that is wrong.
func ParseExtension(data []byte) (Settings, error) {
	var c ExtensionConfig
	if err := extension.DecodeConfig(data, &c); err != nil {
		return Settings{}, fmt.Errorf("%w: %w", errExtension, err)
	}
	ce := &extension.ConfigError{}
	s := Settings{Namespace: c.Namespace, Scope: c.Scope, DailyLimit: DefaultDailyLimit, History: DefaultHistory, DryRun: c.Projection.DryRun,
		SenderOnly: c.ReplyAll != nil && !*c.ReplyAll}
	if !validNamespace(c.Namespace) {
		ce.Add("/namespace", "invalid_namespace", "namespace must be a stable secret-free identifier outside core.*")
	}
	if !idPattern.MatchString(c.Scope) {
		ce.Add("/scope", "invalid_scope", "scope must be a scope id")
	}
	if len(c.Addresses) == 0 || len(c.Addresses) > maxAddresses {
		ce.Add("/addresses", "invalid_addresses", "addresses must list 1-100 email addresses")
	}
	s.Addresses = readAddresses(ce, "/addresses", c.Addresses)
	s.readAdmit(ce, c.Admit)
	if c.AuthenticationResults != "" {
		s.TrustedBy = strings.ToLower(c.AuthenticationResults)
		if !authservPattern.MatchString(s.TrustedBy) {
			ce.Add("/authentication_results", "invalid_server", "authentication_results must be the first word of the Authentication-Results header your mail server adds, such as mx.google.com")
		}
	}
	if c.DailyLimit != 0 {
		s.DailyLimit = c.DailyLimit
	}
	if s.DailyLimit < 1 || s.DailyLimit > maxDailyLimit {
		ce.Add("/daily_limit", "out_of_range", "daily_limit must be from 1 to 10000")
	}
	if c.HistoryHours != 0 {
		s.History = time.Duration(c.HistoryHours) * time.Hour
	}
	if s.History < time.Hour || s.History > maxHistory {
		ce.Add("/history_hours", "out_of_range", "history_hours must be from 1 to 2160 (90 days)")
	}
	s.Poll = time.Duration(c.ReconcileSeconds) * time.Second
	if c.ReconcileSeconds != 0 && (s.Poll < time.Second || s.Poll > 24*time.Hour) {
		ce.Add("/reconcile_seconds", "out_of_range", "reconcile_seconds must be from 1 to 86400")
	}
	if a := c.Acknowledge; a != nil && a.Enabled {
		s.Acknowledgement = strings.TrimSpace(a.Text)
		if s.Acknowledgement == "" {
			s.Acknowledgement = DefaultAcknowledgement
		}
		if len(s.Acknowledgement) > maxAckText {
			ce.Add("/acknowledge/text", "too_long", "acknowledge.text must be at most 3000 bytes")
		}
	}
	s.readFailureReplies(ce, c.FailureReplies)
	s.readSend(ce, c.Send)
	s.readRead(ce, c.Read)
	return s, ce.RefusedAs(errExtension)
}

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
	valid := func(text string) bool {
		return strings.TrimSpace(text) != "" && utf8.RuneCountInString(text) <= maxFailureText
	}
	if fr.Text != "" {
		if s.FailureText = fr.Text; !valid(fr.Text) {
			ce.Add("/failure_replies/text", "invalid_text", says)
		}
	}
	for _, reason := range slices.Sorted(maps.Keys(fr.Reasons)) {
		at := extension.ConfigPointer("failure_replies", "reasons", reason)
		if !domain.ValidTurnStatus(reason) {
			ce.Add(at, "invalid_reason", "failure_replies.reasons is keyed by reason codes, each a lower-case word such as secret_unavailable")
		}
		if s.FailureTexts[reason] = fr.Reasons[reason]; !valid(fr.Reasons[reason]) {
			ce.Add(at, "invalid_text", says)
		}
	}
}

func (s *Settings) readSend(ce *extension.ConfigError, grants []SendGrant) {
	if len(grants) > 100 {
		ce.Add("/send", "too_many_bindings", "send must list at most 100 bindings")
	}
	s.Send = map[string][]string{}
	for i, g := range grants {
		at := extension.ConfigPointer("send", i)
		if !idPattern.MatchString(g.Binding) {
			ce.Add(at+"/binding", "invalid_binding", "each send entry must name a binding")
		} else if _, dup := s.Send[g.Binding]; dup {
			ce.Add(at+"/binding", "duplicate_binding", "another send entry names this binding; give each binding one")
		}
		if len(g.To) == 0 || len(g.To) > maxRecipients {
			ce.Add(at+"/to", "invalid_recipients", "to must list 1-100 email addresses the binding may write to")
		}
		s.Send[g.Binding] = readAddresses(ce, at+"/to", g.To)
	}
}

func (s *Settings) readRead(ce *extension.ConfigError, grants *[]ReadGrant) {
	if grants == nil {
		return
	}
	if len(*grants) > 100 {
		ce.Add("/read", "too_many_bindings", "read must list at most 100 bindings")
	}
	s.Read = map[string][]string{}
	for i, g := range *grants {
		at := extension.ConfigPointer("read", i)
		if !idPattern.MatchString(g.Binding) {
			ce.Add(at+"/binding", "invalid_binding", "each read entry must name a binding")
		} else if _, dup := s.Read[g.Binding]; dup {
			ce.Add(at+"/binding", "duplicate_binding", "another read entry names this binding; give each binding one")
		}
		if g.Addresses != nil && len(g.Addresses) == 0 {
			ce.Add(at+"/addresses", "invalid_addresses", "addresses must list some of the entry's addresses; leave it out for all of them")
		}
		own := readAddresses(ce, at+"/addresses", g.Addresses)
		for j, a := range g.Addresses {
			if c := canonicalAddress(a); c != "" && !s.Owns(c) {
				ce.Add(at+extension.ConfigPointer("addresses", j), "address_not_the_entrys", "the entry's addresses doesn't list this one, so it has no mail to read")
			}
		}
		if len(g.Addresses) == 0 {
			own = s.Addresses
		}
		s.Read[g.Binding] = own
	}
}

// MayRead reports whether Work running on binding may read the entry's mail to
// address that is in another thread than its own.
func (s Settings) MayRead(binding, address string) bool {
	return s.Read == nil || slices.Contains(s.Read[binding], address)
}

// MayWrite reports whether Work running on binding may begin a thread with
// address.
func (s Settings) MayWrite(binding, address string) bool {
	return address != "" && slices.Contains(s.Send[binding], address)
}

// FailureReply is the reply for a run that failed for reason ("" when it gave
// none): the operator's text, never anything of the run's.
func (s Settings) FailureReply(reason string) string {
	if t, ok := s.FailureTexts[reason]; ok {
		return t
	}
	return s.FailureText
}

// authservPattern is an authentication service identifier (RFC 8601 section
// 2.2) as a server names itself: a host name, in practice.
var authservPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9._-]{0,251}[a-z0-9])?$`)

func (s *Settings) readAdmit(ce *extension.ConfigError, a *Admit) {
	if a == nil || len(a.Authors) == 0 {
		ce.Add("/admit/authors", "missing_authors", `admit.authors must list who is heard: addresses, domains, or "*" for anyone whose mail passes the sender check`)
		return
	}
	if len(a.Authors) > maxAuthors {
		ce.Add("/admit/authors", "too_many_authors", "admit.authors takes at most 1000 addresses and domains")
		return
	}
	s.Lists, s.Automatic = a.Lists, a.Automatic
	for i, v := range a.Authors {
		v = strings.ToLower(strings.TrimSpace(v))
		if v != AnyAuthor && !strings.Contains(v, "@") {
			v = asciiDomain(v)
		} else if v != AnyAuthor {
			v = canonicalAddress(v)
		}
		if v == "" {
			ce.Add(extension.ConfigPointer("admit", "authors", i), "invalid_author", `admit.authors takes addresses (ana@example.com), domains (example.com) and "*"`)
			continue
		}
		if !slices.Contains(s.Authors, v) {
			s.Authors = append(s.Authors, v)
		}
	}
}

// readAddresses reads a list of an entry's or a route's own addresses.
func readAddresses(ce *extension.ConfigError, path string, list []string) []string {
	var out []string
	for i, v := range list {
		a := canonicalAddress(v)
		switch {
		case a == "":
			ce.Add(path+extension.ConfigPointer(i), "invalid_address", "each address must be a plain email address, such as support@example.com")
		case slices.Contains(out, a):
			ce.Add(path+extension.ConfigPointer(i), "duplicate_address", "this address is already in the list")
		default:
			out = append(out, a)
		}
	}
	return out
}

// Admits reports whether the entry admits a sender, whose mail has already
// passed the check that ties it to their domain (Verdicts).
func (s Settings) Admits(address string) bool {
	return slices.Contains(s.Authors, AnyAuthor) || s.Names(address)
}

// Names reports whether admit.authors lists an address, or its domain, itself.
func (s Settings) Names(address string) bool {
	return address != "" && (slices.Contains(s.Authors, address) || slices.Contains(s.Authors, domainOf(address)))
}

// AdmitsAnyone reports whether the entry admits people nobody chose.
func (s Settings) AdmitsAnyone() bool { return slices.Contains(s.Authors, AnyAuthor) }

// Owns reports whether address is one of the entry's own.
func (s Settings) Owns(address string) bool {
	return address != "" && slices.Contains(s.Addresses, address)
}

// SendsFrom is the address an answer to a message comes from: the one it was
// written to when that is at the domain of the first the entry lists, which is
// the mailbox's own, and otherwise that first one. An address forwarded from
// another domain can't be answered as: this mailbox's server doesn't sign or
// send for that domain, so the answer would be refused or taken for a forgery.
func (s Settings) SendsFrom(writtenTo string) string {
	if s.Owns(writtenTo) && domainOf(writtenTo) == domainOf(s.Addresses[0]) {
		return writtenTo
	}
	return s.Addresses[0]
}

// ValidateExtension is the config.Registry extension validator.
func ValidateExtension(data json.RawMessage, _ []string) error {
	_, err := ParseExtension(data)
	return err
}

// entryBindings are the bindings an entry names, each once: those that may
// write first or read its mail (inproc.ConfigType.Bindings).
func entryBindings(data json.RawMessage) []string {
	s, err := ParseExtension(data)
	if err != nil {
		return nil
	}
	names := slices.Concat(slices.Collect(maps.Keys(s.Send)), slices.Collect(maps.Keys(s.Read)))
	slices.Sort(names)
	return slices.Compact(names)
}

// RouteConfig is an `email` route's config.
type RouteConfig struct {
	// Addresses narrows the route to conversations begun with a message to
	// one of these addresses; without it the route takes every address of the
	// scope's entries.
	Addresses []string `json:"addresses,omitempty"`
}

// ParseRoute parses a route's config. Its refusal is an
// *extension.ConfigError naming every field that is wrong.
func ParseRoute(data []byte) (RouteConfig, error) {
	var c RouteConfig
	if err := extension.DecodeConfig(data, &c); err != nil {
		return c, fmt.Errorf("%w: %w", errRoute, err)
	}
	ce := &extension.ConfigError{}
	c.Addresses = readAddresses(ce, "/addresses", c.Addresses)
	return c, ce.RefusedAs(errRoute)
}

// Selects reports whether the route takes conversations with address.
func (c RouteConfig) Selects(address string) bool {
	return len(c.Addresses) == 0 || slices.Contains(c.Addresses, address)
}

// ValidateRoute is the config.Registry route validator.
func ValidateRoute(data json.RawMessage) error {
	_, err := ParseRoute(data)
	return err
}

// strict decodes JSON rejecting unknown fields and trailing data; an empty
// document is an empty object.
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
