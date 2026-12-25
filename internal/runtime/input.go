package runtime

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// InputError says which field of an operator's request, or of an agent's
// toolbelt call, can't be accepted and what one that can looks like. It is storage.ErrInvalid: storage refuses the
// same record, but can't say which of its fields is wrong. Reason names fields
// as the management API does and never quotes what was sent.
type InputError struct{ Reason string }

func (e *InputError) Error() string { return e.Reason }
func (e *InputError) Unwrap() error { return storage.ErrInvalid }

// namespacedLike says what a namespaced name looks like, for an InputError.
func namespacedLike(example string) string {
	return "must have a namespace before a dot and no spaces, such as " + example
}

// checkPayload refuses a payload storage would refuse. field is what the
// request calls it.
func checkPayload(field string, p domain.Payload) error {
	switch {
	case p.Schema == "" && len(p.Data) == 0:
		return nil
	case p.Schema == "":
		return &InputError{field + ".schema is required with " + field + ".data: it " + namespacedLike("operator.task.v1")}
	case !validType(p.Schema):
		return &InputError{field + ".schema " + namespacedLike("operator.task.v1")}
	case len(p.Data) == 0:
		return &InputError{field + ".data is required with " + field + ".schema"}
	case !json.Valid(p.Data):
		return &InputError{field + ".data must be JSON"}
	}
	return nil
}

// check refuses Work whose fields can't make a record, before anything is
// read. The delivery ID is the request's Idempotency-Key, not a field.
func (m ManualWork) check() error {
	switch {
	case m.ScopeID == "":
		return &InputError{"scope_id is required"}
	case !validType(m.Kind):
		return &InputError{"kind " + namespacedLike("manual.task")}
	case m.Binding == "":
		return &InputError{"binding is required"}
	case !validDelivery(m.DeliveryID):
		return storage.ErrInvalid
	}
	return checkPayload("context", m.Context)
}

// check refuses an Event whose fields can't make a record, or whose type is
// the host's own.
func (m ManualEvent) check() error {
	switch {
	case !validType(m.Type):
		return &InputError{"type " + namespacedLike("operator.reply")}
	case strings.HasPrefix(m.Type, "core."):
		return &InputError{"type can't begin with core.: only the host records those events"}
	case !validDelivery(m.DeliveryID):
		return &InputError{"delivery_id must be 1 to 256 bytes on one line"}
	}
	return checkPayload("data", m.Data)
}

// boundInput is effectiveBinding for the binding an operator's request names.
func boundInput(err error) error {
	if errors.Is(err, extension.ErrInvalid) {
		return &InputError{"binding names none of the scope's bindings"}
	}
	return err
}
