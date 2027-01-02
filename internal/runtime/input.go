package runtime

import (
	"cmp"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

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

// taskSchema is a payload schema for an InputError to show.
const taskSchema = "operator.task.v1"

// checkPayload refuses a payload storage would refuse. field is what the
// request calls it, and example a schema that would do there.
func checkPayload(field, example string, p domain.Payload) error {
	switch {
	case p.Schema == "" && len(p.Data) == 0:
		return nil
	case p.Schema == "":
		return &InputError{field + ".schema is required with " + field + ".data: it " + namespacedLike(example)}
	case !validType(p.Schema):
		return &InputError{field + ".schema " + namespacedLike(example)}
	case len(p.Data) == 0:
		return &InputError{field + ".data is required with " + field + ".schema"}
	case !json.Valid(p.Data):
		return &InputError{field + ".data must be JSON"}
	}
	return nil
}

// outcomeData is an outcome's data as an attempt's record keeps it, or an
// InputError when storage would refuse the attempt that ended with it. A
// schema alone is kept with null for its data. The schema it shows is the one
// whose result reaches whoever asked for the Work (domain.TurnDeclaration).
func outcomeData(p domain.Payload) (domain.Payload, error) {
	normalizePayload(&p)
	if p.Schema != "" && len(p.Data) == 0 {
		p.Data = json.RawMessage("null")
	}
	if err := checkDepth("data", p, storage.MaxPayloadDepth); err != nil {
		return p, err
	}
	return p, checkPayload("data", domain.TurnSchema, p)
}

// checkDepth refuses a payload that nests more than limit arrays and objects.
func checkDepth(field string, p domain.Payload, limit int) error {
	if storage.JSONDeeper(p.Data, limit) {
		return &InputError{field + ".data must nest at most " + strconv.Itoa(limit) + " arrays and objects"}
	}
	return nil
}

// checkText refuses text a store wouldn't take in as an identifier or key.
func checkText(field, s string) error {
	if len(s) > storage.MaxTextBytes || !storage.ValidText(s) {
		return &InputError{field + " must be at most " + strconv.Itoa(storage.MaxTextBytes) + " bytes of UTF-8 with no NUL character"}
	}
	return nil
}

// checkKey refuses a correlation key a store wouldn't take in.
func checkKey(field string, k domain.CorrelationKey) error {
	if k.Source == "" || k.ExternalID == "" {
		return &InputError{field + " must have both a source and an external_id"}
	}
	return cmp.Or(checkText(field+".source", k.Source), checkText(field+".external_id", k.ExternalID))
}

// maxWaitTimeout is the longest a Wait's timeout may be.
const maxWaitTimeout = 365 * 24 * time.Hour

// checkWait refuses an agent's wait that could never end or that names no
// Event type there could be. No type is a pattern: one with a "*" in it would
// be waited for and never arrive. It isn't asked about a wait an extension
// planned, whose caller never gave these fields.
func checkWait(r extension.WaitRequest, now time.Time) error {
	if len(r.Match.Keys) == 0 && len(r.Match.Types) == 0 && r.Timeout == nil {
		return &InputError{"give timeout_seconds alone to wait for a time, match.types or match.keys to wait for an event, or both to wait for whichever comes first"}
	}
	for _, name := range r.Match.Types {
		if !validType(name) || strings.Contains(name, "*") {
			return &InputError{"each of match.types " + namespacedLike("operator.reply") + `, and can't have a wildcard such as "*". To wait for a time alone, leave match out and give timeout_seconds`}
		}
	}
	if r.Timeout != nil && (!r.Timeout.After(now) || r.Timeout.Sub(now) > maxWaitTimeout) {
		return &InputError{"timeout_seconds must be 1 to " + strconv.Itoa(int(maxWaitTimeout/time.Second))}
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
	return checkPayload("context", taskSchema, m.Context)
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
	return checkPayload("data", taskSchema, m.Data)
}

// createdDepth is how many objects the core.work.created Event puts around
// the context it carries (CreateWork), so a context may nest that much less
// than a payload may.
const createdDepth = 2

// refused is err, from creating m, with the field at fault named when storage
// refused one. Storage decides and this only explains: it keeps such text
// where a stored record already has it, and a replayed request is answered
// with its first result, so checking these beforehand would refuse requests
// that are accepted.
func (m ManualWork) refused(err error) error {
	if !unnamed(err) {
		return err
	}
	if e := cmp.Or(checkText("kind", m.Kind), checkDepth("context", m.Context, storage.MaxPayloadDepth-createdDepth)); e != nil {
		return e
	}
	seen := map[domain.CorrelationKey]bool{}
	for i, k := range m.Keys {
		field := "correlation_keys[" + strconv.Itoa(i) + "]"
		if e := checkKey(field, k); e != nil {
			return e
		}
		if seen[k] {
			return &InputError{field + " repeats an earlier key: give each key once"}
		}
		seen[k] = true
	}
	return err
}

// refused is ManualWork.refused for an Event. The key comes last, because
// storage takes one that a stored Work carries whatever its text.
func (m ManualEvent) refused(err error) error {
	if !unnamed(err) {
		return err
	}
	if e := cmp.Or(checkText("type", m.Type), checkText("delivery_id", m.DeliveryID), checkDepth("data", m.Data, storage.MaxPayloadDepth)); e != nil {
		return e
	}
	if m.CorrelationKey != nil {
		if e := checkKey("correlation_key", *m.CorrelationKey); e != nil {
			return e
		}
	}
	return err
}

// unnamed reports whether err refuses a request without saying which field is
// wrong.
func unnamed(err error) bool {
	var input *InputError
	return errors.Is(err, storage.ErrInvalid) && !errors.As(err, &input)
}

// boundInput is effectiveBinding for the binding an operator's request names.
func boundInput(err error) error {
	if errors.Is(err, extension.ErrInvalid) {
		return &InputError{"binding names none of the scope's bindings"}
	}
	return err
}
