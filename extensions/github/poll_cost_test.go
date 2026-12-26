package github_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"strconv"
	"strings"
	"testing"
	"time"

	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
)

// hourAtAMinute runs a pass a minute for an hour, after a first one, and
// returns the requests made and those GitHub counts against the hourly
// allowance: all but the 304s.
func (f *fixture) hourAtAMinute(t *testing.T) (requests, counted int) {
	t.Helper()
	_, checkpoint := f.scanFrom(t, "")
	made, free := len(f.fake.Requests()), f.fake.NotModified()
	for range 60 {
		f.now = f.now.Add(time.Minute)
		_, checkpoint = f.scanFrom(t, checkpoint)
	}
	requests = len(f.fake.Requests()) - made
	return requests, requests - (f.fake.NotModified() - free)
}

// Read once a minute, a repository where nothing happens costs next to
// nothing of the 5,000 requests an hour a token has, however many pull
// requests are open and whatever the token may not read (#1350). The three
// listings of recent changes are paid for once, when the hour they ask from
// moves on, and a refusal once every 15 minutes. So is the merge queue, which
// only GraphQL tells of, and GraphQL never answers 304.
func TestReadingAnIdleRepositoryEachMinuteCostsNextToNothing(t *testing.T) {
	for _, tc := range []struct {
		name              string
		pulls             int
		refuse            func(*githubtest.Server)
		requests, counted int
	}{
		// The 30 more read the comment's issue, until the comment is an hour old.
		{name: "no pull requests", requests: 60*6 + 30, counted: 3},
		{name: "ten pull requests", pulls: 10, requests: 60*49 + 4, counted: 3 + 4},
		{name: "ten, rulesets refused", pulls: 10, refuse: func(s *githubtest.Server) { s.RefuseRequiredChecks(false, true) }, requests: 60*48 + 4 + 4, counted: 3 + 4 + 4},
		{name: "ten, check runs refused", pulls: 10, refuse: func(s *githubtest.Server) { s.RefuseCheckRuns(true) }, requests: 60*47 + 4 + 4, counted: 3 + 4 + 4},
		{name: "ten, check and workflow runs refused", pulls: 10, refuse: func(s *githubtest.Server) { s.RefuseCheckRuns(false) }, requests: 60*37 + 8 + 4, counted: 3 + 8 + 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "")
			f.fake.AddComment(f.fake.OpenIssue("Header", "", alice), alice, "hello")
			for i := range tc.pulls {
				sha := "sha" + strconv.Itoa(i)
				n := f.fake.OpenPull("Fix "+strconv.Itoa(i), "", "agent/issue-1", sha, alice)
				f.fake.SetCheck(sha, "build", "completed", "success")
				f.fake.AddReview(n, alice, "COMMENTED", "nice")
			}
			if tc.refuse != nil {
				tc.refuse(f.fake)
			}
			requests, counted := f.hourAtAMinute(t)
			t.Logf("%d requests in an hour, %d counted", requests, counted)
			if requests != tc.requests || counted != tc.counted {
				t.Fatalf("%d requests in an hour, %d counted; want %d and %d", requests, counted, tc.requests, tc.counted)
			}
		})
	}
}

// An App's second pass over a repository where nothing changed is answered 304
// throughout, and so is one with the next token, whose ETags are all different.
func TestAnAppsNextTokenPaysForNoListingAgain(t *testing.T) {
	f := newFixture(t, `,"track_pull_requests":true`)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f.fake.AddApp("42", &key.PublicKey)
	f.fake.Advance(30 * time.Minute) // to f.now, which tokens expire by
	f.fake.SetTokenTTL(20 * time.Minute)
	cfg, err := gh.ParseConnection([]byte(`{"api_url":"` + f.fake.URL + `","auth":"app","app_id":"42"}`))
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	clock := func() time.Time { return f.now }
	client, err := gh.NewClient(cfg, func(context.Context, string) (string, error) { return keyPEM, nil }, gh.ClientOptions{Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	f.in = gh.NewIngress(f.in.Settings(), client, clock, gh.IngressOptions{BatchUnits: 1000, PageBudget: time.Minute})
	f.fake.AddComment(f.fake.OpenIssue("Header", "", alice), alice, "hello")
	for i := range 10 {
		sha := "sha" + strconv.Itoa(i)
		f.fake.AddReview(f.fake.OpenPull("Fix "+strconv.Itoa(i), "", "agent/issue-1", sha, alice), alice, "COMMENTED", "nice")
		f.fake.SetCheck(sha, "build", "completed", "success")
	}
	f.scan(t)
	for _, tokens := range []int{1, 2} {
		if tokens == 2 {
			f.now = f.now.Add(20 * time.Minute) // within the hour the listings ask from
			f.fake.Advance(20 * time.Minute)
		}
		made, free := len(f.fake.Requests()), f.fake.NotModified()
		f.scan(t)
		var reads []string
		for _, r := range f.fake.Requests()[made:] {
			// Signing in isn't a listing.
			if strings.HasPrefix(r, "GET ") && !strings.HasSuffix(r, "/installation") {
				reads = append(reads, r)
			}
		}
		if got := f.fake.InstallationTokensIssued(); got != tokens {
			t.Fatalf("%d tokens minted, want %d", got, tokens)
		}
		if free = f.fake.NotModified() - free; len(reads) < 40 || free != len(reads) {
			t.Errorf("with token %d, %d of %d reads were answered 304:\n%s", tokens, free, len(reads), strings.Join(reads, "\n"))
		}
	}
}

// The listings ask for changes since the start of an hour, but a pass still
// observes only what changed within its horizon.
func TestAPassLeavesOutWhatChangedBeforeItsHorizon(t *testing.T) {
	f := newFixture(t, "")
	n := f.fake.OpenIssue("Header", "", alice)
	f.fake.AddComment(n, alice, "early")
	closed := f.fake.OpenIssue("Footer", "", alice)
	f.fake.CloseIssue(closed, "completed")
	f.fake.Advance(20 * time.Minute)
	late := f.fake.AddComment(n, alice, "late")
	// 10:10: the horizon is 09:10, and the listings ask from 09:00.
	f.now = time.Date(2026, 10, 1, 10, 10, 0, 0, time.UTC)
	var comments []string
	for id := range f.scan(t) {
		if strings.Contains(id, "/comment/") {
			comments = append(comments, id)
		}
		if id == "issue/"+strconv.Itoa(closed) {
			t.Error("an issue closed before the horizon was observed")
		}
	}
	if len(comments) != 1 || !strings.Contains(comments[0], strconv.FormatInt(late, 10)) {
		t.Fatalf("comments observed: %v, want only %d", comments, late)
	}
}
