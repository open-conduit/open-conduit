package github

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/storage"
)

// commenterNamespace is the extension's durable KV namespace for the people
// admit.authors admits who have commented: what each was to the repository
// when their latest comment was first observed. A comment's payload can't say
// it: the version hashes the payload, so every comment would be a new version
// on upgrade, and again whenever its author's association changed (#1116).
const commenterNamespace = "github.commenters"

// standing is what a person is to a repository, as admission reads it
// (Settings.authorRefusal).
type standing struct {
	Association string `json:"association,omitempty"`
	Permission  string `json:"permission,omitempty"`
}

// commenter is the author of a person's comment a push or scan page
// observed, and the comment's delivery.
type commenter struct {
	user        rawUser
	association string
	delivery    string
}

func commenterPrefix(namespace string) string { return url.PathEscape(namespace) + "/" }

func commenterKey(namespace, login string) string {
	return commenterPrefix(namespace) + url.PathEscape(strings.ToLower(login))
}

// Commenters is the extension's in-memory copy of its commenter records,
// loaded at registration and kept in step with every record it writes, so
// the route reads it without a transaction. A person without a record isn't
// admitted. The ingress records a comment's author before the comment can be
// accepted, so the route finds what the comment's own observation learned.
type Commenters struct {
	writing sync.Mutex // held from reading the records to updating the copy
	mu      sync.RWMutex
	known   map[string]standing
}

// NewCommenters returns an empty copy.
func NewCommenters() *Commenters { return &Commenters{known: map[string]standing{}} }

// admits reports whether admit.authors admits login by their recorded
// standing in the entry's repository.
func (c *Commenters) admits(s Settings, login string) bool {
	var at standing
	if c != nil {
		c.mu.RLock()
		at = c.known[commenterKey(s.Namespace, login)]
		c.mu.RUnlock()
	}
	return s.authorRefusal("comment", login, at.Association, at.Permission, false) == ""
}

// Load reads an entry's records from the store.
func (c *Commenters) Load(ctx context.Context, store storage.Store, now time.Time, namespace string) error {
	c.writing.Lock()
	defer c.writing.Unlock()
	var found map[string]standing
	err := storage.View(ctx, store, now, func(tx storage.Tx) error {
		found = map[string]standing{}
		entries, err := tx.List(commenterNamespace, commenterPrefix(namespace))
		if err != nil {
			return err
		}
		for _, e := range entries {
			var at standing
			if json.Unmarshal(e.Value, &at) != nil {
				return storage.ErrInvalid
			}
			found[e.Key] = at
		}
		return nil
	})
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, at := range found {
		c.known[k] = at
	}
	return nil
}

// learn works out what the authors of the comments n observed since the last
// call are to the repository, for record. A scan calls it for each item, so
// the permission reads it makes are spent from the page's budget. A person
// whose permission must be read is looked at only for a comment not accepted
// yet, so scanning one again costs no read. A permission that can't be read
// admits no one.
func (c *Commenters) learn(ctx context.Context, store storage.Store, now time.Time, n *normalizer) error {
	pending := n.commenters
	n.commenters = nil
	if slices.Contains(n.s.Authors, AnyAuthor) {
		return nil
	}
	for _, x := range pending {
		if n.needsPermission(x.user.Type, x.user.Login, x.association, "open") && !n.permissionKnown(x.user.Login) {
			accepted := false
			if err := storage.View(ctx, store, now, func(tx storage.Tx) error {
				_, err := tx.EventByDelivery(n.s.Namespace, x.delivery)
				accepted = err == nil
				if errors.Is(err, storage.ErrNotFound) {
					return nil
				}
				return err
			}); err != nil {
				return err
			}
			if accepted {
				continue
			}
		}
		at := standing{Association: x.association, Permission: n.permission(ctx, x.user, x.association, "open")}
		if n.standings == nil {
			n.standings = map[string]*standing{}
		}
		key := commenterKey(n.s.Namespace, x.user.Login)
		n.standings[key] = nil
		if n.s.authorRefusal("comment", x.user.Login, at.Association, at.Permission, false) == "" {
			n.standings[key] = &at
		}
	}
	return nil
}

// record keeps what learn worked out: a record for each author
// admit.authors admits, and none for anyone else, so the records number the
// people admitted and not everyone who comments on a public repository.
func (c *Commenters) record(ctx context.Context, store storage.Store, now time.Time, n *normalizer) error {
	if err := c.learn(ctx, store, now, n); err != nil {
		return err
	}
	seen := n.standings // nil for someone not admitted
	c.writing.Lock()
	defer c.writing.Unlock()
	c.mu.RLock()
	for key, at := range seen {
		if old, ok := c.known[key]; ok == (at != nil) && (at == nil || old == *at) {
			delete(seen, key)
		}
	}
	c.mu.RUnlock()
	if len(seen) == 0 {
		return nil
	}
	if err := store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		for key, at := range seen {
			if at == nil {
				if err := tx.Delete(commenterNamespace, key); err != nil {
					return err
				}
				continue
			}
			data, err := json.Marshal(at)
			if err != nil {
				return err
			}
			if err := tx.Put(commenterNamespace, key, data); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, at := range seen {
		if at == nil {
			delete(c.known, key)
		} else {
			c.known[key] = *at
		}
	}
	return nil
}
