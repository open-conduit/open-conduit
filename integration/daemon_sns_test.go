package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/extensions/sns"
	"github.com/open-conduit/open-conduit/extensions/sns/snstest"
	"github.com/open-conduit/open-conduit/extensiontest"
	"github.com/open-conduit/open-conduit/protocol"
)

// snsPackage is the sns package as the release bundles it, with an
// executable whose requests to SNS go to the test's fake.
func snsPackage(t *testing.T) string {
	t.Helper()
	dir, m := hostPackage(t, t.TempDir(), "sns")
	m.Command = []string{"sns-extension"}
	if out, err := exec.Command("go", "build", "-o", filepath.Join(dir, m.Command[0]), "github.com/open-conduit/open-conduit/integration/testdata/sns").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	raw, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(dir, protocol.ManifestFile), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestDaemonSNSAlarmsFiledAsIssues takes a CloudWatch alarm from SNS to an
// issue on the composed daemon. `init github` and `init sns` write the
// config, whose agent is then moved to a chat-completions binding on a fake
// endpoint that does what the shipped playbook says. A topic subscribes, and
// is confirmed and named by doctor. The alarm fires: its Work reads the
// whole alarm, files it in the other project's repository and waits. The
// alarm clears: the Work wakes, says so on the issue and completes. It fires
// again: a successor comments on the issue that is still open. A clear with
// no live Work opens nothing.
func TestDaemonSNSAlarmsFiledAsIssues(t *testing.T) {
	if testing.Short() {
		t.Skip("daemon with installed packages")
	}
	tool := func(name string, args map[string]any) string {
		a, _ := json.Marshal(args)
		c, _ := json.Marshal(map[string]any{"id": "c1", "type": "function", "function": map[string]any{"name": name, "arguments": string(a)}})
		return toolCalls(string(c))
	}
	gh := githubtest.New("acme/web", "tok")
	defer gh.Close()
	gh.OpenIssue("Unrelated", "", githubtest.User{Login: "alice", Type: "User"}, "backlog")
	list := tool("github_issue_list", map[string]any{"project": "web"})
	number := 2 // the first issue the fake opens after that one
	wait := tool("wait", map[string]any{"match": map[string]any{"types": []string{sns.TypeAlarmOK, sns.TypeAlarmFired}}, "timeout_seconds": 604800, "description": "the alarm to clear"})
	comment := func(body string) string {
		return tool("github_issue_comment", map[string]any{"project": "web", "number": number, "body": body})
	}
	finish := tool("declare_outcome", map[string]any{"kind": "completed", "summary": "done"})
	model := newChatEndpoint(t,
		list, tool("github_issue_create", map[string]any{"project": "web", "title": "Alarm: orders (eu-west-1)", "body": "Orders are backing up."}), wait,
		comment("The alarm cleared."), finish,
		list, tool("github_issue_view", map[string]any{"project": "web", "number": number}), comment("The alarm fired again."), finish)

	aws := snstest.New()
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, _ := http.NewRequest(http.MethodGet, r.Header.Get("X-Test-Url"), nil)
		res, err := aws.RoundTrip(req)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(res.StatusCode)
		_, _ = io.Copy(w, res.Body)
	}))
	defer fake.Close()

	// The config is what the two inits write.
	o := newOperatorCLI(t, newDrill(t))
	o.must(nil, "init", "github", "--repo", "acme/web", "--scope", "web", "--no-workspace", "--token", "env:OC_TEST_GITHUB")
	o.must(nil, "init", "sns", "--file-in", "web", "--webhook-secret", "env:OC_TEST_SNS_SECRET")
	if got := strings.TrimSpace(o.must(nil, "config", "check")); got != "valid" {
		t.Fatalf("config check: %s", got)
	}
	o.must(nil, "config", "set", "/connections/github/config", `{"api_url":"`+gh.URL+`"}`)
	// The repository's own agent has no part in this.
	o.must(nil, "config", "set", "/scopes/web/routes", `[]`)
	o.must(nil, "config", "set", "/scopes/web/bindings", `[]`)
	o.must(nil, "config", "set", "/settings/webhooks", `{"addr":"127.0.0.1:0","public_url":"https://hooks.example.test","probe":false}`)
	o.must(nil, "config", "set", "/settings/extensions", `{"sns":{"pass_env":["OC_TEST_SNS"]}}`)
	var file map[string]any
	o.must(&file, "config", "get", "/scopes/alarms/bindings/file")
	file["executor"], file["requires"] = "chat-completions", map[string]any{"toolbelt": "sdk", "inject": true, "resume": true}
	settings := file["config"].(map[string]any)
	settings["base_url"], settings["model"] = model.URL+"/v1", "fake-model"
	binding, _ := json.Marshal(file)
	o.must(nil, "config", "set", "/scopes/alarms/bindings/file", string(binding))
	cfg, err := os.ReadFile(strings.TrimSpace(o.must(nil, "config", "path")))
	if err != nil {
		t.Fatal(err)
	}

	options := []extensiontest.Option{extensiontest.Options{Config: cfg, Env: []string{"OC_TEST_GITHUB=tok", "OC_TEST_SNS_SECRET=sns-secret", "OC_TEST_SNS=" + fake.URL}}, extensiontest.Package(snsPackage(t))}
	for _, name := range []string{"github", "chat-completions"} {
		dir, _ := hostPackage(t, t.TempDir(), name)
		options = append(options, extensiontest.Package(dir))
	}
	d := extensiontest.Daemon(t, options...)
	ctx := context.Background()
	ns := sns.Namespace("alarms", "cloudwatch")
	path := "/" + ns + "/" + sns.Token("sns-secret", ns)
	var addr string
	d.Until("the webhook listener", extensiontest.Deadline, func() bool {
		r, err := d.Client().Doctor(ctx, true)
		if err != nil {
			return false
		}
		if m := listenerAddr.FindStringSubmatch(check(r, "webhooks").Detail); m != nil {
			addr = m[1]
		}
		return addr != "" && strings.Contains(check(r, "sns-urls").Detail, "https://hooks.example.test"+path)
	})
	post := func(path string, body []byte) int {
		t.Helper()
		res, err := http.Post("http://"+addr+path, "text/plain; charset=UTF-8", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}

	// Where to subscribe a topic, without knowing it is SNS that sends
	// there: a viewer is told there is an address and that it is a secret,
	// and an admin who asks is shown it, on the record.
	viewer, err := d.Client().AddOperator(ctx, "vera", "view")
	if err != nil {
		t.Fatal(err)
	}
	vera, err := client.New(d.Socket(), viewer.Token)
	if err != nil {
		t.Fatal(err)
	}
	address := func() client.Address {
		t.Helper()
		page, err := vera.Addresses(ctx, url.Values{"scope_id": {"alarms"}})
		if err != nil || len(page.Items) != 1 || len(page.Unavailable) != 0 {
			t.Fatalf("addresses: %+v %v", page, err)
		}
		a := page.Items[0]
		if a.Extension != "sns" || a.Source != ns || a.ScopeID != "alarms" || !a.Secret || a.URL != "" || a.Path != "" || a.Senders == nil {
			t.Fatalf("the listed address: %+v", a)
		}
		return a
	}
	if a := address(); len(a.Senders) != 0 {
		t.Fatalf("a topic is connected before any is: %+v", a.Senders)
	}
	var refusal *client.Error
	if a, err := vera.RevealAddress(ctx, ns, ""); !errors.As(err, &refusal) || refusal.Code != "forbidden_role" {
		t.Fatalf("a viewer was shown the address: %+v %v", a, err)
	}
	shown, err := d.Client().RevealAddress(ctx, ns, "")
	if err != nil || shown.URL != "https://hooks.example.test"+path || shown.Path != path || !shown.Secret {
		t.Fatalf("the address shown to an admin: %+v %v", shown, err)
	}
	if a, err := d.Client().RevealAddress(ctx, ns, "other"); !errors.As(err, &refusal) || refusal.Code != "not_found" {
		t.Fatalf("an address there isn't: %+v %v", a, err)
	}
	ledger, err := d.Client().Audit(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var reveals []string
	for _, r := range ledger.Records {
		if strings.HasSuffix(r.Action, "/reveal") {
			reveals = append(reveals, r.Actor+" "+r.Action+" "+r.Target+" "+r.Outcome)
		}
	}
	reveal := " POST /v1/addresses/{id}/reveal addresses/" + ns + " "
	if got, want := strings.Join(reveals, "\n"), "operator:vera"+reveal+"forbidden_role\noperator:local"+reveal+"ok\noperator:local"+reveal+"not_found"; got != want {
		t.Fatalf("the audit ledger has\n%s\nwant\n%s", got, want)
	}
	if raw, _ := json.Marshal(ledger.Records); bytes.Contains(raw, []byte(sns.Token("sns-secret", ns))) {
		t.Fatal("the audit ledger holds the address")
	}

	subscribe := snstest.Confirmation("SubscriptionConfirmation", "s-1").Body()
	if code := post("/"+ns+"/"+strings.Repeat("0", 32), subscribe); code != http.StatusNotFound {
		t.Fatalf("a wrong token: %d", code)
	}
	if code := post(path, bytes.Replace(subscribe, []byte("You have"), []byte("I have"), 1)); code != http.StatusUnauthorized {
		t.Fatalf("a message AWS didn't sign: %d", code)
	}
	if code := post(path, subscribe); code != http.StatusOK {
		t.Fatalf("a subscription: %d", code)
	}
	if r, err := d.Client().Doctor(ctx, false); err != nil || !strings.Contains(check(r, "sns").Detail, snstest.Topic+" confirmed at ") {
		t.Fatalf("doctor doesn't name the topic: %+v %v", check(r, "sns"), err)
	}

	if a := address(); len(a.Senders) != 1 || a.Senders[0].ID != snstest.Topic || a.Senders[0].Since.IsZero() {
		t.Fatalf("the topic connected: %+v", a.Senders)
	}

	at := time.Date(2026, 12, 24, 19, 0, 0, 0, time.UTC)
	messages := 0
	alarm := func(from, to string) {
		t.Helper()
		messages++
		m := snstest.Notification("m-"+strconv.Itoa(messages), to+`: "orders"`, snstest.Alarm("orders", from, to, at.Add(time.Duration(messages)*time.Minute)))
		for range 2 { // SNS sending it twice is one alarm
			if code := post(path, m.Body()); code != http.StatusOK {
				t.Fatalf("%s: %d", to, code)
			}
		}
	}
	works := func() map[string]client.Work {
		page, err := d.Client().Works(ctx, url.Values{"scope_id": {"alarms"}})
		if err != nil {
			return nil
		}
		out := map[string]client.Work{}
		for _, w := range page.Items {
			out[w.ID] = w
		}
		return out
	}
	settled := func(what, id, state string, requests int) {
		t.Helper()
		d.Until(what, extensiontest.Deadline, func() bool { return works()[id].State == state && len(model.requests()) == requests })
	}
	last := func(i int) string {
		m := model.requests()[i]
		return fmt.Sprint(m[len(m)-1]["content"])
	}

	refused := func() {
		t.Helper()
		for i := range model.requests() {
			if text := last(i); strings.HasPrefix(text, "error:") {
				t.Fatalf("the call before request %d was refused: %s", i, text)
			}
		}
	}

	first := string(sns.AlarmWork(ns, "arn:aws:cloudwatch:eu-west-1:123456789012:alarm:orders"))
	alarm("OK", "ALARM")
	settled("the alarm is filed and its Work waits", first, "waiting", 3)
	refused()
	if w := works()[first]; w.Display == nil || w.Display.Title != "orders" || len(w.Display.Links) != 1 {
		t.Fatalf("the Work's display: %+v", w.Display)
	}
	// The turn starts on the shipped playbook, told where to file, with the
	// whole alarm.
	for _, want := range []string{"# File an alarm as an issue", "ARGUMENTS: web\n", "### sns.alarm.fired", "State: ALARM", "Title: orders", "console.aws.amazon.com/cloudwatch",
		"Restart the worker, then check `orders-dlq`.", "- Reason: Threshold Crossed", "2026-12-24T19:01:00Z", "- Region: eu-west-1", "- Metric: AWS/SQS", "- Threshold: above 100"} {
		if !strings.Contains(last(0), want) {
			t.Errorf("the first turn doesn't show %q:\n%s", want, last(0))
		}
	}
	if i := gh.Issue(number); i.Title != "Alarm: orders (eu-west-1)" || len(gh.Issues()) != 2 {
		t.Fatalf("the issue: %+v of %d", i, len(gh.Issues()))
	}

	alarm("ALARM", "OK")
	settled("the clear ends the Work", first, "completed", 5)
	if !strings.Contains(last(3), "ARGUMENTS: web events") && !strings.Contains(last(3), "web events") || !strings.Contains(last(3), "### sns.alarm.ok") {
		t.Fatalf("the wake shows: %s", last(3))
	}

	// Nothing is live, so this opens nothing; the alarm firing after it
	// opens the successor.
	alarm("OK", "INSUFFICIENT_DATA")
	alarm("INSUFFICIENT_DATA", "ALARM")
	settled("the alarm fires again", first+"/g2", "completed", 9)
	refused()
	if w := works(); len(w) != 2 {
		t.Fatalf("works: %+v", w)
	}
	var said []string
	for _, c := range gh.Comments(number) {
		said = append(said, strings.SplitN(c.Body, "\n", 2)[0])
	}
	if len(gh.Issues()) != 2 || len(said) != 2 || said[0] != "The alarm cleared." || said[1] != "The alarm fired again." {
		t.Fatalf("%d issues, comments %q", len(gh.Issues()), said)
	}
	f, err := d.Client().WorkFlow(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	wantFlow(t, "the flow from the alarm to the issue its Work opened", flowText(f), `Alarms eu-west-1: orders; finished
acme/web #2: Alarm: orders (eu-west-1); opened
Alarms eu-west-1: orders; finished
Alarms eu-west-1 -> acme/web #2 opened
Alarms eu-west-1 -> Alarms eu-west-1 carried_on
`)
	late, err := d.Client().Events(ctx, url.Values{"type": {sns.TypeAlarmInsufficient}})
	if err != nil || len(late.Items) != 1 || late.Items[0].Disposition != "terminal" {
		t.Fatalf("a change with no live Work: %+v %v", late.Items, err)
	}
}
