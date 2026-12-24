package main

import (
	"bufio"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
)

// unknownSeconds is what a test the durations file doesn't list is taken to
// cost: more than most tests do, so a new test is planned as a slow one
// until a run has timed it.
const unknownSeconds = 1.0

// durations are what each test costs in processor seconds (ran.costs):
// what a run of the test uses of a machine however busy the machine is,
// where the time it takes by the clock depends on what runs beside it.
type durations map[string]float64

// of is the expected cost of one test.
func (d durations) of(test string) float64 {
	if s, ok := d[test]; ok {
		return s
	}
	return unknownSeconds
}

// filed reports whether the durations came from a file. readDurations gives
// nil for a package that has none: every test then counts as a second, and
// a run has no file to hold what it measured against.
func (d durations) filed() bool { return d != nil }

// readDurations reads a durations file: a test's name and its processor
// seconds on each line, with blank lines and # comments skipped. A package
// needs no file to run: one that isn't there reads as nil (see filed).
func readDurations(path string) (durations, error) {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	d := durations{}
	lines := bufio.NewScanner(f)
	for n := 1; lines.Scan(); n++ {
		line := strings.TrimSpace(lines.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, fmt.Errorf("%s:%d: want a test's name and its seconds", path, n)
		}
		s, err := strconv.ParseFloat(fields[1], 64)
		if err != nil || s < 0 {
			return nil, fmt.Errorf("%s:%d: %q is not a number of seconds", path, n, fields[1])
		}
		d[fields[0]] = s
	}
	return d, lines.Err()
}

// writeDurations writes d as readDurations reads it, in name order so two
// runs' files compare line by line.
func writeDurations(path string, header string, d durations) error {
	names := make([]string, 0, len(d))
	for name := range d {
		names = append(names, name)
	}
	sort.Strings(names)
	var b strings.Builder
	b.WriteString(header)
	for _, name := range names {
		fmt.Fprintf(&b, "%s %.2f\n", name, d[name])
	}
	return os.WriteFile(path, []byte(b.String()), 0o644)
}

// heaviestFirst sorts tests by expected cost, the costliest first and ties
// by name, so every runner orders them alike.
func heaviestFirst(tests []string, d durations) []string {
	out := append([]string(nil), tests...)
	sort.SliceStable(out, func(i, j int) bool {
		a, b := d.of(out[i]), d.of(out[j])
		if a != b {
			return a > b
		}
		return out[i] < out[j]
	})
	return out
}

// share deals tests out over n slices: heaviest first, each to the slice
// with the least expected work so far (the lowest-numbered on a tie). The
// plan depends only on the tests and the durations, so runners that take a
// slice each from the same checkout cover every test exactly once, whatever
// the durations say; stale ones only make the slices uneven.
func share(tests []string, d durations, n int) [][]string {
	slices := make([][]string, n)
	load := make([]float64, n)
	for _, test := range heaviestFirst(tests, d) {
		least := 0
		for i := 1; i < n; i++ {
			if load[i] < load[least] {
				least = i
			}
		}
		slices[least] = append(slices[least], test)
		load[least] += d.of(test)
	}
	return slices
}

// batch is the tests one process runs, and what they are expected to take.
type batch struct {
	tests  []string
	expect float64
	// alone marks the tests that run after the pool with nothing beside
	// them (-alone). No durations file lists them.
	alone bool
}

// batches packs tests into the batches the pool's processes take one at a
// time, the longest first. A test expected to take target seconds or more
// is a batch of its own; the rest are packed, heaviest first, each into the
// first batch it fits in under target. The pool balances itself by handing
// out batches as processes come free, so a batch is small beside a
// process's whole share and the last ones to go out are the smallest.
func batches(tests []string, d durations, target float64) []batch {
	var out []batch
	first := 0 // batches before first are full, or one long test
	for _, test := range heaviestFirst(tests, d) {
		cost := d.of(test)
		placed := false
		if cost < target {
			for i := first; i < len(out); i++ {
				if out[i].expect+cost <= target {
					out[i].tests = append(out[i].tests, test)
					out[i].expect += cost
					placed = true
					break
				}
			}
		}
		if !placed {
			out = append(out, batch{tests: []string{test}, expect: cost})
			if cost >= target {
				// Sorted, so every batch so far is a long test's own.
				first = len(out)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].expect > out[j].expect })
	return out
}

// batchTarget is the expected seconds a packed batch holds: a small
// fraction of each process's share, so the pool evens out a wrong estimate,
// but not so small that starting processes costs more than it saves.
func batchTarget(total float64, procs int) float64 {
	target := total / float64(procs*8)
	switch {
	case target < 2:
		return 2
	case target > 10:
		return 10
	}
	return target
}

// total is what tests are expected to take, one after another.
func total(tests []string, d durations) float64 {
	sum := 0.0
	for _, test := range tests {
		sum += d.of(test)
	}
	return sum
}
