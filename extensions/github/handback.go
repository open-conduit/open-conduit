package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Waking refused merges. A work_active refusal has its caller wait for the
// busy agent's next turn to end in review or done. That turn may never come:
// what held the merge may stop holding it with no turn at all (the agent's
// Work ends, or a release changes what counts as unread input it may act
// on), and the caller would wait for good (#1262). So the refusals on record
// (busy.go) are judged again, and a caller parked on an agent that has
// handed back is woken as if the turn it waits for had just ended.

// DependencyMetLoss is the declared loss limitation of a TypeDependencyMet
// the extension accepts itself.
const DependencyMetLoss = "accepted when an agent a refused merge waits on has already handed back; the refusal stays on record, so a lost one is accepted on the next pass"

// parkedOn records which busy agents the wait a refused turn registers is
// on. Without a refusal in this turn there is nothing to record.
func (t *Tools) parkedOn(ctx context.Context, b *bound, plan extension.WaitPlan) error {
	on := []string{}
	for _, d := range plan.Dependencies {
		var f dependencyFilter
		if d.Filter.Schema != SchemaFilter || json.Unmarshal(d.Filter.Data, &f) != nil || f.Item == "" || f.Since == nil || slices.Contains(on, f.Item) {
			continue
		}
		on = append(on, f.Item)
	}
	key := string(b.work.ID)
	return t.o.Store.Transact(ctx, storage.Guard{Now: t.o.Now()}, func(tx storage.Tx) error {
		data, err := tx.Get(busyNamespace, key)
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		var rec busyRecord
		if json.Unmarshal(data, &rec) != nil || rec.Execution != b.a.ExecutionID || rec.Trigger != b.a.TriggerID {
			return nil
		}
		rec.Parked, rec.On = true, on
		out, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		return tx.Put(busyNamespace, key, out)
	})
}

// waitOf is the active wait the refused turn itself registered, nil when it
// registered none or a later turn's has replaced it: the record is then
// history, and says nothing about what the Work waits for now.
func (r busyRecord) waitOf(waits []domain.Wait) *domain.Wait {
	w := activeWait(waits)
	if w == nil || w.ExecutionID != r.Execution || !slices.Contains(w.Match.Types, TypeDependencyMet) || len(w.Match.Keys) == 0 {
		return nil
	}
	var first time.Time
	for _, at := range r.Seen {
		if first.IsZero() || at.Before(first) {
			first = at
		}
	}
	if w.CreatedAt.Before(first) {
		return nil
	}
	for _, other := range waits {
		if other.ID != w.ID && !other.CreatedAt.Before(first) {
			return nil
		}
	}
	return w
}

// waitsOn are the agents the refused turn's wait is on, in order. A record
// from before that was kept waits on every agent it was refused for.
func (r busyRecord) waitsOn() []string {
	if r.Parked {
		return r.On
	}
	var out []string
	for item := range r.Seen {
		out = append(out, item)
	}
	slices.Sort(out)
	return out
}

// WakeRefused wakes each Work parked on a work_active refusal once an agent
// it waits on has handed back. One Work's failure doesn't keep the rest
// waiting.
func (t *Tools) WakeRefused(ctx context.Context) error {
	if t.o.Own == nil || t.o.Pending == nil {
		return nil
	}
	type parked struct {
		work    domain.Work
		wait    domain.Wait
		trigger domain.ID
		on      []string
	}
	var refused []parked
	var live []domain.Work
	if err := t.o.Store.Transact(ctx, storage.Guard{Now: t.o.Now()}, func(tx storage.Tx) error {
		refused, live = nil, nil
		rows, err := tx.List(busyNamespace, "")
		if err != nil || len(rows) == 0 {
			return err
		}
		if live, err = tx.LiveWorks(); err != nil {
			return err
		}
		for _, row := range rows {
			i := slices.IndexFunc(live, func(w domain.Work) bool { return string(w.ID) == row.Key })
			if i < 0 {
				// The Work is over, and its record with it.
				if err := tx.Delete(busyNamespace, row.Key); err != nil && !errors.Is(err, storage.ErrNotFound) {
					return err
				}
				continue
			}
			var rec busyRecord
			if live[i].State != domain.WorkWaiting || json.Unmarshal(row.Value, &rec) != nil {
				continue
			}
			waits, err := tx.ListWaits(live[i].ID)
			if err != nil {
				return err
			}
			if w := rec.waitOf(waits); w != nil && len(rec.waitsOn()) > 0 {
				refused = append(refused, parked{work: live[i], wait: *w, trigger: rec.Trigger, on: rec.waitsOn()})
			}
		}
		return nil
	}); err != nil {
		return err
	}
	var errs []error
	for _, r := range refused {
		for _, item := range r.on {
			label, back, err := t.itemHandedBack(ctx, r.work.ID, item, live)
			if err == nil && !back {
				continue
			}
			if err == nil {
				err = t.handedBackTo(ctx, r.work, r.wait, r.trigger, label)
			}
			if err != nil {
				errs = append(errs, err)
			}
			break
		}
	}
	return errors.Join(errs...)
}

// itemHandedBack reports whether every live Work but the waiter behind a
// busy item (busyItem) has handed back, and the condition that is then met.
// With none left there is no one to wait for, and no condition to name.
func (t *Tools) itemHandedBack(ctx context.Context, waiter domain.ID, item string, live []domain.Work) (label string, back bool, err error) {
	c, err := ParseCond(item + ":" + handedBack[0])
	if err != nil {
		return "", false, nil // not a record this version reads
	}
	heirs, err := t.heirsOf(ctx, c)
	if err != nil {
		return "", false, err
	}
	for _, w := range live {
		heir := slices.ContainsFunc(heirs, func(h domain.Work) bool { return h.ID == w.ID })
		if w.ID == waiter || string(w.ScopeID) != c.Project || !heir && !t.agentBehind(c, w) {
			continue
		}
		why, status, err := t.stillWorking(ctx, w)
		if err != nil || why != "" {
			return "", false, err
		}
		c.On = status
		label = c.String()
	}
	return label, true, nil
}

// heirsOf is the live Work that goes on with the PR c names in place of the
// finished Work that opened it (heirsInTx), in any repository c's project
// registers.
func (t *Tools) heirsOf(ctx context.Context, c Cond) (heirs []domain.Work, err error) {
	if c.Kind != CondPR {
		return nil, nil
	}
	sources := t.o.Sources()
	err = storage.View(ctx, t.o.Store, t.o.Now(), func(tx storage.Tx) error {
		heirs = nil
		for _, s := range sources {
			if s.Settings.Scope != c.Project {
				continue
			}
			more, err := heirsInTx(tx, domain.CorrelationKey{Source: s.Settings.Namespace, ExternalID: PullKey(c.Number())})
			if err != nil {
				return err
			}
			heirs = append(heirs, more...)
		}
		return nil
	})
	return heirs, err
}

// agentBehind reports whether w owns a key of the PR or issue c names, in
// any repository its scope registers. Work that succeeds a PR's opener owns
// none (heirsOf).
func (t *Tools) agentBehind(c Cond, w domain.Work) bool {
	for _, s := range t.o.Sources() {
		if s.Settings.Scope != string(w.ScopeID) {
			continue
		}
		for _, k := range w.CorrelationKeys {
			switch c.Kind {
			case CondPR:
				if n, ok := ParsePullRequestKey(k.ExternalID); k.Source == s.Settings.Namespace && (k.ExternalID == PullKey(c.Number()) || ok && n == c.Number()) {
					return true
				}
			case CondIssue:
				if n, _, ok := ParseIssueKey(k.ExternalID); ok && n == c.Number() && k.Source == s.Settings.TrackerNS {
					return true
				}
			}
		}
	}
	return false
}

// handedBackTo accepts, for the Work parked on wait, the Event a met
// condition delivers. A wait is woken once, so it is the wait's delivery.
func (t *Tools) handedBackTo(ctx context.Context, w domain.Work, wait domain.Wait, cause domain.ID, label string) error {
	sources := t.o.Sources()
	i := slices.IndexFunc(sources, func(s Source) bool { return s.Settings.Scope == string(w.ScopeID) })
	if i < 0 {
		return fmt.Errorf("github: no entry in %s to wake %s from", w.ScopeID, w.ID)
	}
	data, err := json.Marshal(map[string]string{"source_type": domain.TypeTurnEnded, "label": label})
	if err != nil {
		return err
	}
	at := t.o.Now().UTC()
	key := wait.Match.Keys[0]
	return t.o.Own(ctx, w.ScopeID, cause, domain.Event{Type: TypeDependencyMet, Source: sources[i].Settings.Namespace, DeliveryID: "handed-back/" + digest(string(wait.ID))[:32],
		WorkID: w.ID, CorrelationKey: &key, OccurredAt: at, ReceivedAt: at, Data: domain.Payload{Schema: SchemaDependencyMet, Data: data}})
}
