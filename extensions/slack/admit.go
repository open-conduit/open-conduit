package slack

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// Who may start a conversation and be heard in one (issue #1374). A channel
// shared through Slack Connect, and a direct message, can hold people of
// another workspace, whom the entry's owner has not chosen to work for.

// Kinds of author admit.authors names. A member belongs to the workspace the
// entry is installed in, its guests included, and an external person to
// another one.
const (
	KindMember   = "member"
	KindExternal = "external"
	// AnyAuthor admits every kind.
	AnyAuthor = "*"
)

// Admit is whose messages start conversations and are heard in them.
type Admit struct {
	// Authors are the admitted kinds (KindMember, KindExternal), or
	// AnyAuthor. Unset, only members are.
	Authors []string `json:"authors,omitempty"`
}

// external reads whether a admits external people, and adds to ce what is wrong
// with admit.authors.
func (a *Admit) external(ce *extension.ConfigError) bool {
	if a == nil || a.Authors == nil {
		return false
	}
	if len(a.Authors) == 0 {
		ce.Add("/admit/authors", "missing_authors", "admit.authors must name at least one kind of author, or \"*\" for anyone")
		return false
	}
	var kinds []string
	known := true
	for i, k := range a.Authors {
		k = strings.ToLower(strings.TrimSpace(k))
		if k != KindMember && k != KindExternal && k != AnyAuthor {
			ce.Add(extension.ConfigPointer("admit", "authors", i), "unknown_author", "admit.authors takes member, external or \"*\"")
			known = false
		}
		kinds = append(kinds, k)
	}
	if slices.Contains(kinds, AnyAuthor) {
		return true
	}
	if known && !slices.Contains(kinds, KindMember) {
		// Slack doesn't always say whose a message is, and one it says
		// nothing about is taken for a member's, so this couldn't be kept.
		ce.Add("/admit/authors", "members_not_admitted", "admit.authors must include \"member\": the workspace's own people are always heard")
	}
	return slices.Contains(kinds, KindExternal)
}

// Admits reports whether a person's message p may start a conversation, or be
// heard in one: anyone's of the workspace the entry is installed in, and an
// external person's when admit.authors names them, or in a direct message when
// direct_messages lists them by ID. direct_messages' anyone is anyone of the
// workspace.
func (s Settings) Admits(p MessagePayload) bool {
	return !p.External || s.AdmitExternal || IsDirect(p.Channel) && s.namesDirect(p.User)
}

// notAdmitted says why Admits refuses p, and the setting that would change it.
func (s Settings) notAdmitted(p MessagePayload) string {
	more := ""
	if IsDirect(p.Channel) {
		more = ", or list them in direct_messages.users"
	}
	return fmt.Sprintf("user %s belongs to another Slack workspace, and the entry's admit.authors doesn't name \"external\"; set it to [\"member\", \"external\"]%s", p.User, more)
}

// origin is what a message alone doesn't say about who wrote it.
type origin struct {
	// ours: an app of one of this daemon's entries posted it.
	ours bool
	// external: its author belongs to another workspace than the entry's.
	external bool
}

// originOf reads m's origin for an entry with settings s and client c. posted
// reports whether one of this daemon's apps posted a message, nil for asking
// c alone.
func originOf(ctx context.Context, s Settings, c *Client, posted func(context.Context, Message) bool, m Message) origin {
	var o origin
	if markerOf(m.Metadata) != nil {
		// Only a marked message's class turns on it.
		if posted != nil {
			o.ours = posted(ctx, m)
		} else if c != nil {
			o.ours = c.posted(ctx, s.BotUser, m)
		}
	}
	o.external = external(ctx, s, c, m)
	return o
}

// external reports whether m's author belongs to another workspace than the
// entry's. user_team is their own. Slack sends it when team, beside it, is the
// channel's; a message without it carries the author's own in team. Either
// may be an Enterprise Grid organisation (E…) in place of a workspace: the
// installation's own says that they are colleagues and not from which of its
// workspaces. A message with neither says nothing of its author, who is taken
// for one of the workspace's.
func external(ctx context.Context, s Settings, c *Client, m Message) bool {
	t := m.UserTeam
	if t == "" {
		t = m.Team
	}
	switch {
	case t == "" || t == s.Team:
		return false
	case strings.HasPrefix(t, "E") && c != nil:
		// An organisation that can't be told from the installation's now is
		// taken for another. A later scan reads the message again.
		return c.identity(ctx).Enterprise != t
	}
	return true
}

// identityRetry is how long identity goes without asking Slack again after a
// failure.
const identityRetry = time.Minute

// identity is Self, or what it last was when Slack can't say now: who an app
// is doesn't change while its token stands.
func (c *Client) identity(ctx context.Context) Identity { return c.identityWithin(ctx, selfTTL) }

// identityWithin is identity from an answer less than ttl old, as selfWithin.
func (c *Client) identityWithin(ctx context.Context, ttl time.Duration) Identity {
	c.mu.Lock()
	known, wait := c.self, c.now().Before(c.selfRetry)
	c.mu.Unlock()
	if wait {
		return known
	}
	id, err := c.selfWithin(ctx, ttl)
	if err != nil {
		c.mu.Lock()
		c.selfRetry = c.now().Add(identityRetry)
		c.mu.Unlock()
		return known
	}
	return id
}

// posted reports whether the app the client's token is for posted m: by its
// bot user, or by its bot ID, which a message posted under a binding's own
// name carries instead. Never by the name a message shows.
func (c *Client) posted(ctx context.Context, botUser string, m Message) bool {
	if botUser != "" && m.User == botUser {
		return true
	}
	if m.BotID == "" {
		return false
	}
	id := c.identity(ctx)
	return id.BotID != "" && m.BotID == id.BotID
}

// mayHavePosted is posted for a caller that must not take the app's message for
// another's: it is also true of a message that could be the app's, when Slack
// can't say now which bot the app is.
func (c *Client) mayHavePosted(ctx context.Context, botUser string, m Message) bool {
	return c.posted(ctx, botUser, m) || m.User == "" && m.BotID != "" && c.identity(ctx).BotID == ""
}

// posted reports whether an app of one of this daemon's entries posted m, as
// opposed to an app that sent the same marker.
func (x *Extension) posted(ctx context.Context, m Message) bool {
	return slices.ContainsFunc(x.list(), func(s *source) bool { return s.client.posted(ctx, s.settings.get().BotUser, m) })
}

// installations are the workspaces a callback is for: the one the app got it
// through, first, and the one it was sent from when that is another. For a
// message by somebody of another workspace in a shared channel or a direct
// message, team_id is that person's, and context_team_id (and authorizations)
// the installation's. One of this workspace's people may equally be reported
// through another's installation of the app.
func (cb callback) installations() []string {
	in := cb.ContextTeamID
	for _, a := range cb.Authorizations {
		if in == "" {
			in = a.TeamID
		}
	}
	if in == "" || in == cb.TeamID {
		return []string{cb.TeamID}
	}
	return []string{in, cb.TeamID}
}

// authored is the callback's message m with the workspace it was sent from,
// when only the callback says it is another than the installation's.
func (cb callback) authored(m Message) Message {
	if in := cb.installations(); m.UserTeam == "" && m.Team == "" && len(in) > 1 {
		m.Team = in[1]
	}
	return m
}

// quoted is what somebody outside the organisation wrote, as a quotation, so
// that no line of it reads as a heading, an event or a teammate's.
func quoted(text string) string {
	text = strings.TrimSpace(lineBreaks.Replace(text))
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight("> "+l, " ")
	}
	return strings.Join(lines, "\n")
}

var lineBreaks = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\u2028", "\n", "\u2029", "\n", "\v", "\n", "\f", "\n", "\u0085", "\n")
