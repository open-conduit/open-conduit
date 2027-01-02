package aws

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/aws/sigv4"
)

// SecretScheme is the secret reference scheme the package serves from AWS
// Secrets Manager: "aws-sm:<secret>" is a secret's SecretString, and
// "aws-sm:<secret>#<key>" one string field of a SecretString that is a
// JSON object, where <secret> is the secret's name or its ARN. It reads
// with the daemon's own AWS identity (the package's environment, which
// settings.extensions.aws.pass_env extends: AWS_REGION, AWS_ROLE_ARN and
// AWS_WEB_IDENTITY_TOKEN_FILE for IRSA, AWS_PROFILE), never a connection's,
// so the credentials it serves can't depend on a secret it serves. The
// region is the ARN's, else AWS_REGION or AWS_DEFAULT_REGION, and
// AWS_ENDPOINT_URL_SECRETS_MANAGER or AWS_ENDPOINT_URL replaces the
// regional endpoint, as for an AWS SDK. The scheme is writable: the
// daemon's secret store can keep a value in the secret <prefix><name>
// (secrets.Store), the prefix being settings.secret_store.config's.
const SecretScheme = Name + "-sm"

var secretARN = regexp.MustCompile(`^arn:aws[a-z-]*:secretsmanager:([a-z0-9-]+):\d{12}:secret:.+$`)

// secrets serves SecretScheme.
type secrets struct {
	o    Options
	keys func(context.Context) (Keys, error)
}

func (s *secrets) getenv(k string) string {
	if s.o.Getenv != nil {
		return s.o.Getenv(k)
	}
	return os.Getenv(k)
}

// Serve reads one secret. Every answer it can't give is a refusal with a
// safe code (not_found, denied, no_identity, no_region, key_missing, …);
// AWS's own messages, which echo the request, are never passed on.
func (s *secrets) Serve(ctx context.Context, r extension.SecretRequest) (string, error) {
	id, field, _ := strings.Cut(r.Reference, "#")
	if id == "" || strings.Contains(field, "#") {
		return "", &extension.SecretRefusal{Code: "invalid_reference"}
	}
	raw, err := s.call(ctx, id, "GetSecretValue", map[string]any{"SecretId": id})
	if err != nil {
		return "", err
	}
	var out struct {
		SecretString *string `json:"SecretString"`
	}
	if json.Unmarshal(raw, &out) != nil {
		return "", errors.New("aws: secrets manager answer unreadable")
	}
	if out.SecretString == nil {
		return "", &extension.SecretRefusal{Code: "binary_secret"}
	}
	if field == "" {
		return *out.SecretString, nil
	}
	var fields map[string]any
	if json.Unmarshal([]byte(*out.SecretString), &fields) != nil {
		return "", &extension.SecretRefusal{Code: "not_json"}
	}
	v, ok := fields[field].(string)
	if !ok {
		return "", &extension.SecretRefusal{Code: "key_missing"}
	}
	return v, nil
}

// DefaultSecretPrefix is what a stored secret's name starts with when the
// store's config names no prefix.
const DefaultSecretPrefix = "open-conduit/"

// secretName is what a Secrets Manager secret's name may hold.
var secretName = regexp.MustCompile(`^[A-Za-z0-9/_+=.@-]{0,256}$`)

// storeConfig is the operator's settings.secret_store.config for aws-sm:
// the prefix a stored name goes under, and the KMS key a secret it creates
// is encrypted with (Secrets Manager's own key when unset).
type storeConfig struct {
	Prefix   *string `json:"prefix"`
	KMSKeyID string  `json:"kms_key_id"`
}

// parseStoreConfig reads the store's config.
func parseStoreConfig(raw json.RawMessage) (storeConfig, error) {
	var c storeConfig
	if len(raw) == 0 {
		return c, nil
	}
	return c, extension.DecodeConfig(raw, &c)
}

// validateStoreConfig refuses a store config no secret could be written with.
func validateStoreConfig(raw json.RawMessage) error {
	c, err := parseStoreConfig(raw)
	if err != nil {
		return err
	}
	if c.Prefix != nil && (!secretName.MatchString(*c.Prefix) || strings.HasPrefix(*c.Prefix, "arn:")) {
		return extension.Invalid("/prefix", "invalid_prefix", "a prefix has only letters, digits and /_+=.@-, and isn't an ARN")
	}
	return nil
}

// OwnerTag is the tag a secret Store creates carries, whose value is the
// identity of the daemon's secret store that created it. Store replaces,
// and Delete removes, only a secret whose tag is the caller's: another
// installation's secret, or one made outside Open Conduit, is refused as
// extension.SecretUnowned and left as it was.
const OwnerTag = "open-conduit:store"

// Store writes a value the operator gave the daemon's secret store into the
// secret <prefix><name>, in the region Serve reads it from: it creates the
// secret, tagged with the store's identity (OwnerTag), or, when one of
// that name exists and carries the same identity, replaces its value,
// restoring it first when it is scheduled for deletion. It answers that
// name as the reference.
func (s *secrets) Store(ctx context.Context, w extension.SecretWrite) (string, error) {
	c, err := parseStoreConfig(w.Config)
	if err != nil {
		return "", &extension.SecretRefusal{Code: "invalid_config"}
	}
	if w.Owner == "" {
		return "", &extension.SecretRefusal{Code: "no_owner"}
	}
	prefix := DefaultSecretPrefix
	if c.Prefix != nil {
		prefix = *c.Prefix
	}
	id := prefix + w.Name
	if w.Name == "" || !secretName.MatchString(id) || strings.HasPrefix(id, "arn:") {
		return "", &extension.SecretRefusal{Code: "invalid_name"}
	}
	create := map[string]any{"Name": id, "SecretString": w.Value, "Description": "Stored by Open Conduit",
		"Tags": []map[string]string{{"Key": OwnerTag, "Value": w.Owner}}, "ClientRequestToken": requestToken()}
	if c.KMSKeyID != "" {
		create["KmsKeyId"] = c.KMSKeyID
	}
	_, createErr := s.call(ctx, id, "CreateSecret", create)
	code := secretRefusal(createErr)
	if code != "exists" && code != "unavailable" {
		if createErr != nil {
			return "", createErr
		}
		return id, nil
	}
	// A secret of that name exists (ResourceExistsException), or the
	// request was refused (InvalidRequestException), as it is when one is
	// scheduled for deletion: replace it only if this store made it.
	deleting, err := s.owned(ctx, id, w.Owner)
	if code == "unavailable" && secretRefusal(err) != extension.SecretUnowned && (err != nil || !deleting) {
		// Not a secret of this store's awaiting deletion, so the request
		// itself was refused: answer that, not what describing it said.
		return "", &extension.SecretRefusal{Code: "invalid_request"}
	}
	if err != nil {
		return "", err
	}
	if deleting {
		if _, err = s.call(ctx, id, "RestoreSecret", map[string]any{"SecretId": id}); err != nil {
			return "", err
		}
	}
	if _, err = s.call(ctx, id, "PutSecretValue", map[string]any{"SecretId": id, "SecretString": w.Value, "ClientRequestToken": requestToken()}); err != nil {
		return "", err
	}
	return id, nil
}

// owned describes the secret id and reports whether it is scheduled for
// deletion, refusing as extension.SecretUnowned when its OwnerTag isn't
// owner's.
func (s *secrets) owned(ctx context.Context, id, owner string) (deleting bool, err error) {
	raw, err := s.call(ctx, id, "DescribeSecret", map[string]any{"SecretId": id})
	if err != nil {
		return false, err
	}
	var out struct {
		DeletedDate any `json:"DeletedDate"`
		Tags        []struct {
			Key, Value string
		} `json:"Tags"`
	}
	if json.Unmarshal(raw, &out) != nil {
		return false, errors.New("aws: secrets manager answer unreadable")
	}
	for _, t := range out.Tags {
		if t.Key == OwnerTag && t.Value == owner && owner != "" {
			return out.DeletedDate != nil, nil
		}
	}
	return false, &extension.SecretRefusal{Code: extension.SecretUnowned}
}

// RecoveryDays is how long a secret Delete removes can still be restored:
// Secrets Manager's shortest recovery window.
const RecoveryDays = 7

// Delete schedules the secret a stored reference names for deletion after
// RecoveryDays, if this store made it (OwnerTag). One that is gone, or
// already scheduled, is removed.
func (s *secrets) Delete(ctx context.Context, d extension.SecretDelete) error {
	if d.Reference == "" || strings.Contains(d.Reference, "#") {
		return &extension.SecretRefusal{Code: "invalid_reference"}
	}
	deleting, err := s.owned(ctx, d.Reference, d.Owner)
	switch {
	case secretRefusal(err) == "not_found":
		return nil
	case err != nil:
		return err
	case deleting:
		return nil
	}
	_, err = s.call(ctx, d.Reference, "DeleteSecret", map[string]any{"SecretId": d.Reference, "RecoveryWindowInDays": RecoveryDays})
	if secretRefusal(err) == "not_found" {
		return nil
	}
	return err
}

// requestToken is a fresh ClientRequestToken, a random (version 4) UUID.
// Secrets Manager refuses a CreateSecret or PutSecretValue without one
// from a caller, like this package, that isn't an AWS SDK (which fills one
// in). Each write takes a new one: reusing a token with a different value
// is refused.
func requestToken() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func secretRefusal(err error) string {
	var r *extension.SecretRefusal
	if errors.As(err, &r) {
		return r.Code
	}
	return ""
}

// call makes one signed Secrets Manager call about the secret id (a name or
// an ARN, whose region it is sent to) and answers its body, or a refusal
// with a safe code. AWS's own messages are never passed on.
func (s *secrets) call(ctx context.Context, id, target string, in map[string]any) ([]byte, error) {
	region := ""
	if m := secretARN.FindStringSubmatch(id); m != nil {
		region = m[1]
	} else if region = s.getenv("AWS_REGION"); region == "" {
		region = s.getenv("AWS_DEFAULT_REGION")
	}
	if region == "" {
		return nil, &extension.SecretRefusal{Code: "no_region"}
	}
	keys, err := s.keys(ctx)
	if err != nil || keys.AccessKeyID == "" || keys.SecretAccessKey == "" {
		return nil, &extension.SecretRefusal{Code: "no_identity"}
	}
	endpoint := s.getenv("AWS_ENDPOINT_URL_SECRETS_MANAGER")
	if endpoint == "" {
		endpoint = s.getenv("AWS_ENDPOINT_URL")
	}
	if endpoint == "" {
		endpoint = "https://" + regionalHost("secretsmanager", region)
	}
	body, _ := json.Marshal(in)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(endpoint, "/")+"/", bytes.NewReader(body))
	if err != nil {
		return nil, &extension.SecretRefusal{Code: "invalid_endpoint"}
	}
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", "secretsmanager."+target)
	now := time.Now
	if s.o.Now != nil {
		now = s.o.Now
	}
	sigv4.Sign(req, body, sigv4.Key{ID: keys.AccessKeyID, Secret: keys.SecretAccessKey, Token: keys.SessionToken}, region, "secretsmanager", now())
	hc := s.o.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	// Never follow a redirect: a signed request goes only where it was
	// signed for.
	client := *hc
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("aws: secrets manager unreachable")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, errors.New("aws: secrets manager answer unreadable")
	}
	if resp.StatusCode/100 != 2 {
		var e struct {
			Type string `json:"__type"`
		}
		_ = json.Unmarshal(raw, &e)
		_, typ, _ := strings.Cut(e.Type, "#")
		if typ == "" {
			typ = e.Type
		}
		if code, ok := secretErrors[typ]; ok {
			return nil, &extension.SecretRefusal{Code: code}
		}
		return nil, errors.New("aws: secrets manager refused the call")
	}
	return raw, nil
}

// secretErrors are Secrets Manager's error types the package names, as
// safe codes. Any other is provider_failed.
var secretErrors = map[string]string{
	"ResourceNotFoundException": "not_found",
	"ResourceExistsException":   "exists",
	"LimitExceededException":    "limit_exceeded",
	"EncryptionFailure":         "encryption_failed",

	"AccessDeniedException":       "denied",
	"DecryptionFailure":           "decryption_failed",
	"InvalidRequestException":     "unavailable",
	"InvalidParameterException":   "invalid_reference",
	"UnrecognizedClientException": "identity_refused",
	"InvalidSignatureException":   "identity_refused",
	"SignatureDoesNotMatch":       "identity_refused",
	"ExpiredTokenException":       "identity_refused",
	"MissingAuthenticationToken":  "identity_refused",
}
