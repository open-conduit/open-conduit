package aws_test

import (
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extensions/aws"
	"github.com/open-conduit/open-conduit/extensions/aws/awstest"
)

// The token is what botocore's generate_db_auth_token prints for the same
// key, endpoint, user and clock (2026-11-30 12:00:00 UTC), with and
// without a session token: the same endpoint, parameters and signature
// (botocore puts the session token after the signed headers; the order of
// a query's parameters doesn't change it). Another key is the negative
// control.
func TestDBAuthTokenMatchesBotocore(t *testing.T) {
	signedAt := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	const prefix = "db.example.eu-west-2.rds.amazonaws.com:5432/?Action=connect&DBUser=oc_user&X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIDEXAMPLE%2F20261130%2Feu-west-2%2Frds-db%2Faws4_request&X-Amz-Date=20261130T120000Z&X-Amz-Expires=900&X-Amz-SignedHeaders=host"
	same := func(a, b string) bool {
		ua, err1 := url.Parse("https://" + a)
		ub, err2 := url.Parse("https://" + b)
		return err1 == nil && err2 == nil && ua.Host == ub.Host && ua.Path == ub.Path && reflect.DeepEqual(ua.Query(), ub.Query())
	}
	for _, c := range []struct{ token, want string }{
		{"", prefix + "&X-Amz-Signature=fefeaa8e20d2e1c23eec5eecf30f38f52e7bff96a787509707967877a0ff60ae"},
		{"FQoGZXIvYXdzEXAMPLETOKEN", prefix + "&X-Amz-Security-Token=FQoGZXIvYXdzEXAMPLETOKEN&X-Amz-Signature=82593bfc4cccb8cfc0a74c3fbe7b0ea036cfe8c32fa4d580480de6bc1dcb86eb"},
	} {
		keys := aws.Keys{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY", SessionToken: c.token}
		got, err := aws.DBAuthToken(keys, "db.example.eu-west-2.rds.amazonaws.com", 5432, "oc_user", "eu-west-2", signedAt)
		if err != nil || !same(got, c.want) {
			t.Fatalf("got  %s (%v)\nwant %s", got, err, c.want)
		}
		keys.SecretAccessKey = "another"
		if other, _ := aws.DBAuthToken(keys, "db.example.eu-west-2.rds.amazonaws.com", 5432, "oc_user", "eu-west-2", signedAt); same(other, c.want) {
			t.Fatal("control: another key signed the same token")
		}
	}
}

// A token is refused without what it needs to name: a host, a port, a
// user, a region and an identity.
func TestDBAuthTokenRefusesWhatItCantSign(t *testing.T) {
	keys := aws.Keys{AccessKeyID: "AKID", SecretAccessKey: "s"}
	for name, f := range map[string]func() (string, error){
		"no host":     func() (string, error) { return aws.DBAuthToken(keys, "", 5432, "u", "eu-west-2", at) },
		"a path":      func() (string, error) { return aws.DBAuthToken(keys, "db/x", 5432, "u", "eu-west-2", at) },
		"no port":     func() (string, error) { return aws.DBAuthToken(keys, "db", 0, "u", "eu-west-2", at) },
		"no user":     func() (string, error) { return aws.DBAuthToken(keys, "db", 5432, "", "eu-west-2", at) },
		"no region":   func() (string, error) { return aws.DBAuthToken(keys, "db", 5432, "u", "", at) },
		"no identity": func() (string, error) { return aws.DBAuthToken(aws.Keys{}, "db", 5432, "u", "eu-west-2", at) },
	} {
		if tok, err := f(); err == nil || tok != "" {
			t.Errorf("%s: signed %q", name, tok)
		}
	}
}

// The fake checks a token as RDS would: the one signed for the endpoint
// and user by a key it knows passes until it expires; another user,
// endpoint, a changed signature, an unknown key or an expired token fails.
func TestFakeChecksDBTokens(t *testing.T) {
	fake := awstest.New(aws.FixtureRegion)
	t.Cleanup(fake.Close)
	fake.AddKey(aws.FixtureKeyID, aws.FixtureSecret, aws.FixtureAccount, "arn:aws:iam::"+aws.FixtureAccount+":user/oc")
	keys := aws.Keys{AccessKeyID: aws.FixtureKeyID, SecretAccessKey: aws.FixtureSecret, SessionToken: "tok"}
	token, err := aws.DBAuthToken(keys, "db.internal", 5432, "oc", aws.FixtureRegion, at)
	if err != nil {
		t.Fatal(err)
	}
	if err := fake.CheckDBToken(token, "db.internal:5432", "oc", at.Add(14*time.Minute)); err != nil {
		t.Fatalf("a good token: %v", err)
	}
	unknown, _ := aws.DBAuthToken(aws.Keys{AccessKeyID: "AKIAUNKNOWN", SecretAccessKey: "s"}, "db.internal", 5432, "oc", aws.FixtureRegion, at)
	for name, c := range map[string]struct {
		token, endpoint, user string
		at                    time.Time
	}{
		"another user":     {token, "db.internal:5432", "admin", at},
		"another endpoint": {token, "db.other:5432", "oc", at},
		"changed":          {strings.Replace(token, "X-Amz-Signature=", "X-Amz-Signature=0", 1), "db.internal:5432", "oc", at},
		"unknown key":      {unknown, "db.internal:5432", "oc", at},
		"expired":          {token, "db.internal:5432", "oc", at.Add(aws.DBTokenLifetime)},
	} {
		if err := fake.CheckDBToken(c.token, c.endpoint, c.user, c.at); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
