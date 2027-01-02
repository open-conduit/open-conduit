package human

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Approval options. A gate's ask offers exactly these, in this order.
const (
	OptionApprove = "approve"
	OptionRefuse  = "refuse"
)

// Refusal codes a gated call can receive.
const (
	CodeApprovalRefused  = "approval_refused"
	CodeApprovalTimedOut = "approval_timed_out"
)

// Gate is the extension's toolbelt gate (extension.Gate). A call of an
// operation one of the scope's `human` gates names needs a person's
// approval: the first call records an approval request (an ask whose
// options are approve and refuse) and parks the caller on its answer, so
// the operation does not run. Once resumed, the caller makes the same call
// again (the same operation and input, in the same Work): an approval lets
// exactly that call through once, if it is made within the gate's timeout
// of the answer (later, it asks again); a refusal, or no answer by the gate's
// timeout, refuses it with an operation error, once. A gate that escalates
// instead widens an unanswered request to its escalation responders at its
// timeout, and refuses only at the escalation's. A later identical call
// asks again. A gate with for_bindings holds only calls from a run on one
// of those bindings, read from the calling Execution as stored. A call
// several gates of one entry hold is asked about once: whoever any of them
// names may answer, and the first of them sets the timeout and escalation.
// A call several entries hold needs each entry's approval (Entries.holds):
// the first that isn't satisfied asks, and the same call made again once it
// is approved asks for the next. Calls the scope's gates don't hold pass, and
// so does every call in a scope without a `human` entry.
func (t *Tools) Gate(ctx context.Context, a extension.Authority, c extension.GateCall) (*extension.WaitPlan, error) {
	entries := t.o.Entries(a.ScopeID)
	if len(entries.holds(c.Operation, c.Input.Data, "", false)) == 0 {
		return nil, nil
	}
	now := t.o.Now()
	words := gateWords(c)
	request := requestHash(c.Operation, c.Input)
	pointer := "gate/" + string(a.WorkID) + "/" + request
	var rec Ask
	var decided error
	var granted []Grant
	allowed, more := false, false // more: another entry's approval is in
	err := t.o.Store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		allowed, more, decided, rec, granted = false, false, nil, Ask{}, nil
		w, err := tx.Work(a.WorkID)
		if err != nil || w.ScopeID != a.ScopeID {
			return extension.ErrUnauthorized
		}
		// The calling run's binding, as stored, never as the call says:
		// a gate's for_bindings narrows it to calls from those bindings.
		// Unknown, every gate that names the operation holds it.
		binding, known := "", false
		switch x, err := tx.Execution(a.ExecutionID); {
		case err == nil && x.WorkID == a.WorkID:
			binding, known = x.ExecutorBinding, true
		case err != nil && !errors.Is(err, storage.ErrNotFound):
			return err
		}
		held := entries.holds(c.Operation, c.Input.Data, binding, known)
		if len(held) == 0 {
			allowed = true
			return nil
		}
		if key, ok := repeatedKey(c.Input.Data); ok {
			// Which of the two the operation would read depends on how it
			// decodes, so no wording shows a person what they'd approve.
			decided = refuse("ambiguous_input", "%s needs a person's approval, and its input gives %q more than once (upper and lower case count as the same); give each field once and call again", words.subject, clipText(oneLine(key), 100))
			return nil
		}
		// An approval's grant (valid_for) satisfies its entry for the same
		// call from the same Work until it ends; the grant names the
		// approval that made it. An expired one is dropped and the entry
		// asks anew.
		grantKey := func(h hold) string { return "grant/" + string(a.WorkID) + "/" + request + "/" + h.entry.Name }
		var left []hold // the entries no grant satisfies
		for _, h := range held {
			raw, err := tx.Get(Namespace, grantKey(h))
			if errors.Is(err, storage.ErrNotFound) {
				left = append(left, h)
				continue
			}
			if err != nil {
				return err
			}
			var g Grant
			// A config that shortened valid_for since shortens the grant.
			if json.Unmarshal(raw, &g) == nil && h.rule.validFor > 0 && now.Before(g.Until) && now.Before(g.From.Add(h.rule.validFor)) {
				granted = append(granted, g)
				continue
			}
			if err = tx.Delete(Namespace, grantKey(h)); err != nil {
				return err
			}
			left = append(left, h)
		}
		if len(left) == 0 {
			allowed = true
			return nil
		}
		approved, refused, err := priorAsks(tx, pointer, left, now)
		if err != nil {
			return err
		}
		if refused != nil {
			if refused.State == StateExpired {
				decided = refuse(CodeApprovalTimedOut, "nobody approved %s in time, so it was refused; say in your status what it was for", words.subject)
			} else {
				decided = refuse(CodeApprovalRefused, "%s refused %s; %s", refused.Answer.Responder, words.subject, words.dont)
			}
			return tx.Delete(Namespace, pointer)
		}
		by := make([]Ask, len(left)) // the approval that satisfies each
		next := -1
		for i, h := range left {
			var ok bool
			if by[i], ok = satisfies(approved, h, now); !ok {
				next = i
				break
			}
		}
		if next < 0 {
			allowed = true
			for i, h := range left {
				if h.rule.validFor <= 0 {
					continue
				}
				// The grant starts when the approved call goes through,
				// not when the person answered.
				raw, err := json.Marshal(Grant{Ask: by[i].ID, Operation: c.Operation, Responder: by[i].Answer.Responder, From: now, Until: now.Add(h.rule.validFor)})
				if err != nil {
					return err
				}
				if err = tx.Put(Namespace, grantKey(h), raw); err != nil {
					return err
				}
			}
			return tx.Delete(Namespace, pointer)
		}
		entry, rule := left[next].entry, left[next].rule
		more = len(approved) > 0
		seq, err := tx.LatestSequence()
		if err != nil {
			return err
		}
		rec = Ask{ID: gateAskID(a, request, entry.Name, now), Scope: a.ScopeID, Work: a.WorkID, Execution: a.ExecutionID, Provider: entries.provider(), Entry: entry.Name,
			Gate: c.Operation, Request: request, Capability: c.Capability, Subject: words.capabilitySubject, Question: "Allow " + c.Operation + "?", Options: []string{OptionApprove, OptionRefuse},
			Context: gateContext(c.Input), Deadline: now.Add(rule.timeout), Responders: rule.Responders, Surfaces: entry.Config.Surfaces,
			AskedAt: now, Sequence: seq, State: StateOpen, Announce: true, Confirm: rule.Confirm}
		// The first matching gate words the request, as it sets its
		// timeout.
		rec.Wants = wants(rule.Label, c.Wants, c.Operation, c.Input.Data)
		rec.Fields, rec.Input = inputWording(c.Input.Data, rule.Fields)
		if e := rule.Escalate; e != nil {
			// The caller waits through both timeouts; settling widens
			// who may answer once the first passes.
			rec.EscalateAt, rec.EscalateTo, rec.Deadline = rec.Deadline, e.Responders, rec.Deadline.Add(e.timeout)
		}
		if err = putAsk(tx, rec); err != nil {
			return err
		}
		if err = markLatest(tx, a.WorkID, rec.ID); err != nil {
			return err
		}
		// The approvals the call already has wait with the new request.
		ids := make([]string, 0, len(approved)+1)
		for _, p := range approved {
			ids = append(ids, p.ID)
		}
		return tx.Put(Namespace, pointer, []byte(strings.Join(append(ids, rec.ID), " ")))
	})
	switch {
	case err != nil:
		return nil, err
	case allowed:
		if t.o.Granted != nil {
			for _, g := range granted {
				t.o.Granted(ctx, a, g)
			}
		}
		return nil, nil
	case decided != nil:
		return nil, decided
	}
	d := rec.Deadline
	needs := " needs a person's approval"
	if more {
		needs = " was approved, but needs another approval as well,"
	}
	out, _ := json.Marshal(map[string]any{"approval_required": true, "operation": c.Operation, "deadline": d.Format(time.RFC3339),
		"next": words.subject + needs + " and did not go ahead. End your turn now; any other call is refused until you are resumed. Once resumed with the answer, " + words.again + ": an approval lets exactly that through once"})
	return &extension.WaitPlan{
		Wait: extension.WaitRequest{Match: domain.EventMatch{Types: []string{TypeAnswered}}, Timeout: &d, Description: "a person's approval of " + c.Operation},
		Dependencies: []extension.Dependency{{ID: "answer", SourceKey: rec.Key(), Types: []string{TypeAnswer},
			AliasType: TypeAnswered, Filter: filterPayload(rec), Label: "a person's approval"}},
		Output: domain.Payload{Schema: SchemaTool, Data: out},
	}, nil
}

// priorAsks settles the requests the call at pointer (their IDs, separated by
// spaces) made before, and says what they come to for the entries that hold
// it: the approvals that still count, or the request that was refused or
// that nobody answered in time. A request of an entry that no longer holds
// the call counts for nothing, and neither does one answered longer ago than
// its gate's timeout: a person decided on the call then, not whenever it is
// made. One still open, though its caller is running again, is no longer
// waited for: it is withdrawn, to be asked anew.
func priorAsks(tx storage.Tx, pointer string, held []hold, now time.Time) (approved []Ask, refused *Ask, err error) {
	ids, err := tx.Get(Namespace, pointer)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	for _, id := range strings.Fields(string(ids)) {
		if err = settle(tx, id, now, &SyncResult{}); err != nil && !errors.Is(err, storage.ErrNotFound) {
			return nil, nil, err
		}
		prior, err := getAsk(tx, id)
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if prior.State == StateOpen {
			prior.State, prior.ClosedAt = StateWithdrawn, now
			if err = putAsk(tx, prior); err != nil {
				return nil, nil, err
			}
			continue
		}
		i := slices.IndexFunc(held, func(h hold) bool { return h.entry.Name == prior.entry() })
		if i < 0 {
			continue
		}
		switch {
		case prior.State == StateExpired:
			return nil, &prior, nil
		case prior.State != StateAnswered || prior.Answer == nil || now.Sub(prior.Answer.At) > held[i].rule.timeout:
		case prior.Answer.Answer == OptionApprove:
			approved = append(approved, prior)
		default:
			return nil, &prior, nil
		}
	}
	return approved, nil, nil
}

// satisfies is the approval that satisfies h: its own entry's, or another
// entry's given by a person h lets approve, within h's timeout, so nobody is
// asked about one call twice.
func satisfies(approved []Ask, h hold, now time.Time) (Ask, bool) {
	for _, p := range approved {
		if p.entry() == h.entry.Name {
			return p, true
		}
	}
	for _, p := range approved {
		if now.Sub(p.Answer.At) <= h.rule.timeout && (Config{Responders: h.rule.Responders}).allowsResponder(p.Answer.Responder) {
			return p, true
		}
	}
	return Ask{}, false
}

// Grant is an approval's life (a gate's valid_for): the approval it came
// from, who gave it, and when it ends.
type Grant struct {
	Ask       string    `json:"ask"`
	Operation string    `json:"operation"`
	Responder string    `json:"responder"`
	From      time.Time `json:"from"`
	Until     time.Time `json:"until"`
}

// repeatedKey is a key an object in data, at any depth, holds more than once
// under the case folding encoding/json matches fields with.
func repeatedKey(data json.RawMessage) (string, bool) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	type level struct {
		seen map[string]bool // nil in an array
		key  bool            // the next token is a key
	}
	var stack []level
	for {
		t, err := dec.Token()
		if err != nil {
			return "", false
		}
		top := len(stack) - 1
		if d, ok := t.(json.Delim); ok && (d == '}' || d == ']') {
			stack = stack[:top]
			continue
		}
		if top >= 0 && stack[top].seen != nil {
			if stack[top].key {
				k, _ := t.(string)
				f := foldKey(k)
				if stack[top].seen[f] {
					return k, true
				}
				stack[top].seen[f], stack[top].key = true, false
				continue
			}
			stack[top].key = true
		}
		switch t {
		case json.Delim('{'):
			stack = append(stack, level{seen: map[string]bool{}, key: true})
		case json.Delim('['):
			stack = append(stack, level{})
		}
	}
}

// foldKey is k with each rune the least of those it equals under simple case
// folding, so two keys strings.EqualFold calls equal fold alike.
func foldKey(k string) string {
	return strings.Map(func(r rune) rune {
		least := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			least = min(least, f)
		}
		return least
	}, k)
}

// requestHash is a call's identity: its operation and its input, with the
// input's JSON in a canonical form, so the same call made again matches
// whatever its whitespace or key order.
func requestHash(op string, in domain.Payload) string {
	data := in.Data
	var v any
	d := json.NewDecoder(bytes.NewReader(in.Data))
	d.UseNumber()
	if d.Decode(&v) == nil {
		if b, err := json.Marshal(v); err == nil {
			data = b
		}
	}
	h := sha256.New()
	for _, part := range [][]byte{[]byte(op), []byte(in.Schema), data} {
		h.Write(part)
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func gateAskID(a extension.Authority, request, entry string, now time.Time) string {
	h := sha256.Sum256([]byte("gate\x00" + string(a.ExecutionID) + "\x00" + request + "\x00" + entry + "\x00" + now.UTC().Format(time.RFC3339Nano)))
	return hex.EncodeToString(h[:16])
}

// gateContext shows the responder the call's input, indented and clipped.
func gateContext(in domain.Payload) string {
	var b bytes.Buffer
	text := string(in.Data)
	if json.Indent(&b, in.Data, "", "  ") == nil {
		text = b.String()
	}
	if text == "" || text == "null" {
		return ""
	}
	text = "Input:\n" + text
	if len(text) > maxContext {
		cut := maxContext - len("\n…")
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut] + "\n…"
	}
	return text
}

// words is what a gate tells the agent about a call, in the agent's terms:
// its own call of an operation, or one a client (git's credential helper)
// made for it, which it makes again by doing again what made it.
type words struct {
	// subject names the call; capabilitySubject is it for a client's
	// call ("" for the agent's own); again says how to make it again and
	// dont not to.
	subject, capabilitySubject, again, dont string
}

func gateWords(c extension.GateCall) words {
	return describe(c.Operation, c.Capability, func() string {
		return extension.DescribeCapabilityCall(c.Capability, c.Input).Subject
	})
}

// describe is words for a call of operation, made for capability ("" for
// the agent's own call); subject gives a client's call's subject, read only
// then.
func describe(operation, capability string, subject func() string) words {
	if capability == "" {
		return words{subject: "your call to " + operation, again: "make the same call again with the same input", dont: "don't make it again unless someone asks you to"}
	}
	s := subject()
	again := extension.DescribeCapabilityCall(capability, domain.Payload{}).Again
	return words{subject: s, capabilitySubject: s, again: lowerFirst(again), dont: "don't try it again unless someone asks you to"}
}

// lowerFirst lower-cases s's first letter, to run on from a clause.
func lowerFirst(s string) string {
	if s == "" || s[0] < 'A' || s[0] > 'Z' {
		return s
	}
	return string(s[0]+'a'-'A') + s[1:]
}

// renderApproval tells the caller how its approval request was answered.
// A call a client made for the agent is told in the agent's terms: what to
// run again, not an operation to call.
func renderApproval(p AnswerPayload) string {
	w := describe(p.Operation, p.Capability, func() string {
		if p.Subject != "" {
			return clean(p.Subject)
		}
		return extension.DescribeCapabilityCall(p.Capability, domain.Payload{}).Subject
	})
	if p.Answer == OptionApprove {
		return "### A person approved " + w.subject + "\n" + upperFirst(w.again) + ": it goes through once."
	}
	return "### A person refused " + w.subject + "\n" + upperFirst(w.dont) + "."
}

// upperFirst upper-cases s's first letter, to start a sentence.
func upperFirst(s string) string {
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		return s
	}
	return string(s[0]-'a'+'A') + s[1:]
}
