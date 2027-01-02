package github

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
)

// The entry's settings are its repository and policy, with defaults, and
// never the webhook secret's name.
func TestExtensionSettings(t *testing.T) {
	got := ExtensionSettings(json.RawMessage(`{"namespace":"github/o/r","scope":"eng","repo":"o/r","webhook_secret":"hook","base_branch":"dev"}`))
	want := []extension.Setting{{Name: "repo", Value: "o/r"}, {Name: "track_issues", Value: true}, {Name: "base_branch", Value: "dev"}, {Name: "manage_webhook", Value: false}, {Name: "track_pull_requests", Value: false}, {Name: "acknowledge_issues", Value: false}, {Name: "admit_authors", Value: "OWNER, MEMBER, COLLABORATOR"}, {Name: "admit_forks", Value: false}, {Name: "closed_horizon_hours", Value: 1}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("settings: %+v", got)
	}
	got = ExtensionSettings(json.RawMessage(`{"namespace":"github/o/r","scope":"eng","repo":"o/r","workflows":["release.yml","release.yml","ci.yaml"]}`))
	if last := got[len(got)-1]; last != (extension.Setting{Name: "workflows", Value: "release.yml, ci.yaml"}) {
		t.Fatalf("workflows setting: %+v", last)
	}
	for _, bad := range []string{`"../release.yml"`, `"release"`, `""`, `"a/b.yml"`} {
		if _, err := ParseExtension(json.RawMessage(`{"namespace":"github/o/r","scope":"eng","repo":"o/r","workflows":[`+bad+`]}`), nil); err == nil {
			t.Fatalf("workflows %s accepted", bad)
		}
	}
	got = ExtensionSettings(json.RawMessage(`{"namespace":"github/o/r","scope":"eng","repo":"o/r","read_repos":["o/shared","O/Shared","p/base"]}`))
	if last := got[len(got)-1]; last != (extension.Setting{Name: "read_repos", Value: "o/shared, p/base"}) {
		t.Fatalf("read_repos setting: %+v", last)
	}
	for text, ok := range map[string]bool{"Ask in #web.": true, "": true, "  ": false, strings.Repeat("é", maxFailureText): true, strings.Repeat("é", maxFailureText+1): false} {
		data, _ := json.Marshal(map[string]any{"namespace": "github/o/r", "scope": "eng", "repo": "o/r", "failure_comment": FailureComment{Text: text}})
		if s, err := ParseExtension(data, nil); (err == nil) != ok || ok && s.FailureComment.Text != text {
			t.Fatalf("failure_comment of %d bytes: %+v %v", len(text), s.FailureComment, err)
		}
	}
	for reasons, path := range map[string]string{`{"auth":"The key was refused."}`: "", `{"Not a code":"x"}`: "/failure_comment/reasons/Not a code", `{"auth":" "}`: "/failure_comment/reasons/auth"} {
		_, err := ParseExtension(json.RawMessage(`{"namespace":"github/o/r","scope":"eng","repo":"o/r","failure_comment":{"reasons":`+reasons+`}}`), nil)
		if d := extension.ConfigDiagnostics(err); (path == "") != (err == nil) || path != "" && (len(d) != 1 || d[0].Path != path) {
			t.Fatalf("reasons %s: %+v %v", reasons, d, err)
		}
	}
	if ExtensionSettings(json.RawMessage(`{"repo":1}`)) != nil {
		t.Fatal("settings of a rejected config")
	}
}
