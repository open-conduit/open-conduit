package bootstrap

import (
	"context"
	"maps"
	"slices"
	"time"
)

// oversizedReportEvery is how often webhook requests refused for their size
// are logged and recorded as telemetry. Anyone who reaches the listener can
// send one, so they are counted, and each mount's are reported together:
// doctor has the count at once.
var oversizedReportEvery = time.Minute

// oversized is the requests to one webhook mount refused for their size
// since the last report.
type oversized struct {
	pkg     string
	limit   int64
	length  int64 // the largest any of them declared, -1 when none did
	refused int
	since   time.Time
}

// webhookOversized counts a request to mount, a webhook path pkg registered,
// whose body was over limit. The mount is all it is given of the request's
// path: what follows may be a token that is enough to send with (a schedule,
// webhook or SNS entry's URL). length is what the request declared, or -1.
func (d *daemon) webhookOversized(pkg, mount string, limit, length int64) {
	now := d.now()
	d.hooks.mu.Lock()
	defer d.hooks.mu.Unlock()
	d.hooks.oversizedCount++
	d.hooks.oversizedLast = mount
	o := d.hooks.oversized[mount]
	if o == nil {
		if d.hooks.oversized == nil {
			d.hooks.oversized = map[string]*oversized{}
		}
		o = &oversized{pkg: pkg, length: -1, since: now}
		d.hooks.oversized[mount] = o
	}
	o.limit, o.length = limit, max(o.length, length)
	o.refused++
}

// takeOversized takes the mounts whose report is due: once
// oversizedReportEvery has passed since the first refusal it counts, or now
// when all is set (the daemon is stopping). The report waits so that it can
// count them: one made at the first refusal would say 1, and nothing would
// say how many followed.
func (d *daemon) takeOversized(all bool) map[string]*oversized {
	now := d.now()
	due := map[string]*oversized{}
	d.hooks.mu.Lock()
	defer d.hooks.mu.Unlock()
	for mount, o := range d.hooks.oversized {
		//duty:oversized_report
		if all || now.Sub(o.since) >= oversizedReportEvery {
			due[mount] = o
			delete(d.hooks.oversized, mount)
		}
	}
	return due
}

// reportOversized logs and records due, a report for each mount.
func (d *daemon) reportOversized(ctx context.Context, due map[string]*oversized) {
	for _, mount := range slices.Sorted(maps.Keys(due)) {
		o := due[mount]
		about := []any{"extension", o.pkg, "path", mount, "limit", o.limit, "refused", o.refused}
		props := map[string]any{"extension": o.pkg, "path": mount, "limit": o.limit, "refused": o.refused}
		if o.length >= 0 {
			about = append(about, "length", o.length)
			props["length"] = o.length
		}
		d.log.Warn("webhook requests refused: body over the extension's limit", about...)
		d.capture(ctx, "webhooks.body_too_large", props)
	}
}
