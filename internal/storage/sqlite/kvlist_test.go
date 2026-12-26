package sqlite

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/storage"
)

// TestListSearchesTheKeyRange: a list of a prefix reads that range of the
// primary key and not the namespace, which for a source of Events holds every
// identity it ever claimed (#1383). A list of the whole namespace is the
// control.
func TestListSearchesTheKeyRange(t *testing.T) {
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	plan := func(prefix string) (steps []string) {
		query, args := kvList("ns", prefix)
		rows, err := s.readers.Query("EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err = rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			steps = append(steps, detail)
		}
		return steps
	}
	const bounded = "(namespace=? AND key>? AND key<?)"
	if got := plan("current/"); len(got) != 1 || !strings.HasPrefix(got[0], "SEARCH kv USING INDEX") || !strings.HasSuffix(got[0], bounded) {
		t.Fatalf("a list of a prefix reads %q, want one search of %s", got, bounded)
	}
	if got := plan(""); len(got) != 1 || strings.HasSuffix(got[0], bounded) {
		t.Fatalf("a list of the namespace reads %q, which this test can't tell from one of a prefix", got)
	}
}

// TestListFindsKeysOfAnyBytes: the range holds every key that begins with the
// prefix and no other, whatever bytes they are, as keys stored before
// identifiers had to be valid text (#935) can be.
func TestListFindsKeysOfAnyBytes(t *testing.T) {
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	keys := []string{"a", "a/", "a/\x00", "a/b", "a/\x7f", "a/é", "a/\xff", "a/\xff\xff", "a0", "b", "\xfe", "\xff", "\xff\xffz"}
	err = s.transactOwn(context.Background(), storage.Guard{Now: time.Now()}, func(tx storage.Tx) error {
		for _, k := range keys {
			if err := tx.Put("ns", k, []byte("v")); err != nil {
				return err
			}
			if err := tx.Put("ns2", k, []byte("v")); err != nil {
				return err
			}
		}
		for _, prefix := range append([]string{"", "a/\xff\xff\xff", "c"}, keys...) {
			var want, got []string
			for _, k := range keys {
				if strings.HasPrefix(k, prefix) {
					want = append(want, k)
				}
			}
			slices.Sort(want)
			entries, err := tx.List("ns", prefix)
			if err != nil {
				return err
			}
			for _, e := range entries {
				got = append(got, e.Key)
			}
			if !slices.Equal(got, want) {
				t.Errorf("List(%q) = %q, want %q", prefix, got, want)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
