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

// record keeps the standing of the authors of the new comments n observed:
// a record for each admit.authors admits, and none for anyone else, so the
// records number the people admitted and not everyone who comments on a
// public repository. A comment already accepted is skipped, so scanning it
// again costs no permission read and no write. A permission that can't be
// read admits no one.
func (c *Commenters) record(ctx context.Context, store storage.Store, now time.Time, n *normalizer) error {
	if len(n.commenters) == 0 || slices.Contains(n.s.Authors, AnyAuthor) {
		return nil
	}
	var fresh []commenter
	err := storage.View(ctx, store, now, func(tx storage.Tx) error {
		fresh = nil
		for _, x := range n.commenters {
			_, err := tx.EventByDelivery(n.s.Namespace, x.delivery)
			if errors.Is(err, storage.ErrNotFound) {
				fresh = append(fresh, x)
			} else if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil || len(fresh) == 0 {
		return err
	}
	seen := map[string]*standing{} // nil for someone not admitted
	for _, x := range fresh {
		at := standing{Association: x.association, Permission: n.permission(ctx, x.user, x.association, "open")}
		key := commenterKey(n.s.Namespace, x.user.Login)
		seen[key] = nil
		if n.s.authorRefusal("comment", x.user.Login, at.Association, at.Permission, false) == "" {
			seen[key] = &at
		}
	}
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
