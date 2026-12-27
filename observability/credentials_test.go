package observability

import (
	"strings"
	"testing"
)

// TestRedactCredentials: each shape of key is hidden, whole or masked, with
// the words around it kept; ordinary text is left as it was.
func TestRedactCredentials(t *testing.T) {
	for _, key := range []string{
		"sk-proj-abcd1234", "sk-ant-REDACTED", "ghp_abcdefghij0123456789", "github_pat_11ABCDEFG", "glpat-abcdef123", "xoxb-1234567890-ab",
		"xapp-1-A0123-45", "lin_api_abcdef0123", "AIzaSyA0123456789abcdefghi", "sk-ab****yz", "0123456789abcdef0123456789abcdef",
		"-----BEGIN RSA PRIVATE KEY-----\nMIIEow\nAAKCAQ==\n-----END RSA PRIVATE KEY-----", "Bearer abc.def-ghi",
	} {
		got := RedactCredentials("refused " + key + " just now")
		if strings.Contains(got, key) || !strings.HasPrefix(got, "refused ") || !strings.HasSuffix(got, " just now") || !strings.Contains(got, "[redacted]") {
			t.Errorf("%q: %q", key, got)
		}
	}
	// A block cut off before its end is hidden to the end of the text.
	if got := RedactCredentials("key -----BEGIN PRIVATE KEY-----\nMIIEow"); got != "key [redacted]" {
		t.Errorf("a block with no end: %q", got)
	}
	for _, s := range []string{"secret resolution failed", "Which region should this run in? See https://example.com/issues/12", "Trying again at 2026-12-27T10:00:00Z"} {
		if got := RedactCredentials(s); got != s {
			t.Errorf("%q became %q", s, got)
		}
	}
}
