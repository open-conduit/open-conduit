package github

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode"

	"github.com/open-conduit/open-conduit/client"
)

// A page is measured as an agent is shown it: no character is counted as less
// than it takes, or the page would be too long, and none that prints as more,
// or it would hold less than it could.
func TestTextIsMeasuredAsShown(t *testing.T) {
	for r := rune(0); r < 0x3000; r++ {
		b, err := json.Marshal(string(r))
		if err != nil {
			t.Fatal(err)
		}
		takes := len(client.PlainJSON(b)) - len(`""`)
		if n := textSize(string(r)); n < takes || n > takes && unicode.IsPrint(r) {
			t.Errorf("%q is counted as %d bytes and takes %d", r, n, takes)
		}
	}
}

// A page holds as much code full of <, > and & as it does of any other.
func TestMarkupTakesNoMoreOfAPage(t *testing.T) {
	const room = 1000
	markup, plain := strings.Repeat("<&>", room), strings.Repeat("abc", room)
	if n := fitText(markup, room); n != room || n != fitText(plain, room) {
		t.Errorf("%d bytes of markup fit in %d", n, room)
	}
	if m, p := jsonSize(map[string]string{"text": markup}, 2), jsonSize(map[string]string{"text": plain}, 2); m != p {
		t.Errorf("markup takes %d bytes of a reply and other text %d", m, p)
	}
}
