package sdk

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The log rotates at its size limit, keeps the newest files, never splits a
// line, and appends to an existing file across a reopen.
func TestLogRotatesBySize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "lifecycle.jsonl")
	l, err := OpenRotatingLog(path, 100, 2)
	if err != nil {
		t.Fatal(err)
	}
	line := func(i int) []byte {
		return []byte(fmt.Sprintf("{\"n\":%02d,\"pad\":\"%s\"}\n", i, strings.Repeat("x", 25)))
	} // 40 bytes
	for i := range 4 {
		if _, err = l.Write(line(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	// Reopening appends rather than truncates, and counts the bytes there.
	if l, err = OpenRotatingLog(path, 100, 2); err != nil {
		t.Fatal(err)
	}
	for i := 4; i < 10; i++ {
		if _, err = l.Write(line(i)); err != nil {
			t.Fatal(err)
		}
	}
	l.Close()
	read := func(p string) string {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		info, _ := os.Stat(p)
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode %v", p, info.Mode())
		}
		return string(b)
	}
	// Two lines fit in 100 bytes: 0-1, 2-3, 4-5, 6-7, 8-9; .1 and .2 are kept.
	for p, want := range map[string]string{path: string(line(8)) + string(line(9)), path + ".1": string(line(6)) + string(line(7)), path + ".2": string(line(4)) + string(line(5))} {
		if got := read(p); got != want {
			t.Fatalf("%s:\n%s\nwant\n%s", filepath.Base(p), got, want)
		}
	}
	if _, err = os.Stat(path + ".3"); !os.IsNotExist(err) {
		t.Fatalf("more than the kept files: %v", err)
	}
}

// A line longer than the limit is written whole to its own file.
func TestLogKeepsAnOversizedLineWhole(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log.jsonl")
	l, err := OpenRotatingLog(path, 10, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	long := strings.Repeat("y", 30) + "\n"
	for range 2 {
		if _, err = l.Write([]byte(long)); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{path, path + ".1"} {
		if b, _ := os.ReadFile(p); string(b) != long {
			t.Fatalf("%s holds %q", p, b)
		}
	}
}

// Rewrite edits the lines of every file the log keeps, leaves a file none of
// whose lines changes as it is, and the log goes on after it.
func TestLogRewrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log.jsonl")
	l, err := OpenRotatingLog(path, 12, 2)
	if err != nil {
		t.Fatal(err)
	}
	write := func(line string) {
		t.Helper()
		if _, err := l.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	for _, line := range []string{"secret 1\n", "other 2\n", "secret 3\n"} {
		write(line) // each in a file of its own
	}
	untouched, err := os.Stat(path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	if err = l.Rewrite(func(line []byte) []byte { return bytes.ReplaceAll(line, []byte("secret"), []byte("gone")) }); err != nil {
		t.Fatal(err)
	}
	write("4\n")
	for p, want := range map[string]string{path: "gone 3\n4\n", path + ".1": "other 2\n", path + ".2": "gone 1\n"} {
		if b, err := os.ReadFile(p); err != nil || string(b) != want {
			t.Fatalf("%s holds %q, %v; want %q", filepath.Base(p), b, err, want)
		}
	}
	if now, err := os.Stat(path + ".1"); err != nil || !os.SameFile(untouched, now) {
		t.Fatalf("a file with nothing to edit was replaced: %v", err)
	}
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	if err = l.Rewrite(func(line []byte) []byte { return line }); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("a closed log was edited: %v", err)
	}
}
