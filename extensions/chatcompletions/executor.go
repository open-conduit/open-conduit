// Package chatcompletions is a toolbelt-only executor: each attempt is a
// Chat Completions tool loop against an OpenAI-compatible endpoint
// (OpenAI, OpenRouter, Ollama, LiteLLM and so on), whose tools are the
// toolbelt operations the binding is granted and nothing else. There is no
// CLI process, workspace or container: a run is HTTP requests made from
// the extension's own process, so a daemon can run many cheaply. Every
// tool call is a toolbelt call, so authority, secrets, gates and the trail
// stay at the host.
package chatcompletions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
	"github.com/open-conduit/open-conduit/storage"
)

// Name is the executor's registration name.
const Name = "chat-completions"

const (
	// RecoverySchema is the recovery metadata an attempt persists before
	// its first request: the execution it belongs to.
	RecoverySchema = "open-conduit.chat-completions.recovery.v1"
	// ResultSchema is a result's data when the turn declared no status or
	// result (those use domain.TurnSchema, with the same fields).
	ResultSchema = "open-conduit.chat-completions.result.v1"
	// TranscriptMediaType is the conversation artifact: one message per
	// line, the system message first.
	TranscriptMediaType = "application/x-ndjson"
)

var (
	// ErrUnknownExecution is returned for a control naming an execution
	// this instance never ran.
	ErrUnknownExecution = errors.New("unknown chat-completions execution")
	// ErrSuperseded is Stop at an epoch older than the one holding the
	// attempt.
	ErrSuperseded = errors.New("chat-completions execution held at a newer epoch")
	// ErrRunning is Forget of an attempt still running.
	ErrRunning = errors.New("chat-completions execution is still running")

	errInterrupted = errors.New("interrupted")
	errStopped     = errors.New("stopped")
)

// Capabilities are interrupt, inject, resume and the toolbelt, which the
// executor calls itself (sdk). It needs no workspace, sandbox or container:
// it runs no process (NoProcess).
func Capabilities() domain.Capabilities {
	return domain.Capabilities{Interrupt: true, Inject: true, Resume: true, Toolbelt: extension.ToolbeltSDK, NoProcess: true}
}

// Options configure an Executor.
type Options struct {
	// Store holds the Works' conversations and each attempt's result, in
	// the KV namespace Name. Required. A Transact that aborts as
	// storage.ErrTransient is rerun (storage.Retry).
	Store storage.Store
	// StateDir is where earlier versions kept them, in files: what is
	// still there is moved to Store. Optional.
	StateDir string
	// Artifacts receives each attempt's transcript and conversation. Optional.
	Artifacts storage.Artifacts
	// PublishRetry is how long a failing artifact store is tried again for
	// before a result is given without what it could not take (default
	// storage.DefaultPublishRetry).
	PublishRetry storage.RetryPolicy
	// HTTPClient makes the requests (default: one with no overall timeout;
	// each request has the binding's timeout_seconds).
	HTTPClient *http.Client
	// Dial opens the attempt's toolbelt (default client.New).
	Dial func(endpoint, token string) (Toolbelt, error)
	Now  func() time.Time
}

// Executor runs attempts as Chat Completions tool loops.
type Executor struct {
	o     Options
	mu    sync.Mutex
	runs  map[domain.ID]*run
	works map[domain.ID]*sync.Mutex
	// adopted is true once the files in StateDir have been moved to KV.
	adopted bool
}

// New returns an executor keeping its state in o.Store.
func New(o Options) (*Executor, error) {
	if o.Store == nil {
		return nil, fmt.Errorf("%w: a store is required", extension.ErrInvalid)
	}
	if o.StateDir != "" && !filepath.IsAbs(o.StateDir) {
		return nil, fmt.Errorf("%w: state dir must be absolute", extension.ErrInvalid)
	}
	o.Store = storage.Retry(o.Store, storage.DefaultRetry)
	if o.HTTPClient == nil {
		o.HTTPClient = &http.Client{}
	}
	if o.Dial == nil {
		o.Dial = func(endpoint, token string) (Toolbelt, error) { return client.New(endpoint, token) }
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Executor{o: o, runs: map[domain.ID]*run{}, works: map[domain.ID]*sync.Mutex{}}, nil
}

// run is one attempt this instance holds.
type run struct {
	id     domain.ID
	cancel context.CancelCauseFunc
	done   chan struct{}
	// record is the attempt's record as launched, which fences its result.
	record attemptRecord
	// ended is the conversation of a turn that ended, whose last save is
	// made with the attempt's result (finish). Only the loop uses it.
	ended *thread

	mu       sync.Mutex
	epoch    uint64
	closed   bool // takes no more input
	finished bool
	result   extension.Result
	inbox    []domain.Event
	seen     map[domain.ID]bool
	folded   int // inbox events folded into the conversation
	accepted int
	taken    []domain.ID // inbox events an answered request carried
	// activity is the conversation as last saved, which Live shows while the
	// attempt runs.
	activity activity
}

// show records the conversation as saved, for Live.
func (rn *run) show(a activity) {
	a.messages = slices.Clone(a.messages)
	rn.mu.Lock()
	rn.activity = a
	rn.mu.Unlock()
}

type handle struct{ rn *run }

func (h handle) Wait(ctx context.Context) (extension.Result, error) {
	select {
	case <-h.rn.done:
		h.rn.mu.Lock()
		defer h.rn.mu.Unlock()
		return h.rn.result, nil
	case <-ctx.Done():
		return extension.Result{}, ctx.Err()
	}
}

type finished struct{ result extension.Result }

func (f finished) Wait(context.Context) (extension.Result, error) { return f.result, nil }

type recovery struct {
	Execution domain.ID `json:"execution"`
}

func (e *Executor) Capabilities() domain.Capabilities { return Capabilities() }

// Run starts an attempt.
func (e *Executor) Run(ctx context.Context, r extension.RunRequest) (extension.RunHandle, error) {
	return e.launch(ctx, r)
}

// Resume starts the wake of a parked attempt; the conversation is the
// Work's, so it carries on as any attempt does.
func (e *Executor) Resume(ctx context.Context, r extension.RunRequest, _ domain.Payload) (extension.RunHandle, error) {
	return e.launch(ctx, r)
}

// launch persists recovery intent before the first request, so a crash
// can never leave an unacknowledged attempt.
func (e *Executor) launch(ctx context.Context, r extension.RunRequest) (extension.RunHandle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.PersistRecovery == nil || r.Execution.ID == "" {
		return nil, extension.ErrInvalid
	}
	e.mu.Lock()
	if held := e.runs[r.Execution.ID]; held != nil {
		held.mu.Lock()
		running := !held.finished
		held.mu.Unlock()
		if running {
			e.mu.Unlock()
			return nil, fmt.Errorf("%w: execution %s is already running", extension.ErrConflict, r.Execution.ID)
		}
	}
	e.mu.Unlock()
	data, _ := json.Marshal(recovery{Execution: r.Execution.ID})
	if err := r.PersistRecovery(domain.Payload{Schema: RecoverySchema, Data: data}); err != nil {
		return nil, err
	}
	rec := attemptRecord{Epoch: r.Execution.Lease.Epoch, Nonce: nonce()}
	if err := e.openAttempt(ctx, r.Execution.ID, rec); err != nil {
		return nil, err
	}
	runCtx, cancel := context.WithCancelCause(context.Background())
	rn := &run{id: r.Execution.ID, record: rec, cancel: cancel, done: make(chan struct{}), epoch: r.Execution.Lease.Epoch, seen: map[domain.ID]bool{}}
	e.mu.Lock()
	e.runs[r.Execution.ID] = rn
	e.mu.Unlock()
	go e.drive(runCtx, rn, r)
	return handle{rn}, nil
}

// Recover adopts an attempt this instance still holds, or returns the
// result one recorded. It never starts a request: an attempt whose
// process is gone (the extension restarted) is ErrNotAdoptable, and the
// runtime's next attempt carries the conversation on.
func (e *Executor) Recover(ctx context.Context, r extension.RunRequest, state domain.Payload) (extension.RunHandle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var rec recovery
	if state.Schema != RecoverySchema || json.Unmarshal(state.Data, &rec) != nil || rec.Execution == "" || rec.Execution != r.Execution.ID || r.PersistRecovery == nil {
		return nil, extension.ErrNotAdoptable
	}
	e.mu.Lock()
	rn := e.runs[rec.Execution]
	e.mu.Unlock()
	if rn != nil {
		rn.mu.Lock()
		running := !rn.finished
		if running && r.Execution.Lease.Epoch < rn.epoch {
			rn.mu.Unlock()
			return nil, extension.ErrNotAdoptable
		}
		if running {
			rn.epoch = r.Execution.Lease.Epoch
		}
		rn.mu.Unlock()
		if running {
			if err := r.PersistRecovery(state); err != nil {
				return nil, err
			}
			return handle{rn}, nil
		}
	}
	result, ok, err := e.readResult(ctx, rec.Execution)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, extension.ErrNotAdoptable
	}
	if err := r.PersistRecovery(state); err != nil {
		return nil, err
	}
	return finished{result}, nil
}

// Inject queues an Event for the running attempt, which folds it into the
// conversation before its next request. Consumption is proved by the
// result's ConsumedInputs once a request carrying it was answered.
func (e *Executor) Inject(ctx context.Context, id domain.ID, ev domain.Event) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.mu.Lock()
	rn := e.runs[id]
	e.mu.Unlock()
	if rn == nil {
		return extension.ErrNotAccepting
	}
	rn.mu.Lock()
	defer rn.mu.Unlock()
	if rn.closed {
		return extension.ErrNotAccepting
	}
	if !rn.seen[ev.ID] {
		rn.seen[ev.ID] = true
		rn.inbox = append(rn.inbox, ev)
		rn.accepted++
	}
	return nil
}

// TakenIn implements extension.IntakeExecutor: the injected
// Events a request that was answered has carried so far. The calls a reply
// asks for are made after its request is counted here.
func (e *Executor) TakenIn(ctx context.Context, id domain.ID) ([]domain.ID, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.mu.Lock()
	rn := e.runs[id]
	e.mu.Unlock()
	if rn == nil {
		return nil, nil
	}
	rn.mu.Lock()
	defer rn.mu.Unlock()
	return slices.Clone(rn.taken), nil
}

// Interrupt cancels the request in flight; the attempt fails as
// interrupted and its conversation stays open for the next.
func (e *Executor) Interrupt(ctx context.Context, id domain.ID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.mu.Lock()
	rn := e.runs[id]
	e.mu.Unlock()
	if rn == nil {
		return ErrUnknownExecution
	}
	rn.cancel(errInterrupted)
	return nil
}

// Stop ends the attempt at epoch and returns once its loop has returned.
// An attempt this instance doesn't hold has nothing running: the loop
// lives in this process.
func (e *Executor) Stop(ctx context.Context, id domain.ID, epoch uint64) error {
	e.mu.Lock()
	rn := e.runs[id]
	e.mu.Unlock()
	if rn == nil {
		return nil
	}
	rn.mu.Lock()
	held := rn.epoch
	rn.mu.Unlock()
	if held > epoch {
		return ErrSuperseded
	}
	rn.cancel(errStopped)
	select {
	case <-rn.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Forget removes an attempt's recorded result. The Work's conversation
// stays: it is the Work's continuity, not the attempt's.
func (e *Executor) Forget(ctx context.Context, id domain.ID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if rn := e.runs[id]; rn != nil {
		rn.mu.Lock()
		running := !rn.finished
		rn.mu.Unlock()
		if running {
			return ErrRunning
		}
		delete(e.runs, id)
	}
	if err := e.transact(ctx, func(tx storage.Tx) error { return tx.Delete(Name, attemptKey(id)) }); err != nil {
		return err
	}
	return e.removeFile(e.resultPath(id))
}

// drive runs the attempt and records its result, then returns the
// recorded copy, so a recovered handle returns exactly the same result.
func (e *Executor) drive(ctx context.Context, rn *run, r extension.RunRequest) {
	defer rn.cancel(nil)
	result := e.attempt(ctx, rn, r)
	rn.mu.Lock()
	rn.closed = true
	rn.mu.Unlock()
	if err := e.finish(ctx, rn, result); err == nil {
		if recorded, ok, err := e.readResult(ctx, rn.id); err == nil && ok {
			result = recorded
		}
	}
	rn.mu.Lock()
	rn.result, rn.finished = result, true
	rn.mu.Unlock()
	close(rn.done)
}

// finish records the attempt's result, in one transaction with the end of
// its turn: a host that goes in between finds either the turn still open,
// for the next attempt to carry on, or the result to recover, never a turn
// that ended with nothing to show for it. An attempt whose conversation
// was taken over records its result alone.
func (e *Executor) finish(ctx context.Context, rn *run, result extension.Result) error {
	record := func(tx storage.Tx) error { return closeAttempt(tx, rn.id, rn.record, result) }
	if rn.ended != nil {
		if err := e.save(ctx, rn.ended, record); !errors.Is(err, errTakenOver) {
			return err
		}
	}
	return e.transact(ctx, record)
}

// workLock serialises the attempts of one Work over its conversation.
func (e *Executor) workLock(id domain.ID) *sync.Mutex {
	e.mu.Lock()
	defer e.mu.Unlock()
	m := e.works[id]
	if m == nil {
		m = &sync.Mutex{}
		e.works[id] = m
	}
	return m
}

// data is a result's data, under ResultSchema or domain.TurnSchema.
type data struct {
	Status        string          `json:"status,omitempty"`
	Asks          string          `json:"asks,omitempty"`
	Result        json.RawMessage `json:"result,omitempty"`
	Reason        string          `json:"reason"`
	Detail        string          `json:"detail,omitempty"`
	Remedy        string          `json:"remedy,omitempty"`
	Kind          string          `json:"kind,omitempty"`
	HandoffReason string          `json:"handoff_reason,omitempty"`
	Model         string          `json:"model,omitempty"`
	Rounds        []roundUsage    `json:"rounds"`
	Tokens        tokens          `json:"tokens"`
	Cost          *float64        `json:"cost,omitempty"`
	ToolCalls     int             `json:"tool_calls"`
	Injected      injected        `json:"injected"`
	Transcript    string          `json:"transcript,omitempty"`
	Conversation  string          `json:"conversation,omitempty"`
	ArtifactError string          `json:"artifact_error,omitempty"`
	ContextTokens uint64          `json:"context_tokens,omitempty"`
}

type tokens struct {
	Input  uint64 `json:"input"`
	Output uint64 `json:"output"`
	Cached uint64 `json:"cached"`
}

type injected struct {
	Accepted int `json:"accepted"`
	Consumed int `json:"consumed"`
}

// attemptState is what one attempt accumulates for its result.
type attemptState struct {
	// asks is the binding's Config.Asks.
	asks modelprovider.Asks
	// keyed says the binding sends an API key.
	keyed    bool
	d        data
	consumed []domain.ID
	// pictures are the images the next requests carry (files.go), in the
	// conversation's order.
	pictures []picture
	// publish writes the attempt's artifacts, once there is a conversation,
	// given how the attempt ended and why.
	publish func(how, why string) []domain.ArtifactRef
}

func (s *attemptState) round(u roundUsage) {
	s.d.Rounds = append(s.d.Rounds, u)
	s.d.Model = u.Model
	s.d.Tokens.Input += u.PromptTokens
	s.d.Tokens.Output += u.CompletionTokens
	s.d.Tokens.Cached += u.CachedTokens
	s.d.ContextTokens = u.PromptTokens + u.CompletionTokens
	if u.Cost != nil {
		c := *u.Cost
		if s.d.Cost != nil {
			c += *s.d.Cost
		}
		s.d.Cost = &c
	}
}

// Reasons an attempt ended, besides a failed request's.
const (
	reasonDeclared    = "declared"
	reasonWait        = "wait"
	reasonReplied     = "replied"
	reasonNoOutcome   = "no_outcome"
	reasonMaxRounds   = "max_rounds"
	reasonConfig      = "invalid_config"
	reasonToolbelt    = "toolbelt_unavailable"
	reasonState       = "state_unavailable"
	reasonInterrupted = "interrupted"
	reasonStopped     = "stopped"
)

// nudge reminds a model that wrote text without ending its turn. Most often the
// text is the answer someone is waiting for, so it says first that nobody has it:
// told only to end the turn, a model reports an answer it never sent (#1903).
// Told only that, though, one that had already sent it often sent it twice.
const nudge = "Nobody has seen what you just wrote: only a tool call reaches anyone, and your turn is still open. Look at the calls you made this turn. If one of them already sent your answer, don't send it again. If none did and a person is waiting for it, send it now with the tool for it. Then end your turn: if the task is done, call declare_outcome with kind completed; to hand back until something new arrives, kind handoff; if it can't go on until something happens, call wait."

// attempt is the tool loop.
func (e *Executor) attempt(ctx context.Context, rn *run, r extension.RunRequest) extension.Result {
	s := &attemptState{d: data{Rounds: []roundUsage{}}}
	cfg, err := ParseConfig(r.Context.Config.Data)
	if err != nil {
		return s.fail(rn, reasonConfig, err.Error(), nil, true)
	}
	s.asks = cfg.Asks
	apiKey := ""
	if cfg.APIKeySecret != "" {
		if apiKey = r.Context.Secrets[cfg.APIKeySecret]; apiKey == "" {
			return s.fail(rn, reasonConfig, "api_key_secret did not resolve to a value", nil, true)
		}
		s.keyed = true
	}
	for _, v := range cfg.Headers {
		for _, secret := range r.Context.Secrets {
			if secret != "" && strings.Contains(v, secret) {
				return s.fail(rn, reasonConfig, "a header carries a selected secret; use api_key_secret", nil, true)
			}
		}
	}
	ep := &endpoint{url: cfg.BaseURL, key: apiKey, headers: cfg.Headers, model: cfg.model(r.Work), extra: cfg.Request,
		timeout: time.Duration(cfg.TimeoutSeconds) * time.Second, client: e.o.HTTPClient, now: e.o.Now}

	var tb Toolbelt
	ts := toolset{ops: map[string]string{}}
	if r.Context.ToolbeltEndpoint != "" && r.Context.ToolbeltToken != "" {
		if tb, err = e.o.Dial(r.Context.ToolbeltEndpoint, r.Context.ToolbeltToken); err != nil {
			return s.fail(rn, reasonToolbelt, "the toolbelt could not be opened", nil, false)
		}
		guide, err := tb.ToolbeltGuide(ctx)
		if err != nil {
			if cause := context.Cause(ctx); cause != nil && ctx.Err() != nil {
				return s.cancelled(rn, cause)
			}
			return s.fail(rn, reasonToolbelt, "the toolbelt's operations could not be read: "+toolError(err), nil, false)
		}
		ts = buildTools(guide, cfg)
	}

	lock := e.workLock(r.Work.ID)
	lock.Lock()
	defer lock.Unlock()
	th, err := e.claim(ctx, r)
	if err != nil {
		return s.fail(rn, reasonState, stateDetail("the Work's conversation could not be read", err), nil, false)
	}
	from := len(th.Messages)
	shown := func() activity {
		return activity{system: ts.system, model: ep.model, ops: ts.ops, messages: th.Messages, from: from}
	}
	// unsaved is the last save's failure: the loop makes no further
	// request until what it left out is saved.
	var unsaved error
	save := func() error {
		rn.show(shown())
		unsaved = e.save(ctx, th, nil)
		return unsaved
	}
	notSaved := func() extension.Result {
		return s.fail(rn, reasonState, stateDetail("the Work's conversation could not be saved", unsaved), nil, false)
	}
	s.publish = func(how, why string) []domain.ArtifactRef { return e.publish(&s.d, shown(), how, why) }

	// Begin or continue the turn.
	if th.Open && len(th.Messages) > 0 && !th.Oversize {
		s.d.Kind = kindContinue
	} else {
		if err := e.begin(ctx, th, ts, s, cfg, r); err != nil {
			return s.fail(rn, reasonConfig, err.Error(), nil, true)
		}
		// The turn's message is the last, whether it carries the
		// conversation on or starts one afresh.
		from = len(th.Messages) - 1
	}
	if err := save(); err != nil {
		return notSaved()
	}

	// A continued turn first answers the calls its last reply asked for
	// that have no result (the attempt ended partway through them) as
	// maybe run, so the model checks rather than repeats them.
	if s.d.Kind == kindContinue {
		if out, done := e.finishCalls(ctx, tb, ts, th, r.Work.ID, true, s, save); done {
			return s.end(rn, out, th)
		}
		var fresh, retries []domain.Event
		// told are the reasons for running the Work again that the
		// conversation has. The turn carries on where it was, so a retry of the
		// host's own, or of a person who gave no reason or one it has, has
		// nothing to add (#1725, #1757).
		told := map[string]bool{"": true}
		for _, in := range inputs(r) {
			seen := slices.Contains(th.Presented, in.ID)
			if !seen {
				th.Presented = append(th.Presented, in.ID)
			}
			if extension.RetryNote(in) != "" {
				if !seen {
					retries = append(retries, in)
				}
				reason, _ := extension.RetryReason(in)
				if told[reason] {
					continue
				}
				told[reason] = true
			}
			if !seen {
				fresh = append(fresh, in)
				th.await(ts, in)
			}
		}
		switch last := th.Messages[len(th.Messages)-1]; {
		case len(fresh) > 0:
			th.Messages = append(th.Messages, Message{Role: "user", Content: interjection(ctx, r.Render, fresh)})
		case len(retries) > 0 && last.Role == "assistant":
			// The model spoke last, so it needs something to answer.
			th.Messages = append(th.Messages, Message{Role: "user", Content: extension.RetryNote(retries...)})
		}
		if err := save(); err != nil {
			return notSaved()
		}
	}

	for round := 0; ; round++ {
		folded := e.fold(ctx, r.Render, rn, th, ts)
		if len(folded) > 0 || unsaved != nil {
			if err := save(); err != nil {
				return notSaved()
			}
		}
		if round == cfg.MaxRounds {
			return s.fail(rn, reasonMaxRounds, fmt.Sprintf("the turn did not end within %d requests", cfg.MaxRounds), nil, false)
		}
		rep, err := ep.complete(ctx, wire(ts.system, th.Messages, s.pictures), ts.tools)
		if re, ok := asRequestError(err); ok && len(s.pictures) > 0 && re.Reason == failProvider && re.Status != 0 {
			// A server error may pass, so the images are blamed only for one
			// that comes twice.
			rep, err = ep.complete(ctx, wire(ts.system, th.Messages, s.pictures), ts.tools)
		}
		if re, ok := asRequestError(err); ok && len(s.pictures) > 0 && re.maybeImages() {
			// Ask again without the images, telling the model so: only an
			// answer to that says the images were the fault. Nothing is
			// saved until then, so a refusal for any other reason leaves
			// the conversation as it was.
			n := len(th.Messages)
			th.Messages = append(th.Messages, Message{Role: "user", Content: imagesRefused(s.pictures, re)})
			if rep, err = ep.complete(ctx, wire(ts.system, th.Messages, nil), ts.tools); err == nil {
				s.pictures = nil
			} else {
				th.Messages = th.Messages[:n]
			}
		}
		if err != nil {
			if cause := context.Cause(ctx); ctx.Err() != nil {
				return s.cancelled(rn, cause)
			}
			re, _ := asRequestError(err)
			if re == nil {
				re = &requestError{Reason: failProvider, Detail: "the request failed"}
			}
			if re.Reason == failContext {
				th.Oversize = true
				_ = save()
			}
			// A refusal that names no time to come back carries no hint, so
			// it is retried on the runtime's retry delays: a hint without a
			// time means a usage limit, which waits far longer.
			var hint *extension.RetryHint
			if re.ResetAt != nil {
				hint = &extension.RetryHint{ResetAt: re.ResetAt}
			}
			res := s.fail(rn, re.Reason, re.Error(), hint, re.permanent())
			if re.Reason == failProvider {
				res.Outage = &extension.Outage{Service: modelprovider.ServiceName(cfg.BaseURL)}
			}
			return res
		}
		if answered := r.Answered; answered != nil && round == 0 {
			go answered()
		}
		for _, ev := range folded {
			if !slices.Contains(s.consumed, ev) {
				s.consumed = append(s.consumed, ev)
			}
		}
		rn.mu.Lock()
		rn.taken = slices.Clone(s.consumed)
		rn.mu.Unlock()
		s.round(rep.Usage)
		th.PromptTokens = rep.Usage.PromptTokens
		if shown := s.wasShown(); shown != "" {
			th.Messages = append(th.Messages, Message{Role: "user", Content: shown})
		}
		normalizeCalls(&rep.Message, len(th.Messages), ts)
		th.Messages = append(th.Messages, rep.Message)
		if err := save(); err != nil {
			return notSaved()
		}
		if len(rep.Message.ToolCalls) == 0 {
			if e.pending(rn, tb == nil) {
				continue // fold what arrived and go on
			}
			if tb == nil {
				// Without a toolbelt there is nothing to declare with:
				// the reply ends the turn.
				return s.end(rn, callOutcome{ended: reasonReplied, kind: domain.OutcomeCompleted, summary: rep.Message.Content}, th)
			}
			// Text is given up on only when it answers the reminder. A model
			// that did something since, or was told something new, is reminded
			// again: this text is no more seen than the last. max_rounds
			// bounds how often.
			if n := len(th.Messages); n > 1 && th.Messages[n-2].Role == "user" && th.Messages[n-2].Content == nudge {
				return s.fail(rn, reasonNoOutcome, "the model answered the reminder to end its turn with more text, not a call", nil, false)
			}
			th.Messages = append(th.Messages, Message{Role: "user", Content: nudge})
			if err := save(); err != nil {
				return notSaved()
			}
			continue
		}
		if out, done := e.finishCalls(ctx, tb, ts, th, r.Work.ID, false, s, save); done {
			return s.end(rn, out, th)
		}
		if cause := context.Cause(ctx); ctx.Err() != nil {
			return s.cancelled(rn, cause)
		}
	}
}

// begin starts a turn: a Work's first, a fresh conversation from the last
// turn's note when the last one grew too large, or one more on the events
// since.
func (e *Executor) begin(ctx context.Context, th *thread, ts toolset, s *attemptState, cfg Config, r extension.RunRequest) error {
	kind, note := kindEvents, th.Note
	switch {
	case len(th.Messages) == 0:
		kind = kindStart
	case th.Oversize:
		s.d.HandoffReason = handoffContext
		kind = kindHandoff
	case *cfg.HandoffTokens > 0 && th.PromptTokens > uint64(*cfg.HandoffTokens):
		s.d.HandoffReason = handoffSize
		kind = kindHandoff
	}
	if kind == kindHandoff && strings.TrimSpace(note) == "" {
		if th.Oversize {
			note = "(Your last conversation outgrew the model's context and left no note.)"
		} else {
			kind, s.d.HandoffReason = kindEvents, ""
		}
	}
	playbookText := ""
	if kind != kindEvents {
		dir := cfg.PluginDir
		if dir == "" {
			dir = r.Context.PlaybookDir
		}
		text, err := readPlaybook(dir, cfg.Playbook)
		if err != nil {
			return fmt.Errorf("the playbook %q could not be read", cfg.Playbook)
		}
		playbookText = text
	}
	ins := inputs(r)
	if th.Open {
		ins = extension.MergeInputs(ins, th.Taken)
	} else {
		th.Taken, th.Presented, th.Unanswered = nil, nil, nil
	}
	for _, in := range ins {
		// What the open turn has been shown already, it has answered or not.
		if !slices.Contains(th.Presented, in.ID) {
			th.await(ts, in)
		}
	}
	args, b := body(kind, expand(cfg.Args, r.Work), note, extension.RenderInputs(ctx, r.Render, ins))
	if kind == kindStart || kind == kindHandoff {
		th.restart()
	}
	text := prompt(playbookText, args, b)
	if playbookText == "" && cfg.Playbook != "" && cfg.Playbook != "-" {
		text = prompt("", "ARGUMENTS: "+args, b)
	}
	th.Messages = append(th.Messages, Message{Role: "user", Content: text})
	th.Open, th.Oversize = true, false
	th.Presented = nil
	for _, in := range ins {
		th.Presented = append(th.Presented, in.ID)
	}
	th.Turns++
	s.d.Kind = kind
	return nil
}

// inputs are the attempt's inputs: the batch, or the trigger alone.
func inputs(r extension.RunRequest) []domain.Event {
	if len(r.Inputs) > 0 {
		return r.Inputs
	}
	if r.Trigger.ID != "" {
		return []domain.Event{r.Trigger}
	}
	return nil
}

// normalizeCalls gives every tool call an ID unique in its message (a
// provider may send none, or repeat one), so each result answers exactly
// one call, and the name of the function it means, so that the conversation
// sent back holds only names a provider accepts.
func normalizeCalls(m *Message, index int, ts toolset) {
	seen := map[string]bool{}
	for i := range m.ToolCalls {
		tc := &m.ToolCalls[i]
		if tc.ID == "" || seen[tc.ID] {
			tc.ID = fmt.Sprintf("call_%d_%d", index, i)
		}
		seen[tc.ID] = true
		tc.Type = "function"
		tc.Function.Name = ts.function(tc.Function.Name)
	}
}

// leavesUnseen reports whether calling op from the reply at index would end the
// turn with text in that reply, and the model hasn't just been told what becomes
// of such text. Told, it makes the call again and that is its answer.
func (t *thread) leavesUnseen(index int, op string) bool {
	if op != extension.Wait && op != extension.DeclareOutcome || strings.TrimSpace(t.Messages[index].Content) == "" {
		return false
	}
	for i := index - 1; i >= 0; i-- {
		switch m := t.Messages[i]; {
		case m.Content == unseen:
			return false
		case m.Role != "tool" && !strings.HasPrefix(m.Content, wasShownPrefix):
			return true
		}
	}
	return true
}

// await notes that the turn has been shown in, when the model has an operation
// that answers it.
func (t *thread) await(ts toolset, in domain.Event) {
	if !slices.Contains(t.Unanswered, in.Type) && len(ts.answering([]string{in.Type})) > 0 {
		t.Unanswered = append(t.Unanswered, in.Type)
	}
}

// answered notes that a call of op went through, or may have.
func (t *thread) answered(ts toolset, op string) {
	t.Unanswered = slices.DeleteFunc(t.Unanswered, func(typ string) bool { return slices.Contains(ts.answers[op], typ) })
}

// finishCalls answers, in order, the last reply's tool calls that have no
// result yet. With resumed (an earlier attempt ended partway through
// them), each is answered as maybe run rather than made again: the host
// replays a request ID only within one execution, so making it again could
// repeat its effect. Otherwise each is made through the toolbelt. Once one
// ends the turn (wait or declare_outcome), the rest are answered as not
// run. One that would end it with text nobody has seen, or with nobody answered,
// is held back once. A call cut off by an interrupt or stop is left unanswered,
// for the next attempt to answer as maybe run.
func (e *Executor) finishCalls(ctx context.Context, tb Toolbelt, ts toolset, th *thread, work domain.ID, resumed bool, s *attemptState, save func() error) (callOutcome, bool) {
	index := -1
	for i := len(th.Messages) - 1; i >= 0; i-- {
		if th.Messages[i].Role == "assistant" {
			index = i
			break
		}
		if th.Messages[i].Role != "tool" {
			return callOutcome{}, false
		}
	}
	if index < 0 || len(th.Messages[index].ToolCalls) == 0 {
		return callOutcome{}, false
	}
	answered := map[string]bool{}
	for _, m := range th.Messages[index+1:] {
		answered[m.ToolCallID] = true
	}
	var ended callOutcome
	for _, tc := range th.Messages[index].ToolCalls {
		if answered[tc.ID] {
			continue
		}
		var text string
		op := ts.ops[tc.Function.Name]
		switch {
		case ended.ended != "":
			text = callNotRun + "your turn ended with " + ended.ended + " before this call"
		case resumed:
			text = maybeRun
			// Told to check, the model isn't also told that nobody was answered:
			// it might then answer them twice.
			th.answered(ts, op)
		case ctx.Err() != nil:
			return callOutcome{}, false
		case tb == nil:
			text = callFailed + "this turn has no toolbelt"
		case th.leavesUnseen(index, op):
			// It says to answer whoever is waiting, too.
			text, th.Unanswered = unseen, nil
		case len(th.Unanswered) > 0 && (op == extension.Wait || op == extension.DeclareOutcome):
			text, th.Unanswered = unanswered(ts.answering(th.Unanswered)), nil
		default:
			var out callOutcome
			text, out = call(ctx, tb, ts, tc, requestID(work, th.Turns, index, tc.ID))
			s.d.ToolCalls++
			if out.ended == cutOff {
				return callOutcome{}, false
			}
			if !strings.HasPrefix(text, callFailed) {
				th.answered(ts, op)
			}
			if out.picture != nil {
				out.picture.index = len(th.Messages)
				s.show(*out.picture)
			}
			if out.ended != "" {
				ended = out
			}
		}
		th.Messages = append(th.Messages, Message{Role: "tool", ToolCallID: tc.ID, Content: text})
		_ = save()
	}
	return ended, ended.ended != ""
}

// fold moves what was injected since the last request into the
// conversation, after the last reply's tool results, and returns the
// Events folded.
func (e *Executor) fold(ctx context.Context, own extension.RenderFunc, rn *run, th *thread, ts toolset) []domain.ID {
	rn.mu.Lock()
	pending := rn.inbox[rn.folded:]
	rn.folded = len(rn.inbox)
	rn.mu.Unlock()
	var fresh []domain.Event
	var ids []domain.ID
	for _, ev := range pending {
		ids = append(ids, ev.ID)
		if slices.Contains(th.Presented, ev.ID) {
			continue // a retried attempt already showed it
		}
		fresh = append(fresh, ev)
		th.await(ts, ev)
		th.Presented = append(th.Presented, ev.ID)
	}
	if len(fresh) > 0 {
		th.Messages = append(th.Messages, Message{Role: "user", Content: interjection(ctx, own, fresh)})
		th.Taken = append(th.Taken, fresh...)
	}
	return ids
}

// pending reports Events injected and not yet folded. With close, when
// there are none it closes the attempt to input in the same step, so
// nothing is accepted that no request will carry.
func (e *Executor) pending(rn *run, close bool) bool {
	rn.mu.Lock()
	defer rn.mu.Unlock()
	if rn.folded < len(rn.inbox) {
		return true
	}
	rn.closed = rn.closed || close
	return false
}

// end closes the turn on a wait, a declared outcome or a final reply. The
// conversation is saved with the attempt's result (finish).
func (s *attemptState) end(rn *run, out callOutcome, th *thread) extension.Result {
	rn.mu.Lock()
	rn.closed = true
	rn.mu.Unlock()
	th.Open, th.Presented, th.Taken, th.Unanswered = false, nil, nil, nil
	th.Note = strings.TrimSpace(out.summary)
	rn.ended = th
	s.d.Status, s.d.Asks, s.d.Result = out.status, s.asks[out.status], out.result
	var o domain.Outcome
	switch out.ended {
	case extension.Wait:
		s.d.Reason = reasonWait
		// The host turns it into waiting: the wait is declared.
		o = domain.Outcome{Kind: domain.OutcomeHandoff, Summary: firstNonEmpty(out.summary, "waiting")}
	case extension.DeclareOutcome:
		s.d.Reason = reasonDeclared
		kind := out.kind
		if kind != domain.OutcomeCompleted && kind != domain.OutcomeFailed {
			kind = domain.OutcomeHandoff
		}
		o = domain.Outcome{Kind: kind, Summary: out.summary}
	default:
		s.d.Reason = reasonReplied
		o = domain.Outcome{Kind: domain.OutcomeCompleted, Summary: truncate(strings.TrimSpace(out.summary), 2000)}
	}
	return s.result(rn, o, nil, false)
}

// stateDetail is why the conversation could not be read or saved, as far
// as it can be told without the store's own text.
func stateDetail(what string, err error) string {
	switch {
	case errors.Is(err, errTakenOver):
		return what + ": " + errTakenOver.Error()
	case errors.Is(err, storage.ErrNotFound):
		return what + ": part of it is missing"
	}
	return what
}

// cancelled is an attempt its context ended: an interrupt or a stop.
func (s *attemptState) cancelled(rn *run, cause error) extension.Result {
	reason := reasonStopped
	if errors.Is(cause, errInterrupted) {
		reason = reasonInterrupted
	}
	return s.fail(rn, reason, "the attempt was "+reason, nil, false)
}

// fail ends the attempt as failed: its reason the stable code, its detail
// what happened with anything credential-shaped hidden, and its summary
// and remedy the reason in plain words and what to do about it.
func (s *attemptState) fail(rn *run, reason, detail string, hint *extension.RetryHint, permanent bool) extension.Result {
	detail = truncate(modelprovider.Redact(detail), 1000)
	summary, remedy := explain(reason, detail)
	s.d.Reason, s.d.Detail, s.d.Remedy = reason, detail, remedy
	return s.result(rn, domain.Outcome{Kind: domain.OutcomeFailed, Summary: summary}, hint, permanent && hint == nil)
}

func (s *attemptState) result(rn *run, o domain.Outcome, hint *extension.RetryHint, permanent bool) extension.Result {
	rn.mu.Lock()
	s.d.Injected = injected{Accepted: rn.accepted, Consumed: len(s.consumed)}
	rn.mu.Unlock()
	var artifacts []domain.ArtifactRef
	if s.publish != nil {
		how, why := s.d.Reason, o.Summary
		switch how {
		case reasonDeclared, reasonWait, reasonReplied:
			how, why = "success", ""
		}
		artifacts = s.publish(how, why)
	}
	schema := ResultSchema
	if s.d.Status != "" || len(s.d.Result) > 0 {
		schema = domain.TurnSchema
	}
	raw, _ := json.Marshal(s.d)
	o.Data = domain.Payload{Schema: schema, Data: raw}
	res := extension.Result{Outcome: o, RetryHint: hint, Permanent: permanent, ConsumedInputs: s.consumed, Artifacts: artifacts, OutputError: s.d.ArtifactError}
	u := &res.Usage
	in, out, cached := s.d.Tokens.Input, s.d.Tokens.Output, s.d.Tokens.Cached
	if len(s.d.Rounds) > 0 {
		u.InputTokens, u.OutputTokens, u.CachedTokens = &in, &out, &cached
	}
	if s.d.Cost != nil {
		c := *s.d.Cost
		u.Cost, u.Currency = &c, "USD"
	}
	u.Attribute(extension.AttributionModel, s.d.Model)
	// An endpoint with no key that says nothing of a cost may be a model on
	// this machine.
	if s.keyed || s.d.Cost != nil {
		u.Attribute(extension.AttributionBilling, extension.BillingMetered)
	}
	return res
}

// publish publishes the attempt's artifacts, trying a store that fails again:
// the transcript, which is the Work's whole conversation, and what this attempt
// added to it, in the form the web view shows as activity. d gets their IDs, and
// in ArtifactError what could not be stored.
func (e *Executor) publish(d *data, a activity, how, why string) []domain.ArtifactRef {
	if e.o.Artifacts == nil || len(a.messages) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	store := &storage.Publisher{Artifacts: e.o.Artifacts, Retry: e.o.PublishRetry}
	var out []domain.ArtifactRef
	var unanswered []string
	for _, p := range []struct {
		name, media string
		id          *string
		content     []byte
	}{
		{"the transcript", TranscriptMediaType, &d.Transcript, encodeTranscript(a.system, a.messages)},
		// Not "the conversation", which is the Work's and is not what is lost.
		{"the activity", extension.ConversationMediaType, &d.Conversation, a.conversation(how, why)},
	} {
		ref, err := store.Publish(ctx, p.name, p.media, func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(p.content)), nil })
		if err != nil {
			if ctx.Err() != nil {
				unanswered = append(unanswered, p.name)
			}
			continue
		}
		*p.id = ref.ID
		out = append(out, ref)
	}
	d.ArtifactError = store.Err()
	if len(unanswered) > 0 {
		lost := strings.Join(unanswered, ", ") + " could not be stored: the artifact store did not answer"
		d.ArtifactError = strings.TrimPrefix(d.ArtifactError+"; "+lost, "; ")
	}
	return out
}

// encodeTranscript is the conversation in the transcript's form: one
// message per line, the system message first.
func encodeTranscript(system string, messages []Message) []byte {
	if len(messages) == 0 {
		return nil
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if system != "" {
		_ = enc.Encode(Message{Role: "system", Content: system})
	}
	for _, m := range messages {
		_ = enc.Encode(m)
	}
	return b.Bytes()
}

// Live implements extension.LiveExecutor: the conversation so far, as
// last saved, as the artifacts the attempt's result will publish. An attempt
// this instance doesn't hold, or one that has ended, is not live: its
// conversation is in its artifacts.
func (e *Executor) Live(ctx context.Context, id domain.ID, tail int64) ([]extension.LiveOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.mu.Lock()
	rn := e.runs[id]
	e.mu.Unlock()
	if rn == nil {
		return nil, extension.ErrNotLive
	}
	rn.mu.Lock()
	finished, a := rn.finished, rn.activity
	rn.mu.Unlock()
	if finished {
		return nil, extension.ErrNotLive
	}
	return []extension.LiveOutput{
		tailed("transcript", TranscriptMediaType, encodeTranscript(a.system, a.messages), tail),
		tailed("conversation", extension.ConversationMediaType, a.conversation("", ""), tail),
	}, nil
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
