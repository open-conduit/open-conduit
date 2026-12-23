package storage

import (
	"context"
	"path"
	"runtime"
	"strings"
	"time"
)

// TransactionTiming is how long one write transaction waited and held the
// store's writer, and what it was.
type TransactionTiming struct {
	// Name says which transaction it was: the name its context carries
	// (WithTransactionName), else the function that asked for it.
	Name string
	// Wait runs from asking for the writer until the transaction began,
	// or until it gave up when it never did.
	Wait time.Duration
	// Hold runs from the transaction beginning until it committed or
	// rolled back. It is zero when the transaction never began.
	Hold time.Duration
	// Commit is the part of Hold spent committing, which is mostly the
	// disk's; the rest is the callback's own.
	Commit time.Duration
	// Statements counts the statements it ran, and Rows the rows they
	// returned or changed, so a long hold that read a lot can be told from
	// one that waited.
	Statements, Rows int64
	// Began reports whether the transaction got the writer. One that
	// didn't (its context ended in the queue, or the lock stayed busy) is
	// still reported, since those are the longest waits.
	Began bool
	// Committed reports whether it committed.
	Committed bool
}

// TransactionTimer is optional: a Store that serialises its writers can
// report each write transaction's timing, so a host can show how long
// writers queue. fn runs on the transaction's goroutine once the writer is
// released, before Transact returns, so it must return quickly. A nil fn
// stops the reports.
type TransactionTimer interface {
	TimeTransactions(fn func(TransactionTiming))
}

type transactionName struct{}

// WithTransactionName names the write transactions made under ctx, for a
// caller whose own function says too little (a host committing for an
// extension names the extension).
func WithTransactionName(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, transactionName{}, name)
}

// TransactionName is what a TransactionTimer reports for a transaction made
// under ctx: the name ctx carries, else the nearest calling function that
// isn't a store or a wrapper that only passes the transaction on (one named
// Transact). A backend calls it from inside its own Transact.
func TransactionName(ctx context.Context) string {
	if name, ok := ctx.Value(transactionName{}).(string); ok && name != "" {
		return name
	}
	var pcs [24]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	for {
		f, more := frames.Next()
		if name, ok := callerName(f.Function); ok {
			return name
		}
		if !more {
			return "unknown"
		}
	}
}

// callerName is a function's short name (runtime.Scheduler.ArchiveEvents),
// and whether it is a caller rather than part of a store.
func callerName(function string) (string, bool) {
	dir, base := path.Split(function)
	pkg, rest, ok := strings.Cut(base, ".")
	if !ok || pkg == "storage" || strings.HasSuffix(dir, "internal/storage/") || dir == "" {
		return "", false
	}
	// A function literal is named for the function around it.
	parts := strings.Split(strings.NewReplacer("(*", "", ")", "").Replace(rest), ".")
	for len(parts) > 1 && literal(parts[len(parts)-1]) {
		parts = parts[:len(parts)-1]
	}
	if strings.EqualFold(parts[len(parts)-1], "transact") {
		return "", false
	}
	return pkg + "." + strings.Join(parts, "."), true
}

// literal reports whether s is how Go names a function literal: func1,
// gowrap1 or a bare number.
func literal(s string) bool {
	s = strings.TrimPrefix(strings.TrimPrefix(s, "func"), "gowrap")
	return strings.Trim(s, "0123456789-") == ""
}

type background struct{}

// WithBackground marks what is done under ctx as background work, which
// nobody is waiting for (retention, archiving, compaction). A backend that
// queues its writers lets every other one go first, for as long as the
// background one hasn't been waiting too long.
func WithBackground(ctx context.Context) context.Context {
	return context.WithValue(ctx, background{}, true)
}

// Background reports whether ctx is marked by WithBackground.
func Background(ctx context.Context) bool {
	marked, _ := ctx.Value(background{}).(bool)
	return marked
}
