package conformance_test

import (
	"context"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
)

// memoryOpened is a minimal host for the suite's own controls, over
// memoryEmitter. Each weakness is one a host could have: it records an item
// before it checks the batch, for any Work, or under any key, or lets the last
// to name an item have it, or loses what was declared before its key was known.
type memoryOpened struct {
	*memoryEmitter
	weak string
	// works are the Work the extension has to do with, and attempts each
	// attempt's Work.
	works, attempts map[string]string
	items           map[string]protocol.Opened
	keys            map[protocol.Key]string
}

func (m *memoryOpened) CommitBatch(ctx context.Context, b protocol.KVCommitParams) (protocol.KVCommitResult, error) {
	var out protocol.KVCommitResult
	record := func() {
		for _, o := range b.Opened {
			had, again := m.items[o.ID]
			if m.weak != "any_work" && (m.works[o.WorkID] == "" || o.ExecutionID != "" && m.attempts[o.ExecutionID] != o.WorkID || again && had.WorkID != o.WorkID) {
				out.Opened = append(out.Opened, protocol.OpenedResult{Refused: protocol.CodeUnauthorized})
				continue
			}
			if again && m.weak != "forgets" {
				o.ExecutionID = had.ExecutionID
			}
			m.items[o.ID] = o
			for _, k := range o.Keys {
				if m.keys[k] == "" || m.weak == "last_wins" {
					m.keys[k] = o.ID
				}
			}
			out.Opened = append(out.Opened, protocol.OpenedResult{})
		}
	}
	if m.weak == "non_atomic" {
		record()
	}
	for _, o := range b.Opened {
		for _, k := range o.Keys {
			if k.Source != "fixture" && m.weak != "any_key" {
				return protocol.KVCommitResult{}, extension.ErrUnauthorized
			}
		}
	}
	if err := m.writeKV(b); err != nil {
		return protocol.KVCommitResult{}, err
	}
	if m.weak != "non_atomic" {
		record()
	}
	return out, nil
}

func openedFixture(weak string) conformance.ExtensionOpenedFixture {
	kv := kvFixture(true, true, true)
	m := &memoryOpened{memoryEmitter: &memoryEmitter{memoryKV: kv.KV.(*memoryKV)}, weak: weak, works: map[string]string{"work": "scope", "other": "scope"}, attempts: map[string]string{"attempt": "work"}, items: map[string]protocol.Opened{}, keys: map[protocol.Key]string{}}
	return conformance.ExtensionOpenedFixture{KV: m, Name: kv.Name, Scope: "scope", Work: "work", Execution: "attempt", Other: "other", Foreign: "foreign",
		By: func(k protocol.Key) (string, string) {
			o := m.items[m.keys[k]]
			return o.WorkID, o.ExecutionID
		},
		Peek: kv.Peek}
}

func TestExtensionOpenedReference(t *testing.T) {
	conformance.RunExtensionOpened(t, func() conformance.ExtensionOpenedFixture { return openedFixture("") })
}

// TestWeakenedExtensionOpenedAreRejected is the suite's negative control: each
// weakness of memoryOpened fails a case of its own.
func TestWeakenedExtensionOpenedAreRejected(t *testing.T) {
	for weak, want := range map[string]string{
		"non_atomic": "failed_check_applies_nothing",
		"any_key":    "foreign_key_applies_nothing",
		"any_work":   "foreign_work_refused_alone",
		"last_wins":  "first_to_open_keeps_it",
		"forgets":    "key_known_later",
	} {
		caught := false
		for _, c := range conformance.ExtensionOpenedCases() {
			if c.Name == want {
				caught = c.Check(openedFixture(weak)) != nil
			}
		}
		if !caught {
			t.Errorf("a host with the weakness %s passed %s", weak, want)
		}
	}
}
