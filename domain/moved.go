package domain

import "encoding/json"

// A Work waits on its source for news of its item (an issue, a thread). A
// source whose entry moved to another scope gives that scope its news, and
// Work never changes scope, so the runtime ends the Work the move left behind.
const (
	// TypeSourceMoved records, on a Work, that the runtime ended it because
	// its source now belongs to another scope, and says so in words. It is a
	// control fact, never routed.
	TypeSourceMoved   = "core.work.source_moved"
	SchemaSourceMoved = "core.work.source_moved.v1"
)

// SourceMoved is a TypeSourceMoved Event's payload: the Work's source (its
// namespace) and the reason, for whoever reads the Work. It doesn't name the
// scope the source went to, which the Work's readers may not know of. The
// Event's source is LineageSource, which no execution can emit from, so the
// record is always the host's.
type SourceMoved struct {
	Source string `json:"source"`
	Reason string `json:"reason"`
}

// SourceMovedOf is what a TypeSourceMoved Event says; ok is false for any
// other Event, and for one another source made up.
func SourceMovedOf(e Event) (m SourceMoved, ok bool) {
	if e.Type != TypeSourceMoved || e.Source != LineageSource || json.Unmarshal(e.Data.Data, &m) != nil {
		return SourceMoved{}, false
	}
	return m, true
}
