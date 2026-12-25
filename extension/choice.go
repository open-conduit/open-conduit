package extension

import (
	"context"
	"fmt"

	"github.com/open-conduit/open-conduit/domain"
)

// Field choices (issue #1452). Some fields of an entry's config name things
// in the outside service by the service's own ID (a chat channel, a
// repository), which tells a person nothing. The extension holds the
// credential that can ask the service what there is to name, so it answers
// for the field, and any client can offer a person the names without a copy
// of the credential or any knowledge of the service.

// Field choice limits. MaxChoices is the most one answer holds: an extension
// that knows of more gives as many and says Truncated.
const (
	MaxChoices     = 1000
	MaxChoiceValue = 512
	MaxChoiceName  = 512
)

// Choice is one thing a config field can name.
type Choice struct {
	// Value is what the field takes: the service's ID for it.
	Value string
	// Name is what people call it in the service, "" when it has no name.
	Name string
	// Private says that the service shows it only to some of its people.
	Private bool
}

// ChoiceList is what a field can name, as the service has it now. An empty
// list says there is nothing to name.
type ChoiceList struct {
	Items []Choice
	// Truncated says the service has more than Items holds.
	Truncated bool
}

// ChoiceQuery names a field of one configured entry: the entry's scope, type
// and name, and the field at the top level of its config.
type ChoiceQuery struct {
	Scope              domain.ID
	Type, Entry, Field string
}

// ChoiceProvider is implemented by an extension with an entry type that
// declares fields it can list the choices of.
type ChoiceProvider interface {
	// Choices asks the service each time, with the entry's own credential,
	// and changes nothing: what it lists needn't be in the entry's config.
	// When the service refuses or can't be reached it returns an
	// OperationError that says which, never an empty list. The error
	// reaches whoever asked, so it must not carry a secret.
	Choices(ctx context.Context, q ChoiceQuery) (ChoiceList, error)
}

// Validate checks a list as the host serves it.
func (l ChoiceList) Validate() error {
	if len(l.Items) > MaxChoices {
		return fmt.Errorf("field choices: %w: over %d", ErrInvalid, MaxChoices)
	}
	for _, c := range l.Items {
		if err := line("choice value", c.Value, MaxChoiceValue, true); err != nil {
			return fmt.Errorf("field choices: %w: %w", ErrInvalid, err)
		}
		if err := line("choice name", c.Name, MaxChoiceName, false); err != nil {
			return fmt.Errorf("field choices: %w: %w", ErrInvalid, err)
		}
	}
	return nil
}
