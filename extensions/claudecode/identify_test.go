//go:build unix

package claudecode

import (
	"bufio"
	"context"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// TestInspectLooksAgain: a group leader that shows no command line is looked
// at again until it shows one or is gone, and is an error if it never does.
func TestInspectLooksAgain(t *testing.T) {
	bare, named := procInfo{PID: 7, PGID: 7, Bare: true}, procInfo{PID: 7, PGID: 7, Args: "sh"}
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
			const id, nonce = domain.ID("exec-bare"), "0123456789abcdef0123456789abcdef"
			base := filepath.Join(state, "runs", hashKey(string(id)))
			dir := filepath.Join(base, nonce)
			if err := recordExecution(base, id); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := writeLease(dir, 1); err != nil {
				t.Fatal(err)
			}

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
			rn := &run{id: id, dir: dir, nonce: nonce, epoch: 1, pid: pid}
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
