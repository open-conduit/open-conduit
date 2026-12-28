package slack_test

import (
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extensions/slack"
)

func TestProgressConfig(t *testing.T) {
	base := `{"namespace":"` + ns + `","scope":"` + scope + `","team":"` + team + `","channels":["` + chanA + `"]`
	for cfg, ok := range map[string]bool{
		base + `}`:                             true,
		base + `,"progress":{"enabled":true}}`: true,
		base + `,"progress":{"enabled":true,"stop":["slack:` + alice + `","slack:W0ENTERPRISE"]}}`:  true,
		base + `,"progress":{"enabled":true,"after_seconds":0}}`:                                    true,
		base + `,"progress":{"enabled":true,"after_seconds":86400}}`:                                true,
		base + `,"progress":{"enabled":true,"after_seconds":-1}}`:                                   false,
		base + `,"progress":{"enabled":true,"after_seconds":86401}}`:                                false,
		base + `,"progress":{"after_seconds":0}}`:                                                   false, // when to post no message
		base + `,"progress":{"stop":["slack:` + alice + `"]}}`:                                      false, // a Stop button on no message
		base + `,"progress":{"enabled":true,"stop":["` + alice + `"]}}`:                             false, // not slack:<user>
		base + `,"progress":{"enabled":true,"stop":["operator"]}}`:                                  false, // only Slack can vouch for a press
		base + `,"progress":{"enabled":true,"stop":["slack:C0NOTAUSER"]}}`:                          false,
		base + `,"progress":{"enabled":true,"stop":["slack:` + alice + `","slack:` + alice + `"]}}`: false,
		base + `,"progress":{"enabled":true,"titles":{}}}`:                                          true,
		base + `,"progress":{"enabled":true,"titles":{"done":"` + strings.Repeat("済", 150) + `"}}}`: true,
		base + `,"progress":{"enabled":true,"titles":{"done":"` + strings.Repeat("済", 151) + `"}}}`: false,
		base + `,"progress":{"enabled":true,"titles":{"done":""}}}`:                                 false,
		base + `,"progress":{"enabled":true,"titles":{"done":" "}}}`:                                false,
		base + `,"progress":{"enabled":true,"titles":{"done":"All\ndone"}}}`:                        false,
		base + `,"progress":{"enabled":true,"titles":{"Done":"Fertig"}}}`:                           false, // the title, not the state
		base + `,"progress":{"titles":{"done":"Fertig"}}}`:                                          false, // words for no message
	} {
		if _, err := slack.ParseExtension([]byte(cfg), nil); (err == nil) != ok {
			t.Errorf("%s: err %v, want ok %v", cfg, err, ok)
		}
	}
	s, err := slack.ParseExtension([]byte(base+`,"progress":{"enabled":true,"stop":["slack:`+bob+`","slack:`+alice+`"]}}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !s.Progress || !s.MayStop(alice) || !s.MayStop(bob) || s.MayStop("UCAROL") || s.MayStop("") {
		t.Fatalf("settings: %+v", s)
	}
	if s.ProgressAfter != time.Minute || settings(t, `,"progress":{"enabled":true,"after_seconds":0}`).ProgressAfter != 0 || settings(t, `,"progress":{"enabled":true,"after_seconds":90}`).ProgressAfter != 90*time.Second {
		t.Fatalf("when a run gets its message: %v unset", s.ProgressAfter)
	}
	if s := settings(t, `,"progress":{"enabled":true,"titles":{"done":"Fertig"}}`); len(s.ProgressTitles) != 1 || s.ProgressTitles["done"] != "Fertig" {
		t.Fatalf("titles: %v", s.ProgressTitles)
	}
	if off := settings(t, ""); off.Progress || off.MayStop(alice) {
		t.Fatal("progress on without the setting")
	}
}

func TestChildRequestsConfig(t *testing.T) {
	if s := settings(t, `,"child_requests":true`); !s.ChildRequests {
		t.Fatal("child_requests not read")
	}
	if s := settings(t, ""); s.ChildRequests {
		t.Fatal("child_requests on by default")
	}
}
