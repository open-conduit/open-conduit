package github

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Standing is what a comment's author was to the entry that observed it,
// decided once, when the comment was first observed, and carried by its Event
// (CommentPayload.Standing). The route, a wait's filter and a render so
// answer alike about one comment, whenever they are asked and whatever its
// author or the config has become since.
type Standing string

const (
	// StandingConnection is the account a `github` connection of this
	// daemon writes as, so a mark in the comment says which Work wrote it.
	StandingConnection Standing = "connection"
	// StandingAuthor is someone admit.authors admits: they may start Work.
	StandingAuthor Standing = "author"
	// StandingCommenter is a login admit.commenters names, or with "*"
	// anyone but a bot. They are heard, and start nothing.
	StandingCommenter Standing = "commenter"
	// StandingNone is anyone else, heard only where the Work's route names
	// them (CommentPayload.heard). So only a route may make their comment
	// input (domain.Event.RouteOnly).
	StandingNone Standing = "none"
	// StandingOther is anyone else whose login the config names for another
	// account (namedAccounts.other). They are heard nowhere.
	StandingOther Standing = "other_account"
)

// admitted reports whether the entry itself hears the author. One whose
// standing wasn't recorded is taken to be.
func (at Standing) admitted() bool { return at != StandingNone && at != StandingOther }

// heard reports whether the comment, of type typ, is news for an agent on
// Work whose route names the logins named. A comment accepted before its
// author's standing was recorded has none, and is heard as it was then:
// whoever wrote it, unless a bot did.
func (p CommentPayload) heard(typ string, named []string) bool {
	switch p.Standing {
	case "":
		return typ != TypeCommentBot
	case StandingOther:
		return false
	case StandingNone:
		// Most bots' comments are another tool's output (a coverage
		// report, a deploy's progress), so one without an agent's mark is
		// heard only when admit.commenters names the bot.
		return typ != TypeCommentBot && namesLogin(named, p.Author)
	}
	return true
}

// wroteBy reports whether the agent on work wrote the comment itself. Anyone
// can copy a mark, so it counts only from an account of this daemon's.
func (p CommentPayload) wroteBy(work domain.ID) bool {
	return p.Agent != nil && (p.Standing == StandingConnection || p.Standing == "") && (p.Agent.Work == "" || p.Agent.Work == string(work))
}

// bareReview reports whether the comment is a review nobody wrote anything
// in. An agent's still carries its mark, which GitHub doesn't show.
func (p CommentPayload) bareReview() bool {
	return p.Kind == KindReview && shown(p.Body) == ""
}

// approves reports whether the comment is a review that approves the PR,
// GitHub's word for asking for no change, whatever its text goes on to say.
// Webhooks write the state in lower case and the API in upper case.
func (p CommentPayload) approves() bool {
	return p.Kind == KindReview && strings.EqualFold(p.State, "APPROVED")
}

// topic names the point an inline reply is about, for an approval to settle
// (closed); "" for any other comment, which asks for something of its own.
func (p CommentPayload) topic() string {
	if p.Kind != KindReviewComment || p.InReplyTo == 0 {
		return ""
	}
	return replyTopic(p.ID)
}

// closed is the topics of the replies an approval closes.
func (p CommentPayload) closed() (topics []string) {
	if !p.approves() {
		return nil
	}
	for _, id := range p.Closes {
		topics = append(topics, replyTopic(id))
	}
	return topics
}

func replyTopic(id int64) string { return "reply/" + strconv.FormatInt(id, 10) }

// standing is what an account is to a repository, as admission reads it
// (Settings.authorRefusal).
type standing struct {
	association, permission string
	// connection marks the account a `github` connection of this daemon
	// writes as (AccountsFunc).
	connection bool
}

// authors reports whether admit.authors admits login.
func (at standing) authors(s Settings, login string) bool {
	return s.authorRefusal("comment", login, at.association, at.permission, false) == ""
}

// namesCommenter reports whether admit.commenters names user, as the account it named.
func (n *normalizer) namesCommenter(user rawUser) bool {
	return namesLogin(n.s.Commenters, user.Login) && !n.names.other(user)
}

// hears reports whether admit.commenters lets user, who isn't a bot, in.
func (n *normalizer) hears(user rawUser) bool {
	return slices.Contains(n.s.Commenters, AnyAuthor) || n.namesCommenter(user)
}

// unheard is the Standing of a user the entry doesn't hear.
func (n *normalizer) unheard(user rawUser) Standing {
	if n.names.other(user) {
		return StandingOther
	}
	return StandingNone
}

// currentSettings is the settings the config stored for s's scope has now for
// the entry s was registered from (settingsFor), which may have changed since
// the daemon started. It is false when the scope has no such entry.
func currentSettings(ctx context.Context, store storage.Store, now time.Time, s Settings) (Settings, bool, error) {
	var scope domain.Scope
	err := storage.View(ctx, store, now, func(tx storage.Tx) error {
		var err error
		scope, err = tx.Scope(domain.ID(s.Scope))
		return err
	})
	if errors.Is(err, storage.ErrNotFound) {
		return Settings{}, false, nil
	}
	if err != nil {
		return Settings{}, false, err
	}
	current, ok := settingsFor(scope, s.Namespace)
	return current, ok, nil
}

// routeAuthors is the logins named by the route that created w, among its
// scope's effective routes: none for Work no `github` route created.
func routeAuthors(routes []domain.Route, w domain.Work) []string {
	for _, r := range routes {
		if w.Route == "" || r.Name != w.Route || r.Handler != Type {
			continue
		}
		if rc, err := ParseRoute(r.Config.Data); err == nil {
			return rc.Authors
		}
	}
	return nil
}

// authorsNamedFor is routeAuthors for the Work that news on key reaches
// (holderInTx), by the config as it is now: none while nothing owns it.
func authorsNamedFor(ctx context.Context, store storage.Store, now time.Time, key domain.CorrelationKey) ([]string, error) {
	var out []string
	err := storage.View(ctx, store, now, func(tx storage.Tx) error {
		out = nil
		w, err := holderInTx(tx, key)
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		if err != nil || w.Route == "" {
			return err
		}
		routes, err := scopeRoutesInTx(tx, w.ScopeID)
		out = routeAuthors(routes, w)
		return err
	})
	return out, err
}

// keyHeld reports whether any Work, finished or not, holds key.
func keyHeld(ctx context.Context, store storage.Store, now time.Time, key domain.CorrelationKey) (held bool, err error) {
	err = storage.View(ctx, store, now, func(tx storage.Tx) error {
		_, err := tx.WorkByCorrelation(key)
		if held = err == nil; errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		return err
	})
	return held, err
}

// scopeRoutesInTx is a scope's effective routes, its ancestors' included;
// none for a scope the config doesn't have.
func scopeRoutesInTx(tx storage.Tx, id domain.ID) ([]domain.Route, error) {
	var levels [][]domain.Route
	seen := map[domain.ID]bool{}
	for at := id; at != "" && !seen[at]; {
		seen[at] = true
		scope, err := tx.Scope(at)
		if errors.Is(err, storage.ErrNotFound) {
			break
		}
		if err != nil {
			return nil, err
		}
		levels, at = append(levels, scope.Routes), scope.ParentID
	}
	slices.Reverse(levels)
	return extension.InheritRoutes(levels...), nil
}

// AccountsFunc reports whether login is the account a `github` connection
// this daemon holds writes as, on the GitHub c reaches. It fails only for a
// reason that passes, so that asking again can answer.
type AccountsFunc func(ctx context.Context, c *Client, login string) (bool, error)

// writesAs reports whether any of clients writes as login. A connection whose
// sign-in GitHub refuses, or that has no secret, writes as nobody.
func writesAs(ctx context.Context, clients []*Client, login string) (bool, error) {
	var failed error
	for _, c := range clients {
		account, err := c.Account(ctx)
		if err == nil && strings.EqualFold(account, login) {
			return true, nil
		}
		if passes(err) && failed == nil {
			failed = err
		}
	}
	return false, failed
}

// passes reports whether a failed read failed for a reason that may pass (a
// rate limit, an outage), rather than with an answer: a refusal, or something
// that can't be used.
func passes(err error) bool {
	var s *StatusError
	switch {
	case err == nil, errors.Is(err, ErrCredential), errors.Is(err, errUnreadable), IsStatus(err, http.StatusUnauthorized):
		return false
	case errors.As(err, &s):
		return !refused(err)
	}
	return true
}

// ours reports whether login is the account of a connection this daemon holds.
func (n *normalizer) ours(ctx context.Context, login string) (bool, error) {
	switch {
	case login == "" || n.c == nil:
		return false, nil
	case n.accounts == nil:
		return writesAs(ctx, []*Client{n.c}, login)
	}
	return n.accounts(ctx, n.c, login)
}

// standing is what an account is to the repository now, read from GitHub as
// far as admission needs. It fails when a read it needs can't be made for
// now, with what it did learn. said and pushed are an item's association
// and where the API reads it (association).
func (n *normalizer) standing(ctx context.Context, user rawUser, said, pushed string) (standing, error) {
	at := standing{association: said}
	var err error
	if at.connection, err = n.ours(ctx, user.Login); at.connection || err != nil {
		return at, err
	}
	var unsaid error
	at.association, unsaid = n.association(ctx, user, said, pushed)
	if n.needsPermission(user.Type, user.Login, at.association, "open") {
		at.permission, err = n.readPermission(ctx, user.Login)
	}
	if at.authors(n.s, user.Login) {
		return at, nil
	}
	return at, cmp.Or(err, unsaid)
}

// admits reports whether user is someone the entry's agents take instructions
// from, read from GitHub now. It fails when only a read that can't be made
// for now could say. said and pushed are as for standing.
func (n *normalizer) admits(ctx context.Context, user rawUser, said, pushed string) (bool, error) {
	if n.hears(user) {
		return true, nil
	}
	if association, _ := n.association(ctx, user, said, pushed); (standing{association: association}).authors(n.s, user.Login) {
		return true, nil
	}
	at, err := n.standing(ctx, user, said, pushed)
	return at.connection || at.authors(n.s, user.Login), err
}

// commentStanding is the Standing of the author of a new comment c, of type typ.
// A comment is news only when it is first accepted, so while GitHub can't say
// who its author is this fails, for a later scan to observe the comment again,
// rather than passing them for a stranger.
func (n *normalizer) commentStanding(ctx context.Context, typ string, c rawComment) (Standing, error) {
	user := c.User
	if typ == TypeCommentBot {
		if n.namesCommenter(user) {
			return StandingCommenter, nil
		}
		return n.unheard(user), nil
	}
	if typ == TypeCommentHuman {
		if association, _ := n.association(ctx, user, c.Association, c.pushed); (standing{association: association}).authors(n.s, user.Login) {
			return StandingAuthor, nil
		}
	}
	at, err := n.standing(ctx, user, c.Association, c.pushed)
	switch {
	case typ == TypeCommentAgent && at.connection:
		return StandingConnection, nil
	case err != nil:
		return "", err
	case at.authors(n.s, user.Login):
		return StandingAuthor, nil
	case at.connection:
		return StandingConnection, nil
	case n.hears(user):
		return StandingCommenter, nil
	}
	return n.unheard(user), nil
}

// acceptedStanding is the Standing a comment already accepted carries: false
// for a comment that is new. A comment keeps the one it was accepted with,
// since its version hashes its payload: another Standing would make every
// comment a new version on upgrade, and again whenever its author's access
// changed (#1116). It also spares a scan reading the author's permission
// again. as is the comment's observation with a Standing, and as settleReviews
// marks a review whose text has changed.
func (n *normalizer) acceptedStanding(ctx context.Context, kind string, as func(at Standing, edited bool) (extension.Observation, error)) (Standing, bool, error) {
	if n.accepted == nil {
		return "", false, nil
	}
	forms := []bool{false}
	if kind == KindReview {
		forms = append(forms, true)
	}
	var deliveries []string
	of := map[string]Standing{}
	for _, edited := range forms {
		for _, at := range []Standing{"", StandingAuthor, StandingConnection, StandingCommenter, StandingNone, StandingOther} {
			o, err := as(at, edited)
			if err != nil {
				return "", false, err
			}
			deliveries = append(deliveries, o.Event.DeliveryID)
			of[o.Event.DeliveryID] = at
		}
	}
	found, err := n.accepted(ctx, deliveries)
	return of[found], found != "", err
}

// commenterNamespace is the KV namespace where earlier versions kept what each
// commenter was to a repository. A comment's own Event says it now.
const commenterNamespace = "github.commenters"

// forgetCommenters deletes an entry's records of its commenters.
func forgetCommenters(ctx context.Context, store storage.Store, now time.Time, namespace string) error {
	prefix := url.PathEscape(namespace) + "/"
	var kept []storage.Entry
	list := func(tx storage.Tx) (err error) {
		kept, err = tx.List(commenterNamespace, prefix)
		return err
	}
	if err := storage.View(ctx, store, now, list); err != nil || len(kept) == 0 {
		return err
	}
	return store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		if err := list(tx); err != nil {
			return err
		}
		for _, e := range kept {
			if err := tx.Delete(commenterNamespace, e.Key); err != nil {
				return err
			}
		}
		return nil
	})
}
