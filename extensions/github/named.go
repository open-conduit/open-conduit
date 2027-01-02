package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// The config names people by login (a route's authors, admit.commenters), and
// GitHub gives the login of an account that was renamed to whoever asks for it
// next. So each entry keeps the ID of the account a login had when its config
// first named it, and the login admits that account alone. A login taken out
// of the config is forgotten, so putting it back names whoever has it then.

// namedNamespace is the durable KV namespace of namedAccount, by entry
// namespace, GitHub host and lower-case login.
const namedNamespace = "github.named_accounts"

const (
	// nameLookEvery is how old a look at a login may get. The task asks for no
	// time of its own to look again, since a stopped daemon owes nobody that:
	// the host runs an idle task about hourly, and this is just under it.
	nameLookEvery = 50 * time.Minute
	// nameLookRetry is how soon a login GitHub couldn't be asked about is
	// looked up again.
	nameLookRetry   = time.Minute
	nameLookTimeout = 20 * time.Second
)

// namedAccount is the account a login in an entry's config names.
type namedAccount struct {
	Namespace string `json:"namespace"`
	Login     string `json:"login"`
	// ID is the account that had the login when the config first named it, 0
	// when none did.
	ID int64 `json:"id"`
	// Holder is the account that had it when GitHub was last asked, at Looked.
	Holder int64     `json:"holder"`
	Looked time.Time `json:"looked"`
}

// moved says why the login admits nobody now, "" when it still belongs to the
// account the config named.
func (a namedAccount) moved() string {
	switch {
	case a.Holder == 0:
		return "no GitHub account has the login " + a.Login
	case a.Holder != a.ID:
		return "the login " + a.Login + " belongs to another GitHub account than when the config first named it"
	}
	return ""
}

// namedAccounts are an entry's, by lower-case login. A login that isn't there
// hasn't been looked up, and admits whoever has it.
type namedAccounts map[string]namedAccount

// other reports whether user has a login the config names without being the
// account it named.
func (as namedAccounts) other(user rawUser) bool {
	a, ok := as[strings.ToLower(user.Login)]
	return ok && (a.ID == 0 || a.ID != user.ID)
}

// sharedLogin is the login GitHub shows for both its coding agent and its
// reviewer, each an account of its own. GET /users knows no account by it, so
// it can't be tied to one; nobody can take it either.
const sharedLogin = "copilot"

func namedPrefix(namespace string) string { return url.PathEscape(namespace) + "/" }

func namedKey(namespace, host, login string) string {
	return namedPrefix(namespace) + url.PathEscape(strings.ToLower(host)) + "/" + url.PathEscape(strings.ToLower(login))
}

// namedOn are the accounts kept for the entry with namespace on GitHub host.
func namedOn(ctx context.Context, store storage.Store, now time.Time, namespace, host string) (namedAccounts, error) {
	var out namedAccounts
	err := storage.View(ctx, store, now, func(tx storage.Tx) error {
		out = namedAccounts{}
		rows, err := tx.List(namedNamespace, namedPrefix(namespace))
		if err != nil {
			return err
		}
		for _, r := range rows {
			var a namedAccount
			if json.Unmarshal(r.Value, &a) != nil {
				return storage.ErrInvalid
			}
			if r.Key == namedKey(namespace, host, a.Login) {
				out[strings.ToLower(a.Login)] = a
			}
		}
		return nil
	})
	return out, err
}

// loginsNamedInTx are the logins the stored config names for the entry with
// namespace in scope, each once: its admit.commenters, and the authors of the
// scope's effective routes.
func loginsNamedInTx(tx storage.Tx, scope domain.ID, namespace string) ([]string, error) {
	sc, err := tx.Scope(scope)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s, ok := settingsFor(sc, namespace)
	if !ok {
		return nil, nil
	}
	routes, err := scopeRoutesInTx(tx, scope)
	if err != nil {
		return nil, err
	}
	named := slices.Clone(s.Commenters)
	for _, r := range routes {
		if r.Handler != Type {
			continue
		}
		if rc, err := ParseRoute(r.Config.Data); err == nil {
			named = append(named, rc.Authors...)
		}
	}
	var out []string
	for _, login := range named {
		if login != AnyAuthor && !strings.EqualFold(login, sharedLogin) && !namesLogin(out, login) {
			out = append(out, login)
		}
	}
	return out, nil
}

// forgetNames forgets the account of every login the config no longer names.
// An entry in a disabled scope keeps its own: the config still names them.
func (x *Extension) forgetNames(ctx context.Context) error {
	store := x.svc().Store
	if store == nil {
		return nil
	}
	x.mu.Lock()
	entries, disabled, configured := x.entries, x.disabled, x.configured
	x.mu.Unlock()
	if !configured {
		return nil // what the config names isn't known yet
	}
	namespaces := func(es []protocol.ConfigEntry) map[string]domain.ID {
		out := map[string]domain.ID{}
		for _, e := range es {
			if e.Type != Type {
				continue
			}
			if s, err := parseSettings(e.Config, nil, false); err == nil && s.Scope == e.ScopeID {
				out[s.Namespace] = domain.ID(e.ScopeID)
			}
		}
		return out
	}
	live, kept := namespaces(entries), namespaces(disabled)
	var gone []string
	find := func(tx storage.Tx) error {
		gone = nil
		rows, err := tx.List(namedNamespace, "")
		if err != nil {
			return err
		}
		named := map[string][]string{}
		for _, r := range rows {
			var a namedAccount
			if json.Unmarshal(r.Value, &a) != nil {
				return storage.ErrInvalid
			}
			scope, ok := live[a.Namespace]
			if _, off := kept[a.Namespace]; off && !ok {
				continue
			}
			if _, read := named[a.Namespace]; ok && !read {
				if named[a.Namespace], err = loginsNamedInTx(tx, scope, a.Namespace); err != nil {
					return err
				}
			}
			if !namesLogin(named[a.Namespace], a.Login) {
				gone = append(gone, r.Key)
			}
		}
		return nil
	}
	if err := storage.View(ctx, store, x.now(), find); err != nil || len(gone) == 0 {
		return err
	}
	return store.Transact(ctx, storage.Guard{Now: x.now()}, func(tx storage.Tx) error {
		if err := find(tx); err != nil {
			return err
		}
		for _, key := range gone {
			if err := tx.Delete(namedNamespace, key); err != nil {
				return err
			}
		}
		return nil
	})
}

// planNames forgets the logins the config no longer names, looks up those it
// newly names, and looks again at the rest for doctor. An apply wakes it.
func (x *Extension) planNames(ctx context.Context) (inproc.TaskPlan, error) {
	if x.svc().Store == nil {
		return inproc.TaskPlan{Idle: true}, nil
	}
	if err := x.forgetNames(ctx); err != nil {
		return inproc.TaskPlan{}, err
	}
	again := false
	for _, e := range x.list() {
		unasked, err := x.lookUpNames(ctx, e)
		if err != nil {
			return inproc.TaskPlan{}, err
		}
		again = again || unasked
	}
	if again {
		return inproc.TaskPlan{Next: x.now().Add(nameLookRetry)}, nil
	}
	return inproc.TaskPlan{Idle: true}, nil
}

// lookUpNames looks up the logins e's config names that are due it. unasked is
// that GitHub couldn't be asked, for now, about one never looked up.
func (x *Extension) lookUpNames(ctx context.Context, e *entry) (unasked bool, err error) {
	store, s, host := x.svc().Store, e.ingress.Settings(), e.client.Host()
	var named []string
	if err := storage.View(ctx, store, x.now(), func(tx storage.Tx) (err error) {
		named, err = loginsNamedInTx(tx, e.scope, s.Namespace)
		return err
	}); err != nil || len(named) == 0 {
		return false, err
	}
	kept, err := namedOn(ctx, store, x.now(), s.Namespace, host)
	if err != nil {
		return false, err
	}
	for _, login := range named {
		was, known := kept[strings.ToLower(login)]
		if known && (x.now().Sub(was.Looked) < nameLookEvery || !e.client.spareFrom(ctx, s.Repo).IsZero()) {
			continue
		}
		cx, cancel := context.WithTimeout(ctx, nameLookTimeout)
		id, err := e.client.accountID(cx, s.Repo, login)
		cancel()
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if err != nil {
			unasked = unasked || !known && passes(err)
			if h := x.svc(); h.Log != nil {
				h.Log.Warn("github login not looked up; it is tried again", "name", e.name, "login", login, "code", errorCode(err))
			}
			continue
		}
		if err := x.keepName(ctx, e.scope, host, namedAccount{Namespace: s.Namespace, Login: login, ID: id, Holder: id, Looked: x.now().UTC()}); err != nil {
			return false, err
		}
	}
	return unasked, nil
}

// keepName records a look at a login the config still names: the first says
// which account the login names, and a later one only who has it now.
func (x *Extension) keepName(ctx context.Context, scope domain.ID, host string, look namedAccount) error {
	return x.svc().Store.Transact(ctx, storage.Guard{Now: x.now()}, func(tx storage.Tx) error {
		named, err := loginsNamedInTx(tx, scope, look.Namespace)
		if err != nil || !namesLogin(named, look.Login) {
			return err
		}
		a, key := look, namedKey(look.Namespace, host, look.Login)
		data, err := tx.Get(namedNamespace, key)
		switch {
		case err == nil:
			var was namedAccount
			if json.Unmarshal(data, &was) != nil {
				return storage.ErrInvalid
			}
			a.ID = was.ID
		case !errors.Is(err, storage.ErrNotFound):
			return err
		}
		if data, err = json.Marshal(a); err != nil {
			return err
		}
		return tx.Put(namedNamespace, key, data)
	})
}

// accountID is the ID of the account that has login, 0 when none does.
func (c *Client) accountID(ctx context.Context, repo, login string) (int64, error) {
	var u rawUser
	_, err := c.call(ctx, false, repo, http.MethodGet, "/users/"+url.PathEscape(login), nil, &u)
	switch {
	case IsStatus(err, http.StatusNotFound):
		return 0, nil
	case err != nil:
		return 0, err
	case u.ID == 0:
		return 0, fmt.Errorf("%w: account without an id", errUnreadable)
	}
	return u.ID, nil
}

// movedNames are doctor's notes on the logins e's config names that admit
// nobody, for no longer being the account they named.
func (x *Extension) movedNames(ctx context.Context, e ViewEntry) (notes []string, err error) {
	h := x.svc()
	if h.Store == nil || e.Client == nil {
		return nil, nil
	}
	kept, err := namedOn(ctx, h.Store, x.now(), e.Settings.Namespace, e.Client.Host())
	for _, a := range kept {
		if why := a.moved(); why != "" {
			notes = append(notes, why+", so it admits nobody; to accept its new account, take "+a.Login+" out of the config (admit.commenters and every route's authors), apply, and put it back")
		}
	}
	slices.Sort(notes)
	return notes, err
}
