package domain

import (
	"encoding/json"
	"strings"
	"time"
)

// Erasure says that a record's words were erased: the text people, agents and
// other services put in it, and who outside caused it. What says which record
// it is, what kind, when and how it ended stays, so nothing that counts or
// refers to the record changes. By is who asked for it, as an Event's Actor is
// written ("operator:alice").
type Erasure struct {
	By string
	At time.Time
}

// OperatorActor is the kind an operator's Actor begins with. An erasure keeps
// an operator's name on an Event, which says who ran the daemon, and takes
// anyone else's.
const OperatorActor = "operator:"

// ErasedPayload is p without what it said: its schema, and an empty object
// where the words were, so a reader of that schema finds nothing rather than
// something it can't read.
func ErasedPayload(p Payload) Payload {
	if p.Schema == "" {
		return Payload{}
	}
	return Payload{Schema: p.Schema, Data: json.RawMessage(`{}`)}
}

// ErasedOutcome is o without its words: how the attempt ended, with its
// failure's code (FailureReason) and its turn's status, which are codes.
func ErasedOutcome(o *Outcome) *Outcome {
	if o == nil {
		return nil
	}
	var kept struct {
		Reason string `json:"reason,omitempty"`
		Status string `json:"status,omitempty"`
	}
	kept.Reason = FailureReason(o)
	if d, ok := TurnOf(o); ok && ValidTurnStatus(d.Status) {
		kept.Status = d.Status
	}
	out := &Outcome{Kind: o.Kind, Data: ErasedPayload(o.Data)}
	if out.Data.Schema != "" {
		out.Data.Data, _ = json.Marshal(kept)
	}
	return out
}

// ErasedEvent is e without its payload, and without who caused it unless an
// operator did. The host's own count of what a run used
// (TypeExecutionUsage) has no words in it and keeps its payload, so budgets
// and the usage feed still add up.
func ErasedEvent(e Event) Event {
	if e.Type != TypeExecutionUsage {
		e.Data = ErasedPayload(e.Data)
	}
	if !strings.HasPrefix(e.Actor, OperatorActor) {
		e.Actor, e.Via = "", ""
	}
	return e
}
