package extension_test

import (
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
)

func TestValidPerson(t *testing.T) {
	for person, want := range map[string]bool{
		"github:octocat": true, "slack:U0123ABCD": true, "email:ana.lima+x@example.com": true, "operator:corp:Ab/c=": true, "linear:3f-9": true,
		"": false, "octocat": false, ":octocat": false, "github:": false, "github: octocat": false, "github:octocat ": false,
		"GitHub:octocat": false, "github:octo\ncat": false, "github:octo\x00cat": false, "github:\xff": false,
		"github:" + strings.Repeat("a", extension.MaxPerson-7): true, "github:" + strings.Repeat("a", extension.MaxPerson-6): false,
	} {
		if got := extension.ValidPerson(person); got != want {
			t.Errorf("ValidPerson(%.40q) = %v", person, got)
		}
	}
	if got := extension.Person("github", ""); got != "" {
		t.Errorf("somebody with no ID is %q", got)
	}
}

// An extension says who asked only of its own people, or of whoever the host
// itself says did what the Event tells of.
func TestMayVouchFor(t *testing.T) {
	for _, c := range []struct {
		name, actor, person string
		want                bool
	}{
		{"slack", "", "slack:U1", true},
		{"slack", "", "github:alice", false},
		{"slack", "", "slackish:U1", false},
		{"github", "slack:U1", "slack:U1", true},
		{"github", "operator:alice", "operator:alice", true},
		{"github", "operator:alice", "operator:bob", false},
		{"operator", "", "operator:alice", false},
		{"", "", ":alice", false},
		{"slack", "", "slack:", false},
	} {
		if got := extension.MayVouchFor(c.name, c.actor, c.person); got != c.want {
			t.Errorf("%q, of an event by %q, names %q: %v", c.name, c.actor, c.person, got)
		}
	}
}
