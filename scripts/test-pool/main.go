// Command test-pool runs one package's tests in a pool of processes.
//
// go test runs a package's tests one after another in one process unless
// they call t.Parallel, and tests that start daemons, set the environment
// or change the working directory can't. This builds the package's test
// binary once and runs its top-level tests in several processes at a time,
// each process taking the next batch of tests from one queue, longest first,
// as soon as it is free. The processes finish together whatever the tests
// turn out to cost, so nothing has to keep a plan of who runs what.
//
// A run can take one slice of the package (-slice 2/5), so several machines
// share it out: every machine computes the same slices from the same
// checkout, and each test is in exactly one. The slices are evened by the
// processor time each test is expected to cost, from the package's
// testdata/durations.txt (-durations), which -record rewrites from a run.
// A test the file doesn't list counts as a second, so a stale file makes
// the slices uneven and never loses a test.
//
// Usage:
//
//	go run ./scripts/test-pool [flags] package
//
// See the flags' own descriptions (-h).
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type options struct {
	pkg       string
	procs     int
	slice     string
	durations string
	record    string
	alone     string
	only      string
	skip      string
	keeper    string
	race      bool
	tags      string
	timeout   time.Duration
	goBin     string
}

func main() {
	var o options
	flag.IntVar(&o.procs, "procs", runtime.GOMAXPROCS(0), "test processes to run at a time")
	flag.StringVar(&o.slice, "slice", "1/1", "the slice of the package's tests to run, as i/n: the i-th of n")
	flag.StringVar(&o.durations, "durations", "", "the file of expected processor seconds per test (default: testdata/durations.txt in the package)")
	flag.StringVar(&o.record, "record", "", "write the processor seconds this run measured to this file; needs the whole package (-slice 1/1)")
	flag.StringVar(&o.alone, "alone", "", "a regular expression for tests that time what they do: they run after the pool, with nothing beside them, in the run that takes slice 1")
	flag.StringVar(&o.only, "run", "", "a regular expression for the top-level tests this run is about: the rest of the package is as if it weren't there, for -slice, -skip, -alone and -record alike")
	flag.StringVar(&o.skip, "skip", "", "a regular expression for tests this run leaves out, because another check runs them")
	flag.StringVar(&o.keeper, "keeper", "", "an environment variable that makes the test binary keep what its tests share: it is run with the variable set before any test, prints a line when what it keeps is ready, and ends when its standard input closes")
	flag.BoolVar(&o.race, "race", false, "build with the race detector")
	flag.StringVar(&o.tags, "tags", "", "build tags")
	flag.DurationVar(&o.timeout, "timeout", 20*time.Minute, "each process's -test.timeout")
	flag.StringVar(&o.goBin, "go", "go", "the go command")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "usage: test-pool [flags] package\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 1 {
		flag.Usage()
		os.Exit(2)
	}
	o.pkg = flag.Arg(0)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code, err := run(ctx, o, os.Stdout)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "test-pool:", err)
		if code == 0 {
			code = 2
		}
	}
	os.Exit(code)
}

// parseSlice reads i/n.
func parseSlice(s string) (i, n int, err error) {
	a, b, ok := strings.Cut(s, "/")
	if ok {
		i, err = strconv.Atoi(a)
		if err == nil {
			n, err = strconv.Atoi(b)
		}
	}
	if !ok || err != nil || n < 1 || i < 1 || i > n {
		return 0, 0, fmt.Errorf("slice %q is not i/n with i between 1 and n", s)
	}
	return i, n, nil
}

// run is the whole command: the exit code, and an error when it could not
// run the tests at all.
func run(ctx context.Context, o options, w io.Writer) (int, error) {
	slice, slices, err := parseSlice(o.slice)
	if err != nil {
		return 2, err
	}
	if o.procs < 1 {
		return 2, errors.New("-procs must be at least 1")
	}
	if o.record != "" && slices != 1 {
		return 2, errors.New("-record needs the whole package: a slice would drop the other slices' tests from the file")
	}
	var alone, only, skip *regexp.Regexp
	if o.alone != "" {
		if alone, err = regexp.Compile(o.alone); err != nil {
			return 2, fmt.Errorf("-alone: %w", err)
		}
	}
	if o.only != "" {
		if only, err = regexp.Compile(o.only); err != nil {
			return 2, fmt.Errorf("-run: %w", err)
		}
	}
	if o.skip != "" {
		if skip, err = regexp.Compile(o.skip); err != nil {
			return 2, fmt.Errorf("-skip: %w", err)
		}
	}
	dir, err := packageDir(ctx, o)
	if err != nil {
		return 2, err
	}
	if o.durations == "" {
		o.durations = filepath.Join(dir, "testdata", "durations.txt")
	}
	known, err := readDurations(o.durations)
	if err != nil {
		return 2, err
	}
	work, err := os.MkdirTemp("", "oc-test-pool-")
	if err != nil {
		return 2, err
	}
	defer os.RemoveAll(work)

	began := time.Now()
	r := &runner{bin: filepath.Join(work, "pkg.test"), dir: dir, env: environment(os.Environ(), o.race), timeout: o.timeout, now: time.Now}
	if err = build(ctx, o, r.bin); err != nil {
		return 2, err
	}
	built := time.Since(began)
	all, err := r.list(ctx)
	if err != nil {
		return 2, err
	}
	// -run comes first: what it doesn't keep is no part of this run, so it
	// is not counted as left out and can't be a test that runs alone.
	var pooled, apart []string
	matched, skipped := 0, 0
	for _, test := range all {
		if only != nil && !only.MatchString(test) {
			continue
		}
		matched++
		switch {
		case skip != nil && skip.MatchString(test):
			skipped++
		case alone != nil && alone.MatchString(test):
			apart = append(apart, test)
		default:
			pooled = append(pooled, test)
		}
	}
	if only != nil && matched == 0 {
		// A pattern that matches nothing is a mistake in the command, not a
		// run that passed.
		return 2, fmt.Errorf("none of %s's %d tests matches -run %s", o.pkg, len(all), o.only)
	}
	if len(pooled) == 0 {
		return 2, fmt.Errorf("%s has no tests to run", o.pkg)
	}
	mine := share(pooled, known, slices)[slice-1]
	if slice != 1 {
		apart = nil
	}
	expect := total(mine, known)
	queue := batches(mine, known, batchTarget(expect, o.procs))
	what := o.pkg
	if slices > 1 {
		what = fmt.Sprintf("%s slice %d/%d", o.pkg, slice, slices)
	}
	fmt.Fprintf(w, "--- %s: %d of %d tests in %d batches over %d processes (test binary built in %s)\n", what, len(mine), len(pooled), len(queue), o.procs, built.Round(time.Second))
	if only != nil {
		fmt.Fprintf(w, "--- %s: %d of the package's %d tests match -run %s\n", what, matched, len(all), o.only)
	}
	if skipped > 0 {
		fmt.Fprintf(w, "--- %s: %d tests left out (-skip %s)\n", what, skipped, o.skip)
	}

	var kept *keeper
	if o.keeper != "" {
		readying := time.Now()
		var said string
		if kept, said, err = r.keep(ctx, o.keeper); err != nil {
			return 2, fmt.Errorf("keeping what the tests share (%s=1): %w", o.keeper, err)
		}
		fmt.Fprintf(w, "--- %s: %s (%s=1, ready after %s)\n", what, said, o.keeper, time.Since(readying).Round(time.Second))
	}
	rep := &report{w: w, known: known, whole: slices == 1, measured: durations{}, walls: durations{}}
	started := time.Now()
	r.pool(ctx, queue, o.procs, rep.add)
	pooledFor := time.Since(started)
	if len(apart) > 0 && ctx.Err() == nil {
		// One process, after every other has gone, and all of its output:
		// these tests print what they measured.
		res := r.run(ctx, batch{tests: apart, alone: true})
		rep.add(res)
		fmt.Fprintf(w, "--- %s: %d tests on their own\n", what, len(apart))
		for _, t := range res.tests {
			if t.status != "FAIL" && t.status != "" {
				_, _ = w.Write(t.output.Bytes())
			}
		}
	}
	if kept != nil {
		if err := kept.release(); err != nil {
			rep.failures++
			fmt.Fprintf(w, "--- %s: FAILED keeping what the tests share (%s=1): %v\n", what, o.keeper, err)
		}
	}
	if ctx.Err() != nil {
		return 1, errors.New("interrupted")
	}
	rep.summary(what, expect, pooledFor, o.procs)
	if o.record != "" && rep.failures == 0 {
		for _, test := range apart {
			delete(rep.measured, test)
		}
		if err := writeDurations(o.record, durationsHeader, rep.measured); err != nil {
			return 2, err
		}
		fmt.Fprintf(w, "--- wrote %d tests' durations to %s\n", len(rep.measured), o.record)
	}
	if rep.failures > 0 {
		return 1, nil
	}
	return 0, nil
}

const durationsHeader = `# Processor seconds each top-level test cost in one run: user and system
# time of the test process and of the processes it started, shared among a
# process's tests by how long each ran (scripts/test-pool -record).
# test-pool evens its slices and orders its queue by these; a test that
# isn't listed counts as one second. Nothing has to keep this current: a
# stale file only makes the slices uneven, and a run of the whole package
# says when it has drifted.
`

// packageDir is the package's directory, where go test runs its tests.
func packageDir(ctx context.Context, o options) (string, error) {
	args := []string{"list", "-f", "{{.Dir}}"}
	if o.tags != "" {
		args = append(args, "-tags", o.tags)
	}
	cmd := exec.CommandContext(ctx, o.goBin, append(args, o.pkg)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("go list %s: %w\n%s", o.pkg, err, bytes.TrimSpace(stderr.Bytes()))
	}
	dirs := strings.Fields(string(out))
	if len(dirs) != 1 {
		return "", fmt.Errorf("%s names %d packages; test-pool runs one", o.pkg, len(dirs))
	}
	return dirs[0], nil
}

// build compiles the package's test binary.
func build(ctx context.Context, o options, bin string) error {
	args := []string{"test", "-c", "-o", bin}
	if o.race {
		args = append(args, "-race")
	}
	if o.tags != "" {
		args = append(args, "-tags", o.tags)
	}
	cmd := exec.CommandContext(ctx, o.goBin, append(args, o.pkg)...)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("building %s's tests: %w", o.pkg, err)
	}
	if _, err := os.Stat(bin); err != nil {
		return fmt.Errorf("%s has no test files", o.pkg)
	}
	return nil
}

// raceExitMillis is how long a race-built test process waits at exit for
// late race reports (GORACE atexit_sleep_ms) unless the environment says.
// The race runtime's default is a second, which each of the pool's
// processes would pay in turn. A report is printed by the goroutine that
// finds the race, so a short wait still lets one finish.
const raceExitMillis = 50

// environment is the test processes' environment: this one's, with the
// race runtime's exit shortened in a race build that doesn't set it.
func environment(environ []string, race bool) []string {
	out := append([]string(nil), environ...)
	if !race {
		return out
	}
	gorace := ""
	for _, kv := range out {
		if v, ok := strings.CutPrefix(kv, "GORACE="); ok {
			gorace = v
		}
	}
	if strings.Contains(gorace, "atexit_sleep_ms=") {
		return out
	}
	return append(out, "GORACE="+strings.TrimSpace(gorace+" atexit_sleep_ms="+strconv.Itoa(raceExitMillis)))
}

// report prints what failed as it happens and sums the run up.
type report struct {
	w     io.Writer
	known durations
	// whole is set for a run of the whole package, which is the kind that
	// records a durations file.
	whole bool
	// measured is what each test cost, and walls how long it took.
	measured durations
	walls    durations
	// off are the processes whose time the durations file had wrong.
	off      []turn
	failures int
	batches  int
}

// turn is one process's turn as the durations file is held against it.
type turn struct {
	tests       []string
	got, expect float64
}

// String names the turn by its first test.
func (t turn) String() string {
	name := t.tests[0]
	if n := len(t.tests) - 1; n > 0 {
		name = fmt.Sprintf("%s and %d run with it", name, n)
	}
	return fmt.Sprintf("%s %.1fs (expected %.1fs)", name, t.got, t.expect)
}

// judge holds the durations file against one process's turn. What is
// compared is what was measured, a whole process's time, and not a test's
// share of it, which is only an estimate. And only a run of the whole
// package is compared, since that is what recorded the file: what tests
// share and the first to want it builds falls to a different test in each
// slice, so a slice would call a current file stale on every run.
func (p *report) judge(r *ran) {
	if !p.whole || !p.known.filed() || r.alone || r.failed() || len(r.tests) != len(r.batch.tests) {
		return
	}
	if got := r.cpu.Seconds(); drift(got, r.expect) {
		p.off = append(p.off, turn{tests: r.batch.tests, got: got, expect: r.expect})
	}
}

// add takes one finished batch: its tests' measured durations, and the
// output of what failed.
func (p *report) add(r *ran) {
	p.batches++
	for name, cost := range r.costs() {
		p.measured[name] = cost
	}
	for _, t := range r.tests {
		p.walls[t.name] = t.wall.Seconds()
	}
	p.judge(r)
	if !r.failed() {
		return
	}
	p.failures++
	shown := false
	for _, t := range r.tests {
		switch t.status {
		case "FAIL":
			fmt.Fprintf(p.w, "--- FAIL %s (%.1fs)\n", t.name, t.wall.Seconds())
		case "":
			fmt.Fprintf(p.w, "--- FAIL %s: the process ended before the test did (%s, after %.1fs)\n", t.name, exitText(r.err), t.wall.Seconds())
		default:
			continue
		}
		_, _ = p.w.Write(t.output.Bytes())
		shown = true
	}
	ranAll := map[string]bool{}
	for _, t := range r.tests {
		ranAll[t.name] = true
	}
	var never []string
	for _, test := range r.batch.tests {
		if !ranAll[test] {
			never = append(never, test)
		}
	}
	if len(never) > 0 && r.err != nil {
		fmt.Fprintf(p.w, "--- FAIL: %d tests in the same process never ran: %s\n", len(never), strings.Join(never, " "))
	}
	if !shown {
		// Every test passed and the process still failed: a race found
		// outside a test, or TestMain's own cleanup.
		fmt.Fprintf(p.w, "--- FAIL: the process running %s ended badly (%s)\n", strings.Join(r.batch.tests, " "), exitText(r.err))
		_, _ = p.w.Write(r.stray)
		if n := len(r.tests); n > 0 {
			_, _ = p.w.Write(r.tests[n-1].output.Bytes())
		}
	}
	if r.leftOpen {
		fmt.Fprintf(p.w, "--- a process these tests left running kept their output open: %s\n", strings.Join(r.batch.tests, " "))
	}
}

// slowestNamed is how many of a run's slowest tests its summary names. In a
// quarter of the integration package that reaches down to tests of a few
// seconds, so whether a test has stayed quick can be read from CI's logs: one
// that isn't named took less than the last that is.
const slowestNamed = 15

// summary is the run's last lines: how long it took and what it cost, the
// slowest tests and, for a package with a durations file, what the file
// expected the run to cost and the processes whose time it had wrong enough
// to matter (see judge). A package without one has nothing to hold the run
// against: every test only counted as a second, and there is no file to
// rewrite.
func (p *report) summary(what string, expect float64, wall time.Duration, procs int) {
	verdict := "ok"
	if p.failures > 0 {
		verdict = "FAILED"
	}
	measured := 0.0
	for _, s := range p.measured {
		measured += s
	}
	expected := ""
	if p.known.filed() {
		expected = fmt.Sprintf(" (%.0fs expected)", expect)
	}
	fmt.Fprintf(p.w, "--- %s: %s in %s: %d tests in %d processes' turns, %d at a time, used %.0fs of processor time%s\n", what, verdict, wall.Round(time.Second), len(p.measured), p.batches, procs, measured, expected)
	var slowest []string
	for _, name := range byCost(p.walls)[:min(slowestNamed, len(p.walls))] {
		slowest = append(slowest, fmt.Sprintf("%s %.1fs", name, p.walls[name]))
	}
	fmt.Fprintf(p.w, "    slowest: %s\n", strings.Join(slowest, ", "))
	if len(p.off) == 0 {
		return
	}
	// The furthest off first, whichever process finished first.
	sort.Slice(p.off, func(i, j int) bool {
		a, b := p.off[i], p.off[j]
		if da, db := math.Abs(a.got-a.expect), math.Abs(b.got-b.expect); da != db {
			return da > db
		}
		return a.tests[0] < b.tests[0]
	})
	var drifted []string
	for _, t := range p.off[:min(8, len(p.off))] {
		drifted = append(drifted, t.String())
	}
	fmt.Fprintf(p.w, "    the durations file is off for %d of the %d processes' time, which makes slices uneven; rewrite it with -record: %s\n", len(p.off), p.batches, strings.Join(drifted, ", "))
}

// byCost is d's tests, the costliest first.
func byCost(d durations) []string {
	names := make([]string, 0, len(d))
	for name := range d {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		if d[names[i]] != d[names[j]] {
			return d[names[i]] > d[names[j]]
		}
		return names[i] < names[j]
	})
	return names
}

// drift reports whether a process cost so much more or less than expected
// that the plan made from the expectation is off by seconds.
func drift(got, want float64) bool {
	return math.Abs(got-want) >= 5 && (got > 2*want || want > 2*got)
}
