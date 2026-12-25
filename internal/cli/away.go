package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extension"
)

// The daemon goes away for a while each time it is restarted or upgraded, and
// the runs it started go on without it. A call one of them makes meanwhile
// waits here for the next daemon, because an agent told at once that nothing
// answers can use up its tries in seconds and end a turn with its work undone.

const (
	// recoveryBudget bounds how long a call refused with authority_recovering
	// is made again: the daemon recovers a lapsed lease on its next poll
	// (about a second), so a refusal that outlasts this is not recovery.
	recoveryBudget = 30 * time.Second
	// awayBudget bounds how long calls wait for a daemon that isn't there. A
	// first start on a new version backs up and upgrades the database before
	// it serves a run's socket: 2½ minutes for the one measured (#1453), and
	// more for a bigger database.
	awayBudget = 10 * time.Minute
	// newOutage is how long after the last failed try another one counts as a
	// new outage, with the whole of awayBudget to wait. It is well over the
	// longest delay between tries.
	newOutage = time.Minute
	// maxInterruptions is how often one call may have its connection broken
	// before it is given up on: a daemon that restarts breaks it once, and
	// one that breaks it every time would do so for ever.
	maxInterruptions = 3
)

// recoverySleep waits between tries; tests replace it.
var recoverySleep = func(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// awayClock tells one outage from the next; tests replace it.
var awayClock = time.Now

// outage is the daemon's absence as this process has seen it. The MCP server
// answers calls in turn, so those an agent makes together share one wait
// instead of each beginning its own when the one before gives up.
type outage struct {
	waited time.Duration
	tried  time.Time
}

// awayError is a call given up on because the daemon stayed away.
type awayError struct {
	waited time.Duration
	// maybeDone is whether an earlier try reached the daemon and broke off.
	maybeDone bool
	err       error
}

func (e *awayError) Unwrap() error { return e.err }
func (e *awayError) Error() string {
	did := "The call was not carried out."
	if e.maybeDone {
		did = "The daemon stopped while it was serving the call, so check whether it was carried out before you make it again."
	}
	return fmt.Sprintf("Open Conduit's daemon couldn't be reached for %s (%s). It may be restarting, and this is not a refusal. %s Hand your turn back as unfinished, saying what wasn't done", e.waited.Round(time.Second), awayReason(e.err), did)
}

// awayReason says what a try found in the daemon's place. It names no
// argument or credential.
func awayReason(err error) string {
	var errno syscall.Errno
	var api *client.Error
	switch {
	case errors.As(err, &api):
		return api.Message
	case errors.Is(err, client.ErrInterrupted):
		return client.ErrInterrupted.Error()
	case errors.As(err, &errno):
		return errno.Error()
	}
	return "nothing answers"
}

// daemonAway reports whether err is a daemon that isn't there to answer: its
// socket is missing or refuses the connection, it says it is still starting,
// or what forwards a container's calls can't reach it. None of them carried
// the request out. A socket this process may not open is not one of them.
func daemonAway(err error) bool {
	var api *client.Error
	if errors.As(err, &api) {
		return api.Code == client.CodeStarting || api.Code == extension.CodeToolbeltUnreachable
	}
	return errors.Is(err, client.ErrUnreachable) && (errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED))
}

func authorityRecovering(err error) bool {
	var api *client.Error
	return errors.As(err, &api) && api.Code == "authority_recovering"
}

// backoff is the delays between one call's tries.
type backoff struct{ next, waited time.Duration }

func (b *backoff) delay() time.Duration {
	d := max(b.next, 250*time.Millisecond)
	b.next = min(2*d, 4*time.Second)
	return d
}

// withRecovery makes one toolbelt request, and makes it again while the
// daemon can't answer it yet, reading the execution's credential afresh each
// time because the daemon that adopts this process replaces it:
//
//   - A refusal with authority_recovering says the request did not run because
//     the run's lease lapsed (the host slept or stalled) and recovery is
//     adopting this process: again until recoveryBudget is spent.
//   - A daemon that is away (daemonAway) is waited for until awayBudget is.
//   - A connection that broke before the answer (client.ErrInterrupted) is most
//     likely the daemon stopping, so it is waited for too. The request may have
//     run, so request must be safe to make again, or return another error.
//
// Any other answer or error is returned as it came, and ctx ending ends the
// waiting with the last one.
func (t *toolbelt) withRecovery(ctx context.Context, request func(*client.Client) error) error {
	var recovering, away backoff
	interruptions := 0
	for {
		c, err := t.client()
		if err != nil {
			return err
		}
		err = request(c)
		broke := errors.Is(err, client.ErrInterrupted)
		if broke {
			interruptions++
		}
		var delay time.Duration
		switch {
		case authorityRecovering(err):
			t.outage = outage{}
			if delay = recovering.delay(); recovering.waited+delay > recoveryBudget {
				return err
			}
			recovering.waited += delay
		case broke && interruptions < maxInterruptions, daemonAway(err):
			if gone := t.runEnded(); gone != nil {
				return gone
			}
			now := awayClock()
			if now.Sub(t.outage.tried) > newOutage {
				t.outage = outage{}
			}
			t.outage.tried = now
			if delay = away.delay(); t.outage.waited+delay > awayBudget {
				// Spent, so that the next call doesn't wait out what is left.
				t.outage.waited = awayBudget
				return &awayError{waited: awayBudget, maybeDone: interruptions > 0, err: err}
			}
			if t.outage.waited == 0 {
				fmt.Fprintf(t.errOut, "os: Open Conduit isn't answering (%s); waiting for it, for up to %s\n", oneLine(awayReason(err)), awayBudget)
			}
			t.outage.waited += delay
		default:
			t.outage = outage{}
			return err
		}
		if e := recoverySleep(ctx, delay); e != nil {
			return err
		}
	}
}

// runEnded is the error of a call whose execution ended while the daemon was
// away: the host removes the token file with the run, and the token this
// process may still hold in OS_TOKEN has nothing left to reach.
func (t *toolbelt) runEnded() error {
	path := t.env.Getenv("OS_TOKEN_FILE")
	if path == "" {
		return nil
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return errRunEnded(path)
	}
	return nil
}

func errRunEnded(path string) error {
	return fmt.Errorf("the toolbelt token file %s is gone: this execution has ended (timed out, cancelled or finished) and its toolbelt is closed; the run's history says why", path)
}

// toolbeltCall is one toolbelt call made through withRecovery, each try with
// callTimeout to answer in.
//
// Every try carries the same request ID. A builtin that changes something is
// given one when the caller gave none. An extension's operation isn't, because
// an ID changes what some of them do: one that answers with a credential
// refuses it, and others would no longer see that an agent has repeated itself.
// Such a call made again after a broken connection says so (Retry), and the
// host, which knows the operation, decides whether that is safe.
func (t *toolbelt) toolbeltCall(call client.ToolCall) (result client.ToolResult, err error) {
	if call.RequestID == "" && call.Operation != extension.ReadContext && extension.BuiltinOperation(call.Operation) {
		if call.RequestID, err = newRequestID(); err != nil {
			return result, err
		}
	}
	err = t.withRecovery(context.Background(), func(c *client.Client) (e error) {
		ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
		defer cancel()
		result, e = c.ToolbeltCall(ctx, call)
		if errors.Is(e, client.ErrInterrupted) && call.RequestID == "" {
			call.Retry = true
		}
		return e
	})
	return result, err
}

func newRequestID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", errors.New("no randomness for a request ID")
	}
	return "os-" + hex.EncodeToString(b), nil
}
