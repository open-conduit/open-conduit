//go:build loadtest

package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// A load run often happens on a host that is gone afterwards, and each
// daemon's state lives in the test's temporary directory. So every load
// daemon keeps its evidence beside OC_LOAD_RAW, pass or fail: its logs/
// (the lifecycle log and each package's log), the daemon's own output, and a
// doctor report taken while it still runs, as
// <scenario>-<commit>-<start>-daemon-<n>/, named for the run as its raw
// files are, so a second run beside the first doesn't overwrite it.

var evidence struct {
	sync.Mutex
	dirs  map[*drill]string
	count map[string]int
	// runs is each scenario's commit and the time its first daemon
	// started.
	runs map[string]string
}

// keepEvidence registers d's evidence for keeping. Register it after the
// drill, so the copy runs before the drill's cleanup removes its state.
func keepEvidence(t *testing.T, d *drill) {
	t.Helper()
	root := rawDir()
	if root == "" {
		return
	}
	scenario := strings.ToLower(strings.TrimPrefix(t.Name(), "TestLoad"))
	evidence.Lock()
	if evidence.dirs == nil {
		evidence.dirs, evidence.count, evidence.runs = map[*drill]string{}, map[string]int{}, map[string]string{}
	}
	if evidence.runs[scenario] == "" {
		commit, _ := exec.Command("git", "rev-parse", "--short", "HEAD").Output()
		evidence.runs[scenario] = strings.TrimSpace(string(commit)) + "-" + time.Now().UTC().Format("20060102T150405Z")
	}
	evidence.count[scenario]++
	evidence.dirs[d] = filepath.Join(root, fmt.Sprintf("%s-%s-daemon-%d", scenario, evidence.runs[scenario], evidence.count[scenario]))
	evidence.Unlock()
	t.Cleanup(func() { saveEvidence(d) })
}

// saveEvidence copies d's logs to its evidence directory and, while the
// daemon runs, writes a doctor report for its current start. Called again
// later, it refreshes the logs and keeps earlier reports.
func saveEvidence(d *drill) {
	evidence.Lock()
	dir, ok := evidence.dirs[d]
	evidence.Unlock()
	if !ok {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		d.t.Logf("evidence: %v", err)
		return
	}
	if running(d) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		r, err := d.c.Doctor(ctx, false)
		cancel()
		if err == nil {
			b, _ := json.MarshalIndent(r, "", "  ")
			err = os.WriteFile(filepath.Join(dir, fmt.Sprintf("doctor-%d.json", d.starts)), b, 0o644)
		}
		if err != nil {
			d.t.Logf("evidence: doctor: %v", err)
		}
	}
	if err := copyTree(filepath.Join(d.state, "logs"), filepath.Join(dir, "logs")); err != nil {
		d.t.Logf("evidence: logs: %v", err)
	}
	if err := copyFile(filepath.Join(d.root, "daemon.log"), filepath.Join(dir, "daemon.log")); err != nil {
		d.t.Logf("evidence: daemon log: %v", err)
	}
}

func running(d *drill) bool {
	if d.cmd == nil || d.exited == nil {
		return false
	}
	select {
	case <-d.exited:
		return false
	default:
		return true
	}
}

// copyTree copies the regular files under from to the same paths under to.
func copyTree(from, to string) error {
	return filepath.WalkDir(from, func(path string, e fs.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() {
			return err
		}
		rel, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		return copyFile(path, filepath.Join(to, rel))
	})
}

func copyFile(from, to string) error {
	src, err := os.Open(from)
	if err != nil {
		return err
	}
	defer src.Close()
	if err = os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	dst, err := os.Create(to)
	if err != nil {
		return err
	}
	if _, err = io.Copy(dst, src); err != nil {
		dst.Close()
		return err
	}
	return dst.Close()
}
