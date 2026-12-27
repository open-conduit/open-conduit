package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/internal/cli/upgrade"
)

type fakeUpdates struct {
	latest   upgrade.Release
	homebrew bool
	asked    int
}

func (f *fakeUpdates) Cached() (upgrade.Release, bool) { return f.latest, f.latest.Version != "" }
func (f *fakeUpdates) Latest(context.Context) (upgrade.Release, error) {
	f.asked++
	return f.latest, nil
}
func (f *fakeUpdates) Homebrew() bool { return f.homebrew }

type fakeService struct {
	running   bool
	restarted chan struct{}
}

func (f *fakeService) Running() bool { return f.running }
func (f *fakeService) Restart() error {
	close(f.restarted)
	return nil
}

func updateSetup(t *testing.T, u *fakeUpdates, svc *fakeService) (*fake, *Server, http.Handler) {
	t.Helper()
	f := newFake()
	o := Options{Addr: addr, NewKey: func() string { return "k" }, Now: func() time.Time { return time.Date(2026, 10, 28, 3, 0, 0, 0, time.UTC) }, Updates: u}
	if svc != nil {
		o.Service = svc
	}
	s, err := New(f, o)
	if err != nil {
		t.Fatal(err)
	}
	return f, s, s.Handler(addr)
}

func TestStatusLineOffersANewerRelease(t *testing.T) {
	u := &fakeUpdates{latest: upgrade.Release{Version: "1.0.0", URL: "https://example.test/v1.0.0"}}
	f, s, h := updateSetup(t, u, nil)
	if body := do(h, "GET", "/", nil, s).Body.String(); !strings.Contains(body, `href="/update">v1.0.0 available`) {
		t.Fatal("no notice for a newer release")
	}
	f.health = &client.Health{State: "ready", Version: "1.0.0"}
	if body := do(h, "GET", "/", nil, s).Body.String(); strings.Contains(body, "available</a>") {
		t.Fatal("notice while up to date")
	}
	f.health = &client.Health{State: "ready", Version: "dev"}
	if body := do(h, "GET", "/", nil, s).Body.String(); strings.Contains(body, "available</a>") {
		t.Fatal("notice on a dev build")
	}
	_, s2, h2 := setup(t)
	if body := do(h2, "GET", "/", nil, s2).Body.String(); strings.Contains(body, "available</a>") {
		t.Fatal("notice without an updater")
	}
}

func TestUpdatePageInstallsAndRestarts(t *testing.T) {
	u := &fakeUpdates{latest: upgrade.Release{Version: "1.0.0", URL: "https://example.test/v1.0.0"}}
	svc := &fakeService{running: true, restarted: make(chan struct{})}
	f, s, h := updateSetup(t, u, svc)
	body := do(h, "GET", "/update", nil, s).Body.String()
	for _, want := range []string{"1.0.0 is out", "0.9.0", `name="version" value="1.0.0"`, "Update to 1.0.0", "restarts on the new version", "https://example.test/v1.0.0"} {
		if !strings.Contains(body, want) {
			t.Fatalf("update page lacks %q", want)
		}
	}
	if w := do(h, "POST", "/update", url.Values{"version": {"1.0.0"}}, s); w.Code != http.StatusForbidden || len(f.installed) != 0 {
		t.Fatalf("without CSRF: %d %v", w.Code, f.installed)
	}
	// The daemon installs it, as the view's own credential here.
	w := do(h, "POST", "/update", url.Values{"csrf": {s.csrf}, "version": {"1.0.0"}}, s)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/update?restarting=1.0.0" || !slices.Equal(f.installed, []string{"1.0.0 as "}) {
		t.Fatalf("update: %d %s %v", w.Code, w.Header().Get("Location"), f.installed)
	}
	select {
	case <-svc.restarted:
	case <-time.After(10 * time.Second):
		t.Fatal("service not restarted")
	}
	body = do(h, "GET", "/update?restarting=1.0.0", nil, s).Body.String()
	if !strings.Contains(body, "Restarting on 1.0.0") || !strings.Contains(body, `http-equiv="refresh"`) {
		t.Fatal("restarting page")
	}
}

// The daemon decides who may install a release: a refusal (no admin role,
// or a stale page) is shown, and nothing restarts.
func TestUpdateShowsTheDaemonsRefusal(t *testing.T) {
	u := &fakeUpdates{latest: upgrade.Release{Version: "1.0.0"}}
	svc := &fakeService{running: true, restarted: make(chan struct{})}
	f, s, h := updateSetup(t, u, svc)
	f.installErr = &client.Error{Status: 403, Code: "forbidden_role", Message: "operator olly has role operate; this needs admin"}
	w := do(h, "POST", "/update", url.Values{"csrf": {s.csrf}, "version": {"1.0.0"}}, s)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/update" || !strings.Contains(w.Header().Get("Set-Cookie"), "this+needs+admin") {
		t.Fatalf("refused update: %d %s %s", w.Code, w.Header().Get("Location"), w.Header().Get("Set-Cookie"))
	}
	select {
	case <-svc.restarted:
		t.Fatal("restarted after a refused install")
	default:
	}
}

// Behind a sign-in proxy, the install is asked for as the person signed
// in, so the daemon checks their role, never the view's.
func TestUpdateActsForTheSignedInPerson(t *testing.T) {
	f := newFake()
	s, err := New(f, Options{Addr: addr, NewKey: func() string { return "k" }, SubjectHeader: "X-Forwarded-Access-Token", Updates: &fakeUpdates{latest: upgrade.Release{Version: "1.0.0"}}, Now: func() time.Time { return time.Date(2026, 10, 28, 3, 0, 0, 0, time.UTC) }})
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler(addr)
	cookie, csrf := proxyBrowser(t, s, h, "tok-alice")
	w := proxyPost(h, "/update", "X-Forwarded-Access-Token", "tok-alice", cookie, url.Values{"csrf": {csrf}, "version": {"1.0.0"}})
	if w.Code != http.StatusSeeOther || !slices.Equal(f.installed, []string{"1.0.0 as tok-alice"}) {
		t.Fatalf("update as alice: %d %v", w.Code, f.installed)
	}
}

// With updates off, for a binary managed some other way, there is no
// update page, nothing to post to and no notice.
func TestUpdatesOff(t *testing.T) {
	f, s, h := setup(t)
	for _, method := range []string{"GET", "POST"} {
		var form url.Values
		if method == "POST" {
			form = url.Values{"csrf": {s.csrf}, "version": {"1.0.0"}}
		}
		if w := do(h, method, "/update", form, s); w.Code != http.StatusNotFound {
			t.Fatalf("%s /update with updates off: %d", method, w.Code)
		}
	}
	if len(f.installed) != 0 {
		t.Fatalf("installed with updates off: %v", f.installed)
	}
	if body := do(h, "GET", "/", nil, s).Body.String(); strings.Contains(body, `href="/update"`) || strings.Contains(body, `action="/update"`) {
		t.Fatal("an update control with updates off")
	}
}

func TestUpdateWithoutAServiceLeavesTheRestart(t *testing.T) {
	u := &fakeUpdates{latest: upgrade.Release{Version: "1.0.0"}}
	_, s, h := updateSetup(t, u, nil)
	if body := do(h, "GET", "/update", nil, s).Body.String(); !strings.Contains(body, "restart <code>open-conduit serve</code> afterwards") {
		t.Fatal("no manual restart note")
	}
	w := do(h, "POST", "/update", url.Values{"csrf": {s.csrf}, "version": {"1.0.0"}}, s)
	if w.Header().Get("Location") != "/update" || !strings.Contains(w.Header().Get("Set-Cookie"), "Restart+open-conduit+serve") {
		t.Fatalf("no-service update: %s %s", w.Header().Get("Location"), w.Header().Get("Set-Cookie"))
	}
}

func TestUpdatePageLeavesHomebrewToBrew(t *testing.T) {
	u := &fakeUpdates{latest: upgrade.Release{Version: "1.0.0"}, homebrew: true}
	_, s, h := updateSetup(t, u, nil)
	body := do(h, "GET", "/update", nil, s).Body.String()
	if !strings.Contains(body, upgrade.BrewCommand) || strings.Contains(body, `action="/update"`) {
		t.Fatal("homebrew page")
	}
}

// A release whose first start takes a while says so before it is installed and
// while it restarts, when the view can't answer.
func TestUpdatePageWarnsOfASlowFirstStart(t *testing.T) {
	u := &fakeUpdates{latest: upgrade.Release{Version: "1.0.0"}}
	_, s, h := updateSetup(t, u, nil)
	said := "Its first start takes a backup."
	s.opts.FirstStart = func(_ context.Context, r upgrade.Release) string {
		if r.Version != "1.0.0" {
			t.Errorf("asked about %q", r.Version)
		}
		return said
	}
	for _, path := range []string{"/update", "/update?restarting=1.0.0"} {
		if body := do(h, "GET", path, nil, s).Body.String(); !strings.Contains(body, said) {
			t.Fatalf("%s doesn't warn", path)
		}
	}
	said = ""
	if body := do(h, "GET", "/update?restarting=1.0.0", nil, s).Body.String(); strings.Contains(body, "first start") {
		t.Fatal("warned of an ordinary start")
	}
}

// status asks for the update under way, as the open update page does.
func status(t *testing.T, h http.Handler, s *Server) updateStatus {
	t.Helper()
	return readStatus(t, do(h, "GET", "/update?format=json", nil, s))
}

func readStatus(t *testing.T, w *httptest.ResponseRecorder) updateStatus {
	t.Helper()
	var st updateStatus
	if err := json.Unmarshal(w.Body.Bytes(), &st); w.Code != http.StatusOK || err != nil {
		t.Fatalf("status: %d %q", w.Code, w.Body)
	}
	return st
}

// The page's script stays on the page: the update is answered with what
// happens next, never with a page to load from a server about to stop.
func TestUpdateTellsTheOpenPageWhereItIs(t *testing.T) {
	u := &fakeUpdates{latest: upgrade.Release{Version: "1.0.0"}}
	svc := &fakeService{running: true, restarted: make(chan struct{})}
	f, s, h := updateSetup(t, u, svc)
	if st := status(t, h, s); st != (updateStatus{Running: "0.9.0"}) {
		t.Fatalf("before: %+v", st)
	}
	f.installing = func(context.Context) {
		if st := status(t, h, s); st != (updateStatus{Running: "0.9.0", State: "installing"}) {
			t.Errorf("installing: %+v", st)
		}
	}
	w := do(h, "POST", "/update?format=json", url.Values{"csrf": {s.csrf}, "version": {"1.0.0"}}, s)
	if st := readStatus(t, w); st.State != "restarting" || w.Header().Get("Content-Length") == "" {
		t.Fatalf("answer: %+v %v", st, w.Header())
	}
	<-svc.restarted
	if st := status(t, h, s); st != (updateStatus{Running: "0.9.0", State: "restarting"}) {
		t.Fatalf("restarting: %+v", st)
	}
	f.healthErr = errors.New("no daemon")
	if st := status(t, h, s); st != (updateStatus{State: "restarting"}) {
		t.Fatalf("while the daemon is down: %+v", st)
	}
	f.health, f.healthErr = &client.Health{State: "ready", Version: "1.0.0"}, nil
	if st := status(t, h, s); st != (updateStatus{Running: "1.0.0"}) {
		t.Fatalf("after: %+v", st)
	}
	if u.asked != 0 {
		t.Fatalf("waiting asked GitHub for the latest release %d times", u.asked)
	}
}

// An update that restarts nothing is over at once, and the page the script
// loads then says what it came to.
func TestUpdateThatRestartsNothingEndsTheWait(t *testing.T) {
	u := &fakeUpdates{latest: upgrade.Release{Version: "1.0.0"}}
	f, s, h := updateSetup(t, u, nil)
	form := func() url.Values { return url.Values{"csrf": {s.csrf}, "version": {"1.0.0"}} }
	w := do(h, "POST", "/update?format=json", form(), s)
	if st := readStatus(t, w); st.State != "" || !strings.Contains(w.Header().Get("Set-Cookie"), "Restart+open-conduit+serve") {
		t.Fatalf("no service: %+v %v", st, w.Header())
	}
	f.installErr = errors.New("bad signature")
	w = do(h, "POST", "/update?format=json", form(), s)
	if st := readStatus(t, w); st.State != "" || !strings.Contains(w.Header().Get("Set-Cookie"), "bad+signature") {
		t.Fatalf("failed: %+v %v", st, w.Header())
	}
}

// abandoned posts an update whose request ends while the daemon installs,
// as one does when a reverse proxy gives up on it.
func abandoned(t *testing.T, f *fake, s *Server, h http.Handler) {
	t.Helper()
	ctx, giveUp := context.WithCancel(context.Background())
	f.installing = func(install context.Context) {
		giveUp()
		if install.Err() != nil {
			t.Error("the install stopped with its request")
		}
	}
	h2 := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r.WithContext(ctx)) })
	do(h2, "POST", "/update?format=json", url.Values{"csrf": {s.csrf}, "version": {"1.0.0"}}, s)
}

func TestUpdateOutlivesTheProxysPatience(t *testing.T) {
	u := &fakeUpdates{latest: upgrade.Release{Version: "1.0.0"}}
	svc := &fakeService{running: true, restarted: make(chan struct{})}
	f, s, h := updateSetup(t, u, svc)
	abandoned(t, f, s, h)
	select {
	case <-svc.restarted:
	case <-time.After(10 * time.Second):
		t.Fatal("service not restarted")
	}
	if st := status(t, h, s); st.State != "restarting" {
		t.Fatalf("status: %+v", st)
	}
}

// What an update came to is kept for the next update page, once, when its
// own answer reached nobody.
func TestUpdateKeepsAnAnswerNobodyGot(t *testing.T) {
	for _, c := range []struct {
		name, want string
		err        error
	}{
		{"failed", "Update failed: bad signature", errors.New("bad signature")},
		{"installed", "Installed 1.0.0. Restart open-conduit serve to run it.", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, s, h := updateSetup(t, &fakeUpdates{latest: upgrade.Release{Version: "1.0.0"}}, nil)
			f.installErr = c.err
			abandoned(t, f, s, h)
			if st := status(t, h, s); st.State != "" {
				t.Fatalf("still under way: %+v", st)
			}
			if body := do(h, "GET", "/update", nil, s).Body.String(); !strings.Contains(body, c.want) {
				t.Fatalf("the next page lacks %q", c.want)
			}
			if body := do(h, "GET", "/update", nil, s).Body.String(); strings.Contains(body, c.want) {
				t.Fatal("said twice")
			}
		})
	}
}

// A restart that can't be asked for ends the wait, and the page says so.
func TestUpdateSaysWhenTheRestartFails(t *testing.T) {
	u := &fakeUpdates{latest: upgrade.Release{Version: "1.0.0"}}
	_, s, h := updateSetup(t, u, nil)
	s.mu.Lock()
	s.updating.restarting = "1.0.0"
	s.mu.Unlock()
	s.restartFailed(errors.New("launchctl: no such service"))
	if st := status(t, h, s); st.State != "" {
		t.Fatalf("still waiting: %+v", st)
	}
	body := do(h, "GET", "/update?restarting=1.0.0", nil, s).Body.String()
	if !strings.Contains(body, "launchctl: no such service") || strings.Contains(body, "data-waiting") {
		t.Fatal("the page doesn't say the restart failed")
	}
}
