package extension

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/open-conduit/open-conduit/domain"
)

// Event descriptions. An operator view shows a Work's history as what
// people said and what happened, not as Event types and payloads. The
// extension that owns an Event's family says what that is; core carries the
// words and never interprets them, and an Event nobody describes is shown by
// its type. A description is asked for when a view is read and never
// stored, so it can change with the extension.

// Description limits, in bytes. A description over them is not shown: an
// extension clips its own text (Clip, ClipText).
const (
	MaxEventSummary = 200
	MaxEventAuthor  = 100
	MaxEventText    = 16384
	MaxEventLinks   = 8
	// MaxDescribeEvents is the most Events one DescribeEvents call names.
	MaxDescribeEvents = 100
)

// EventSpeaker is whose doing an Event is, from the Work's point of view.
type EventSpeaker string

const (
	// SpeakerNone is an Event nobody in particular caused (checks that
	// passed, a timer), or whose cause isn't worth naming.
	SpeakerNone EventSpeaker = ""
	// SpeakerPerson is a person.
	SpeakerPerson EventSpeaker = "person"
	// SpeakerWork is the Work itself: its own executor's message, or a
	// thing it made.
	SpeakerWork EventSpeaker = "work"
	// SpeakerOther is another participant, such as another Work's executor
	// or a bot.
	SpeakerOther EventSpeaker = "other"
)

// EventDescription is what one Event says to a person reading a Work's
// history. Summary is what happened in a few words that stand alone or, with
// a Speaker, that follow who did it ("replied in the thread", "opened PR
// #12"). Author names who, when known. By is for a person the host itself
// checked, and is the Actor of the Event behind what they did (kind:id): the
// host knows what they are called, and shows that in place of Author. Text is what they wrote, as Markdown,
// and is untrusted. Links are where it is, or what was made.
type EventDescription struct {
	Speaker EventSpeaker
	Author  string
	By      string
	Summary string
	Text    string
	Links   []domain.Link
	// Item is what the Event says of an item that Work can own or open, nil
	// when it says nothing of how one stands.
	Item *ItemNews
}

// MaxItemWord bounds ItemNews.Word, in bytes.
const MaxItemWord = 40

// ItemNews is how an Event leaves an item, for a view that shows the item
// itself and not the Event.
type ItemNews struct {
	// Key is any key of the item (Opened.Keys).
	Key domain.CorrelationKey
	// Word is what happened to it, as it reads after its name: "merged",
	// "closed", "approved". Empty when it only stands open.
	Word string
	// Over says nothing more is to be done with it.
	Over bool
}

// EventDescriber describes Events of an extension's own families as part of
// a Work's history. It answers by Event ID and leaves out an Event it has
// nothing to say about, which is then shown by its type. work is the Work
// whose history it is, so its own messages can be told from another's. It
// must not write state, and is called when a view is read.
type EventDescriber interface {
	DescribeEvents(ctx context.Context, work domain.Work, events []domain.Event) (map[domain.ID]EventDescription, error)
}

// Validate reports why the description cannot be shown, or nil.
func (d EventDescription) Validate() error {
	switch d.Speaker {
	case SpeakerNone, SpeakerPerson, SpeakerWork, SpeakerOther:
	default:
		return fmt.Errorf("event speaker %q is not person, work or other", d.Speaker)
	}
	if err := line("event summary", d.Summary, MaxEventSummary, true); err != nil {
		return err
	}
	if err := line("event author", d.Author, MaxEventAuthor, false); err != nil {
		return err
	}
	if err := line("event by", d.By, MaxPerson, false); err != nil {
		return err
	}
	if err := text("event text", d.Text, MaxEventText, false); err != nil {
		return err
	}
	if d.Item != nil {
		if d.Item.Key.Source == "" || d.Item.Key.ExternalID == "" {
			return fmt.Errorf("event item has no key")
		}
		if err := line("event item word", d.Item.Word, MaxItemWord, false); err != nil {
			return err
		}
	}
	if len(d.Links) > MaxEventLinks {
		return fmt.Errorf("event has more than %d links", MaxEventLinks)
	}
	for _, l := range d.Links {
		if err := line("event link label", l.Label, MaxDisplayLinkLabel, true); err != nil {
			return err
		}
		if !DisplayURL(l.URL) {
			return fmt.Errorf("event link %q is not an http or https URL", l.URL)
		}
	}
	return nil
}

// ClipText makes s fit a text field of limit bytes, keeping its lines: control
// characters but newline and tab are dropped, and longer text is cut at a rune
// boundary with an ellipsis.
func ClipText(s string, limit int) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < 0x20 && r != '\n' && r != '\t' || r == 0x7f || r == utf8.RuneError {
			return -1
		}
		return r
	}, s))
	if len(s) <= limit {
		return s
	}
	const ellipsis = "…"
	cut := limit - len(ellipsis)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	if cut <= 0 {
		return ""
	}
	return strings.TrimSpace(s[:cut]) + ellipsis
}
