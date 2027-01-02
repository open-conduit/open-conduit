package domain

import "encoding/json"

const (
	// TypeSourceUnheard tells a Work that goes on that it no longer hears from
	// a source it followed something of, because the source's entry moved to
	// another scope: something its agent opened there, something it waits for,
	// or the webhook that started it. It ends a Wait for what won't come, and
	// is otherwise the Work's next input.
	TypeSourceUnheard   = "core.work.source_unheard"
	SchemaSourceUnheard = "core.work.source_unheard.v1"
)

// SourceUnheard is a TypeSourceUnheard Event's payload: the source (its
// namespace), what the Work followed there, as the external IDs of the
// source's keys, the types of Event the source gives, and the reason in words.
// Like SourceMoved it doesn't name the scope the source went to. The Event's
// source is LineageSource, which no execution can emit from, so the record is
// always the host's.
type SourceUnheard struct {
	Source string   `json:"source"`
	Items  []string `json:"items"`
	Types  []string `json:"types,omitempty"`
	Reason string   `json:"reason"`
}

// SourceUnheardOf is what a TypeSourceUnheard Event says; ok is false for any
// other Event, and for one another source made up.
func SourceUnheardOf(e Event) (u SourceUnheard, ok bool) {
	if e.Type != TypeSourceUnheard || e.Source != LineageSource || json.Unmarshal(e.Data.Data, &u) != nil {
		return SourceUnheard{}, false
	}
	return u, true
}
