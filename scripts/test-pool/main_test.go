package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// suite is a package's worth of test names with a few slow ones, as a
// durations file would have them.
func suite() ([]string, durations) {
	var tests []string
	known := durations{}
	for i := range 200 {
		name := fmt.Sprintf("Test%03d", i)
		tests = append(tests, name)
		switch {
		case i%40 == 0:
			known[name] = 30 + float64(i%7)
		case i%9 == 0:
			known[name] = 4
		case i%2 == 0:
			known[name] = 0.05
		}
		// The rest aren't in the file.
	}
	return tests, known
}

func sorted(tests []string) []string {
	out := append([]string(nil), tests...)
	sort.Strings(out)
	return out
}

// Every runner computes its slice alone, so together the slices must hold
// each test exactly once, whatever the durations file says: one that is
// stale, empty or about other tests only makes them uneven.
func TestShareGivesEveryTestToExactlyOneSlice(t *testing.T) {
	tests, known := suite()
	stale := durations{"TestGone": 90, "Test003": 500}
	for name, d := range map[string]durations{"current": known, "empty": {}, "stale": stale} {
		for n := 1; n <= 9; n++ {
			var got []string
			for _, slice := range share(tests, d, n) {
				got = append(got, slice...)
			}
			if !reflect.DeepEqual(sorted(got), sorted(tests)) {
				t.Fatalf("%s durations, %d slices: %d tests shared out of %d", name, n, len(got), len(tests))
			}
		}
	}
}

// The plan can't depend on the order the binary lists its tests in.
func TestShareIsTheSameOnEveryRunner(t *testing.T) {
	tests, known := suite()
	backwards := append([]string(nil), tests...)
	sort.Sort(sort.Reverse(sort.StringSlice(backwards)))
	if !reflect.DeepEqual(share(tests, known, 5), share(backwards, known, 5)) {
		t.Fatal("two orders of the same tests gave different slices")
	}
}

// With durations that hold, no slice is a whole slow test heavier than
// another.
func TestShareEvensTheSlices(t *testing.T) {
	tests, known := suite()
	for n := 2; n <= 6; n++ {
		least, most := 1e9, 0.0
		for _, slice := range share(tests, known, n) {
			sum := total(slice, known)
			least, most = min(least, sum), max(most, sum)
		}
		if most-least > 36 {
			t.Fatalf("%d slices: the heaviest is %.0fs and the lightest %.0fs", n, most, least)
		}
	}
}

func TestBatchesHoldEveryTestOnceLongestFirst(t *testing.T) {
	tests, known := suite()
	const target = 6.0
	queue := batches(tests, known, target)
	var got []string
	for i, b := range queue {
		got = append(got, b.tests...)
		if i > 0 && b.expect > queue[i-1].expect {
			t.Fatalf("batch %d (%.1fs) comes after a shorter one (%.1fs)", i, b.expect, queue[i-1].expect)
		}
		if sum := total(b.tests, known); sum != b.expect {
			t.Fatalf("batch %d expects %.2fs for tests that add up to %.2fs", i, b.expect, sum)
		}
		if len(b.tests) > 1 && b.expect > target {
			t.Fatalf("a packed batch expects %.1fs, over the %.0fs target: %v", b.expect, target, b.tests)
		}
		if len(b.tests) > 1 {
			for _, test := range b.tests {
				if known.of(test) >= target {
					t.Fatalf("%s is expected to take %.0fs and shares a process", test, known.of(test))
				}
			}
		}
	}
	if !reflect.DeepEqual(sorted(got), sorted(tests)) {
		t.Fatalf("%d tests batched out of %d", len(got), len(tests))
	}
}

func TestBatchTargetIsAFractionOfAProcessesShare(t *testing.T) {
	for _, c := range []struct {
		total float64
		procs int
		want  float64
	}{{10, 4, 2}, {160, 4, 5}, {900, 3, 10}} {
		if got := batchTarget(c.total, c.procs); got != c.want {
			t.Errorf("batchTarget(%v, %d) = %v, want %v", c.total, c.procs, got, c.want)
		}
	}
}

func TestDurationsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "durations.txt")
	want := durations{"TestB": 12.34, "TestA": 0, "ExampleC": 0.5}
	if err := writeDurations(path, durationsHeader, want); err != nil {
		t.Fatal(err)
	}
	got, err := readDurations(path)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("read back %v, %v", got, err)
	}
	raw, _ := os.ReadFile(path)
	if !strings.HasSuffix(string(raw), "ExampleC 0.50\nTestA 0.00\nTestB 12.34\n") {
		t.Fatalf("not in name order:\n%s", raw)
	}
	if got.of("TestNew") != unknownSeconds {
		t.Fatalf("a test the file doesn't list costs %v", got.of("TestNew"))
	}
	// No file is not the same as a file that lists nothing: a run only
	// holds what it measured against a file that is there.
	if d, err := readDurations(filepath.Join(t.TempDir(), "absent.txt")); err != nil || len(d) != 0 || d.filed() || d.of("TestNew") != unknownSeconds {
		t.Fatalf("no file: %v, %v", d, err)
	}
	if err := os.WriteFile(path, []byte(durationsHeader), 0o644); err != nil {
		t.Fatal(err)
	}
	if d, err := readDurations(path); err != nil || len(d) != 0 || !d.filed() {
		t.Fatalf("a file that lists no test: %v, filed %v, %v", d, d.filed(), err)
	}
	if !got.filed() {
		t.Fatal("a file that was read is not one")
	}
	for _, bad := range []string{"TestA\n", "TestA fast\n", "TestA -1\n", "TestA 1 2\n"} {
		if err := os.WriteFile(path, []byte(bad), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := readDurations(path); err == nil {
			t.Errorf("%q was read as a durations file", bad)
		}
	}
}

func TestParseSlice(t *testing.T) {
	if i, n, err := parseSlice("2/5"); err != nil || i != 2 || n != 5 {
		t.Fatalf("2/5: %d %d %v", i, n, err)
	}
	for _, bad := range []string{"", "2", "0/5", "6/5", "a/b", "1/0", "-1/3"} {
		if _, _, err := parseSlice(bad); err == nil {
			t.Errorf("%q was taken as a slice", bad)
		}
	}
}

func TestEnvironmentShortensARaceBuildsExit(t *testing.T) {
	last := func(environ []string) string {
		v := ""
		for _, kv := range environ {
			if s, ok := strings.CutPrefix(kv, "GORACE="); ok {
				v = s
			}
		}
		return v
	}
	if got := last(environment([]string{"PATH=/bin"}, true)); got != "atexit_sleep_ms=50" {
		t.Errorf("unset: GORACE=%q", got)
	}
	if got := last(environment([]string{"GORACE=halt_on_error=1"}, true)); got != "halt_on_error=1 atexit_sleep_ms=50" {
		t.Errorf("other options: GORACE=%q", got)
	}
	if got := last(environment([]string{"GORACE=atexit_sleep_ms=900"}, true)); got != "atexit_sleep_ms=900" {
		t.Errorf("already set: GORACE=%q", got)
	}
	if got := last(environment([]string{"PATH=/bin"}, false)); got != "" {
		t.Errorf("no race detector: GORACE=%q", got)
	}
}

// A test's time is from its start to its result, which is where its
// parallel subtests and cleanups end, not the duration the result prints.
func TestStreamTimesAndKeepsEachTopLevelTest(t *testing.T) {
	at := time.Unix(1000, 0)
	var s stream
	feed := func(after time.Duration, line string) {
		at = at.Add(after)
		s.line(at, []byte(line))
	}
	feed(0, "starting up\n")
	feed(0, "\x16=== RUN   TestA\n")
	feed(0, "\x16=== RUN   TestA/sub\n")
	feed(0, "\x16=== PAUSE TestA/sub\n")
	feed(time.Second, "\x16=== CONT  TestA/sub\n")
	feed(2*time.Second, "    a_test.go:9: said by the subtest\n")
	feed(0, "\x16--- PASS: TestA (0.00s)\n")
	feed(0, "\x16    --- PASS: TestA/sub (2.00s)\n")
	feed(0, "\x16=== RUN   TestB\n")
	feed(time.Second, "output without a newline\x16--- FAIL: TestB (1.00s)\n")
	feed(0, "\x16=== RUN   TestC\n")
	feed(4*time.Second, "panic: test timed out\n")
	s.end(at.Add(time.Second))

	// The verdict on the whole process is no test's output.
	var whole stream
	for _, line := range []string{"\x16=== RUN   TestA\n", "said by TestA\n", "\x16--- PASS: TestA (0.00s)\n", "\x16=== NAME  \n", "PASS\n"} {
		whole.line(at, []byte(line))
	}
	if out := whole.tests[0].output.String(); !strings.Contains(out, "said by TestA") || strings.Contains(out, "NAME") || strings.HasSuffix(out, "PASS\n") {
		t.Errorf("TestA's output with the process's verdict: %q", out)
	}
	if whole.stray.String() != "PASS\n" {
		t.Errorf("the process's verdict: %q", whole.stray.String())
	}

	if len(s.tests) != 3 {
		t.Fatalf("%d tests", len(s.tests))
	}
	a, b, c := s.tests[0], s.tests[1], s.tests[2]
	if a.name != "TestA" || a.status != "PASS" || a.wall != 3*time.Second {
		t.Errorf("TestA: %s %s", a.status, a.wall)
	}
	if out := a.output.String(); !strings.Contains(out, "said by the subtest") || !strings.Contains(out, "--- PASS: TestA/sub") || strings.ContainsRune(out, frameMark) {
		t.Errorf("TestA's output: %q", out)
	}
	if b.status != "FAIL" || b.wall != time.Second || !strings.Contains(b.output.String(), "output without a newline--- FAIL: TestB") {
		t.Errorf("TestB: %s %s %q", b.status, b.wall, b.output.String())
	}
	if c.status != "" || c.wall != 5*time.Second || !strings.Contains(c.output.String(), "test timed out") {
		t.Errorf("TestC, which never reported: %q %s %q", c.status, c.wall, c.output.String())
	}
	if s.stray.String() != "starting up\n" {
		t.Errorf("outside any test: %q", s.stray.String())
	}
}

func TestDriftNeedsSecondsAndAFactor(t *testing.T) {
	for _, c := range []struct {
		got, want float64
		drifted   bool
	}{{14, 1, true}, {1, 14, true}, {5, 1, false}, {30, 24, false}, {0.2, 1, false}} {
		if drift(c.got, c.want) != c.drifted {
			t.Errorf("drift(%v, %v) = %v", c.got, c.want, !c.drifted)
		}
	}
}

// A run says what the durations file expected it to cost, and that the
// file is off, only for a package that has one. With none every test only
// counted as a second, so there is nothing to compare with or to rewrite.
//
// The file is held against what a run measures, a process's whole time, by
// a run like the one that recorded it, of the whole package. A slice says
// what the file expected and judges nothing: what its tests share falls to
// other tests than in a whole run. The tests that run alone are in no file,
// and a process that failed measured nothing worth keeping.
func TestSummaryJudgesADurationsFileOnlyWhenThereIsOne(t *testing.T) {
	passed := func(names ...string) []*tested {
		var out []*tested
		for _, name := range names {
			out = append(out, &tested{name: name, status: "PASS", wall: time.Second})
		}
		return out
	}
	turns := func() []*ran {
		return []*ran{
			// On its own and three times its figure.
			{batch: batch{tests: []string{"TestSlow"}, expect: 3}, tests: passed("TestSlow"), cpu: 9 * time.Second},
			// Three together that cost what one of them was expected to.
			{batch: batch{tests: []string{"TestA", "TestB", "TestC"}, expect: 3}, tests: passed("TestA", "TestB", "TestC"), cpu: 21 * time.Second},
			// As expected, to the second.
			{batch: batch{tests: []string{"TestQuick", "TestD"}, expect: 2}, tests: passed("TestQuick", "TestD"), cpu: 2 * time.Second},
			// Off by a lot, and in no file.
			{batch: batch{tests: []string{"TestTimesItself"}, alone: true}, tests: passed("TestTimesItself"), cpu: 40 * time.Second},
		}
	}
	const off = "the durations file is off for 2 of the 4 processes' time, which makes slices uneven; rewrite it with -record: TestA and 2 run with it 21.0s (expected 3.0s), TestSlow 9.0s (expected 3.0s)\n"
	for name, c := range map[string]struct {
		known    durations
		whole    bool
		expected bool
		off      string
	}{
		"no file":                    {nil, true, false, ""},
		"a file that lists no test":  {durations{}, true, true, off},
		"a stale file":               {durations{"TestSlow": 3}, true, true, off},
		"a stale file, one slice":    {durations{"TestSlow": 3}, false, true, ""},
		"no file, one slice of none": {nil, false, false, ""},
	} {
		var out bytes.Buffer
		p := &report{w: &out, known: c.known, whole: c.whole, measured: durations{}, walls: durations{}}
		for _, r := range turns() {
			p.add(r)
		}
		p.summary("./pkg", 8, 5*time.Second, 2)
		got := out.String()
		if !strings.Contains(got, "--- ./pkg: ok in 5s: 7 tests in 4 processes' turns, 2 at a time, used 72s of processor time") || !strings.Contains(got, "    slowest: ") {
			t.Errorf("%s: the run's own figures are missing:\n%s", name, got)
		}
		if expected := strings.Contains(got, "used 72s of processor time (8s expected)\n"); expected != c.expected {
			t.Errorf("%s: says what was expected: %v\n%s", name, expected, got)
		}
		if said := strings.Contains(got, "the durations file"); said != (c.off != "") || !strings.Contains(got, c.off) {
			t.Errorf("%s: of the file being off, want %q:\n%s", name, c.off, got)
		}
	}

	// A process that failed or died part way is not held against the file.
	var out bytes.Buffer
	p := &report{w: &out, known: durations{}, whole: true, measured: durations{}, walls: durations{}}
	died := &ran{batch: batch{tests: []string{"TestA", "TestB"}, expect: 2}, tests: passed("TestA"), cpu: 30 * time.Second, err: errors.New("exit status 2")}
	failed := &ran{batch: batch{tests: []string{"TestC"}, expect: 1}, tests: []*tested{{name: "TestC", status: "FAIL"}}, cpu: 30 * time.Second, err: errors.New("exit status 1")}
	p.add(died)
	p.add(failed)
	p.summary("./pkg", 3, time.Second, 2)
	if got := out.String(); strings.Contains(got, "the durations file") || !strings.Contains(got, ": FAILED in ") {
		t.Errorf("after two processes that failed:\n%s", got)
	}
}

// A run names its slowest tests, the slowest first, and no more than its limit.
func TestARunNamesItsSlowestTests(t *testing.T) {
	var out bytes.Buffer
	p := &report{w: &out, measured: durations{}, walls: durations{}}
	var want []string
	for i := range slowestNamed + 1 {
		name := fmt.Sprintf("Test%02d", i)
		p.walls[name] = float64(100 - i)
		if i < slowestNamed {
			want = append(want, fmt.Sprintf("%s %d.0s", name, 100-i))
		}
	}
	p.summary("./pkg", 0, time.Second, 1)
	if line := "    slowest: " + strings.Join(want, ", ") + "\n"; !strings.Contains(out.String(), line) {
		t.Errorf("the summary doesn't name exactly the slowest %d in order:\n%s", slowestNamed, out.String())
	}
}

// The same through the command: a file with a test's cost wrong is said to
// be off by a run of the whole package, a slice only says what the file
// expected, and a package without a file is told nothing about one.
func TestARunSaysTheDurationsFileIsOffOnlyWhenThereIsOne(t *testing.T) {
	path := filepath.Join(t.TempDir(), "durations.txt")
	if err := writeDurations(path, durationsHeader, durations{"TestOne": 30}); err != nil {
		t.Fatal(err)
	}
	code, out, _ := pool(t, options{durations: path, alone: "^TestAlone"})
	if code != 0 || !strings.Contains(out, "the durations file is off for 1 of the ") || !strings.Contains(out, "rewrite it with -record: TestOne 0.") || !strings.Contains(out, "s (expected 30.0s)\n") || !strings.Contains(out, "s expected)\n") {
		t.Fatalf("with a stale file: exit %d\n%s", code, out)
	}
	for i := 1; i <= 2; i++ {
		code, out, _ = pool(t, options{durations: path, slice: fmt.Sprintf("%d/2", i)})
		if code != 0 || strings.Contains(out, "durations file") || !strings.Contains(out, "s expected)\n") {
			t.Fatalf("slice %d with a stale file: exit %d\n%s", i, code, out)
		}
	}
	code, out, _ = pool(t, options{})
	if code != 0 || strings.Contains(out, "durations file") || strings.Contains(out, "expected") {
		t.Fatalf("with no file: exit %d\n%s", code, out)
	}
}

// sampleTests are what testdata/sample holds that go test would run.
var sampleTests = []string{"Example_note", "TestAloneMeasures", "TestDies", "TestFails", "TestFive", "TestFour", "TestOne", "TestSkips", "TestThree", "TestTwo", "TestWithSubtests"}

// pool runs the command over testdata/sample and returns its exit code, its
// output and the sample's own log: a line for each test a process ran.
func pool(t *testing.T, o options) (int, string, []string) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "log")
	t.Setenv("POOL_SAMPLE_LOG", log)
	o.pkg = "./testdata/sample"
	if o.procs == 0 {
		o.procs = 3
	}
	if o.slice == "" {
		o.slice = "1/1"
	}
	if o.durations == "" {
		o.durations = filepath.Join(t.TempDir(), "none.txt")
	}
	o.goBin, o.timeout = "go", time.Minute
	var out bytes.Buffer
	code, err := run(context.Background(), o, &out)
	if err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	raw, _ := os.ReadFile(log)
	return code, out.String(), strings.Split(strings.TrimSpace(string(raw)), "\n")
}

// ranBy is each test the log says ran, with the processes that ran it.
func ranBy(log []string) map[string][]string {
	out := map[string][]string{}
	for _, line := range log {
		pid, what, _ := strings.Cut(line, " ")
		out[what] = append(out[what], pid)
	}
	return out
}

func names(ran map[string][]string) []string {
	var out []string
	for name := range ran {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func TestPoolRunsEveryTestOnceOverSeveralProcesses(t *testing.T) {
	code, out, log := pool(t, options{})
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	ran := ranBy(log)
	if !reflect.DeepEqual(names(ran), sampleTests) {
		t.Fatalf("ran %v\nwant %v", names(ran), sampleTests)
	}
	pids := map[string]bool{}
	for name, by := range ran {
		if len(by) != 1 {
			t.Errorf("%s ran %d times", name, len(by))
		}
		pids[by[0]] = true
	}
	if len(pids) < 2 {
		t.Errorf("every test ran in one process:\n%s", out)
	}
	if !strings.Contains(out, ": ok in ") || strings.Contains(out, "FAIL") {
		t.Errorf("output:\n%s", out)
	}
}

// Runners that take a slice each cover the package between them, and only
// the one with slice 1 runs the tests that must run alone, last.
func TestSlicesCoverThePackageOnce(t *testing.T) {
	all := map[string]int{}
	for i := 1; i <= 3; i++ {
		code, out, log := pool(t, options{slice: fmt.Sprintf("%d/3", i), alone: "^TestAlone"})
		if code != 0 {
			t.Fatalf("slice %d: exit %d\n%s", i, code, out)
		}
		for name, by := range ranBy(log) {
			all[name] += len(by)
		}
		alone := strings.Contains(strings.Join(log, "\n"), "TestAloneMeasures")
		if alone != (i == 1) {
			t.Errorf("slice %d ran the test that runs alone: %v", i, alone)
		}
		if i == 1 {
			if last := log[len(log)-1]; !strings.HasSuffix(last, " TestAloneMeasures") {
				t.Errorf("the test that runs alone wasn't last: %v", log)
			}
			if !strings.Contains(out, "measured: 42") {
				t.Errorf("what it measured isn't printed:\n%s", out)
			}
		}
	}
	for _, name := range sampleTests {
		if all[name] != 1 {
			t.Errorf("%s ran %d times over the three slices", name, all[name])
		}
	}
	if len(all) != len(sampleTests) {
		t.Errorf("ran %d tests, want %d", len(all), len(sampleTests))
	}
}

// The control: a failing test fails the run and its output is shown, and
// the tests beside it still run.
func TestAFailingTestFailsTheRunWithItsOutput(t *testing.T) {
	t.Setenv("POOL_SAMPLE_FAIL", "1")
	code, out, log := pool(t, options{})
	if code != 1 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	for _, want := range []string{"--- FAIL TestFails", "the reason it failed", "failed on purpose", ": FAILED in "} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "in subtest") {
		t.Errorf("a passing test's output is shown:\n%s", out)
	}
	if !reflect.DeepEqual(names(ranBy(log)), sampleTests) {
		t.Errorf("ran %v", names(ranBy(log)))
	}
}

// A process that dies takes the tests after it in its batch with it: the
// run fails and names the one that was running.
func TestAProcessThatDiesFailsTheRun(t *testing.T) {
	t.Setenv("POOL_SAMPLE_DIE", "1")
	code, out, _ := pool(t, options{})
	if code != 1 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	for _, want := range []string{"--- FAIL TestDies: the process ended before the test did (exit status 3", "about to die"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
}

func TestKeeperOutlivesTheTests(t *testing.T) {
	code, out, log := pool(t, options{keeper: "POOL_SAMPLE_KEEPER", alone: "^TestAlone"})
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	ran := ranBy(log)
	if len(ran["keeper"]) != 1 || !strings.HasSuffix(log[0], " keeper") || !strings.HasSuffix(log[len(log)-1], " keeper released") {
		t.Fatalf("the keeper wasn't there from before the first test until after the last: %v", log)
	}
	if !strings.Contains(out, "kept one thing") {
		t.Errorf("the run does not say what the keeper said:\n%s", out)
	}
	delete(ran, "keeper")
	delete(ran, "keeper released")
	if !reflect.DeepEqual(names(ran), sampleTests) {
		t.Errorf("ran %v", names(ran))
	}

	t.Setenv("POOL_SAMPLE_KEEPER_FAILS", "late")
	code, out, _ = pool(t, options{keeper: "POOL_SAMPLE_KEEPER"})
	if code != 1 || !strings.Contains(out, "the keeper could not keep it") {
		t.Fatalf("a keeper that failed: exit %d\n%s", code, out)
	}
}

// A keeper that can't make what it keeps stops the run before any test:
// each would only fail for want of it.
func TestAKeeperThatIsNeverReadyStopsTheRun(t *testing.T) {
	t.Setenv("POOL_SAMPLE_KEEPER_FAILS", "early")
	log := filepath.Join(t.TempDir(), "log")
	t.Setenv("POOL_SAMPLE_LOG", log)
	var out bytes.Buffer
	code, err := run(context.Background(), options{pkg: "./testdata/sample", procs: 2, slice: "1/1", durations: filepath.Join(t.TempDir(), "none.txt"), keeper: "POOL_SAMPLE_KEEPER", goBin: "go", timeout: time.Minute}, &out)
	if code != 2 || err == nil || !strings.Contains(err.Error(), "the keeper could not make it") {
		t.Fatalf("exit %d, %v\n%s", code, err, out.String())
	}
	raw, _ := os.ReadFile(log)
	if lines := strings.Fields(string(raw)); len(lines) != 2 || lines[1] != "keeper" {
		t.Fatalf("something ran beside the keeper: %q", raw)
	}
}

// -skip leaves tests out of the run altogether: the pool, the tests that
// run alone and the durations it records.
func TestSkipLeavesTestsOut(t *testing.T) {
	path := filepath.Join(t.TempDir(), "durations.txt")
	code, out, ran := pool(t, options{skip: "^(TestT|TestAlone)", alone: "^TestAlone", record: path})
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	var want []string
	for _, name := range sampleTests {
		if !strings.HasPrefix(name, "TestT") && name != "TestAloneMeasures" {
			want = append(want, name)
		}
	}
	if got := names(ranBy(ran)); !reflect.DeepEqual(got, want) {
		t.Fatalf("ran %v\nwant %v", got, want)
	}
	if !strings.Contains(out, "3 tests left out") {
		t.Fatalf("the run does not say what it left out:\n%s", out)
	}
	recorded, err := readDurations(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := recorded["TestTwo"]; ok || len(recorded) != len(want) {
		t.Fatalf("recorded %v", recorded)
	}
}

// -run keeps only the top-level tests that match, before anything else
// looks at them: a test it doesn't keep is not counted as left out by
// -skip, doesn't run alone and is not in the durations the run records.
func TestRunKeepsOnlyTheTestsThatMatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "durations.txt")
	code, out, log := pool(t, options{only: "^Test(T|Five|Alone)", skip: "^Test(Two|One)", alone: "^(TestAlone|TestFour)", record: path})
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	want := []string{"TestAloneMeasures", "TestFive", "TestThree"}
	if got := names(ranBy(log)); !reflect.DeepEqual(got, want) {
		t.Fatalf("ran %v\nwant %v", got, want)
	}
	if last := log[len(log)-1]; !strings.HasSuffix(last, " TestAloneMeasures") {
		t.Errorf("the test that runs alone wasn't last: %v", log)
	}
	for _, line := range []string{
		fmt.Sprintf("4 of the package's %d tests match -run ^Test(T|Five|Alone)", len(sampleTests)),
		"2 of 2 tests in ",
		"1 tests left out (-skip",
		"1 tests on their own",
	} {
		if !strings.Contains(out, line) {
			t.Errorf("no %q in:\n%s", line, out)
		}
	}
	recorded, err := readDurations(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, five := recorded["TestFive"]; !five || len(recorded) != 2 {
		t.Fatalf("recorded %v, want TestFive and TestThree", recorded)
	}

	// Slices are of what -run keeps: between them they run it once.
	all := map[string]int{}
	for i := 1; i <= 2; i++ {
		code, out, log := pool(t, options{only: "^TestT|^TestF", slice: fmt.Sprintf("%d/2", i)})
		if code != 0 {
			t.Fatalf("slice %d: exit %d\n%s", i, code, out)
		}
		for name, by := range ranBy(log) {
			all[name] += len(by)
		}
	}
	if want := map[string]int{"TestFails": 1, "TestFive": 1, "TestFour": 1, "TestThree": 1, "TestTwo": 1}; !reflect.DeepEqual(all, want) {
		t.Fatalf("two slices ran %v\nwant %v", all, want)
	}
}

// A -run that matches nothing stops the run: it is a mistake in the
// command, and a run of no tests would pass.
func TestRunThatMatchesNothingIsAnError(t *testing.T) {
	for only, want := range map[string]string{
		"^TestNoSuchThing": fmt.Sprintf("none of ./testdata/sample's %d tests matches -run ^TestNoSuchThing", len(sampleTests)),
		"TestOne(":         "-run: ",
	} {
		log := filepath.Join(t.TempDir(), "log")
		t.Setenv("POOL_SAMPLE_LOG", log)
		var out bytes.Buffer
		code, err := run(context.Background(), options{pkg: "./testdata/sample", procs: 2, slice: "1/1", durations: filepath.Join(t.TempDir(), "none.txt"), only: only, goBin: "go", timeout: time.Minute}, &out)
		if code != 2 || err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("-run %s: exit %d, %v\n%s", only, code, err, out.String())
		}
		if raw, _ := os.ReadFile(log); len(raw) != 0 {
			t.Errorf("-run %s: something ran: %q", only, raw)
		}
	}
}

// A process's processor time is its tests' by how long each ran.
func TestCostsShareAProcessesTimeByHowLongEachTestRan(t *testing.T) {
	r := &ran{cpu: 8 * time.Second, tests: []*tested{{name: "TestA", wall: 3 * time.Second}, {name: "TestB", wall: time.Second}, {name: "TestC"}}}
	if got, want := r.costs(), (durations{"TestA": 6, "TestB": 2, "TestC": 0}); !reflect.DeepEqual(got, want) {
		t.Errorf("costs %v, want %v", got, want)
	}
	// Tests too quick to time share it evenly.
	r = &ran{cpu: time.Second, tests: []*tested{{name: "TestA"}, {name: "TestB"}}}
	if got, want := r.costs(), (durations{"TestA": 0.5, "TestB": 0.5}); !reflect.DeepEqual(got, want) {
		t.Errorf("costs %v, want %v", got, want)
	}
}

func TestRecordWritesTheDurationsARunMeasured(t *testing.T) {
	path := filepath.Join(t.TempDir(), "durations.txt")
	code, out, _ := pool(t, options{record: path, alone: "^TestAlone"})
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	got, err := readDurations(path)
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, name := range sampleTests {
		if name != "TestAloneMeasures" {
			want = append(want, name)
		}
	}
	var listed []string
	for name := range got {
		listed = append(listed, name)
	}
	if !reflect.DeepEqual(sorted(listed), want) {
		t.Fatalf("recorded %v\nwant %v", sorted(listed), want)
	}
	// The file it wrote plans the next run.
	if code, out, _ = pool(t, options{durations: path}); code != 0 {
		t.Fatalf("with the recorded durations: exit %d\n%s", code, out)
	}

	var sink bytes.Buffer
	if _, err := run(context.Background(), options{pkg: "./testdata/sample", procs: 1, slice: "1/2", record: path, goBin: "go"}, &sink); err == nil {
		t.Fatal("a slice's durations were recorded as the package's")
	}
}
