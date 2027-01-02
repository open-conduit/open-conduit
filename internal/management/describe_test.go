package management

import (
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

func TestHostDescription(t *testing.T) {
	work := domain.Work{ID: "w", Context: domain.Payload{Schema: "operator.task.v1", Data: []byte(`{"title":"Tidy up","body":"Remove the old flags."}`)}}
	child := work
	child.ParentID = "p"
	message := domain.Payload{Schema: extension.SchemaOperatorMessage, Data: []byte(`{"text":"Any news?"}`)}
	for name, c := range map[string]struct {
		work domain.Work
		e    domain.Event
		want extension.EventDescription
	}{
		"started by hand":    {work, domain.Event{Type: "core.work.created", Source: extension.ManualSource, Actor: "operator:ada"}, extension.EventDescription{Speaker: extension.SpeakerPerson, Author: "The operator", By: "operator:ada", Summary: "asked for this", Text: "Remove the old flags."}},
		"started by another": {child, domain.Event{Type: "core.work.created", Source: "core.work"}, extension.EventDescription{Speaker: extension.SpeakerOther, Author: "Another Work", Summary: "asked for this", Text: "Remove the old flags."}},
		"a message":          {work, domain.Event{Type: extension.TypeOperatorMessage, Source: extension.ManualSource, Actor: extension.LocalOperator.String(), Data: message}, extension.EventDescription{Speaker: extension.SpeakerPerson, Author: "The operator", By: "operator:local", Summary: "sent a message", Text: "Any news?"}},
		"a retry":            {work, domain.Event{Type: "core.retry.due", Source: "core.retry"}, extension.EventDescription{Summary: "Tried again after the last run failed"}},
		"an event it never got": {work, domain.Event{Type: domain.TypeInputFailed, Source: domain.LineageSource, Data: domain.Payload{Data: []byte(`{"type":"core.work.child.ended","sequence":12,"reason":"handler_failed"}`)}},
			extension.EventDescription{Summary: "An event didn't reach this Work", Text: "core.work.child.ended (event 12) was given up on, as its route failed: handler_failed"}},
		"a source it lost": {work, domain.Event{Type: domain.TypeSourceUnheard, Source: domain.LineageSource, Data: domain.Payload{Data: []byte(`{"source":"github/w","items":["pr/7"],"reason":"It moved."}`)}},
			extension.EventDescription{Summary: "Something it followed moved to another scope", Text: "pr/7: It moved."}},
		// Nobody vouches for a message that isn't an operator's.
		"a forged message":    {work, domain.Event{Type: extension.TypeOperatorMessage, Source: "webhook/x", Data: message}, extension.EventDescription{}},
		"an extension's own":  {work, domain.Event{Type: "github.checks.passed", Source: "github/x"}, extension.EventDescription{}},
		"started by a source": {work, domain.Event{Type: "core.work.created", Source: "core.work"}, extension.EventDescription{}},
	} {
		d, ok := hostDescription(c.e, c.work)
		if ok != (c.want.Summary != "") {
			t.Errorf("%s: described %v", name, ok)
			continue
		}
		if ok && (d.Validate() != nil || d.Speaker != c.want.Speaker || d.Author != c.want.Author || d.By != c.want.By || d.Summary != c.want.Summary || d.Text != c.want.Text) {
			t.Errorf("%s: %+v", name, d)
		}
	}
}
