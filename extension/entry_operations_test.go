package extension_test

import (
	"context"
	"errors"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// An entry operation of kind wait expands into a wait operation planned
// by the registration's EntryWaitHandler; it needs that handler as a call
// needs EntryHandler, and an unknown kind is refused.
func TestExpandEntryWaitOperations(t *testing.T) {
	var got []extension.EntryCall
	wait := func(_ context.Context, _ extension.Authority, c extension.EntryCall) (extension.WaitPlan, error) {
		got = append(got, c)
		return extension.WaitPlan{Wait: extension.WaitRequest{Description: "an email"}}, nil
	}
	op := func(name, kind string) extension.EntryOperation {
		return extension.EntryOperation{Entry: "mail", EntryOperationDecl: extension.EntryOperationDecl{Name: name, Summary: "Wait for an email.", Kind: kind}, Scopes: []domain.ID{"s"}}
	}
	ops, _, err := extension.ExpandEntryOperations(extension.Registration{Name: "mcp", EntryOperations: []extension.EntryOperation{op("arrived", extension.EntryKindWait)}, EntryWaitHandler: wait})
	if err != nil || len(ops) != 1 || ops[0].Wait == nil || ops[0].Handler != nil || ops[0].Name != "mcp.mail.arrived" {
		t.Fatalf("ops = %+v, %v", ops, err)
	}
	if plan, err := ops[0].Wait(context.Background(), extension.Authority{}, domain.Payload{}); err != nil || plan.Wait.Description != "an email" || len(got) != 1 || got[0].Entry != "mail" || got[0].Operation != "arrived" {
		t.Fatalf("plan = %+v, %v, calls %+v", plan, err, got)
	}
	for _, c := range []struct {
		why string
		reg extension.Registration
	}{
		{"a wait without an entry wait handler", extension.Registration{Name: "mcp", EntryOperations: []extension.EntryOperation{op("arrived", extension.EntryKindWait)},
			EntryHandler: func(context.Context, extension.Authority, extension.EntryCall) (domain.Payload, error) {
				return domain.Payload{}, nil
			}}},
		{"a call without an entry handler", extension.Registration{Name: "mcp", EntryOperations: []extension.EntryOperation{op("lookup", extension.EntryKindCall)}, EntryWaitHandler: wait}},
		{"an unknown kind", extension.Registration{Name: "mcp", EntryOperations: []extension.EntryOperation{op("lookup", "emit")}, EntryWaitHandler: wait}},
	} {
		if _, _, err := extension.ExpandEntryOperations(c.reg); !errors.Is(err, extension.ErrInvalid) {
			t.Fatalf("%s accepted: %v", c.why, err)
		}
	}
}
