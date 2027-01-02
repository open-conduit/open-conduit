// Package sigv4 signs an HTTP request with AWS Signature Version 4, for
// the aws extension's STS client and the fake STS that checks it.
package sigv4

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Key is the key a request is signed with: an access key pair and, for
// temporary credentials, their session token.
type Key struct {
	ID, Secret, Token string
}

// Sign signs req with AWS Signature Version 4 for region and service at
// t, over body (which must be req's body).
func Sign(req *http.Request, body []byte, k Key, region, service string, t time.Time) {
	t = t.UTC()
	amzDate := t.Format("20060102T150405Z")
	day := t.Format("20060102")
	sum := sha256.Sum256(body)
	payload := hex.EncodeToString(sum[:])
	req.Header.Set("X-Amz-Date", amzDate)
	if k.Token != "" {
		req.Header.Set("X-Amz-Security-Token", k.Token)
	}
	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	headers := map[string]string{"host": host}
	for name, v := range req.Header {
		headers[strings.ToLower(name)] = strings.TrimSpace(strings.Join(v, ","))
	}
	names := make([]string, 0, len(headers))
	for n := range headers {
		names = append(names, n)
	}
	sort.Strings(names)
	var canonHeaders strings.Builder
	for _, n := range names {
		canonHeaders.WriteString(n + ":" + headers[n] + "\n")
	}
	signed := strings.Join(names, ";")
	canonical := strings.Join([]string{req.Method, canonicalPath(req.URL, service), canonicalQuery(req.URL.Query()), canonHeaders.String(), signed, payload}, "\n")
	cs := sha256.Sum256([]byte(canonical))
	scope := day + "/" + region + "/" + service + "/aws4_request"
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(cs[:])
	key := hmacSHA256([]byte("AWS4"+k.Secret), day)
	key = hmacSHA256(key, region)
	key = hmacSHA256(key, service)
	key = hmacSHA256(key, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(key, toSign))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+k.ID+"/"+scope+", SignedHeaders="+signed+", Signature="+sig)
}

// Presign signs a URL in its query (Signature Version 4 query
// authentication), as an S3 presigned URL or an RDS IAM authentication
// token is signed: only the host header is signed, the request lasts
// expires from t, and payloadHash is the hex SHA-256 of the body the
// request will carry. It returns the URL with the signature added.
func Presign(method string, u *url.URL, k Key, region, service string, t time.Time, expires time.Duration, payloadHash string) *url.URL {
	t = t.UTC()
	amzDate := t.Format("20060102T150405Z")
	day := t.Format("20060102")
	scope := day + "/" + region + "/" + service + "/aws4_request"
	q := u.Query()
	q.Set("X-Amz-Algorithm", "AWS4-HMAC-SHA256")
	q.Set("X-Amz-Credential", k.ID+"/"+scope)
	q.Set("X-Amz-Date", amzDate)
	q.Set("X-Amz-Expires", strconv.Itoa(int(expires/time.Second)))
	q.Set("X-Amz-SignedHeaders", "host")
	if k.Token != "" {
		q.Set("X-Amz-Security-Token", k.Token)
	}
	q.Del("X-Amz-Signature")
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	query := canonicalQuery(q)
	canonical := strings.Join([]string{method, path, query, "host:" + u.Host + "\n", "host", payloadHash}, "\n")
	cs := sha256.Sum256([]byte(canonical))
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(cs[:])
	key := hmacSHA256([]byte("AWS4"+k.Secret), day)
	key = hmacSHA256(key, region)
	key = hmacSHA256(key, service)
	key = hmacSHA256(key, "aws4_request")
	out := *u
	out.RawQuery = query + "&X-Amz-Signature=" + hex.EncodeToString(hmacSHA256(key, toSign))
	return &out
}

// canonicalPath is the path as it is signed: the path sent, with each segment
// encoded once more, which every service but S3 expects.
func canonicalPath(u *url.URL, service string) string {
	path := u.EscapedPath()
	if path == "" {
		return "/"
	}
	if service == "s3" {
		return path
	}
	segments := strings.Split(path, "/")
	for i, s := range segments {
		segments[i] = awsEscape(s)
	}
	return strings.Join(segments, "/")
}

func canonicalQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vs := append([]string(nil), q[k]...)
		sort.Strings(vs)
		for _, v := range vs {
			parts = append(parts, awsEscape(k)+"="+awsEscape(v))
		}
	}
	return strings.Join(parts, "&")
}

// awsEscape is SigV4's URI encoding: every byte but the unreserved
// characters, with %20 for a space.
func awsEscape(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}
