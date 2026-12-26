package bootstrap

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/open-conduit/open-conduit/internal/cli"
	"github.com/open-conduit/open-conduit/internal/localfs"
)

// verifyHalfWay is this test binary as `open-conduit backup verify`, stopped
// once the bundle is restored into its scratch directory: it says where that
// is, and goes on when its stdin closes or its context ends.
func verifyHalfWay() int {
	verifyRestored = func(ctx context.Context, dir string) {
		fmt.Println(dir)
		resumed := make(chan struct{})
		go func() { _, _ = io.Copy(io.Discard, os.Stdin); close(resumed) }()
		select {
		case <-ctx.Done():
		case <-resumed:
		}
	}
	return cli.RunOperator("test", "none", os.Args[1:], cli.Env{Getenv: os.Getenv, State: StateOps()}, os.Stdout, os.Stderr)
}

type halfWay struct {
	cmd    *exec.Cmd
	dir    string // its scratch directory
	resume io.Closer
	errOut *bytes.Buffer
}

// startVerify runs a verify of bundle in a process of its own, with tmp as its
// temporary directory, up to half-way.
func startVerify(t *testing.T, bundle, tmp string) halfWay {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	v := halfWay{cmd: exec.Command(self, "backup", "verify", bundle), errOut: &bytes.Buffer{}}
	v.cmd.Env = []string{providerEnv + "=verify", "TMPDIR=" + tmp, "HOME=" + t.TempDir()}
	v.cmd.Stderr = v.errOut
	stdin, err := v.cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	v.resume = stdin
	stdout, err := v.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := v.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v.cmd.Process.Kill() })
	out := bufio.NewReader(stdout)
	line, err := out.ReadString('\n')
	if err != nil {
		t.Fatalf("the verify never got half-way: %v: %s", err, v.errOut)
	}
	go func() { _, _ = io.Copy(io.Discard, out) }()
	v.dir = strings.TrimSpace(line)
	if _, err := os.Stat(filepath.Join(v.dir, "state", "conduit.db")); err != nil || filepath.Dir(v.dir) != filepath.Clean(tmp) {
		t.Fatalf("half-way, %s holds no restored database: %v", v.dir, err)
	}
	return v
}

// verify runs a whole verify here.
func verify(t *testing.T, bundle string) (code int, said string) {
	t.Helper()
	var errOut bytes.Buffer
	home := t.TempDir()
	code = cli.RunOperator("test", "none", []string{"backup", "verify", bundle}, cli.Env{Getenv: func(k string) string { return map[string]string{"HOME": home}[k] }, State: StateOps()}, io.Discard, &errOut)
	return code, errOut.String()
}

func entries(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

func TestAVerifyStoppedHalfWayLeavesNothing(t *testing.T) {
	f := newInPlaceFixture(t)
	for sig, code := range map[syscall.Signal]int{syscall.SIGTERM: 143, syscall.SIGINT: 130} {
		if signal.Ignored(sig) {
			t.Logf("run with %s ignored, which a verify leaves so", sig)
			continue
		}
		tmp := t.TempDir()
		v := startVerify(t, f.bundle, tmp)
		if err := v.cmd.Process.Signal(sig); err != nil {
			t.Fatal(err)
		}
		_ = v.cmd.Wait()
		if got := v.cmd.ProcessState.ExitCode(); got != code || !strings.Contains(v.errOut.String(), "before it finished") {
			t.Errorf("%s: exit %d, want %d: %s", sig, got, code, v.errOut)
		}
		if left := entries(t, tmp); len(left) != 0 {
			t.Errorf("%s: left %v", sig, left)
		}
	}
}

// A killed verify can remove nothing, so the next one does, and says so. One
// still running keeps its directory, and both finish.
func TestAVerifyRemovesOnlyWhatADeadOneLeft(t *testing.T) {
	f := newInPlaceFixture(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	notOurs := filepath.Join(tmp, "oc-verify-notes")
	write(t, filepath.Join(notOurs, "state", "conduit.db"), "mine")

	dead := startVerify(t, f.bundle, tmp)
	if err := dead.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = dead.cmd.Wait()
	if _, err := os.Stat(dead.dir); err != nil {
		t.Fatalf("a killed verify's directory: %v", err)
	}
	if found, err := Leftovers(); err != nil || len(found) != 1 || found[0].Path != dead.dir || found[0].Bytes == 0 || found[0].Unmarked {
		t.Fatalf("Leftovers = %+v, %v", found, err)
	}

	live := startVerify(t, f.bundle, tmp)
	if _, err := os.Stat(dead.dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the next verify left the dead one's directory: %v", err)
	}

	if code, said := verify(t, f.bundle); code != 0 || said != "" {
		t.Errorf("a verify beside a running one: exit %d: %s", code, said)
	}
	if _, err := os.Stat(filepath.Join(live.dir, "state", "conduit.db")); err != nil {
		t.Fatalf("it took the running one's directory: %v", err)
	}
	if err := live.resume.Close(); err != nil {
		t.Fatal(err)
	}
	if err := live.cmd.Wait(); err != nil {
		t.Errorf("the running verify: %v: %s", err, live.errOut)
	}
	if said := live.errOut.String(); !strings.Contains(said, "removed what a stopped command left, freeing ") || !strings.Contains(said, dead.dir) || strings.Count(said, "\n") != 1 {
		t.Errorf("clearing the dead one's directory, it said %q", said)
	}
	if left := entries(t, tmp); len(left) != 1 || left[0] != "oc-verify-notes" {
		t.Errorf("left %v", left)
	}
}

// A state check cut short couldn't read the state, and must not say the
// database is bad.
func TestAStoppedStateCheckReportsNoFault(t *testing.T) {
	f := newInPlaceFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if r, err := CheckState(ctx, f.state); !errors.Is(err, context.Canceled) {
		t.Fatalf("CheckState = %+v, %v", r, err)
	}
	if r, err := CheckState(context.Background(), f.state); err != nil || !r.OK {
		t.Fatalf("negative control: CheckState = %+v, %v", r, err)
	}
}

// A daemon's start clears the stages a crash left in its backup directory, but
// for one a command such as backup fetch is writing there now.
func TestAStartKeepsAStageInUse(t *testing.T) {
	dir := t.TempDir()
	live, err := localfs.NewScratch(dir, localfs.StageScratch)
	if err != nil {
		t.Fatal(err)
	}
	defer live.Remove()
	write(t, filepath.Join(dir, ".conduit-snapshot-123", "conduit.db"), "left")
	clearStages(dir)
	if left := entries(t, dir); len(left) != 1 || left[0] != filepath.Base(live.Path) {
		t.Fatalf("left %v", left)
	}
	if removed, err := removeStaleStages(dir); err != nil || len(removed) != 0 {
		t.Fatalf("removeStaleStages = %v, %v", removed, err)
	}
}
