package integration_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

// TestDaemonTakesABackupOnRequest asks the real, running daemon for a bundle
// and finds it published under the name the request gave.
func TestDaemonTakesABackupOnRequest(t *testing.T) {
	if testing.Short() {
		t.Skip("process drills")
	}
	ctx := context.Background()
	d := newDrill(t)
	d.start("")
	settled := func(bundle string) {
		t.Helper()
		d.until("bundle "+bundle+" published", 30*time.Second, func() bool {
			b, err := d.c.Backup(ctx, bundle)
			if err == nil && b.State == "failed" {
				t.Fatalf("the backup failed: %+v", b)
			}
			return err == nil && b.State == "published"
		})
		if _, err := os.Stat(filepath.Join(d.state, "backups", bundle, "manifest.json")); err != nil {
			t.Fatal(err)
		}
	}
	// The first may join the one a new daemon takes at its start; asked
	// again once that has settled, the daemon takes another, which its
	// schedule wouldn't for a day.
	first, err := d.c.RequestBackup(ctx)
	if err != nil {
		t.Fatal(err)
	}
	settled(first.Bundle)
	second, err := d.c.RequestBackup(ctx)
	if err != nil || second.Bundle == first.Bundle {
		t.Fatalf("asked again: %+v, %v", second, err)
	}
	settled(second.Bundle)
}

// Taking a backup needs admin, reading how one went only view, and the audit
// ledger names the bundle.
func TestManagementBackupRoles(t *testing.T) {
	h := newManagementHarnessWith(t, grantsConfig, nil)
	ctx := context.Background()
	owner := h.operatorClient()
	issued, err := owner.AddOperator(ctx, "olga", "operate")
	if err != nil {
		t.Fatal(err)
	}
	olga, err := client.New(h.endpoint, issued.Token)
	if err != nil {
		t.Fatal(err)
	}
	var api *client.Error
	if _, err = olga.RequestBackup(ctx); !errors.As(err, &api) || api.Code != "forbidden_role" {
		t.Fatalf("an operate operator's request: %v", err)
	}
	b, err := owner.RequestBackup(ctx)
	if err != nil || b.Bundle != takenBundle {
		t.Fatalf("%+v, %v", b, err)
	}
	if got, err := olga.Backup(ctx, b.Bundle); err != nil || got.State != "taking" {
		t.Fatalf("%+v, %v", got, err)
	}
	if _, err = olga.Backup(ctx, "conduit-20200101T000000Z"); !errors.As(err, &api) || api.Status != 404 {
		t.Fatalf("an unknown bundle: %v", err)
	}
	page, err := owner.Audit(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range page.Records {
		if r.Action == "POST /v1/backups" && r.Outcome == "ok" && r.Detail["bundle"] == b.Bundle {
			return
		}
	}
	t.Fatalf("no audit record names the bundle: %+v", page.Records)
}
