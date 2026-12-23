package bootstrap

import (
	"errors"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/internal/runtime"
)

func TestMemoryStatusWarnsWhenTheHostIsShort(t *testing.T) {
	const gb = 1 << 30
	for _, c := range []struct {
		name string
		m    hostMemory
		warn bool
	}{
		{"the host in #1191", hostMemory{total: 32 * gb, swapUsed: 19 * gb, swapTotal: 20 * gb}, true},
		{"some swap in use", hostMemory{total: 32 * gb, swapUsed: 8 * gb, swapTotal: 9 * gb}, false},
		{"pressed", hostMemory{total: 32 * gb, pressed: true}, true},
		{"nothing available", hostMemory{total: 32 * gb, available: gb}, true},
		{"swap full, memory free", hostMemory{total: 32 * gb, available: 20 * gb, swapUsed: gb, swapTotal: gb}, false},
		{"swap full, memory low", hostMemory{total: 32 * gb, available: 3 * gb, swapUsed: gb, swapTotal: gb}, true},
	} {
		got := memoryStatus(c.m, nil, gb)
		if (got.Status == runtime.CheckWarn) != c.warn {
			t.Errorf("%s: %+v", c.name, got)
		}
	}
	if got := memoryStatus(hostMemory{}, errors.ErrUnsupported, 0); got.Status != runtime.CheckInfo {
		t.Errorf("unknown: %+v", got)
	}
	if m, err := readHostMemory(); err == nil && m.total == 0 {
		t.Error("this host reports no memory")
	}
}

func TestParseMeminfo(t *testing.T) {
	m, err := parseMeminfo("MemTotal:       16 kB\nMemFree: 1 kB\nMemAvailable:   4 kB\nSwapTotal:  8 kB\nSwapFree:  2 kB\nHugePages_Total:       0\n")
	if err != nil || m != (hostMemory{total: 16 << 10, available: 4 << 10, swapTotal: 8 << 10, swapUsed: 6 << 10}) {
		t.Fatalf("%+v %v", m, err)
	}
	if _, err = parseMeminfo(strings.Repeat("x\n", 3)); err == nil {
		t.Fatal("a file without MemTotal was accepted")
	}
}
