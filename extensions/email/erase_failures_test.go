package email

import (
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extensions/email/emailtest"
)

// Nobody is told of a failure of Work that has been erased. The host marks the
// Work before it asks the entry to erase its mail, so a reply queued from then
// on could quote what the entry has just let go of.
func TestAFailureOfErasedWorkIsNotTold(t *testing.T) {
	t.Parallel()
	for name, erased := range map[string]*domain.Erasure{"erased": {By: "operator:ana"}, "not erased": nil} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, emailtest.Options{}, failureReplies())
			first := r.writes(ana, "first", emailtest.Message{Plain: "Hi"})
			r.gives("work-"+first.Event.ID, first)
			r.fails(first, first.Event.ID, "other", time.Time{})
			r.store.mu.Lock()
			w := r.store.works["work-"+first.Event.ID]
			w.State, w.Erased = domain.WorkFailed, erased
			r.store.works[w.ID] = w
			r.store.mu.Unlock()
			if erased != nil {
				r.wantTold("once the Work was erased", ana)
			} else {
				r.wantTold("with the Work as it was", ana, "It broke.")
			}
		})
	}
}
