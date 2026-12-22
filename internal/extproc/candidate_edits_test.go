package extproc

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
)

// A change of several edits needs candidate_edits, which keeps the package
// from a host that would offer Approve on edits it hides. Declared, it
// crosses whole; a change of one edit needs no declaration.
func TestCandidateOfSeveralEditsNeedsDeclaring(t *testing.T) {
	want := extension.Candidate{BaseGeneration: "1", Changes: []extension.CandidateChange{{ID: "c1", State: extension.ChangeProposed, Title: "Two things", Why: "asked", Approve: "approve_c1", Edits: []extension.CandidateEdit{
		{Op: "add", Pointer: "/scopes/a/name", After: json.RawMessage(`"A"`)},
		{Op: "remove", Pointer: "/scopes/b", Before: json.RawMessage(`{}`)},
	}}}}
	var m protocol.Manifest
	_, err := offeredCandidate(m, protocol.FromCandidate(want))
	var pe *protocol.Error
	if !errors.As(err, &pe) || pe.Code != protocol.CodeUndeclared {
		t.Fatalf("undeclared: %v, want %s", err, protocol.CodeUndeclared)
	}
	m.Provides.CandidateEdits = true
	if got, err := offeredCandidate(m, protocol.FromCandidate(want)); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("declared: %+v %v", got, err)
	}
	one := extension.Candidate{Changes: []extension.CandidateChange{{ID: "c1", Op: "add", Pointer: "/scopes/a/name", After: json.RawMessage(`"A"`)}}}
	if got, err := offeredCandidate(protocol.Manifest{}, protocol.FromCandidate(one)); err != nil || !reflect.DeepEqual(got, one) {
		t.Fatalf("one edit: %+v %v", got, err)
	}
}
