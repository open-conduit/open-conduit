// Package snstest is a fake of the parts of Amazon SNS an HTTPS endpoint
// deals with: it signs messages as SNS does, serves the certificate they
// are checked with, and takes a subscription's confirmation. It is an
// http.RoundTripper, so a test's requests to SNS's real host names reach it
// and nothing leaves the process.
package snstest

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Topic is the fake's topic.
const Topic = "arn:aws:sns:eu-west-1:123456789012:alarms"

// Host is SNS's host in the topic's region.
const Host = "sns.eu-west-1.amazonaws.com"

// CertURL is where the fake's certificate is served.
const CertURL = "https://" + Host + "/SimpleNotificationService-fake.pem"

// key and cert are the fake's signing certificate, made once.
var key, cert = func() (*rsa.PrivateKey, []byte) {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	t := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "sns.amazonaws.com"}, NotBefore: time.Unix(0, 0), NotAfter: time.Unix(1<<33, 0)}
	der, err := x509.CreateCertificate(rand.Reader, t, t, &k.PublicKey, k)
	if err != nil {
		panic(err)
	}
	return k, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}()

// SNS is the fake.
type SNS struct {
	mu       sync.Mutex
	requests []string
	down     bool
	refuse   int
	redirect string
}

// New returns a fake that answers every request as SNS would.
func New() *SNS { return &SNS{} }

// Down makes the fake unreachable, or reachable again.
func (s *SNS) Down(down bool) { s.mu.Lock(); defer s.mu.Unlock(); s.down = down }

// Refuse makes the fake answer every request with status (0 to stop).
func (s *SNS) Refuse(status int) { s.mu.Lock(); defer s.mu.Unlock(); s.refuse = status }

// Redirect makes the fake redirect every request to url ("" to stop).
func (s *SNS) Redirect(url string) { s.mu.Lock(); defer s.mu.Unlock(); s.redirect = url }

// Requests are the URLs asked for so far.
func (s *SNS) Requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.requests...)
}

// RoundTrip implements http.RoundTripper.
func (s *SNS) RoundTrip(r *http.Request) (*http.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, r.URL.String())
	answer := func(status int, body []byte) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body)), Request: r}, nil
	}
	switch {
	case s.down:
		return nil, errors.New("connection refused")
	case s.refuse != 0:
		return answer(s.refuse, nil)
	case s.redirect != "":
		res, err := answer(http.StatusFound, nil)
		res.Header.Set("Location", s.redirect)
		return res, err
	case strings.HasSuffix(r.URL.Path, ".pem"):
		return answer(http.StatusOK, cert)
	case r.URL.Query().Get("Action") == "ConfirmSubscription":
		return answer(http.StatusOK, []byte("<ConfirmSubscriptionResponse/>"))
	}
	return answer(http.StatusNotFound, nil)
}

// Fields are a message's JSON fields.
type Fields map[string]string

// Notification is an unsigned notification with a subject.
func Notification(id, subject, message string) Fields {
	return Fields{"Type": "Notification", "MessageId": id, "TopicArn": Topic, "Subject": subject, "Message": message, "Timestamp": "2026-12-24T19:00:01.000Z",
		"SignatureVersion": "1", "SigningCertURL": CertURL, "UnsubscribeURL": "https://" + Host + "/?Action=Unsubscribe"}
}

// Confirmation is an unsigned SubscriptionConfirmation, or an
// UnsubscribeConfirmation.
func Confirmation(typ, id string) Fields {
	return Fields{"Type": typ, "MessageId": id, "TopicArn": Topic, "Message": "You have chosen to subscribe to the topic.", "Timestamp": "2026-12-24T18:00:00.000Z",
		"Token": "t0", "SubscribeURL": "https://" + Host + "/?Action=ConfirmSubscription&TopicArn=" + Topic + "&Token=t0", "SignatureVersion": "1", "SigningCertURL": CertURL}
}

// With is f with a field changed.
func (f Fields) With(name, value string) Fields {
	out := Fields{}
	for k, v := range f {
		out[k] = v
	}
	out[name] = value
	return out
}

// Without is f with a field left out.
func (f Fields) Without(name string) Fields {
	out := f.With(name, "")
	delete(out, name)
	return out
}

// Body is the message as SNS POSTs it, signed with its SignatureVersion.
func (f Fields) Body() []byte {
	names := []string{"Message", "MessageId", "Subject", "Timestamp", "TopicArn", "Type"}
	if f["Type"] != "Notification" {
		names = []string{"Message", "MessageId", "SubscribeURL", "Timestamp", "Token", "TopicArn", "Type"}
	}
	var text strings.Builder
	for _, n := range names {
		if v, ok := f[n]; ok {
			fmt.Fprintf(&text, "%s\n%s\n", n, v)
		}
	}
	hash, sum := crypto.SHA1, func() []byte { s := sha1.Sum([]byte(text.String())); return s[:] }()
	if f["SignatureVersion"] == "2" {
		s := sha256.Sum256([]byte(text.String()))
		hash, sum = crypto.SHA256, s[:]
	}
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, hash, sum)
	if err != nil {
		panic(err)
	}
	b, _ := json.Marshal(f.With("Signature", base64.StdEncoding.EncodeToString(sig)))
	return b
}

// Alarm is the Message CloudWatch sends when the alarm called name changes
// from one state to another, with an OK action.
func Alarm(name, from, to string, at time.Time) string {
	b, _ := json.Marshal(map[string]any{
		"AlarmName": name, "AlarmDescription": "Orders are backing up.\n\nRestart the worker, then check `orders-dlq`.", "AWSAccountId": "123456789012",
		"AlarmConfigurationUpdatedTimestamp": "2026-12-01T09:00:00.000+0000", "NewStateValue": to, "OldStateValue": from,
		"NewStateReason":  "Threshold Crossed: 2 out of the last 3 datapoints were greater than the threshold (100.0).",
		"StateChangeTime": at.UTC().Format("2006-01-02T15:04:05.000-0700"), "Region": "EU (Ireland)",
		"AlarmArn":  "arn:aws:cloudwatch:eu-west-1:123456789012:alarm:" + name,
		"OKActions": []string{Topic}, "AlarmActions": []string{Topic}, "InsufficientDataActions": []string{},
		"Trigger": map[string]any{"MetricName": "ApproximateNumberOfMessagesVisible", "Namespace": "AWS/SQS", "StatisticType": "Statistic", "Statistic": "AVERAGE", "Unit": nil,
			"Dimensions": []any{map[string]string{"name": "QueueName", "value": "orders"}}, "Period": 300, "EvaluationPeriods": 3, "DatapointsToAlarm": 2,
			"ComparisonOperator": "GreaterThanThreshold", "Threshold": 100.0, "TreatMissingData": "missing", "EvaluateLowSampleCountPercentile": ""}})
	return string(b)
}
