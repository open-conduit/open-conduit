package reference

import (
	"bytes"
	"context"
	"encoding/gob"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// Backend is a volatile storage.Backend over Memory, with a Dumper and an
// Importer, so the conversion suite has a double to run against without a
// database. A location is a name in the Backend's own registry, and a
// snapshot a file holding the state as gob. It has no instance lease, and it
// is not the lifecycle suite's double: it keeps no versions to raise.
//
// KeepsLeases, Overwrites and Piecemeal each break one guarantee of Import,
// for the conversion suite's negative controls. Leave them false.
type Backend struct {
	// KeepsLeases imports Execution leases as they were, unfenced.
	KeepsLeases bool
	// Overwrites imports over state already at the destination.
	Overwrites bool
	// Piecemeal publishes each record as it reads it, so a dump that fails
	// part way leaves what came before.
	Piecemeal bool

	mu     sync.Mutex
	states map[string]*Memory
	open   map[string]bool
}

var (
	_ storage.Backend  = (*Backend)(nil)
	_ storage.Dumper   = (*Backend)(nil)
	_ storage.Importer = (*Backend)(nil)
)

// NewBackend returns a Backend holding no state.
func NewBackend() *Backend {
	return &Backend{states: map[string]*Memory{}, open: map[string]bool{}}
}

func (b *Backend) Present(ctx context.Context, location string) (bool, error) {
	if location == "" {
		return false, storage.ErrInvalid
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.states[location]
	return ok, ctx.Err()
}

// own takes ownership of the state at location, creating it when create
// says to.
func (b *Backend) own(location string, create bool) (*database, error) {
	if location == "" {
		return nil, storage.ErrInvalid
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	m, ok := b.states[location]
	switch {
	case !ok && !create:
		return nil, fs.ErrNotExist
	case !ok:
		m = New()
		b.states[location] = m
	case b.open[location]:
		return nil, storage.ErrInUse
	}
	b.open[location] = true
	return &database{Memory: m, b: b, location: location}, nil
}

func (b *Backend) Open(ctx context.Context, location string) (storage.Database, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return b.own(location, true)
}

func (b *Backend) Inspect(ctx context.Context, location string) (storage.Inspection, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return b.own(location, false)
}

// OpenPrior has nothing to preserve: the double keeps no older versions.
func (b *Backend) OpenPrior(context.Context, string) (storage.Prior, error) { return nil, nil }

func (b *Backend) Writes() storage.StoredVersion { return storage.StoredVersion{Schema: 1, Records: 1} }

// publish puts s at destination, absent until now unless Overwrites.
func (b *Backend) publish(destination string, s state) error {
	if destination == "" {
		return storage.ErrInvalid
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.states[destination]; ok && !b.Overwrites {
		return fs.ErrExist
	}
	if m, ok := b.states[destination]; ok {
		m.cmu.Lock()
		merge(&m.data, s)
		m.cmu.Unlock()
		return nil
	}
	b.states[destination] = &Memory{data: s}
	return nil
}

// merge is what an Overwrites import leaves: the old state with the new
// records over it.
func merge(into *state, s state) {
	for k, v := range s.Works {
		into.Works[k] = v
	}
	for k, v := range s.Events {
		into.Events[k] = v
	}
	for ns, kv := range s.KV {
		if into.KV[ns] == nil {
			into.KV[ns] = map[string][]byte{}
		}
		for k, v := range kv {
			into.KV[ns][k] = v
		}
	}
	into.Sequence = max(into.Sequence, s.Sequence)
}

func (b *Backend) Restore(ctx context.Context, snapshot, destination string, now time.Time) error {
	s, err := readSnapshot(snapshot)
	if err != nil {
		return err
	}
	if present, err := b.Present(ctx, destination); err != nil {
		return err
	} else if present {
		return fs.ErrExist
	}
	fence(&s, now)
	return b.publish(destination, s)
}

func (b *Backend) ReadSnapshot(ctx context.Context, snapshot string, _ time.Time, read func(storage.Tx) error) error {
	s, err := readSnapshot(snapshot)
	if err != nil {
		return err
	}
	return (&Memory{data: s}).View(ctx, read)
}

// fence clears every Execution lease's owner and expiry, keeping its
// epoch, as Database.Fence does.
func fence(s *state, now time.Time) {
	for id, x := range s.Executions {
		if x.Lease.Owner == "" && x.Lease.ExpiresAt.IsZero() {
			continue
		}
		x.Lease.Owner, x.Lease.ExpiresAt = "", time.Time{}
		x.Revision++
		x.UpdatedAt = now
		s.Executions[id] = x
	}
}

func readSnapshot(path string) (state, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return state{}, err
	}
	var s state
	if err := gob.NewDecoder(bytes.NewReader(raw)).Decode(&s); err != nil {
		return state{}, fmt.Errorf("%w: snapshot %s: %v", storage.ErrInvalid, path, err)
	}
	fill(&s)
	return s, nil
}

// fill makes the maps gob leaves nil when they were empty.
func fill(s *state) {
	if s.TimerVersions == nil {
		s.TimerVersions = map[domain.ID]domain.Revision{}
	}
	if s.Events == nil {
		s.Events = map[domain.ID]domain.AcceptedEvent{}
	}
	if s.Retired == nil {
		s.Retired = map[domain.ID]domain.AcceptedEvent{}
	}
	if s.Works == nil {
		s.Works = map[domain.ID]domain.Work{}
	}
	if s.Executions == nil {
		s.Executions = map[domain.ID]domain.Execution{}
	}
	if s.Timers == nil {
		s.Timers = map[domain.ID]domain.Timer{}
	}
	if s.Waits == nil {
		s.Waits = map[domain.ID]domain.Wait{}
	}
	if s.Scopes == nil {
		s.Scopes = map[domain.ID]domain.Scope{}
	}
	if s.KV == nil {
		s.KV = map[string]map[string][]byte{}
	}
}

// Dump implements storage.Dumper.
func (b *Backend) Dump(ctx context.Context, snapshot string, _ time.Time, emit func(storage.Record) error) error {
	s, err := readSnapshot(snapshot)
	if err != nil {
		return err
	}
	if err := emit(storage.Record{Counters: &storage.Counters{Sequence: s.Sequence, InstanceEpoch: s.InstanceEpoch, InstanceOwner: s.InstanceOwner}}); err != nil {
		return err
	}
	for _, v := range parentFirst(sortedValues(s.Scopes), func(v domain.Scope) (domain.ID, domain.ID) { return v.ID, v.ParentID }) {
		if err := emit(storage.Record{Scope: &v}); err != nil {
			return err
		}
	}
	for _, v := range parentFirst(sortedValues(s.Works), func(v domain.Work) (domain.ID, domain.ID) { return v.ID, v.ParentID }) {
		if err := emit(storage.Record{Work: &v}); err != nil {
			return err
		}
	}
	for _, v := range sortedValues(s.Executions) {
		if err := emit(storage.Record{Execution: &v}); err != nil {
			return err
		}
	}
	events := append(sortedValues(s.Events), sortedValues(s.Retired)...)
	sort.Slice(events, func(i, j int) bool { return events[i].Sequence < events[j].Sequence })
	for _, v := range events {
		if err := emit(storage.Record{Event: &v}); err != nil {
			return err
		}
	}
	for _, v := range sortedValues(s.Waits) {
		if err := emit(storage.Record{Wait: &v}); err != nil {
			return err
		}
	}
	ids := make([]domain.ID, 0, len(s.TimerVersions))
	for id := range s.TimerVersions {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		if err := emit(storage.Record{TimerVersion: &storage.TimerVersion{ID: id, Revision: s.TimerVersions[id]}}); err != nil {
			return err
		}
	}
	for _, v := range sortedValues(s.Timers) {
		if err := emit(storage.Record{Timer: &v}); err != nil {
			return err
		}
	}
	namespaces := make([]string, 0, len(s.KV))
	for ns := range s.KV {
		namespaces = append(namespaces, ns)
	}
	sort.Strings(namespaces)
	for _, ns := range namespaces {
		keys := make([]string, 0, len(s.KV[ns]))
		for k := range s.KV[ns] {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if err := emit(storage.Record{KV: &storage.KVRecord{Namespace: ns, Key: k, Value: s.KV[ns][k]}}); err != nil {
				return err
			}
		}
	}
	for _, v := range s.Audit {
		if err := emit(storage.Record{Audit: &v}); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// parentFirst orders records already in ID order by depth, then ID: each
// one after its parent, as dump order has them.
func parentFirst[V any](vs []V, key func(V) (id, parent domain.ID)) []V {
	parents := make(map[domain.ID]domain.ID, len(vs))
	for _, v := range vs {
		id, parent := key(v)
		parents[id] = parent
	}
	depth := func(id domain.ID) int {
		d := 0
		for p := parents[id]; p != "" && d <= len(vs); p = parents[p] {
			d++
		}
		return d
	}
	sort.SliceStable(vs, func(i, j int) bool {
		a, _ := key(vs[i])
		b, _ := key(vs[j])
		return depth(a) < depth(b)
	})
	return vs
}

// Import implements storage.Importer. The double holds only valid text, as
// a shared backend does, so it refuses any record that carries other text.
func (b *Backend) Import(ctx context.Context, destination string, now time.Time, dump storage.Dump) error {
	if destination == "" || now.IsZero() || dump == nil {
		return storage.ErrInvalid
	}
	if present, err := b.Present(ctx, destination); err != nil {
		return err
	} else if present && !b.Overwrites {
		return fs.ErrExist
	}
	s := New().data
	fill(&s)
	if b.Piecemeal {
		// Each record lands as it is read, under the destination.
		if err := b.publish(destination, s); err != nil {
			return err
		}
		b.mu.Lock()
		m := b.states[destination]
		b.mu.Unlock()
		m.cmu.Lock()
		fill(&m.data)
		m.cmu.Unlock()
		if err := dump(func(r storage.Record) error {
			m.cmu.Lock()
			defer m.cmu.Unlock()
			return apply(&m.data, r)
		}); err != nil {
			return err
		}
		if !b.KeepsLeases {
			m.cmu.Lock()
			fence(&m.data, now)
			m.cmu.Unlock()
		}
		return ctx.Err()
	}
	var check storage.DumpChecker
	if err := dump(func(r storage.Record) error {
		if err := check.Check(r); err != nil {
			return err
		}
		if !r.HoldsValidText() {
			return fmt.Errorf("%w: %s holds identifier text that isn't UTF-8 or holds a NUL byte", storage.ErrInvalid, r)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return apply(&s, r)
	}); err != nil {
		return err
	}
	if err := check.Done(); err != nil {
		return err
	}
	if !b.KeepsLeases {
		fence(&s, now)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.publish(destination, copyOf(s))
}

// apply stores r in s as it stands.
func apply(s *state, r storage.Record) error {
	switch r.Kind() {
	case storage.RecordCounters:
		s.Sequence, s.InstanceEpoch, s.InstanceOwner = r.Counters.Sequence, r.Counters.InstanceEpoch, r.Counters.InstanceOwner
	case storage.RecordScope:
		s.Scopes[r.Scope.ID] = copyOf(*r.Scope)
	case storage.RecordWork:
		s.Works[r.Work.ID] = copyOf(*r.Work)
	case storage.RecordExecution:
		s.Executions[r.Execution.ID] = copyOf(*r.Execution)
	case storage.RecordEvent:
		if r.Event.Retired {
			s.Retired[r.Event.Event.ID] = copyOf(*r.Event)
		} else {
			s.Events[r.Event.Event.ID] = copyOf(*r.Event)
		}
	case storage.RecordWait:
		s.Waits[r.Wait.ID] = copyOf(*r.Wait)
	case storage.RecordTimer:
		s.Timers[r.Timer.ID] = copyOf(*r.Timer)
	case storage.RecordTimerVersion:
		s.TimerVersions[r.TimerVersion.ID] = r.TimerVersion.Revision
	case storage.RecordKV:
		if s.KV[r.KV.Namespace] == nil {
			s.KV[r.KV.Namespace] = map[string][]byte{}
		}
		s.KV[r.KV.Namespace][r.KV.Key] = bytes.Clone(r.KV.Value)
	case storage.RecordAudit:
		s.Audit = append(s.Audit, copyOf(*r.Audit))
	default:
		return fmt.Errorf("%w: %s", storage.ErrInvalid, r)
	}
	return nil
}

// database is one owner's hold on a Backend's state.
type database struct {
	*Memory
	b        *Backend
	location string
	once     sync.Once
}

func (d *database) Snapshot(ctx context.Context, path string, read func(storage.Tx) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	d.mu.Lock()
	d.cmu.RLock()
	s := copyOf(d.data)
	d.cmu.RUnlock()
	d.mu.Unlock()
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(s); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(buf.Bytes()); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return err
	}
	if read == nil {
		return nil
	}
	fill(&s)
	return (&Memory{data: s}).View(ctx, read)
}

func (d *database) Fence(ctx context.Context, now time.Time) error {
	if now.IsZero() {
		return storage.ErrInvalid
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cmu.Lock()
	fence(&d.data, now)
	d.cmu.Unlock()
	return ctx.Err()
}

func (d *database) IntegrityCheck(ctx context.Context) error { return ctx.Err() }
func (d *database) SchemaVersion() uint32                    { return d.b.Writes().Schema }
func (d *database) Stored(context.Context) (storage.StoredVersion, error) {
	return d.b.Writes(), nil
}

func (d *database) Close() error {
	d.once.Do(func() {
		d.b.mu.Lock()
		delete(d.b.open, d.location)
		d.b.mu.Unlock()
	})
	return nil
}
