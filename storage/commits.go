package storage

import "sync"

// CommitNotifier is optional: a Database that says when its state has
// changed, so a reader that only has something to do after a change (a
// host's idle loop) can wait for one instead of reading to find out.
//
// Commits returns how many transactions that changed the state have
// committed so far and a channel closed at the next one. A transaction that
// only read, one that committed nothing, and a View never count; one that
// wrote may count even if what it wrote was already there, so a reader can
// be woken for nothing but never misses a change. The count is this
// process's to compare and means nothing elsewhere.
//
// It must cover every commit to the state while this Database's process
// holds it, from whichever process made it. A backend whose holder is the
// only writer (exclusive ownership, or the instance lease, which fences
// every other writer) meets that by counting its own commits. One that lets
// another process commit beside the holder must deliver those commits too,
// over a path that survives a dropped connection, or not implement it.
//
// The instance lease's own transactions (acquiring, renewing, releasing)
// don't count: they change who may write, not what a reader would find.
type CommitNotifier interface {
	Commits() (count uint64, next <-chan struct{})
}

// CommitSignal is a CommitNotifier for a backend to keep: it calls Committed
// after each transaction that changed the state commits. The zero value is
// ready to use.
type CommitSignal struct {
	mu    sync.Mutex
	count uint64
	next  chan struct{}
}

// Commits implements CommitNotifier.
func (s *CommitSignal) Commits() (uint64, <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.next == nil {
		s.next = make(chan struct{})
	}
	return s.count, s.next
}

// Committed counts one commit that changed the state and wakes everyone
// waiting on the last channel Commits returned.
func (s *CommitSignal) Committed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.count++
	if s.next != nil {
		close(s.next)
		s.next = nil
	}
}
