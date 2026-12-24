//go:build unix && !linux

package shell

import (
	"slices"
	"testing"
)

// TestParsePSMarksBare: ps names a process whose arguments it can't read in
// parentheses, or gives nothing, and that is no command line.
func TestParsePSMarksBare(t *testing.T) {
	got := parsePS("  10    10 Ss   /bin/sh -c (read x)\n  11    11 Rs   (sh)\n   12     3 ?E   (my tool)\n13 13 S\n14 14 Z (sh)\n\n")
	want := []procInfo{
		{PID: 10, PGID: 10, Args: "/bin/sh -c (read x)"},
		{PID: 11, PGID: 11, Args: "(sh)", Bare: true},
		{PID: 12, PGID: 3, Args: "(my tool)", Bare: true},
		{PID: 13, PGID: 13, Bare: true},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}
