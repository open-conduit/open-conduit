package domain

import "encoding/json"

const (
	// TypeInputFailed tells a Work that an Event for it was given up on: the
	// Event's route kept failing, so nothing said whether it was input, and the
	// Work isn't given it. It ends a Wait that asked for that Event, which would
	// otherwise wait for what never comes.
	TypeInputFailed   = "core.work.input.failed"
	SchemaInputFailed = "core.work.input.failed.v1"
)

// InputFailed is a TypeInputFailed Event's payload: the type and sequence of the
// Event that was given up on, and the reason, the code its route failed with. It
// has nothing the Event carried, nor the route's own words, which may quote it:
// no route said that the Work may have that. The Event's CausationID is the one
// given up on, and its source is LineageSource, which no execution can emit
// from, so the record is always the host's.
type InputFailed struct {
	Type     string `json:"type"`
	Sequence uint64 `json:"sequence"`
	Reason   string `json:"reason"`
}

// InputFailedOf is what a TypeInputFailed Event says; ok is false for any other
// Event, and for one another source made up.
func InputFailedOf(e Event) (f InputFailed, ok bool) {
	if e.Type != TypeInputFailed || e.Source != LineageSource || json.Unmarshal(e.Data.Data, &f) != nil {
		return InputFailed{}, false
	}
	return f, true
}
