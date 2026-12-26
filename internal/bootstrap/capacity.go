package bootstrap

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// jobPool is the capacity pool of job executors (#13): settings.concurrency
// bounds agent turns (and any executor not listed here) and
// settings.job_concurrency bounds these, so neither can starve the other.
const jobPool = protocol.PoolJobs

// capacitySource is the Annotation source of a Work's capacity wait; WorkLabel
// never names Work by it.
const capacitySource = "runtime"

// capacityCode is the diagnostic code of a start held back by a pool, named
// after the setting that bounds it.
func capacityCode(err *runtime.CapacityError) string {
	switch err.Pool {
	case runtime.GlobalPool:
		return "capacity_concurrency"
	case jobPool:
		return "capacity_job_concurrency"
	case "scope":
		return "capacity_scope"
	}
	return "capacity"
}

// capacityLabel names a pool by its setting and what it bounds.
func capacityLabel(pool string) string {
	switch pool {
	case runtime.GlobalPool:
		return "agent turns (settings.concurrency)"
	case jobPool:
		return "jobs (settings.job_concurrency)"
	}
	return pool
}

// finishFirstCode is the diagnostic code of new Work that waits for its
// scope's started Work (a scope's finish_first).
const finishFirstCode = "finish_first"

// behindText says how many started Work new Work waits for.
func behindText(n int) string {
	return fmt.Sprintf("waiting for started Work to catch up: %d with unread input (finish_first)", n)
}

// waitingBehind is the new Work the last pass of starts left waiting for
// started Work, with how many it waits for.
func (d *daemon) waitingBehind() map[domain.ID]int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return maps.Clone(d.behind)
}

func poolOfCode(code string) (string, bool) {
	switch code {
	case "capacity_concurrency":
		return runtime.GlobalPool, true
	case "capacity_job_concurrency":
		return jobPool, true
	}
	return "", strings.HasPrefix(code, "capacity")
}

func usageText(u runtime.PoolUsage) string {
	if u.Limit == 0 {
		return fmt.Sprintf("%s %d running, unbounded", capacityLabel(u.Pool), u.Running)
	}
	return fmt.Sprintf("%s %d/%d running", capacityLabel(u.Pool), u.Running, u.Limit)
}

// heldBack is the Work whose last start a capacity limit held back, with the
// pool whose limit it was ("" for a scope's).
func (d *daemon) heldBack() map[domain.ID]string {
	d.mu.Lock()
	defer d.mu.Unlock()
	waiting := map[domain.ID]string{}
	for key, code := range d.reported {
		kind, id, _ := strings.Cut(key, "\x00")
		if pool, ok := poolOfCode(code); kind == "start" && ok {
			waiting[domain.ID(id)] = pool
		}
	}
	return waiting
}

// readHeldBack is heldBack with one reading of capacity that covers it: the
// refusals say only which pool each Work needs, and everything said of its
// wait comes from the reading. Work no longer ready is left out.
func (d *daemon) readHeldBack(ctx context.Context) (*runtime.CapacityReading, map[domain.ID]string, error) {
	waiting := d.heldBack()
	reading, err := d.current.Load().scheduler.ReadCapacity(ctx, slices.Collect(maps.Keys(waiting))...)
	if err != nil {
		return nil, nil, err
	}
	maps.DeleteFunc(waiting, func(id domain.ID, _ string) bool { return !reading.Ready(id) })
	return reading, waiting, nil
}

// readBehind is waitingBehind without the Work no longer ready.
func (d *daemon) readBehind(ctx context.Context) (map[domain.ID]int, error) {
	behind := d.waitingBehind()
	if len(behind) == 0 {
		return nil, nil
	}
	reading, err := d.current.Load().scheduler.ReadCapacity(ctx, slices.Collect(maps.Keys(behind))...)
	if err != nil {
		return nil, err
	}
	maps.DeleteFunc(behind, func(id domain.ID, _ int) bool { return !reading.Ready(id) })
	return behind, nil
}

// waitText says why ready Work that needs pool isn't running, from one
// reading: the limit that is reached or, when none is, that there is room and
// a later pass will start it.
func waitText(r *runtime.CapacityReading, work domain.ID, pool string) string {
	turn := "waiting for its turn"
	for _, u := range r.Usage() {
		if pool == "" || u.Pool != pool {
			continue
		}
		if u.Limit > 0 && u.Running >= u.Limit {
			return "limit reached: " + usageText(u)
		}
		turn += ": " + usageText(u)
	}
	if full, ok := r.ScopeFull(work); ok {
		return scopeFullText(full)
	}
	return turn
}

// scopeFullText says which of a scope's limits a start waits for. An ordinary
// turn is told of the scope's finishing slots, which would otherwise look free.
func scopeFullText(full runtime.CapacityError) string {
	switch {
	case full.FinishingSlots == 0:
		return fmt.Sprintf("limit reached: its scope (limits.concurrency) %d/%d running", full.Running, full.Max)
	case full.Finishing:
		return fmt.Sprintf("limit reached: its scope (limits.concurrency with limits.finishing_slots) %d/%d running", full.Running, full.Limit())
	}
	return fmt.Sprintf("limit reached: its scope (limits.concurrency) %d/%d running; limits.finishing_slots lets %d more run, only to finish started Work", full.Running, full.Max, full.FinishingSlots)
}

// capacityCheck reports each pool's running attempts against its limit and
// the Work waiting for one, with the limit holding it back.
func (d *daemon) capacityCheck(ctx context.Context) runtime.Check {
	check := runtime.Check{Name: "capacity", Status: runtime.CheckOK, Code: "ok"}
	reading, waiting, err := d.readHeldBack(ctx)
	var behind map[domain.ID]int
	if err == nil {
		behind, err = d.readBehind(ctx)
	}
	if err != nil {
		check.Status, check.Code, check.Detail = runtime.CheckWarn, "storage_unavailable", "running attempts could not be counted"
		return check
	}
	var parts []string
	for _, u := range reading.Usage() {
		parts = append(parts, usageText(u))
	}
	check.Detail = strings.Join(parts, "; ")
	for _, id := range slices.Sorted(maps.Keys(waiting)) {
		check.Status, check.Code = runtime.CheckInfo, "waiting"
		check.Items = append(check.Items, string(id)+": "+waitText(reading, id, waiting[id]))
	}
	for _, id := range slices.Sorted(maps.Keys(behind)) {
		check.Status, check.Code = runtime.CheckInfo, "waiting"
		check.Items = append(check.Items, string(id)+": "+behindText(behind[id]))
	}
	if n := len(waiting); n > 0 {
		check.Detail += fmt.Sprintf("; %d Work waiting for capacity", n)
	}
	if n := len(behind); n > 0 {
		check.Detail += fmt.Sprintf("; %d new Work waiting for started Work to catch up", n)
	}
	return check
}

// capacityPools reports each pool for GET /v1/capacity from the scheduler's
// own accounting: the agent pool as "agents", the job pool as "jobs".
func (d *daemon) capacityPools(ctx context.Context) ([]management.Pool, error) {
	reading, held, err := d.readHeldBack(ctx)
	if err != nil {
		return nil, err
	}
	waiting := map[string]int{}
	for _, pool := range held {
		waiting[pool]++
	}
	usage := reading.Usage()
	out := make([]management.Pool, 0, len(usage))
	for _, u := range usage {
		p := management.Pool{Name: u.Pool, Limit: u.Limit, InUse: u.Running, Waiting: waiting[u.Pool]}
		switch u.Pool {
		case runtime.GlobalPool:
			p.Name, p.Setting = "agents", "settings.concurrency"
			if d.policy != nil {
				p.Ceiling = d.policy.Limits.Concurrency
			}
		case jobPool:
			p.Setting = "settings.job_concurrency"
			if d.policy != nil {
				p.Ceiling = d.policy.Limits.JobConcurrency
			}
		}
		out = append(out, p)
	}
	return out, nil
}

// queuedCode reports whether a start kept back with code only waits its turn:
// it is made by itself once there is room, with nothing for anyone to change.
func queuedCode(code string) bool {
	if _, ok := poolOfCode(code); ok {
		return true
	}
	switch code {
	case finishFirstCode, "container_capacity", "executor_capacity":
		return true
	}
	return false
}

// startDelay is why ready Work hasn't started: its scope isn't enabled, or what
// held its last start back, as a diagnostic code. text says it to an operator,
// "" when the code is all there is to say. No code: nothing is known to keep
// the Work back.
func (d *daemon) startDelay(ctx context.Context, w domain.Work) (code, text string, err error) {
	if w.State != domain.WorkReady {
		return "", "", nil
	}
	scope := runtime.ScopeActive
	if err := storage.View(ctx, d.coord, d.now(), func(tx storage.Tx) (e error) { scope, e = runtime.ScopeHoldingInTx(tx, w); return e }); err != nil {
		return "", "", err
	}
	if scope != runtime.ScopeActive {
		return errorCode(runtime.ErrScopeInactive), scope.Waiting(), nil
	}
	if n := d.waitingBehind()[w.ID]; n > 0 {
		return finishFirstCode, behindText(n), nil
	}
	code = d.reportedCode("start", string(w.ID))
	switch code {
	case noToolbeltCode:
		return code, "its binding requires a toolbelt and the daemon has none to give: " + d.noOS, nil
	case runtime.DiagnosticExtensionNotRunning:
		return code, d.reportedDetail("start", string(w.ID)), nil
	}
	pool, ok := poolOfCode(code)
	if !ok {
		return code, "", nil
	}
	reading, err := d.current.Load().scheduler.ReadCapacity(ctx, w.ID)
	if err != nil || !reading.Ready(w.ID) {
		return "", "", err
	}
	return code, waitText(reading, w.ID, pool), nil
}

// capacityAnnotation says what ready Work waits for now: its scope to be
// enabled or, when a limit, its scope's started Work, a missing toolbelt or an
// extension that isn't running held its last start back, that.
func (d *daemon) capacityAnnotation(ctx context.Context, w domain.Work) []management.Annotation {
	_, text, err := d.startDelay(ctx, w)
	if err != nil || text == "" {
		return nil
	}
	return []management.Annotation{{Source: capacitySource, Name: "waiting", Value: text}}
}
