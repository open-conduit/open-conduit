package extension

import (
	"context"
	"slices"

	"github.com/open-conduit/open-conduit/domain"
)

// WorkErasure is one piece of ended Work whose words an operator had erased.
// Keys are the Work's correlation keys and Executions its attempts, for a
// record that names one of those rather than the Work.
type WorkErasure struct {
	Work, Scope domain.ID
	Keys        []domain.CorrelationKey
	Executions  []domain.ID
}

// Sources are the namespaces of ingress sources a record of the Work may be
// filed under: those given (an extension's configured entries) and those of the
// Work's own keys, whose entry may have left the config.
func (e WorkErasure) Sources(configured ...string) []string {
	out := slices.Clone(configured)
	for _, k := range e.Keys {
		out = append(out, k.Source)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// WorkEraser is optional, for an extension or an executor that keeps records
// or files of its own about Work. EraseWork takes the words out of what it
// keeps of the Work: what people and agents wrote, and who they are, in its
// own namespaces and on disk. What it needs so as not to do something twice (a
// posted comment's ID, a claim) stays. The Work's own records already have no
// words by then, and its Events are still listed.
//
// It returns the keys of Events it accepted that are about the Work though no
// Work has them: a question's, say, that it keyed by the question. The host
// erases what those Events carry too.
//
// It may be told of the same Work again, and of Work it keeps nothing of; both
// succeed. An error leaves the erasure going, and it is told again later. The
// host names a running extension that doesn't implement it in the erasure's
// answer, so one that keeps nothing with words in it implements it too
// (NoWords).
type WorkEraser interface {
	EraseWork(context.Context, WorkErasure) (eventsOn []domain.CorrelationKey, err error)
}

// NoWords is a WorkEraser to embed in an extension that keeps no words of any
// Work's.
type NoWords struct{}

// EraseWork implements WorkEraser.
func (NoWords) EraseWork(context.Context, WorkErasure) ([]domain.CorrelationKey, error) {
	return nil, nil
}
