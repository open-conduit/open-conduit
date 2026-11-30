package bootstrap

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extensions/aws"
	"github.com/open-conduit/open-conduit/extensions/aws/awstest"
)

// The aws package's rds-token, run as storage.json's password command,
// signs an RDS IAM authentication token with the identity a container
// credentials endpoint gives it, with no AWS CLI on the path, and a fake
// RDS accepts it for the user it names and no other. Without an identity
// the command fails, and the error says only that it did.
func TestAWSRDSTokenAsPasswordCommand(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	fake := awstest.New(aws.FixtureRegion)
	t.Cleanup(fake.Close)
	fake.AddKey(aws.FixtureKeyID, aws.FixtureSecret, aws.FixtureAccount, "arn:aws:iam::"+aws.FixtureAccount+":role/oc-task")
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "task-auth" {
			http.Error(w, "", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"AccessKeyId": aws.FixtureKeyID, "SecretAccessKey": aws.FixtureSecret,
			"Token": "task-session", "Expiration": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
	}))
	t.Cleanup(endpoint.Close)
	t.Setenv(providerEnv, "aws")
	for k, v := range map[string]string{"AWS_ACCESS_KEY_ID": "", "AWS_SECRET_ACCESS_KEY": "", "AWS_PROFILE": "", "AWS_WEB_IDENTITY_TOKEN_FILE": "", "AWS_ROLE_ARN": "",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI": "", "AWS_CONTAINER_CREDENTIALS_FULL_URI": endpoint.URL + "/creds", "AWS_CONTAINER_AUTHORIZATION_TOKEN": "task-auth",
		"AWS_EC2_METADATA_DISABLED": "true", "AWS_REGION": aws.FixtureRegion, "HOME": t.TempDir(), "AWS_CONFIG_FILE": "", "AWS_SHARED_CREDENTIALS_FILE": "", "PATH": ""} {
		t.Setenv(k, v)
	}
	ask := passwordChoice{Command: exe, Args: []string{"extension-run", "aws", aws.RDSToken, "--host", "db.internal", "--port", "5432", "--user", "oc"}}.credential()
	token, err := ask(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := fake.CheckDBToken(token, "db.internal:5432", "oc", time.Now()); err != nil {
		t.Fatalf("the fake refused the token: %v", err)
	}
	if !strings.Contains(token, "X-Amz-Security-Token=task-session") {
		t.Fatalf("the token doesn't carry the container's session: %s", token)
	}
	if err := fake.CheckDBToken(token, "db.internal:5432", "admin", time.Now()); err == nil {
		t.Fatal("control: a token for oc was accepted for admin")
	}
	t.Setenv("AWS_CONTAINER_AUTHORIZATION_TOKEN", "wrong")
	if got, err := ask(context.Background()); err == nil || got != "" || !strings.Contains(err.Error(), "exited with status 1") {
		t.Fatalf("no identity: %q, %v", got, err)
	}
}
