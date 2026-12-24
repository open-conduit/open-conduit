package sns_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/sns"
	"github.com/open-conduit/open-conduit/extensions/sns/snstest"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk/sdktest"
)

const scope = sns.FixtureScope

var fired = time.Date(2026, 12, 24, 19, 0, 0, 0, time.UTC)

type env struct {
	*testing.T
	h    *sdktest.Host
	aws  *snstest.SNS
	logs *bytes.Buffer
}

func setup(t *testing.T) env { return setupWith(t, protocol.ConfigureParams{}) }

func setupWith(t *testing.T, p protocol.ConfigureParams) env {
	t.Helper()
	e := env{T: t, aws: snstest.New(), logs: &bytes.Buffer{}}
	ext := sns.Build(sns.Options{Transport: e.aws, Now: func() time.Time { return fired }, Log: slog.New(slog.NewTextHandler(e.logs, nil))})
	e.h = sdktest.New(t, ext, sdktest.WithSecrets(scope, map[string]string{sns.FixtureSecret: sns.FixtureValue}))
	p.PublicURL, p.Entries = "https://hooks.example.test", []protocol.ConfigEntry{{ScopeID: scope, Type: sns.Name, Name: sns.FixtureEntry, Config: sns.FixtureConfig(), Secrets: []string{sns.FixtureSecret}}}
	if _, err := e.h.Configure(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	return e
}

func path() string {
	return "/" + sns.FixtureSource + "/" + sns.Token(sns.FixtureValue, sns.FixtureSource)
}

func (e env) handle(p protocol.WebhookHandleParams) protocol.WebhookHandleResult {
	e.Helper()
	var out protocol.WebhookHandleResult
	p.Method, p.ReceivedAt = http.MethodPost, fired.Add(time.Second)
	if err := e.h.Call(context.Background(), "webhook.handle", p, &out); err != nil {
		e.Fatal(err)
	}
	return out
}

func (e env) post(body []byte) int {
	e.Helper()
	return e.handle(protocol.WebhookHandleParams{Path: path(), Body: body}).Status
}

func (e env) check(name string) string {
	e.Helper()
	r, err := e.h.Check(context.Background(), name)
	if err != nil {
		e.Fatal(err)
	}
	return r.Detail
}

// Every kind of message SNS sends verifies with both signature versions,
// with a subject and without, and one changed in any signed field doesn't.
func TestVerify(t *testing.T) {
	ctx := context.Background()
	client := sns.NewClient(snstest.New())
	verify := func(body []byte) error {
		m, err := sns.ParseMessage(body)
		if err != nil {
			t.Fatal(err)
		}
		return client.Verify(ctx, m)
	}
	for name, f := range map[string]snstest.Fields{
		"notification":         snstest.Notification("m-1", "ALARM: \"orders\"", "line one\nline two"),
		"without a subject":    snstest.Notification("m-1", "", "hello").Without("Subject"),
		"subscription":         snstest.Confirmation("SubscriptionConfirmation", "m-1"),
		"unsubscribed":         snstest.Confirmation("UnsubscribeConfirmation", "m-1"),
		"with escaped content": snstest.Notification("m-1", "s", "a <b> & \"c\" é \u2028"),
	} {
		for _, version := range []string{"1", "2"} {
			signed := f.With("SignatureVersion", version).Body()
			if err := verify(signed); err != nil {
				t.Errorf("%s, version %s: %v", name, version, err)
			}
			for field := range f {
				if slices.Contains([]string{"SigningCertURL", "UnsubscribeURL"}, field) {
					continue
				}
				var m map[string]string
				_ = json.Unmarshal(signed, &m)
				switch field {
				case "Type":
					m[field] = map[string]string{"Notification": "SubscriptionConfirmation", "SubscriptionConfirmation": "Notification", "UnsubscribeConfirmation": "SubscriptionConfirmation"}[m[field]]
				case "TopicArn":
					m[field] = strings.Replace(m[field], "123456789012", "999999999999", 1)
				case "SignatureVersion":
					m[field] = map[string]string{"1": "2", "2": "1"}[version]
				default:
					m[field] += "1"
				}
				changed, _ := json.Marshal(m)
				if err := verify(changed); err == nil {
					t.Errorf("%s, version %s: verified with its %s changed", name, version, field)
				}
			}
		}
	}
	for _, version := range []string{"", "3"} {
		if err := verify(snstest.Notification("m-1", "s", "m").With("SignatureVersion", version).Body()); err == nil {
			t.Errorf("signature version %q verified", version)
		}
	}
}

// A message's URLs are the sender's to choose, so one that isn't HTTPS to
// SNS itself is refused without a request to it. The S3 names are buckets
// anyone can own, at names shaped like SNS's.
func TestURLsThatAreNotSNS(t *testing.T) {
	for _, base := range []string{
		"http://sns.eu-west-1.amazonaws.com", "https://sns.eu-west-1.amazonaws.com.example.test", "https://example.test", "https://127.0.0.1", "https://169.254.169.254",
		"https://sns.s3.amazonaws.com", "https://sns.s3-us-west-2.amazonaws.com", "https://sns.s3-website-us-east-1.amazonaws.com", "https://sns.eu-west-1.amazonaws.com:8443",
		"https://sns.eu-west-1.amazonaws.com@example.test", "https://user@sns.eu-west-1.amazonaws.com", "https://x.sns.eu-west-1.amazonaws.com", "https://sns.eu-west-1.amazonaws.org",
		"https://sqs.eu-west-1.amazonaws.com", "https://sns.eu-west-1.example.amazonaws.com", "file://sns.eu-west-1.amazonaws.com", "",
	} {
		e := setup(t)
		if got := e.post(snstest.Notification("m-1", "s", "m").With("SigningCertURL", base+"/SimpleNotificationService-fake.pem").Body()); got != http.StatusUnauthorized {
			t.Errorf("a certificate at %q: %d", base, got)
		}
		if n := e.aws.Requests(); len(n) != 0 {
			t.Errorf("a certificate at %q was fetched: %v", base, n)
		}
		// The signature covers a SubscribeURL, so only AWS could name such
		// a one; it is refused all the same.
		if got := e.post(snstest.Confirmation("SubscriptionConfirmation", "m-2").With("SubscribeURL", base+"/?Action=ConfirmSubscription").Body()); got != http.StatusUnauthorized {
			t.Errorf("a subscription at %q: %d", base, got)
		}
		if n := e.aws.Requests(); len(n) != 1 || n[0] != snstest.CertURL {
			t.Errorf("a subscription at %q was visited: %v", base, n)
		}
	}
	for _, cert := range []string{"https://" + snstest.Host + "/?Action=ConfirmSubscription", "https://" + snstest.Host + "/x.pem?a=b"} {
		e := setup(t)
		if got := e.post(snstest.Notification("m-1", "s", "m").With("SigningCertURL", cert).Body()); got != http.StatusUnauthorized || len(e.aws.Requests()) != 0 {
			t.Errorf("a certificate at %q: %d %v", cert, got, e.aws.Requests())
		}
	}
	for _, host := range []string{"sns.us-east-1.amazonaws.com", "sns.us-gov-west-1.amazonaws.com", "sns.cn-north-1.amazonaws.com.cn", "sns.eusc-de-east-1.amazonaws.eu", "sns.ap-southeast-7.amazonaws.com"} {
		e := setup(t)
		if got := e.post(snstest.Notification("m-1", "s", "m").With("SigningCertURL", "https://"+host+"/SimpleNotificationService-fake.pem").Body()); got != http.StatusOK {
			t.Errorf("a certificate at %s: %d", host, got)
		}
	}
}

// Nothing is done for a request without the entry's token: no signature is
// checked, so nothing is fetched, and a correctly signed message from
// someone else's topic opens nothing.
func TestTokenComesFirst(t *testing.T) {
	e := setup(t)
	body := snstest.Confirmation("SubscriptionConfirmation", "m-1").Body()
	for _, p := range []string{"/" + sns.FixtureSource + "/" + strings.Repeat("0", 32), "/" + sns.FixtureSource + "/", "/" + sns.FixtureSource, path() + "/more",
		"/" + sns.FixtureSource + "/" + sns.Token(sns.FixtureValue, "sns/other/entry")} {
		if got := e.handle(protocol.WebhookHandleParams{Path: p, Body: body}).Status; got != http.StatusNotFound {
			t.Errorf("%s: %d", p, got)
		}
	}
	if n := e.aws.Requests(); len(n) != 0 || len(e.h.Events()) != 0 {
		t.Fatalf("requests %v, events %d", n, len(e.h.Events()))
	}
}

// The entry's address is a secret its listing leaves out, with the topics
// confirmed for it. Asked for, it is the URL that serves them, worked out
// from that entry's secret alone.
func TestAddress(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	address := func() extension.DeliveryAddress {
		t.Helper()
		as, err := e.h.Addresses(ctx)
		if err != nil || len(as) != 1 || as[0].Source != sns.FixtureSource || !as[0].Secret || as[0].Path != "" || as[0].Senders == nil {
			t.Fatalf("addresses: %+v %v", as, err)
		}
		return as[0]
	}
	if a := address(); len(a.Senders) != 0 {
		t.Fatalf("connected before any topic is: %+v", a.Senders)
	}
	revealed, err := e.h.RevealAddress(ctx, sns.FixtureSource, "")
	if err != nil || revealed != path() {
		t.Fatalf("revealed %q %v", revealed, err)
	}
	if got := e.handle(protocol.WebhookHandleParams{Path: revealed, Body: snstest.Confirmation("SubscriptionConfirmation", "s-1").Body()}).Status; got != http.StatusOK {
		t.Fatalf("subscribing the address shown: %d", got)
	}
	if a := address(); len(a.Senders) != 1 || a.Senders[0].ID != snstest.Topic || !a.Senders[0].Since.Equal(fired) {
		t.Fatalf("connected: %+v", a.Senders)
	}
	for _, other := range [][2]string{{sns.FixtureSource, "x"}, {"sns/other/cloudwatch", ""}} {
		if got, err := e.h.RevealAddress(ctx, other[0], other[1]); protocol.ErrorCode(err) != protocol.CodeNotFound {
			t.Errorf("revealed %v: %q %v", other, got, err)
		}
	}
}

// A subscription is confirmed by itself, and doctor and the log say which
// topic it was; unsubscribing the topic takes it off doctor's list and
// doesn't subscribe it again.
func TestConfirmsASubscription(t *testing.T) {
	e := setup(t)
	if got := e.check("sns"); !strings.Contains(got, "subscribe https://hooks.example.test/"+sns.FixtureSource+"/<token>") || !strings.Contains(got, "no topic has been confirmed yet") {
		t.Fatalf("doctor before: %s", got)
	}
	sub := snstest.Confirmation("SubscriptionConfirmation", "m-1")
	// SNS can't be reached: it is asked to send the message again, and no
	// topic shows as confirmed.
	e.aws.Down(true)
	if got := e.post(sub.Body()); got != http.StatusServiceUnavailable {
		t.Fatalf("while SNS is down: %d", got)
	}
	e.aws.Down(false)
	if got := e.post(snstest.Notification("m-0", "s", "m").Body()); got != http.StatusOK { // keeps the certificate
		t.Fatalf("a notification: %d", got)
	}
	e.aws.Refuse(http.StatusBadRequest)
	if got := e.post(sub.Body()); got != http.StatusServiceUnavailable {
		t.Fatalf("a confirmation SNS refuses: %d", got)
	}
	e.aws.Refuse(0)
	// A redirect could lead anywhere, so it isn't followed.
	e.aws.Redirect("https://example.test/")
	if got := e.post(sub.Body()); got != http.StatusServiceUnavailable {
		t.Fatalf("a redirected confirmation: %d", got)
	}
	e.aws.Redirect("")
	if got := e.check("sns"); !strings.Contains(got, "no topic has been confirmed yet") {
		t.Fatalf("doctor after failures: %s", got)
	}
	for _, url := range e.aws.Requests() {
		if !strings.HasPrefix(url, "https://"+snstest.Host+"/") {
			t.Fatalf("asked for %s", url)
		}
	}
	if got := e.post(sub.Body()); got != http.StatusOK {
		t.Fatalf("a confirmation: %d", got)
	}
	if n := e.aws.Requests(); n[len(n)-1] != sub["SubscribeURL"] {
		t.Fatalf("the last request was %s", n[len(n)-1])
	}
	if got := e.check("sns"); !strings.Contains(got, snstest.Topic+" confirmed at 2026-12-24T19:00:00Z") {
		t.Fatalf("doctor: %s", got)
	}
	if got := e.check("sns-urls"); !strings.Contains(got, "https://hooks.example.test"+path()) || !strings.Contains(got, snstest.Topic) {
		t.Fatalf("doctor --check-secrets: %s", got)
	}
	log := e.logs.String()
	if !strings.Contains(log, "confirmed a topic's subscription") || !strings.Contains(log, snstest.Topic) {
		t.Fatalf("log: %s", log)
	}
	// The log never carries the URL's token or the subscription's.
	if strings.Contains(log, sns.Token(sns.FixtureValue, sns.FixtureSource)) || strings.Contains(log, "Token=") {
		t.Fatalf("the log carries a token: %s", log)
	}
	before := len(e.aws.Requests())
	if got := e.post(snstest.Confirmation("UnsubscribeConfirmation", "m-3").Body()); got != http.StatusOK {
		t.Fatalf("unsubscribed: %d", got)
	}
	if n := e.aws.Requests(); len(n) != before {
		t.Fatalf("unsubscribing asked for %v", n[before:])
	}
	if got := e.check("sns"); !strings.Contains(got, "no topic has been confirmed yet") {
		t.Fatalf("doctor after unsubscribing: %s", got)
	}
}

// A dry run changes nothing in AWS, so it confirms no subscription; it still
// takes the alarms it is sent.
func TestDryRunConfirmsNothing(t *testing.T) {
	e := setupWith(t, protocol.ConfigureParams{DryRun: true})
	if got := e.post(snstest.Confirmation("SubscriptionConfirmation", "m-1").Body()); got != http.StatusServiceUnavailable || !strings.Contains(e.logs.String(), "dry run") {
		t.Fatalf("status %d, log %s", got, e.logs)
	}
	if n := e.aws.Requests(); len(n) != 1 || n[0] != snstest.CertURL {
		t.Fatalf("asked for %v", n)
	}
	if got := e.post(snstest.Notification("m-2", "s", snstest.Alarm("orders", "OK", "ALARM", fired)).Body()); got != http.StatusOK || len(e.h.Events()) != 1 {
		t.Fatalf("an alarm: %d, %d events", got, len(e.h.Events()))
	}
}

// SNS's retry of a message is the same delivery, whatever it carries, and
// the certificate is fetched once.
func TestDeliveries(t *testing.T) {
	e := setup(t)
	alarm := snstest.Notification("m-1", "ALARM: \"orders\"", snstest.Alarm("orders", "OK", "ALARM", fired))
	for _, c := range []struct {
		name string
		body []byte
		want int
	}{
		{"an alarm", alarm.Body(), http.StatusOK},
		{"its retry", alarm.Body(), http.StatusOK},
		{"cleared", snstest.Notification("m-2", "OK: \"orders\"", snstest.Alarm("orders", "ALARM", "OK", fired.Add(time.Minute))).Body(), http.StatusOK},
		{"no data", snstest.Notification("m-3", "s", snstest.Alarm("orders", "OK", "INSUFFICIENT_DATA", fired)).Body(), http.StatusOK},
		{"a budget", snstest.Notification("m-4", "Budget alert", "You are over budget.").Body(), http.StatusOK},
		{"an EventBridge rule", snstest.Notification("m-5", "", `{"detail-type":"CloudWatch Alarm State Change","detail":{"alarmName":"orders"}}`).Without("Subject").Body(), http.StatusOK},
		{"not JSON", []byte("hello"), http.StatusBadRequest},
		{"not from SNS", []byte(`{"AlarmName":"orders"}`), http.StatusBadRequest},
		{"no signature", []byte(`{"Type":"Notification","MessageId":"m-6","TopicArn":"` + snstest.Topic + `","Message":"m","SignatureVersion":"1","SigningCertURL":"` + snstest.CertURL + `"}`), http.StatusUnauthorized},
		{"too large", bytes.Repeat([]byte("x"), sns.MaxBody+1), http.StatusRequestEntityTooLarge},
	} {
		if got := e.post(c.body); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
	var types, threads []string
	for _, a := range e.h.Events() {
		types, threads = append(types, a.Event.Type), append(threads, a.Event.CorrelationKey.ExternalID)
	}
	if want := []string{sns.TypeAlarmFired, sns.TypeAlarmOK, sns.TypeAlarmInsufficient, sns.TypeMessage, sns.TypeMessage}; !slices.Equal(types, want) {
		t.Fatalf("events %v, want %v", types, want)
	}
	arn := "arn:aws:cloudwatch:eu-west-1:123456789012:alarm:orders"
	if want := []string{arn, arn, arn, "message/m-4", "message/m-5"}; !slices.Equal(threads, want) {
		t.Fatalf("threads %v, want %v", threads, want)
	}
	if n := e.aws.Requests(); len(n) != 1 {
		t.Fatalf("the certificate was fetched %d times", len(n))
	}
	first := e.h.Events()[0].Event
	if first.DeliveryID != "m-1" || !first.OccurredAt.Equal(fired) {
		t.Fatalf("event %+v", first)
	}
}

// Raw delivery drops the envelope, so there is no signature: the message is
// refused, and the log says what to change.
func TestRawDeliveryIsRefused(t *testing.T) {
	e := setup(t)
	out := e.handle(protocol.WebhookHandleParams{Path: path(), Header: http.Header{"X-Amz-Sns-Rawdelivery": {"true"}}, Body: []byte(snstest.Alarm("orders", "OK", "ALARM", fired))})
	if out.Status != http.StatusBadRequest || !strings.Contains(e.logs.String(), "raw message delivery is on") || len(e.h.Events()) != 0 {
		t.Fatalf("%d %q, log %s", out.Status, out.Body, e.logs)
	}
}

// A secret that doesn't resolve fails closed, in a way SNS retries, and
// doctor --check-secrets fails.
func TestSecretUnavailable(t *testing.T) {
	h := sdktest.New(t, sns.Build(sns.Options{Transport: snstest.New()}))
	if _, err := h.Configure(context.Background(), protocol.ConfigureParams{Entries: []protocol.ConfigEntry{{ScopeID: scope, Type: sns.Name, Name: sns.FixtureEntry, Config: sns.FixtureConfig(), Secrets: []string{sns.FixtureSecret}}}}); err != nil {
		t.Fatal(err)
	}
	e := env{T: t, h: h}
	if got := e.post(snstest.Notification("m-1", "s", "m").Body()); got != http.StatusServiceUnavailable {
		t.Fatalf("status %d", got)
	}
	r, err := h.CheckRun(context.Background(), protocol.CheckRunParams{Check: "sns-urls", Deep: true})
	if err != nil || r.OK {
		t.Fatalf("sns-urls: %+v %v", r, err)
	}
	if got := e.check("sns"); !strings.Contains(got, "settings.webhooks") {
		t.Fatalf("doctor doesn't say there is no public address: %s", got)
	}
}

func push(t *testing.T, message string) domain.Event {
	t.Helper()
	e := setup(t)
	if got := e.post(snstest.Notification("m-1", "a subject", message).Body()); got != http.StatusOK {
		t.Fatalf("status %d", got)
	}
	return e.h.Events()[0].Event
}

func alarmOf(t *testing.T, message string) sns.AlarmPayload {
	t.Helper()
	ev := push(t, message)
	var p sns.AlarmPayload
	if ev.Data.Schema != sns.SchemaAlarm || json.Unmarshal(ev.Data.Data, &p) != nil {
		t.Fatalf("not an alarm: %s %s", ev.Type, ev.Data.Data)
	}
	return p
}

// The alarm's text gives everything an issue about it needs, its
// description first.
func TestAlarmText(t *testing.T) {
	p := alarmOf(t, snstest.Alarm("orders depth/eu", "OK", "ALARM", fired))
	want := "The alarm's description, written by its team:\n\nOrders are backing up.\n\nRestart the worker, then check `orders-dlq`.\n\n" +
		"- Reason: Threshold Crossed: 2 out of the last 3 datapoints were greater than the threshold (100.0).\n" +
		"- Changed: OK to ALARM at 2026-12-24T19:00:00Z\n" +
		"- Region: eu-west-1, in account 123456789012\n" +
		"- Metric: AWS/SQS ApproximateNumberOfMessagesVisible (QueueName=orders), average\n" +
		"- Threshold: above 100, for 2 of the last 3 periods of 5 min\n" +
		"- ARN: `arn:aws:cloudwatch:eu-west-1:123456789012:alarm:orders depth/eu`"
	if p.Body != want {
		t.Errorf("body\n%s\nwant\n%s", p.Body, want)
	}
	if p.Title != "orders depth/eu" || p.State != "ALARM" || p.OldState != "OK" || p.Region != "eu-west-1" || p.Account != "123456789012" ||
		p.URL != "https://eu-west-1.console.aws.amazon.com/cloudwatch/home?region=eu-west-1#alarmsV2:alarm/orders%20depth%2Feu" {
		t.Errorf("payload %+v", p)
	}
	edit := func(changes map[string]any) string {
		var m map[string]any
		_ = json.Unmarshal([]byte(snstest.Alarm("orders", "OK", "ALARM", fired)), &m)
		for k, v := range changes {
			if v == nil {
				delete(m, k)
			} else {
				m[k] = v
			}
		}
		b, _ := json.Marshal(m)
		return string(b)
	}
	for _, c := range []struct {
		name    string
		changes map[string]any
		has     []string
		hasnt   []string
	}{
		{"no OK action", map[string]any{"OKActions": []string{}}, []string{"no `OK` action"}, nil},
		{"OK actions unknown", map[string]any{"OKActions": nil}, nil, []string{"`OK` action"}},
		{"no description", map[string]any{"AlarmDescription": nil}, []string{"The alarm has no description."}, []string{"written by its team"}},
		{"metric math", map[string]any{"Trigger": map[string]any{"EvaluationPeriods": 1, "ComparisonOperator": "GreaterThanUpperThreshold", "Metrics": []any{
			map[string]any{"Id": "e1", "Expression": "m1/m2", "Label": "Error rate", "ReturnData": true},
			map[string]any{"Id": "m1", "MetricStat": map[string]any{"Metric": map[string]any{"MetricName": "Errors", "Namespace": "AWS/Lambda", "Dimensions": []any{map[string]string{"name": "FunctionName", "value": "pay"}}}, "Period": 90, "Stat": "Sum"}}}}},
			[]string{"- Metric: e1 = m1/m2 [Error rate]; m1 = AWS/Lambda Errors (FunctionName=pay), Sum\n", "- Threshold: above the expected band, for 1 of the last 1 periods of 90 s\n"}, nil},
		{"composite", map[string]any{"Trigger": nil, "AlarmRule": "ALARM(orders) OR ALARM(payments)", "TriggeringChildren": []any{"arn:one", map[string]any{"Arn": "arn:two"}}},
			[]string{"- Rule: ALARM(orders) OR ALARM(payments)\n", "- Alarms that set it off: `arn:one`, `arn:two`\n"}, []string{"- Metric", "- Threshold"}},
		// Fields of types this doesn't expect cost their lines and nothing
		// more: the alarm still opens its Work.
		{"unexpected types", map[string]any{"AlarmDescription": 7, "OKActions": "none", "Trigger": "a trigger", "StateChangeTime": "just now"},
			[]string{"The alarm has no description.", "- Changed: OK to ALARM at 2026-12-24T19:00:01Z", "- Reason: Threshold"}, []string{"- Metric"}},
	} {
		body := alarmOf(t, edit(c.changes)).Body
		for _, s := range c.has {
			if !strings.Contains(body+"\n", s) {
				t.Errorf("%s: no %q in\n%s", c.name, s, body)
			}
		}
		for _, s := range c.hasnt {
			if strings.Contains(body, s) {
				t.Errorf("%s: %q in\n%s", c.name, s, body)
			}
		}
	}
	for arn, want := range map[string]string{
		"arn:aws-cn:cloudwatch:cn-north-1:123456789012:alarm:orders":        "https://cn-north-1.console.amazonaws.cn/",
		"arn:aws-us-gov:cloudwatch:us-gov-west-1:123456789012:alarm:orders": "https://us-gov-west-1.console.amazonaws-us-gov.com/",
		"arn:aws-iso:cloudwatch:us-iso-east-1:123456789012:alarm:orders":    "",
	} {
		if p := alarmOf(t, edit(map[string]any{"AlarmArn": arn})); !strings.HasPrefix(p.URL, want) || want == "" && p.URL != "" {
			t.Errorf("%s: console %q", arn, p.URL)
		}
	}
}

// An alarm's name may be long enough that its ARN can't be a key as it is.
func TestLongAlarmName(t *testing.T) {
	name := strings.Repeat("é", 255)
	ev := push(t, snstest.Alarm(name, "OK", "ALARM", fired))
	if k := ev.CorrelationKey.ExternalID; ev.Type != sns.TypeAlarmFired || len(k) > 100 || !strings.HasPrefix(k, "alarm/") {
		t.Fatalf("%s keyed %q", ev.Type, k)
	}
	d := match(t, ev, nil, "")
	if err := extension.ValidateDisplay(d.Display); !d.Match || err != nil {
		t.Fatalf("decision %+v: %v", d, err)
	}
}

func TestMessagePayload(t *testing.T) {
	for _, c := range []struct{ message, title string }{{"You are over budget.", "a subject"}, {strings.Repeat("long ", 10_000), "a subject"}} {
		ev := push(t, c.message)
		var p sns.MessagePayload
		if ev.Type != sns.TypeMessage || json.Unmarshal(ev.Data.Data, &p) != nil || p.Title != c.title || p.Topic != snstest.Topic {
			t.Fatalf("%s %+v", ev.Type, p)
		}
		if whole := p.Message == "" && p.Body == c.message; !whole && (p.Message != c.message || !strings.Contains(p.Body, "cut: 50000 bytes in all")) {
			t.Fatalf("a message of %d bytes: body %d, message %d", len(c.message), len(p.Body), len(p.Message))
		}
	}
}

func match(t *testing.T, ev domain.Event, work *domain.Work, config string) extension.RouteDecision {
	t.Helper()
	in := extension.RouteInput{Event: domain.AcceptedEvent{Event: ev, Sequence: 1}, Scope: domain.Scope{ID: scope}, Work: work,
		Route: domain.Route{Name: "alarms", Handler: sns.Name, Binding: "file", Config: domain.Payload{Data: json.RawMessage(config)}}}
	d, err := sns.Route{}.Match(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestRoute(t *testing.T) {
	// The name ends like a generation, which must not read as one.
	name := "orders/g7"
	alarm := func(to string) domain.Event { return push(t, snstest.Alarm(name, "OK", to, fired)) }
	fire, clear, noData := alarm("ALARM"), alarm("OK"), alarm("INSUFFICIENT_DATA")
	first := match(t, fire, nil, "")
	if !first.Match || first.Successor || first.Kind != sns.KindAlarm || first.CreateID != sns.AlarmWork(sns.FixtureSource, "arn:aws:cloudwatch:eu-west-1:123456789012:alarm:"+name) {
		t.Fatalf("fired: %+v", first)
	}
	if d := first.Display; d.Title != name || len(d.Links) != 1 || !strings.Contains(d.Links[0].URL, "console.aws.amazon.com") {
		t.Fatalf("display %+v", d)
	}
	live := &domain.Work{ID: first.CreateID, Kind: sns.KindAlarm, State: domain.WorkWaiting}
	for _, ev := range []domain.Event{fire, clear, noData} {
		if d := match(t, ev, live, ""); !d.Match || d.CreateID != "" || d.Successor {
			t.Errorf("%s with live Work: %+v", ev.Type, d)
		}
	}
	for _, state := range []domain.WorkState{domain.WorkCompleted, domain.WorkFailed, domain.WorkCancelled} {
		done := &domain.Work{ID: first.CreateID, Kind: sns.KindAlarm, State: state}
		second := match(t, fire, done, "")
		if !second.Match || !second.Successor || second.CreateID != first.CreateID+"/g2" || len(second.AttachKeys) != 1 {
			t.Fatalf("fired after %s: %+v", state, second)
		}
		again := match(t, fire, &domain.Work{ID: second.CreateID, Kind: sns.KindAlarm, State: state}, "")
		if again.CreateID != first.CreateID+"/g3" {
			t.Fatalf("fired a third time: %+v", again)
		}
		for _, ev := range []domain.Event{clear, noData} {
			if d := match(t, ev, done, ""); d.Match {
				t.Errorf("%s after %s: %+v", ev.Type, state, d)
			}
		}
	}
	for _, ev := range []domain.Event{clear, noData} {
		if d := match(t, ev, nil, ""); d.Match {
			t.Errorf("%s without Work: %+v", ev.Type, d)
		}
	}
	budget := push(t, "You are over budget.")
	if d := match(t, budget, nil, ""); d.Match {
		t.Errorf("a budget by default: %+v", d)
	}
	if d := match(t, budget, nil, `{"triggers":["message"]}`); !d.Match || d.Kind != sns.KindMessage || d.Display.Title != "a subject" {
		t.Errorf("a budget on a route that takes messages: %+v", d)
	}
	if d := match(t, fire, nil, `{"triggers":["message"]}`); d.Match {
		t.Errorf("an alarm on a route that takes only messages: %+v", d)
	}
	if d := match(t, fire, live, `{"triggers":["message"]}`); !d.Match {
		t.Errorf("a change to live Work: %+v", d)
	}
	other := fire
	other.Source = "sns/elsewhere/cloudwatch"
	other.CorrelationKey = &domain.CorrelationKey{Source: other.Source, ExternalID: "x"}
	if d := match(t, other, nil, ""); d.Match {
		t.Errorf("another scope's alarm: %+v", d)
	}
	if d := match(t, fire, &domain.Work{ID: "w", Kind: "webhook.delivery", State: domain.WorkWaiting}, ""); d.Match {
		t.Errorf("an alarm whose key other Work owns: %+v", d)
	}
}

// The samples a trace offers route as real messages do.
func TestSamples(t *testing.T) {
	in := extension.SampleInput{Now: fired, Scope: domain.Scope{ID: scope, Config: domain.Payload{Data: json.RawMessage(`{"extensions":[{"name":"cloudwatch","type":"sns"},{"name":"web","type":"github"}]}`)}}}
	got := map[string]bool{}
	for _, s := range (sns.Route{}).Samples(context.Background(), in) {
		got[s.ID] = match(t, s.Event, nil, "").Match
	}
	if len(got) != 3 || !got["alarm-fired/cloudwatch"] || got["alarm-ok/cloudwatch"] || got["message/cloudwatch"] {
		t.Fatalf("samples: %v", got)
	}
}

func TestConfigIsChecked(t *testing.T) {
	for _, bad := range []string{`{}`, `{"scope":"a"}`, `{"webhook_secret":"sns"}`, `{"scope":"a","webhook_secret":"other"}`, `{"scope":"a","webhook_secret":"sns","topics":[]}`} {
		if _, err := sns.ParseSettings(json.RawMessage(bad), []string{"sns"}); err == nil {
			t.Errorf("entry %s is accepted", bad)
		}
	}
	for _, bad := range []string{`{"triggers":["budget"]}`, `{"events":[]}`} {
		if _, err := sns.ParseRoute(json.RawMessage(bad)); err == nil {
			t.Errorf("route %s is accepted", bad)
		}
	}
}
