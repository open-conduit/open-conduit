package main

import (
	"bytes"
	"strings"
	"time"
)

// frameMark starts each of the testing package's own lines (=== RUN, ---
// PASS and so on) under -test.v=test2json, so they can be told from a
// test's output even when that output ends without a newline.
const frameMark = 0x16

// tested is one top-level test as a process ran it.
type tested struct {
	name string
	// status is PASS, FAIL or SKIP, or "" when the process ended (a panic,
	// a timeout, a kill) before the test reported.
	status string
	// wall is the time from the test's start to its result: the whole of
	// it, with its parallel subtests and its cleanups, which the duration
	// the testing package prints leaves out.
	wall   time.Duration
	start  time.Time
	output bytes.Buffer
}

// stream follows one test process's verbose output. Top-level tests run one
// after another in a process, so everything between one's start and the
// next's is its own.
type stream struct {
	tests []*tested
	// stray is what the process printed outside any test: TestMain's own
	// output, and the testing package's verdict after the last test.
	stray bytes.Buffer
	// open is set while a test is the one printing.
	open bool
}

// line takes one line of output, read at now.
func (s *stream) line(now time.Time, line []byte) {
	text, frame := line, []byte(nil)
	if i := bytes.IndexByte(line, frameMark); i >= 0 {
		text, frame = line[:i], line[i+1:]
	}
	if strings.TrimSpace(string(frame)) == "=== NAME" {
		// The testing package names no test for what follows: its own
		// verdict on the whole process.
		s.write(text)
		s.open = false
		return
	}
	if name, ok := topLevel(frame, "=== RUN   "); ok {
		s.write(text)
		s.tests = append(s.tests, &tested{name: name, start: now})
		s.open = true
		s.write(frame)
		return
	}
	for _, status := range []string{"PASS", "FAIL", "SKIP"} {
		name, ok := topLevel(frame, "--- "+status+": ")
		if !ok || len(s.tests) == 0 {
			continue
		}
		if t := s.tests[len(s.tests)-1]; t.name == name && t.status == "" {
			t.status, t.wall = status, now.Sub(t.start)
		}
	}
	s.write(text)
	s.write(frame)
}

// end marks the process's exit at now: a test still running then never
// reported.
func (s *stream) end(now time.Time) {
	if len(s.tests) == 0 {
		return
	}
	if t := s.tests[len(s.tests)-1]; t.status == "" {
		t.wall = now.Sub(t.start)
	}
}

func (s *stream) write(b []byte) {
	if len(b) == 0 {
		return
	}
	if !s.open {
		s.stray.Write(b)
		return
	}
	s.tests[len(s.tests)-1].output.Write(b)
}

// topLevel is the test a framing line names, when the line starts with
// prefix and names a top-level test: a subtest's has a slash in its name,
// and its result is indented.
func topLevel(frame []byte, prefix string) (string, bool) {
	rest, ok := strings.CutPrefix(string(frame), prefix)
	if !ok {
		return "", false
	}
	name, _, _ := strings.Cut(strings.TrimRight(rest, "\r\n"), " ")
	if name == "" || strings.Contains(name, "/") {
		return "", false
	}
	return name, true
}
