package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/open-conduit/open-conduit/client"
)

// Leftover is a directory holding a copy of the state, or part of one, that a
// command made to work on and had no chance to remove. Unmarked is one from a
// version that didn't mark its directories, so nothing shows whether a
// running command still uses it.
type Leftover struct {
	Path     string
	Bytes    int64
	Unmarked bool
}

// stopSignal is the cause of a context that a signal ended.
type stopSignal struct{ syscall.Signal }

func (s stopSignal) Error() string { return "stopped by " + unix.SignalName(s.Signal) }

// offline begins an offline state command. Its context ends on a signal, so
// the command removes the copies of the state it was working on instead of
// dying with them on the disk, and emit then exits as a stopped command does.
// First it removes what commands that couldn't do that have left, in the
// temporary directory and in the directories in beside.
//
// Nothing else ends it. How long a command takes grows with the state, so a
// fixed limit is one that some state outgrows, and a verify or restore could
// then never finish. Whoever wants a limit sets one with a signal (timeout).
func (o *operator) offline(beside ...string) (context.Context, context.CancelFunc) {
	cx, end := untilStopped(context.Background())
	o.stopped = func() (stopSignal, bool) {
		var s stopSignal
		ok := errors.As(context.Cause(cx), &s)
		return s, ok
	}
	o.clearLeftovers(beside)
	return cx, end
}

// untilStopped ends the context on the first signal to stop. The next one
// finds no handler and ends the process at once.
func untilStopped(parent context.Context) (context.Context, context.CancelFunc) {
	cx, cancel := context.WithCancelCause(parent)
	sigs := make(chan os.Signal, 1)
	for _, s := range []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP} {
		// One the caller set to be ignored (nohup, a script's background
		// job) stays ignored.
		if !signal.Ignored(s) {
			signal.Notify(sigs, s)
		}
	}
	go func() {
		select {
		case s := <-sigs:
			signal.Stop(sigs)
			cancel(stopSignal{s.(syscall.Signal)})
		case <-cx.Done():
		}
	}()
	return cx, func() { signal.Stop(sigs); cancel(nil) }
}

// stoppedCode is the exit code of an offline command a signal stopped, as a
// shell gives one (143 for SIGTERM), so a script never takes it for the
// command's own answer (1, such as a bundle that fails its checks).
func (o *operator) stoppedCode() (stopSignal, int) {
	if o.stopped != nil {
		if s, ok := o.stopped(); ok {
			return s, 128 + int(s.Signal)
		}
	}
	return stopSignal{}, 0
}

// clearLeftovers removes what killed commands left and says so in one line.
// What it can't remove costs the command nothing, so it carries on.
func (o *operator) clearLeftovers(beside []string) {
	if o.env.State == nil || o.env.State.ClearLeftovers == nil {
		return
	}
	cleared, err := o.env.State.ClearLeftovers(beside...)
	if len(cleared) > 0 {
		paths := make([]string, len(cleared))
		for i, l := range cleared {
			paths[i] = l.Path
		}
		fmt.Fprintf(o.errOut, "open-conduit: removed what a stopped command left, freeing %s: %s\n", FormatSize(leftoverBytes(cleared)), strings.Join(paths, ", "))
	}
	if err != nil {
		fmt.Fprintf(o.errOut, "open-conduit: could not remove what a stopped command left: %s\n", strings.ReplaceAll(err.Error(), "\n", "; "))
	}
}

func leftoverBytes(ls []Leftover) (total int64) {
	for _, l := range ls {
		total += l.Bytes
	}
	return total
}

// leftoverCheck is doctor's report of the copies of the state left in this
// machine's temporary directory. ok is false when there are none.
func (o *operator) leftoverCheck() (c client.Check, ok bool) {
	if o.env.State == nil || o.env.State.Leftovers == nil {
		return c, false
	}
	found, err := o.env.State.Leftovers()
	if err != nil || len(found) == 0 {
		return c, false
	}
	c = client.Check{Name: "leftover_copies", Status: "warn", Code: "found",
		Detail: fmt.Sprintf("copies of the state that stopped commands left hold %s in %s", FormatSize(leftoverBytes(found)), filepath.Dir(found[0].Path))}
	for _, l := range found {
		remedy := "the next backup verify removes it"
		if l.Unmarked {
			remedy = "an older version made it, so nothing shows whether it is in use: delete it once no backup verify or state check is running"
		}
		c.Items = append(c.Items, fmt.Sprintf("%s (%s): %s", l.Path, FormatSize(l.Bytes), remedy))
	}
	return c, true
}
