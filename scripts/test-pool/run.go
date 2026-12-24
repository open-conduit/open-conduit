package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// ran is one process's run of a batch.
type ran struct {
	batch
	tests []*tested
	// stray is what the process printed outside any test.
	stray []byte
	// err is how the process ended, nil for a clean pass.
	err  error
	wall time.Duration
	// cpu is the processor time, user and system, of the process and of
	// every process it started and waited for.
	cpu time.Duration
	// leftOpen is set when something outlived the process holding its
	// output open.
	leftOpen bool
}

// outputGrace is how long a process's output may stay open after it exits.
const outputGrace = 5 * time.Second

// failed reports whether the batch counts against the run: a test failed or
// never finished, or the process ended badly with every test passed (a race
// found outside a test, a cleanup that failed in TestMain).
func (r *ran) failed() bool {
	if r.err != nil {
		return true
	}
	for _, t := range r.tests {
		if t.status == "FAIL" || t.status == "" {
			return true
		}
	}
	return false
}

// costs is what each of the batch's tests cost in processor seconds: the
// process's time shared out by how long each test ran, since a process's
// time can't be told apart test by test. A test long enough to matter to a
// plan runs in a process of its own, so its cost is exact.
func (r *ran) costs() durations {
	out := durations{}
	var whole time.Duration
	for _, t := range r.tests {
		whole += t.wall
	}
	for _, t := range r.tests {
		share := 1 / float64(len(r.tests))
		if whole > 0 {
			share = float64(t.wall) / float64(whole)
		}
		out[t.name] = r.cpu.Seconds() * share
	}
	return out
}

// runner starts the test binary.
type runner struct {
	bin, dir string
	env      []string
	timeout  time.Duration
	now      func() time.Time
}

// pattern is the -test.run pattern that selects exactly tests.
func pattern(tests []string) string {
	return "^(" + strings.Join(tests, "|") + ")$"
}

// run runs one batch in a process of its own and follows its output.
func (r *runner) run(ctx context.Context, b batch) *ran {
	out := &ran{batch: b}
	cmd := exec.CommandContext(ctx, r.bin, "-test.run", pattern(b.tests), "-test.v=test2json", "-test.count=1", "-test.timeout", r.timeout.String())
	cmd.Dir, cmd.Env = r.dir, r.env
	// An interrupt lets the test binary go as it does under go test; what
	// its tests started is theirs to stop.
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 10 * time.Second
	output, write, err := os.Pipe()
	if err != nil {
		out.err = err
		return out
	}
	cmd.Stdout, cmd.Stderr = write, write
	start := r.now()
	if err = cmd.Start(); err != nil {
		_ = output.Close()
		_ = write.Close()
		out.err = err
		return out
	}
	_ = write.Close()
	var s stream
	read := make(chan struct{})
	go func() {
		defer close(read)
		lines := bufio.NewReader(output)
		for {
			line, err := lines.ReadBytes('\n')
			if len(line) > 0 {
				s.line(r.now(), line)
			}
			if err != nil {
				return
			}
		}
	}()
	out.err = cmd.Wait()
	end := r.now()
	if state := cmd.ProcessState; state != nil {
		out.cpu = state.UserTime() + state.SystemTime()
	}
	// The output ends when the last process holding it does. That is the
	// test binary, unless a test handed its output to something it left
	// running: don't wait on that.
	select {
	case <-read:
	case <-time.After(outputGrace):
		out.leftOpen = true
	}
	_ = output.Close()
	<-read
	s.end(end)
	out.tests, out.stray, out.wall = s.tests, s.stray.Bytes(), end.Sub(start)
	return out
}

// pool runs the batches over procs processes: each takes the next batch,
// in the order given, as soon as it is free, so the processes finish
// together however wrong the expected durations were. done sees each batch
// as it ends, one at a time.
func (r *runner) pool(ctx context.Context, batches []batch, procs int, done func(*ran)) {
	var (
		mu   sync.Mutex
		next int
		wg   sync.WaitGroup
	)
	for range procs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				if next >= len(batches) || ctx.Err() != nil {
					mu.Unlock()
					return
				}
				b := batches[next]
				next++
				mu.Unlock()
				res := r.run(ctx, b)
				mu.Lock()
				done(res)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
}

// keeper is the test binary run once for the whole pool with an
// environment variable set, for a package whose tests share something
// worth making once and keeping until the last of them has run (binaries
// the tests build, say). The binary's TestMain sees the variable, makes
// what it keeps, says it is ready with a line on its standard output, and
// ends when its standard input closes. One that can't make it says why on
// its standard error and ends without the line.
type keeper struct {
	cmd   *exec.Cmd
	stdin io.Closer
	// said is closed once its standard output has been read to the end.
	said chan struct{}
	// rest is its standard output after the first line, and errs its
	// standard error.
	rest, errs bytes.Buffer
}

// keep starts the keeper and waits until it is ready, so no test starts
// before what it shares is there, and what making it cost is no test's.
// It returns the keeper's line.
func (r *runner) keep(ctx context.Context, variable string) (*keeper, string, error) {
	k := &keeper{cmd: exec.Command(r.bin), said: make(chan struct{})}
	k.cmd.Dir, k.cmd.Env = r.dir, append(append([]string(nil), r.env...), variable+"=1")
	k.cmd.Stderr = &k.errs
	stdin, err := k.cmd.StdinPipe()
	if err != nil {
		return nil, "", err
	}
	k.stdin = stdin
	stdout, err := k.cmd.StdoutPipe()
	if err != nil {
		return nil, "", err
	}
	if err = k.cmd.Start(); err != nil {
		return nil, "", err
	}
	first := make(chan string, 1)
	go func() {
		defer close(k.said)
		lines := bufio.NewReader(stdout)
		line, err := lines.ReadString('\n')
		first <- line
		if err == nil {
			_, _ = io.Copy(&k.rest, lines)
		}
	}()
	select {
	case line := <-first:
		if !strings.HasSuffix(line, "\n") {
			err := k.release()
			if err == nil {
				err = errors.New("it ended before it said it was ready")
			}
			return nil, "", err
		}
		return k, strings.TrimSpace(line), nil
	case <-ctx.Done():
		_ = k.cmd.Process.Kill()
		_ = k.release()
		return nil, "", ctx.Err()
	}
}

// release ends the keeper and reports how it went.
func (k *keeper) release() error {
	_ = k.stdin.Close()
	// Its output ends when it does, and Wait must not close it first.
	<-k.said
	if err := k.cmd.Wait(); err != nil {
		return fmt.Errorf("%w\n%s", err, bytes.TrimSpace(append(k.errs.Bytes(), k.rest.Bytes()...)))
	}
	return nil
}

// list is the tests the binary holds that go test would run: tests, fuzz
// targets' seeds and examples, not benchmarks.
func (r *runner) list(ctx context.Context) ([]string, error) {
	cmd := exec.CommandContext(ctx, r.bin, "-test.list", ".*")
	cmd.Dir, cmd.Env = r.dir, r.env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("listing the tests: %w\n%s", err, bytes.TrimSpace(stderr.Bytes()))
	}
	var tests []string
	for _, line := range strings.Split(string(out), "\n") {
		for _, kind := range []string{"Test", "Fuzz", "Example"} {
			if strings.HasPrefix(line, kind) {
				tests = append(tests, line)
				break
			}
		}
	}
	return tests, nil
}

// exitText says how a process ended, for a batch that failed.
func exitText(err error) string {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.String()
	}
	return err.Error()
}
