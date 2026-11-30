package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/storage"
)

// replicationFacts is what the server says about the copies of its state,
// as far as the connecting user may see.
type replicationFacts struct {
	inRecovery bool
	// syncNames is synchronous_standby_names, and syncCommit this session's
	// synchronous_commit, which decides whether its commits wait.
	syncNames, syncCommit string
	standbys              []standby
}

type standby struct {
	name string
	// state and syncState are NULL to a user without pg_monitor.
	state, syncState sql.NullString
	// caughtUp is set when the standby has flushed everything the server has
	// written; flushLag is how far behind its flush was last measured.
	caughtUp bool
	flushLag sql.NullFloat64
}

// RecoveryPoint implements storage.RecoveryStater from what the server reports
// about its standbys, and claims nothing it doesn't report: a managed
// service's storage-level replication, a standby this user may not see and
// the server's backups are all invisible here, so without a standby in view
// the statement is unobserved, and the recovery point is whatever those
// provide. It only reads.
func (b backend) RecoveryPoint(ctx context.Context, loc string) (storage.RecoveryPoint, error) {
	_, db, err := b.connect(ctx, loc)
	if err != nil {
		return storage.RecoveryPoint{}, err
	}
	defer db.Close()
	f, err := readReplication(ctx, db)
	if err != nil {
		return storage.RecoveryPoint{}, err
	}
	return f.recoveryPoint(), nil
}

func readReplication(ctx context.Context, db *sql.DB) (replicationFacts, error) {
	var f replicationFacts
	if err := db.QueryRowContext(ctx, `SELECT pg_is_in_recovery(), current_setting('synchronous_standby_names'), current_setting('synchronous_commit')`).Scan(&f.inRecovery, &f.syncNames, &f.syncCommit); err != nil {
		return f, mapError(err)
	}
	if f.inRecovery {
		return f, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT coalesce(application_name,''), state, sync_state, coalesce(flush_lsn = pg_current_wal_lsn(), false), extract(epoch from flush_lag)::float8 FROM pg_stat_replication`)
	if err != nil {
		return f, mapError(err)
	}
	defer rows.Close()
	for rows.Next() {
		var s standby
		if err := rows.Scan(&s.name, &s.state, &s.syncState, &s.caughtUp, &s.flushLag); err != nil {
			return f, mapError(err)
		}
		f.standbys = append(f.standbys, s)
	}
	return f, mapError(rows.Err())
}

// waits reports whether this session's commits wait for a synchronous
// standby to have them.
func (f replicationFacts) waits() bool {
	switch f.syncCommit {
	case "on", "remote_write", "remote_apply":
		return strings.TrimSpace(f.syncNames) != ""
	}
	return false
}

func (f replicationFacts) recoveryPoint() storage.RecoveryPoint {
	if f.inRecovery {
		return storage.RecoveryPoint{Replication: storage.ReplicationUnobserved, Detail: "the location names a PostgreSQL standby in recovery, which can't take the store's writes: name the primary"}
	}
	var streaming, hidden []standby
	for _, s := range f.standbys {
		switch {
		case !s.state.Valid:
			hidden = append(hidden, s)
		case s.state.String == "streaming":
			streaming = append(streaming, s)
		}
	}
	if f.waits() {
		for _, s := range streaming {
			if s.syncState.String == "sync" || s.syncState.String == "quorum" {
				return storage.RecoveryPoint{Replication: storage.ReplicationObserved, Detail: fmt.Sprintf("synchronous standby %q is streaming and every commit waits for it (synchronous_commit=%s), so a committed write survives the loss of this server", s.name, f.syncCommit)}
			}
		}
	}
	best := time.Duration(-1)
	var bestName string
	for _, s := range streaming {
		lag := time.Duration(-1)
		switch {
		case s.caughtUp:
			lag = 0
		case s.flushLag.Valid && s.flushLag.Float64 >= 0:
			lag = time.Duration(s.flushLag.Float64 * float64(time.Second))
		}
		if lag >= 0 && (best < 0 || lag < best) {
			best, bestName = lag, s.name
		}
	}
	if best >= 0 {
		return storage.RecoveryPoint{Replication: storage.ReplicationObserved, Lag: best, Detail: fmt.Sprintf("standby %q streams this server's WAL asynchronously, %s behind at its last flush: a failover to it loses what it hadn't flushed", bestName, best)}
	}
	detail := "this server shows no standby streaming from it, so how much committed state its loss would cost depends on its backups and on any replication it can't show, such as a managed service's"
	if len(hidden) > 0 {
		detail = fmt.Sprintf("%d standbys are connected to this server, but this user can't see their state (pg_monitor would show it), so how much committed state its loss would cost depends on them and on its backups", len(hidden))
	}
	return storage.RecoveryPoint{Replication: storage.ReplicationUnobserved, Detail: detail}
}
