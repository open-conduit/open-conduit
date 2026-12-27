package sqlite

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

const scrubWord = "correct-horse-battery-staple"

// holding lists the files under dir whose bytes hold word.
func holding(t *testing.T, dir, word string) (out []string) {
	t.Helper()
	if err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Contains(b, []byte(word)) {
			out = append(out, filepath.Base(path))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// putWords writes and then deletes entries that hold scrubWord, small ones
// between others and ones that fill pages of their own.
func putWords(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	for round := range 3 {
		if err := s.Transact(ctx, storage.Guard{Now: formatNow}, func(tx storage.Tx) error {
			for i := range 200 {
				value := strings.Repeat("x", i%7*100) + scrubWord
				if i%20 == 0 {
					value += strings.Repeat("y", 20000) + scrubWord
				}
				if err := tx.Put("test.scrub", fmt.Sprintf("%d/%d", i, round), []byte(value)); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Transact(ctx, storage.Guard{Now: formatNow}, func(tx storage.Tx) error {
		rows, err := tx.List("test.scrub", "")
		if err != nil {
			return err
		}
		for i, row := range rows {
			if i%2 == 0 {
				err = tx.Delete("test.scrub", row.Key)
			} else {
				err = tx.Put("test.scrub", row.Key, []byte("kept"))
			}
			if err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// What a transaction deleted is in none of the database's files after a Scrub,
// in one this binary made and in one an earlier binary wrote, which didn't
// overwrite what it deleted. A copy taken then doesn't have it either.
func TestScrubLeavesNothingInTheFiles(t *testing.T) {
	for _, earlier := range []bool{false, true} {
		t.Run(fmt.Sprintf("earlier=%v", earlier), func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			s, err := Open(ctx, filepath.Join(dir, "conduit.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if earlier {
				for _, q := range []string{"PRAGMA secure_delete=0", "DELETE FROM metadata WHERE key='" + scrubbedKey + "'"} {
					if _, err = s.db.ExecContext(ctx, q); err != nil {
						t.Fatal(err)
					}
				}
			}
			putWords(t, s)
			if len(holding(t, dir, scrubWord)) == 0 {
				t.Fatal("the files held nothing before the scrub, so this shows nothing")
			}
			if earlier {
				// Negative control: without the rewrite, the word stays in the
				// database itself.
				if err = s.truncateWAL(ctx); err != nil {
					t.Fatal(err)
				}
				if got := holding(t, dir, scrubWord); len(got) == 0 {
					t.Fatal("an earlier binary's deletes left nothing, so the rewrite isn't shown to be needed")
				}
			}
			if err = s.Scrub(ctx); err != nil {
				t.Fatal(err)
			}
			if got := holding(t, dir, scrubWord); len(got) > 0 {
				t.Fatalf("the word is still in %v", got)
			}
			if err = s.IntegrityCheck(ctx); err != nil {
				t.Fatal(err)
			}
			if err = s.Backup(ctx, filepath.Join(dir, "copy", "snapshot.db")); err != nil {
				t.Fatal(err)
			}
			if got := holding(t, dir, scrubWord); len(got) > 0 {
				t.Fatalf("the word is in a copy taken after: %v", got)
			}
		})
	}
}

// A rewrite that failed isn't tried again on the next Scrub, which would hold
// up every write once more, but is once rewriteRetry has passed.
func TestScrubLeavesAFailedRewriteAWhile(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(ctx, filepath.Join(dir, "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	run := func(q string) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	run("PRAGMA secure_delete=0")
	run("DELETE FROM metadata WHERE key='" + scrubbedKey + "'")
	putWords(t, s)
	run("PRAGMA query_only=1") // which refuses the rewrite, as a full disk would
	failed := s.Scrub(ctx)
	if failed == nil || errors.Is(failed, storage.ErrTransient) {
		t.Fatalf("a rewrite that can't be written: %v, want an error that isn't transient", failed)
	}
	run("PRAGMA query_only=0")
	if err = s.Scrub(ctx); err == nil || err.Error() != failed.Error() {
		t.Fatalf("straight after: %v, want the failure again: %v", err, failed)
	}
	if len(holding(t, dir, scrubWord)) == 0 {
		t.Fatal("the rewrite ran again straight away")
	}
	s.failedRewrite.at = s.failedRewrite.at.Add(-rewriteRetry)
	if err = s.Scrub(ctx); err != nil {
		t.Fatal(err)
	}
	if got := holding(t, dir, scrubWord); len(got) > 0 {
		t.Fatalf("the word is still in %v", got)
	}
}

// A reader on an older state keeps the WAL, so a Scrub says to try again, and
// does once the reader has gone.
func TestScrubWaitsForAnOlderReader(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(ctx, filepath.Join(dir, "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	putWords(t, s)
	if err = s.View(ctx, func(tx storage.Tx) error {
		if _, err := tx.List("test.scrub", ""); err != nil {
			return err
		}
		if err := s.Transact(ctx, storage.Guard{Now: formatNow}, func(tx storage.Tx) error { return tx.Put("test.scrub", "later", []byte("x")) }); err != nil {
			return err
		}
		if err := s.Scrub(ctx); !errors.Is(err, storage.ErrTransient) {
			return fmt.Errorf("a scrub beside a reader: got %v, want transient", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err = s.Scrub(ctx); err != nil {
		t.Fatal(err)
	}
	if got := holding(t, dir, scrubWord); len(got) > 0 {
		t.Fatalf("the word is still in %v", got)
	}
}

// An archive's files don't hold what an erased record said, nor does a month
// an earlier binary split pages in.
func TestErasedArchiveLeavesNothingInItsFiles(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "archive")
	a, err := ArchiveBackend.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	at := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	var ids []domain.ID
	for i := range 120 {
		r := archiveRecord(domain.ID(fmt.Sprintf("e%d", i)), uint64(1000-i), at)
		word := "bystander"
		if i%3 == 0 {
			word, ids = scrubWord, append(ids, r.Event.ID)
		}
		r.Event.Data = domain.Payload{Schema: "test.archived.v1", Data: []byte(`{"text":"` + word + strings.Repeat("z", i*50) + `"}`)}
		if err = a.PutEvents(ctx, []domain.AcceptedEvent{r}); err != nil {
			t.Fatal(err)
		}
	}
	if err = a.(storage.EventArchiveEraser).EraseEvents(ctx, ids, domain.Erasure{By: "operator:alice", At: at}); err != nil {
		t.Fatal(err)
	}
	if got := holding(t, dir, scrubWord); len(got) > 0 {
		t.Fatalf("the word is still in %v", got)
	}
	if len(holding(t, dir, "bystander")) == 0 {
		t.Fatal("erasing took the other records' words too")
	}
}
