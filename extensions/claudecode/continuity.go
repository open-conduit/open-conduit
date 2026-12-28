package claudecode

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
	"github.com/open-conduit/open-conduit/storage"
)

// Continuity is private to this executor: session identifiers, the
// resume-versus-fresh choice, the handoff note and attachment state, keyed by
// Work ID in the executor's namespaced coordination KV. Core never reads it,
// and no runtime API carries any of it. Records written while the handoff
// experiment ran may still carry its trial and feedback fields; they are
// ignored.

// pendingTurn is the continuity decision for a segment in flight. It is
// recorded before launch, so a restart reuses the same decision.
type pendingTurn struct {
	Execution domain.ID `json:"execution"`
	Segment   string    `json:"segment"`
	Session   string    `json:"session"`
	Kind      turnKind  `json:"kind"`
	// Reason is why a handoff turn is one (handoffCold, handoffSize or
	// handoffMissing).
	Reason    string    `json:"reason,omitempty"`
	StartedAt time.Time `json:"started_at"`
}

// attachInfo is what an operator needs to attach to the Work's session.
type attachInfo struct {
	Dir string `json:"dir"`
	// RealDir is Dir with its links resolved, which is the path claude files
	// the transcript under. Once Dir has moved away it can't be worked out.
	RealDir        string   `json:"real_dir,omitempty"`
	Binary         string   `json:"binary"`
	Model          string   `json:"model"`
	PermissionMode string   `json:"permission_mode"`
	PluginDir      string   `json:"plugin_dir,omitempty"`
	ExtraArgs      []string `json:"extra_args,omitempty"`
	// Container says the session ran in a container: attach runs in one
	// too (`open-conduit container attach`), never on the host.
	Container bool `json:"container,omitempty"`
}

// record is a Work's private continuity.
type record struct {
	Work         domain.ID `json:"work"`
	Scope        domain.ID `json:"scope"`
	Session      string    `json:"session,omitempty"`
	PastSessions []string  `json:"past_sessions,omitempty"`
	// Turns counts turns that ended with a status.
	Turns int `json:"turns"`
	// Handoff is the last turn's note to a fresh session.
	Handoff string `json:"handoff,omitempty"`
	// LastState is the status the last turn ended with, empty when it ended
	// without one or someone has attached to the session since.
	LastState   string     `json:"last_state,omitempty"`
	LastEndedAt *time.Time `json:"last_ended_at,omitempty"`
	// LastContext is the session's context, in tokens, when its last turn
	// ended (0 when unknown).
	LastContext int64 `json:"last_context,omitempty"`
	// Limited says the last turn stopped at a usage limit, or because the
	// model provider didn't answer, partway through: the next one carries on
	// in the same session, however long that took.
	Limited bool `json:"limited,omitempty"`
	// Totals are the session's cumulative totals at its latest result;
	// AppliedBase the totals the latest applied turn was measured against,
	// so applying that turn again yields the same per-turn delta.
	Totals      *Totals      `json:"totals,omitempty"`
	AppliedBase *Totals      `json:"applied_base,omitempty"`
	Applied     string       `json:"applied,omitempty"`
	Pending     *pendingTurn `json:"pending,omitempty"`
	// By is the segment that last recorded its turn, at its launch or end.
	By     writer      `json:"by"`
	Attach *attachInfo `json:"attach,omitempty"`
	// Taken are the inputs turns took in and then failed, since the last turn
	// that ended. The session has them, and core presents them to
	// no later attempt, so a fresh session is shown them again.
	Taken []domain.Event `json:"taken,omitempty"`
	// Playbook is the playbook a session is known to have, nil when none is.
	Playbook *heldPlaybook `json:"playbook,omitempty"`
	// Additions are the project's additions to it that a session has, in the
	// message of a turn since it was last compacted, nil when none are known.
	Additions *heldPlaybook `json:"additions,omitempty"`
}

// heldPlaybook is a playbook a session has: its system prompt was recorded with
// it, or a message gave it and every launch since that one has put it in the
// system prompt. claude resumes a session on the system prompt it recorded, and
// takes the launch's own only when it compacts, so the session has the playbook
// whichever happened.
type heldPlaybook struct {
	Session string `json:"session"`
	// Digest is of the system prompt's text (systemPlaybook), or of the
	// additions' (projectAdditions).
	Digest string `json:"digest"`
}

// has says that a turn needn't be given the playbook of that digest: it starts
// the session, whose system prompt will have it, or the session is known to.
func (rec record) has(d decision, digest string) bool {
	if digest == "" {
		return false
	}
	return !d.Resume || rec.Playbook != nil && *rec.Playbook == heldPlaybook{Session: d.Session, Digest: digest}
}

// hasAdditions says that a turn needn't be given the project's additions of that
// digest: the session it resumes is known to have them.
func (rec record) hasAdditions(d decision, digest string) bool {
	return d.Resume && rec.Additions != nil && *rec.Additions == heldPlaybook{Session: d.Session, Digest: digest}
}

// writer orders the segments that record a Work's turns: by attempt, then by
// the lease epoch the attempt was held under. The lease alone can't order
// them, because a turn its host stopped (an interrupt, a deadline) records
// its end after its execution, and with it the lease, has ended.
type writer struct {
	Attempt uint32 `json:"attempt,omitempty"`
	Epoch   uint64 `json:"epoch,omitempty"`
}

func (w writer) before(o writer) bool {
	return w.Attempt < o.Attempt || w.Attempt == o.Attempt && w.Epoch < o.Epoch
}

const (
	workPrefix = "work/"
	// limitGrace is how long after the usage limit lifts a turn it stopped
	// runs again.
	limitGrace = 2 * time.Minute
)

// limitHint is the retry hint for a turn a usage limit stopped, with the
// reset claude gave (nil when it did not say), for a host that doesn't hold
// Work at its account's limit (extension.Result.Limit).
func limitHint(reset *time.Time) *extension.RetryHint {
	if reset == nil {
		return &extension.RetryHint{}
	}
	lifts := reset.Add(limitGrace)
	return &extension.RetryHint{ResetAt: &lifts}
}

func workKey(id domain.ID) string { return workPrefix + string(id) }

func getJSON(tx storage.Tx, ns, key string, v any) (bool, error) {
	b, err := tx.Get(ns, key)
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, json.Unmarshal(b, v)
}

func putJSON(tx storage.Tx, ns, key string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return tx.Put(ns, key, b)
}

// guard fences a continuity write with the attempt's lease when there is one,
// so a superseded epoch cannot change a Work's continuity.
func (e *Executor) guard(execution domain.ID, lease domain.Lease) storage.Guard {
	g := storage.Guard{Now: e.o.Now()}
	if execution != "" && lease.Owner != "" {
		g.Lease = &domain.LeaseRef{ExecutionID: execution, Owner: lease.Owner, Epoch: lease.Epoch}
	}
	return g
}

// transactEnd runs fn, which records the end of rn's segment, under the
// attempt's lease. A turn the host stopped has none left, as its execution
// ended first; it may still record its end when nothing has taken the
// attempt over since, and fn leaves alone what a later attempt recorded. A
// lease that expired or passed to a later epoch while the attempt runs is
// storage.ErrLeaseLost: whoever holds the attempt settles the segment.
func (e *Executor) transactEnd(ctx context.Context, rn *run, now time.Time, fn func(storage.Tx, writer) error) error {
	rn.mu.Lock()
	lease, by := domain.Lease{Owner: rn.leaseOwner, Epoch: rn.epoch}, writer{Attempt: rn.attempt, Epoch: rn.epoch}
	rn.mu.Unlock()
	g := e.guard(rn.id, lease)
	g.Now = now
	err := e.o.Store.Transact(ctx, g, func(tx storage.Tx) error { return fn(tx, by) })
	if g.Lease == nil || !errors.Is(err, storage.ErrLeaseLost) {
		return err
	}
	return e.o.Store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		x, err := tx.Execution(rn.id)
		switch {
		case errors.Is(err, storage.ErrNotFound):
			// Its scope is hidden from the package, so nothing can say more:
			// the record's own order decides.
		case err != nil:
			return err
		case x.State == domain.ExecutionRunning || x.Lease.Epoch != lease.Epoch:
			return storage.ErrLeaseLost
		}
		return fn(tx, by)
	})
}

func (e *Executor) loadRecord(tx storage.Tx, w domain.Work) (record, error) {
	rec := record{Work: w.ID, Scope: w.ScopeID}
	_, err := getJSON(tx, e.o.Namespace, workKey(w.ID), &rec)
	return rec, err
}

// lastRecord is the Work's record as its last turn left it, read under the
// attempt's lease.
func (e *Executor) lastRecord(ctx context.Context, r extension.RunRequest) (rec record, err error) {
	err = e.o.Store.Transact(ctx, e.guard(r.Execution.ID, r.Execution.Lease), func(tx storage.Tx) (err error) {
		rec, err = e.loadRecord(tx, r.Work)
		return err
	})
	return rec, err
}

// sessions are those the next turn may go on with (decide).
func (rec record) sessions() []string {
	var out []string
	if rec.Session != "" {
		out = append(out, rec.Session)
	}
	if p := rec.Pending; p != nil && p.Session != "" && p.Session != rec.Session {
		out = append(out, p.Session)
	}
	return out
}

// newSession makes a random UUID, as claude --session-id wants.
func newSession() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// kept are the session's files' names: every session the record tells of, in
// the directory claude keeps its state in now.
func (rec record) kept(configDir string) []modelprovider.Session {
	var out []modelprovider.Session
	for _, id := range slices.Concat(rec.PastSessions, rec.sessions()) {
		out = append(out, modelprovider.Session{ID: id, Home: configDir})
	}
	return out
}

// decision is how one segment continues the Work's conversation.
// Why a turn hands off to a fresh session (decision.Reason).
const (
	handoffCold    = "cold"
	handoffSize    = "size"
	handoffMissing = "missing"
)

type decision struct {
	Session string
	Resume  bool
	Kind    turnKind
	// Reason is why a handoff turn is one.
	Reason string
	// Reused means an earlier undone decision was taken over.
	Reused bool
}

// decide chooses resume or fresh for a new segment. A session that has run
// before is resumed, even when its first turn never ended. A large one (the
// last turn ended with more than handoff_tokens of context) starts a fresh
// session from the last turn's note, since a small new cache soon costs less
// than reading the large one on every call. A cold one (the last turn ended
// more than handoff_minutes ago, so its prompt cache has expired) follows
// cold_turns: "handoff" starts a fresh session from the note, "resume"
// resumes it. A session that never got as far as being written always starts
// afresh from the note, and one a usage limit or an outage stopped partway
// through a turn is resumed however large or cold it is: the note is from before
// that turn. One that left no note is resumed as well, unless its last turn
// left nothing pending: a daily job that never has anything to pass on would
// otherwise pay for every day before it, for ever (#1986).
func (e *Executor) decide(rec record, cfg Config, now time.Time, exists func(string) bool) decision {
	if p := rec.Pending; p != nil && p.Session != "" {
		return decision{Session: p.Session, Resume: exists(p.Session), Kind: p.Kind, Reason: p.Reason, Reused: true}
	}
	d := decision{Session: rec.Session, Kind: kindEvents}
	if rec.Turns == 0 {
		d.Kind = kindStart
	}
	if d.Session == "" {
		d.Session = newSession()
		return d
	}
	d.Resume = exists(d.Session)
	switch {
	case rec.Turns == 0 || strings.TrimSpace(rec.Handoff) == "" && !settled(rec.LastState):
	case !d.Resume:
		d.Reason = handoffMissing
	case rec.Limited:
	case cfg.HandoffTokens != nil && *cfg.HandoffTokens > 0 && rec.LastContext > *cfg.HandoffTokens:
		d.Reason = handoffSize
	case cfg.ColdTurns != ColdHandoff || rec.LastEndedAt == nil:
	case now.Sub(*rec.LastEndedAt) > time.Duration(*cfg.HandoffMinutes)*time.Minute:
		d.Reason = handoffCold
	}
	if d.Reason != "" {
		d.Kind = kindHandoff
		if d.Resume {
			d.Session, d.Resume = newSession(), false
		}
	}
	return d
}

// settled reports whether a turn that ended in state left nothing pending.
func settled(state string) bool { return state == StateDone || state == StateFinished }

// beginTurn records a decision before launch.
func beginTurn(rec *record, d decision, execution domain.ID, segment string, now time.Time, attach attachInfo) {
	if d.Session != rec.Session {
		if rec.Session != "" {
			rec.PastSessions = append(rec.PastSessions, rec.Session)
		}
		rec.Session = d.Session
	}
	rec.Pending = &pendingTurn{Execution: execution, Segment: segment, Session: d.Session, Kind: d.Kind, Reason: d.Reason, StartedAt: now}
	rec.Attach = &attach
}

// turnEnd is what applying one finished segment changed, for telemetry.
type turnEnd struct {
	parsed  parsed
	session string
	turn    int
}

// finishTurn applies one finished segment exactly once (a repeated apply of
// the same segment returns the same per-turn usage and changes nothing).
func finishTurn(rec *record, segment string, p parsed, now time.Time) turnEnd {
	if rec.Applied == segment {
		return turnEnd{parsed: perTurn(p, rec.AppliedBase), session: rec.Session, turn: rec.Turns}
	}
	end := turnEnd{session: rec.Session}
	if pend := rec.Pending; pend != nil && pend.Segment == segment {
		rec.Pending = nil
	}
	rec.AppliedBase = rec.Totals
	p = perTurn(p, rec.Totals)
	if p.Totals != nil {
		rec.Totals = p.Totals
	}
	rec.Applied = segment
	rec.LastEndedAt = &now
	rec.LastContext = p.Context
	rec.Limited = p.Limited || p.Refusal == modelprovider.Unavailable
	rec.LastState = ""
	if p.OK {
		rec.Turns++
		if p.Status != nil {
			rec.Handoff = p.Status.Handoff
			rec.LastState = p.Status.State
		}
	}
	end.parsed, end.turn = p, rec.Turns
	return end
}

func (e *Executor) report(name string, attrs map[string]any) {
	if e.o.Report != nil {
		attrs["executor"] = e.o.Namespace
		e.o.Report(name, attrs)
	}
}

// MaintainReport summarizes one Maintain pass.
type MaintainReport struct {
	Released int
}

// Maintain is the executor's host-driven housekeeping, safe to repeat and
// after restart: it releases the continuity of Work that became terminal (or
// no longer exists), since it runs no further segments. Work it can't read
// because its scope is hidden from it (disabled, or no longer bound to this
// executor) may run again, so its continuity stays.
func (e *Executor) Maintain(ctx context.Context) (MaintainReport, error) {
	var report MaintainReport
	err := e.o.Store.Transact(ctx, storage.Guard{Now: e.o.Now()}, func(tx storage.Tx) error {
		report = MaintainReport{}
		entries, err := tx.List(e.o.Namespace, workPrefix)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			var rec record
			if json.Unmarshal(entry.Value, &rec) != nil || rec.Work == "" {
				continue
			}
			if over, err := workOver(tx, rec.Work, rec.Scope); err != nil {
				return err
			} else if !over {
				continue
			}
			if err := tx.Delete(e.o.Namespace, workKey(rec.Work)); err != nil {
				return err
			}
			report.Released++
		}
		return nil
	})
	return report, err
}

// workOver says the Work, of scope, is finished or gone. The host answers not
// found for Work in a scope hidden from the package as it does for Work that
// is gone, so not found counts only while the Work's scope can be read.
func workOver(tx storage.Tx, work, scope domain.ID) (bool, error) {
	w, err := tx.Work(work)
	if err == nil {
		return w.State.Terminal(), nil
	}
	if !errors.Is(err, storage.ErrNotFound) {
		return false, err
	}
	hidden, err := scopeHidden(tx, scope)
	return err == nil && !hidden, err
}

// scopeHidden says the package can't read the scope: it is disabled, or no
// longer bound to this executor. The host refuses the package's Events there
// too. A record from before its scope was kept ("") can't say, so it counts
// as hidden.
func scopeHidden(tx storage.Tx, scope domain.ID) (bool, error) {
	if scope == "" {
		return true, nil
	}
	_, err := tx.Scope(scope)
	if errors.Is(err, storage.ErrNotFound) {
		return true, nil
	}
	return false, err
}

// ErrNoSession means the Work has no Claude Code session to attach to. It
// is the executor's extension.ErrNothingToAttach.
var ErrNoSession = fmt.Errorf("claude code: no session for this work: %w", extension.ErrNothingToAttach)

// Attach implements extension.AttachExecutor: an interactive `claude
// --resume` on the Work's session, for an operator to attach to. It clears
// the handoff note and the last turn's status, so the next turn resumes the
// session even when it is cold, since what the operator did in it is in
// neither, and forgets that the session has its playbook and the project's
// additions, which compacting it there would lose.
func (e *Executor) Attach(ctx context.Context, work domain.ID) (extension.AttachSpec, error) {
	var spec extension.AttachSpec
	err := e.o.Store.Transact(ctx, storage.Guard{Now: e.o.Now()}, func(tx storage.Tx) error {
		spec = extension.AttachSpec{}
		var rec record
		found, err := getJSON(tx, e.o.Namespace, workKey(work), &rec)
		if err != nil {
			return err
		}
		if !found || rec.Session == "" || rec.Attach == nil {
			return ErrNoSession
		}
		a := rec.Attach
		if a.Container {
			// Nothing of the session is read on the host: the command
			// starts a container to resume it in (ContainerAttach).
			spec.Argv = []string{e.o.Command, "container", "attach", string(work)}
			return nil
		}
		spec.Argv = append([]string{a.Binary, "--resume", rec.Session, "--model", a.Model, "--permission-mode", a.PermissionMode}, a.ExtraArgs...)
		if a.PluginDir != "" {
			spec.Argv = append(spec.Argv, "--plugin-dir", a.PluginDir)
		}
		spec.Dir = a.Dir
		rec.Handoff, rec.LastState, rec.Playbook, rec.Additions = "", "", nil, nil
		return putJSON(tx, e.o.Namespace, workKey(work), rec)
	})
	if err != nil {
		return extension.AttachSpec{}, err
	}
	return spec, nil
}
