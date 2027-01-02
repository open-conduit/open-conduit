package aws_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/extensions/aws"
	"github.com/open-conduit/open-conduit/extensions/aws/awstest"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk/sdktest"
)

// secretsHarness serves the package's secret scheme against the fake,
// with the daemon's own identity the fixture's key pair (or none) and the
// environment env.
func secretsHarness(t testing.TB, identity bool, env map[string]string) (*sdktest.Host, *awstest.Server) {
	t.Helper()
	fake := awstest.New(aws.FixtureRegion)
	fake.Now = now
	t.Cleanup(fake.Close)
	aws.SeedFixture(fake)
	fake.AddSecret("prod/github", "ghp_plain", false)
	fake.AddSecret("prod/app", `{"token":"tok-1","port":5432}`, false)
	fake.AddSecret("prod/locked", "nope", true)
	fake.AddSecret("arn:aws:secretsmanager:"+aws.FixtureRegion+":111122223333:secret:prod/arn-AbCdEf", "by-arn", false)
	if env == nil {
		env = map[string]string{"AWS_REGION": aws.FixtureRegion}
	}
	env["AWS_ENDPOINT_URL_SECRETS_MANAGER"] = fake.URL
	ext := aws.Build(aws.Options{Now: now, Getenv: func(k string) string { return env[k] }, Ambient: func(string) func(context.Context) (aws.Keys, error) {
		return func(context.Context) (aws.Keys, error) {
			if !identity {
				return aws.Keys{}, aws.ErrNoBaseIdentity
			}
			return aws.Keys{AccessKeyID: aws.FixtureKeyID, SecretAccessKey: aws.FixtureSecret}, nil
		}
	}})
	return sdktest.New(t, ext), fake
}

func TestSecretsManagerScheme(t *testing.T) {
	h, _ := secretsHarness(t, true, nil)
	ctx := context.Background()
	for ref, want := range map[string]string{
		"prod/github":    "ghp_plain",
		"prod/app#token": "tok-1",
		"arn:aws:secretsmanager:" + aws.FixtureRegion + ":111122223333:secret:prod/arn-AbCdEf": "by-arn",
	} {
		got, err := h.ServeSecret(ctx, aws.SecretScheme, ref)
		if err != nil || got.Value != want || got.Code != "" {
			t.Errorf("%s: %+v, %v; want %q", ref, got, err, want)
		}
	}
	for ref, code := range map[string]string{
		"prod/missing":  "not_found",
		"prod/locked":   "denied",
		"prod/app#port": "key_missing",
		"prod/app#nope": "key_missing",
		"prod/github#k": "not_json",
		"#token":        "invalid_reference",
		"prod/app#a#b":  "invalid_reference",
	} {
		got, err := h.ServeSecret(ctx, aws.SecretScheme, ref)
		if err != nil || got.Code != code || got.Value != "" {
			t.Errorf("%s: %+v, %v; want refusal %s", ref, got, err, code)
		}
	}
}

func TestSecretsManagerSchemeNeedsTheDaemonsIdentityAndRegion(t *testing.T) {
	h, _ := secretsHarness(t, false, nil)
	if got, err := h.ServeSecret(context.Background(), aws.SecretScheme, "prod/github"); err != nil || got.Code != "no_identity" {
		t.Fatalf("%+v, %v", got, err)
	}
	h, _ = secretsHarness(t, true, map[string]string{})
	if got, err := h.ServeSecret(context.Background(), aws.SecretScheme, "prod/github"); err != nil || got.Code != "no_region" {
		t.Fatalf("%+v, %v", got, err)
	}
	// An ARN names its own region.
	h, _ = secretsHarness(t, true, map[string]string{})
	arn := "arn:aws:secretsmanager:" + aws.FixtureRegion + ":111122223333:secret:prod/arn-AbCdEf"
	if got, err := h.ServeSecret(context.Background(), aws.SecretScheme, arn); err != nil || got.Value != "by-arn" {
		t.Fatalf("%+v, %v", got, err)
	}
}

func TestSecretsManagerRefusalsNeverCarryAWSsText(t *testing.T) {
	h, _ := secretsHarness(t, true, map[string]string{"AWS_REGION": "us-east-1"})
	// Signed for the wrong region: the fake refuses the signature.
	got, err := h.ServeSecret(context.Background(), aws.SecretScheme, "prod/github")
	if err != nil || got.Code != "identity_refused" || strings.Contains(got.Code, "prod") {
		t.Fatalf("%+v, %v", got, err)
	}
}

func TestManifestDeclaresTheSecretScheme(t *testing.T) {
	m := aws.Manifest()
	if len(m.Provides.SecretSchemes) != 1 || m.Provides.SecretSchemes[0].Scheme != "aws-sm" {
		t.Fatalf("%+v", m.Provides.SecretSchemes)
	}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
}

// The package's write side passes the shared secret writer cases over the
// wire, against the fake Secrets Manager.
func TestSecretsManagerStoreConforms(t *testing.T) {
	conformance.RunSecretWriter(t, func(t testing.TB) (conformance.WritableSecretProvider, string) {
		h, _ := secretsHarness(t, true, nil)
		return h.SecretProvider(aws.SecretScheme), aws.SecretScheme
	})
}

func TestSecretsManagerStore(t *testing.T) {
	ctx := context.Background()
	h, fake := secretsHarness(t, true, nil)
	// The default prefix.
	store := func(name, value string, config json.RawMessage) (protocol.SecretStoreResult, error) {
		return h.StoreSecret(ctx, protocol.SecretStoreParams{Scheme: aws.SecretScheme, Name: name, Value: value, Config: config, Owner: "store-a"})
	}
	got, err := store("github-token", "ghp_one", nil)
	if err != nil || got.Reference != "open-conduit/github-token" || got.Code != "" {
		t.Fatalf("%+v, %v", got, err)
	}
	if v, ok, _ := fake.Secret("open-conduit/github-token"); !ok || v != "ghp_one" {
		t.Fatalf("stored %q, %v", v, ok)
	}
	// The operator's prefix and KMS key.
	if tags := fake.SecretTags("open-conduit/github-token"); tags[aws.OwnerTag] != "store-a" {
		t.Fatalf("created with tags %v", tags)
	}
	got, err = store("slack-bot", "xoxb", json.RawMessage(`{"prefix": "prod/oc/", "kms_key_id": "alias/oc"}`))
	if err != nil || got.Reference != "prod/oc/slack-bot" {
		t.Fatalf("%+v, %v", got, err)
	}
	if k := fake.SecretKMSKey("prod/oc/slack-bot"); k != "alias/oc" {
		t.Fatalf("created with KMS key %q", k)
	}
	// A secret scheduled for deletion is restored and replaced.
	if res, err := h.DeleteSecret(ctx, protocol.SecretDeleteParams{Scheme: aws.SecretScheme, Reference: "open-conduit/github-token", Owner: "store-a"}); err != nil || res.Code != "" {
		t.Fatalf("%+v, %v", res, err)
	}
	if _, _, deleting := fake.Secret("open-conduit/github-token"); !deleting {
		t.Fatal("delete did not schedule the secret for deletion")
	}
	if got, err = store("github-token", "ghp_two", nil); err != nil || got.Code != "" {
		t.Fatalf("%+v, %v", got, err)
	}
	if v, _, deleting := fake.Secret("open-conduit/github-token"); v != "ghp_two" || deleting {
		t.Fatalf("restored %q, deleting %v", v, deleting)
	}
	// A secret another store, or something outside Open Conduit, made is
	// neither replaced nor deleted.
	fake.AddSecret("open-conduit/terraform-made", "theirs", false)
	if got, err := store("terraform-made", "mine", nil); err != nil || got.Code != "exists_unowned" {
		t.Fatalf("untagged: %+v, %v", got, err)
	}
	other := protocol.SecretStoreParams{Scheme: aws.SecretScheme, Name: "github-token", Value: "clobber", Owner: "store-b"}
	if got, err := h.StoreSecret(ctx, other); err != nil || got.Code != "exists_unowned" {
		t.Fatalf("another store's: %+v, %v", got, err)
	}
	for _, ref := range []string{"open-conduit/github-token", "open-conduit/terraform-made"} {
		if res, err := h.DeleteSecret(ctx, protocol.SecretDeleteParams{Scheme: aws.SecretScheme, Reference: ref, Owner: "store-b"}); err != nil || res.Code != "exists_unowned" {
			t.Fatalf("delete %s: %+v, %v", ref, res, err)
		}
	}
	if v, _, deleting := fake.Secret("open-conduit/github-token"); v != "ghp_two" || deleting {
		t.Fatalf("another store changed it: %q, %v", v, deleting)
	}
	if v, _, _ := fake.Secret("open-conduit/terraform-made"); v != "theirs" {
		t.Fatalf("replaced an unowned secret: %q", v)
	}
	// Refusals carry safe codes, never the value.
	fake.AddSecret("open-conduit/locked", "x", true)
	for name, c := range map[string]struct {
		name, config, code string
	}{
		"denied":         {"locked", "", "denied"},
		"unknown config": {"a", `{"region": "us-east-1"}`, "invalid_config"},
		"bad prefix":     {"a", `{"prefix": "has space/"}`, "invalid_name"},
	} {
		var config json.RawMessage
		if c.config != "" {
			config = json.RawMessage(c.config)
		}
		got, err := store(c.name, "s3cr3t", config)
		if err != nil || got.Code != c.code || got.Reference != "" || strings.Contains(got.Code, "s3cr3t") {
			t.Errorf("%s: %+v, %v; want %s", name, got, err, c.code)
		}
	}
	// A CreateSecret Secrets Manager finds malformed is refused as such, not
	// as whatever describing a secret that isn't there answers, even where
	// the describe is denied.
	fake.InvalidRequest = func(target, id string) bool { return target == "CreateSecret" }
	fake.AddSecret("open-conduit/describe-denied", "x", true)
	for _, name := range []string{"malformed", "describe-denied", "github-token"} {
		got, err := store(name, "s3cr3t", nil)
		want := "invalid_request"
		if name == "github-token" {
			// One that exists, isn't scheduled for deletion and is
			// another store's is still refused as unowned.
			got, err = h.StoreSecret(ctx, other)
			want = "exists_unowned"
		}
		if err != nil || got.Code != want || got.Reference != "" {
			t.Errorf("%s: %+v, %v; want %s", name, got, err, want)
		}
	}
	fake.InvalidRequest = nil
	h, _ = secretsHarness(t, false, nil)
	if got, err := h.StoreSecret(ctx, protocol.SecretStoreParams{Scheme: aws.SecretScheme, Name: "a", Value: "b", Owner: "store-a"}); err != nil || got.Code != "no_identity" {
		t.Fatalf("%+v, %v", got, err)
	}
}

func TestManifestDeclaresTheSchemeWritable(t *testing.T) {
	if m := aws.Manifest(); !m.Provides.SecretSchemes[0].Writable || !slices.Contains(m.Enabled(), "secret.store") {
		t.Fatalf("%+v", m.Provides.SecretSchemes)
	}
}

// A wrong store config is refused when it is validated, before any write.
func TestSecretStoreConfigIsValidated(t *testing.T) {
	ext := aws.Build(aws.Options{})
	for config, ok := range map[string]bool{
		`{}`: true, `{"prefix":"","kms_key_id":"alias/oc"}`: true,
		`{"prefx":"a/"}`: false, `{"prefix":"a b"}`: false, `{"prefix":"arn:aws:x"}`: false,
	} {
		err := ext.Validate(context.Background(), protocol.ValidateParams{Kind: protocol.ValidateSecretStore, Type: "aws-sm", Config: json.RawMessage(config)})
		if (err == nil) != ok {
			t.Errorf("%s: %v", config, err)
		}
	}
}
