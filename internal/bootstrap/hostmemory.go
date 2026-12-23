package bootstrap

import (
	"context"
	"errors"
	"fmt"
	goruntime "runtime"
	"strings"

	"github.com/open-conduit/open-conduit/internal/runtime"
)

// hostMemory is how the machine's memory stands, in bytes.
type hostMemory struct {
	total, swapUsed, swapTotal uint64
	// available is what programs can still have without swapping, zero when
	// the system doesn't say.
	available uint64
	// pressed is the system's own word that it is short.
	pressed bool
}

// short is why the host is short of memory, or "". Swap in use is no fault
// by itself: it is once it comes to half the machine's memory, or the swap
// there is has run out while little memory is left.
func (m hostMemory) short() string {
	switch {
	case m.pressed:
		return "the system reports memory pressure"
	case m.available > 0 && m.available < m.total/20:
		return "less than a twentieth of its memory is available"
	case m.swapUsed >= m.total/2 && m.total > 0:
		return "swap in use is at least half its memory"
	case m.available > 0 && m.available < m.total/10 && m.swapTotal > 0 && m.swapUsed >= m.swapTotal/10*9:
		return "its swap has run out and less than a tenth of its memory is available"
	}
	return ""
}

func gigabytes(n uint64) string { return fmt.Sprintf("%.1f GB", float64(n)/(1<<30)) }

// memoryCheck is doctor's word on the host's memory. A daemon on a host that
// is swapping waits on the disk wherever it touches its own memory, holding
// whatever it holds, and nothing else doctor reads says why (#1191).
func (d *daemon) memoryCheck(context.Context) runtime.Check {
	m, err := readHostMemory()
	var own goruntime.MemStats
	goruntime.ReadMemStats(&own)
	return memoryStatus(m, err, own.Sys-own.HeapReleased)
}

func memoryStatus(m hostMemory, err error, own uint64) runtime.Check {
	check := runtime.Check{Name: "host_memory", Status: runtime.CheckOK, Code: "ok"}
	if err != nil {
		check.Status, check.Code, check.Detail = runtime.CheckInfo, "unknown", "this system doesn't say how its memory stands"
		return check
	}
	check.Detail = fmt.Sprintf("%s of memory, %s of swap in use; the daemon has %s", gigabytes(m.total), gigabytes(m.swapUsed), gigabytes(own))
	if why := m.short(); why != "" {
		check.Status, check.Code = runtime.CheckWarn, "host_short_of_memory"
		check.Detail += "; the host is short of memory (" + why + "), which slows every program on it: close or restart what uses the most"
	}
	return check
}

// parseMeminfo reads Linux's /proc/meminfo, whose sizes are in KiB.
func parseMeminfo(text string) (hostMemory, error) {
	at := map[string]uint64{}
	for _, line := range strings.Split(text, "\n") {
		var name string
		var kib uint64
		if n, _ := fmt.Sscanf(line, "%s %d", &name, &kib); n == 2 {
			at[strings.TrimSuffix(name, ":")] = kib << 10
		}
	}
	m := hostMemory{total: at["MemTotal"], available: at["MemAvailable"], swapTotal: at["SwapTotal"], swapUsed: at["SwapTotal"] - min(at["SwapFree"], at["SwapTotal"])}
	if m.total == 0 {
		return m, errors.New("no MemTotal in /proc/meminfo")
	}
	return m, nil
}
