package modelprovider

import "github.com/open-conduit/open-conduit/domain"

// Asker is who asked for a Work directly, and so who reads what its turns
// hand back (domain.TurnDeclaration.Result).
type Asker string

const (
	// AskedByNobody is Work a route created. Its agent answers where the Event
	// came from (an issue, a thread), so its turns have nobody to hand a result
	// to.
	AskedByNobody Asker = ""
	// AskedByAgent is child Work: the Work that asked is sent the result.
	AskedByAgent Asker = "agent"
	// AskedByPerson is Work a person started by hand. They read the result on
	// the Work's page or in their terminal, and have nowhere else to look.
	AskedByPerson Asker = "person"
)

// AskerOf is who asked for w. It goes by the Work and not by the Event that
// created it, which only the first turn is given: a later one, perhaps in a
// fresh session, answers the same asker.
func AskerOf(w domain.Work) Asker {
	switch {
	case w.ParentID != "":
		return AskedByAgent
	case w.Route == "":
		return AskedByPerson
	}
	return AskedByNobody
}

// What a turn's status says of its fields when a person started the Work by
// hand. Without them an agent takes the run's history for the only reader, and
// notes that it answered without giving the answer (#1766).
const (
	PersonSummary = "What this turn did, in one line: a note for the run's history. It never stands in for the answer, which goes in the result."
	PersonResult  = "Your answer to the person who started this work by hand, in full, in Markdown. " +
		"It is all they are sent: they don't see your text or your tool calls. " +
		"If they asked a question, answer it here; don't say that you answered it. If they asked for something to be done, say what you did and what they should know about it. " +
		"If you have already told them somewhere else, such as on an issue or in a thread, say where instead of repeating it. " +
		"Empty only when you have nothing to tell them yet."
	PersonReport = "Only when your playbook asks for a report: a write-up in Markdown, shown with this turn in the run's history. " +
		"Empty otherwise: what you have to tell the person goes in the result."
)
