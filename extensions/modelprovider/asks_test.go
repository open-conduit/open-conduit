package modelprovider_test

import (
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extensions/modelprovider"
)

func TestAsksResolve(t *testing.T) {
	m, err := modelprovider.Asks{"review": "", "blocked": "a decision"}.Resolve()
	if err != nil || m["help"] != "an answer" || m["review"] != "" || m["blocked"] != "a decision" || m["done"] != "" {
		t.Fatalf("%v %v", m, err)
	}
	if modelprovider.DefaultAsks["review"] != "a review" || modelprovider.DefaultAsks["blocked"] != "" {
		t.Fatalf("a binding changed the defaults: %v", modelprovider.DefaultAsks)
	}
	for _, bad := range []modelprovider.Asks{{"Not a status": "x"}, {"help": "two\nlines"}, {"help": " "}, {"help": strings.Repeat("x", 81)}} {
		if _, err := bad.Resolve(); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}
