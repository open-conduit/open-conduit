package aws_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extensions/aws"
	"github.com/open-conduit/open-conduit/extensions/aws/awstest"
)

// envOf is an environment of exactly these variables, with instance
// metadata off unless it is named, so no test reaches the real service.
func envOf(vars map[string]string) func(string) string {
	return func(k string) string {
		if v, ok := vars[k]; ok {
			return v
		}
		if k == "AWS_EC2_METADATA_DISABLED" {
			return "true"
		}
		return ""
	}
}

func served(id string, expires time.Time) []byte {
	b, _ := json.Marshal(map[string]string{"Code": "Success", "AccessKeyId": id, "SecretAccessKey": "secret-" + id, "Token": "token-" + id, "Expiration": expires.Format(time.RFC3339)})
	return b
}

// containerEndpoint is a fake container credentials endpoint that wants
// auth as its Authorization header ("" for none) and counts its calls.
func containerEndpoint(t *testing.T, auth string, expires func() time.Time) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v2/credentials/task" || r.Header.Get("Authorization") != auth {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write(served("ASIACONTAINER", expires()))
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

// ECS's relative URI, with no authorization token: the credentials are
// read, kept, and read again once they near their expiry.
func TestAmbientContainerRelativeURI(t *testing.T) {
	clock := at
	srv, calls := containerEndpoint(t, "", func() time.Time { return clock.Add(time.Hour) })
	a := &aws.Ambient{Getenv: envOf(map[string]string{"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI": "/v2/credentials/task"}),
		ContainerHost: strings.TrimPrefix(srv.URL, "http://"), Now: func() time.Time { return clock }}
	for i := 0; i < 2; i++ {
		k, err := a.Keys(context.Background())
		if err != nil || k.AccessKeyID != "ASIACONTAINER" || k.SecretAccessKey != "secret-ASIACONTAINER" || k.SessionToken != "token-ASIACONTAINER" {
			t.Fatalf("keys %+v, %v", k, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("read the endpoint %d times before expiry", calls.Load())
	}
	// The negative control for caching: credentials five minutes from
	// expiry are read again.
	clock = at.Add(56 * time.Minute)
	if _, err := a.Keys(context.Background()); err != nil || calls.Load() != 2 {
		t.Fatalf("not refreshed near expiry: %d calls, %v", calls.Load(), err)
	}
}

// A full URI on loopback with an authorization token, from the
// environment or from a file (EKS Pod Identity's), which wins over the
// variable. Without the token the endpoint refuses, and so does the chain.
func TestAmbientContainerFullURIWithToken(t *testing.T) {
	srv, _ := containerEndpoint(t, "Bearer pod-token", func() time.Time { return at.Add(time.Hour) })
	full := srv.URL + "/v2/credentials/task"
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("Bearer pod-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, vars := range map[string]map[string]string{
		"token":      {"AWS_CONTAINER_CREDENTIALS_FULL_URI": full, "AWS_CONTAINER_AUTHORIZATION_TOKEN": "Bearer pod-token"},
		"token file": {"AWS_CONTAINER_CREDENTIALS_FULL_URI": full, "AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE": file, "AWS_CONTAINER_AUTHORIZATION_TOKEN": "stale"},
	} {
		a := &aws.Ambient{Getenv: envOf(vars), Now: now}
		if k, err := a.Keys(context.Background()); err != nil || k.AccessKeyID != "ASIACONTAINER" {
			t.Errorf("%s: %+v, %v", name, k, err)
		}
	}
	a := &aws.Ambient{Getenv: envOf(map[string]string{"AWS_CONTAINER_CREDENTIALS_FULL_URI": full}), Now: now}
	k, err := a.Keys(context.Background())
	if !errors.Is(err, aws.ErrNoBaseIdentity) || !strings.Contains(err.Error(), "HTTP 401") || k.AccessKeyID != "" {
		t.Fatalf("no token: %+v, %v", k, err)
	}
}

// A full URI over plain HTTP is used only at an address AWS documents:
// one elsewhere is refused before anything is sent, as is a host name
// that resolves elsewhere. The same name resolving to loopback is used,
// the control.
func TestAmbientContainerRefusesOtherHosts(t *testing.T) {
	srv, calls := containerEndpoint(t, "", func() time.Time { return at.Add(time.Hour) })
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	resolvesTo := func(ips ...string) func(context.Context, string) ([]string, error) {
		return func(context.Context, string) ([]string, error) { return ips, nil }
	}
	for name, c := range map[string]struct {
		uri    string
		lookup func(context.Context, string) ([]string, error)
	}{
		"private address": {"http://10.0.0.5:" + port + "/v2/credentials/task", nil},
		"public address":  {"http://203.0.113.7:" + port + "/v2/credentials/task", nil},
		"metadata":        {"http://169.254.169.254:" + port + "/v2/credentials/task", nil},
		"name elsewhere":  {"http://creds.example:" + port + "/v2/credentials/task", resolvesTo("10.0.0.5")},
		"mixed answers":   {"http://creds.example:" + port + "/v2/credentials/task", resolvesTo("127.0.0.1", "10.0.0.5")},
	} {
		a := &aws.Ambient{Getenv: envOf(map[string]string{"AWS_CONTAINER_CREDENTIALS_FULL_URI": c.uri}), LookupHost: c.lookup, Now: now}
		if k, err := a.Keys(context.Background()); !errors.Is(err, aws.ErrNoBaseIdentity) || !strings.Contains(err.Error(), "doesn't document") || k.AccessKeyID != "" {
			t.Errorf("%s: %+v, %v", name, k, err)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("a refused endpoint was called %d times", calls.Load())
	}
	a := &aws.Ambient{Getenv: envOf(map[string]string{"AWS_CONTAINER_CREDENTIALS_FULL_URI": "http://creds.example:" + port + "/v2/credentials/task"}),
		LookupHost: resolvesTo("127.0.0.1"), Now: now}
	if k, err := a.Keys(context.Background()); err != nil || k.AccessKeyID != "ASIACONTAINER" {
		t.Fatalf("a name on loopback: %+v, %v", k, err)
	}
}

// EKS IRSA: the token file is exchanged with a fake STS for the role's
// credentials, which then sign as the assumed role. It comes before the
// container endpoint. A token STS doesn't accept fails the chain rather
// than falling through.
func TestAmbientWebIdentity(t *testing.T) {
	fake := awstest.New(aws.FixtureRegion)
	t.Cleanup(fake.Close)
	fake.Now = now
	role := "arn:aws:iam::" + aws.FixtureAccount + ":role/oc-daemon"
	fake.AddWebIdentity("oidc-token", role)
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("oidc-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	container, calls := containerEndpoint(t, "", func() time.Time { return at.Add(time.Hour) })
	vars := map[string]string{"AWS_WEB_IDENTITY_TOKEN_FILE": file, "AWS_ROLE_ARN": role, "AWS_ROLE_SESSION_NAME": "oc-test",
		"AWS_REGION": aws.FixtureRegion, "AWS_ENDPOINT_URL_STS": fake.URL, "AWS_CONTAINER_CREDENTIALS_FULL_URI": container.URL + "/v2/credentials/task"}
	a := &aws.Ambient{Getenv: envOf(vars), Now: now}
	k, err := a.Keys(context.Background())
	if err != nil || !strings.HasPrefix(k.AccessKeyID, "ASIA") || k.SessionToken == "" {
		t.Fatalf("keys %+v, %v", k, err)
	}
	if got := fake.Assumed(); len(got) != 1 || got[0].RoleARN != role || got[0].SessionName != "oc-test" {
		t.Fatalf("assumed %+v", got)
	}
	sts := &aws.STS{Region: aws.FixtureRegion, Endpoint: fake.URL, Now: now, Keys: func(context.Context) (aws.Keys, error) { return k, nil }}
	if id, err := sts.CallerIdentity(context.Background()); err != nil || !strings.HasSuffix(id.ARN, ":assumed-role/oc-daemon/oc-test") {
		t.Fatalf("identity %+v, %v", id, err)
	}
	if calls.Load() != 0 {
		t.Fatal("the container endpoint was asked before web identity")
	}
	if err := os.WriteFile(file, []byte("forged-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	b := &aws.Ambient{Getenv: envOf(vars), Now: now}
	if k, err := b.Keys(context.Background()); !errors.Is(err, aws.ErrNoBaseIdentity) || !strings.Contains(err.Error(), "InvalidIdentityToken") || k.AccessKeyID != "" || calls.Load() != 0 {
		t.Fatalf("a forged token: %+v, %v", k, err)
	}
	// A token file with no role is set up wrong, and fails the chain.
	delete(vars, "AWS_ROLE_ARN")
	c := &aws.Ambient{Getenv: envOf(vars), Now: now}
	if k, err := c.Keys(context.Background()); !errors.Is(err, aws.ErrNoBaseIdentity) || !strings.Contains(err.Error(), "needs both") || k.AccessKeyID != "" || calls.Load() != 0 {
		t.Fatalf("a token file with no role: %+v, %v", k, err)
	}
}

// fakeIMDS is a fake EC2 instance metadata service that serves only
// IMDSv2, or only IMDSv1 when v1, and counts the reads made without a
// session.
func fakeIMDS(t *testing.T, v1 bool, expires func() time.Time) (*httptest.Server, *atomic.Int64, *atomic.Int64) {
	t.Helper()
	var reads, unsessioned atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Path == "/latest/api/token" {
			if v1 || r.Header.Get("X-Aws-Ec2-Metadata-Token-Ttl-Seconds") == "" {
				http.Error(w, "", http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte("imds-session"))
			return
		}
		if r.Header.Get("X-Aws-Ec2-Metadata-Token") != "imds-session" {
			unsessioned.Add(1)
			if !v1 {
				http.Error(w, "", http.StatusUnauthorized)
				return
			}
		}
		switch r.URL.Path {
		case "/latest/meta-data/iam/security-credentials/":
			_, _ = w.Write([]byte("oc-instance\n"))
		case "/latest/meta-data/iam/security-credentials/oc-instance":
			reads.Add(1)
			_, _ = w.Write(served("ASIAINSTANCE", expires()))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &reads, &unsessioned
}

// EC2's instance profile through IMDSv2, read again once it nears
// expiry. A service that offers only IMDSv1 is refused: no read is made
// without a session.
func TestAmbientInstanceMetadata(t *testing.T) {
	clock := at
	srv, reads, unsessioned := fakeIMDS(t, false, func() time.Time { return clock.Add(6 * time.Hour) })
	a := &aws.Ambient{Getenv: envOf(map[string]string{"AWS_EC2_METADATA_DISABLED": "", "AWS_EC2_METADATA_SERVICE_ENDPOINT": srv.URL}), Now: func() time.Time { return clock }}
	for i := 0; i < 2; i++ {
		if k, err := a.Keys(context.Background()); err != nil || k.AccessKeyID != "ASIAINSTANCE" || k.SessionToken != "token-ASIAINSTANCE" {
			t.Fatalf("keys %+v, %v", k, err)
		}
	}
	if reads.Load() != 1 {
		t.Fatalf("read %d times before expiry", reads.Load())
	}
	clock = at.Add(5*time.Hour + 56*time.Minute)
	if _, err := a.Keys(context.Background()); err != nil || reads.Load() != 2 || unsessioned.Load() != 0 {
		t.Fatalf("reads %d, unsessioned %d, %v", reads.Load(), unsessioned.Load(), err)
	}
	v1, _, v1unsessioned := fakeIMDS(t, true, func() time.Time { return at.Add(time.Hour) })
	b := &aws.Ambient{Getenv: envOf(map[string]string{"AWS_EC2_METADATA_DISABLED": "", "AWS_EC2_METADATA_SERVICE_ENDPOINT": v1.URL}), Now: now}
	if k, err := b.Keys(context.Background()); !errors.Is(err, aws.ErrNoBaseIdentity) || k.AccessKeyID != "" || v1unsessioned.Load() != 0 {
		t.Fatalf("IMDSv1 only: %+v, %v, %d unsessioned reads", k, err, v1unsessioned.Load())
	}
}

// The chain's order: the environment's key pair before everything, and
// a container endpoint before instance metadata. With no source and
// instance metadata off there is no identity.
func TestAmbientChainOrder(t *testing.T) {
	container, containerCalls := containerEndpoint(t, "", func() time.Time { return at.Add(time.Hour) })
	imds, imdsReads, _ := fakeIMDS(t, false, func() time.Time { return at.Add(time.Hour) })
	all := map[string]string{"AWS_ACCESS_KEY_ID": "AKIAENV", "AWS_SECRET_ACCESS_KEY": "s",
		"AWS_CONTAINER_CREDENTIALS_FULL_URI": container.URL + "/v2/credentials/task",
		"AWS_EC2_METADATA_DISABLED":          "", "AWS_EC2_METADATA_SERVICE_ENDPOINT": imds.URL}
	if k, err := (&aws.Ambient{Getenv: envOf(all), Now: now}).Keys(context.Background()); err != nil || k.AccessKeyID != "AKIAENV" || containerCalls.Load() != 0 {
		t.Fatalf("environment: %+v, %v", k, err)
	}
	delete(all, "AWS_ACCESS_KEY_ID")
	// A bare AWS_ROLE_ARN isn't web identity: the chain goes on to the
	// container endpoint.
	all["AWS_ROLE_ARN"] = "arn:aws:iam::" + aws.FixtureAccount + ":role/elsewhere"
	if k, err := (&aws.Ambient{Getenv: envOf(all), Now: now}).Keys(context.Background()); err != nil || k.AccessKeyID != "ASIACONTAINER" || imdsReads.Load() != 0 {
		t.Fatalf("container: %+v, %v", k, err)
	}
	delete(all, "AWS_CONTAINER_CREDENTIALS_FULL_URI")
	if k, err := (&aws.Ambient{Getenv: envOf(all), Now: now}).Keys(context.Background()); err != nil || k.AccessKeyID != "ASIAINSTANCE" || containerCalls.Load() != 1 {
		t.Fatalf("instance: %+v, %v", k, err)
	}
	if _, err := (&aws.Ambient{Getenv: envOf(nil), Now: now}).Keys(context.Background()); !errors.Is(err, aws.ErrNoBaseIdentity) {
		t.Fatalf("nothing: %v", err)
	}
}
