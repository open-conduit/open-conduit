//go:build unix && !linux

package shell

import (
	"os/exec"
	"slices"
	"testing"
)

// TestParsePSMarksBare: ps names a process whose arguments it can't read in
// parentheses, or gives nothing, and that is no command line.
func TestParsePSMarksBare(t *testing.T) {
	got := parsePS("  10     1    10 Ss   /bin/sh -c (read x)\n  11    10    11 Rs   (sh)\n   12    10     3 ?E   (my tool)\n13 1 13 S\n14 1 14 Z (sh)\n\n")
	want := []procInfo{
		{PID: 10, PPID: 1, PGID: 10, Args: "/bin/sh -c (read x)"},
		{PID: 11, PPID: 10, PGID: 11, Args: "(sh)", Bare: true},
		{PID: 12, PPID: 10, PGID: 3, Args: "(my tool)", Bare: true},
		{PID: 13, PPID: 1, PGID: 13, Bare: true},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

// TestPSThatCouldNotLook (#1648): only a ps that exits 1 without a word says
// that no process matches. One that failed any other way, or listed nothing
// and still ended well, as macOS's does when it can't read the process table,
// is an error.
func TestPSThatCouldNotLook(t *testing.T) {
	for script, want := range map[string]struct {
		list   int
		failed bool
	}{
		"echo '  7  1  7 Ss sh'":                {1, false},
		"exit 1":                                {0, false},
		"":                                      {0, true},
		"echo 'Failure calling sysctl' >&2":     {0, true},
		"echo 'ps: malloc failed' >&2; exit 1":  {0, true},
		"exit 2":                                {0, true},
		"kill -KILL $$":                         {0, true},
		"echo '  7  1  7 Ss sh'; kill -KILL $$": {0, true},
	} {
		if list, err := psAnswer(exec.Command("/bin/sh", "-c", script).Output()); len(list) != want.list || (err != nil) != want.failed {
			t.Errorf("%q: %+v, %v", script, list, err)
		}
	}
	reaped := exec.Command("true")
	if err := reaped.Run(); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := readProcess(reaped.Process.Pid); ok || err != nil {
		t.Errorf("a process that has gone: %t, %v", ok, err)
	}
}
