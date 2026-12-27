package email

import (
	"encoding/base64"
	"fmt"
	"strings"
	"time"
)

// Whether a message is heard: whether it may start Work or wake it. It is
// decided once, when the message is taken in, and what isn't heard is kept
// with the reason, so an operator can see why.
//
// No loop between two automatic systems can form here. A loop needs each of
// them to answer the other's mail as a person's:
//
//   - Everything the daemon sends says that it is automatic (Auto-Submitted:
//     auto-replied, compose.go), and nothing that says so is ever heard
//     (automatic). So neither two daemons, nor a daemon and any system that
//     keeps to RFC 3834, can answer each other: either side's rule alone ends
//     it at the first message.
//   - A system that neither marks its mail nor minds the mark looks like a
//     person. Each turn of such a loop needs a message of its to be heard, and
//     one sender is heard only DailyLimit times in a day (book.count). The
//     message past that isn't answered, so the other system has nothing to
//     answer either, and the loop is over, not slowed.

// Reasons a message isn't heard (MessagePayload.Reason).
const (
	// ReasonOwn is mail from one of the entry's own addresses.
	ReasonOwn = "own_message"
	// ReasonBounce is a report about another message: a delivery failure, a
	// read receipt.
	ReasonBounce = "bounce"
	// ReasonAutomatic is mail that says a system sent it.
	ReasonAutomatic = "automatic"
	// ReasonList is mail that came through a mailing list.
	ReasonList = "mailing_list"
	// ReasonMalformed is mail whose headers can't be trusted to say what they
	// seem to (once).
	ReasonMalformed = "malformed"
	// ReasonTooLarge is a message over MaxMessage, whose sender can't be
	// checked.
	ReasonTooLarge = "too_large"
	// ReasonUnverified is mail nothing ties to the domain its From names.
	ReasonUnverified = "sender_not_verified"
	// ReasonUncheckable is mail whose check couldn't be made in time.
	ReasonUncheckable = "sender_check_failed"
	// ReasonNotAdmitted is mail from somebody admit.authors doesn't list.
	ReasonNotAdmitted = "not_admitted"
	// ReasonNotAddressed is mail that reached the entry's address without
	// naming it in To or Cc.
	ReasonNotAddressed = "not_addressed"
	// ReasonRepeated is a message that was already heard, sent again.
	ReasonRepeated = "already_heard"
	// ReasonMisdated is mail dated long before it arrived, or after.
	ReasonMisdated = "misdated"
	// ReasonOverLimit is mail past the sender's daily limit.
	ReasonOverLimit = "over_daily_limit"
)

// judgement is what became of a message.
type judgement struct {
	// kind is the Event type it is: a person's, automatic, or the entry's own.
	kind           string
	heard          bool
	reason, detail string
	// tiedBy is how the message is tied to its sender's domain, "" when it
	// isn't, or when that never came to matter.
	tiedBy string
}

func unheard(kind, reason, format string, args ...any) judgement {
	return judgement{kind: kind, reason: reason, detail: clean(fmt.Sprintf(format, args...), 400)}
}

// judgeKind settles what a message's own headers do, before anyone checks who
// sent it: settled is false for one that may be a person's. returnPath is the
// envelope's MAIL FROM, nil when the message has to say (Return-Path).
func (s Settings) judgeKind(p parsed, returnPath *string) (j judgement, settled bool) {
	if p.from.Address != "" && s.Owns(p.from.Address) {
		return unheard(TypeMessageAgent, ReasonOwn, "it is from %s, one of the entry's own addresses", p.from.Address), true
	}
	if why := bounce(p, returnPath); why != "" {
		return unheard(TypeMessageAuto, ReasonBounce, "%s", why), true
	}
	if why := automatic(p); why != "" {
		return unheard(TypeMessageAuto, ReasonAutomatic, "%s", why), true
	}
	if why := list(p); why != "" && !s.Lists {
		return unheard(TypeMessageAuto, ReasonList, "%s; the entry's admit.lists hears such mail", why), true
	}
	if p.malformed != "" {
		return unheard(TypeMessageHuman, ReasonMalformed, "%s", p.malformed), true
	}
	return judgement{}, false
}

// maxAge is how far a message's Date may be from when it arrived. A message is
// heard once (book.once), which is remembered for longer than this, so a signed
// message kept back and sent again later is refused by one or the other: nearly
// every signature covers Date, and changing it breaks the signature.
const maxAge = 30 * day

// judgeSender settles a message that may be a person's by who sent it. named
// says that one of the entry's addresses is in To or Cc, and at is when it
// arrived.
func (s Settings) judgeSender(p parsed, v Verdicts, named bool, at time.Time) judgement {
	domain := domainOf(p.from.Address)
	tied := v.ties(domain)
	j := judgement{kind: TypeMessageHuman, heard: true, tiedBy: tied}
	switch {
	case tied == "":
		j = unheard(TypeMessageHuman, ReasonUnverified, "%s", v.missing(domain))
	case !s.Admits(p.from.Address):
		j = unheard(TypeMessageHuman, ReasonNotAdmitted, "admit.authors lists neither %s nor %s", p.from.Address, domain)
	case !named && (!s.Lists || list(p) == ""):
		// A signature stays good on a copy, so a message its sender signed
		// for somebody else can be sent on to the entry by whoever has it.
		// Most signatures cover To and Cc, which such a copy can't change. A
		// list's mail names the list there, so an entry that hears lists goes
		// without this.
		j = unheard(TypeMessageHuman, ReasonNotAddressed, "neither its To nor its Cc has an address the entry lists (a blind copy, or mail forwarded from an address that isn't in addresses)")
	default:
		sent := p.sentAt()
		if off := at.Sub(sent); sent.IsZero() {
			j = unheard(TypeMessageHuman, ReasonMisdated, "it has no Date that can be read")
		} else if off > maxAge || off < -maxAge {
			j = unheard(TypeMessageHuman, ReasonMisdated, "it is dated %s, over 30 days from when it arrived", sent.Format(time.DateOnly))
		}
	}
	j.tiedBy = tied
	return j
}

// field is a header's value on one line, "" when the message has none.
func (p parsed) field(name string) string { return clean(p.header.Get(name), 200) }

// bounce says why a message is a report about another, "" when it isn't.
func bounce(p parsed, returnPath *string) string {
	if t, _, _ := p.header.ContentType(); strings.EqualFold(t, "multipart/report") {
		return "it is a delivery report"
	}
	if returnPath == nil && p.header.Has("Return-Path") {
		// The server that delivered the message put its own on top.
		v := p.field("Return-Path")
		returnPath = &v
	}
	// An out-of-office reply has an empty return path too, so that nothing
	// answers it (Fastmail's does). Called a bounce, it would tell an operator
	// that the agent's mail isn't arriving, so what its headers say goes first.
	if returnPath != nil && strings.Trim(*returnPath, "<> \t") == "" && automatic(p) == "" {
		return "its return path is empty, as a bounce's is"
	}
	return ""
}

// automatic says why a message is a system's, "" when nothing in it says so.
func automatic(p parsed) string {
	word := func(name string) string {
		v, _, _ := strings.Cut(strings.ToLower(p.field(name)), ";")
		v, _, _ = strings.Cut(v, " ")
		return strings.TrimSpace(v)
	}
	if v := word("Auto-Submitted"); p.header.Has("Auto-Submitted") && v != "no" {
		return "its Auto-Submitted header says " + quote(v)
	}
	switch v := word("Precedence"); v {
	case "bulk", "junk", "auto_reply", "auto-reply":
		return "its Precedence header says " + quote(v)
	}
	// Exchange's way of asking for no automatic answer, which the daemon's
	// would be.
	if v := word("X-Auto-Response-Suppress"); v != "" && v != "none" {
		return "its X-Auto-Response-Suppress header asks for no automatic answer"
	}
	for _, name := range []string{"X-Autoreply", "X-Autorespond", "X-Autoresponse"} {
		if v := word(name); p.header.Has(name) && v != "no" {
			return "it has an " + name + " header"
		}
	}
	return ""
}

// list says why a message came through a mailing list, "" when it didn't.
func list(p parsed) string {
	for _, name := range []string{"List-Id", "List-Post", "List-Unsubscribe"} {
		if p.header.Has(name) {
			return "it came through a mailing list (it has a " + name + " header)"
		}
	}
	if strings.EqualFold(p.field("Precedence"), "list") {
		return `it came through a mailing list (its Precedence header says "list")`
	}
	return ""
}

func quote(s string) string { return `"` + s + `"` }

// marks are what a message is known by should it be sent again: its Message-ID,
// and each signature made by its sender's organisation. Someone who has a
// signed message can send it again under another ID when the signature leaves
// that out, but can't make another signature.
func (p parsed) marks() []string {
	var out []string
	if p.messageID != "" {
		out = append(out, "id:"+p.messageID)
	}
	for f := p.header.FieldsByKey("Dkim-Signature"); f.Next() && len(out) <= maxSignatures; {
		tags := map[string]string{}
		for _, t := range strings.Split(f.Value(), ";") {
			if k, v, ok := strings.Cut(t, "="); ok {
				tags[strings.TrimSpace(k)] = strings.Join(strings.Fields(v), "")
			}
		}
		if b, err := base64.StdEncoding.DecodeString(tags["b"]); err == nil && len(b) > 0 && aligned(asciiDomain(tags["d"]), domainOf(p.from.Address)) {
			out = append(out, "signature:"+string(b))
		}
	}
	return out
}
