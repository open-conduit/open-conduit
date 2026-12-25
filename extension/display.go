package extension

import (
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/open-conduit/open-conduit/domain"
)

// Work display and Wait descriptions (issue #123). A source says what a
// Work is (RouteDecision.Display) and what a Wait is for
// (WaitRequest.Description) so operator views can show both without
// reading correlation keys or event types. Core stores the text and never
// interprets it. Text over the limits is refused, never truncated: an
// extension clips its own text with Clip.

// Display and description limits, in bytes.
const (
	MaxDisplayTitle     = 200
	MaxDisplayRef       = 40
	MaxDisplayRequester = 100
	MaxDisplayLinks     = 8
	MaxDisplayLinkLabel = 60
	MaxDisplayURL       = 2048
	MaxWaitDescription  = 200
	MaxWaitProgress     = 120
	MaxLaunchStep       = 80
)

// ValidateDisplay reports why a Work display cannot be stored, or nil. A
// nil display is valid (the Work has none). Every field is one line; a
// display needs a title or a ref; links are labelled http or https URLs.
func ValidateDisplay(d *domain.WorkDisplay) error {
	if d == nil {
		return nil
	}
	if strings.TrimSpace(d.Title) == "" && strings.TrimSpace(d.Ref) == "" {
		return fmt.Errorf("display needs a title or a ref")
	}
	if err := line("display title", d.Title, MaxDisplayTitle, false); err != nil {
		return err
	}
	if err := line("display ref", d.Ref, MaxDisplayRef, false); err != nil {
		return err
	}
	if err := line("display requester", d.Requester, MaxDisplayRequester, false); err != nil {
		return err
	}
	if len(d.Links) > MaxDisplayLinks {
		return fmt.Errorf("display has more than %d links", MaxDisplayLinks)
	}
	for _, l := range d.Links {
		if err := line("display link label", l.Label, MaxDisplayLinkLabel, true); err != nil {
			return err
		}
		if !DisplayURL(l.URL) {
			return fmt.Errorf("display link %q is not an http or https URL", l.URL)
		}
	}
	return nil
}

// DueLayout is how a due time reads in a description ("until 25 Oct 2026
// 09:00 UTC"): core describes a timed Wait nobody described with it.
const DueLayout = "2 Jan 2006 15:04 UTC"

// DueDescription is core's description of a timed Wait nobody described:
// when it ends.
func DueDescription(due time.Time) string { return "until " + due.UTC().Format(DueLayout) }

// OnlyDue reports whether a Wait's description says only when it ends, as
// DueDescription's does, and so nothing of what the Wait is for.
func OnlyDue(description string) bool {
	due, ok := strings.CutPrefix(description, "until ")
	if !ok {
		return false
	}
	_, err := time.Parse(DueLayout, due)
	return err == nil
}

// DisplayURL reports whether s can be a display link's URL: an absolute
// http or https URL within MaxDisplayURL. Producers check links with it.
func DisplayURL(s string) bool { return httpURL(s, MaxDisplayURL) }

// ValidateWaitDescription reports why a Wait description cannot be stored,
// or nil. Empty is valid (the Wait has none).
func ValidateWaitDescription(s string) error {
	return line("wait description", s, MaxWaitDescription, false)
}

// line checks one single-line string: text without newlines or tabs.
func line(what, s string, limit int, required bool) error {
	if err := text(what, s, limit, required); err != nil {
		return err
	}
	if strings.ContainsAny(s, "\n\t") {
		return fmt.Errorf("%s is not one line", what)
	}
	return nil
}

// Clip makes s fit a one-line display field of limit bytes: its first
// non-empty line, trimmed, cut at a rune boundary with an ellipsis when
// longer. Control characters are dropped.
func Clip(s string, limit int) string {
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			s = l
			break
		}
	}
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\t':
			return ' '
		case unicode.IsControl(r) || r == utf8.RuneError:
			return -1
		}
		return r
	}, strings.TrimSpace(s))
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
