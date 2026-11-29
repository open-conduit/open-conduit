package postgres_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/internal/storage/postgres"
	"github.com/open-conduit/open-conduit/storage"
)

func streaming(name, syncState string, caughtUp bool, lag float64) postgres.Standby {
	return postgres.WithStandby(postgres.Standby{}, name, syncState, caughtUp, lag)
}

// The recovery point says only what the server shows: zero loss only for a
// synchronous standby that is streaming and that this session's commits wait
// for, an observed lag for an asynchronous one, and unobserved otherwise.
func TestRecoveryPointClaimsOnlyWhatTheServerShows(t *testing.T) {
	cases := []struct {
		name  string
		facts postgres.ReplicationFacts
		want  storage.Replication
		lag   time.Duration
		says  string
	}{
		{"nothing", postgres.NewFacts(false, "", "on"), storage.ReplicationUnobserved, 0, "backups"},
		{"sync streaming", postgres.NewFacts(false, "FIRST 1 (s1)", "on", streaming("s1", "sync", true, 0)), storage.ReplicationObserved, 0, "survives"},
		{"quorum streaming", postgres.NewFacts(false, "ANY 1 (s1, s2)", "remote_apply", streaming("s1", "quorum", false, 0.2)), storage.ReplicationObserved, 0, "survives"},
		{"sync configured but commits don't wait", postgres.NewFacts(false, "s1", "local", streaming("s1", "sync", false, 1.5)), storage.ReplicationObserved, 1500 * time.Millisecond, "asynchronously"},
		{"sync configured, standby gone", postgres.NewFacts(false, "s1", "on"), storage.ReplicationUnobserved, 0, "backups"},
		{"async caught up", postgres.NewFacts(false, "", "on", streaming("a", "async", true, 0)), storage.ReplicationObserved, 0, "asynchronously"},
		{"async best of two", postgres.NewFacts(false, "", "on", streaming("a", "async", false, 3), streaming("b", "async", false, 0.5)), storage.ReplicationObserved, 500 * time.Millisecond, `"b"`},
		{"hidden standbys", postgres.NewFacts(false, "s1", "on", postgres.Standby{}), storage.ReplicationUnobserved, 0, "pg_monitor"},
		{"a standby in recovery", postgres.NewFacts(true, "", "on"), storage.ReplicationUnobserved, 0, "primary"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := postgres.RecoveryPointOf(c.facts)
			if !p.Valid() || p.Replication != c.want || p.Lag != c.lag || !strings.Contains(p.Detail, c.says) {
				t.Fatalf("%+v, want %s with lag %v saying %q", p, c.want, c.lag, c.says)
			}
		})
	}
}

// Against a server with no standby, the statement is unobserved.
func TestRecoveryPointOfAServerWithoutStandbys(t *testing.T) {
	s := open(t)
	location := withSearchPath(t, testDSN(t), s.Schema())
	p, err := postgres.Backend.(storage.RecoveryStater).RecoveryPoint(context.Background(), location)
	if err != nil || !p.Valid() || p.Replication != storage.ReplicationUnobserved {
		t.Fatalf("%+v, %v", p, err)
	}
}
