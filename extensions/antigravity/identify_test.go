//go:build unix

package antigravity

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// TestInspectLooksAgain: a group leader that shows no command line, or still
// that of this process, which started it, is looked at again until it shows
// its own or is gone, and is an error if it never does.
func TestInspectLooksAgain(t *testing.T) {
	bare, named := procInfo{PID: 7, PGID: 7, Bare: true}, procInfo{PID: 7, PGID: 7, Args: "sh"}
	ours := procInfo{PID: 7, PPID: os.Getpid(), PGID: 7, Args: ownArgs}
	if p, ok, err := readProcess(os.Getpid()); err != nil || !ok || p.Args != ownArgs || p.PPID != os.Getppid() {
		t.Fatalf("this process shows %+v, %t, %v; want parent %d, %q", p, ok, err, os.Getppid(), ownArgs)
	}
	for name, c := range map[string]struct {
		looks []procInfo // the last stands for every later look; no PID is gone
		ok    bool
		err   error
		waits int
	}{
		"starting":            {[]procInfo{bare, bare, named}, true, nil, 2},
		"exiting":             {[]procInfo{bare, {}}, false, nil, 1},
		"never shows it":      {[]procInfo{bare}, false, errUnidentified, 12},
		"does not lead":       {[]procInfo{{PID: 7, PGID: 3, Bare: true}}, true, nil, 0},
		"shows an empty one":  {[]procInfo{{PID: 7, PGID: 7}}, true, nil, 0},
		"shows ours at first": {[]procInfo{ours, ours, bare, named}, true, nil, 3},
		"only ever ours":      {[]procInfo{ours}, false, errUnidentified, 12},
		"another copy of us":  {[]procInfo{{PID: 7, PPID: 1, PGID: 7, Args: ownArgs}}, true, nil, 0},
		"shown on first look": {[]procInfo{named}, true, nil, 0},
	} {
		t.Run(name, func(t *testing.T) {
			waits := 0
			table := processTable{
				read: func(int) (procInfo, bool, error) {
					p := c.looks[min(waits, len(c.looks)-1)]
					return p, p.PID != 0, nil
				},
				pause: func(time.Duration) { waits++ },
			}
			p, ok, err := table.inspect(7)
			if ok != c.ok || !errors.Is(err, c.err) || waits != c.waits {
				t.Fatalf("%+v, %t, %v after %d waits; want %t, %v after %d", p, ok, err, waits, c.ok, c.err, c.waits)
			}
		})
	}
}

// bareFor is the host's processes, but that pid shows no command line for its
// first n looks, as a process does while it starts.
func bareFor(pid, n int) processTable {
	table := hostProcesses
	look := func(p procInfo) procInfo {
		if p.PID == pid && n > 0 {
			n--
			p.Args, p.Bare = "", true
		}
		return p
	}
	table.read = func(pid int) (procInfo, bool, error) {
		p, ok, err := hostProcesses.read(pid)
		return look(p), ok, err
	}
	table.scan = func() ([]procInfo, error) {
		list, err := hostProcesses.scan()
		for i := range list {
			list[i] = look(list[i])
		}
		return list, err
	}
	return table
}

// testNonce is a nonce no other process carries, as a launch's is. A test
// that starts a process must not write one in: whatever else runs these tests
// on the machine starts processes with it too, and a scan finds those.
func testNonce(t *testing.T) string {
	t.Helper()
	nonce, err := newNonce()
	if err != nil {
		t.Fatal(err)
	}
	return nonce
}

// heldSegment makes a segment with a lease and no process recorded, and gives
// its execution's directory and its records'.
func heldSegment(t *testing.T, e *Executor, id domain.ID, nonce string) (base, dir string) {
	t.Helper()
	base = filepath.Join(e.o.StateDir, "runs", executionKey(id))
	dir = filepath.Join(base, nonce+recordsSuffix)
	if err := recordExecution(base, id); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeLease(dir, 1); err != nil {
		t.Fatal(err)
	}
	return base, dir
}

// TestSegmentNotYetIdentifiedIsNotGone (#1318): while a segment's live process
// shows no command line, nothing takes it for gone: its state is kept, and a
// stop says it couldn't be delivered. Once it shows one, both work.
func TestSegmentNotYetIdentifiedIsNotGone(t *testing.T) {
	for _, recorded := range []bool{true, false} {
		name := "found by its record"
		if !recorded {
			name = "found by a scan"
		}
		t.Run(name, func(t *testing.T) {
			state := t.TempDir()
			if err := os.Chmod(state, 0o700); err != nil {
				t.Fatal(err)
			}
			e, err := New(Options{StateDir: state, Store: struct{ storage.Store }{}})
			if err != nil {
				t.Fatal(err)
			}
			const id = domain.ID("exec-bare")
			nonce := testNonce(t)
			base, dir := heldSegment(t, e, id, nonce)

			cmd := exec.Command("/bin/sh", "-c", "echo up; read line", marker+nonce)
			detach(cmd)
			in, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			defer in.Close()
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			// It runs, so only the table hides its command line from here on.
			if _, err := bufio.NewReader(out).ReadString('\n'); err != nil {
				t.Fatal(err)
			}
			ended := make(chan struct{})
			go func() { _ = cmd.Wait(); close(ended) }()
			pid := cmd.Process.Pid
			if recorded {
				if err := writeJSON(filepath.Join(dir, "process.json"), processRecord{PID: pid}); err != nil {
					t.Fatal(err)
				}
			}

			ctx := context.Background()
			e.procs = bareFor(pid, math.MaxInt)
			e.procs.pause = func(time.Duration) {}
			if err := e.Forget(ctx, id); !errors.Is(err, errUnidentified) {
				t.Errorf("Forget: %v", err)
			}
			report, err := e.SweepState(ctx, func(context.Context, []domain.ID) (map[domain.ID]bool, error) { return nil, nil })
			if err != nil || len(report.Removed) != 0 || len(report.Kept) != 1 || report.Kept[0].Execution != id {
				t.Errorf("SweepState: %+v, %v", report, err)
			}
			if err := e.Stop(ctx, id, 1); !errors.Is(err, errUnidentified) {
				t.Errorf("Stop: %v", err)
			}
			rn := e.segment(id, nonce)
			rn.epoch, rn.pid = 1, pid
			if err := e.requestStop(rn, "interrupted"); !errors.Is(err, errUnidentified) {
				t.Errorf("requestStop: %v", err)
			}
			if err := e.killVerified(rn); !errors.Is(err, errUnidentified) {
				t.Errorf("killVerified: %v", err)
			}
			if !exists(filepath.Join(dir, "lease")) {
				t.Fatal("the live segment's state was removed")
			}

			e.procs = bareFor(pid, 3)
			if err := e.Forget(ctx, id); !errors.Is(err, ErrLiveSegment) {
				t.Errorf("Forget once identified: %v", err)
			}
			e.procs = bareFor(pid, 3)
			if err := e.Stop(ctx, id, 1); err != nil {
				t.Fatalf("Stop once identified: %v", err)
			}
			<-ended
			if err := e.Forget(ctx, id); err != nil || exists(base) {
				t.Fatalf("Forget once it ended: %v", err)
			}
		})
	}
}

// TestForgetWhenTheLookFails (#1648): a look at the host's processes that
// fails, or that may have left some out, doesn't make a segment's process
// gone, so its state is kept. Only a whole one without it does.
func TestForgetWhenTheLookFails(t *testing.T) {
	const id = domain.ID("exec-unseen")
	failed := errors.New("no process table")
	nonce := testNonce(t)
	own := procInfo{PID: 4242, PGID: 4242, Args: "/bin/sh -c wrapper " + marker + nonce}
	other := procInfo{PID: 4243, PGID: 4243, Args: "/bin/sh"}
	for name, c := range map[string]struct {
		list    []procInfo
		err     error
		garbled bool // its intent can't be read
		want    error
	}{
		"failed":                   {nil, failed, false, failed},
		"left some out":            {[]procInfo{other}, failed, false, failed},
		"found, with some left":    {[]procInfo{other, own}, failed, false, ErrLiveSegment},
		"whole, and without it":    {[]procInfo{other}, nil, false, nil},
		"found, intent unreadable": {[]procInfo{own}, nil, true, ErrLiveSegment},
	} {
		t.Run(name, func(t *testing.T) {
			state := t.TempDir()
			if err := os.Chmod(state, 0o700); err != nil {
				t.Fatal(err)
			}
			e, err := New(Options{StateDir: state, Store: struct{ storage.Store }{}})
			if err != nil {
				t.Fatal(err)
			}
			base, dir := heldSegment(t, e, id, nonce)
			if c.garbled {
				if err := writeFile(filepath.Join(dir, "intent.json"), []byte("{")); err != nil {
					t.Fatal(err)
				}
			}
			e.procs.scan = func() ([]procInfo, error) { return c.list, c.err }
			e.procs.read = func(pid int) (procInfo, bool, error) { return own, pid == own.PID, nil }
			ctx := context.Background()
			if err := e.Forget(ctx, id); !errors.Is(err, c.want) {
				t.Errorf("Forget: %v, want %v", err, c.want)
			}
			if c.want == nil {
				if exists(base) {
					t.Fatal("the state of a segment that is gone was kept")
				}
				return
			}
			report, err := e.SweepState(ctx, func(context.Context, []domain.ID) (map[domain.ID]bool, error) { return nil, nil })
			if err != nil || len(report.Removed) != 0 || len(report.Kept) != 1 || report.Kept[0].Execution != id {
				t.Errorf("SweepState: %+v, %v", report, err)
			}
			if !exists(filepath.Join(dir, "lease")) {
				t.Fatal("the segment's state was removed")
			}
		})
	}
}

// TestARunIsKeptWhenTheLookFails (#1660): a look at the host's processes that
// fails while a run is recovered, or watched once it was, decides nothing about
// the run, so the host keeps it and recovers it again. A process that is found
// and isn't the run's, or a record that can't be read, still refuses it.
func TestARunIsKeptWhenTheLookFails(t *testing.T) {
	const id = domain.ID("exec-unsure")
	failed := errors.New("no process table")
	nonce := testNonce(t)
	own := procInfo{PID: 4242, PGID: 4242, Args: "/bin/sh -c wrapper " + marker + nonce}
	other := procInfo{PID: 4242, PGID: 4242, Args: "/bin/sh"}
	bare := procInfo{PID: 4242, PGID: 4242, Bare: true}
	for name, c := range map[string]struct {
		recorded bool // its PID is on record, so nothing is scanned for
		garbled  bool // its intent can't be read
		found    procInfo
		err      error
		kept     error // what couldn't be told; nil refuses the run
	}{
		"scan failed":        {err: failed, kept: failed},
		"look failed":        {recorded: true, err: failed, kept: failed},
		"never shows itself": {recorded: true, found: bare, kept: errUnidentified},
		"somebody else's":    {recorded: true, found: other},
		"not in the scan":    {found: other},
		"intent unreadable":  {recorded: true, garbled: true, found: own},
	} {
		t.Run(name, func(t *testing.T) {
			state := t.TempDir()
			if err := os.Chmod(state, 0o700); err != nil {
				t.Fatal(err)
			}
			e, err := New(Options{StateDir: state, Store: struct{ storage.Store }{}})
			if err != nil {
				t.Fatal(err)
			}
			base, dir := heldSegment(t, e, id, nonce)
			if c.recorded {
				if err := writeJSON(filepath.Join(dir, "process.json"), processRecord{PID: own.PID}); err != nil {
					t.Fatal(err)
				}
			}
			if c.garbled {
				if err := writeFile(filepath.Join(dir, "intent.json"), []byte("{")); err != nil {
					t.Fatal(err)
				}
			}
			e.procs = processTable{
				read:  func(int) (procInfo, bool, error) { return c.found, c.err == nil, c.err },
				scan:  func() ([]procInfo, error) { return []procInfo{c.found}, c.err },
				pause: func(time.Duration) {},
			}
			ctx := context.Background()
			meta, err := json.Marshal(recovery{Run: filepath.Base(base) + "/" + nonce})
			if err != nil {
				t.Fatal(err)
			}
			r := extension.RunRequest{Execution: domain.Execution{ID: id, Lease: domain.Lease{Epoch: 2}}}
			h, err := e.Recover(ctx, r, domain.Payload{Schema: RecoverySchema, Data: meta})
			if h != nil || extension.AdoptionUnavailable(err) != (c.kept != nil) || errors.Is(err, extension.ErrNotAdoptable) != (c.kept == nil) || !errors.Is(err, c.kept) && c.kept != nil {
				t.Fatalf("Recover: %v, %v; want it undecided for %v, or else refused", h, err, c.kept)
			}
			if c.kept == nil {
				return
			}
			rn := e.segment(id, nonce)
			rn.epoch, rn.pid = 2, own.PID
			if _, err := (&handle{e: e, r: rn}).Wait(ctx); !extension.AdoptionUnavailable(err) || !errors.Is(err, c.kept) {
				t.Fatalf("Wait: %v, want it undecided for %v", err, c.kept)
			}
		})
	}
}
