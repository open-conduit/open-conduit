package aws

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

type hostSeen struct{ host string }

func (h *hostSeen) RoundTrip(r *http.Request) (*http.Response, error) {
	h.host = r.URL.Host
	return nil, errors.New("not sent")
}

// TestChinaRegionsHaveTheirOwnEndpoints (#1180): a region in China is served
// under amazonaws.com.cn, whichever service is called.
func TestChinaRegionsHaveTheirOwnEndpoints(t *testing.T) {
	for region, suffix := range map[string]string{"eu-west-2": "eu-west-2.amazonaws.com", "cn-north-1": "cn-north-1.amazonaws.com.cn", "cn-northwest-1": "cn-northwest-1.amazonaws.com.cn"} {
		if got, want := (S3Config{Bucket: "backups", Region: region}).url("k", nil), "https://backups.s3."+suffix+"/k"; got != want {
			t.Errorf("s3: %s, want %s", got, want)
		}
		if got, want := (&STS{Region: region}).endpoint(), "https://sts."+suffix+"/"; got != want {
			t.Errorf("sts: %s, want %s", got, want)
		}
		seen := &hostSeen{}
		s := &secrets{o: Options{HTTP: &http.Client{Transport: seen}, Getenv: func(k string) string { return map[string]string{"AWS_REGION": region}[k] }}, keys: func(context.Context) (Keys, error) {
			return Keys{AccessKeyID: "AKID", SecretAccessKey: "secret"}, nil
		}}
		_, _ = s.call(context.Background(), "prod/github", "GetSecretValue", map[string]any{})
		if want := "secretsmanager." + suffix; seen.host != want {
			t.Errorf("secrets manager: %s, want %s", seen.host, want)
		}
	}
}
