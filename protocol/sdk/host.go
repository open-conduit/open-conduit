package sdk

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/jsonrpc"
	"github.com/open-conduit/open-conduit/storage"
)

// Host is the extension's client for the scoped extension-to-host methods.
// The host binds every call to the identity it started the process with;
// nothing here can name another extension's namespaces or scopes.
type Host struct {
	conn *jsonrpc.Conn
	srv  *Server
}

// StateDir is the private state directory the host gave at initialize ("" on
// a Host made by NewHost).
func (h *Host) StateDir() string {
	if h.srv == nil {
		return ""
	}
	return h.srv.StateDir()
}

// ExecutorDir is the state directory the host named at initialize for one
// of the extension's executors ("" when it named none).
func (h *Host) ExecutorDir(name string) string {
	if h.srv == nil {
		return ""
	}
	return h.srv.ExecutorDir(name)
}

// ResourceDir is the state directory the host named at initialize for one
// of the extension's resource provider types ("" when it named none).
func (h *Host) ResourceDir(typ string) string {
	if h.srv == nil {
		return ""
	}
	return h.srv.ResourceDir(typ)
}

// ContainerDir is the state directory the host named at initialize for one
// of the extension's container provider types ("" when it named none).
func (h *Host) ContainerDir(typ string) string {
	if h.srv == nil {
		return ""
	}
	return h.srv.ContainerDir(typ)
}

// ContainerHost is the host's container label (extension.ContainerLabelHost)
// named at initialize ("" when it named none).
func (h *Host) ContainerHost() string {
	if h.srv == nil {
		return ""
	}
	return h.srv.ContainerHost()
}

// ContainerFormerHosts are the host's former container labels named at
// initialize: a provider lists containers carrying one as the host's too,
// and labels no new one with one.
func (h *Host) ContainerFormerHosts() []string {
	if h.srv == nil {
		return nil
	}
	return h.srv.ContainerFormerHosts()
}

// ConfigDir is the operator's config file's directory the host named at
// initialize ("" for none).
func (h *Host) ConfigDir() string {
	if h.srv == nil {
		return ""
	}
	return h.srv.ConfigDir()
}

// NewHost returns a Host on an existing connection (tests).
func NewHost(conn *jsonrpc.Conn) *Host { return &Host{conn: conn} }

// WakeTask asks the host to run one of the extension's own tasks on its next
// pass, after making work for it that no Event or Work change shows.
func (h *Host) WakeTask(ctx context.Context, task string) error {
	return h.Call(ctx, "task.wake", protocol.TaskWakeParams{Task: task}, nil)
}

// Call makes any extension-to-host call.
func (h *Host) Call(ctx context.Context, method string, params, out any) error {
	return h.conn.Call(ctx, method, params, out)
}

// Get returns a KV value and its version; storage.ErrNotFound when absent.
func (h *Host) Get(ctx context.Context, namespace, key string) ([]byte, string, error) {
	var out protocol.KVGetResult
	if err := h.conn.Call(ctx, "kv.get", protocol.KVGetParams{Namespace: namespace, Key: key}, &out); err != nil {
		return nil, "", err
	}
	if !out.Found {
		return nil, "", storage.ErrNotFound
	}
	return out.Entry.Value, out.Entry.Version, nil
}

// List returns the entries under prefix in lexical key order, however many
// there are: it asks for them a page at a time. Each page is read on its
// own, so a key written meanwhile may or may not be among them; a Commit
// checks the versions it relies on.
func (h *Host) List(ctx context.Context, namespace, prefix string) ([]protocol.KVEntry, error) {
	p := protocol.KVListParams{Namespace: namespace, Prefix: prefix, Paged: true}
	var all []protocol.KVEntry
	for {
		var out protocol.KVListResult
		if err := h.conn.Call(ctx, "kv.list", p, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Entries...)
		if out.Next == "" {
			return all, nil
		}
		if out.Next <= p.After {
			return nil, errors.New("kv.list: the host's pages don't advance")
		}
		p.After = out.Next
	}
}

// Commit applies a precondition batch atomically; a failed check is
// storage.ErrConflict and changes nothing, as does a lease (b.Lease) no
// longer held, which is storage.ErrLeaseLost. On a host that can't check a
// lease, a batch with one is extension.ErrUnsupported and writes nothing.
func (h *Host) Commit(ctx context.Context, b protocol.KVCommitParams) error {
	_, err := h.CommitBatch(ctx, b)
	return err
}

// CommitBatch is Commit answering each of the batch's Emissions' outcomes:
// the Events the host accepted in the same transaction as its writes.
func (h *Host) CommitBatch(ctx context.Context, b protocol.KVCommitParams) (protocol.KVCommitResult, error) {
	if b.Lease != nil {
		if err := h.leased(ctx, *b.Lease); err != nil {
			return protocol.KVCommitResult{}, err
		}
	}
	return h.commitBatch(ctx, b)
}

// commitBatch is CommitBatch for a caller that has asked leased already.
func (h *Host) commitBatch(ctx context.Context, b protocol.KVCommitParams) (protocol.KVCommitResult, error) {
	var out protocol.KVCommitResult
	err := h.conn.Call(ctx, "kv.commit", b, &out)
	return out, err
}

// leased asks the host whether l is held, with a batch of nothing else: a
// host that predates the field would drop it from a batch with writes and
// apply them unfenced, but refuses this one as empty.
func (h *Host) leased(ctx context.Context, l protocol.LeaseRef) error {
	_, err := h.commitBatch(ctx, protocol.KVCommitParams{Lease: &l})
	if errors.Is(err, extension.ErrInvalid) {
		return fmt.Errorf("%w: this host can't fence a commit with a lease", extension.ErrUnsupported)
	}
	return err
}

// ArmTimer arms (or re-arms, guarded by expected) a recurring timer of one
// of the extension's recurrence kinds, whose Event is of its own families.
func (h *Host) ArmTimer(ctx context.Context, scope domain.ID, t domain.Timer, expected domain.Revision, kind string, spec []byte) error {
	return h.conn.Call(ctx, "timer.arm", protocol.TimerArmParams{ScopeID: string(scope), Timer: protocol.FromTimer(t), Expected: uint64(expected), Kind: kind, Spec: spec}, nil)
}

// CancelTimer cancels one of the extension's timers (an absent one is a
// no-op), guarded by expected.
func (h *Host) CancelTimer(ctx context.Context, id domain.ID, expected domain.Revision) error {
	return h.conn.Call(ctx, "timer.cancel", protocol.TimerCancelParams{ID: string(id), Expected: uint64(expected)}, nil)
}

// CancelWork cancels Work of the extension's own kinds, idempotent per key
// and guarded by expected; it answers the cancellation's Event.
func (h *Host) CancelWork(ctx context.Context, work domain.ID, expected domain.Revision, reason, key string) (domain.ID, error) {
	var out protocol.WorkCancelResult
	err := h.conn.Call(ctx, "work.cancel", protocol.WorkCancelParams{WorkID: string(work), Expected: uint64(expected), Reason: reason, Key: key}, &out)
	return domain.ID(out.EventID), err
}

// Update reads a key, applies fn and commits with a version check: a
// Transact of the connection's Store under storage.Retry, so a concurrent
// change to the key reruns fn over the new value. fn returns nil to delete.
func (h *Host) Update(ctx context.Context, namespace, key string, fn func(old []byte, found bool) ([]byte, error)) error {
	return storage.Retry(NewStore(h), storage.DefaultRetry).Transact(ctx, storage.Guard{Now: time.Now()}, func(tx storage.Tx) error {
		old, err := tx.Get(namespace, key)
		found := err == nil
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		value, err := fn(old, found)
		if err != nil {
			return err
		}
		if value == nil {
			return tx.Delete(namespace, key)
		}
		return tx.Put(namespace, key, value)
	})
}

// Accept derives one Event from parent (an accepted Event in a configured
// scope), committing the batch's KV writes atomically with it.
func (h *Host) Accept(ctx context.Context, p protocol.EventAcceptParams) (domain.AcceptedEvent, bool, error) {
	var out protocol.EventAcceptResult
	if err := h.conn.Call(ctx, "event.accept", p, &out); err != nil {
		return domain.AcceptedEvent{}, false, err
	}
	return out.Event.Domain(), out.Added, nil
}

// Deliver hands a delivery from the extension's own receiver to the host's
// ingress; the host answers only after durable acceptance, so the extension
// acknowledges upstream only after Deliver returns.
func (h *Host) Deliver(ctx context.Context, name string, d protocol.Delivery) ([]domain.AcceptedEvent, error) {
	accepted, _, err := h.DeliverAdded(ctx, name, d)
	return accepted, err
}

// DeliverAdded is Deliver that also reports, for each accepted Event,
// whether this delivery added it: false for one already accepted (the same
// source and delivery ID), such as an upstream retry. A host that doesn't
// report it is taken to have added each Event, so a retry is never claimed
// as one.
func (h *Host) DeliverAdded(ctx context.Context, name string, d protocol.Delivery) ([]domain.AcceptedEvent, []bool, error) {
	var out protocol.IngressDeliverResult
	if err := h.conn.Call(ctx, "ingress.deliver", protocol.IngressDeliverParams{Name: name, Delivery: d}, &out); err != nil {
		return nil, nil, err
	}
	accepted := make([]domain.AcceptedEvent, len(out.Accepted))
	added := make([]bool, len(out.Accepted))
	for i, a := range out.Accepted {
		accepted[i] = a.Domain()
		added[i] = i >= len(out.Added) || out.Added[i]
	}
	return accepted, added, nil
}

// Events reads accepted Events of configured scopes after a sequence, at most
// limit of them (up to protocol.MaxEventsPage, which zero asks for). It is
// short of that only at the end, however large the Events are: the host sends
// as many at a time as fit a message.
func (h *Host) Events(ctx context.Context, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	return h.events(ctx, "state.events", protocol.StateParams{After: after, Limit: limit})
}

// WorkEvents reads one Work's accepted Events of configured scopes after a
// sequence, those naming it and those routed to it, as Events does.
func (h *Host) WorkEvents(ctx context.Context, work domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	return h.events(ctx, "state.work_events", protocol.StateParams{ID: string(work), After: after, Limit: limit})
}

func (h *Host) events(ctx context.Context, method string, p protocol.StateParams) ([]domain.AcceptedEvent, error) {
	want := protocol.MaxEventsPage
	if p.Limit > 0 {
		want = min(p.Limit, want)
	}
	accepted := []domain.AcceptedEvent{}
	for {
		p.Limit = want - len(accepted)
		page, err := h.eventsPage(ctx, method, p)
		if err != nil {
			return nil, err
		}
		for _, a := range page.Events {
			accepted = append(accepted, a.Domain())
		}
		if page.Next == 0 || len(accepted) >= want {
			return accepted, nil
		}
		p.After = page.Next
	}
}

// eventsPage is one page of the Events p selects. A host that predates pages
// answers with no Next, so a full page of its has more after it too.
func (h *Host) eventsPage(ctx context.Context, method string, p protocol.StateParams) (protocol.EventsPage, error) {
	p.Paged = true
	var page protocol.EventsPage
	if err := h.conn.Call(ctx, method, p, &page); err != nil {
		return protocol.EventsPage{}, err
	}
	if page.Next != 0 && page.Next <= p.After {
		return protocol.EventsPage{}, fmt.Errorf("%s: the host's pages don't advance", method)
	}
	return page, nil
}

// Works lists Work of configured scopes (one scope when scope is set), a
// page at a time (QueryWorks).
func (h *Host) Works(ctx context.Context, scope domain.ID) ([]domain.Work, error) {
	return h.QueryWorks(ctx, storage.WorkQuery{ScopeID: scope}, nil)
}

// QueryWorks lists the Work q selects (storage.WorkQuery) of configured
// scopes and the extension's own kinds, in q.Order after q.After, at most
// q.Limit (zero is all), through state.works. The host reads them through
// its indexes, a page of at most protocol.MaxWorksPage at a time, so the
// cost follows the Work q selects, not every Work ever made. With
// correlation set it is the Work owning that key, if q selects it. q.Within
// is the host's to set and is ignored. The protocol doesn't carry q.Key, so
// with it the cost follows the Work the rest of q selects.
func (h *Host) QueryWorks(ctx context.Context, q storage.WorkQuery, correlation *domain.CorrelationKey) ([]domain.Work, error) {
	if !q.Order.Valid() || q.Limit < 0 {
		return nil, storage.ErrInvalid
	}
	q.Within = nil
	if q.Key != "" {
		rest := q
		rest.Key, rest.After, rest.Limit = "", nil, 0
		works, err := h.QueryWorks(ctx, rest, correlation)
		if err != nil {
			return nil, err
		}
		page, _ := storage.SelectWorks(works, q)
		return page, nil
	}
	all := []domain.Work{}
	for {
		page := protocol.MaxWorksPage
		if q.Limit > 0 && q.Limit-len(all) < page {
			page = q.Limit - len(all)
		}
		pq := q
		pq.Limit = page
		p := protocol.WorksParams(pq, correlation)
		p.Paged = true
		var out protocol.WorksPage
		if err := h.conn.Call(ctx, "state.works", p, &out); err != nil {
			return nil, err
		}
		got := make([]domain.Work, 0, len(out.Works))
		for _, w := range out.Works {
			if d := w.Domain(); correlation == nil || slices.Contains(d.CorrelationKeys, *correlation) {
				got = append(got, d)
			}
		}
		// A host that predates the query answers every Work in one page:
		// keep what q selects.
		if len(out.Works) > page {
			sel, _ := storage.SelectWorks(got, q)
			return sel, nil
		}
		sel, _ := storage.SelectWorks(got, pq)
		all = append(all, sel...)
		if correlation != nil || q.Limit > 0 && len(all) >= q.Limit {
			return all, nil
		}
		if out.Next != nil {
			next := storage.WorkKey{At: out.Next.At, ID: domain.ID(out.Next.ID)}
			if q.After != nil {
				first, second := *q.After, next
				if q.Order.Descending() {
					first, second = second, first
				}
				if !first.Before(second) {
					return nil, errors.New("state.works: the host's pages don't advance")
				}
			}
			q.After = &next
			continue
		}
		// The end, but for a host that predates the marker, which may have
		// more after a full page, even one holding nothing q selects: it
		// ignores what it predates of q too.
		sent, _ := storage.SelectWorks(got, storage.WorkQuery{Order: q.Order, After: q.After})
		if len(out.Works) < page || len(sent) == 0 {
			return all, nil
		}
		k := q.Order.Key(sent[len(sent)-1])
		q.After = &k
	}
}

// Attempts lists the attempts q selects, one Work's by number and by nothing
// else (storage.ExecutionQuery.ByAttemptAlone), through state.executions, a
// page at a time: the host reads and sends only those after q.After, at most
// q.Limit (zero is all), however many the Work has had. A host that predates
// pages sends every attempt, of which these are kept.
func (h *Host) Attempts(ctx context.Context, q storage.ExecutionQuery) ([]domain.Execution, error) {
	if !q.ByAttemptAlone() {
		return nil, storage.ErrInvalid
	}
	all := []domain.Execution{}
	if q.After != nil && q.After.Attempt == 0 && q.Order.Descending() {
		return all, nil // Nothing is below the first; the wire's 0 is no cursor.
	}
	after := q.After
	for {
		p := protocol.ExecutionsParams(q)
		if q.Limit > 0 {
			p.Limit = q.Limit - len(all)
		}
		var out protocol.ExecutionsPage
		if err := h.conn.Call(ctx, "state.executions", p, &out); err != nil {
			return nil, err
		}
		for _, x := range out.Executions {
			if d := x.Domain(); after == nil || q.Order.Before(*after, storage.KeyOf(d)) {
				all = append(all, d)
			}
		}
		if out.Next == 0 || q.Limit > 0 && len(all) >= q.Limit {
			break
		}
		next := storage.ExecutionKey{Attempt: out.Next}
		if q.After != nil && !q.Order.Before(*q.After, next) {
			return nil, errors.New("state.executions: the host's pages don't advance")
		}
		q.After = &next
	}
	slices.SortFunc(all, func(a, b domain.Execution) int {
		if q.Order.Descending() {
			a, b = b, a
		}
		return cmp.Compare(a.Attempt, b.Attempt)
	})
	if q.Limit > 0 && len(all) > q.Limit {
		all = all[:q.Limit]
	}
	return all, nil
}

// Execution reads one attempt by its ID (state.execution). An attempt of
// Work outside the extension's scopes, and not of its own kinds, is not
// found.
func (h *Host) Execution(ctx context.Context, id domain.ID) (domain.Execution, error) {
	var out protocol.Execution
	if err := h.conn.Call(ctx, "state.execution", protocol.StateParams{ID: string(id)}, &out); err != nil {
		return domain.Execution{}, err
	}
	return out.Domain(), nil
}

// EventByDelivery reads the Event with a delivery identity
// (state.delivery), read from the host's index. One outside the
// extension's scopes is not found.
func (h *Host) EventByDelivery(ctx context.Context, source, deliveryID string) (domain.AcceptedEvent, error) {
	var out protocol.AcceptedEvent
	if err := h.conn.Call(ctx, "state.delivery", protocol.StateParams{Source: source, DeliveryID: deliveryID}, &out); err != nil {
		return domain.AcceptedEvent{}, err
	}
	return out.Domain(), nil
}

// Pending is the input routed to work that no attempt of it has read yet,
// oldest first (state.pending). A Work outside the extension's scopes, and
// not of its own kinds, is refused as not found.
func (h *Host) Pending(ctx context.Context, work domain.ID) ([]protocol.PendingInput, error) {
	var out []protocol.PendingInput
	if err := h.conn.Call(ctx, "state.pending", protocol.StateParams{ID: string(work)}, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// Retry is what the runtime will do about work's latest failed attempt
// (state.retry), nil when its latest attempt didn't fail. A Work outside the
// extension's scopes, and not of its own kinds, is refused as not found.
func (h *Host) Retry(ctx context.Context, work domain.ID) (*protocol.RetryStatus, error) {
	var out *protocol.RetryStatus
	if err := h.conn.Call(ctx, "state.retry", protocol.StateParams{ID: string(work)}, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// Hold is what keeps work from starting though it has input (state.hold), nil
// when nothing holds it. A Work outside the extension's scopes, and not of its
// own kinds, is refused as not found.
func (h *Host) Hold(ctx context.Context, work domain.ID) (*protocol.HoldStatus, error) {
	var out *protocol.HoldStatus
	if err := h.conn.Call(ctx, "state.hold", protocol.StateParams{ID: string(work)}, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// StartDelay is why the host hasn't started work that is ready though nothing
// holds it (state.start_delay), nil when nothing is known to keep it back. A
// Work outside the extension's scopes, and not of its own kinds, is refused as
// not found.
func (h *Host) StartDelay(ctx context.Context, work domain.ID) (*protocol.StartDelay, error) {
	var out *protocol.StartDelay
	if err := h.conn.Call(ctx, "state.start_delay", protocol.StateParams{ID: string(work)}, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// WaitProgress sets the progress line of work's active Wait ("3 of 7 checks
// finished"), which one of the extension's own operations declared; ""
// clears it. Another's Wait is refused as unauthorized, and Work with no
// active Wait as not found.
func (h *Host) WaitProgress(ctx context.Context, work domain.ID, progress string) error {
	return h.conn.Call(ctx, "wait.progress", protocol.WaitProgressParams{WorkID: string(work), Progress: progress}, nil)
}

// Secrets resolves secret names bound to the extension's entry in scope. To
// check a webhook delivery, call it with extension.WithDeliveryCheck(ctx).
func (h *Host) Secrets(ctx context.Context, scope domain.ID, names ...string) (map[string]string, error) {
	var out protocol.SecretResolveResult
	err := h.conn.Call(ctx, "secret.resolve", protocol.SecretResolveParams{ScopeID: string(scope), Delivery: extension.DeliveryCheck(ctx), Names: names}, &out)
	return out.Values, err
}

// EntrySandbox plans a launch of one of the extension's own processes for
// its entry in scope, in the sandbox that entry names (an entry type
// declared with a sandbox, protocol.ExtensionDecl.Sandbox): the host plans
// it with the entry's provider and policy and makes the directory it runs
// in, its working and run directory both. Run plan.Argv with plan.Env in
// dir and nothing else; any error means nothing may run.
func (h *Host) EntrySandbox(ctx context.Context, scope domain.ID, entry string, needs extension.SandboxNeeds, launch extension.SandboxLaunch) (plan extension.SandboxPlan, dir string, err error) {
	var out protocol.EntrySandboxResult
	err = h.conn.Call(ctx, "sandbox.entry_plan", protocol.EntrySandboxParams{Scope: string(scope), Entry: entry, Needs: protocol.FromSandboxNeeds(needs), Launch: protocol.FromSandboxLaunch(launch)}, &out)
	if err != nil {
		return extension.SandboxPlan{}, "", err
	}
	return out.Plan.Extension(), out.Dir, nil
}

// ConnectionSecrets resolves secret names of a connection one of the
// extension's entries in scope names (07-03), or one of the scope's
// bindings names when it is of one of the extension's connection types
// (an operation's Authority.Connection): the keys of the connection's
// secret_refs, never the references. To check a webhook delivery, call it
// with extension.WithDeliveryCheck(ctx).
func (h *Host) ConnectionSecrets(ctx context.Context, scope domain.ID, connection string, names ...string) (map[string]string, error) {
	var out protocol.SecretResolveResult
	err := h.conn.Call(ctx, "secret.resolve", protocol.SecretResolveParams{ScopeID: string(scope), Connection: connection, Delivery: extension.DeliveryCheck(ctx), Names: names}, &out)
	return out.Values, err
}

// BindingSecrets resolves secret names a binding in scope selects, when
// the binding's executor is one of the extension's own: the values each of
// its runs is given, for a doctor check that the binding's credential works.
// The host refuses any other binding or name.
func (h *Host) BindingSecrets(ctx context.Context, scope domain.ID, binding string, names ...string) (map[string]string, error) {
	var out protocol.SecretResolveResult
	err := h.conn.Call(ctx, "secret.resolve", protocol.SecretResolveParams{ScopeID: string(scope), Binding: binding, Names: names}, &out)
	return out.Values, err
}

// UnresolvedBindingSecrets reports the secrets a binding in scope selects
// for its runs, with the named grants it offers applied, that don't resolve
// now, when one of the extension's own route handlers serves a route of the
// scope that binds it: names and safe codes only, never values. The host
// refuses any other binding, or a grant the binding doesn't offer.
func (h *Host) UnresolvedBindingSecrets(ctx context.Context, scope domain.ID, binding string, grants ...string) ([]extension.UnresolvedSecret, error) {
	var out protocol.SecretUnresolvedResult
	if err := h.conn.Call(ctx, "secret.unresolved", protocol.SecretUnresolvedParams{ScopeID: string(scope), Binding: binding, Grants: grants}, &out); err != nil {
		return nil, err
	}
	return out.Extension(), nil
}

var _ extension.KeptSecrets = (*Host)(nil)

// KeepSecret stores or replaces a secret the extension keeps for itself in
// the daemon's secret store (manifest sign_ins; extension.KeptSecrets). A
// name somebody else stored is refused as extension.ErrSecretTaken.
func (h *Host) KeepSecret(ctx context.Context, name, value string) error {
	err := h.conn.Call(ctx, "secret.keep", protocol.SecretKeepParams{Name: name, Value: value}, nil)
	if protocol.ErrorCode(err) == protocol.CodeConflict {
		return extension.ErrSecretTaken
	}
	return err
}

// KeptSecret reads one as it is now, storage.ErrNotFound for one the
// extension doesn't keep.
func (h *Host) KeptSecret(ctx context.Context, name string) (string, error) {
	var out protocol.SecretKeptResult
	err := h.conn.Call(ctx, "secret.kept", protocol.SecretKeptParams{Name: name}, &out)
	return out.Value, err
}

// DropSecret removes one from the store.
func (h *Host) DropSecret(ctx context.Context, name string) error {
	return h.conn.Call(ctx, "secret.drop", protocol.SecretKeptParams{Name: name}, nil)
}

// Artifact writes an immutable artifact in acknowledged chunks.
func (h *Host) Artifact(ctx context.Context, mediaType string, data []byte) (domain.ArtifactRef, error) {
	var created protocol.ArtifactCreateResult
	if err := h.conn.Call(ctx, "artifact.create", protocol.ArtifactCreateParams{MediaType: mediaType}, &created); err != nil {
		return domain.ArtifactRef{}, err
	}
	for len(data) > 0 {
		n := min(len(data), protocol.MaxChunkBytes)
		if err := h.conn.Call(ctx, "artifact.write", protocol.ArtifactWriteParams{Writer: created.Writer, Chunk: data[:n]}, nil); err != nil {
			_ = h.conn.Call(context.Background(), "artifact.abort", protocol.ArtifactTarget{Writer: created.Writer}, nil)
			return domain.ArtifactRef{}, err
		}
		data = data[n:]
	}
	var ref protocol.ArtifactRef
	if err := h.conn.Call(ctx, "artifact.commit", protocol.ArtifactTarget{Writer: created.Writer}, &ref); err != nil {
		return domain.ArtifactRef{}, err
	}
	return ref.Domain(), nil
}

// Capture records a named telemetry event in the host's telemetry events
// log, which every telemetry sink receives (permission telemetry.capture).
// scope is one of the extension's configured scopes, or "" for one about
// the machine; the zero time is the host's now.
func (h *Host) Capture(ctx context.Context, scope domain.ID, name string, at time.Time, props map[string]any) error {
	return h.conn.Call(ctx, "telemetry.capture", protocol.TelemetryEvent{ScopeID: string(scope), Name: name, At: at, Properties: props}, nil)
}

// SettleHold settles the hold the extension's start gate placed on work
// (permission work.start_gate): admit lets its next start through once;
// otherwise the Work is cancelled. reason goes in its history; key makes
// it idempotent.
func (h *Host) SettleHold(ctx context.Context, work domain.ID, admit bool, reason, key string) (domain.ID, error) {
	var out protocol.WorkSettleHoldResult
	err := h.conn.Call(ctx, "work.settle_hold", protocol.WorkSettleHoldParams{WorkID: string(work), Admit: admit, Reason: reason, Key: key}, &out)
	return domain.ID(out.EventID), err
}

// RenderOwned renders an input Event for an agent's prompt through the
// extension that owns its family (an executor's prompt; manifest
// executors); false leaves it to the caller's own rendering.
func (h *Host) RenderOwned(ctx context.Context, e domain.Event) (string, bool, error) {
	var out protocol.EventRenderResult
	err := h.conn.Call(ctx, "event.render_owned", protocol.EventRenderOwnedParams{Event: protocol.FromEvent(e)}, &out)
	return out.Text, out.OK, err
}

// WaitTarget resolves a named wait target of kind in one of the
// extension's scopes ("job" for a `job:<name>` condition) through the
// extensions that resolve that kind (a wait operation's; manifest wait
// operations): the correlation key and Event types that end it.
func (h *Host) WaitTarget(ctx context.Context, scope domain.ID, kind, name string) (domain.CorrelationKey, []string, bool, error) {
	var out protocol.WaitTargetResult
	err := h.conn.Call(ctx, "wait.target", protocol.WaitTargetParams{ScopeID: string(scope), Kind: kind, Name: name}, &out)
	return out.Key.Domain(), out.Types, out.OK, err
}

// Authorize answers whether scope from, one of the extension's, may read
// ("read", authorization.read_scopes) or file in ("file",
// authorization.file_scopes) scope to under the operator's configuration.
// A refusal is an error saying how the operator would allow it.
func (h *Host) Authorize(ctx context.Context, kind string, from, to domain.ID) error {
	var out protocol.ScopeAuthorizeResult
	if err := h.conn.Call(ctx, "scope.authorize", protocol.ScopeAuthorizeParams{Kind: kind, From: string(from), To: string(to)}, &out); err != nil {
		return err
	}
	if !out.Allowed {
		return errors.New(out.Reason)
	}
	return nil
}

// Act invokes an action for a person the extension identified on its own
// surface (permission action.submit), such as answering an approval
// request from a button they pressed. The host calls the provider with the
// caller {Kind: the extension's name, ID: r.Caller}; a refusal is the
// provider's *extension.OperationError.
func (h *Host) Act(ctx context.Context, r extension.ActRequest) (extension.ActResult, error) {
	var out protocol.ActionSubmitResult
	err := h.conn.Call(ctx, "action.submit", protocol.ActionSubmitParams{ScopeID: string(r.Scope), WorkID: string(r.Work), Provider: r.Provider, Action: r.Action, Input: r.Input, Caller: r.Caller, Key: r.Key}, &out)
	if err != nil {
		return extension.ActResult{}, err
	}
	return extension.ActResult{Event: out.Event.Domain(), Added: out.Added, Message: out.Message}, nil
}

// Actions lists what every provider offers now on scope, or on work in it
// (permission action.submit), so the package can show them on its own
// surface for Act to take.
func (h *Host) Actions(ctx context.Context, scope, work domain.ID) ([]extension.ActionOffer, error) {
	var out protocol.ActionListResult
	if err := h.conn.Call(ctx, "action.list", protocol.ActionListParams{ScopeID: string(scope), WorkID: string(work)}, &out); err != nil {
		return nil, err
	}
	offers := make([]extension.ActionOffer, 0, len(out.Actions))
	for _, a := range out.Actions {
		offers = append(offers, extension.ActionOffer{Provider: a.Provider, Action: extension.Action{ID: a.ID, Label: a.Label, Prompt: a.Prompt, Choices: a.Choices, Detail: a.Detail, Awaited: a.Awaited}})
	}
	return offers, nil
}

// Requests lists the requests every provider reports on work in scope
// (permission action.submit): open and settled, with who may answer each.
func (h *Host) Requests(ctx context.Context, scope, work domain.ID) ([]extension.RequestOffer, error) {
	var out protocol.RequestListResult
	if err := h.conn.Call(ctx, "request.list", protocol.RequestListParams{ScopeID: string(scope), WorkID: string(work)}, &out); err != nil {
		return nil, err
	}
	offers := make([]extension.RequestOffer, 0, len(out.Requests))
	for _, r := range out.Requests {
		offers = append(offers, extension.RequestOffer{Provider: r.Provider, Request: r.Request.Extension()})
	}
	return offers, nil
}

// ConfigBase reads the configuration now (permission config.read): its
// generation and hash, and a handle on its text with the text itself
// redacted. The host keeps the reference text.
func (h *Host) ConfigBase(ctx context.Context) (protocol.ConfigBaseResult, error) {
	var out protocol.ConfigBaseResult
	err := h.conn.Call(ctx, "config.base", struct{}{}, &out)
	return out, err
}

// ConfigEdit makes one edit (op add, replace or remove at a JSON pointer)
// to the text behind handle; the host holds the result as a new candidate
// (permission config.read). value may set a new reference.
func (h *Host) ConfigEdit(ctx context.Context, handle, op, pointer string, value json.RawMessage) (protocol.ConfigEditResult, error) {
	var out protocol.ConfigEditResult
	err := h.conn.Call(ctx, "config.edit", protocol.ConfigEditParams{Handle: handle, Op: op, Pointer: pointer, Value: value}, &out)
	return out, err
}

// ConfigValidate validates the candidate behind handle as POST
// /config/validate would (permission config.read), without reading a folder
// the active config doesn't have: an admin's apply reads and checks that.
func (h *Host) ConfigValidate(ctx context.Context, handle string) (protocol.ConfigValidateResult, error) {
	var out protocol.ConfigValidateResult
	err := h.conn.Call(ctx, "config.validate", protocol.ConfigHandleParams{Handle: handle}, &out)
	return out, err
}

// ConfigTrace traces one of a scope's named samples against the candidate
// behind handle, writing nothing; with no sample it lists the scope's
// samples (permission config.read).
func (h *Host) ConfigTrace(ctx context.Context, handle, scope, sample string) (protocol.ConfigTraceResult, error) {
	var out protocol.ConfigTraceResult
	err := h.conn.Call(ctx, "config.trace", protocol.ConfigTraceParams{Handle: handle, Scope: scope, Sample: sample}, &out)
	return out, err
}

// Probes lists the setup probes the host, its extensions and its executors
// offer, by full name (permission probes).
func (h *Host) Probes(ctx context.Context) ([]protocol.ProbeInfo, error) {
	var out protocol.ProbeListResult
	err := h.conn.Call(ctx, "probe.list", struct{}{}, &out)
	return out.Probes, err
}

// Probe runs one setup probe (permission probes). A probe that ran and
// failed answers its reason in Error.
func (h *Host) Probe(ctx context.Context, name string, args map[string]string) (protocol.ProbeRunResult, error) {
	return h.ProbeIn(ctx, "", name, args)
}

// ProbeIn is Probe for a session in scope, which a probe that reads through
// a connection needs: the host runs it only for a connection that scope's
// authorization grants.
func (h *Host) ProbeIn(ctx context.Context, scope domain.ID, name string, args map[string]string) (protocol.ProbeRunResult, error) {
	var out protocol.ProbeRunResult
	err := h.conn.Call(ctx, "probe.run", protocol.ProbeRunParams{Name: name, Args: args, ScopeID: string(scope)}, &out)
	return out, err
}
