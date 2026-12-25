package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// diagnosis is what the daemon keeps of an active diagnostic beyond its
// code: since is when it took its current code; scope is the Scope its
// subject belongs to, when the reporter knew it; detail is a sentence safe
// to show an operator (configuration identifiers, never an error's text).
type diagnosis struct {
	since  time.Time
	scope  domain.ID
	detail string
}

// diagnosticsLimit bounds the diagnostics runtime_diagnostics lists.
const diagnosticsLimit = 20

// holdCode reports whether code is an ordinary hold rather than a failure:
// Work waiting its turn for capacity, started Work, a budget, a resource or
// the end of a drain, or Work held, or its scope disabled, since the pass chose
// it. Each has a check of its own (capacity, resource_holds, budgets,
// disabled_scopes) or shows on the Work (its hold), so runtime_diagnostics
// leaves them out and the log keeps them at INFO.
func holdCode(code string) bool {
	if _, ok := poolOfCode(code); ok {
		return true
	}
	switch code {
	case "container_capacity", "executor_capacity", "over_budget", "resource_held", "held", "draining", "scope_inactive", finishFirstCode:
		return true
	}
	return false
}

// unlistedKinds are diagnostic kinds runtime_diagnostics leaves out:
// telemetry's is one record that couldn't be made, with nothing that later
// succeeds to clear it, and the telemetry check reports the pipeline's
// health; audit's is cleared as soon as it is logged; an extension ingress
// refusal fails the extensions check, with its scope, owner and fix.
var unlistedKinds = map[string]bool{"telemetry": true, "audit": true, "extension_ingress": true}

// activeDiagnostic is one diagnostic runtime_diagnostics lists.
type activeDiagnostic struct {
	kind, id, code string
	diagnosis
}

// diagnosticsCheck lists the daemon's active runtime diagnostics other than
// holds: why an extension's ingress isn't registered, a source isn't read,
// Work isn't started or an Event isn't routed. Each item names the
// diagnostic's kind, subject, code, since when, and the Scope its subject
// belongs to, so an operator who can't read the daemon's log (a hosted
// workspace's owner) can still see what is wrong and where. An error's own
// text stays in the log: it may quote anything.
func (d *daemon) diagnosticsCheck(ctx context.Context) runtime.Check {
	check := runtime.Check{Name: "runtime_diagnostics", Status: runtime.CheckOK, Code: "none", Detail: "no runtime diagnostic is active"}
	active := d.activeDiagnostics()
	if len(active) == 0 {
		return check
	}
	total := len(active)
	if len(active) > diagnosticsLimit {
		active = active[:diagnosticsLimit]
	}
	d.resolveScopes(ctx, active)
	check.Status, check.Code = runtime.CheckWarn, "active"
	check.Detail = fmt.Sprintf("%d runtime diagnostic(s) active", total)
	if total > len(active) {
		check.Detail += fmt.Sprintf("; the %d oldest listed", len(active))
	}
	for _, a := range active {
		item := fmt.Sprintf("kind=%s id=%s code=%s since=%s", a.kind, orNone(a.id), a.code, a.since.UTC().Format(time.RFC3339))
		if a.scope != "" {
			item += " scope=" + string(a.scope)
		}
		if a.detail != "" {
			item += " detail=" + strconv.Quote(a.detail)
		}
		check.Items = append(check.Items, item)
	}
	return check
}

func orNone(id string) string {
	if id == "" {
		return "-"
	}
	return id
}

// activeDiagnostics are the reported diagnostics that aren't holds, oldest
// first.
func (d *daemon) activeDiagnostics() []activeDiagnostic {
	d.mu.Lock()
	var out []activeDiagnostic
	for key, code := range d.reported {
		if holdCode(code) {
			continue
		}
		kind, id, _ := strings.Cut(key, "\x00")
		if unlistedKinds[kind] {
			continue
		}
		about := d.diagnosed[key]
		if about.since.IsZero() {
			about.since = d.reportedAt[key]
		}
		out = append(out, activeDiagnostic{kind: kind, id: id, code: code, diagnosis: about})
	}
	d.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if !a.since.Equal(b.since) {
			return a.since.Before(b.since)
		}
		if a.kind != b.kind {
			return a.kind < b.kind
		}
		return a.id < b.id
	})
	return out
}

// resolveScopes fills in the Scope of each diagnostic whose reporter didn't
// know it: an ingress source's from its registration, and a per-record
// subject's (Work, execution, Wait or Event) from storage. A subject that
// can't be found (gone since, or a daemon-wide diagnostic) keeps none.
func (d *daemon) resolveScopes(ctx context.Context, active []activeDiagnostic) {
	var sources map[string]domain.ID
	records := false
	for _, a := range active {
		switch {
		case a.scope != "" || a.id == "":
		case a.kind == "ingress":
			if sources == nil && d.ingress != nil {
				sources = map[string]domain.ID{}
				if statuses, err := d.ingress.Inspect(ctx); err == nil {
					for _, s := range statuses {
						sources[s.Name] = s.Source.ScopeID
					}
				}
			}
		case reportedPerRecord[a.kind] || a.kind == "subscription":
			records = true
		}
	}
	for i, a := range active {
		if a.scope == "" && a.kind == "ingress" {
			active[i].scope = sources[a.id]
		}
	}
	if !records || d.coord == nil {
		return
	}
	_ = storage.View(ctx, d.coord, d.now(), func(tx storage.Tx) error {
		for i, a := range active {
			if a.scope == "" && a.id != "" && (reportedPerRecord[a.kind] || a.kind == "subscription") {
				active[i].scope = recordScope(tx, domain.ID(a.id))
			}
		}
		return nil
	})
}

// recordScope is the Scope of the Work, execution, Wait or Event id names,
// or empty when it is none of them.
func recordScope(tx storage.Tx, id domain.ID) domain.ID {
	work := func(id domain.ID) domain.ID {
		if w, err := tx.Work(id); err == nil {
			return w.ScopeID
		}
		return ""
	}
	if w, err := tx.Work(id); err == nil {
		return w.ScopeID
	} else if !errors.Is(err, storage.ErrNotFound) {
		return ""
	}
	if e, err := tx.Execution(id); err == nil {
		return work(e.WorkID)
	}
	if w, err := tx.Wait(id); err == nil {
		return work(w.WorkID)
	}
	if e, err := tx.Event(id); err == nil {
		return e.ScopeID
	}
	return ""
}

// ingressConflict is the detail of an ingress registration refused because
// its namespace or name is stored for another source.
func ingressConflict(err error) string {
	var conflict *runtime.IngressConflictError
	if !errors.As(err, &conflict) {
		return ""
	}
	if errors.Is(conflict.Err, runtime.ErrIngressNameTaken) {
		return fmt.Sprintf("the name %s is stored for namespace %s in scope %s", conflict.Name, conflict.Namespace, conflict.ScopeID)
	}
	return fmt.Sprintf("namespace %s belongs to scope %s (as %s)", conflict.Namespace, conflict.ScopeID, conflict.Name)
}
