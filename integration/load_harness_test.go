//go:build loadtest

package integration_test

import (
	"bufio"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The load harness (#703) drives the composed daemon on real SQLite with
// fakes only. It sits behind the loadtest build tag and `make load-*`,
// outside make check, because what it produces is a measurement of the host
// it runs on rather than a verdict. Each scenario appends its tables to
// OC_LOAD_REPORT, headed with the host, Go version and commit.

// loadEnv is an integer list from the environment, or def.
func loadEnv(t *testing.T, name string, def ...int) []int {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	var out []int
	for _, f := range strings.Split(v, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(f))
		if err != nil || n < 1 {
			t.Fatalf("%s: %q", name, f)
		}
		out = append(out, n)
	}
	return out
}

// loadDuration is a duration from the environment, or def.
func loadDuration(t *testing.T, name string, def time.Duration) time.Duration {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return d
}

// loadReport writes a scenario's results to the log and OC_LOAD_REPORT.
type loadReport struct {
	t     *testing.T
	title string
	b     strings.Builder
	// raw holds every measurement behind the tables, by file, header first,
	// for OC_LOAD_RAW.
	raw   map[string][][]string
	order []string
	// run names this run's raw files, so a second run against the same
	// report adds files beside the first run's instead of replacing them.
	run string
}

func newLoadReport(t *testing.T, title string) *loadReport {
	r := &loadReport{t: t, title: title, raw: map[string][][]string{}}
	commit, _ := exec.Command("git", "rev-parse", "--short", "HEAD").Output()
	r.run = strings.TrimSpace(string(commit)) + "-" + time.Now().UTC().Format("20060102T150405Z")
	cpu := cpuModel()
	load, _ := exec.Command("uptime").Output()
	at := strings.LastIndex(string(load), "load average")
	fmt.Fprintf(&r.b, "\n### %s\n\n%s/%s (%s, %d CPUs), %s, commit %s, without -race", title, runtime.GOOS, runtime.GOARCH, cpu, runtime.NumCPU(), runtime.Version(), strings.TrimSpace(string(commit)))
	if at >= 0 {
		fmt.Fprintf(&r.b, ", %s", strings.TrimSpace(string(load)[at:]))
	}
	r.b.WriteString("\n\n")
	t.Cleanup(r.flush)
	return r
}

func (r *loadReport) table(head []string, rows [][]string) {
	fmt.Fprintf(&r.b, "| %s |\n|%s\n", strings.Join(head, " | "), strings.Repeat(" --- |", len(head)))
	for _, row := range rows {
		fmt.Fprintf(&r.b, "| %s |\n", strings.Join(row, " | "))
	}
	r.b.WriteString("\n")
}

func (r *loadReport) note(format string, args ...any) { fmt.Fprintf(&r.b, format+"\n\n", args...) }

// rows records raw rows behind a table, for OC_LOAD_RAW: each name becomes
// one CSV file with header as its first line.
func (r *loadReport) rows(name string, header []string, rows ...[]string) {
	if _, ok := r.raw[name]; !ok {
		r.raw[name] = [][]string{header}
		r.order = append(r.order, name)
	}
	r.raw[name] = append(r.raw[name], rows...)
}

// durations records every duration behind a spread, in nanoseconds, after
// the labels that pick out its row of the table.
func (r *loadReport) durations(name string, header, labels []string, ds []time.Duration) {
	rows := make([][]string, len(ds))
	for i, d := range ds {
		rows[i] = append(slices.Clone(labels), strconv.FormatInt(int64(d), 10))
	}
	r.rows(name, append(slices.Clone(header), "nanoseconds"), rows...)
}

// writeRaw writes the raw rows as <scenario>-<run>-<name>.csv to the
// directory OC_LOAD_RAW names, by default <OC_LOAD_REPORT without .md>-raw
// beside the report, and names the files under the tables, so a published
// table can always be traced to its measurements, however many runs the
// report holds.
func (r *loadReport) writeRaw() {
	dir := rawDir()
	if dir == "" || len(r.order) == 0 {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		r.t.Error(err)
		return
	}
	slug := strings.ReplaceAll(strings.ToLower(r.title), " ", "-")
	files := make([]string, len(r.order))
	for i, name := range r.order {
		files[i] = slug + "-" + r.run + "-" + name + ".csv"
	}
	r.note("Raw measurements: `%s`.", strings.Join(files, "`, `"))
	for i, name := range r.order {
		f, err := os.Create(filepath.Join(dir, files[i]))
		if err != nil {
			r.t.Error(err)
			return
		}
		w := csv.NewWriter(f)
		_ = w.WriteAll(r.raw[name])
		if err := errors.Join(w.Error(), f.Close()); err != nil {
			r.t.Error(err)
		}
	}
}

// rawDir is the directory OC_LOAD_RAW names, or its default beside
// OC_LOAD_REPORT; "" when neither is set.
func rawDir() string {
	dir := os.Getenv("OC_LOAD_RAW")
	if report := os.Getenv("OC_LOAD_REPORT"); dir == "" && report != "" {
		dir = strings.TrimSuffix(report, ".md") + "-raw"
	}
	return dir
}

func (r *loadReport) flush() {
	r.t.Log(r.b.String())
	r.writeRaw()
	path := os.Getenv("OC_LOAD_REPORT")
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		r.t.Error(err)
		return
	}
	defer f.Close()
	_, _ = f.WriteString(r.b.String())
}

// latencies collects durations from any goroutine.
type latencies struct {
	mu sync.Mutex
	d  []time.Duration
}

func (l *latencies) add(d time.Duration) {
	l.mu.Lock()
	l.d = append(l.d, d)
	l.mu.Unlock()
}

// spreadOf is the count, p50, p95 and p99 of ds (nearest rank).
func spreadOf(ds []time.Duration) []string {
	if len(ds) == 0 {
		return []string{"0", "-", "-", "-"}
	}
	s := slices.Sorted(slices.Values(ds))
	at := func(q float64) string {
		i := int(q*float64(len(s))+0.999999) - 1
		return roundLatency(s[max(0, min(i, len(s)-1))])
	}
	return []string{strconv.Itoa(len(s)), at(.50), at(.95), at(.99)}
}

func roundLatency(d time.Duration) string {
	switch {
	case d >= time.Second:
		return d.Round(10 * time.Millisecond).String()
	case d >= time.Millisecond:
		return d.Round(100 * time.Microsecond).String()
	}
	return d.Round(time.Microsecond).String()
}

// atRate calls fn(i) for i in [0,n) at a fixed rate, open loop: a slow call
// doesn't delay the next one's start, so queueing in the daemon shows as
// latency rather than a lower offered rate. It returns once all have
// returned, with the time the whole took.
func atRate(n, perSecond int, fn func(i int)) time.Duration {
	start := time.Now()
	interval := time.Second / time.Duration(perSecond)
	var wg sync.WaitGroup
	timer := time.NewTimer(0)
	defer timer.Stop()
	for i := range n {
		<-timer.C
		wg.Add(1)
		go func() { defer wg.Done(); fn(i) }()
		timer.Reset(time.Until(start.Add(time.Duration(i+1) * interval)))
	}
	wg.Wait()
	return time.Since(start)
}

// lifecycleLog is the daemon's lifecycle records, rotated files included,
// oldest first.
func lifecycleLog(t *testing.T, state string) []lifecycle {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(state, "logs", "lifecycle.jsonl*"))
	slices.SortFunc(files, func(a, b string) int {
		// The live file is the newest; rotated ones sort by their suffix.
		switch {
		case strings.HasSuffix(a, ".jsonl"):
			return 1
		case strings.HasSuffix(b, ".jsonl"):
			return -1
		}
		return strings.Compare(a, b)
	})
	var out []lifecycle
	for _, path := range files {
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		s := bufio.NewScanner(f)
		s.Buffer(make([]byte, 1<<20), 1<<24)
		for s.Scan() {
			var r lifecycle
			if json.Unmarshal(s.Bytes(), &r) == nil {
				out = append(out, r)
			}
		}
		f.Close()
	}
	return out
}

// procSample is one reading of the daemon and the processes under it.
type procSample struct {
	at                            time.Time
	rssKB, treeRSSKB              int64
	procs, goroutines, fds        int
	cpu                           time.Duration
	dbBytes, walBytes, artifactsB int64
	// openWork is the unfinished Work, and agents and jobs the running
	// attempts in each pool, where the scenario samples them.
	openWork, agents, jobs int
	// passes is the host loop passes the daemon has completed, so a loop
	// stuck in a phase shows as a count that stops.
	passes int
	// freeBytes is the space left on the state's filesystem, so a daemon
	// that stops for a full disk isn't read as a stuck one.
	freeBytes int64
}

// sampleDaemon reads the daemon's process, its descendants and its state's
// sizes. Goroutines come from the faultinject build's stats file.
func sampleDaemon(d *drill, stats string) procSample {
	pid := d.cmd.Process.Pid
	s := procSample{at: time.Now()}
	if out, err := exec.Command("ps", "-A", "-o", "pid=,ppid=,rss=,time=").Output(); err == nil {
		rss, kids, cpu := map[int]int64{}, map[int][]int{}, map[int]time.Duration{}
		for _, line := range strings.Split(string(out), "\n") {
			f := strings.Fields(line)
			if len(f) != 4 {
				continue
			}
			p, _ := strconv.Atoi(f[0])
			pp, _ := strconv.Atoi(f[1])
			r, _ := strconv.ParseInt(f[2], 10, 64)
			rss[p], cpu[p] = r, parseCPUTime(f[3])
			kids[pp] = append(kids[pp], p)
		}
		s.rssKB, s.cpu = rss[pid], cpu[pid]
		if ticks, ok := procCPU(pid); ok {
			s.cpu = ticks // ps gives Linux CPU time in whole seconds
		}
		for todo := []int{pid}; len(todo) > 0; {
			p := todo[0]
			todo = append(todo[1:], kids[p]...)
			s.treeRSSKB += rss[p]
			s.procs++
		}
	}
	if runtime.GOOS == "linux" {
		fds, _ := os.ReadDir(filepath.Join("/proc", strconv.Itoa(pid), "fd"))
		s.fds = len(fds)
	} else if out, err := exec.Command("lsof", "-n", "-P", "-p", strconv.Itoa(pid), "-F", "f").Output(); err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			if strings.HasPrefix(line, "f") {
				s.fds++
			}
		}
	}
	if b, err := os.ReadFile(stats); err == nil {
		s.goroutines, _ = strconv.Atoi(strings.TrimSpace(string(b)))
	}
	s.passes = d.passes()
	s.dbBytes, s.walBytes = fileSize(filepath.Join(d.state, "conduit.db")), fileSize(filepath.Join(d.state, "conduit.db-wal"))
	s.artifactsB = treeBytes(filepath.Join(d.state, "artifacts"))
	s.freeBytes = freeBytes(d.state)
	return s
}

// contextSwitches is the cumulative context switches of the daemon and of
// the daemon with every process under it. Over an idle window their rate
// follows wake-ups without needing root, but isn't equal to them: a process
// can switch more than once per wake-up.
func contextSwitches(t *testing.T, pid int) (daemon, tree int64) {
	t.Helper()
	out, err := exec.Command("ps", "-A", "-o", "pid=,ppid=").Output()
	if err != nil {
		t.Fatal(err)
	}
	kids := map[int][]int{}
	for _, line := range strings.Split(string(out), "\n") {
		if f := strings.Fields(line); len(f) == 2 {
			p, _ := strconv.Atoi(f[0])
			pp, _ := strconv.Atoi(f[1])
			kids[pp] = append(kids[pp], p)
		}
	}
	var pids []int
	for todo := []int{pid}; len(todo) > 0; {
		p := todo[0]
		todo = append(todo[1:], kids[p]...)
		pids = append(pids, p)
	}
	counts := switchCounts(t, pids)
	for _, p := range pids {
		tree += counts[p]
	}
	return counts[pid], tree
}

// switchCounts reads each process's context switches: every thread's from
// /proc on Linux, and from top elsewhere.
func switchCounts(t *testing.T, pids []int) map[int]int64 {
	t.Helper()
	counts := map[int]int64{}
	if runtime.GOOS == "linux" {
		for _, p := range pids {
			files, _ := filepath.Glob(filepath.Join("/proc", strconv.Itoa(p), "task", "*", "status"))
			for _, path := range files {
				b, err := os.ReadFile(path)
				if err != nil {
					continue // the thread has exited
				}
				for _, line := range strings.Split(string(b), "\n") {
					if name, v, ok := strings.Cut(line, ":"); ok && strings.HasSuffix(name, "ctxt_switches") {
						n, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
						counts[p] += n
					}
				}
			}
		}
		return counts
	}
	out, err := exec.Command("top", "-l", "1", "-stats", "pid,csw").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		if f := strings.Fields(line); len(f) == 2 {
			p, e1 := strconv.Atoi(strings.TrimRight(f[0], "*-"))
			n, e2 := strconv.ParseInt(strings.TrimRight(f[1], "+"), 10, 64)
			if e1 == nil && e2 == nil {
				counts[p] = n
			}
		}
	}
	return counts
}

// parseCPUTime reads ps's [[dd-]hh:]mm:ss.cc.
// cpuModel names the host's processor: from sysctl on macOS and
// /proc/cpuinfo on Linux.
func cpuModel() string {
	if runtime.GOOS == "linux" {
		b, _ := os.ReadFile("/proc/cpuinfo")
		for _, line := range strings.Split(string(b), "\n") {
			if name, v, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(name) == "model name" {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}
	out, _ := exec.Command("sysctl", "-n", "machdep.cpu.brand_string").Output()
	return strings.TrimSpace(string(out))
}

// procCPU is a Linux process's user and system CPU time from
// /proc/<pid>/stat, in clock ticks of 1/100 s (USER_HZ).
func procCPU(pid int) (time.Duration, bool) {
	if runtime.GOOS != "linux" {
		return 0, false
	}
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, false
	}
	// The command name is in parentheses and may hold spaces: fields
	// count from after its closing one, where field 3 (state) is first.
	at := strings.LastIndexByte(string(b), ')')
	if at < 0 {
		return 0, false
	}
	f := strings.Fields(string(b)[at+1:])
	if len(f) < 13 {
		return 0, false
	}
	utime, err1 := strconv.ParseInt(f[11], 10, 64)
	stime, err2 := strconv.ParseInt(f[12], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, false
	}
	return time.Duration(utime+stime) * (time.Second / 100), true
}

func parseCPUTime(v string) time.Duration {
	var days int
	if head, tail, ok := strings.Cut(v, "-"); ok {
		days, _ = strconv.Atoi(head)
		v = tail
	}
	var total float64
	for _, part := range strings.Split(v, ":") {
		n, _ := strconv.ParseFloat(strings.ReplaceAll(part, ",", "."), 64)
		total = total*60 + n
	}
	return time.Duration((total + float64(days)*86400) * float64(time.Second))
}

func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

// freeBytes is the space an unprivileged process may still use on path's
// filesystem, or -1 when it can't be read.
func freeBytes(path string) int64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return -1
	}
	return int64(st.Bavail) * int64(st.Bsize)
}

func treeBytes(root string) int64 {
	var n int64
	_ = filepath.WalkDir(root, func(_ string, e fs.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() {
			if info, err := e.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n
}

// slopePerHour is the least-squares slope of ys over the samples' times.
func slopePerHour(at []time.Time, ys []float64) float64 {
	if len(at) < 2 {
		return 0
	}
	var sx, sy, sxx, sxy float64
	for i := range at {
		x := at[i].Sub(at[0]).Hours()
		sx, sy, sxx, sxy = sx+x, sy+ys[i], sxx+x*x, sxy+x*ys[i]
	}
	n := float64(len(at))
	den := n*sxx - sx*sx
	if den == 0 {
		return 0
	}
	return (n*sxy - sx*sy) / den
}
