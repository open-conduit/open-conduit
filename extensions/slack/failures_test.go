package slack_test

import (
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extensions/slack"
)

func TestFailureRepliesConfig(t *testing.T) {
	base := `{"namespace":"slack/T0TEAM","scope":"support","team":"T0TEAM","channels":["C0SUPPORT"],"failure_replies":`
	for cfg, ok := range map[string]bool{
		`{"enabled":true}`:                                            true,
		`{"enabled":true,"text":"Sorry"}`:                             true,
		`{"enabled":true,"reasons":{"no_credit":"Top up"}}`:           true,
		`{"text":"Sorry"}`:                                            false, // text nobody is sent
		`{"enabled":true,"text":"  "}`:                                false,
		`{"enabled":true,"reasons":{"auth":""}}`:                      false,
		`{"enabled":true,"reasons":{"Bad key!":"x"}}`:                 false,
		`{"enabled":true,"text":"` + strings.Repeat("a", 3001) + `"}`: false,
	} {
		if _, err := slack.ParseExtension([]byte(base+cfg+"}"), nil); (err == nil) != ok {
			t.Errorf("%.80s: %v", cfg, err)
		}
	}
	s, err := slack.ParseExtension([]byte(base+`{"enabled":true,"reasons":{"auth":"New key please"}}}`), nil)
	if err != nil || s.FailureReply("auth") != "New key please" || s.FailureReply("") != slack.DefaultFailureText || s.FailureReply("timeout") != slack.DefaultFailureText {
		t.Fatalf("%+v %v", s, err)
	}
}
