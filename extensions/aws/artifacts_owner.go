package aws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/storage"
)

// s3OwnerKey is the object, under a store's prefix, naming the installation
// that owns the prefix (storage.OwnedLocation). It is outside objects/ and
// pending/, so the store never lists, collects or sweeps it.
const s3OwnerKey = "open-conduit-owner.json"

// s3ClaimTries bounds how often a claim reads again after losing a race to
// create the marker.
const s3ClaimTries = 3

var _ storage.OwnedLocation = (*s3Artifacts)(nil)

// s3Owner is the marker's content.
type s3Owner struct {
	Installation string    `json:"installation"`
	ClaimedAt    time.Time `json:"claimed_at"`
}

// where names the store for messages.
func (a *s3Artifacts) where() string {
	return "the artifact store at " + a.c.described()
}

func (c S3Config) described() string {
	if c.Prefix == "" {
		return "s3://" + c.Bucket
	}
	return "s3://" + c.Bucket + "/" + c.Prefix
}

// Claim makes o.Installation the prefix's owner, in the marker at
// PREFIX/open-conduit-owner.json, written with a conditional PUT so two
// installations claiming one fresh prefix at once can't both win. A prefix
// inside another installation's, or holding one, is refused too: the outer
// store's sweep clears up under its pending/, so a store nested there
// would lose its content. The markers above the prefix are read on every
// claim (one GET each; one the identity may not read counts as none, since
// what it can't read it can't touch either); the prefix's whole listing is
// read for markers below only on its first claim, since a store claimed
// later inside an owned one finds the owner above it. Once claimed, the
// store sweeps up after dead writers.
func (a *s3Artifacts) Claim(ctx context.Context, o storage.Ownership) error {
	if err := a.available(); err != nil {
		return err
	}
	for try := 0; ; try++ {
		holder, err := a.owner(ctx, a.ownerKey(), false)
		if err != nil {
			return err
		}
		write, err := storage.ClaimOf(a.where(), holder, o)
		if err != nil {
			return err
		}
		if err := a.nested(ctx, o.Installation, holder == ""); err != nil {
			return err
		}
		if !write {
			break
		}
		err = a.writeOwner(ctx, o.Installation, holder == "")
		var refused *s3Error
		if errors.As(err, &refused) && refused.Status == http.StatusPreconditionFailed && try < s3ClaimTries {
			// Another claim created the marker first: decide again on it.
			continue
		}
		if err != nil {
			return fmt.Errorf("claiming %s: %w", a.where(), err)
		}
		// A store that ignores the condition overwrites instead: the marker
		// read back says who won.
		if holder, err = a.owner(ctx, a.ownerKey(), false); err != nil {
			return err
		}
		if holder != o.Installation {
			return storage.OwnedBy(a.where(), holder)
		}
		break
	}
	a.startSweep()
	return nil
}

// CheckOwner reports a claim on the prefix, or one nesting with it, that
// isn't installation's.
func (a *s3Artifacts) CheckOwner(ctx context.Context, installation string) error {
	if err := a.available(); err != nil {
		return err
	}
	holder, err := a.owner(ctx, a.ownerKey(), false)
	if err != nil {
		return err
	}
	if err := storage.CheckOf(a.where(), holder, installation); err != nil {
		return err
	}
	return a.nested(ctx, installation, holder == "")
}

func (a *s3Artifacts) available() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return fmt.Errorf("artifact store: %w", os.ErrClosed)
	}
	return nil
}

// startSweep starts clearing up after dead writers, once, unless the store
// has closed.
func (a *s3Artifacts) startSweep() {
	a.sweeping.Do(func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.closed {
			return
		}
		a.started.Store(true)
		go func() {
			defer close(a.swept)
			a.sweep(a.ctx)
		}()
	})
}

func (a *s3Artifacts) ownerKey() string { return a.c.root() + s3OwnerKey }

// owner reads the marker at key: its installation, "" when there is none.
// above says the marker is above the store's own prefix, where a refusal
// to read counts as no marker.
func (a *s3Artifacts) owner(ctx context.Context, key string, above bool) (string, error) {
	// Ranged, as every read here is; a marker is far smaller.
	_, raw, err := a.s3.call(ctx, a.c, http.MethodGet, key, nil, map[string]string{"Range": "bytes=0-65535"}, nil)
	var refused *s3Error
	switch {
	case errors.As(err, &refused) && refused.Status == http.StatusNotFound:
		return "", nil
	case errors.As(err, &refused) && refused.Status == http.StatusForbidden && above:
		return "", nil
	case err != nil:
		return "", fmt.Errorf("reading the ownership marker %s: %w", key, err)
	}
	var m s3Owner
	if json.Unmarshal(raw, &m) != nil || m.Installation == "" {
		return "", fmt.Errorf("the ownership marker s3://%s/%s is unreadable", a.c.Bucket, key)
	}
	return m.Installation, nil
}

// writeOwner writes installation's marker, only if none exists when fresh.
func (a *s3Artifacts) writeOwner(ctx context.Context, installation string, fresh bool) error {
	raw, err := json.Marshal(s3Owner{Installation: installation, ClaimedAt: a.s3.o.Now().UTC()})
	if err != nil {
		return err
	}
	headers := map[string]string{"Content-Type": "application/json"}
	if fresh {
		headers["If-None-Match"] = "*"
	}
	_, _, err = a.s3.call(ctx, a.c, http.MethodPut, a.ownerKey(), nil, headers, raw)
	return err
}

// nested finds another installation's marker above the prefix and, when
// within, below it.
func (a *s3Artifacts) nested(ctx context.Context, installation string, within bool) error {
	refuse := func(prefix, holder string) error {
		other := S3Config{Bucket: a.c.Bucket, Prefix: prefix}
		return fmt.Errorf("%s nests with %s: %w", a.where(), other.described(), storage.OwnedBy("the artifact store at "+other.described(), holder))
	}
	if a.c.Prefix != "" {
		segments := strings.Split(a.c.Prefix, "/")
		for i := range segments {
			prefix := strings.Join(segments[:i], "/")
			holder, err := a.owner(ctx, S3Config{Prefix: prefix}.root()+s3OwnerKey, true)
			if err != nil {
				return err
			}
			if holder != "" && holder != installation {
				return refuse(prefix, holder)
			}
		}
	}
	if !within {
		return nil
	}
	own, token := a.ownerKey(), ""
	for {
		p, err := a.page(ctx, a.c.root(), "", 1000, token)
		if err != nil {
			return err
		}
		for _, x := range p.Contents {
			if x.Key == own || !strings.HasSuffix(x.Key, "/"+s3OwnerKey) {
				continue
			}
			holder, err := a.owner(ctx, x.Key, false)
			if err != nil {
				return err
			}
			if holder != "" && holder != installation {
				return refuse(strings.TrimSuffix(x.Key, "/"+s3OwnerKey), holder)
			}
		}
		if !p.IsTruncated {
			return nil
		}
		token = p.Next
	}
}
