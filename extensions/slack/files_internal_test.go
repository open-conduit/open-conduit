package slack

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
)

func fileClient(t *testing.T, api string) *Client {
	t.Helper()
	c, err := NewClient(ConnectionConfig{APIURL: api}, func(context.Context, string) (string, error) { return "xoxb-test", nil }, ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// The bot token goes to Slack's own file host and to where the Web API is
// called, and nowhere a file's URL happens to name.
func TestOnlySlackIsAskedForFiles(t *testing.T) {
	for _, c := range []struct {
		api, file string
		want      bool
	}{
		{"https://slack.com/api", "https://files.slack.com/files-pri/T1-F1/shot.png", true},
		{"https://slack-gov.com/api", "https://files.slack-gov.com/files-pri/T1-F1/shot.png", true},
		{"http://127.0.0.1:8080/api", "http://127.0.0.1:8080/files-pri/F1", true},
		{"https://slack.com/api", "http://files.slack.com/files-pri/T1-F1/shot.png", false},
		{"https://slack.com/api", "https://files.slack.com.example.com/shot.png", false},
		{"https://slack.com/api", "https://files.slack.com@example.com/shot.png", false},
		{"https://slack.com/api", "https://user@files.slack.com/shot.png", false},
		{"https://slack.com/api", "https://evil-slack.com/shot.png", false},
		{"https://slack.com/api", "https://docs.example.com/shot.png", false},
		{"http://127.0.0.1:8080/api", "http://127.0.0.1:9090/files-pri/F1", false},
		{"https://slack.com/api", "/files-pri/F1", false},
	} {
		u, err := url.Parse(c.file)
		if err != nil {
			t.Fatal(err)
		}
		if got := fileClient(t, c.api).servesFiles(u); got != c.want {
			t.Errorf("%s with api_url %s: %v", c.file, c.api, got)
		}
	}
}

// A download that is sent elsewhere doesn't follow, and one answered with a
// web page isn't taken for the image it stands in for.
func TestDownloadTakesOnlyTheFile(t *testing.T) {
	asked := 0
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { asked++ }))
	defer elsewhere.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer xoxb-test" {
			t.Errorf("%s was asked for without the token", r.URL.Path)
		}
		switch r.URL.Path {
		case "/away":
			http.Redirect(w, r, elsewhere.URL+"/signin", http.StatusFound)
		case "/moved":
			http.Redirect(w, r, "/page", http.StatusFound)
		case "/page":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, "<html>Sign in</html>")
		case "/gone":
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := fileClient(t, srv.URL+"/api")
	get := func(path, mimetype string) (string, error) {
		body, err := c.Download(context.Background(), SharedFile{File: File{ID: "F1"}, Mimetype: mimetype, URLPrivate: srv.URL + path})
		if err != nil {
			return "", err
		}
		defer body.Close()
		b, err := io.ReadAll(body)
		return string(b), err
	}
	for _, path := range []string{"/away", "/page", "/moved"} {
		if got, err := get(path, "image/png"); !errors.Is(err, errNotTheFile) {
			t.Errorf("%s: %q %v", path, got, err)
		}
	}
	// A file that is a page is one, and a redirect within the host is
	// followed.
	if got, err := get("/moved", "text/html"); err != nil || !strings.Contains(got, "Sign in") {
		t.Errorf("a page: %q %v", got, err)
	}
	var status *StatusError
	if _, err := get("/gone", "image/png"); !errors.As(err, &status) || status.Status != http.StatusNotFound {
		t.Errorf("a file that is gone: %v", err)
	}
	if asked != 0 {
		t.Errorf("another host was asked %d times", asked)
	}
}

// What Slack says of a file beyond its ID and name isn't part of its message's
// Event: a push may leave it out where a scan has it, and an Event from before
// slack.file is the same observation as one after.
func TestAFilesDetailsAreNotInItsEvent(t *testing.T) {
	s := Settings{Namespace: "slack/T1", Team: "T1"}
	m := Message{User: "UALICE", TS: "1790856000.000100", Text: "Look", Files: []SharedFile{{File: File{ID: "F1", Name: "shot.png"}}}}
	bare, err := normalize(s, "C1", m, origin{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	m.Files = []SharedFile{{File: File{ID: "F1", Name: "shot.png"}, Mimetype: "image/png", Size: 12, Mode: "hosted", URLPrivate: "https://files.slack.com/F1", URLPrivateDownload: "https://files.slack.com/F1?d"}}
	full, err := normalize(s, "C1", m, origin{}, time.Now())
	if err != nil || full.Version != bare.Version || string(full.Event.Data.Data) != string(bare.Event.Data.Data) {
		t.Fatalf("%v\n%s\n%s", err, bare.Event.Data.Data, full.Event.Data.Data)
	}
	if !strings.Contains(string(full.Event.Data.Data), `"files":[{"id":"F1","name":"shot.png"}]`) {
		t.Fatalf("payload: %s", full.Event.Data.Data)
	}
}

// A message handed to an agent says that its files can't be read, and why,
// once Slack says the app lacks the scope; and gives their calls otherwise,
// also when Slack can't say.
func TestRenderSaysWhenNoFileCanBeRead(t *testing.T) {
	data, _ := json.Marshal(MessagePayload{Thread: "1.2", TS: "1.2", User: "UALICE", Text: "These", Files: []File{{ID: "F1", Name: "a.png"}, {ID: "F2"}}})
	for _, tc := range []struct {
		name, scopes  string
		status        int
		says, saysNot []string
	}{
		{"granted", "chat:write,files:read", http.StatusOK, []string{`"file_id": "F1"`, `"file_id": "F2"`, "a file with no name given"}, []string{"can't read more"}},
		{"not granted", "chat:write", http.StatusOK, []string{"can't read more: the Slack app lacks the files:read scope", "Ask what they show"}, []string{OpFile}},
		{"not reported", "", http.StatusOK, []string{`"file_id": "F1"`}, []string{"can't read more"}},
		{"no answer", "", http.StatusBadGateway, []string{`"file_id": "F1"`}, []string{"can't read more"}},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if tc.scopes != "" {
				w.Header().Set("X-OAuth-Scopes", tc.scopes)
			}
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, `{"ok":true,"team_id":"T1","user_id":"UBOT"}`)
		}))
		x := New()
		x.sources["slack/T1"] = &source{client: fileClient(t, srv.URL)}
		text, ok := x.Render(context.Background(), domain.Event{Type: TypeMessageHuman, Source: "slack/T1", Data: domain.Payload{Schema: SchemaMessage, Data: data}})
		for _, want := range tc.says {
			if !ok || !strings.Contains(text, want) {
				t.Errorf("%s: %q isn't in\n%s", tc.name, want, text)
			}
		}
		for _, not := range tc.saysNot {
			if strings.Contains(text, not) {
				t.Errorf("%s: %q is in\n%s", tc.name, not, text)
			}
		}
		srv.Close()
		x.Stop()
	}
}
