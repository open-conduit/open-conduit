package modelprovider

import (
	"errors"
	"maps"

	"github.com/open-conduit/open-conduit/domain"
)

// DefaultAsks are what the bundled playbooks' turn statuses ask of a person.
// An agent ends its turn in a status its playbook gives it; which of those
// leave the Work with a person, and for what, belongs to whoever writes the
// playbook, so a binding can change it. The core reads only the words that
// come out (domain.TurnDeclaration.Asks). A status that isn't here asks for
// nothing.
var DefaultAsks = map[string]string{"help": "an answer", "review": "a review"}

// Asks is a binding's `asks` config: what each status asks of a person, in a
// few words that follow "needs". An empty value says a status asks for
// nothing.
type Asks map[string]string

// ErrAsks is returned for Asks that name no possible status, or whose words a
// view could not show.
var ErrAsks = errors.New("asks must map turn statuses to a few words on one line (80 characters at most)")

// Resolve is DefaultAsks with a's entries over them.
func (a Asks) Resolve() (Asks, error) {
	out := Asks(maps.Clone(DefaultAsks))
	for status, words := range a {
		if !domain.ValidTurnStatus(status) || words != (domain.TurnDeclaration{Asks: words}).Asked() {
			return nil, ErrAsks
		}
		out[status] = words
	}
	return out, nil
}
