package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/bitbucket"
	"github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/extensions/jira"
	"github.com/open-conduit/open-conduit/extensions/linear"
	"github.com/open-conduit/open-conduit/extensions/pagerduty"
	"github.com/open-conduit/open-conduit/extensions/pagerduty/pagerdutytest"
	sc "github.com/open-conduit/open-conduit/extensions/schedule"
	"github.com/open-conduit/open-conduit/extensions/sentry"
	"github.com/open-conduit/open-conduit/extensions/sentry/sentrytest"
	"github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/extensions/sns"
	"github.com/open-conduit/open-conduit/extensions/sns/snstest"
	"github.com/open-conduit/open-conduit/extensions/tracker"
	"github.com/open-conduit/open-conduit/extensions/webhook"
)

// TestWebhookRoutesLookASecretUpOnlyForASignedRequest: on every kind of
// webhook route, a signed delivery is accepted, and its secret is looked up
// as a check of a delivery, which the host may answer from what it holds. A
// request without the signature its route needs is refused as a wrongly
// signed one is, with nothing looked up. Where the URL ends in a token, that
// is checked first, so only the token's secret is.
func TestWebhookRoutesLookASecretUpOnlyForASignedRequest(t *testing.T) {
	const secret = "hook-secret"
	now := time.Date(2026, 12, 24, 19, 0, 2, 0, time.UTC)
	clock := func() time.Time { return now }
	ts := strconv.FormatInt(now.Unix(), 10)
	header := func(kv ...string) http.Header {
		h := http.Header{}
		for i := 0; i < len(kv); i += 2 {
			h.Set(kv[i], kv[i+1])
		}
		return h
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	noToken := func(context.Context, string) (string, error) { return "tok", nil }

	linearConn, err := linear.ParseConnection([]byte(`{"api_url":"https://linear.example.test"}`))
	must(err)
	linearEntry, err := linear.ParseExtension([]byte(`{"namespace":"linear/eng","scope":"eng","teams":["ENG"],"webhook_secret":"hook"}`), []string{"hook"})
	must(err)
	linearClient, err := linear.NewClient(linearConn, linearEntry, noToken, linear.ClientOptions{Now: clock})
	must(err)
	jiraConn, err := jira.ParseConnection([]byte(`{"base_url":"https://jira.example.test","email":"me@example.com"}`))
	must(err)
	jiraEntry, err := jira.ParseExtension([]byte(`{"namespace":"jira/acme/proj","scope":"proj","projects":["PROJ"],"webhook_secret":"hook"}`), []string{"hook"})
	must(err)
	jiraClient, err := jira.NewClient(jiraConn, jiraEntry, noToken, jira.ClientOptions{Now: clock})
	must(err)
	bitbucketEntry, err := bitbucket.ParseExtension([]byte(`{"namespace":"bitbucket/acme/app","scope":"proj","repo":"acme/app","webhook_secret":"hook"}`), []string{"hook"})
	must(err)
	hooks, err := webhook.ParseSettings(json.RawMessage(`{"scope":"ops","webhook_secret":"hook","hooks":[{"name":"plain"},{"name":"signed","signature":{"secret":"sender","header":"X-Hub-Signature-256","prefix":"sha256="}}]}`), []string{"hook", "sender"})
	must(err)
	const ns = "webhook/ops/inbox"

	type secretFunc = func(context.Context) (string, error)
	type pushFunc = func(context.Context, extension.Delivery) error
	githubBody := []byte(`{"zen":"Keep it logically awesome.","repository":{"full_name":"octo/widgets"}}`)
	slackBody := []byte(`{"type":"event_callback","event_id":"Ev123","team_id":"T1","event":{"type":"message"}}`)
	pressBody := []byte(url.Values{"payload": {`{"type":"block_actions"}`}}.Encode())
	linearBody := []byte(`{"type":"Issue","action":"create","webhookTimestamp":` + strconv.FormatInt(now.UnixMilli(), 10) + `,"data":{"identifier":"ENG-5"}}`)
	jiraBody := []byte(`{"webhookEvent":"jira:issue_updated","issue":{"key":"PROJ-5"}}`)
	bitbucketBody := []byte(`{"pullrequest":{"id":1},"repository":{"full_name":"acme/app"}}`)
	sentryBody := []byte(`{"action":"created","data":{"issue":{"id":"1001"}}}`)
	pagerdutyBody := []byte(`{"event":{"id":"ev-1","event_type":"incident.triggered"}}`)
	for _, c := range []struct {
		name     string
		handler  func(secretFunc, pushFunc) http.Handler
		path     string
		header   http.Header
		body     []byte
		accepted int
		// unsigned is the same request's headers without its signature, and
		// looked how many lookups that costs.
		unsigned http.Header
		looked   int
	}{
		{"github", func(s secretFunc, p pushFunc) http.Handler { return github.WebhookHandler(s, p, clock) }, "/",
			githubtest.Sign(secret, "ping", "guid-1", githubBody), githubBody, http.StatusAccepted, header("X-GitHub-Event", "ping", "X-GitHub-Delivery", "guid-1"), 0},
		{"slack", func(s secretFunc, p pushFunc) http.Handler { return slack.WebhookHandler(s, p, clock) }, "/",
			header("X-Slack-Request-Timestamp", ts, "X-Slack-Signature", slack.Sign(secret, ts, slackBody)), slackBody, http.StatusOK, header("X-Slack-Request-Timestamp", ts), 0},
		{"slack, no timestamp", func(s secretFunc, p pushFunc) http.Handler { return slack.WebhookHandler(s, p, clock) }, "/",
			header("X-Slack-Request-Timestamp", ts, "X-Slack-Signature", slack.Sign(secret, ts, slackBody)), slackBody, http.StatusOK, header("X-Slack-Signature", slack.Sign(secret, ts, slackBody)), 0},
		{"slack interactivity", func(s secretFunc, p pushFunc) http.Handler {
			return slack.InteractivityHandler(s, func([]byte) bool { return p(context.Background(), extension.Delivery{}) == nil }, clock)
		}, "/", header("X-Slack-Request-Timestamp", ts, "X-Slack-Signature", slack.Sign(secret, ts, pressBody)), pressBody, http.StatusOK, header("X-Slack-Request-Timestamp", ts), 0},
		{"linear", func(s secretFunc, p pushFunc) http.Handler {
			return tracker.WebhookHandler(linear.Type, linearClient, s, p, clock)
		}, "/", header("Linear-Signature", tracker.SignHMAC(secret, linearBody)), linearBody, http.StatusAccepted, header(), 0},
		{"jira", func(s secretFunc, p pushFunc) http.Handler {
			return tracker.WebhookHandler(jira.Type, jiraClient, s, p, clock)
		}, "/", header("X-Hub-Signature", "sha256="+tracker.SignHMAC(secret, jiraBody)), jiraBody, http.StatusAccepted, header(), 0},
		{"bitbucket", func(s secretFunc, p pushFunc) http.Handler {
			return bitbucket.WebhookHandler(bitbucketEntry, s, p, clock)
		}, "/",
			header("X-Event-Key", "pullrequest:created", "X-Hub-Signature", "sha256="+tracker.SignHMAC(secret, bitbucketBody)), bitbucketBody, http.StatusAccepted, header("X-Event-Key", "pullrequest:created"), 0},
		{"sentry", func(s secretFunc, p pushFunc) http.Handler { return sentry.WebhookHandler(s, p, clock) }, "/",
			sentrytest.Headers(secret, "issue", "r1", sentryBody), sentryBody, http.StatusOK, header("Sentry-Hook-Resource", "issue"), 0},
		{"pagerduty", func(s secretFunc, p pushFunc) http.Handler { return pagerduty.WebhookHandler(s, p, clock) }, "/",
			pagerdutytest.Headers(secret, pagerdutyBody), pagerdutyBody, http.StatusOK, header("X-Webhook-Id", "wh-1"), 0},
		{"webhook with a signature check", func(s secretFunc, p pushFunc) http.Handler {
			return webhook.WebhookHandler(ns, hooks, func(ctx context.Context, _ string) (string, error) { return s(ctx) },
				func(ctx context.Context, d extension.Delivery) (webhook.Receipt, error) {
					return webhook.Receipt{}, p(ctx, d)
				}, clock)
		}, "/signed/" + webhook.Token(secret, ns, "signed", 0), header("X-Hub-Signature-256", "sha256="+tracker.SignHMAC(secret, githubBody)), githubBody, http.StatusAccepted, header(), 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			looked, pushed := 0, 0
			h := c.handler(func(ctx context.Context) (string, error) {
				if !extension.DeliveryCheck(ctx) {
					t.Error("the secret was looked up as if to be used, not to check a delivery")
				}
				looked++
				return secret, nil
			}, func(context.Context, extension.Delivery) error { pushed++; return nil })
			serve := func(header http.Header) int {
				r := httptest.NewRequest(http.MethodPost, c.path, bytes.NewReader(c.body))
				r.Header = header
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				return w.Code
			}
			if code := serve(c.unsigned); code != http.StatusUnauthorized || looked != c.looked || pushed != 0 {
				t.Fatalf("unsigned: %d after %d lookups, %d pushed; want 401 after %d", code, looked, pushed, c.looked)
			}
			if code := serve(c.header); code != c.accepted || pushed != 1 || looked == c.looked {
				t.Fatalf("signed: %d after %d lookups, %d pushed", code, looked, pushed)
			}
		})
	}

	// Routes whose URL's token is all there is to check.
	for _, c := range []struct {
		name    string
		handler func(secretFunc, pushFunc) http.Handler
		path    string
		body    []byte
		status  int
	}{
		{"schedule", func(s secretFunc, p pushFunc) http.Handler {
			settings := sc.Settings{Namespace: "schedule/eng", Jobs: []sc.Job{{Name: "poke", On: &sc.Trigger{Webhook: true}}}}
			return sc.WebhookHandler("schedule/eng", s, func() (sc.Settings, bool) { return settings, true }, p, clock)
		}, "/poke/" + sc.Token(secret, "schedule/eng", "poke"), []byte(`{}`), http.StatusAccepted},
		{"webhook", func(s secretFunc, p pushFunc) http.Handler {
			return webhook.WebhookHandler(ns, hooks, func(ctx context.Context, _ string) (string, error) { return s(ctx) },
				func(ctx context.Context, d extension.Delivery) (webhook.Receipt, error) {
					return webhook.Receipt{}, p(ctx, d)
				}, clock)
		}, "/plain/" + webhook.Token(secret, ns, "plain", 0), []byte(`{}`), http.StatusAccepted},
		{"sns", func(s secretFunc, p pushFunc) http.Handler {
			return sns.Handler{Namespace: "sns/ops/alarms", Client: sns.NewClient(snstest.New()), Secret: s, Push: p, Now: clock}
		}, "/" + sns.Token(secret, "sns/ops/alarms"), snstest.Notification("m-1", "ALARM", "disk full").Body(), http.StatusOK},
	} {
		t.Run(c.name, func(t *testing.T) {
			looked, pushed := 0, 0
			h := c.handler(func(ctx context.Context) (string, error) {
				if !extension.DeliveryCheck(ctx) {
					t.Error("the secret was looked up as if to be used, not to check a delivery")
				}
				looked++
				return secret, nil
			}, func(context.Context, extension.Delivery) error { pushed++; return nil })
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, c.path, bytes.NewReader(c.body)))
			if w.Code != c.status || looked != 1 || pushed != 1 {
				t.Fatalf("%d after %d lookups, %d pushed (%s)", w.Code, looked, pushed, w.Body)
			}
		})
	}
}

var countsTen = regexp.MustCompile(`refused"?[:=]10\b`)

// TestDaemonLooksAWebhookSecretUpOnce drives the composed daemon with a
// webhook secret whose cmd: reference counts its own runs. A thousand
// deliveries run it once, and one with no signature not at all. An apply that
// changes the reference, and a value changed through the daemon, are what the
// next delivery is checked against. Ten requests too large for a schedule
// job's URL make one report, which counts them, and neither it nor anything
// else logged has the URL's token.
func TestDaemonLooksAWebhookSecretUpOnce(t *testing.T) {
	fake := githubtest.New("octo/widgets", "tok")
	defer fake.Close()
	t.Setenv("OC_TEST_GITHUB_TOKEN", "tok")
	d := newDrill(t)
	runs := filepath.Join(d.root, "lookups")
	config := func(ref string) []byte {
		var cfg map[string]any
		_ = json.Unmarshal(scheduleDaemonConfig(fake.URL, d.root), &cfg)
		scope := cfg["scopes"].([]any)[0].(map[string]any)
		scope["secret_refs"] = map[string]any{"hook": ref}
		x := scope["extensions"].([]any)[0].(map[string]any)
		x["config"].(map[string]any)["manage_webhook"] = false
		b, _ := json.Marshal(cfg)
		return b
	}
	if err := os.WriteFile(d.config, config("cmd:echo x >> '"+runs+"'; echo first-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	d.extra = []string{"--webhook-addr", "127.0.0.1:0"}
	d.start("")
	ctx := context.Background()
	var addr string
	d.until("webhooks listening", 30*time.Second, func() bool {
		r, err := d.c.Doctor(ctx, false)
		if err != nil {
			return false
		}
		m := listenerAddr.FindStringSubmatch(check(r, "webhooks").Detail)
		if m == nil {
			return false
		}
		addr = m[1]
		return strings.Contains(strings.Join(check(r, "reconcile_lag").Items, " "), ": reconciled")
	})
	lookups := func() int {
		b, _ := os.ReadFile(runs)
		return strings.Count(string(b), "x")
	}
	post := func(path string, h http.Header, body []byte) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, "http://"+addr+path, bytes.NewReader(body))
		req.Header = h
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	const route = "/github/eng/widgets"
	ping := []byte(`{"zen":"Keep it logically awesome.","repository":{"full_name":"octo/widgets"}}`)
	deliver := func(secret, guid string) int {
		t.Helper()
		return post(route, githubtest.Sign(secret, "ping", guid, ping), ping)
	}

	before := lookups()
	if code := post(route, http.Header{"X-Github-Event": {"ping"}, "X-Github-Delivery": {"guid-0"}}, ping); code != http.StatusUnauthorized || lookups() != before {
		t.Fatalf("unsigned: %d after %d lookups, want 401 after none", code, lookups()-before)
	}
	began := time.Now()
	for i := range 1000 {
		if code := deliver("first-secret", "guid-"+strconv.Itoa(i)); code != http.StatusAccepted {
			t.Fatalf("delivery %d: %d", i, code)
		}
	}
	// A value is held for a minute, so a slow machine may look more than once.
	if got, most := lookups()-before, 1+int(time.Since(began)/time.Minute); got < 1 || got > most {
		t.Fatalf("%d lookups for 1000 deliveries, want at most %d", got, most)
	}

	if _, err := d.c.SetSecret(ctx, "hook", "second-secret", "file"); err != nil {
		t.Fatal(err)
	}
	next := config("file:hook")
	v, err := d.c.ValidateConfig(ctx, json.RawMessage(next))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.c.ApplyConfig(ctx, next, v.CandidateHash, "1", "rotate"); err != nil {
		t.Fatal(err)
	}
	if code := deliver("first-secret", "guid-old"); code != http.StatusUnauthorized {
		t.Fatalf("signed with the secret from before the apply: %d", code)
	}
	if code := deliver("second-secret", "guid-new"); code != http.StatusAccepted {
		t.Fatalf("signed with the applied secret: %d", code)
	}
	if _, err := d.c.SetSecret(ctx, "hook", "third-secret", "file"); err != nil {
		t.Fatal(err)
	}
	if code := deliver("second-secret", "guid-older"); code != http.StatusUnauthorized {
		t.Fatalf("signed with the secret from before the change: %d", code)
	}
	if code := deliver("third-secret", "guid-newer"); code != http.StatusAccepted {
		t.Fatalf("signed with the changed secret: %d", code)
	}

	token := sc.Token("third-secret", "schedule/eng", "poke")
	large := bytes.Repeat([]byte("x"), 11<<20)
	for range 10 {
		if code := post("/schedule/eng/jobs/poke/"+token, http.Header{}, large); code != http.StatusRequestEntityTooLarge {
			t.Fatalf("too large: %d", code)
		}
	}
	if code := post("/schedule/eng/jobs/poke/"+token, http.Header{}, []byte(`{}`)); code != http.StatusAccepted {
		t.Fatalf("the job's own URL: %d", code)
	}
	r, err := d.c.Doctor(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if detail := check(r, "webhooks").Detail; !strings.Contains(detail, "10 refused as too large, last to /schedule/eng/jobs") {
		t.Fatalf("doctor: %s", detail)
	}
	d.stop()
	log, err := os.ReadFile(filepath.Join(d.root, "daemon.log"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(log, []byte(token)) {
		t.Fatal("the daemon's log has the URL's token")
	}
	reports, counted := 0, 0
	for line := range strings.Lines(string(log)) {
		if !strings.Contains(line, "webhook requests refused") {
			continue
		}
		reports++
		if countsTen.MatchString(line) && strings.Contains(line, "/schedule/eng/jobs") {
			counted++
		}
	}
	if reports != 1 || counted != 1 {
		t.Fatalf("%d reports of the 10 refusals, %d that count them and name their mount", reports, counted)
	}
}

// TestDaemonGivesAManagedWebhookItsNewSecretAtOnce: after an apply that
// changes the reference, a change made through the daemon and one made with
// `open-conduit secret set`, the repository's managed webhook has the new
// secret before any check of the webhook would find it. A change to another
// secret, and an apply that leaves this one alone, write nothing.
func TestDaemonGivesAManagedWebhookItsNewSecretAtOnce(t *testing.T) {
	fake := githubtest.New("octo/widgets", "tok")
	defer fake.Close()
	t.Setenv("OC_TEST_GITHUB_TOKEN", "tok")
	t.Setenv("OC_TEST_HOOK_SECRET", "from-env")
	d := newDrill(t)
	config := func(ref string, reconcile int) []byte {
		var cfg map[string]any
		_ = json.Unmarshal(webhookConfig(fake.URL), &cfg)
		cfg["settings"] = map[string]any{"reconcile_seconds": reconcile}
		cfg["scopes"].([]any)[0].(map[string]any)["secret_refs"] = map[string]any{"hook": ref}
		b, _ := json.Marshal(cfg)
		return b
	}
	if err := os.WriteFile(d.config, config("env:OC_TEST_HOOK_SECRET", 3600), 0o600); err != nil {
		t.Fatal(err)
	}
	d.extra = []string{"--webhook-addr", "127.0.0.1:0", "--public-url", "https://hooks.example.test"}
	d.start("")
	ctx := context.Background()
	// Each write is followed by one ping, so the pings count the writes. It is
	// also followed by a check half a minute later, which would find a changed
	// secret by itself, so a step waits for less than that.
	writes := 0
	given := func(when, secret string) {
		t.Helper()
		writes++
		d.until(when, 20*time.Second, func() bool {
			hooks := fake.Hooks()
			return len(hooks) == 1 && hooks[0].Secret == secret && hooks[0].Pings >= writes
		})
		if hooks := fake.Hooks(); hooks[0].Pings != writes {
			t.Fatalf("%s: written %d times, want %d: %+v", when, hooks[0].Pings, writes, hooks)
		}
	}
	apply := func(cfg []byte, generation, key string) {
		t.Helper()
		v, err := d.c.ValidateConfig(ctx, json.RawMessage(cfg))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = d.c.ApplyConfig(ctx, cfg, v.CandidateHash, generation, key); err != nil {
			t.Fatal(err)
		}
	}
	given("the webhook is made", "from-env")

	// The next step's count shows that neither of these wrote anything.
	if _, err := d.c.SetSecret(ctx, "other", "unrelated", "file"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.c.SetSecret(ctx, "hook", "applied", "file"); err != nil {
		t.Fatal(err)
	}
	apply(config("env:OC_TEST_HOOK_SECRET", 1800), "1", "unrelated")
	apply(config("file:hook", 1800), "2", "reference")
	given("an apply changes the reference", "applied")

	if _, err := d.c.SetSecret(ctx, "hook", "through-the-daemon", "file"); err != nil {
		t.Fatal(err)
	}
	given("the daemon stores a new value", "through-the-daemon")

	o := newOperatorCLI(t, d)
	o.stdin = "from-the-cli\n"
	o.must(nil, "secret", "set", "hook", "--store", "file", "--config", d.config)
	given("secret set stores a new value", "from-the-cli")
}
