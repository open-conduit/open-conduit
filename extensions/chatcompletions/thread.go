package chatcompletions

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
	"unicode/utf8"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// A Work's conversation is the executor's private continuity, which core
// never reads. It lives in the executor's KV namespace, so it goes wherever
// the coordination store goes: a daemon on another host, or on an empty
// state directory, carries it on.
//
//	work/<work>                         the head: everything but the messages
//	message/<key>/<conversation>/<n>    one message
//	attempt/<execution>                 an attempt's fence and its result
//
// Messages are only ever appended, so a save writes the new ones and the
// head, whatever the conversation's length. The head says how many there
// are, and is written with (or after) the messages it counts, so it never
// counts one that isn't there.
const (
	workPrefix    = "work/"
	messagePrefix = "message/"
	attemptPrefix = "attempt/"

	// storeTimeout bounds one save. It has its own time rather than the
	// attempt's context: an interrupted attempt still saves.
	storeTimeout = 30 * time.Second
)

// batchBytes is the most message content one request to the host carries,
// well inside protocol.MaxMessageBytes once encoded.
var batchBytes int64 = 4 << 20

// errTakenOver is a save by an attempt that no longer holds the Work's
// conversation: a later attempt began on it, or an operator cleared it.
var errTakenOver = errors.New("another attempt or an operator took the conversation over")

// turnState is a conversation's state besides its messages.
type turnState struct {
	// Open is true while a turn has begun and not ended (with a wait, a
	// declared outcome or a final reply). A later attempt continues an
	// open turn rather than starting another.
	Open bool `json:"open,omitempty"`
	// Presented are the inputs the open turn has been shown, so a later
	// attempt shows only those it hasn't.
	Presented []domain.ID `json:"presented,omitempty"`
	// Taken are the inputs injected into the open turn. Core presents them
	// to no later attempt once a reply has proved them taken in, so a
	// conversation started afresh in the turn's middle is shown them again.
	Taken []domain.Event `json:"taken,omitempty"`
	// Unanswered are the types of the Events the open turn was shown that an
	// operation the model has answers, and that no call has answered since. It
	// is emptied once the model is told of them, so it is told once.
	Unanswered []string `json:"unanswered,omitempty"`
	// Note is the last ended turn's summary, which a fresh conversation
	// starts from.
	Note string `json:"note,omitempty"`
	// PromptTokens is what the last request's prompt carried.
	PromptTokens uint64 `json:"prompt_tokens,omitempty"`
	// Oversize is set when the endpoint refused the conversation as
	// longer than the model's context.
	Oversize bool `json:"oversize,omitempty"`
	// Turns counts the Work's turns. It is in every toolbelt request ID,
	// so it never goes back, even when the conversation is cleared: a
	// woken attempt keeps its execution, within which the host replays a
	// request ID it has seen.
	Turns int       `json:"turns,omitempty"`
	At    time.Time `json:"at,omitzero"`
}

// writer names the one attempt that may write a conversation.
type writer struct {
	Execution domain.ID `json:"execution,omitempty"`
	Epoch     uint64    `json:"epoch,omitempty"`
	// Nonce tells apart two launches at one epoch.
	Nonce string `json:"nonce,omitempty"`
}

// head is a Work's record.
type head struct {
	Work   domain.ID `json:"work"`
	Scope  domain.ID `json:"scope,omitempty"`
	Writer writer    `json:"writer,omitzero"`
	// Conversation numbers the Work's conversations: one started afresh
	// is the next, and the last one's messages go.
	Conversation int `json:"conversation"`
	// Count is how many messages it has, and Bytes their encoded size.
	Count int   `json:"count"`
	Bytes int64 `json:"bytes"`
	turnState
}

// thread is a Work's conversation as an attempt holds it.
type thread struct {
	// Messages are the conversation without its system message, which
	// each attempt writes afresh from the toolbelt's current guidance.
	// They are appended to, or replaced by restart.
	Messages []Message
	turnState

	// saved is the head as last saved.
	saved        head
	conversation int
}

// restart begins a fresh conversation; the last one's messages go when it
// is first saved.
func (t *thread) restart() {
	t.Messages = nil
	t.conversation = t.saved.Conversation + 1
}

// unsaved is where the messages not yet saved start.
func (t *thread) unsaved() int {
	if t.conversation != t.saved.Conversation {
		return 0
	}
	return t.saved.Count
}

func key(id domain.ID) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:16])
}

func workKey(id domain.ID) string    { return workPrefix + string(id) }
func attemptKey(id domain.ID) string { return attemptPrefix + string(id) }

func conversationPrefix(work domain.ID, conversation int) string {
	return fmt.Sprintf("%s%s/%d/", messagePrefix, key(work), conversation)
}

func messageKey(work domain.ID, conversation, n int) string {
	return fmt.Sprintf("%s%08d", conversationPrefix(work, conversation), n)
}

func nonce() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func getJSON(tx storage.Tx, key string, v any) (bool, error) {
	b, err := tx.Get(Name, key)
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, json.Unmarshal(b, v)
}

func putJSON(tx storage.Tx, key string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return tx.Put(Name, key, b)
}

// transact runs fn over the store. Its writes commit only if nothing it
// read has changed, which is what fences them: the store ignores a lease
// guard across the protocol, so every write rereads the record that says
// who may make it.
func (e *Executor) transact(ctx context.Context, fn func(storage.Tx) error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
	defer cancel()
	return e.o.Store.Transact(ctx, storage.Guard{Now: e.o.Now()}, fn)
}

// claim takes the Work's conversation for the attempt and reads it: from
// now on only this attempt's saves are accepted. A Work with none has an
// empty one. An attempt the host has already superseded takes nothing.
func (e *Executor) claim(ctx context.Context, r extension.RunRequest) (*thread, error) {
	if err := e.adoptFile(ctx, r.Work.ID, r.Work.ScopeID); err != nil {
		return nil, err
	}
	me := writer{Execution: r.Execution.ID, Epoch: r.Execution.Lease.Epoch, Nonce: nonce()}
	var h head
	if err := e.transact(ctx, func(tx storage.Tx) error {
		h = head{Work: r.Work.ID}
		if _, err := getJSON(tx, workKey(r.Work.ID), &h); err != nil {
			return err
		}
		if h.Writer.Execution == me.Execution && h.Writer.Epoch > me.Epoch {
			return errTakenOver
		}
		switch x, err := tx.Execution(me.Execution); {
		case errors.Is(err, storage.ErrNotFound):
		case err != nil:
			return err
		case x.State.Terminal() || x.Lease.Epoch > me.Epoch:
			return errTakenOver
		}
		h.Scope, h.Writer = r.Work.ScopeID, me
		return putJSON(tx, workKey(r.Work.ID), h)
	}); err != nil {
		return nil, err
	}
	messages, err := e.messages(ctx, h)
	if err != nil {
		return nil, err
	}
	return &thread{Messages: messages, turnState: h.turnState, saved: h, conversation: h.Conversation}, nil
}

// messages reads the messages h counts. One that is missing or unreadable
// fails the read: a conversation is never carried on with a gap.
func (e *Executor) messages(ctx context.Context, h head) ([]Message, error) {
	if h.Count == 0 {
		return nil, nil
	}
	out := make([]Message, h.Count)
	err := e.transact(ctx, func(tx storage.Tx) error {
		var found map[string][]byte
		if h.Bytes <= batchBytes {
			entries, err := tx.List(Name, conversationPrefix(h.Work, h.Conversation))
			if err != nil {
				return err
			}
			found = make(map[string][]byte, len(entries))
			for _, entry := range entries {
				found[entry.Key] = entry.Value
			}
		}
		for n := range out {
			k := messageKey(h.Work, h.Conversation, n)
			raw, ok := found[k]
			if !ok {
				var err error
				if raw, err = tx.Get(Name, k); err != nil {
					return fmt.Errorf("message %d of %d: %w", n+1, h.Count, err)
				}
			}
			out[n] = Message{}
			if err := json.Unmarshal(raw, &out[n]); err != nil {
				return fmt.Errorf("message %d of %d: %w", n+1, h.Count, err)
			}
		}
		return nil
	})
	return out, err
}

// save writes what changed since the last save, if the attempt still holds
// the conversation. with, when set, writes more in the same transaction.
func (e *Executor) save(ctx context.Context, t *thread, with func(storage.Tx) error) error {
	t.At = e.o.Now().UTC()
	h := t.saved
	h.Conversation, h.Count, h.turnState = t.conversation, len(t.Messages), t.turnState
	if t.conversation != t.saved.Conversation {
		h.Bytes = 0
	}
	held := func(tx storage.Tx) error {
		var now head
		if found, err := getJSON(tx, workKey(h.Work), &now); err != nil {
			return err
		} else if !found || now.Writer != h.Writer {
			return errTakenOver
		}
		return nil
	}
	size, err := e.putMessages(ctx, h, t.Messages, t.unsaved(), held, func(tx storage.Tx, size int64) error {
		if t.conversation != t.saved.Conversation {
			if err := dropMessages(tx, t.saved); err != nil {
				return err
			}
		}
		h := h
		h.Bytes += size
		if err := putJSON(tx, workKey(h.Work), h); err != nil {
			return err
		}
		if with != nil {
			return with(tx)
		}
		return nil
	})
	if err != nil {
		return err
	}
	h.Bytes += size
	t.saved = h
	return nil
}

// putMessages writes messages[from:] in as many transactions as their size
// needs, each opened by held, and finish in the last of them, given the
// size written.
func (e *Executor) putMessages(ctx context.Context, h head, messages []Message, from int, held func(storage.Tx) error, finish func(tx storage.Tx, size int64) error) (int64, error) {
	var total int64
	for n := from; ; {
		type put struct {
			key   string
			value []byte
		}
		var puts []put
		batch := int64(0)
		for ; n < len(messages); n++ {
			raw, err := json.Marshal(messages[n])
			if err != nil {
				return total, err
			}
			if batch > 0 && batch+int64(len(raw)) > batchBytes {
				break
			}
			puts = append(puts, put{messageKey(h.Work, h.Conversation, n), raw})
			batch += int64(len(raw))
		}
		total += batch
		last := n == len(messages)
		if err := e.transact(ctx, func(tx storage.Tx) error {
			if err := held(tx); err != nil {
				return err
			}
			for _, p := range puts {
				if err := tx.Put(Name, p.key, p.value); err != nil {
					return err
				}
			}
			if last {
				return finish(tx, total)
			}
			return nil
		}); err != nil || last {
			return total, err
		}
	}
}

// dropMessages deletes the messages h counts.
func dropMessages(tx storage.Tx, h head) error {
	for n := range h.Count {
		if err := tx.Delete(Name, messageKey(h.Work, h.Conversation, n)); err != nil {
			return err
		}
	}
	return nil
}

// Files. Before the conversations moved to KV, the executor kept each one,
// and each attempt's result, in a file of its state directory. A Work's
// file is taken over once, and nothing is written there now.

type fileThread struct {
	Messages []Message `json:"messages"`
	turnState
}

func (e *Executor) threadPath(work domain.ID) string {
	return filepath.Join(e.o.StateDir, "work", key(work)+".json")
}

func (e *Executor) resultPath(id domain.ID) string {
	return filepath.Join(e.o.StateDir, "runs", key(id)+".json")
}

// readFile decodes one of the files into v, false when there is none.
func (e *Executor) readFile(path string, v any) (bool, error) {
	if e.o.StateDir == "" {
		return false, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	return true, json.Unmarshal(data, v)
}

func (e *Executor) removeFile(path string) error {
	if e.o.StateDir == "" {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// adoptFile moves a Work's conversation from its file to KV, when KV has
// none, and removes the file. The head is written last, so a move cut
// short starts again from the file.
func (e *Executor) adoptFile(ctx context.Context, work, scope domain.ID) error {
	var f fileThread
	found, err := e.readFile(e.threadPath(work), &f)
	if err != nil {
		return fmt.Errorf("the conversation's file: %w", err)
	}
	if !found {
		return nil
	}
	errKept := errors.New("KV has the conversation")
	h := head{Work: work, Scope: scope, Conversation: 1, Count: len(f.Messages), turnState: f.turnState}
	_, err = e.putMessages(ctx, h, f.Messages, 0, func(tx storage.Tx) error {
		var now head
		if kept, err := getJSON(tx, workKey(work), &now); err != nil {
			return err
		} else if kept {
			return errKept
		}
		return nil
	}, func(tx storage.Tx, size int64) error {
		h := h
		h.Bytes = size
		return putJSON(tx, workKey(work), h)
	})
	if err != nil && !errors.Is(err, errKept) {
		return err
	}
	return e.removeFile(e.threadPath(work))
}

// Attempts.

// attemptRecord is an attempt's record: the epoch it was launched at,
// which fences its result, and the result once it has ended.
type attemptRecord struct {
	Epoch  uint64            `json:"epoch"`
	Nonce  string            `json:"nonce,omitempty"`
	Result *extension.Result `json:"result,omitempty"`
}

// openAttempt records an attempt before its first request. A wake reuses
// the parked attempt's execution, so its earlier result goes.
func (e *Executor) openAttempt(ctx context.Context, id domain.ID, rec attemptRecord) error {
	if err := e.transact(ctx, func(tx storage.Tx) error {
		var now attemptRecord
		if _, err := getJSON(tx, attemptKey(id), &now); err != nil {
			return err
		}
		if now.Epoch > rec.Epoch {
			return fmt.Errorf("%w: execution %s was launched at a newer epoch", extension.ErrConflict, id)
		}
		return putJSON(tx, attemptKey(id), rec)
	}); err != nil {
		return err
	}
	return e.removeFile(e.resultPath(id))
}

// closeAttempt records an attempt's result, unless it was launched again
// or forgotten since.
func closeAttempt(tx storage.Tx, id domain.ID, rec attemptRecord, result extension.Result) error {
	var now attemptRecord
	found, err := getJSON(tx, attemptKey(id), &now)
	if err != nil {
		return err
	}
	if !found || now.Epoch != rec.Epoch || now.Nonce != rec.Nonce {
		return nil
	}
	rec.Result = &result
	return putJSON(tx, attemptKey(id), rec)
}

// readResult is an attempt's recorded result, false when it has none.
func (e *Executor) readResult(ctx context.Context, id domain.ID) (extension.Result, bool, error) {
	var rec attemptRecord
	found := false
	if err := e.transact(ctx, func(tx storage.Tx) (err error) {
		rec = attemptRecord{}
		found, err = getJSON(tx, attemptKey(id), &rec)
		return err
	}); err != nil {
		return extension.Result{}, false, err
	}
	if found {
		if rec.Result == nil {
			return extension.Result{}, false, nil
		}
		return *rec.Result, true, nil
	}
	var r extension.Result
	found, err := e.readFile(e.resultPath(id), &r)
	if err != nil {
		return extension.Result{}, false, err
	}
	return r, found, nil
}

// Operators and housekeeping.

// continuityState is what an operator sees of a conversation's state.
type continuityState struct {
	Messages  int       `json:"messages"`
	Turns     int       `json:"turns"`
	TurnOpen  bool      `json:"turn_open"`
	Note      string    `json:"note,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitzero"`
}

// Continuity implements extension.ContinuityExecutor: the Work's stored
// conversation, as the next turn would carry it on.
func (e *Executor) Continuity(ctx context.Context, work domain.ID, tail int64) ([]extension.LiveOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var h head
	var messages []Message
	for try := 1; ; try++ {
		found := false
		if err := e.transact(ctx, func(tx storage.Tx) (err error) {
			h = head{}
			found, err = getJSON(tx, workKey(work), &h)
			return err
		}); err != nil {
			return nil, err
		}
		if !found {
			var f fileThread
			if found, err := e.readFile(e.threadPath(work), &f); err != nil {
				return nil, err
			} else if !found {
				return nil, extension.ErrNoContinuity
			}
			h.turnState, messages = f.turnState, f.Messages
			break
		}
		var err error
		if messages, err = e.messages(ctx, h); err == nil {
			break
		} else if try == 3 || !errors.Is(err, storage.ErrNotFound) {
			return nil, err
		}
		// An attempt started the conversation afresh between the reads.
	}
	if len(messages) == 0 && h.Note == "" {
		return nil, extension.ErrNoContinuity
	}
	state, err := json.Marshal(continuityState{Messages: len(messages), Turns: h.Turns, TurnOpen: h.Open, Note: h.Note, UpdatedAt: h.At})
	if err != nil {
		return nil, err
	}
	return []extension.LiveOutput{
		tailed("state", "application/json", append(state, '\n'), tail),
		tailed("conversation", TranscriptMediaType, encodeTranscript("", messages), tail),
	}, nil
}

// ClearContinuity implements extension.ContinuityExecutor: the Work's
// conversation and note go, and its next turn starts as a first one does.
// Only the count of its turns stays (turnState.Turns).
func (e *Executor) ClearContinuity(ctx context.Context, work domain.ID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	lock := e.workLock(work)
	if !lock.TryLock() {
		return fmt.Errorf("%w: an attempt of the Work is running", storage.ErrConflict)
	}
	defer lock.Unlock()
	// The file goes whether or not it can be read; what it counted stays.
	var f fileThread
	inFile, _ := e.readFile(e.threadPath(work), &f)
	if err := e.transact(ctx, func(tx storage.Tx) error {
		h := head{Work: work, turnState: turnState{Turns: f.Turns}}
		found, err := getJSON(tx, workKey(work), &h)
		if err != nil {
			return err
		}
		if !found && !inFile {
			return nil
		}
		if err := dropMessages(tx, h); err != nil {
			return err
		}
		return putJSON(tx, workKey(work), head{Work: work, Scope: h.Scope, Conversation: h.Conversation + 1,
			turnState: turnState{Turns: h.Turns, At: e.o.Now().UTC()}})
	}); err != nil {
		return err
	}
	return e.removeFile(e.threadPath(work))
}

// Maintain is the executor's housekeeping, safe to repeat: it moves the
// conversations still in files to KV, and removes those of Work that has
// finished or is gone, which runs no further turns.
func (e *Executor) Maintain(ctx context.Context) error {
	if err := e.adoptFiles(ctx); err != nil {
		return err
	}
	var over []domain.ID
	if err := e.transact(ctx, func(tx storage.Tx) error {
		over = nil
		entries, err := tx.List(Name, workPrefix)
		if err != nil || len(entries) == 0 {
			return err
		}
		// One read clears the Work that may still run, so the cost doesn't
		// grow by a read for each conversation parked Work keeps.
		works, err := tx.LiveWorks()
		if err != nil {
			return err
		}
		live := make(map[domain.ID]bool, len(works))
		for _, w := range works {
			live[w.ID] = true
		}
		for _, entry := range entries {
			var h head
			if json.Unmarshal(entry.Value, &h) != nil || h.Work == "" || live[h.Work] {
				continue
			}
			if ended, err := ended(tx, h); err != nil {
				return err
			} else if ended {
				over = append(over, h.Work)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for _, work := range over {
		if err := e.transact(ctx, func(tx storage.Tx) error {
			var h head
			if found, err := getJSON(tx, workKey(work), &h); err != nil || !found {
				return err
			}
			if err := dropMessages(tx, h); err != nil {
				return err
			}
			return tx.Delete(Name, workKey(work))
		}); err != nil {
			return err
		}
		if err := e.removeFile(e.threadPath(work)); err != nil {
			return err
		}
	}
	return nil
}

// ended reports Work that has finished or is gone. The host answers "not
// found" for Work of a scope that doesn't use the executor now, too (a
// binding moved away, a scope disabled), and that Work may yet run: only
// Work missing from a scope that can be read is gone.
func ended(tx storage.Tx, h head) (bool, error) {
	w, err := tx.Work(h.Work)
	if err == nil {
		return w.State.Terminal(), nil
	}
	if !errors.Is(err, storage.ErrNotFound) || h.Scope == "" {
		return false, ignoreNotFound(err)
	}
	if _, err := tx.Scope(h.Scope); err != nil {
		return false, ignoreNotFound(err)
	}
	return true, nil
}

func ignoreNotFound(err error) error {
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	return err
}

// adoptFiles moves every conversation still in a file to KV, once per
// process, so one parked since before the move survives its state
// directory too. A file's name is its Work's hash, so the Work are listed
// to name them: finished Work's file is removed, and one no listed Work
// has is left alone.
func (e *Executor) adoptFiles(ctx context.Context) error {
	if e.o.StateDir == "" {
		return nil
	}
	e.mu.Lock()
	done := e.adopted
	e.mu.Unlock()
	if done {
		return nil
	}
	files, err := filepath.Glob(filepath.Join(e.o.StateDir, "work", "*.json"))
	if err != nil {
		return err
	}
	if len(files) > 0 {
		waiting := map[string]bool{}
		for _, f := range files {
			waiting[f] = true
		}
		var works []domain.Work
		if err := e.transact(ctx, func(tx storage.Tx) (err error) {
			works, err = tx.ListWorks()
			return err
		}); err != nil {
			return err
		}
		for _, w := range works {
			path := e.threadPath(w.ID)
			switch {
			case !waiting[path]:
			case w.State.Terminal():
				if err := e.removeFile(path); err != nil {
					return err
				}
			default:
				// One that can't be read fails its Work's next attempt,
				// which says so; it doesn't stop the others.
				if err := e.adoptFile(ctx, w.ID, w.ScopeID); err != nil && !unreadable(err) {
					return err
				}
			}
		}
	}
	e.mu.Lock()
	e.adopted = true
	e.mu.Unlock()
	return nil
}

func unreadable(err error) bool {
	var syntax *json.SyntaxError
	var typ *json.UnmarshalTypeError
	return errors.As(err, &syntax) || errors.As(err, &typ) || errors.Is(err, os.ErrPermission)
}

// tailed is an output's last tail bytes (all of it when tail is not
// positive), less the end of a character the cut left at their start.
func tailed(name, media string, content []byte, tail int64) extension.LiveOutput {
	size := int64(len(content))
	if tail > 0 && size > tail {
		content = content[size-tail:]
		for i := 0; i < len(content) && i < utf8.UTFMax; i++ {
			if utf8.RuneStart(content[i]) {
				content = content[i:]
				break
			}
		}
	}
	return extension.LiveOutput{Name: name, MediaType: media, Size: size, Content: content}
}
