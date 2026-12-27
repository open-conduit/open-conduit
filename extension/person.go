package extension

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxPerson bounds a person's name for the host (domain.Work.RequestedBy), in
// bytes: an extension's name and an ID as long as an email address may be.
const MaxPerson = 320

// ReasonPersonBudget is the reason code of a budget hold on Work whose own
// person's budget is used up (a budget per: person), for whoever tells them.
const ReasonPersonBudget = "person_budget"

// Person is how a source names one of its own people to the host
// (RouteDecision.RequestedBy): kind, the extension's name, and the ID the
// service knows them by, which has to be one nobody else there has, and not what
// they are called. An ID that can pass to somebody else, as a GitHub login does
// once its owner renames their account, takes their count with it. It is "" for
// no ID.
func Person(kind, id string) string {
	if kind == "" || id == "" {
		return ""
	}
	return kind + ":" + id
}

// ValidPerson reports whether p can name a person: kind:id, on one line of
// printable text without a space at either end.
func ValidPerson(p string) bool {
	kind, id, ok := strings.Cut(p, ":")
	return ok && kind != "" && id != "" && len(p) <= MaxPerson && utf8.ValidString(p) && strings.TrimSpace(p) == p && strings.TrimSpace(id) == id &&
		strings.IndexFunc(p, func(r rune) bool { return !unicode.IsPrint(r) }) < 0 &&
		strings.IndexFunc(kind, func(r rune) bool { return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' && r != '_' }) < 0
}

// MayVouchFor reports whether the extension called name may say that person
// asked for the Work an Event creates: one of its own people, or the Event's
// actor, whom the host itself checked.
func MayVouchFor(name, actor, person string) bool {
	return ValidPerson(person) && (person == actor || name != "" && name != CallerOperator && strings.HasPrefix(person, name+":"))
}
