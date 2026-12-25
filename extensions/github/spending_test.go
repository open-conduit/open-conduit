package github_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/protocol"
)

// spender is the extension as a daemon runs it, with one entry on the
// connection `alex`, on a clock of its own.
type spender struct {
	t     *testing.T
	fake  *githubtest.Server
	x     *gh.Extension
	now   time.Time
	issue int
	sent  int
}

// newSpender signs `alex` in with a token, or as the App 42.
func newSpender(t *testing.T, app bool) *spender {
	t.Helper()
	s := &spender{t: t, fake: githubtest.New(repo, "tok"), x: gh.New(), now: time.Date(2026, 12, 25, 20, 30, 0, 0, time.UTC)}
	t.Cleanup(s.fake.Close)
	s.issue = s.fake.OpenIssue("One", "", alice)
	config, values := `{"api_url":"`+s.fake.URL+`"}`, map[string]string{gh.SecretToken: "tok"}
	names := []string{gh.SecretToken}
	if app {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		s.fake.AddApp("42", &key.PublicKey)
		config = `{"api_url":"` + s.fake.URL + `","auth":"app","app_id":"42"}`
		values = map[string]string{gh.SecretAppPrivateKey: string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))}
		names = []string{gh.SecretAppPrivateKey}
	}
	work := domain.Work{ID: "work/1", Kind: "github.issue", ScopeID: "eng", CorrelationKeys: []domain.CorrelationKey{{Source: "github/w", ExternalID: gh.IssueKey(s.issue, "")}}}
	if err := s.x.Start(context.Background(), inproc.Host{Store: &kvStore{kv: map[string][]byte{}, work: work}, Now: func() time.Time { return s.now },
		Secrets: func(context.Context, domain.ID, string, []string) (map[string]string, error) { return values, nil }}); err != nil {
		t.Fatal(err)
	}
	s.x.Configure(context.Background(), protocol.ConfigureParams{Entries: []protocol.ConfigEntry{{ScopeID: "eng", Type: gh.Type, Name: "w",
		Connection: &protocol.ConnectionEntry{ID: "alex", Type: gh.Type, Config: json.RawMessage(config), Secrets: names},
		Config:     json.RawMessage(`{"namespace":"github/w","scope":"eng","repo":"` + repo + `"}`)}}})
	return s
}

// doctor is the github_allowance check, which must ask GitHub nothing.
func (s *spender) doctor() inproc.CheckResult {
	s.t.Helper()
	made := len(s.fake.Requests())
	for _, c := range s.x.Checks() {
		if r := c.Run; !c.Deep && !c.Offline {
			if got := r(context.Background(), protocol.CheckConfig{}); got.Name == "github_allowance" {
				if n := len(s.fake.Requests()) - made; n != 0 {
					s.t.Fatalf("doctor made %d requests", n)
				}
				return got
			}
		}
	}
	s.t.Fatal("no github_allowance check")
	return inproc.CheckResult{}
}

// spends is how many requests do makes that GitHub counts.
func (s *spender) spends(do func()) int {
	before := len(s.fake.Requests()) - s.fake.NotModified()
	do()
	return len(s.fake.Requests()) - s.fake.NotModified() - before
}

func (s *spender) scan() {
	s.t.Helper()
	src := s.x.Sources()[0]
	next := extension.Scan{Source: src.Source}
	for range 20 {
		page, err := src.Ingress.Reconcile(context.Background(), next)
		if err != nil {
			s.t.Fatal(err)
		}
		if page.Complete {
			return
		}
		next.ScanID, next.Cursor = page.ScanID, page.NextCursor
	}
	s.t.Fatal("the scan didn't end")
}

func (s *spender) push(event string, body []byte) {
	s.t.Helper()
	s.sent++
	d, err := gh.VerifyDelivery(secret, githubtest.Sign(secret, event, "d-"+strconv.Itoa(s.sent), body), body, s.now)
	if err != nil {
		s.t.Fatal(err)
	}
	src := s.x.Sources()[0]
	if _, err := src.Ingress.Push(context.Background(), src.Source, d); err != nil {
		s.t.Fatal(err)
	}
}

func (s *spender) call(op, in string) {
	s.t.Helper()
	ops := s.x.Registration().Operations
	i := slices.IndexFunc(ops, func(o extension.Operation) bool { return o.Name == op })
	a := extension.Authority{ScopeID: "eng", WorkID: "work/1", ExecutionID: "x/1", Operations: []string{op}}
	if _, err := ops[i].Handler(context.Background(), a, domain.Payload{Data: json.RawMessage(in)}); err != nil {
		s.t.Fatalf("%s: %v", op, err)
	}
}

// Doctor says how much of the hour's allowance is used, how much of that the
// daemon spent and on what, from the answers it had anyway, and warns from 80%
// (#1598).
func TestDoctorSaysWhatTheAllowanceWentOn(t *testing.T) {
	s := newSpender(t, false)
	if c := s.doctor(); c.Status != inproc.CheckOK || len(c.Items) != 0 || c.Detail == "" {
		t.Fatalf("before any answer: %+v", c)
	}
	reset := s.now.Add(40 * time.Minute)
	counter := &githubtest.Counter{Limit: 1000, Used: 500, Reset: reset}
	s.fake.CountRequests(counter)
	pr := s.fake.OpenPull("Two", "", "two", "h1", alice)
	s.fake.SetCheck("h1", "test", "completed", "failure")
	s.fake.SetJobLog("h1", "test", []byte("the log"))

	scans := s.spends(s.scan)
	webhooks := s.spends(func() {
		s.push("check_run", s.fake.FinishedCheckHook("h1", "test", pr))
	})
	agents := s.spends(func() {
		s.call(gh.OpPRView, fmt.Sprintf(`{"number":%d}`, pr))
		s.call(gh.OpChecksLog, fmt.Sprintf(`{"number":%d}`, pr))
	})
	if scans == 0 || webhooks == 0 || agents == 0 {
		t.Fatalf("nothing spent on one: scans %d, webhooks %d, agents %d", scans, webhooks, agents)
	}
	if n := s.spends(s.scan); s.fake.NotModified() == 0 {
		t.Fatal("no unchanged answer, which GitHub doesn't count, to leave out")
	} else {
		scans += n
	}
	c := s.doctor()
	if c.Status != inproc.CheckOK || c.Code != "ok" || len(c.Items) != 1 {
		t.Fatalf("with plenty left: %+v", c)
	}
	for _, want := range []string{
		fmt.Sprintf("alex (token): %d of 1000 used (%d%%) until 2026-12-25T21:10:00Z; this daemon made %d of the requests since 2026-12-25T20:30:00Z, for ",
			counter.Used, counter.Used/10, scans+webhooks+agents),
		fmt.Sprintf("scans %d", scans), fmt.Sprintf("webhooks %d", webhooks), fmt.Sprintf("agents' tools %d", agents), "; most to ",
	} {
		if !strings.Contains(c.Items[0], want) {
			t.Errorf("doctor doesn't say %q: %s", want, c.Items[0])
		}
	}
	if strings.Contains(c.Items[0], "everything else") {
		t.Errorf("a request nobody answers for: %s", c.Items[0])
	}

	// What others spend with the token is used, and isn't the daemon's.
	counter.Used = 798
	s.call(gh.OpPRView, fmt.Sprintf(`{"number":%d}`, pr))
	s.fake.SetLabels(s.issue, "bug")
	agents = s.spends(func() { s.call(gh.OpIssueView, `{}`) })
	if c = s.doctor(); counter.Used < 800 || c.Status != inproc.CheckWarn || c.Code != "allowance_low" || c.Detail == "" ||
		!strings.Contains(c.Items[0], fmt.Sprintf(": %d of 1000 used (80%%)", counter.Used)) || agents == 0 {
		t.Fatalf("at %d of 1000: %+v", counter.Used, c)
	}

	s.now = reset
	if c = s.doctor(); c.Status != inproc.CheckOK || len(c.Items) != 0 {
		t.Fatalf("once the counter started again: %+v", c)
	}
	if i := slices.IndexFunc(s.fake.Requests(), func(r string) bool { return strings.Contains(r, "rate_limit") }); i >= 0 {
		t.Fatalf("asked %s", s.fake.Requests()[i])
	}
}

// An App's installation has one line however many tokens and JWTs it took,
// and what the App asks as itself isn't counted as the installation's.
func TestDoctorNamesAnAppsInstallation(t *testing.T) {
	s := newSpender(t, true)
	s.fake.CountRequests(&githubtest.Counter{Limit: 5000, Used: 100, Reset: s.now.Add(40 * time.Minute)})
	for range 3 {
		s.scan()
		s.fake.ExpireInstallationTokens()
		s.now = s.now.Add(time.Minute)
	}
	asApp := 0
	for _, r := range s.fake.Requests() {
		if strings.HasSuffix(r, "/installation") || strings.HasSuffix(r, "/access_tokens") {
			asApp++
		}
	}
	c := s.doctor()
	if len(c.Items) != 1 || !strings.HasPrefix(c.Items[0], "alex (App installation ") || asApp < 2 {
		t.Fatalf("after %d requests as the App: %q", asApp, c.Items)
	}
}

// A connection only a binding names, in a scope with no entry, spends too.
func TestDoctorCountsABindingsConnection(t *testing.T) {
	l := newDaemonLab(t)
	l.fake.CountRequests(&githubtest.Counter{Limit: 5000, Used: 4900, Reset: l.fake.Now().Add(40 * time.Minute)})
	l.call(posts(l.fake)[0])
	c := l.x.Checks()[1].Run(context.Background(), protocol.CheckConfig{})
	if c.Code != "allowance_low" || len(c.Items) != 1 || !strings.HasPrefix(c.Items[0], "github (token): 49") || !strings.Contains(c.Items[0], "agents' tools ") {
		t.Fatalf("doctor: %+v", c)
	}
}
