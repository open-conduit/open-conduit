package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// TestStoredReconcileDefaultIsDropped: earlier versions wrote
// reconcile_seconds 900 into every generation, chosen or not. Opening the
// config drops it only when the config file shows nobody chose it, so an
// operator who set 900 keeps exactly that (#1350).
func TestStoredReconcileDefaultIsDropped(t *testing.T) {
	const (
		plain   = `{"version":1,"settings":{},"connections":[],"scopes":[{"id":"eng","name":"eng"}]}`
		chosen  = `{"version":1,"settings":{"reconcile_seconds":900},"connections":[],"scopes":[{"id":"eng","name":"eng"}]}`
		edited  = `{"version":1,"settings":{},"connections":[],"scopes":[{"id":"eng","name":"Engineering"}]}`
		oldBoth = `{"version":1,"settings":{"reconcile_seconds":900,"admission_limit":10},"connections":[],"scopes":[{"id":"eng","name":"eng"}]}`
	)
	reconcile, admission := management.AuditActionReconcileDefault, management.AuditActionAdmissionDefault
	for _, tc := range []struct {
		name string
		// stored is the committed generation as the earlier version wrote
		// it, file the config file ("" for none) and def the default
		// configuration ("" for none).
		stored, file, def string
		// want is reconcile_seconds afterwards, and actions the audit
		// records of the generation published to drop a default.
		want    int
		actions []string
	}{
		{name: "nobody chose it", stored: chosen, file: plain, want: 0, actions: []string{reconcile}},
		{name: "the file sets it", stored: chosen, file: chosen, want: 900},
		{name: "the file has other edits waiting", stored: chosen, file: edited, want: 900},
		{name: "the file is broken", stored: chosen, file: `{`, want: 900},
		{name: "no file, the default configuration", stored: chosen, def: plain, want: 0, actions: []string{reconcile}},
		{name: "no file, another configuration", stored: chosen, def: edited, want: 900},
		{name: "both old defaults", stored: oldBoth, file: plain, want: 0, actions: []string{admission, reconcile}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			now := func() time.Time { return time.Unix(1700000000, 0).UTC() }
			store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "conduit.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			path := filepath.Join(t.TempDir(), "config.json")
			if tc.file != "" {
				if err := config.SaveAtomic(path, []byte(tc.file)); err != nil {
					t.Fatal(err)
				}
			}
			commit := func(gen, text string) {
				t.Helper()
				s, err := config.Validate([]byte(text), config.Registry{})
				if err != nil {
					t.Fatal(err)
				}
				var n uint64
				if err := json.Unmarshal([]byte(gen), &n); err != nil {
					t.Fatal(err)
				}
				active, _ := json.Marshal(map[string]any{"Generation": n, "Hash": s.Hash, "ActivatedAt": now()})
				if err := store.Transact(ctx, storage.Guard{Now: now()}, func(tx storage.Tx) error {
					if err := tx.Put("core.config", "generation/"+gen, s.Normalized); err != nil {
						return err
					}
					return tx.Put("core.config", "active", active)
				}); err != nil {
					t.Fatal(err)
				}
			}
			open := func() (*config.Snapshot, uint64, string) {
				t.Helper()
				var def []byte
				if tc.def != "" {
					def = []byte(tc.def)
				}
				c, err := management.OpenConfig(ctx, store, now, config.Registry{}, path, def)
				if err != nil {
					t.Fatal(err)
				}
				s, gen := c.Current()
				disk, _ := c.DiskStatus()
				return s, gen, disk
			}
			actions := func() (out []string) {
				t.Helper()
				if err := store.Transact(ctx, storage.Guard{Now: now()}, func(tx storage.Tx) error {
					records, err := tx.AuditRecords(0, 100)
					out = nil
					for _, r := range records {
						if r.Actor != "host:open-conduit" || r.Outcome != domain.AuditOK || r.Detail["from_generation"] != "1" || r.Detail["generation"] != "2" {
							t.Errorf("audit record %+v", r)
						}
						out = append(out, r.Action)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
				return out
			}
			commit("1", tc.stored)
			s, gen, disk := open()
			wantGen := uint64(1)
			if tc.actions != nil {
				wantGen = 2
				if disk != "current" && disk != "default" {
					t.Errorf("the config file is %s after the upgrade", disk)
				}
			}
			if s.Settings.ReconcileSeconds != tc.want || gen != wantGen || !slices.Equal(actions(), tc.actions) {
				t.Fatalf("generation %d, reconcile_seconds %d, audit %v; want %d, %d, %v", gen, s.Settings.ReconcileSeconds, actions(), wantGen, tc.want, tc.actions)
			}
			// It runs once: a 900 committed after the upgrade is the
			// operator's, whatever the file says by then.
			commit("3", chosen)
			if s, gen, _ = open(); gen != 3 || s.Settings.ReconcileSeconds != 900 {
				t.Fatalf("a 900 set after the upgrade: generation %d, reconcile_seconds %d", gen, s.Settings.ReconcileSeconds)
			}
			// The generation the operator applied is never rewritten.
			var kept []byte
			if err := store.Transact(ctx, storage.Guard{Now: now()}, func(tx storage.Tx) (err error) { kept, err = tx.Get("core.config", "generation/1"); return }); err != nil {
				t.Fatal(err)
			}
			if old, _ := config.Validate([]byte(tc.stored), config.Registry{}); !bytes.Equal(kept, old.Normalized) {
				t.Fatalf("the applied generation was rewritten: %s", kept)
			}
		})
	}
}
