package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Drift. A call checks the tool it is for, so a tool the server changed is
// noticed only once an agent is refused it. The look task asks each entry's
// server what it offers while the daemon is up, and doctor reports what it
// last saw; doctor's deep check asks now. The task names no time it has to
// run by, so a stopped daemon is never started to look.

const (
	// LookTask is the task that looks at what the servers offer.
	LookTask = Name + "-look"
	// LooksNamespace holds what it last saw, by entry (lookKey).
	LooksNamespace = Name + ".looks"
)

// lookWait bounds asking one server, so that an entry whose server hangs
// doesn't use up the time doctor gives the check.
var lookWait = 15 * time.Second

// lookRecord is what the bridge last saw of an entry's server: when it last
// listed what it offers, how that differed from the config with Digest, and
// why it couldn't be asked since, if it couldn't.
type lookRecord struct {
	Digest   string    `json:"digest"`
	At       time.Time `json:"at,omitzero"`
	Changes  []Change  `json:"changes,omitempty"`
	Problem  string    `json:"problem,omitempty"`
	FailedAt time.Time `json:"failed_at,omitzero"`
}

func lookKey(scope domain.ID, entry string) string { return hashParts(string(scope), entry)[:32] }

// look lists what an entry's server offers through the entry's own session.
// Listing changes nothing, so a session that has gone stale since it was
// last used, as a remote server's may, is opened again and asked once more.
func (b *Bridge) look(ctx context.Context, h Host, c Call, cfg Config) (listing, error) {
	secrets, err := resolve(ctx, h, c, cfg)
	if err != nil {
		return listing{}, err
	}
	for again := true; ; again = false {
		s, err := b.session(ctx, h, c, cfg, secrets)
		if err != nil {
			return listing{}, err
		}
		l, err := s.list(ctx)
		if err == nil {
			return l, nil
		}
		b.drop(c, s)
		if !again || ctx.Err() != nil {
			return listing{}, refuse("server_unavailable", "the MCP server didn't list what it offers: "+limit(err.Error()))
		}
	}
}

// lookedAt is one entry of the generation, for the look task and doctor.
type lookedAt struct {
	c   Call
	cfg Config
}

func (l lookedAt) name() string { return string(l.c.Scope) + ": " + l.c.Entry }

// looks are the generation's entries, by scope and name.
func (b *Bridge) looks() []lookedAt {
	b.mu.Lock()
	entries := maps.Clone(b.entries)
	b.mu.Unlock()
	var out []lookedAt
	for _, k := range slices.Sorted(maps.Keys(entries)) {
		scope, name, _ := strings.Cut(k, "\x00")
		if cfg, ok := parseQuiet(entries[k]); ok {
			out = append(out, lookedAt{Call{Type: entries[k].typ, Entry: name, Scope: domain.ID(scope), Config: entries[k].config}, cfg})
		}
	}
	return out
}

// running reports whether the entry's session is open.
func (b *Bridge) running(c Call) bool {
	b.mu.Lock()
	es := b.sessions[sessionKey(c.Scope, c.Entry)]
	b.mu.Unlock()
	return es != nil && es.started() != nil
}

// Look asks each entry's server what it offers and keeps how that differs
// from what the entry pins. A stdio server that isn't running is left alone,
// since asking would start it; start has it asked too. It forgets the entries
// the generation no longer has.
func (b *Bridge) Look(ctx context.Context, h EventHost, start bool) error {
	entries := b.looks()
	var wg sync.WaitGroup
	errs := make([]error, len(entries))
	keep := map[string]bool{}
	for i, e := range entries {
		key := lookKey(e.c.Scope, e.c.Entry)
		keep[key] = true
		if e.c.Type == StdioType && !start && !b.running(e.c) {
			continue
		}
		wg.Go(func() {
			cx, cancel := context.WithTimeout(ctx, min(lookWait, time.Duration(e.cfg.timeout())*time.Second))
			defer cancel()
			l, err := b.look(cx, h, e.c, e.cfg)
			if ctx.Err() != nil {
				return // stopping: it says nothing of the server
			}
			errs[i] = h.Update(ctx, LooksNamespace, key, func(old []byte, _ bool) ([]byte, error) {
				now := b.o.Now().UTC()
				r := lookRecord{Digest: digest(e.c.Type, e.c.Config), At: now}
				if err != nil {
					var last lookRecord
					if json.Unmarshal(old, &last) == nil && last.Digest == r.Digest {
						r = last
					} else {
						r.At = time.Time{}
					}
					r.Problem, r.FailedAt = limit(reasonOf(err)), now
					return json.Marshal(r)
				}
				for _, c := range changes(e.cfg, l) {
					// The words are the probe's to show; doctor names them.
					c.Approved, c.Current = nil, nil
					r.Changes = append(r.Changes, c)
				}
				return json.Marshal(r)
			})
		})
	}
	wg.Wait()
	rows, err := h.List(ctx, LooksNamespace, "")
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, row := range rows {
		if !keep[row.Key] {
			errs = append(errs, h.Update(ctx, LooksNamespace, row.Key, func([]byte, bool) ([]byte, error) { return nil, nil }))
		}
	}
	return errors.Join(errs...)
}

// CheckTools is doctor's mcp-tools check: for each entry, what the last look
// at its server found changed. It asks no server. It fails when a tool or
// event an entry takes has been reworded or removed, since calls to it are
// refused.
func (b *Bridge) CheckTools(ctx context.Context, h EventHost) (string, error) {
	return b.checkTools(ctx, h, false)
}

// CheckToolsNow is doctor's deep mcp-tools-drift check: it asks every
// entry's server now, and fails too when one can't be asked.
func (b *Bridge) CheckToolsNow(ctx context.Context, h EventHost) (string, error) {
	if err := b.Look(ctx, h, true); err != nil {
		return "what the MCP servers offer couldn't be recorded", err
	}
	return b.checkTools(ctx, h, true)
}

func (b *Bridge) checkTools(ctx context.Context, h EventHost, now bool) (string, error) {
	entries := b.looks()
	if len(entries) == 0 {
		return "no MCP entries are configured", nil
	}
	var items []string
	var drifted, failed error
	for _, e := range entries {
		var r lookRecord
		raw, _, err := h.Get(ctx, LooksNamespace, lookKey(e.c.Scope, e.c.Entry))
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			items = append(items, e.name()+": unreadable")
			failed = errors.New("what an MCP server offers couldn't be read")
			continue
		}
		if err != nil || json.Unmarshal(raw, &r) != nil || r.Digest != digest(e.c.Type, e.c.Config) {
			r = lookRecord{}
		}
		var line string
		var changed bool
		switch {
		case !r.At.IsZero():
			line, changed = r.describe()
		case r.Problem != "":
			line = "not looked at yet"
		case e.c.Type == StdioType:
			line = "not looked at yet: its server isn't running, and doctor --check-secrets starts it"
		default:
			line = "not looked at yet"
		}
		if changed {
			drifted = errors.New("an MCP server has changed a tool or event since it was approved")
		}
		if r.Problem != "" {
			line += "; it couldn't be asked at " + stamp(r.FailedAt) + ": " + r.Problem
			if now {
				failed = errors.New("an MCP server couldn't be asked what it offers")
			}
		}
		items = append(items, e.name()+": "+line)
	}
	out := strings.Join(items, "; ")
	if drifted != nil {
		return out + ". Calls to a changed tool are refused as drifted: compare it with open-conduit extension probe mcp.server scope=SCOPE entry=ENTRY, then update the entry", drifted
	}
	return out, failed
}

// describe is a look in a line, and whether it found something the entry
// takes changed.
func (r lookRecord) describe() (string, bool) {
	names := map[string][]string{}
	drifted := false
	for _, c := range r.Changes {
		drifted = drifted || c.drifts()
		n := shown(c.Name)
		if c.Kind == KindEvent {
			n += " (event)"
		}
		names[c.Change] = append(names[c.Change], n)
	}
	var parts []string
	for _, p := range []struct{ change, says string }{{ChangeReworded, "the server has reworded "}, {ChangeRemoved, "the server no longer offers "}} {
		if len(names[p.change]) > 0 {
			parts = append(parts, p.says+several(names[p.change]))
		}
	}
	if !drifted {
		parts = append(parts, "as approved")
	}
	if more := names[ChangeAdded]; len(more) > 0 {
		parts = append(parts, "it also offers "+several(more))
	}
	return strings.Join(parts, ", ") + " (looked at " + stamp(r.At) + ")", drifted
}

// several lists names, and how many more there are past the first few.
func several(names []string) string {
	const most = 8
	if len(names) <= most {
		return strings.Join(names, ", ")
	}
	return strings.Join(names[:most], ", ") + fmt.Sprintf(" and %d more", len(names)-most)
}

// shown is a server's name for something, quoted unless it is a plain one: it
// is the server's text in the operator's report.
func shown(name string) string {
	if extension.OperationName(strings.ToLower(name)) {
		return name
	}
	return strconv.Quote(extension.Clip(name, 80))
}
