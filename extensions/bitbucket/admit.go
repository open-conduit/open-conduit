package bitbucket

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extensions/tracker"
	"github.com/open-conduit/open-conduit/storage"
)

// What the author of a comment or a pull request is to the repository's
// workspace. Bitbucket doesn't say so on either, so it is asked who the
// workspace's members are.
const (
	// KindMember is a member of the workspace, and is the team's own.
	KindMember = "member"
	// KindExternal is any other person.
	KindExternal = "external"
	// KindApp is an app, or an access token that isn't the connection's own.
	KindApp = "app"
)

// authorKinds are what admit.authors may name.
func authorKinds() tracker.AuthorKinds {
	return tracker.AuthorKinds{Own: KindMember, Outside: []string{KindExternal, KindApp}}
}

// Admit is whose comments the agents of the tracker's issues hear, and whose
// pull requests join those issues.
type Admit struct {
	// Authors are the admitted kinds of author (authorKinds), or
	// tracker.AnyAuthor. Unset, only the workspace's members are.
	Authors []string `json:"authors,omitempty"`
	// Forks lets an admitted author's pull request from a fork join an issue.
	Forks bool `json:"forks,omitempty"`
}

// Admits reports whether the entry admits an author of kind, "" being the
// team's own people and the connection's own account.
func (s Settings) Admits(kind string) bool { return tracker.Admits(s.Authors, kind) }

// following is s with whom now, the entry's current config, admits. The rest
// stays as the entry was registered.
func (s Settings) following(now Settings) Settings {
	s.Authors, s.Forks = now.Authors, now.Forks
	return s
}

// current is s with whom the config stored for its scope admits now, which the
// route reads too, so that everything agrees about an author.
func (s Settings) current(ctx context.Context, store storage.Store, now time.Time) (Settings, error) {
	if store == nil {
		return s, nil
	}
	var scope domain.Scope
	err := storage.View(ctx, store, now, func(tx storage.Tx) error {
		var err error
		scope, err = tx.Scope(domain.ID(s.Scope))
		return err
	})
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return s, err
	}
	if now, ok := settingsFor(scope, s.Namespace); ok {
		return s.following(now), nil
	}
	return s, nil
}

// forked reports whether a pull request's source is another repository, or a
// fork since deleted, for which Bitbucket names none.
func (s Settings) forked(p rawPR) bool {
	if p.Source.Repository == nil || p.Source.Repository.FullName == "" {
		return true
	}
	into := s.Repo
	if d := p.Destination.Repository; d != nil && d.FullName != "" {
		into = d.FullName // as it is named now, when the config has an old name
	}
	return !strings.EqualFold(p.Source.Repository.FullName, into)
}

// errUnknownAuthor is that Bitbucket refuses to say who the workspace's
// members are, so whether an author is one isn't known. They are not admitted,
// and not taken for a stranger either: a comment is judged once, and a
// member's would never be heard.
var errUnknownAuthor = errors.New("bitbucket: this connection may not read the workspace's members")

// outsider is the kind of an author outside the team, "" for a member of the
// workspace and for the connection's own account.
func (c *Client) outsider(ctx context.Context, s Settings, u rawUser) (string, error) {
	if u.UUID != "" {
		own, err := c.Account(ctx)
		if err != nil {
			return "", err
		}
		if own == u.UUID {
			return "", nil
		}
	}
	if u.app() {
		return KindApp, nil
	}
	if u.UUID == "" {
		return KindExternal, nil // a deleted account
	}
	member, err := c.member(ctx, s, u.UUID)
	switch {
	case errors.Is(err, errUnknownAuthor) && s.Admits(KindExternal):
		// Heard either way, and their words are then quoted as a stranger's.
		return KindExternal, nil
	case err != nil:
		return "", err
	case member:
		return "", nil
	}
	return KindExternal, nil
}

// joins reports whether pull request p is one of the issue it names, and the
// kind of its author when they are outside the team. Anyone who can read a
// repository can open a pull request whose branch, title or description names
// an issue.
func (c *Client) joins(ctx context.Context, s Settings, p rawPR) (bool, string, error) {
	if s.forked(p) && !s.Forks {
		return false, "", nil
	}
	if own, err := c.presumedOwn(ctx, s, p); err != nil || own {
		return own, "", err
	}
	kind, err := c.outsider(ctx, s, p.Author)
	if errors.Is(err, errUnknownAuthor) {
		return false, "", nil
	}
	return err == nil && s.Admits(kind), kind, err
}

// presumedOwn reports whether p is taken for the connection's own while the
// account it writes as isn't known: a program opened it, from a branch of the
// repository itself that is an issue's agent's. An access token that can't ask
// who it is may have opened p before accounts were recorded, and nothing else
// would bring p's news to its agent. What p holds is what was pushed to that
// branch, and only comments by the account, once known, are its own.
func (c *Client) presumedOwn(ctx context.Context, s Settings, p rawPR) (bool, error) {
	if s.TrackerNS == "" || !p.Author.app() || s.forked(p) || s.branchIssue(p.Source.Branch.Name) == "" {
		return false, nil
	}
	own, err := c.Account(ctx)
	return err == nil && own == "", err
}

// recognise learns the account the connection writes as, when it isn't known,
// from a comment that outbox records it posted. Anyone can copy the comment's
// mark, and the record holds the one comment that was posted with it.
func (c *Client) recognise(ctx context.Context, outbox *tracker.Outbox, comments ...rawComment) error {
	if outbox == nil || outbox.Store == nil {
		return nil
	}
	for _, x := range comments {
		_, a := Unmark(x.Content.Raw)
		if a == nil || a.Intent == "" {
			continue
		}
		if own, err := c.Account(ctx); err != nil || own != "" {
			return err
		}
		if by, err := outbox.PostedBy(ctx, a.Intent, strconv.Itoa(x.ID)); err != nil {
			return err
		} else if by != "" {
			c.wrote(ctx, x.User)
			return nil
		}
	}
	return nil
}

// memberFor bounds how long an answer about the workspace's members is
// believed, so that a scan doesn't ask about an author for each comment.
const memberFor = 10 * time.Minute

type membership struct {
	member bool
	err    error // errUnknownAuthor, or nil
	at     time.Time
}

// refusedAccess reports whether Bitbucket turned a read down. It may answer an
// access token that lacks the scope as it does one it doesn't know.
func refusedAccess(err error) bool {
	return tracker.Refused(err) || errors.Is(err, tracker.ErrCredentialRefused)
}

// member reports whether account is a member of the repository's workspace.
func (c *Client) member(ctx context.Context, s Settings, account string) (bool, error) {
	c.mu.Lock()
	m, ok := c.members[account]
	c.mu.Unlock()
	if ok && c.now().Sub(m.at) < memberFor {
		return m.member, m.err
	}
	_, err := c.api.Do(ctx, http.MethodGet, c.membersPath(s)+"/"+url.PathEscape(account), nil, nil)
	m = membership{member: err == nil, at: c.now()}
	switch {
	case errors.Is(err, tracker.ErrNotFound):
		// The answer for somebody who isn't a member, and for a workspace
		// whose members the connection can't see.
		if m.err = c.ReadsMembers(ctx, s); m.err != nil && !errors.Is(m.err, errUnknownAuthor) {
			return false, m.err
		}
	case err != nil && refusedAccess(err):
		m.err = errUnknownAuthor
	case err != nil:
		return false, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.members) > 10000 || c.members == nil {
		c.members = map[string]membership{}
	}
	c.members[account], c.unread = m, m.err != nil
	return m.member, m.err
}

func (c *Client) membersPath(s Settings) string {
	return c.conn.APIURL + "/workspaces/" + url.PathEscape(s.Workspace) + "/members"
}

// ReadsMembers proves that the connection can read the members of the
// repository's workspace.
func (c *Client) ReadsMembers(ctx context.Context, s Settings) error {
	_, err := c.api.Do(ctx, http.MethodGet, c.membersPath(s)+"?pagelen=1", nil, nil)
	if err != nil && refusedAccess(err) {
		return errUnknownAuthor
	}
	return err
}

// MembersUnread reports whether the last read of who is a member was refused
// (doctor).
func (c *Client) MembersUnread() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.unread
}

// accountNamespace is the KV namespace of the account each connection was last
// seen to write as, for one that can't ask.
const accountNamespace = "bitbucket.account"

// Account is the ID of the account the connection writes as, "" when that
// isn't known. An access token without the account scope may not ask who it
// is, so for one it is the author of what it last wrote (wrote).
func (c *Client) Account(ctx context.Context) (string, error) {
	id, err := c.account.Get(c.now(), func() (string, error) {
		var u rawUser
		_, err := c.api.Do(ctx, http.MethodGet, c.conn.APIURL+"/user", nil, &u)
		if errors.Is(err, tracker.ErrCredentialRefused) && c.conn.Auth == "bearer" {
			return "", nil
		}
		return u.UUID, err
	})
	if err != nil || id != "" {
		return id, err
	}
	c.mu.Lock()
	id = c.writer
	c.mu.Unlock()
	if id != "" || c.store == nil {
		return id, nil
	}
	err = storage.View(ctx, c.store, c.now(), func(tx storage.Tx) error {
		v, err := tx.Get(accountNamespace, c.connection)
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		id = string(v)
		return err
	})
	return id, err
}

// wrote records u, the author Bitbucket gave something the connection wrote,
// as its account. What was written stands whatever comes of this, so a failure
// is left to the next write.
func (c *Client) wrote(ctx context.Context, u rawUser) {
	c.mu.Lock()
	known := u.UUID == "" || u.UUID == c.writer
	if !known {
		c.writer = u.UUID
	}
	c.mu.Unlock()
	if known || c.store == nil {
		return
	}
	_ = c.store.Transact(context.WithoutCancel(ctx), storage.Guard{Now: c.now()}, func(tx storage.Tx) error {
		return tx.Put(accountNamespace, c.connection, []byte(u.UUID))
	})
}

// Render tells an agent of news by someone outside the team, as the tracker's
// does (tracker.RenderOutside). The generic renderer shows everyone else's.
func (*Extension) Render(_ context.Context, e domain.Event) (string, bool) { return renderEvent(e) }

func renderEvent(e domain.Event) (string, bool) {
	switch e.Type {
	case TypeCommentHuman, TypeCommentBot, TypeCommentAgent:
		var p CommentPayload
		if e.Data.Schema != SchemaComment || json.Unmarshal(e.Data.Data, &p) != nil || p.AuthorKind == "" {
			return "", false
		}
		what := fmt.Sprintf("Comment on PR #%d", p.Number)
		if p.Path != "" {
			what = fmt.Sprintf("Inline comment on PR #%d", p.Number)
		}
		what += fmt.Sprintf(" (reply with `call %s {\"number\": %d, \"comment_id\": %d, \"body\": …}`)", OpPRReply, p.Number, p.ID)
		file := p.Path
		if file != "" && p.Line > 0 {
			file += fmt.Sprintf(":%d", p.Line)
		}
		return tracker.RenderOutside(what, p.AuthorKind, e.OccurredAt, p.Body, [2]string{"Author", p.Author}, [2]string{"File", file}, [2]string{"Link", p.URL}), true
	case TypePullOpen, TypePullClosed, TypePullMerged:
		var p PullPayload
		if e.Data.Schema != SchemaPull || json.Unmarshal(e.Data.Data, &p) != nil || p.AuthorKind == "" {
			return "", false
		}
		return tracker.RenderOutside(fmt.Sprintf("PR #%d (%s)", p.Number, p.State), p.AuthorKind, e.OccurredAt, p.Body,
			[2]string{"Title", p.Title}, [2]string{"Author", p.Author}, [2]string{"Branch", p.HeadRef}, [2]string{"Link", p.URL}), true
	}
	return "", false
}
