package postgres

import (
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

func namespaced(s string) bool {
	if !strings.Contains(s, ".") || strings.TrimSpace(s) != s || strings.ContainsAny(s, " \t\n") {
		return false
	}
	for _, p := range strings.Split(s, ".") {
		if p == "" {
			return false
		}
	}
	return true
}

func payload(p domain.Payload) bool {
	return p.Schema == "" && len(p.Data) == 0 || namespaced(p.Schema) && json.Valid(p.Data)
}

func keyOK(k domain.CorrelationKey) bool { return k.Source != "" && k.ExternalID != "" }

// ids is a list of IDs as a text[] argument.
func ids[T ~string](values []T) []string {
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = string(v)
	}
	return out
}

func (t *transaction) Event(id domain.ID) (domain.AcceptedEvent, error) {
	return read[domain.AcceptedEvent](t, eventByID, string(id))
}

// eventByID and eventByDelivery find an Event's record by each of its
// identities, live or retired: an identity is in one table or the other,
// never both, so one statement answers where a miss among the live Events
// once cost a second round trip to the tombstones. writeEvent remembers
// both for the Event it writes.
const (
	eventByID       = "SELECT record FROM events WHERE id=$1 UNION ALL SELECT record FROM event_tombstones WHERE id=$1"
	eventByDelivery = "SELECT record FROM events WHERE source=$1 AND delivery_id=$2 UNION ALL SELECT record FROM event_tombstones WHERE source=$1 AND delivery_id=$2"
)

// eventColumns are the columns an Event's row keeps beside its record.
const eventColumns = "sequence,id,source,delivery_id,type,work_id,execution_id,key_source,key_id,routed,routed_work_id,scope_id,record"

// writeEvent inserts a's row, or updates the columns routing and scope
// change and the record. The transaction then knows what a lookup of the
// Event by either identity finds (execRow), so acceptance's read of what it
// inserted, a firing timer's check that its Event is accepted and the reads
// that follow a routing or scope write make no round trip (#1037).
func (t *transaction) writeEvent(a domain.AcceptedEvent, insert bool) error {
	b, err := encode(a)
	if err != nil {
		return err
	}
	row := []remembered{
		{eventByID, []any{string(a.Event.ID)}, b},
		{eventByDelivery, []any{a.Event.Source, a.Event.DeliveryID}, b},
	}
	if !insert {
		return t.execRow("UPDATE events SET routed=$2, routed_work_id=$3, scope_id=$4, record=$5 WHERE id=$1", row,
			string(a.Event.ID), a.Routed, string(a.RoutedWorkID), string(a.ScopeID), b)
	}
	var keySource, keyID any
	if k := a.Event.CorrelationKey; k != nil {
		keySource, keyID = k.Source, k.ExternalID
	}
	return t.execRow("INSERT INTO events("+eventColumns+") VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)", row,
		int64(a.Sequence), string(a.Event.ID), a.Event.Source, a.Event.DeliveryID, a.Event.Type, string(a.Event.WorkID), string(a.Event.ExecutionID),
		keySource, keyID, a.Routed, string(a.RoutedWorkID), string(a.ScopeID), b)
}

// RetireEvent implements storage.Tx.
func (t *transaction) RetireEvent(id domain.ID) error {
	a, err := t.Event(id)
	if err != nil {
		return err
	}
	if a.Retired {
		return nil
	}
	if !a.Routed {
		return storage.ErrInvalid
	}
	a.Retired, a.Event.Data = true, domain.Payload{}
	b, err := encode(a)
	if err != nil {
		return err
	}
	if _, err = t.exec("INSERT INTO event_tombstones(id,source,delivery_id,sequence,record) VALUES($1,$2,$3,$4,$5)", string(a.Event.ID), a.Event.Source, a.Event.DeliveryID, int64(a.Sequence), b); err != nil {
		return err
	}
	_, err = t.exec("DELETE FROM events WHERE id=$1", string(id))
	return err
}

func (t *transaction) Tombstones(after uint64, limit int) ([]domain.AcceptedEvent, error) {
	if !t.live {
		return nil, storage.ErrInvalid
	}
	if after > maxSequence {
		return []domain.AcceptedEvent{}, nil
	}
	return list[domain.AcceptedEvent](t, "SELECT record FROM event_tombstones WHERE sequence>$1 ORDER BY sequence LIMIT $2", int64(after), limitArg(limit))
}

func (t *transaction) Events(after uint64, limit int) ([]domain.AcceptedEvent, error) {
	if !t.live {
		return nil, storage.ErrInvalid
	}
	if after > maxSequence {
		return []domain.AcceptedEvent{}, nil
	}
	return list[domain.AcceptedEvent](t, "SELECT record FROM events WHERE sequence>$1 ORDER BY sequence LIMIT $2", int64(after), limitArg(limit))
}

func (t *transaction) UnroutedEvents(after uint64, limit int) ([]domain.AcceptedEvent, error) {
	if !t.live {
		return nil, storage.ErrInvalid
	}
	if after > maxSequence {
		return []domain.AcceptedEvent{}, nil
	}
	return list[domain.AcceptedEvent](t, "SELECT record FROM events WHERE sequence>$1 AND NOT routed ORDER BY sequence LIMIT $2", int64(after), limitArg(limit))
}

// UnroutedInput reads the unrouted Events naming the Work, naming one of
// its attempts or carrying one of the keys, each arm a search of its own
// partial index.
func (t *transaction) UnroutedInput(target storage.InputTarget, after, before uint64) ([]domain.AcceptedEvent, error) {
	if !t.live {
		return nil, storage.ErrInvalid
	}
	if after > maxSequence {
		return []domain.AcceptedEvent{}, nil
	}
	if before == 0 || before > maxSequence {
		before = maxSequence
	}
	if before <= after+1 {
		return []domain.AcceptedEvent{}, nil
	}
	var a args
	bound := " AND NOT routed AND sequence>" + a.add(int64(after)) + " AND sequence<" + a.add(int64(before))
	var arms []string
	if target.Work != "" {
		work := a.add(string(target.Work))
		arms = append(arms,
			"SELECT sequence FROM events WHERE work_id="+work+bound,
			"SELECT sequence FROM events WHERE execution_id IN (SELECT id FROM executions WHERE work_id="+work+")"+bound)
	}
	seen := map[domain.CorrelationKey]bool{}
	for _, k := range target.Keys {
		if seen[k] {
			continue
		}
		seen[k] = true
		arms = append(arms, "SELECT sequence FROM events WHERE key_source="+a.add(k.Source)+" AND key_id="+a.add(k.ExternalID)+bound)
	}
	if len(arms) == 0 {
		return []domain.AcceptedEvent{}, nil
	}
	return list[domain.AcceptedEvent](t, "SELECT record FROM events WHERE sequence IN ("+strings.Join(arms, " UNION ")+") ORDER BY sequence", a...)
}

func (t *transaction) UnroutedOfType(types []string) ([]domain.AcceptedEvent, error) {
	if !t.live {
		return nil, storage.ErrInvalid
	}
	if len(types) == 0 {
		return []domain.AcceptedEvent{}, nil
	}
	return list[domain.AcceptedEvent](t, "SELECT record FROM events WHERE type=ANY($1) AND NOT routed ORDER BY sequence", types)
}

func (t *transaction) WorkEvents(work domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	if !t.live {
		return nil, storage.ErrInvalid
	}
	if work == "" || after > maxSequence {
		return []domain.AcceptedEvent{}, nil
	}
	return list[domain.AcceptedEvent](t, "SELECT record FROM events WHERE sequence>$1 AND (work_id=$2 OR routed_work_id=$2) ORDER BY sequence LIMIT $3", int64(after), string(work), limitArg(limit))
}

func (t *transaction) ScopeEvents(scopes []domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	if !t.live {
		return nil, storage.ErrInvalid
	}
	if len(scopes) == 0 || after > maxSequence {
		return []domain.AcceptedEvent{}, nil
	}
	return list[domain.AcceptedEvent](t, "SELECT record FROM events WHERE sequence>$1 AND scope_id=ANY($2) ORDER BY sequence LIMIT $3", int64(after), ids(scopes), limitArg(limit))
}

func (t *transaction) TypeEvents(eventType string, scopes []domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	if !t.live {
		return nil, storage.ErrInvalid
	}
	if eventType == "" || after > maxSequence || scopes != nil && len(scopes) == 0 {
		return []domain.AcceptedEvent{}, nil
	}
	if scopes == nil {
		return list[domain.AcceptedEvent](t, "SELECT record FROM events WHERE type=$1 AND sequence>$2 ORDER BY sequence LIMIT $3", eventType, int64(after), limitArg(limit))
	}
	return list[domain.AcceptedEvent](t, "SELECT record FROM events WHERE type=$1 AND sequence>$2 AND scope_id=ANY($4) ORDER BY sequence LIMIT $3", eventType, int64(after), limitArg(limit), ids(scopes))
}

func (t *transaction) CorrelationEvents(key domain.CorrelationKey, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	if !t.live {
		return nil, storage.ErrInvalid
	}
	if !keyOK(key) || after > maxSequence {
		return []domain.AcceptedEvent{}, nil
	}
	return list[domain.AcceptedEvent](t, "SELECT record FROM events WHERE key_source=$1 AND key_id=$2 AND sequence>$3 ORDER BY sequence LIMIT $4", key.Source, key.ExternalID, int64(after), limitArg(limit))
}

// LatestSequence reads the transactional counter AcceptEvent numbers from:
// unlike max(sequence), it holds when the newest Event has been retired,
// and unlike a PostgreSQL sequence, it shows only what has committed.
func (t *transaction) LatestSequence() (uint64, error) {
	if !t.live {
		return 0, storage.ErrInvalid
	}
	var sequence int64
	err := t.queryRow("SELECT last FROM event_sequence WHERE id=1").Scan(&sequence)
	return uint64(sequence), err
}

func (t *transaction) EventByDelivery(source, deliveryID string) (domain.AcceptedEvent, error) {
	return read[domain.AcceptedEvent](t, eventByDelivery, source, deliveryID)
}

func (t *transaction) AcceptEvent(e domain.Event) (domain.AcceptedEvent, bool, error) {
	fail := func(err error) (domain.AcceptedEvent, bool, error) { return domain.AcceptedEvent{}, false, err }
	if e.ID == "" || !namespaced(e.Type) || e.Source == "" || e.DeliveryID == "" || e.OccurredAt.IsZero() || e.ReceivedAt.IsZero() || !payload(e.Data) || e.CorrelationKey != nil && !keyOK(*e.CorrelationKey) {
		return fail(storage.ErrInvalid)
	}
	old, err := t.EventByDelivery(e.Source, e.DeliveryID)
	if err == nil {
		return old, false, nil
	}
	if !errors.Is(err, storage.ErrNotFound) {
		return fail(err)
	}
	if _, err = t.Event(e.ID); err == nil {
		return fail(storage.ErrConflict)
	} else if !errors.Is(err, storage.ErrNotFound) {
		return fail(err)
	}
	if e.CausationID != "" {
		if _, err = t.Event(e.CausationID); err != nil {
			return fail(err)
		}
	}
	if e.WorkID != "" {
		if _, err = t.Work(e.WorkID); err != nil {
			return fail(err)
		}
	}
	if e.ExecutionID != "" {
		x, err := t.Execution(e.ExecutionID)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				err = storage.ErrInvalid
			}
			return fail(err)
		}
		if e.WorkID != "" && x.WorkID != e.WorkID {
			return fail(storage.ErrInvalid)
		}
	}
	var sequence int64
	if err = t.queryRow("UPDATE event_sequence SET last=last+1 WHERE id=1 RETURNING last").Scan(&sequence); err != nil {
		return fail(err)
	}
	a := domain.AcceptedEvent{Event: e, Sequence: uint64(sequence)}
	if err = t.writeEvent(a, true); err != nil {
		return fail(err)
	}
	// Decode to detach caller-owned pointers/raw payloads before returning.
	a, err = t.Event(e.ID)
	return a, true, err
}

func (t *transaction) MarkRouted(id, work domain.ID, disposition string) error {
	a, err := t.Event(id)
	if err != nil {
		return err
	}
	if disposition == "" {
		return storage.ErrInvalid
	}
	if a.Routed {
		if a.RoutedWorkID == work && a.Disposition == disposition {
			return nil
		}
		return storage.ErrConflict
	}
	if work != "" {
		if _, err = t.Work(work); err != nil {
			return err
		}
		// Only an earlier unrouted input for this Work blocks the mark: one
		// naming it, or one naming no Work whose key it owns. An unrouted
		// one recorded against a Work is set aside (SetAside).
		var blocked bool
		if err = t.queryRow(`SELECT EXISTS(SELECT 1 FROM events WHERE work_id=$1 AND NOT routed AND sequence<$2 AND routed_work_id='') OR `+
			`EXISTS(SELECT 1 FROM events e JOIN correlations c ON c.source=e.key_source AND c.external_id=e.key_id `+
			`WHERE c.work_id=$1 AND NOT e.routed AND e.sequence<$2 AND e.work_id='' AND e.routed_work_id='')`, string(work), int64(a.Sequence)).Scan(&blocked); err != nil {
			return err
		}
		if blocked {
			return storage.ErrConflict
		}
	}
	a.Routed = true
	a.RoutedWorkID = work
	a.Disposition = disposition
	return t.writeEvent(a, false)
}

func (t *transaction) SetAside(id, work domain.ID) error {
	a, err := t.Event(id)
	if err != nil {
		return err
	}
	if work == "" {
		return storage.ErrInvalid
	}
	if a.Routed {
		return storage.ErrConflict
	}
	if _, err = t.Work(work); err != nil {
		return err
	}
	a.RoutedWorkID, a.Disposition = work, storage.DispositionUnanswered
	return t.writeEvent(a, false)
}

func (t *transaction) SetEventScope(id, scope domain.ID) error {
	a, err := t.Event(id)
	if err != nil {
		return err
	}
	if scope == "" {
		return storage.ErrInvalid
	}
	if a.ScopeID != "" {
		if a.ScopeID == scope {
			return nil
		}
		return storage.ErrConflict
	}
	if a.Retired {
		return storage.ErrConflict
	}
	if _, err = t.Scope(scope); err != nil {
		return err
	}
	a.ScopeID = scope
	return t.writeEvent(a, false)
}

func (t *transaction) Work(id domain.ID) (domain.Work, error) {
	return read[domain.Work](t, "SELECT record FROM works WHERE id=$1", string(id))
}

func (t *transaction) WorkByCorrelation(k domain.CorrelationKey) (domain.Work, error) {
	return read[domain.Work](t, "SELECT w.record FROM works w JOIN correlations c ON c.work_id=w.id WHERE c.source=$1 AND c.external_id=$2", k.Source, k.ExternalID)
}

func (t *transaction) ListWorks() ([]domain.Work, error) {
	return list[domain.Work](t, "SELECT record FROM works ORDER BY id")
}

func (t *transaction) LiveWorks() ([]domain.Work, error) {
	return list[domain.Work](t, "SELECT record FROM works WHERE "+liveWork+" ORDER BY id")
}

func (t *transaction) PutWork(w domain.Work, expected domain.Revision) error {
	old, err := t.Work(w.ID)
	exists := err == nil
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	if err = revision(exists, old.Revision, expected); err != nil {
		return err
	}
	if w.ID == "" || !namespaced(w.Kind) || w.ScopeID == "" || !payload(w.Context) {
		return storage.ErrInvalid
	}
	if _, err = t.Scope(w.ScopeID); err != nil {
		return err
	}
	if !exists && w.State != domain.WorkReady || exists && w.State != old.State && !domain.WorkTransition(old.State, w.State) {
		return storage.ErrInvalid
	}
	if exists && (old.State.Terminal() || old.Kind != w.Kind || old.ScopeID != w.ScopeID || old.ParentID != w.ParentID || old.Route != w.Route || old.RequestedBy != w.RequestedBy || !slices.Equal(old.Grants, w.Grants)) {
		return storage.ErrInvalid
	}
	if w.ParentID != "" {
		if w.ParentID == w.ID {
			return storage.ErrInvalid
		}
		if _, err = t.Work(w.ParentID); err != nil {
			return err
		}
	}
	seen := map[domain.CorrelationKey]bool{}
	for _, k := range w.CorrelationKeys {
		if !keyOK(k) || seen[k] {
			return storage.ErrInvalid
		}
		seen[k] = true
		owner, e := t.WorkByCorrelation(k)
		if e != nil && !errors.Is(e, storage.ErrNotFound) {
			return e
		}
		if e == nil && owner.ID != w.ID {
			return storage.ErrConflict
		}
	}
	for _, k := range old.CorrelationKeys {
		if !seen[k] {
			return storage.ErrInvalid
		}
	}
	w.Revision = expected + 1
	w.LatestExecutor = old.LatestExecutor
	if w.UpdatedAt, err = t.workStampInTx(); err != nil {
		return err
	}
	w.CreatedAt = old.CreatedAt
	if !exists {
		w.CreatedAt = w.UpdatedAt
	}
	if err = t.writeWork(w, exists); err != nil {
		return err
	}
	for _, k := range w.CorrelationKeys {
		if _, err = t.exec("INSERT INTO correlations(source,external_id,work_id) VALUES($1,$2,$3) ON CONFLICT(source,external_id) DO NOTHING", k.Source, k.ExternalID, string(w.ID)); err != nil {
			return err
		}
	}
	return nil
}

// writeWork inserts w's row, or updates the columns that can change and
// the record.
func (t *transaction) writeWork(w domain.Work, exists bool) error {
	b, err := encode(w)
	if err != nil {
		return err
	}
	if exists {
		_, err = t.exec("UPDATE works SET state=$2, source=$3, executor=$4, updated_at=$5, record=$6 WHERE id=$1",
			string(w.ID), string(w.State), storage.WorkSource(w), w.LatestExecutor, w.UpdatedAt.UnixNano(), b)
		return err
	}
	_, err = t.exec("INSERT INTO works(id,scope_id,parent_id,state,kind,source,executor,created_at,updated_at,record) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)",
		string(w.ID), string(w.ScopeID), nullable(w.ParentID), string(w.State), w.Kind, storage.WorkSource(w), w.LatestExecutor, w.CreatedAt.UnixNano(), w.UpdatedAt.UnixNano(), b)
	return err
}

// workStampInTx is the UpdatedAt a Work written in this transaction
// carries: the transaction's now, or the latest UpdatedAt already
// committed when the clock has stepped back. Writers hold the writer lock
// in turn, so every Work written later carries a later time than any a
// reader has seen, which a change cursor (storage.LiveOrChanged) depends
// on. It reads the latest from works_updated, once a transaction.
func (t *transaction) workStampInTx() (time.Time, error) {
	if !t.workStamp.IsZero() {
		return t.workStamp, nil
	}
	var latest sql.NullInt64
	if err := t.queryRow("SELECT max(updated_at) FROM works").Scan(&latest); err != nil {
		return time.Time{}, err
	}
	t.workStamp = t.now
	if floor := time.Unix(0, latest.Int64).UTC(); latest.Valid && t.workStamp.Before(floor) {
		t.workStamp = floor
	}
	return t.workStamp, nil
}

func (t *transaction) Scope(id domain.ID) (domain.Scope, error) {
	return read[domain.Scope](t, "SELECT record FROM scopes WHERE id=$1", string(id))
}

func (t *transaction) ListScopes() ([]domain.Scope, error) {
	return list[domain.Scope](t, "SELECT record FROM scopes ORDER BY id")
}

func (t *transaction) PutScope(v domain.Scope, expected domain.Revision) error {
	old, err := t.Scope(v.ID)
	exists := err == nil
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	if err = revision(exists, old.Revision, expected); err != nil {
		return err
	}
	if v.ID == "" || v.Name == "" || !payload(v.Config) {
		return storage.ErrInvalid
	}
	seen := map[domain.ID]bool{v.ID: true}
	for id := v.ParentID; id != ""; {
		if seen[id] {
			return storage.ErrInvalid
		}
		seen[id] = true
		p, e := t.Scope(id)
		if e != nil {
			return e
		}
		id = p.ParentID
	}
	v.Revision = expected + 1
	v.CreatedAt = old.CreatedAt
	if !exists {
		v.CreatedAt = t.now
	}
	v.UpdatedAt = t.now
	b, err := encode(v)
	if err != nil {
		return err
	}
	if exists {
		_, err = t.exec("UPDATE scopes SET parent_id=$2, record=$3 WHERE id=$1", string(v.ID), nullable(v.ParentID), b)
	} else {
		_, err = t.exec("INSERT INTO scopes(id,parent_id,record) VALUES($1,$2,$3)", string(v.ID), nullable(v.ParentID), b)
	}
	return err
}

func (t *transaction) Wait(id domain.ID) (domain.Wait, error) {
	return read[domain.Wait](t, "SELECT record FROM waits WHERE id=$1", string(id))
}

func (t *transaction) ListWaits(work domain.ID) ([]domain.Wait, error) {
	if work == "" {
		return list[domain.Wait](t, "SELECT record FROM waits ORDER BY id")
	}
	return list[domain.Wait](t, "SELECT record FROM waits WHERE work_id=$1 ORDER BY id", string(work))
}

func (t *transaction) ActiveWaits() ([]domain.Wait, error) {
	return list[domain.Wait](t, "SELECT record FROM waits WHERE active ORDER BY id")
}

func (t *transaction) PutWait(v domain.Wait, expected domain.Revision) error {
	old, err := t.Wait(v.ID)
	exists := err == nil
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	if err = revision(exists, old.Revision, expected); err != nil {
		return err
	}
	w, err := t.Work(v.WorkID)
	if err != nil {
		return err
	}
	x, err := t.Execution(v.ExecutionID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return storage.ErrInvalid
		}
		return err
	}
	sequence, err := t.LatestSequence()
	if err != nil {
		return err
	}
	if v.ID == "" || x.WorkID != w.ID || w.State != domain.WorkWaiting || x.State != domain.ExecutionParked && x.State != domain.ExecutionWaiting || len(v.Match.Keys) == 0 || v.AfterSequence > sequence {
		return storage.ErrInvalid
	}
	for _, key := range v.Match.Keys {
		if !slices.Contains(w.CorrelationKeys, key) {
			return storage.ErrInvalid
		}
	}
	for _, typ := range v.Match.Types {
		if !namespaced(typ) {
			return storage.ErrInvalid
		}
	}
	if !exists && v.TimeoutTimerID != "" {
		if _, err = t.Timer(v.TimeoutTimerID); err != nil {
			return err
		}
	}
	if !exists && (v.WakeEventID != "" || v.State != domain.WaitActive) {
		return storage.ErrInvalid
	}
	if exists && (old.State != domain.WaitActive || old.WorkID != v.WorkID || old.ExecutionID != v.ExecutionID || old.AfterSequence != v.AfterSequence || old.TimeoutTimerID != v.TimeoutTimerID || old.Description != v.Description || old.Owner != v.Owner || !reflect.DeepEqual(old.Match, v.Match)) {
		return storage.ErrInvalid
	}
	// An active Wait changes once, to woken or cancelled, keeping its
	// progress; before that its owner may only change the progress.
	if exists && v.State == domain.WaitActive && (v.Owner == "" || v.WakeEventID != "") {
		return storage.ErrInvalid
	}
	if exists && v.State != domain.WaitActive && (v.State != domain.WaitWoken && v.State != domain.WaitCancelled || v.Progress != old.Progress) {
		return storage.ErrInvalid
	}
	if (v.State == domain.WaitWoken) != (v.WakeEventID != "") {
		return storage.ErrInvalid
	}
	if v.WakeEventID != "" {
		if _, err = t.Event(v.WakeEventID); err != nil {
			return err
		}
	}
	v.Revision = expected + 1
	v.CreatedAt = old.CreatedAt
	if !exists {
		v.CreatedAt = t.now
	}
	v.UpdatedAt = t.now
	b, err := encode(v)
	if err != nil {
		return err
	}
	active := v.State == domain.WaitActive
	if exists {
		_, err = t.exec("UPDATE waits SET active=$2, record=$3 WHERE id=$1", string(v.ID), active, b)
	} else {
		_, err = t.exec("INSERT INTO waits(id,work_id,execution_id,active,record) VALUES($1,$2,$3,$4,$5)", string(v.ID), string(v.WorkID), string(v.ExecutionID), active, b)
	}
	return err
}

func (t *transaction) Execution(id domain.ID) (domain.Execution, error) {
	return read[domain.Execution](t, "SELECT record FROM executions WHERE id=$1", string(id))
}

func (t *transaction) ListExecutions(work domain.ID) ([]domain.Execution, error) {
	if work == "" {
		return list[domain.Execution](t, "SELECT record FROM executions ORDER BY id")
	}
	return list[domain.Execution](t, "SELECT record FROM executions WHERE work_id=$1 ORDER BY id", string(work))
}

func (t *transaction) LiveExecutions() ([]domain.Execution, error) {
	return list[domain.Execution](t, "SELECT record FROM executions WHERE active ORDER BY id")
}

func expectedOutcome(x domain.Execution) bool {
	if x.State == domain.ExecutionPending || x.State == domain.ExecutionCancelled || x.State == domain.ExecutionRunning {
		return x.Outcome == nil
	}
	kind := domain.OutcomeKind(x.State)
	if x.State == domain.ExecutionParked {
		kind = domain.OutcomeWaiting
	}
	return x.Outcome != nil && x.Outcome.Kind == kind && payload(x.Outcome.Data)
}

func (t *transaction) PutExecution(x domain.Execution, expected domain.Revision) error {
	old, err := t.Execution(x.ID)
	exists := err == nil
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	if err = revision(exists, old.Revision, expected); err != nil {
		return err
	}
	w, err := t.Work(x.WorkID)
	if err != nil {
		return err
	}
	if x.ID == "" || w.State.Terminal() || x.ExecutorBinding == "" || x.Attempt == 0 || !expectedOutcome(x) {
		return storage.ErrInvalid
	}
	if _, err = t.Event(x.TriggerID); err != nil {
		return err
	}
	if !exists {
		if x.State != domain.ExecutionPending || x.Lease != (domain.Lease{}) {
			return storage.ErrInvalid
		}
		// Only the latest can be unfinished: each began once the one before
		// it had finished, and one_active_attempt holds the table to it.
		latest, found, err := storage.LatestAttempt(t, x.WorkID)
		if err != nil {
			return err
		}
		if found && !latest.State.Terminal() || latest.Attempt == ^uint32(0) || x.Attempt != latest.Attempt+1 {
			return storage.ErrConflict
		}
	} else {
		if x.WorkID != old.WorkID || x.Attempt != old.Attempt || x.TriggerID != old.TriggerID || x.ExecutorBinding != old.ExecutorBinding || x.Executor != "" && x.Executor != old.Executor || x.Lease != old.Lease || old.State.Terminal() {
			return storage.ErrInvalid
		}
		if x.State == domain.ExecutionRunning && old.State != x.State {
			return storage.ErrInvalid
		}
		if x.State != old.State && !domain.ExecutionTransition(old.State, x.State) {
			return storage.ErrInvalid
		}
	}
	if exists {
		// An update need not repeat the recorded executor (it may have been
		// read before SetExecutionExecutor set it); it keeps it.
		x.Executor = old.Executor
	}
	x.StartedAt = old.StartedAt
	x.FinishedAt = old.FinishedAt
	if x.State.Terminal() {
		now := t.now
		x.FinishedAt = &now
	}
	if x.State.Terminal() || x.State == domain.ExecutionParked {
		x.Lease.Owner = ""
		x.Lease.ExpiresAt = time.Time{}
	}
	x.Revision = expected + 1
	x.CreatedAt = old.CreatedAt
	if !exists {
		x.CreatedAt = t.now
	}
	x.UpdatedAt = t.now
	if err = t.writeExecution(x, exists); err != nil || exists {
		return err
	}
	// The new attempt is the Work's latest.
	return t.setLatestExecutor(w, x.Executor)
}

// setLatestExecutor records w's LatestExecutor, which storage keeps
// without a new revision, as it does the record's other derived fields.
func (t *transaction) setLatestExecutor(w domain.Work, executor string) error {
	if w.LatestExecutor == executor {
		return nil
	}
	w.LatestExecutor = executor
	b, err := encode(w)
	if err != nil {
		return err
	}
	_, err = t.exec("UPDATE works SET executor=$2, record=$3 WHERE id=$1", string(w.ID), executor, b)
	return err
}

// writeExecution inserts or updates x's row and brings execution_artifacts
// to the refs its record holds.
func (t *transaction) writeExecution(x domain.Execution, exists bool) error {
	b, err := encode(x)
	if err != nil {
		return err
	}
	active := !x.State.Terminal()
	refs := []string{}
	for _, r := range x.AllArtifacts() {
		if r.ID != "" && !slices.Contains(refs, r.ID) {
			refs = append(refs, r.ID)
		}
	}
	// The record and the refs it holds are written in one statement, one
	// round trip: a lease renewal rewrites the record every few seconds
	// for every running attempt. Its parts see the same snapshot, so the
	// refs dropped and those added never meet.
	if exists {
		_, err = t.exec(`WITH execution AS (UPDATE executions SET active=$2, record=$3, state=$5 WHERE id=$1),
			dropped AS (DELETE FROM execution_artifacts WHERE execution_id=$1 AND NOT artifact_id=ANY($4))
			INSERT INTO execution_artifacts(artifact_id,execution_id) SELECT unnest($4::text[]), $1 ON CONFLICT DO NOTHING`,
			string(x.ID), active, b, refs, string(x.State))
		return err
	}
	_, err = t.exec(`WITH execution AS (INSERT INTO executions(id,work_id,attempt,active,record,scope_id,state,created_at)
			VALUES($1,$2,$3,$4,$5,(SELECT scope_id FROM works WHERE id=$2),$7,$8))
		INSERT INTO execution_artifacts(artifact_id,execution_id) SELECT unnest($6::text[]), $1 ON CONFLICT DO NOTHING`,
		string(x.ID), string(x.WorkID), int64(x.Attempt), active, b, refs, string(x.State), x.CreatedAt.UnixNano())
	return err
}

func (t *transaction) authorize(ref domain.LeaseRef) error {
	x, err := t.Execution(ref.ExecutionID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return storage.ErrLeaseLost
		}
		return err
	}
	w, err := t.Work(x.WorkID)
	if err != nil {
		return err
	}
	if w.State.Terminal() || ref.Owner == "" || x.State != domain.ExecutionRunning || x.Lease.Owner != ref.Owner || x.Lease.Epoch != ref.Epoch || !t.now.Before(x.Lease.ExpiresAt) {
		return storage.ErrLeaseLost
	}
	return nil
}

func (t *transaction) Claim(id domain.ID, owner string, ttl time.Duration) (domain.LeaseRef, error) {
	fail := func(err error) (domain.LeaseRef, error) { return domain.LeaseRef{}, err }
	x, err := t.Execution(id)
	if err != nil {
		return fail(err)
	}
	w, err := t.Work(x.WorkID)
	if err != nil {
		return fail(err)
	}
	if owner == "" || ttl <= 0 || x.State.Terminal() || w.State.Terminal() || x.Lease.Epoch == ^uint64(0) {
		return fail(storage.ErrInvalid)
	}
	if x.Lease.Owner != "" && t.now.Before(x.Lease.ExpiresAt) {
		return fail(storage.ErrClaimed)
	}
	// x isn't finished, and only a Work's latest attempt can be so.
	if latest, _, err := storage.LatestAttempt(t, x.WorkID); err != nil {
		return fail(err)
	} else if latest.ID != id {
		return fail(storage.ErrClaimed)
	}
	if w.State != domain.WorkRunning {
		if !domain.WorkTransition(w.State, domain.WorkRunning) {
			return fail(storage.ErrInvalid)
		}
		w.State = domain.WorkRunning
		if err = t.PutWork(w, w.Revision); err != nil {
			return fail(err)
		}
	}
	x.Lease = domain.Lease{Owner: owner, Epoch: x.Lease.Epoch + 1, ExpiresAt: t.now.Add(ttl)}
	x.State = domain.ExecutionRunning
	if x.StartedAt == nil {
		now := t.now
		x.StartedAt = &now
	}
	x.Outcome = nil
	x.Revision++
	x.UpdatedAt = t.now
	if err = t.writeExecution(x, true); err != nil {
		return fail(err)
	}
	return domain.LeaseRef{ExecutionID: id, Owner: owner, Epoch: x.Lease.Epoch}, nil
}

func (t *transaction) Renew(ref domain.LeaseRef, ttl time.Duration) error {
	if err := t.authorize(ref); err != nil {
		return err
	}
	if ttl <= 0 {
		return storage.ErrInvalid
	}
	x, err := t.Execution(ref.ExecutionID)
	if err != nil {
		return err
	}
	// A wall clock stepped back makes the new expiry earlier than the
	// stored one; keep the later, so a renewal never shortens a lease.
	if expires := t.now.Add(ttl); expires.After(x.Lease.ExpiresAt) {
		x.Lease.ExpiresAt = expires
	}
	x.Revision++
	x.UpdatedAt = t.now
	return t.writeExecution(x, true)
}

func (t *transaction) Release(ref domain.LeaseRef) error {
	if err := t.authorize(ref); err != nil {
		return err
	}
	x, err := t.Execution(ref.ExecutionID)
	if err != nil {
		return err
	}
	x.Lease.Owner = ""
	x.Lease.ExpiresAt = time.Time{}
	x.Revision++
	x.UpdatedAt = t.now
	return t.writeExecution(x, true)
}
