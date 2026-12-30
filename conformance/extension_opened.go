package conformance

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// ExtensionOpenedFixture is a fresh host for an extension called Name,
// configured in Scope. Work and Other are two Work in Scope, Execution an
// attempt of Work, and Foreign a Work in a scope the extension doesn't use. By
// and Peek are trusted reads that bypass the extension's scoping: the Work and
// the attempt recorded as having opened the item a key is of, both "" when none
// is, and a KV value.
type ExtensionOpenedFixture struct {
	KV              ExtensionEmitter
	Name, Scope     string
	Work, Execution string
	Other, Foreign  string
	By              func(protocol.Key) (work, execution string)
	Peek            func(namespace, key string) ([]byte, error)
}

type ExtensionOpenedCase struct {
	Name  string
	Check func(ExtensionOpenedFixture) error
}

// ExtensionOpenedCases check a host that is told what operations opened
// (extension.Opened, a kv.commit's Opened): it records an item with the batch it
// came in or not at all, only for Work the extension has to do with and under
// keys of its own, and the first to open an item keeps it.
func ExtensionOpenedCases() []ExtensionOpenedCase {
	ctx := context.Background()
	key := func(f ExtensionOpenedFixture, id string) protocol.Key {
		return protocol.Key{Source: f.Name, ExternalID: id}
	}
	by := func(f ExtensionOpenedFixture, id, work, execution string) error {
		if w, x := f.By(key(f, id)); w != work || x != execution {
			return fmt.Errorf("%s was opened by %q in %q, want %q in %q", id, w, x, work, execution)
		}
		return nil
	}
	taken := func(r protocol.KVCommitResult, err error, want ...bool) error {
		if err != nil {
			return err
		}
		if len(r.Opened) != len(want) {
			return fmt.Errorf("%d answers for %d items", len(r.Opened), len(want))
		}
		for i, ok := range want {
			if (r.Opened[i].Refused == "") != ok {
				return fmt.Errorf("item %d: refused %q", i, r.Opened[i].Refused)
			}
		}
		return nil
	}
	return []ExtensionOpenedCase{
		{"opened_commits_with_writes", func(f ExtensionOpenedFixture) error {
			r, err := f.KV.CommitBatch(ctx, protocol.KVCommitParams{
				Puts:   []protocol.KVPut{put(f.Name, "made", "1")},
				Opened: []protocol.Opened{{ID: "made-1", WorkID: f.Work, ExecutionID: f.Execution, Keys: []protocol.Key{key(f, "item/1")}}},
			})
			if err := taken(r, err, true); err != nil {
				return err
			}
			if v, err := f.Peek(f.Name, "made"); err != nil || string(v) != "1" {
				return fmt.Errorf("the batch's write: %q %v", v, err)
			}
			return by(f, "item/1", f.Work, f.Execution)
		}},
		{"key_known_later", func(f ExtensionOpenedFixture) error {
			r, err := f.KV.CommitBatch(ctx, protocol.KVCommitParams{Opened: []protocol.Opened{{ID: "asked-1", WorkID: f.Work, ExecutionID: f.Execution}}})
			if err := taken(r, err, true); err != nil {
				return err
			}
			if err := by(f, "item/2", "", ""); err != nil {
				return err
			}
			r, err = f.KV.CommitBatch(ctx, protocol.KVCommitParams{Opened: []protocol.Opened{{ID: "asked-1", WorkID: f.Work, Keys: []protocol.Key{key(f, "item/2")}}}})
			if err := taken(r, err, true); err != nil {
				return err
			}
			return by(f, "item/2", f.Work, f.Execution)
		}},
		{"failed_check_applies_nothing", func(f ExtensionOpenedFixture) error {
			if err := f.KV.Commit(ctx, protocol.KVCommitParams{Puts: []protocol.KVPut{put(f.Name, "guard", "1")}}); err != nil {
				return err
			}
			if _, err := f.KV.CommitBatch(ctx, protocol.KVCommitParams{
				Checks: []protocol.KVCheck{{Namespace: f.Name, Key: "guard", Absent: true}},
				Opened: []protocol.Opened{{ID: "stale-1", WorkID: f.Work, Keys: []protocol.Key{key(f, "item/3")}}},
			}); !errors.Is(err, storage.ErrConflict) {
				return fmt.Errorf("a stale check: %v, want ErrConflict", err)
			}
			return by(f, "item/3", "", "")
		}},
		{"foreign_key_applies_nothing", func(f ExtensionOpenedFixture) error {
			if _, err := f.KV.CommitBatch(ctx, protocol.KVCommitParams{
				Puts: []protocol.KVPut{put(f.Name, "after-foreign-key", "1")},
				Opened: []protocol.Opened{{ID: "beside-1", WorkID: f.Work, Keys: []protocol.Key{key(f, "item/4")}},
					{ID: "foreign-1", WorkID: f.Work, Keys: []protocol.Key{{Source: "another-extension", ExternalID: "item/4"}}}},
			}); err == nil {
				return fmt.Errorf("an item was taken under another extension's key")
			}
			if w, _ := f.By(protocol.Key{Source: "another-extension", ExternalID: "item/4"}); w != "" {
				return fmt.Errorf("another extension's key is recorded as opened by %s", w)
			}
			if _, err := f.Peek(f.Name, "after-foreign-key"); !errors.Is(err, storage.ErrNotFound) {
				return fmt.Errorf("a refused batch wrote: %v", err)
			}
			return by(f, "item/4", "", "")
		}},
		{"foreign_work_refused_alone", func(f ExtensionOpenedFixture) error {
			r, err := f.KV.CommitBatch(ctx, protocol.KVCommitParams{
				Puts: []protocol.KVPut{put(f.Name, "beside-refusal", "1")},
				Opened: []protocol.Opened{{ID: "theirs-1", WorkID: f.Foreign, Keys: []protocol.Key{key(f, "item/5")}},
					{ID: "ours-1", WorkID: f.Work, Keys: []protocol.Key{key(f, "item/6")}}},
			})
			if err := taken(r, err, false, true); err != nil {
				return err
			}
			if v, err := f.Peek(f.Name, "beside-refusal"); err != nil || string(v) != "1" {
				return fmt.Errorf("the write beside a refused item: %q %v", v, err)
			}
			if err := by(f, "item/5", "", ""); err != nil {
				return err
			}
			return by(f, "item/6", f.Work, "")
		}},
		{"another_works_attempt_refused", func(f ExtensionOpenedFixture) error {
			r, err := f.KV.CommitBatch(ctx, protocol.KVCommitParams{Opened: []protocol.Opened{{ID: "mixed-1", WorkID: f.Other, ExecutionID: f.Execution, Keys: []protocol.Key{key(f, "item/7")}}}})
			if err := taken(r, err, false); err != nil {
				return err
			}
			return by(f, "item/7", "", "")
		}},
		{"first_to_open_keeps_it", func(f ExtensionOpenedFixture) error {
			item := protocol.Opened{ID: "first-1", WorkID: f.Work, ExecutionID: f.Execution, Keys: []protocol.Key{key(f, "item/8")}}
			r, err := f.KV.CommitBatch(ctx, protocol.KVCommitParams{Opened: []protocol.Opened{item}})
			if err := taken(r, err, true); err != nil {
				return err
			}
			// The same ID for another Work is refused; an item of its own under
			// the same key takes nothing from the first.
			r, err = f.KV.CommitBatch(ctx, protocol.KVCommitParams{Opened: []protocol.Opened{{ID: "first-1", WorkID: f.Other, Keys: item.Keys}}})
			if err := taken(r, err, false); err != nil {
				return err
			}
			if _, err := f.KV.CommitBatch(ctx, protocol.KVCommitParams{Opened: []protocol.Opened{{ID: "second-1", WorkID: f.Other, Keys: item.Keys}}}); err != nil {
				return err
			}
			return by(f, "item/8", f.Work, f.Execution)
		}},
	}
}

// RunExtensionOpened runs the opened item cases, one fresh fixture each.
func RunExtensionOpened(t *testing.T, factory func() ExtensionOpenedFixture) {
	t.Helper()
	for _, c := range ExtensionOpenedCases() {
		t.Run(c.Name, func(t *testing.T) {
			if err := c.Check(factory()); err != nil {
				t.Fatal(err)
			}
		})
	}
}
