package bootstrap

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"sync/atomic"

	"github.com/open-conduit/open-conduit/internal/runtime"
)

// accountKey is what the IDs of the accounts executors sign in with are made
// with. It comes from the cursor key, so it outlives this process, and on
// shared state a takeover, and is no key that signs anything else.
func accountKey(cursorKey []byte) []byte {
	mac := hmac.New(sha256.New, cursorKey)
	mac.Write([]byte("open-conduit account ids v1"))
	return mac.Sum(nil)
}

// inContainer reports whether state's binding runs in a container. One whose
// container can't be read counts as one: its launch fails on that.
func (d *daemon) inContainer(state runtime.AttemptState) bool {
	desc, err := d.configs.Container(state)
	return err != nil || desc != nil
}

// limitRecheck is the one RecheckLimits under way.
type limitRecheck struct{ running atomic.Bool }

// recheckLimits looks, off the loop, for Work held at a usage limit or for an
// outage whose credential was replaced meanwhile, or for a secret stored since,
// and starts it. It waits on executors and secret stores.
func (d *daemon) recheckLimits(ctx context.Context, c *components) {
	//duty:limit_recheck
	if !c.scheduler.LimitsDue() || !d.limitRecheck.running.CompareAndSwap(false, true) {
		return
	}
	d.goSafe("limit_recheck", func() {
		defer d.limitRecheck.running.Store(false)
		released, err := c.scheduler.RecheckLimits(ctx)
		if ctx.Err() == nil {
			d.report("limit_recheck", "", errorCode(err))
		}
		for _, id := range released {
			d.log.Info("work no longer held: a credential it needs was stored or replaced", "work", string(id))
		}
		if len(released) > 0 {
			d.poke()
		}
	})
}
