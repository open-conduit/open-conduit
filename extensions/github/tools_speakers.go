package github

import (
	"context"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
)

// Who an agent is told is speaking when it reads a thread, and which PRs are
// its issue's, by the rules the ingress and the route go by.

// normalizer is one that keys a PR, and tells who is admitted, as the ingress
// of src's entry does.
func (t *Tools) normalizer(ctx context.Context, src Source, m *memo) (*normalizer, error) {
	src, err := t.asRouted(ctx, src)
	if err != nil {
		return nil, err
	}
	names, err := namedOn(ctx, t.o.Store, t.o.Now(), src.Settings.Namespace, src.Client.Host())
	if err != nil {
		return nil, err
	}
	return &normalizer{names: names, s: src.Settings, c: src.Client, m: m, received: t.o.Now(), accounts: t.o.Accounts,
		named: func(ctx context.Context, key domain.CorrelationKey) ([]string, error) {
			return authorsNamedFor(ctx, t.o.Store, t.o.Now(), key)
		},
		held: func(ctx context.Context, key domain.CorrelationKey) (bool, error) {
			return keyHeld(ctx, t.o.Store, t.o.Now(), key)
		}}, nil
}

// named is the logins the route that created the calling Work names.
func (t *Tools) named(ctx context.Context, b *bound) ([]string, error) {
	if b.number == 0 && b.pull == 0 {
		return nil, nil
	}
	return authorsNamedFor(ctx, t.o.Store, t.o.Now(), b.key)
}

// speakers tells whether the author of a comment on an item of src is
// admitted, as GitHub says now rather than as recorded: a thread holds
// comments from before that was recorded, and by people who have since lost
// access. An author GitHub can't tell us about for now isn't admitted: unlike
// a comment's Event, a thread can be read again, and one unreadable stranger
// mustn't keep the agent from the rest of it.
func (t *Tools) speakers(ctx context.Context, b *bound, src Source) (func(commentView) bool, error) {
	named, err := t.named(ctx, b)
	if err != nil {
		return nil, err
	}
	n, err := t.normalizer(ctx, src, t.permissionMemo(src))
	if err != nil {
		return nil, err
	}
	type author struct {
		id                 int64
		login, association string
	}
	known := map[author]bool{}
	return func(c commentView) bool {
		who := author{c.user.ID, strings.ToLower(c.user.Login), c.association}
		admitted, asked := known[who]
		if !asked {
			admitted = namesLogin(named, c.user.Login) && !n.names.other(c.user)
			if !admitted {
				admitted, _ = n.admits(ctx, c.user, c.association, "")
			}
			known[who] = admitted
		}
		return admitted
	}, nil
}

// permissionsFor is how long the tools keep the permissions they read, so
// that reading a public issue's long thread part by part asks GitHub about
// each stranger on it once.
const permissionsFor = 10 * time.Minute

type permissionMemo struct {
	m  *memo
	at time.Time
}

// permissionMemo is a memo that only speakers uses, for permissions alone:
// anything else it kept would be stale. A read that failed isn't kept past
// the call that made it.
func (t *Tools) permissionMemo(src Source) *memo {
	t.permissionsMu.Lock()
	defer t.permissionsMu.Unlock()
	key, now := src.Settings.Scope+"\x00"+src.Settings.Namespace+"\x00"+src.Settings.Repo, t.o.Now()
	kept, ok := t.permissions[key]
	if !ok || now.Sub(kept.at) >= permissionsFor {
		kept = permissionMemo{m: newMemo(), at: now}
		if t.permissions == nil {
			t.permissions = map[string]permissionMemo{}
		}
		t.permissions[key] = kept
	}
	kept.m.forgetFailedPermissions()
	return kept.m
}
