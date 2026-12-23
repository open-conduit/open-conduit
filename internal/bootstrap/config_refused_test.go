package bootstrap

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// lostCommit commits, then reports a failure, as a connection dropped during
// the commit does.
type lostCommit struct {
	storage.Store
	lose bool
}

var errLost = errors.New("connection lost")

func (s *lostCommit) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	err := s.Store.Transact(ctx, g, fn)
	if err == nil && s.lose {
		s.lose = false
		return errLost
	}
	return err
}

// TestRefusedApplyKeepsTheConfigFiles: an apply the publish refuses leaves
// the config file and its last-good copy as they were, however often it is
// tried. An apply whose commit took effect although it reported an error
// keeps the saved file, which is the active config.
func TestRefusedApplyKeepsTheConfigFiles(t *testing.T) {
	ctx := context.Background()
	now := func() time.Time { return time.Now().UTC() }
	db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	store := &lostCommit{Store: db}
	path := filepath.Join(t.TempDir(), "config.json")
	doc := func(scope, name string) string {
		return `{"version":1,"settings":{},"connections":[],"scopes":[{"id":"` + scope + `","name":"` + name + `"}]}`
	}
	c, err := management.OpenConfig(ctx, store, now, config.Registry{}, path, []byte(doc("eng", "default")))
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Transact(ctx, storage.Guard{Now: now()}, func(tx storage.Tx) error {
		return tx.PutWork(domain.Work{ID: "work-live", ScopeID: "eng", Kind: "manual.task", State: domain.WorkReady}, 0)
	}); err != nil {
		t.Fatal(err)
	}
	apply := func(text string) error {
		t.Helper()
		candidate, err := c.Validate([]byte(text))
		if err != nil {
			t.Fatal(err)
		}
		_, gen := c.Current()
		_, _, err = c.Apply(ctx, []byte(text), candidate.FileHash, gen, nil)
		return err
	}
	// files checks both files' content, "" for a file that isn't there.
	files := func(when, want, wantGood string) {
		t.Helper()
		for p, text := range map[string]string{path: want, config.LastGoodPath(path): wantGood} {
			b, err := os.ReadFile(p)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			if string(b) != text {
				t.Fatalf("%s: %s holds %q, want %q", when, filepath.Base(p), b, text)
			}
		}
	}
	refused := func(when, want, wantGood string) {
		t.Helper()
		for range 2 {
			if err := apply(doc("other", "other")); !errors.Is(err, management.ErrScopeInUse) {
				t.Fatalf("%s: %v", when, err)
			}
			files(when, want, wantGood)
		}
	}
	first, second, third := doc("eng", "first"), doc("eng", "second"), doc("eng", "third")
	refused("refused with no file", "", "")
	if err = apply(first); err != nil {
		t.Fatal(err)
	}
	refused("refused with no last-good", first, "")
	if err = apply(second); err != nil {
		t.Fatal(err)
	}
	refused("refused", second, first)

	store.lose = true
	if err = apply(third); !errors.Is(err, errLost) {
		t.Fatalf("lost commit: %v", err)
	}
	files("lost commit", third, second)
}
