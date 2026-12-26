package github

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// checksApp is the App that made a check run, as GitHub describes it in full
// in each one.
var checksApp = sync.OnceValue(func() []byte {
	events := []string{"branch_protection_rule", "check_run", "check_suite", "create", "delete", "deployment", "deployment_status", "discussion", "discussion_comment", "fork", "gollum", "issues", "issue_comment", "label", "merge_group", "milestone", "page_build", "public", "pull_request", "pull_request_review", "pull_request_review_comment", "push", "registry_package", "release", "repository", "repository_dispatch", "status", "watch", "workflow_dispatch", "workflow_run"}
	permissions := map[string]string{}
	for _, name := range []string{"actions", "administration", "artifact_metadata", "attestations", "checks", "code_quality", "contents", "copilot_requests", "deployments", "discussions", "drives", "issues", "merge_queues", "metadata", "models", "packages", "pages", "pull_requests", "repository_hooks", "repository_projects", "security_events", "statuses", "vulnerability_alerts"} {
		permissions[name] = "write"
	}
	owner := map[string]any{"login": "github", "id": 9919, "node_id": "MDEyOk9yZ2FuaXphdGlvbjk5MTk=", "type": "Organization", "user_view_type": "public", "site_admin": false}
	for _, name := range []string{"followers", "following", "gists", "starred", "subscriptions", "organizations", "repos", "events", "received_events"} {
		owner[name+"_url"] = "https://api.github.com/users/github/" + name
	}
	out, err := json.Marshal(map[string]any{"id": 15368, "client_id": "Iv1.05c79e9ad1f6bdfa", "slug": "github-actions", "node_id": "MDM6QXBwMTUzNjg=", "owner": owner, "name": "GitHub Actions",
		"description": "Automate your workflow from idea to production", "external_url": "https://help.github.com/en/actions", "html_url": "https://github.com/apps/github-actions",
		"created_at": "2018-07-30T09:30:17Z", "updated_at": "2026-06-18T16:17:48Z", "permissions": permissions, "events": events})
	if err != nil {
		panic(err)
	}
	return out
})

// checkRunsJSON is a commit's check runs as GitHub lists them, about 100 KB:
// mostly the App's description over again, with IDs, links and times of each
// run's own.
func checkRunsJSON(commit int) []byte {
	const runs, repo = 34, "open-conduit/open-conduit"
	r := rand.New(rand.NewPCG(1674, uint64(commit)))
	sha := fmt.Sprintf("%016x%016x%08x", r.Uint64(), r.Uint64(), r.Uint32())
	started := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC).Add(time.Duration(commit) * time.Minute)
	out := fmt.Appendf(make([]byte, 0, 120<<10), `{"total_count":%d,"check_runs":[`, runs)
	for i := range runs {
		if i > 0 {
			out = append(out, ',')
		}
		id := 160_000_000_000 + r.Int64N(1_000_000_000)
		api := fmt.Sprintf("https://api.github.com/repos/%s/check-runs/%d", repo, id)
		page := fmt.Sprintf("https://github.com/%s/actions/runs/%d/job/%d", repo, 51_000_000_000+r.Int64N(1_000_000_000), id)
		began := started.Add(time.Duration(r.IntN(600)) * time.Second)
		out = fmt.Appendf(out, `{"id":%d,"name":"test (%d)","node_id":"CR_kwDOVXrETs8AAAA%08x","head_sha":"%s","external_id":"%08x-%04x-%04x-%04x-%012x","url":"%s","html_url":"%s","details_url":"%s",`+
			`"status":"completed","conclusion":"success","started_at":"%s","completed_at":"%s","output":{"title":null,"summary":null,"text":null,"annotations_count":0,"annotations_url":"%s/annotations"},`+
			`"check_suite":{"id":%d},"app":`,
			id, i, r.Uint32(), sha, r.Uint32(), r.IntN(1<<16), r.IntN(1<<16), r.IntN(1<<16), r.Int64N(1<<48), api, page, page,
			began.Format(time.RFC3339), began.Add(time.Duration(r.IntN(300))*time.Second).Format(time.RFC3339), api, 140_000_000_000+r.Int64N(1_000_000_000))
		out = append(append(out, checksApp()...), `,"pull_requests":[]}`...)
	}
	return append(out, "]}"...)
}

// gitHubHeader is what GitHub sends with an answer, its ETag over the Accept
// and Authorization headers and the body.
func gitHubHeader(req *http.Request, body []byte) http.Header {
	h := http.Header{}
	tag := sha256.Sum256(append([]byte(req.Header.Get("Accept")+":"+req.Header.Get("Authorization")+":"), body...))
	for name, value := range map[string]string{
		"Access-Control-Allow-Origin":   "*",
		"Access-Control-Expose-Headers": "ETag, Link, Location, Retry-After, X-GitHub-OTP, X-RateLimit-Limit, X-RateLimit-Remaining, X-RateLimit-Used, X-RateLimit-Resource, X-RateLimit-Reset, X-OAuth-Scopes, X-Accepted-OAuth-Scopes, X-Poll-Interval, X-GitHub-Media-Type, X-GitHub-SSO, X-GitHub-Request-Id, Deprecation, Sunset, Warning",
		"Cache-Control":                 "private, max-age=60, s-maxage=60",
		"Content-Security-Policy":       "default-src 'none'",
		"Content-Type":                  "application/json; charset=utf-8",
		"Date":                          "Sat, 26 Dec 2026 07:13:31 GMT",
		"Etag":                          `W/"` + hex.EncodeToString(tag[:]) + `"`,
		"Referrer-Policy":               "origin-when-cross-origin, strict-origin-when-cross-origin",
		"Server":                        "github.com",
		"Strict-Transport-Security":     "max-age=31536000; includeSubdomains; preload",
		"Vary":                          "Accept, Authorization, Cookie, X-GitHub-OTP,Accept-Encoding, Accept, X-Requested-With",
		"X-Accepted-Oauth-Scopes":       "",
		"X-Content-Type-Options":        "nosniff",
		"X-Frame-Options":               "deny",
		"X-Github-Api-Version-Selected": "2022-11-28",
		"X-Github-Media-Type":           "github.v3; format=json",
		"X-Github-Request-Id":           "E2B2:781DA:63D12D6:9DB83A2:" + hex.EncodeToString(tag[:4]),
		"X-Ratelimit-Limit":             "5000",
		"X-Ratelimit-Remaining":         "4862",
		"X-Ratelimit-Reset":             "1798272334",
		"X-Ratelimit-Resource":          "core",
		"X-Ratelimit-Used":              "138",
		"X-Xss-Protection":              "0",
	} {
		h.Set(name, string(bytes.Clone([]byte(value)))) // its own, as one read off the network is
	}
	return h
}

// checkRunsGitHub answers each commit's check runs, a different answer for
// each, and 304 to who has it already.
func checkRunsGitHub(req *http.Request) *http.Response {
	var commit int
	if _, err := fmt.Sscanf(req.URL.Path, "/repos/open-conduit/open-conduit/commits/%d/check-runs", &commit); err != nil {
		panic(err)
	}
	body := checkRunsJSON(commit)
	header, status := gitHubHeader(req, body), http.StatusOK
	if req.Header.Get("If-None-Match") == header.Get("Etag") {
		status, body = http.StatusNotModified, nil
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body)), Request: req}
}

// The store counts what it really holds, also when that is short answers, whose
// keys and headers take more than their bodies.
func TestTheStoreCountsWhatItHolds(t *testing.T) {
	client := newTransport(answering(func(req *http.Request) *http.Response {
		return &http.Response{StatusCode: http.StatusOK, Header: gitHubHeader(req, []byte("[]")), Body: io.NopCloser(strings.NewReader("[]")), Request: req}
	}), "api.github.com", time.Now, nil)
	before := heapInUse()
	for i := range 5000 {
		req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("https://api.github.com/repos/open-conduit/open-conduit/issues/%d/comments?per_page=100&page=1", i), nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := client.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
	}
	grown, kept := heapInUse()-before, client.budgets.kept
	t.Logf("%d short answers: the heap grew by %.2f MiB, and the store counts %.2f MiB", kept.order.Len(), float64(grown)/(1<<20), float64(kept.bytes)/(1<<20))
	// Not how much less: what an earlier test left may go only now.
	if counted := int64(kept.bytes); grown > counted*5/4 {
		t.Errorf("the heap grew by %d bytes, and the store counts %d", grown, counted)
	}
	runtime.KeepAlive(client)
}

// A busy repository's answers take little memory, however long the daemon
// runs: on the store of whole bodies this grew by hundreds of MB (#1674).
func TestABusyRepositorysAnswersTakeLittleMemory(t *testing.T) {
	const clients, each = 3, 1000
	b := NewBudgets()
	var all []*Client
	for range clients {
		client, err := NewClient(ConnectionConfig{APIURL: "https://api.github.com"}, secrets(nil), ClientOptions{HTTP: &http.Client{Transport: answering(checkRunsGitHub)}, Budgets: b})
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, client)
	}
	size := len(checkRunsJSON(0))
	if !json.Valid(checkRunsJSON(0)) || size < 90<<10 || size > 120<<10 {
		t.Fatalf("an answer is %d bytes, not about 100 KB of JSON", size)
	}
	before := heapInUse()
	var reading sync.WaitGroup
	for n, client := range all {
		reading.Add(1)
		go func() {
			defer reading.Done()
			for i := range each {
				if _, err := client.raw(context.Background(), "Bearer tok", http.MethodGet, fmt.Sprintf("/repos/open-conduit/open-conduit/commits/%d/check-runs", n*each+i), nil, nil); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	reading.Wait()
	grown := heapInUse() - before
	t.Logf("%d answers of %d KB: the heap grew by %.1f MiB, and the store counts %.1f MiB in %d answers", clients*each, size>>10, float64(grown)/(1<<20), float64(b.kept.bytes)/(1<<20), b.kept.order.Len())
	if grown >= 40<<20 {
		t.Errorf("the heap grew by %d MiB, want less than 40", grown>>20)
	}
	runtime.KeepAlive(all)
}

// heapInUse is what the heap holds once collected.
func heapInUse() int64 {
	// More than once: a client's store goes only after the client has, and what
	// is pooled only the time after.
	for range 4 {
		runtime.GC()
		runtime.Gosched()
	}
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}
