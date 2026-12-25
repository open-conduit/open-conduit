package codex

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// A segment has two directories, side by side in its execution's. The run
// directory, <nonce>, is the run's own: it is what a sandbox or container
// grants the run to write, so it holds only what the run reads or writes (the
// prompt, the inbox, a token of its own, its temporary files), and the host
// takes nothing in it for its own. The records, <nonce>.records, are the
// host's: the lease, the turn, the workspace, the process, a stop, the input
// delivered, codex's events and stderr, and the result. No grant reaches them.
// The wrapper writes there, outside the sandbox, and a confined driver says
// what it did with an injected Event on its output, among codex's events.

// recordsSuffix makes a run directory's path its records'.
const recordsSuffix = ".records"

// segmentRecords is where the records of the segment whose run directory is
// dir are. A launch makes them before the run directory, so a segment without
// any is one an older version launched, which kept them in the run directory.
func segmentRecords(dir string) string {
	if exists(dir + recordsSuffix) {
		return dir + recordsSuffix
	}
	return dir
}

// segment is the execution's segment with nonce, as this host has it.
func (e *Executor) segment(id domain.ID, nonce string) *run {
	dir := filepath.Join(e.o.StateDir, "runs", executionKey(id), nonce)
	return &run{id: id, nonce: nonce, dir: dir, records: segmentRecords(dir)}
}

// older reports whether an older version launched the segment: its records
// are in its run directory, its driver writes codex's events, its last
// message (lastFile) and what it did with an injected Event (inbox/taken and
// inbox/consumed) to files there, and its output is the log's.
func (rn *run) older() bool { return rn.records == rn.dir }

// makeSegment makes a new segment's directories, its records first, with the
// lease it is held under.
func (rn *run) makeSegment() error {
	rn.records = rn.dir + recordsSuffix
	return rn.makeDirs()
}

// makeOlder makes them for a segment an older version launched on another
// host, whose run brings what it wrote back to its run directory.
func (rn *run) makeOlder() error {
	rn.records = rn.dir
	return rn.makeDirs()
}

func (rn *run) makeDirs() error {
	for _, dir := range []string{rn.records, rn.dir} {
		if err := os.MkdirAll(filepath.Join(dir, inboxDir), 0o700); err != nil {
			return err
		}
	}
	return writeLease(rn.records, rn.epoch)
}

// remove removes a segment that launched nothing.
func (rn *run) remove() {
	_ = os.RemoveAll(rn.dir)
	_ = os.RemoveAll(rn.records)
}

// segments are the nonces of the segments in an execution's directory: each
// has a run directory, records or, as a rule, both.
func segments(base string) ([]string, error) {
	entries, err := os.ReadDir(base)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var nonces []string
	for _, entry := range entries {
		nonce := strings.TrimSuffix(entry.Name(), recordsSuffix)
		if entry.IsDir() && hexName.MatchString(nonce) && !slices.Contains(nonces, nonce) {
			nonces = append(nonces, nonce)
		}
	}
	return nonces, nil
}

// output opens the files the segment's wrapper writes its output to, for the
// caller to close: codex's events and its stderr.
func (rn *run) output() (events, log *os.File, err error) {
	open := func(name string) (*os.File, error) {
		return os.OpenFile(filepath.Join(rn.records, name), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	}
	if log, err = open(errFile); err != nil {
		return nil, nil, err
	}
	if rn.older() {
		return log, log, nil
	}
	if events, err = open(eventsFile); err != nil {
		log.Close()
		return nil, nil, err
	}
	return events, log, nil
}

// beneath names a file of the run directory dir as extension's workspace
// functions take it: from the directory above, which the run can't write, so
// one it has replaced with a link leads the host nowhere.
func beneath(dir, name string) (root, path string) {
	return filepath.Dir(dir), filepath.Base(dir) + "/" + name
}

// dropToken removes a segment's own toolbelt token.
func dropToken(dir string) error {
	root, token := beneath(dir, "token")
	return extension.WriteWorkspaceFiles(root, []string{token}, nil)
}
