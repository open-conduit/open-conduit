package extension_test

import (
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

func TestEventDescriptionValidate(t *testing.T) {
	good := extension.EventDescription{Speaker: extension.SpeakerPerson, Author: "Ada", Summary: "asked in Slack", Text: "One line.\n\nAnother.", Links: []domain.Link{{Label: "Message", URL: "https://example.com/m"}}}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*extension.EventDescription){
		"no summary":      func(d *extension.EventDescription) { d.Summary = " " },
		"two-line":        func(d *extension.EventDescription) { d.Summary = "a\nb" },
		"unknown speaker": func(d *extension.EventDescription) { d.Speaker = "robot" },
		"long text":       func(d *extension.EventDescription) { d.Text = strings.Repeat("x", extension.MaxEventText+1) },
		"script link": func(d *extension.EventDescription) {
			d.Links = []domain.Link{{Label: "x", URL: "javascript:alert(1)"}}
		},
		"control character": func(d *extension.EventDescription) { d.Text = "a\x1b[31m" },
	} {
		d := good
		change(&d)
		if d.Validate() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestClipTextKeepsLinesAndRunes(t *testing.T) {
	if got := extension.ClipText(" a\r\n\r\nb\x00 ", 100); got != "a\n\nb" {
		t.Errorf("got %q", got)
	}
	if got := extension.ClipText("ééééé", 8); got != "éé…" {
		t.Errorf("got %q", got)
	}
}
