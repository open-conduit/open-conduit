package reference

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Toolbelt is a volatile authority double over the public storage contract.
// It is not a management server or an implementation of scheduling/wake policy.
type Toolbelt struct {
	mu            sync.Mutex
	Store         storage.Store
	Now           func() time.Time
	tokens        map[string]extension.Authority
	registrations map[string]bool
	operations    map[string]extension.Operation
	events        map[string]bool
	sealed        map[string]bool
	// entryScopes are the scopes each entry operation may be called from.
	entryScopes map[string][]domain.ID
	// files are the files each execution holds, by execution and ID.
	files map[string]heldFile
}

type heldFile struct {
	file extension.File
	data []byte
}

func NewToolbelt(s storage.Store, now func() time.Time) *Toolbelt {
	return &Toolbelt{Store: s, Now: now, tokens: map[string]extension.Authority{}, registrations: map[string]bool{}, operations: map[string]extension.Operation{}, events: map[string]bool{}, sealed: map[string]bool{}, entryScopes: map[string][]domain.ID{}, files: map[string]heldFile{}}
}
func builtin(n string) bool {
	return n == extension.Emit || n == extension.CreateWork || n == extension.CancelWork || n == extension.Wait || n == extension.DeclareOutcome || n == extension.ReadContext
}
func (t *Toolbelt) Register(r extension.Registration) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !extension.RegistrationName(r.Name) || r.Version != extension.ContractVersion {
		return fmt.Errorf("%w: registration name %q", extension.ErrInvalid, r.Name)
	}
	if t.registrations[r.Name] {
		return fmt.Errorf("%w: extension %q is already registered", extension.ErrConflict, r.Name)
	}
	entries, scopes, err := extension.ExpandEntryOperations(r)
	if err != nil {
		return err
	}
	r.Operations = append(append([]extension.Operation(nil), r.Operations...), entries...)
	names, events := map[string]bool{}, map[string]bool{}
	for _, op := range r.Operations {
		if op.Name == "" || op.Handler == nil {
			return extension.ErrInvalid
		}
		if builtin(op.Name) {
			return fmt.Errorf("%w: operation %q is a builtin", extension.ErrConflict, op.Name)
		}
		if !extension.OwnsOperation(r.Name, op.Name) {
			return fmt.Errorf("%w: extension %q may register only %s.<name>, not %q", extension.ErrInvalid, r.Name, r.Name, op.Name)
		}
		if t.operations[op.Name].Handler != nil || names[op.Name] {
			return fmt.Errorf("%w: operation %q is already registered", extension.ErrConflict, op.Name)
		}
		names[op.Name] = true
	}
	for _, n := range r.EventTypes {
		if n == "" {
			return extension.ErrInvalid
		}
		if events[n] || t.events[n] {
			return extension.ErrConflict
		}
		events[n] = true
	}
	for _, n := range r.SealedEventTypes {
		if !events[n] {
			return extension.ErrInvalid
		}
	}
	t.registrations[r.Name] = true
	for _, op := range r.Operations {
		t.operations[op.Name] = op
	}
	for name, in := range scopes {
		t.entryScopes[name] = in
	}
	for _, n := range r.EventTypes {
		t.events[n] = true
	}
	for _, n := range r.SealedEventTypes {
		t.sealed[n] = true
	}
	return nil
}
func (t *Toolbelt) Issue(_ context.Context, a extension.Authority) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if a.WorkID == "" || a.ScopeID == "" || a.ExecutionID == "" || a.Lease.ExecutionID != a.ExecutionID || !a.ExpiresAt.After(t.Now()) {
		return "", extension.ErrUnauthorized
	}
	for _, op := range a.Operations {
		if !builtin(op) && t.operations[op].Handler == nil {
			return "", extension.ErrUndeclared
		}
	}
	for _, n := range a.EventTypes {
		if !t.events[n] {
			return "", extension.ErrUndeclared
		}
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	token := hex.EncodeToString(b)
	a.Operations = append([]string(nil), a.Operations...)
	a.EventTypes = append([]string(nil), a.EventTypes...)
	t.tokens[token] = a
	return token, nil
}
func (t *Toolbelt) Revoke(_ context.Context, token string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.tokens, token)
	return nil
}
func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}
func (t *Toolbelt) Call(ctx context.Context, token string, c extension.ToolCall) (extension.ToolResult, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	a, ok := t.tokens[token]
	if !ok || !a.ExpiresAt.After(t.Now()) || c.ScopeID != "" && c.ScopeID != a.ScopeID || c.WorkID != "" && c.WorkID != a.WorkID || c.ExecutionID != "" && c.ExecutionID != a.ExecutionID {
		return extension.ToolResult{}, extension.ErrUnauthorized
	}
	if !builtin(c.Operation) && t.operations[c.Operation].Handler == nil {
		return extension.ToolResult{}, extension.ErrUndeclared
	}
	if in, entry := t.entryScopes[c.Operation]; entry && !slices.Contains(in, a.ScopeID) {
		return extension.ToolResult{}, extension.ErrUndeclared
	}
	if !contains(a.Operations, c.Operation) {
		return extension.ToolResult{}, extension.ErrUnauthorized
	}
	var out extension.ToolResult
	handle := false
	err := t.Store.Transact(ctx, storage.Guard{Now: t.Now(), Lease: &a.Lease}, func(tx storage.Tx) error {
		out, handle = extension.ToolResult{}, false
		w, err := tx.Work(a.WorkID)
		if err != nil {
			return err
		}
		x, err := tx.Execution(a.ExecutionID)
		if err != nil {
			return err
		}
		if w.ScopeID != a.ScopeID || x.WorkID != a.WorkID || x.TriggerID != a.TriggerID {
			return extension.ErrUnauthorized
		}
		switch c.Operation {
		case extension.ReadContext:
			out.Context = w.Context
		case extension.Emit:
			if c.Event == nil {
				return extension.ErrInvalid
			}
			e := *c.Event
			if !t.events[e.Type] || !contains(a.EventTypes, e.Type) {
				return extension.ErrUndeclared
			}
			if t.sealed[e.Type] {
				return extension.ErrUnauthorized
			}
			if e.CausationID != "" && e.CausationID != a.TriggerID || e.WorkID != "" && e.WorkID != a.WorkID || e.ExecutionID != "" && e.ExecutionID != a.ExecutionID {
				return extension.ErrUnauthorized
			}
			e.WorkID, e.ExecutionID, e.CausationID = a.WorkID, a.ExecutionID, a.TriggerID
			e.Source, e.ReceivedAt = "execution/"+string(a.ExecutionID), t.Now()
			if e.CorrelationKey != nil {
				owned := false
				for _, k := range w.CorrelationKeys {
					if k == *e.CorrelationKey {
						owned = true
					}
				}
				if !owned {
					return extension.ErrUnauthorized
				}
			}
			accepted, _, err := tx.AcceptEvent(e)
			if err != nil {
				return err
			}
			out.Event = &accepted
		case extension.CreateWork:
			if c.Child == nil {
				return extension.ErrInvalid
			}
			child := *c.Child
			if child.ScopeID != "" && child.ScopeID != a.ScopeID || child.ParentID != "" && child.ParentID != a.WorkID || !a.GrantsWorkKind(child.Kind) {
				return extension.ErrUnauthorized
			}
			for _, k := range child.CorrelationKeys {
				owner, _, _ := strings.Cut(k.Source, "/")
				if t.registrations[owner] || owner == "core" || strings.HasPrefix(owner, "core.") {
					return &extension.OperationError{Code: extension.CodeKeyNotYours, Message: "that key's namespace belongs to " + owner}
				}
			}
			child.ScopeID, child.ParentID, child.State = a.ScopeID, a.WorkID, domain.WorkReady
			if err := tx.PutWork(child, 0); err != nil {
				return err
			}
			saved, err := tx.Work(child.ID)
			if err != nil {
				return err
			}
			out.Work = &saved
			created := domain.Event{ID: domain.ID("child-created/" + string(child.ID)), Type: "core.work.created", Source: "execution/" + string(a.ExecutionID), DeliveryID: "child-created/" + string(child.ID), CausationID: a.TriggerID, WorkID: a.WorkID, ExecutionID: a.ExecutionID, OccurredAt: t.Now(), ReceivedAt: t.Now()}
			accepted, _, err := tx.AcceptEvent(created)
			if err != nil {
				return err
			}
			out.Event = &accepted
		case extension.CancelWork:
			if c.Cancel == nil || c.Cancel.Work == "" || len(c.Cancel.Reason) > extension.MaxCancelReason {
				return extension.ErrInvalid
			}
			child, err := tx.Work(c.Cancel.Work)
			if errors.Is(err, storage.ErrNotFound) || err == nil && (child.ParentID != a.WorkID || child.ScopeID != a.ScopeID) {
				return extension.ErrUnauthorized
			}
			if err != nil {
				return err
			}
			if child.State.Terminal() {
				return &extension.OperationError{Code: extension.CodeWorkEnded, Message: "that Work has already ended"}
			}
			child.State = domain.WorkCancelled
			if err := tx.PutWork(child, child.Revision); err != nil {
				return err
			}
			saved, err := tx.Work(child.ID)
			if err != nil {
				return err
			}
			out.Work = &saved
			data, err := json.Marshal(domain.ChildCancel{Parent: string(a.WorkID), Execution: string(a.ExecutionID), Reason: c.Cancel.Reason})
			if err != nil {
				return err
			}
			cancel := domain.Event{ID: domain.ID("child-cancel/" + string(child.ID)), Type: domain.TypeChildCancel, Source: domain.LineageSource, DeliveryID: "child-cancel/" + string(child.ID), CausationID: a.TriggerID, WorkID: child.ID, OccurredAt: t.Now(), ReceivedAt: t.Now(), Data: domain.Payload{Schema: domain.SchemaChildCancel, Data: data}}
			accepted, _, err := tx.AcceptEvent(cancel)
			if err != nil {
				return err
			}
			out.Event = &accepted
		case extension.DeclareOutcome:
			if c.Outcome == nil {
				return extension.ErrInvalid
			}
			if err := extension.ValidateResult(extension.Result{Outcome: *c.Outcome}); err != nil {
				return err
			}
			// Waiting must register its predicate atomically using wait, not this call.
			if c.Outcome.Kind == domain.OutcomeWaiting {
				return extension.ErrInvalid
			}
			x.Outcome = c.Outcome
			x.State = domain.ExecutionState(c.Outcome.Kind)
			return tx.PutExecution(x, x.Revision)
		case extension.Wait:
			if c.Wait == nil {
				return extension.ErrInvalid
			}
			match := c.Wait.Match
			if len(match.Keys) == 0 && len(match.Types) == 0 && c.Wait.Timeout != nil {
				match = domain.EventMatch{Keys: w.CorrelationKeys, Types: []string{domain.TypeWaitTimeout}}
			}
			wait := domain.Wait{ID: domain.ID("wait/" + string(a.ExecutionID)), WorkID: a.WorkID, ExecutionID: a.ExecutionID, State: domain.WaitActive, Match: match, AfterSequence: c.Wait.AfterSequence}
			if c.Wait.Timeout != nil {
				timerID := domain.ID("timeout/" + string(a.ExecutionID))
				wait.TimeoutTimerID = timerID
				e := domain.Event{ID: timerID, Type: domain.TypeWaitTimeout, Source: "core.timer", DeliveryID: string(timerID), CausationID: a.TriggerID, WorkID: a.WorkID, ExecutionID: a.ExecutionID}
				if err := tx.PutTimer(domain.Timer{ID: timerID, FireAt: *c.Wait.Timeout, Event: e}, 0); err != nil {
					return err
				}
			}
			x.Outcome = &domain.Outcome{Kind: domain.OutcomeWaiting}
			x.State = domain.ExecutionWaiting
			if err := tx.PutExecution(x, x.Revision); err != nil {
				return err
			}
			w.State = domain.WorkWaiting
			if err := tx.PutWork(w, w.Revision); err != nil {
				return err
			}
			if err := tx.PutWait(wait, 0); err != nil {
				return err
			}
			saved, err := tx.Wait(wait.ID)
			if err != nil {
				return err
			}
			out.Wait = &saved
		default:
			// A handler runs once the call is authorized, outside the
			// transaction: a transaction may run again, and an operation's
			// effect must not.
			handle = true
		}
		return nil
	})
	if errors.Is(err, storage.ErrLeaseLost) {
		err = extension.ErrUnauthorized
	}
	if err != nil {
		return extension.ToolResult{}, err
	}
	if handle {
		a.Operations = append([]string(nil), a.Operations...)
		a.EventTypes = append([]string(nil), a.EventTypes...)
		// A file the input names must be one the execution holds; the
		// handler is told it as held.
		named, ok, err := extension.NamedFile(c.Input.Data)
		if err != nil {
			return extension.ToolResult{}, err
		}
		if ok {
			held, holds := t.files[fileKey(a.ExecutionID, named.ID)]
			if !holds {
				return extension.ToolResult{}, extension.ErrUnauthorized
			}
			if c.Input.Data, err = extension.WithFile(c.Input.Data, held.file); err != nil {
				return extension.ToolResult{}, err
			}
			ctx = extension.WithCallFiles(ctx, []extension.File{held.file})
		}
		if out.Output, err = t.operations[c.Operation].Handler(ctx, a, c.Input); err != nil {
			return extension.ToolResult{}, err
		}
		// A file handed back is one the execution then holds. The double
		// keeps no store of its own, so only a file it holds already can
		// be handed back.
		handed, ok, err := extension.OutputFile(out.Output)
		if err != nil {
			return extension.ToolResult{}, err
		}
		if ok {
			if _, holds := t.files[fileKey(a.ExecutionID, handed.ID)]; !holds {
				return extension.ToolResult{}, extension.ErrInvalid
			}
		}
	}
	return out, nil
}

var _ extension.ToolbeltFiles = (*Toolbelt)(nil)

func fileKey(execution domain.ID, id string) string { return string(execution) + "\x00" + id }

// authority is token's authority while it may still act.
func (t *Toolbelt) authority(token string) (extension.Authority, error) {
	a, ok := t.tokens[token]
	if !ok || !a.ExpiresAt.After(t.Now()) {
		return extension.Authority{}, extension.ErrUnauthorized
	}
	return a, nil
}

// PutFile holds content as a file the token's execution holds. The same
// content under the same name is the same file.
func (t *Toolbelt) PutFile(_ context.Context, token, name, mediaType string, content io.Reader) (extension.File, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	a, err := t.authority(token)
	if err != nil {
		return extension.File{}, err
	}
	data, err := io.ReadAll(content)
	if err != nil {
		return extension.File{}, err
	}
	sum := sha256.Sum256(data)
	id := sha256.Sum256([]byte(string(a.ExecutionID) + "\x00" + mediaType + "\x00" + name + "\x00" + string(data)))
	f := extension.File{ID: "file/" + hex.EncodeToString(id[:16]), Size: int64(len(data)), MediaType: mediaType, SHA256: hex.EncodeToString(sum[:]), Name: name}
	t.files[fileKey(a.ExecutionID, f.ID)] = heldFile{file: f, data: data}
	return f, nil
}

// OpenFile reads a file the token's execution holds.
func (t *Toolbelt) OpenFile(_ context.Context, token, id string) (extension.File, io.ReadCloser, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	a, err := t.authority(token)
	if err != nil {
		return extension.File{}, nil, err
	}
	held, ok := t.files[fileKey(a.ExecutionID, id)]
	if !ok {
		return extension.File{}, nil, extension.ErrUnauthorized
	}
	return held.file, io.NopCloser(bytes.NewReader(held.data)), nil
}
