package slack

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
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
		{"https://slack.com/api", "https://files-origin.slack.com/files-pri/T1-F1/shot.png", true},
		{"https://slack.com/api", "http://files.slack.com/files-pri/T1-F1/shot.png", false},
		{"https://slack.com/api", "https://slack-files.com/files-pri/T1-F1/shot.png", false},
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

type roundTrip func(*http.Request) *http.Response

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r), nil }

// Slack sends some downloads on from its file host: to its origin host, which
// wants the token again, or to a signed URL, which is given none. A redirect
// to sign in, or to anywhere else, is a refusal, and is never requested.
func TestDownloadFollowsSlacksFileHosts(t *testing.T) {
	const (
		start  = "https://files.slack.com/files-pri/T1-F1/a.log"
		origin = "https://files-origin.slack.com/files-pri/T1-F1/a.log"
		signed = "https://slack-files.com/files-pri-safe/T1-F1/a.log?c=signature"
		signIn = "https://team.slack.com/?redir=%2Ffiles-pri%2FT1-F1%2Fa.log"
		token  = "Bearer xoxb-test"
	)
	for _, tc := range []struct {
		name string
		// hops are the redirects Slack answers with, before the file.
		hops []string
		// auth is the Authorization each request made carries.
		auth    []string
		refused bool
	}{
		{"served at once", nil, []string{token}, false},
		{"by the origin host", []string{origin}, []string{token, token}, false},
		{"by a signed URL", []string{signed}, []string{token, ""}, false},
		{"by a signed URL from the origin host", []string{origin, signed}, []string{token, token, ""}, false},
		{"sign in", []string{signIn}, []string{token}, true},
		{"sign in, from the origin host", []string{origin, signIn}, []string{token, token}, true},
		{"sign in on the API's host", []string{"https://slack.com/signin"}, []string{token}, true},
		{"another host", []string{"https://files.example.com/a.log"}, []string{token}, true},
		{"a host under Slack's file host", []string{"https://cdn.files.slack.com/a.log"}, []string{token}, true},
		{"the origin host in the clear", []string{"http://files-origin.slack.com/a.log"}, []string{token}, true},
		{"a signed URL in the clear", []string{"http://slack-files.com/a.log?c=signature"}, []string{token}, true},
		{"in a loop", []string{origin, start, origin, start, origin, start}, []string{token, token, token, token, token}, true},
	} {
		var auth []string
		c := fileClient(t, "https://slack.com/api")
		c.http = &http.Client{Transport: roundTrip(func(r *http.Request) *http.Response {
			n := len(auth)
			auth = append(auth, r.Header.Get("Authorization"))
			res := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/plain"}}, Body: io.NopCloser(strings.NewReader("a line")), Request: r}
			if n < len(tc.hops) {
				res.StatusCode, res.Body = http.StatusFound, http.NoBody
				res.Header = http.Header{"Location": {tc.hops[n]}, "Content-Type": {"text/html; charset=utf-8"}}
			}
			return res
		})}
		body, err := c.Download(context.Background(), SharedFile{File: File{ID: "F1"}, Mimetype: "text/plain", URLPrivate: start})
		if tc.refused != errors.Is(err, errNotTheFile) || !tc.refused && err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
		if err == nil {
			if got, err := io.ReadAll(body); err != nil || string(got) != "a line" {
				t.Errorf("%s: read %q %v", tc.name, got, err)
			}
			body.Close()
		}
		if !slices.Equal(auth, tc.auth) {
			t.Errorf("%s: requests carried %q, not %q", tc.name, auth, tc.auth)
		}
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

// A message with a file keeps the identity earlier versions gave it, or every one
// already accepted would be accepted again after an upgrade (issue #1602). The
// identity here is what the version before that fix gave: don't change it to
// make this pass.
func TestAMessageWithAFileKeepsItsIdentity(t *testing.T) {
	m := Message{User: "UALICE", TS: "1790856000.000100", Text: "Look", Files: []SharedFile{{File: File{ID: "F1", Name: "shot.png"}, Mimetype: "image/png", Mode: "hosted"}}}
	o, err := normalize(Settings{Namespace: "slack/T1", Team: "T1"}, "C1", m, origin{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	const want = "4b55a21a41cd43537732a8e196b279be"
	if o.Version != want {
		t.Fatalf("version %s, want %s", o.Version, want)
	}
}

// A file Slack can't find is said to be so, to an agent handed its message and to
// one that asks for it, and is never offered. The files beside it still are.
func TestAFileSlackCannotFind(t *testing.T) {
	// As conversations.replies gave it in a real workspace (issue #1601).
	var gone SharedFile
	if err := json.Unmarshal([]byte(`{"id":"F0GONE","file_access":"file_not_found","created":0,"timestamp":0,"user":"UALICE","filetype":"pdf"}`), &gone); err != nil {
		t.Fatal(err)
	}
	c := fileClient(t, "https://slack.com/api")
	for _, lacks := range []bool{false, true} {
		if u := new(Tools).whyUnread(c, gone, lacks); u == nil || u.code != "file_not_found" || !strings.Contains(u.why, "Slack no longer has it") || !strings.Contains(u.why, "may have been deleted") {
			t.Errorf("lacks the scope %v: %+v", lacks, u)
		}
	}
	other := SharedFile{File: File{ID: "F2", Name: "b.png"}}
	deleted := SharedFile{File: File{ID: "F3"}, Mode: modeDeleted}
	// A push from a shared channel names no file either, and says how to ask.
	unnamed := SharedFile{File: File{ID: "F4"}, Mode: "file_access", Access: "check_file_info"}
	for _, tc := range []struct {
		name          string
		files         []SharedFile
		asked         bool
		says, saysNot []string
	}{
		{"alone", []SharedFile{gone}, false, []string{"(Files: a file Slack can't find)", "Slack no longer has the file, or the app can't see it: it may have been deleted", "ask for it again"}, []string{OpFile, "no name given", "You see only"}},
		{"beside another", []SharedFile{gone, other}, true, []string{"b.png", `"file_id": "F2"`, "You see only the file's name", "Slack no longer has one of the files"}, []string{"F0GONE"}},
		{"two of them", []SharedFile{gone, deleted}, false, []string{"Slack no longer has 2 of the files", "ask for them again"}, []string{OpFile}},
		{"only unnamed", []SharedFile{unnamed}, true, []string{`"file_id": "F4"`, "a file with no name given"}, []string{"no longer has"}},
	} {
		o, err := normalize(Settings{Namespace: "slack/T1", Team: "T1"}, "C1", Message{User: "UALICE", TS: "1790856000.000100", Text: "Look", Files: tc.files}, origin{}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		asked := false
		text, ok := renderEvent(o.Event, func() string { asked = true; return "" })
		if !ok || asked != tc.asked {
			t.Errorf("%s: rendered %v, asked what the app may read %v", tc.name, ok, asked)
		}
		for _, want := range tc.says {
			if !strings.Contains(text, want) {
				t.Errorf("%s: %q isn't in\n%s", tc.name, want, text)
			}
		}
		for _, not := range tc.saysNot {
			if strings.Contains(text, not) {
				t.Errorf("%s: %q is in\n%s", tc.name, not, text)
			}
		}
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

// An agent is told that the app lacks files:read only while that is so: the
// scope added between two messages, well within the time an answer is kept, has
// the second one's file offered. An app that does lack it isn't asked about for
// every message, nor one Slack can't answer for, and one that has it is asked
// about no more than before.
func TestAFileIsOfferedOnceItsScopeIsAdded(t *testing.T) {
	now, scopes, status, asked := time.Unix(1790856000, 0), "chat:write", http.StatusOK, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked++
		w.Header().Set("X-OAuth-Scopes", scopes)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"ok":true,"team_id":"T1","user_id":"UBOT"}`)
	}))
	defer srv.Close()
	c := fileClient(t, srv.URL)
	c.now = func() time.Time { return now }
	x := New()
	defer x.Stop()
	x.sources["slack/T1"] = &source{client: c}
	data, _ := json.Marshal(MessagePayload{Thread: "1.2", TS: "1.2", User: "UALICE", Text: "This", Files: []File{{ID: "F1", Name: "a.png"}}})
	// message is a message with a file, after a while: whether its file is
	// offered, and how often Slack has been asked in all.
	message := func(name string, after time.Duration, offered bool, calls int) {
		t.Helper()
		now = now.Add(after)
		text, ok := x.Render(context.Background(), domain.Event{Type: TypeMessageHuman, Source: "slack/T1", Data: domain.Payload{Schema: SchemaMessage, Data: data}})
		if !ok || strings.Contains(text, `"file_id": "F1"`) != offered || strings.Contains(text, "lacks the files:read scope") == offered {
			t.Errorf("%s: offered should be %v:\n%s", name, offered, text)
		}
		if asked != calls {
			t.Errorf("%s: Slack was asked %d times, want %d", name, asked, calls)
		}
	}

	message("without the scope", 0, false, 1)
	for range 5 {
		message("a burst without it", time.Second, false, 1)
	}
	message("still without it", time.Minute, false, 2)
	status = http.StatusBadGateway
	message("Slack can't say", time.Minute, false, 3)
	message("so soon after that", 30*time.Second, false, 3)
	status, scopes = http.StatusOK, "chat:write,files:read"
	message("once it is added", time.Minute, true, 4)
	message("with the scope", 9*time.Minute, true, 4)
}
