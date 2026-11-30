package postgres_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/internal/storage/postgres"
	"github.com/open-conduit/open-conduit/storage"
)

// What one daemon's store costs the server it shares: domain-storage.md
// states these figures from the tests here.

// named is location with app as its sessions' application_name, so the
// server can count them.
func named(t *testing.T, location string) (string, string) {
	t.Helper()
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	app := "oc-footprint-" + hex.EncodeToString(b)
	if strings.HasPrefix(location, "postgres://") || strings.HasPrefix(location, "postgresql://") {
		u, err := url.Parse(location)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		q.Set("application_name", app)
		u.RawQuery = q.Encode()
		return u.String(), app
	}
	return location + " application_name=" + app, app
}

// count asks the test server, over a connection of its own outside any
// store, for one number.
func count(t *testing.T, query string, args ...any) int {
	t.Helper()
	db, err := sql.Open("pgx", testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// sessions counts the server's sessions named app.
func sessions(t *testing.T, app string) int {
	t.Helper()
	return count(t, `SELECT count(*) FROM pg_stat_activity WHERE application_name=$1`, app)
}

// busy has n Views open at once, so the pool opens n connections.
func busy(t *testing.T, s *postgres.Store, n int) {
	t.Helper()
	var all, started sync.WaitGroup
	release := make(chan struct{})
	errs := make(chan error, n)
	all.Add(n)
	started.Add(n)
	for range n {
		go func() {
			defer all.Done()
			errs <- s.View(context.Background(), func(tx storage.Tx) error {
				_, err := tx.Get("test.footprint", "k")
				started.Done()
				<-release
				if errors.Is(err, storage.ErrNotFound) {
					return nil
				}
				return err
			})
		}()
	}
	started.Wait()
	close(release)
	all.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}

// within polls ok until it holds or limit passes.
func within(limit time.Duration, ok func() bool) bool {
	deadline := time.Now().Add(limit)
	for {
		if ok() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// renewing renews ref every interval until the returned stop is called, as
// a holder's daemon does.
func renewing(t *testing.T, s *postgres.Store, ref storage.InstanceRef, every time.Duration) (stop func()) {
	t.Helper()
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		tick := time.NewTicker(every)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				if err := s.RenewInstance(context.Background(), ref, time.Minute); err != nil {
					t.Errorf("renewing: %v", err)
					return
				}
			}
		}
	}()
	return func() { close(done); <-stopped }
}

// TestIdleHolderKeepsOneConnection: a holder that has been busy on several
// connections and is now idle, only renewing its lease, comes down to the
// one connection the renewals use, on the server as in its pool. The
// control keeps unused connections open, and the holder keeps them all.
func TestIdleHolderKeepsOneConnection(t *testing.T) {
	testDSN(t)
	for _, c := range []struct {
		name  string
		idle  time.Duration
		after int
	}{{"idle limit", 200 * time.Millisecond, 1}, {"control: no idle limit", 0, 6}} {
		t.Run(c.name, func(t *testing.T) {
			defer postgres.SetConnIdle(c.idle)()
			ctx := context.Background()
			location, app := named(t, freshLocation(t))
			s, err := postgres.Open(ctx, location)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			ref, err := s.AcquireInstance(ctx, "footprint", time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			busy(t, s, 6)
			if n := postgres.OpenConns(s); n != 6 {
				t.Fatalf("busy on six Views at once, the pool holds %d connections", n)
			}
			stop := renewing(t, s, ref, 100*time.Millisecond)
			defer stop()
			settled := func() bool { return postgres.OpenConns(s) == c.after && sessions(t, app) == c.after }
			// The pool's cleaner runs once a second at most, so the control
			// watches for long enough to see it run twice.
			ok := false
			if c.idle > 0 {
				ok = within(10*time.Second, settled)
			} else {
				time.Sleep(2500 * time.Millisecond)
				ok = settled()
			}
			if !ok {
				t.Fatalf("idle, renewing, the holder keeps %d connections in its pool and %d on the server, want %d", postgres.OpenConns(s), sessions(t, app), c.after)
			}
		})
	}
}

// TestStandbyHoldsNoConnectionBetweenAttempts: a standby whose attempt to
// take the lease is refused gives back every connection before it waits to
// ask again. The control is the same store before it asks: open, it holds
// the connections Open used.
func TestStandbyHoldsNoConnectionBetweenAttempts(t *testing.T) {
	testDSN(t)
	ctx := context.Background()
	location := freshLocation(t)
	holder, err := postgres.Open(ctx, location)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if _, err = holder.AcquireInstance(ctx, "holder", time.Minute); err != nil {
		t.Fatal(err)
	}
	located, app := named(t, location)
	standby, err := postgres.Open(ctx, located)
	if err != nil {
		t.Fatal(err)
	}
	defer standby.Close()
	if n := postgres.OpenConns(standby); n == 0 {
		t.Fatal("control: the standby's store holds no connection once open")
	}
	for range 3 {
		if _, err = standby.AcquireInstance(ctx, "standby", time.Minute); !errors.Is(err, storage.ErrInstanceHeld) {
			t.Fatalf("the standby's attempt: %v, want %v", err, storage.ErrInstanceHeld)
		}
		if n := postgres.OpenConns(standby); n != 0 {
			t.Fatalf("between attempts the standby's pool holds %d connections", n)
		}
		if !within(5*time.Second, func() bool { return sessions(t, app) == 0 }) {
			t.Fatalf("between attempts the standby holds %d sessions on the server", sessions(t, app))
		}
	}
}

// TestIdleArchiveKeepsNoConnection: an event archive that has been busy on
// every connection its pool allows and is now idle closes them all, on the
// server as in its pool, since nothing renews through it. It never opens
// more than its own bound, whatever the location's pool_max_conns. The
// control keeps unused connections open, and the archive keeps them all.
func TestIdleArchiveKeepsNoConnection(t *testing.T) {
	testDSN(t)
	for _, c := range []struct {
		name  string
		idle  time.Duration
		after int
	}{{"idle limit", 200 * time.Millisecond, 0}, {"control: no idle limit", 0, 4}} {
		t.Run(c.name, func(t *testing.T) {
			defer postgres.SetConnIdle(c.idle)()
			ctx := context.Background()
			location, app := named(t, freshLocation(t))
			a, err := postgres.ArchiveBackend.Open(ctx, location)
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			if _, err = a.Events(ctx, 0, 10); err != nil {
				t.Fatal(err)
			}
			release, err := postgres.HoldArchiveConns(ctx, a, 4)
			if err != nil {
				t.Fatal(err)
			}
			if n := postgres.ArchiveOpenConns(a); n != 4 {
				release()
				t.Fatalf("busy on four connections at once, the archive's pool holds %d", n)
			}
			if n := sessions(t, app); n != 4 {
				release()
				t.Fatalf("busy on four connections at once, the archive holds %d sessions on the server", n)
			}
			release()
			settled := func() bool { return postgres.ArchiveOpenConns(a) == c.after && sessions(t, app) == c.after }
			ok := false
			if c.idle > 0 {
				ok = within(10*time.Second, settled)
			} else {
				time.Sleep(2500 * time.Millisecond)
				ok = settled()
			}
			if !ok {
				t.Fatalf("idle, the archive keeps %d connections in its pool and %d on the server, want %d", postgres.ArchiveOpenConns(a), sessions(t, app), c.after)
			}
		})
	}
}

// TestArchivePoolIsBounded: an archive opens at most four connections, even
// on a location whose pool_max_conns allows the store more.
func TestArchivePoolIsBounded(t *testing.T) {
	testDSN(t)
	ctx := context.Background()
	u, err := url.Parse(freshLocation(t))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("pool_max_conns", "16")
	u.RawQuery = q.Encode()
	location := u.String()
	a, err := postgres.ArchiveBackend.Open(ctx, location)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	release, err := postgres.HoldArchiveConns(ctx, a, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	held, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	if more, err := postgres.HoldArchiveConns(held, a, 1); err == nil {
		more()
		t.Fatal("with four connections in use, the archive opened a fifth")
	}
}
