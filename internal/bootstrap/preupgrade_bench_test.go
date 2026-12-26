package bootstrap

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/artifacts"
	"github.com/open-conduit/open-conduit/internal/localfs"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// benchSize is an environment variable's number, or def.
func benchSize(b *testing.B, name string, def int) int {
	b.Helper()
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		b.Fatal(err)
	}
	return n
}

// upgradeState fills state with a database of about megabytes, in Events of
// about 4 KiB, and count artifacts its Executions reference: most small, one
// in twenty about a megabyte, as transcripts and logs are.
func upgradeState(b *testing.B, state string, megabytes, count int) {
	b.Helper()
	ctx := context.Background()
	if err := os.MkdirAll(state, 0o700); err != nil {
		b.Fatal(err)
	}
	defer sqlite.SimulateRecordFormat(olderFormat)()
	random := rand.New(rand.NewSource(1))
	files, err := artifacts.Open(filepath.Join(state, "artifacts"))
	if err != nil {
		b.Fatal(err)
	}
	defer files.Close()
	refs := make([]domain.ArtifactRef, count)
	for i := range refs {
		size := 1<<10 + random.Intn(31<<10)
		if i%20 == 0 {
			size = 1 << 20
		}
		content := make([]byte, size)
		random.Read(content)
		w, err := files.Create(ctx, "text/plain")
		if err != nil {
			b.Fatal(err)
		}
		if _, err = w.Write(content); err != nil {
			b.Fatal(err)
		}
		if refs[i], err = w.Commit(ctx); err != nil {
			b.Fatal(err)
		}
	}
	db, err := sqlite.Backend.Open(ctx, filepath.Join(state, "conduit.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	guard := storage.Guard{Now: upgradeStart}
	if err := db.Transact(ctx, guard, func(tx storage.Tx) error {
		if err := tx.PutScope(domain.Scope{ID: "scope", Name: "scope"}, 0); err != nil {
			return err
		}
		for i, ref := range refs {
			id := strconv.Itoa(i)
			trigger := domain.Event{ID: domain.ID("trigger-" + id), Type: "bench.start", Source: "bench", DeliveryID: "trigger-" + id, OccurredAt: upgradeStart, ReceivedAt: upgradeStart}
			if _, _, err := tx.AcceptEvent(trigger); err != nil {
				return err
			}
			if err := tx.PutWork(domain.Work{ID: domain.ID("work-" + id), Kind: "bench.work", State: domain.WorkReady, ScopeID: "scope"}, 0); err != nil {
				return err
			}
			if err := tx.PutExecution(domain.Execution{ID: domain.ID("run-" + id), WorkID: domain.ID("work-" + id), ExecutorBinding: "shell", State: domain.ExecutionPending, Attempt: 1, TriggerID: trigger.ID, Artifacts: []domain.ArtifactRef{ref}}, 0); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		b.Fatal(err)
	}
	const batch = 1000
	raw := make([]byte, 3000)
	for start := 0; start < megabytes*230; start += batch {
		if err := db.Transact(ctx, guard, func(tx storage.Tx) error {
			for i := start; i < start+batch; i++ {
				random.Read(raw)
				id := "event-" + strconv.Itoa(i)
				data := domain.Payload{Schema: "bench.v1", Data: []byte(fmt.Sprintf(`{"body":%q}`, base64.StdEncoding.EncodeToString(raw)))}
				if _, _, err := tx.AcceptEvent(domain.Event{ID: domain.ID(id), Type: "bench.event", Source: "bench", DeliveryID: id, OccurredAt: upgradeStart, ReceivedAt: upgradeStart, Data: data}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkUpgradeBundle times the bundle a first start on a new record format
// takes and verifies before the daemon answers (`make bench-upgrade`).
// UPGRADE_BENCH_MB and UPGRADE_BENCH_ARTIFACTS size the state, and
// UPGRADE_BENCH_STATE keeps it between runs, so two builds time the same one.
func BenchmarkUpgradeBundle(b *testing.B) {
	state := os.Getenv("UPGRADE_BENCH_STATE")
	if state == "" {
		state = filepath.Join(b.TempDir(), "state")
	}
	if _, err := os.Stat(filepath.Join(state, "conduit.db")); err != nil {
		upgradeState(b, state, benchSize(b, "UPGRADE_BENCH_MB", 100), benchSize(b, "UPGRADE_BENCH_ARTIFACTS", 200))
	}
	for b.Loop() {
		var log bytes.Buffer
		d := upgradeDaemon(state, upgradeStart)
		began := time.Now()
		if err := d.preserveBeforeUpgrade(context.Background()); err != nil {
			b.Fatal(err, log.String())
		}
		b.Logf("bundle kept in %s, %d bytes", time.Since(began).Round(time.Millisecond), localfs.TreeSize(d.o.BackupDir))
		b.StopTimer()
		if err := os.RemoveAll(d.o.BackupDir); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
	}
}
