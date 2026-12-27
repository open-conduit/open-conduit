package postgres

import (
	"context"
	"database/sql"
	"io"
	"maps"
	"time"

	"github.com/open-conduit/open-conduit/storage"
)

// MapError is mapError, for the tests of how server errors map onto the
// contract's.
var MapError = mapError

// MaxOpenConns is the bound on s's pool.
func MaxOpenConns(s *Store) int { return s.db.Stats().MaxOpenConnections }

// ParseLocation resolves a location as the backend does, returning its schema
// and pool bound.
func ParseLocation(loc string) (schema string, conns int, err error) {
	l, err := parseLocation(loc)
	return l.schema, l.conns, err
}

// ReplicationFacts are what the recovery point is stated from.
type ReplicationFacts = replicationFacts

// Standby is one row of pg_stat_replication.
type Standby = standby

// NewFacts builds the facts a server would report.
func NewFacts(inRecovery bool, syncNames, syncCommit string, standbys ...Standby) ReplicationFacts {
	return replicationFacts{inRecovery: inRecovery, syncNames: syncNames, syncCommit: syncCommit, standbys: standbys}
}

// RecoveryPointOf states the recovery point from f.
func RecoveryPointOf(f ReplicationFacts) storage.RecoveryPoint { return f.recoveryPoint() }

// The weakened stores below each break one part of the instance lease in
// this backend's own code, for the negative controls.

// StaleEpoch is s comparing no named holder: a write naming any reference
// runs unfenced, so a superseded tenure still commits.
func StaleEpoch(s *Store) storage.Database { return staleEpoch{s} }

type staleEpoch struct{ *Store }

func (w staleEpoch) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	return w.run(ctx, g, g.Instance == nil, func(t *transaction) error { return fn(t) })
}

// Nameless is s admitting a write that names no holder while one is
// recorded.
func Nameless(s *Store) storage.Database { return nameless{s} }

type nameless struct{ *Store }

func (w nameless) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	return w.run(ctx, g, g.Instance != nil, func(t *transaction) error { return fn(t) })
}

// UnfencedTakeover is s taking over from another owner without fencing the
// Execution leases that owner's host held.
func UnfencedTakeover(s *Store) storage.Database { return unfencedTakeover{s} }

type unfencedTakeover struct{ *Store }

func (w unfencedTakeover) AcquireInstance(ctx context.Context, owner string, ttl time.Duration) (storage.InstanceRef, error) {
	var ref storage.InstanceRef
	err := w.lease(ctx, func(t *transaction) error {
		r, ok, err := t.instance()
		if err != nil {
			return err
		}
		if ok && r.owner != owner && r.live {
			return storage.ErrInstanceHeld
		}
		ref = storage.InstanceRef{Owner: owner, Epoch: r.epoch + 1}
		_, err = t.exec(`INSERT INTO instance_lease(id, owner, epoch, expires_at) VALUES (1, $1, $2, clock_timestamp() + $3 * interval '1 microsecond')
			ON CONFLICT(id) DO UPDATE SET owner=excluded.owner, epoch=excluded.epoch, expires_at=excluded.expires_at`, ref.Owner, int64(ref.Epoch), micros(ttl))
		return err
	})
	return ref, err
}

// BlindRaise is p raising whatever the state is now, without asking whether
// anything committed since it was preserved.
func BlindRaise(p storage.Prior) storage.Prior { return blindRaise{p.(*prior)} }

type blindRaise struct{ *prior }

func (b blindRaise) Raise(ctx context.Context) error {
	tx, err := b.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return err
	}
	b.digest, err = stateDigest(ctx, tx, b.loc.schema)
	tx.Rollback()
	if err != nil {
		return err
	}
	return b.prior.Raise(ctx)
}

// WithStandby fills in a standby row as pg_stat_replication would.
func WithStandby(s Standby, name, syncState string, caughtUp bool, lagSeconds float64) Standby {
	s.name = name
	s.state = sql.NullString{String: "streaming", Valid: true}
	s.syncState = sql.NullString{String: syncState, Valid: syncState != ""}
	s.caughtUp = caughtUp
	s.flushLag = sql.NullFloat64{Float64: lagSeconds, Valid: !caughtUp}
	return s
}

// WriteGeneratedSnapshot writes a valid snapshot of n KV entries in namespace
// lockstep.kv to w.
func WriteGeneratedSnapshot(w io.Writer, n int) error {
	consumed := n
	_, err := io.Copy(w, newLockstep(n, n, &consumed))
	return err
}

// SetIdleTimeout shortens idleTimeout for a test, returning what restores it.
func SetIdleTimeout(d time.Duration) (restore func()) {
	was := idleTimeout
	idleTimeout = d
	return func() { idleTimeout = was }
}

// SetConnIdle changes connIdle for the stores a test opens, returning what
// restores it. Zero keeps unused connections open however long they idle.
func SetConnIdle(d time.Duration) (restore func()) {
	was := connIdle
	connIdle = d
	return func() { connIdle = was }
}

// OpenConns is how many connections s's pool holds, in use or not.
func OpenConns(s *Store) int { return s.db.Stats().OpenConnections }

// ReleaseIdle closes s's unused connections now, so its next call opens a
// new one.
func ReleaseIdle(s *Store) { s.loc.releaseIdle(s.db) }

// ArchiveOpenConns is how many connections an archive this backend opened
// holds in its pool, in use or not.
func ArchiveOpenConns(a storage.EventArchive) int {
	return a.(*eventArchive).db.Stats().OpenConnections
}

// HoldArchiveConns takes n of the archive's connections at once, as n reads
// in flight together would, and gives them back when release is called.
func HoldArchiveConns(ctx context.Context, a storage.EventArchive, n int) (release func(), err error) {
	db := a.(*eventArchive).db
	var held []*sql.Conn
	release = func() {
		for _, c := range held {
			_ = c.Close()
		}
	}
	for range n {
		c, err := db.Conn(ctx)
		if err != nil {
			release()
			return nil, err
		}
		if err = c.PingContext(ctx); err != nil {
			_ = c.Close()
			release()
			return nil, err
		}
		held = append(held, c)
	}
	return release, nil
}

// QueuedWriters is how many of s's write transactions are queued in this
// process for the writer lock.
func QueuedWriters(s *Store) int { return s.writers.turns.Waiting() }

// PoolStats is s's pool's statistics.
func PoolStats(s *Store) sql.DBStats { return s.db.Stats() }

// WithoutWriterQueue lets s's writers straight through to the server's
// lock, each on a connection of its own, for the controls.
func WithoutWriterQueue(s *Store) *Store { s.writers.off = true; return s }

// KeepingLookups keeps s's transactions' lookups through their writes, for
// the controls.
func KeepingLookups(s *Store) *Store { s.keepLookups = true; return s }

// WithoutLookups keeps none of s's transactions' lookups, for the controls.
func WithoutLookups(s *Store) *Store { s.noLookups = true; return s }

// SetLockTimeout shortens lockTimeout for a test, returning what restores
// it.
func SetLockTimeout(d time.Duration) (restore func()) {
	was := lockTimeout
	lockTimeout = d
	return func() { lockTimeout = was }
}

// TablesWritten is the tables a statement writes, as the lookups' cache
// reads them, or nil when it can't tell.
var TablesWritten = tablesWritten

// TablesRead is the tables a lookup reads, or nil when the cache can't
// tell.
var TablesRead = tablesRead

// SchemaTables is every table the schema creates.
func SchemaTables() map[string]bool { return maps.Clone(tables) }

// TransactWithSavepoint runs fn in a write transaction, as Transact does,
// with a way to run part of it in a savepoint that is rolled back when it
// fails.
func TransactWithSavepoint(ctx context.Context, s *Store, g storage.Guard, fn func(tx storage.Tx, savepoint func(func() error) error) error) error {
	return s.run(ctx, g, true, func(t *transaction) error {
		return fn(t, func(f func() error) error { return t.savepoint("test", f) })
	})
}

// countingQuerier counts the statements a transaction sends the server.
type countingQuerier struct {
	querier
	n *int
}

func (c countingQuerier) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	*c.n++
	return c.querier.ExecContext(ctx, query, args...)
}
func (c countingQuerier) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	*c.n++
	return c.querier.QueryContext(ctx, query, args...)
}
func (c countingQuerier) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	*c.n++
	return c.querier.QueryRowContext(ctx, query, args...)
}

// TransactCounting is a write transaction whose fn can read how many
// statements, each a round trip, it has sent the server so far.
func TransactCounting(ctx context.Context, s *Store, g storage.Guard, fn func(tx storage.Tx, statements func() int) error) error {
	return s.run(ctx, g, true, func(t *transaction) error {
		n := 0
		t.tx = countingQuerier{t.tx, &n}
		return fn(t, func() int { return n })
	})
}

// QueryExecutionsStatement is QueryExecutions's statement for q, with its
// arguments.
func QueryExecutionsStatement(q storage.ExecutionQuery) (string, []any) { return queryExecutions(q) }

// ExecutionColumnsFormat is the first record format whose every write keeps
// an attempt's columns, so state of an older one has them filled on opening.
const ExecutionColumnsFormat = executionColumnsFormat
