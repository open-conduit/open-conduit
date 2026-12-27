package github_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/protocol"
)

// looker is the extension as a daemon runs it, asked for its repository probe
// with no connection granted to the run, as for a session whose scope lists
// none.
type looker struct {
	t    *testing.T
	fake *githubtest.Server
	x    *gh.Extension
}

// tokenEntry is an entry of its own scope on repository name, whose connection
// signs in to api with the token `<scope>-token`.
func tokenEntry(scope, name, api string) protocol.ConfigEntry {
	return protocol.ConfigEntry{ScopeID: scope, Type: gh.Type, Name: "w",
		Connection: &protocol.ConnectionEntry{ID: scope + "-gh", Type: gh.Type, Config: json.RawMessage(`{"api_url":"` + api + `"}`), Secrets: []string{gh.SecretToken}},
		Config:     json.RawMessage(`{"namespace":"github/` + scope + `","scope":"` + scope + `","repo":"` + name + `"}`)}
}

func newLooker(t *testing.T, fake *githubtest.Server, secrets func(scope string) string, entries ...protocol.ConfigEntry) *looker {
	t.Helper()
	l := &looker{t: t, fake: fake, x: gh.New()}
	if err := l.x.Start(context.Background(), inproc.Host{Store: &kvStore{kv: map[string][]byte{}}, Now: fake.Now,
		Secrets: func(_ context.Context, scope domain.ID, _ string, names []string) (map[string]string, error) {
			out := map[string]string{}
			for _, n := range names {
				out[n] = secrets(string(scope))
			}
			return out, nil
		}}); err != nil {
		t.Fatal(err)
	}
	l.x.Configure(context.Background(), protocol.ConfigureParams{Entries: entries})
	return l
}

func ownToken(scope string) string { return scope + "-token" }

// look runs the probe, and says which requests it made.
func (l *looker) look(name string) (res extension.ProbeResult, asked []string, err error) {
	l.t.Helper()
	for _, p := range l.x.SetupProbes() {
		if p.Name == "repository" {
			if len(p.Args) != 1 || p.Args[0].Name != "repo" || !p.Args[0].Required || p.Args[0].Connection {
				l.t.Fatalf("arguments %+v, want repo alone, required", p.Args)
			}
			before := len(l.fake.Requests())
			res, err = p.Run(context.Background(), map[string]string{"repo": name})
			return res, l.fake.Requests()[before:], err
		}
	}
	l.t.Fatal("no repository probe")
	return res, nil, nil
}

// answers requires the probe's answer to be want, as JSON.
func (l *looker) answers(name, want string) extension.ProbeResult {
	l.t.Helper()
	res, _, err := l.look(name)
	got, _ := json.Marshal(res.Output)
	if err != nil || string(got) != want {
		l.t.Fatalf("%s: %s %v, want %s", name, got, err, want)
	}
	return res
}

// refuses requires a failure of code that says says, and returns its reason.
func (l *looker) refuses(name, code, says string) string {
	l.t.Helper()
	res, _, err := l.look(name)
	if err == nil || extension.ProbeCode(err) != code || !strings.Contains(err.Error(), says) || res.Output != nil {
		l.t.Fatalf("%s: %+v %v (%s), want %s saying %q", name, res, err, extension.ProbeCode(err), code, says)
	}
	if len(err.Error()) > 300 {
		l.t.Fatalf("the reason is %d bytes, more than the host passes on: %v", len(err.Error()), err)
	}
	return err.Error()
}

const (
	lost        = "GitHub no longer lets this daemon read this repository"
	unreachable = "couldn't be reached"
	limited     = "GitHub is limiting how often"
)

// theme is a Ruby project that GitHub's languages call SCSS (jekyll/minima).
func theme(fake *githubtest.Server) {
	text := "the text of a file"
	fake.AddCommit("main", githubtest.Commit{SHA: "c1", Files: map[string]*string{"Gemfile": &text, "_config.yml": &text, "_sass/minima.scss": &text, "script/build": &text},
		Links: map[string]string{"README": "_config.yml"}, Submodules: []string{"vendored"}})
	fake.SetLanguages(map[string]int64{"Shell": 449, "HTML": 9456, "SCSS": 38474, "Ruby": 953})
}

const themeAnswer = `{"default_branch":"main","languages":[{"name":"SCSS","percent":78},{"name":"HTML","percent":19.2},{"name":"Ruby","percent":1.9},{"name":"Shell","percent":0.9}],` +
	`"files":["Gemfile","README","_config.yml"],"directories":["_sass","script","vendored"]}`

// TestRepositoryProbe: for a repository an entry names, in whatever case, the
// probe gives the default branch, the languages by share and the names at the
// top level, through the entry's own connection, and asks for nothing else: no
// file's contents, and no directory's names.
func TestRepositoryProbe(t *testing.T) {
	fake := githubtest.New(repo, "eng-token")
	t.Cleanup(fake.Close)
	theme(fake)
	l := newLooker(t, fake, ownToken, tokenEntry("eng", repo, fake.URL))
	res := l.answers("OCTO/Widgets", themeAnswer)
	if !strings.Contains(res.Command, "eng-gh") || strings.Contains(res.Command, "eng-token") {
		t.Fatalf("command %q, want the connection and no credential", res.Command)
	}
	_, asked, _ := l.look(repo)
	if want := []string{"GET /repos/octo/widgets", "GET /repos/octo/widgets/git/trees/HEAD", "GET /repos/octo/widgets/languages"}; !slices.Equal(asked, want) {
		t.Fatalf("asked GitHub %q, want %q", asked, want)
	}
}

// brokerLooker is a looker whose entry signs in as an App behind a broker.
func brokerLooker(t *testing.T) (*looker, *githubtest.Broker) {
	t.Helper()
	fake := githubtest.New(repo)
	t.Cleanup(fake.Close)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	fake.AddApp("42", &key.PublicKey)
	broker, pem := brokerFor(t, fake, "42", key, "team-a", []string{repo}, []int64{77})
	e := tokenEntry("eng", repo, fake.URL)
	e.Connection.Config = json.RawMessage(`{"api_url":"` + fake.URL + `","auth":"app","app_id":"team-a","app_api_url":"` + broker.URL + `"}`)
	e.Connection.Secrets = []string{gh.SecretAppPrivateKey}
	return newLooker(t, fake, func(string) string { return pem }, e), broker
}

// TestRepositoryProbeThroughABroker: an App behind a broker is asked for a
// token for the one repository.
func TestRepositoryProbeThroughABroker(t *testing.T) {
	l, broker := brokerLooker(t)
	theme(l.fake)
	l.answers(repo, themeAnswer)
	toks := l.fake.InstallationTokens()
	if len(toks) != 1 {
		t.Fatalf("%d tokens minted, want 1", len(toks))
	}
	if scope, ok := l.fake.Scope(toks[0]); !ok || !slices.Equal(scope.Repositories, []string{"widgets"}) {
		t.Fatalf("token minted for %+v, want widgets alone", scope)
	}
	if r := broker.Refused(); len(r) != 0 {
		t.Fatalf("broker refused %v", r)
	}
}

func TestRepositoryProbeOfAnEmptyRepository(t *testing.T) {
	fake := githubtest.New(repo, "eng-token")
	t.Cleanup(fake.Close)
	l := newLooker(t, fake, ownToken, tokenEntry("eng", repo, fake.URL))
	l.answers(repo, `{"default_branch":"main","languages":[],"files":[],"directories":[]}`)
}

// TestRepositoryProbeWithoutLanguages: the names are answered when only the
// languages can't be read, which the answer tells from having none.
func TestRepositoryProbeWithoutLanguages(t *testing.T) {
	fake := githubtest.New(repo, "eng-token")
	t.Cleanup(fake.Close)
	theme(fake)
	l := newLooker(t, fake, ownToken, tokenEntry("eng", repo, fake.URL))
	const path = "/repos/octo/widgets/languages"
	const want = `{"default_branch":"main","languages":null,"languages_error":"GitHub's languages for this repository couldn't be read: go by the names",` +
		`"files":["Gemfile","README","_config.yml"],"directories":["_sass","script","vendored"]}`
	fake.FailNext(path, 1)
	l.answers(repo, want)
	fake.Answer(path, http.StatusForbidden)
	l.answers(repo, want)
}

// TestRepositoryProbeRefusals: each failure has a fixed reason, with nothing
// GitHub said in it, and only GitHub's own refusal says that access was lost.
func TestRepositoryProbeRefusals(t *testing.T) {
	const path = "/repos/octo/widgets"
	for name, c := range map[string]struct {
		fail func(*githubtest.Server)
		says string
	}{
		"not found":         {func(f *githubtest.Server) { f.Answer(path, http.StatusNotFound) }, lost},
		"forbidden":         {func(f *githubtest.Server) { f.Answer(path, http.StatusForbidden) }, lost},
		"files forbidden":   {func(f *githubtest.Server) { f.Answer(path+"/git/", http.StatusForbidden) }, lost},
		"files not found":   {func(f *githubtest.Server) { f.Answer(path+"/git/", http.StatusNotFound) }, lost},
		"token revoked":     {func(f *githubtest.Server) { f.RevokeToken("eng-token") }, lost},
		"renamed":           {func(f *githubtest.Server) { f.RenameRepository() }, "under another name now"},
		"bad gateway":       {func(f *githubtest.Server) { f.FailNext(path, 1) }, unreachable},
		"files bad gateway": {func(f *githubtest.Server) { f.FailNext(path+"/git/", 1) }, unreachable},
		"no connection":     {func(f *githubtest.Server) { f.Close() }, unreachable},
		"primary limit":     {func(f *githubtest.Server) { f.RateLimitPrimary(f.Now().Add(time.Hour)) }, limited},
		"secondary limit":   {func(f *githubtest.Server) { f.RateLimitSecondary(30) }, limited},
		"files limited":     {func(f *githubtest.Server) { f.RateLimitPath(path+"/git/", f.Now().Add(time.Hour)) }, limited},
	} {
		t.Run(name, func(t *testing.T) {
			fake := githubtest.New(repo, "eng-token")
			t.Cleanup(fake.Close)
			theme(fake)
			l := newLooker(t, fake, ownToken, tokenEntry("eng", repo, fake.URL))
			c.fail(fake)
			reason := l.refuses(repo, extension.ProbeFailed, c.says)
			if c.says != lost && strings.Contains(reason, lost) {
				t.Errorf("%q says access was lost", reason)
			}
			for _, said := range []string{"Not Found", "Forbidden", "Bad ", "rate limit", "Moved", "HTTP", "127.0.0.1", "eng-token"} {
				if strings.Contains(reason, said) {
					t.Errorf("%q carries %q", reason, said)
				}
			}
		})
	}
	t.Run("broker refuses", func(t *testing.T) {
		l, broker := brokerLooker(t)
		broker.Allow("team-a", nil, nil)
		l.refuses(repo, extension.ProbeFailed, lost)
	})
	t.Run("broker unreachable", func(t *testing.T) {
		l, broker := brokerLooker(t)
		broker.Close()
		l.refuses(repo, extension.ProbeFailed, unreachable)
	})
	t.Run("no credential", func(t *testing.T) {
		fake := githubtest.New(repo)
		t.Cleanup(fake.Close)
		l := newLooker(t, fake, func(string) string { return "" }, tokenEntry("eng", repo, fake.URL))
		l.refuses(repo, extension.ProbeFailed, "isn't available")
	})
}

// TestRepositoryProbeAsksOnlyForEntries: a repository no entry names is refused
// in the same words whether or not there is one, and GitHub isn't asked, as for
// what isn't a repository's name at all. An entry whose change waits for a
// restart answers for neither its old repository nor its new one.
func TestRepositoryProbeAsksOnlyForEntries(t *testing.T) {
	fake := githubtest.New(repo, "eng-token")
	t.Cleanup(fake.Close)
	theme(fake)
	l := newLooker(t, fake, ownToken, tokenEntry("eng", "octo/gadgets", fake.URL))
	before := len(fake.Requests())
	there, not := l.refuses(repo, extension.ProbeInvalidInput, "runs no github entry"), l.refuses("octo/nothing", extension.ProbeInvalidInput, "runs no github entry")
	if there != not {
		t.Errorf("one that exists is refused with %q, one that doesn't with %q", there, not)
	}
	for _, bad := range []string{"", "widgets", "octo/", "octo/widgets/issues", "https://github.com/octo/widgets", "octo/wid gets", "octo/widgets\n"} {
		l.refuses(bad, extension.ProbeInvalidInput, "repo is owner/name")
	}
	l.x.Configure(context.Background(), protocol.ConfigureParams{Entries: []protocol.ConfigEntry{tokenEntry("eng", repo, fake.URL)}})
	l.refuses("octo/gadgets", extension.ProbeInvalidInput, "runs no github entry")
	l.refuses(repo, extension.ProbeFailed, "isn't running as it is configured")
	if n := len(fake.Requests()) - before; n != 0 {
		t.Errorf("GitHub was asked %d times: %q", n, fake.Requests()[before:])
	}
}

// TestRepositoryProbeWithSeveralEntries: the entry that can read the repository
// answers for it, and access isn't said to be lost while one couldn't find out.
func TestRepositoryProbeWithSeveralEntries(t *testing.T) {
	fake := githubtest.New(repo, "ops-token")
	t.Cleanup(fake.Close)
	theme(fake)
	eng, ops := tokenEntry("eng", repo, fake.URL), tokenEntry("ops", "Octo/Widgets", fake.URL)
	for _, entries := range [][]protocol.ConfigEntry{{eng, ops}, {ops, eng}} {
		l := newLooker(t, fake, ownToken, entries...)
		if res := l.answers(repo, themeAnswer); !strings.Contains(res.Command, "ops-gh") {
			t.Errorf("answered by %q, want ops-gh", res.Command)
		}
		fake.FailNext("/repos/Octo/Widgets", 1)
		l.refuses(repo, extension.ProbeFailed, unreachable)
	}
}

// TestRepositoryProbeFitsASession: a top level of thousands of names is cut to
// what a setup session takes and says so, and neither files nor directories
// push the other out.
func TestRepositoryProbeFitsASession(t *testing.T) {
	const most = 32 << 10 // setup.probe's
	fake := githubtest.New(repo, "eng-token")
	t.Cleanup(fake.Close)
	text, files, bytes := "", map[string]*string{}, map[string]int64{}
	for i := range 4000 {
		files[fmt.Sprintf("<a file & its number %d>", i)] = &text // which JSON writes longer
		files[fmt.Sprintf("directory-%d/file", i)] = &text
	}
	for i := range 700 {
		bytes[fmt.Sprintf("A Language With A Long Name %d", i)] = int64(1000 + i)
	}
	fake.AddCommit("main", githubtest.Commit{SHA: "c1", Files: files})
	l := newLooker(t, fake, ownToken, tokenEntry("eng", repo, fake.URL))
	look := func() (out struct {
		Languages          []struct{ Name string }
		Files, Directories []string
		Truncated          bool
	}) {
		t.Helper()
		res, _, err := l.look(repo)
		raw, _ := json.Marshal(res.Output)
		if err != nil || len(raw) > most {
			t.Fatalf("%d bytes, %v, want at most %d", len(raw), err, most)
		}
		if err := errors.Join(err, json.Unmarshal(raw, &out)); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if out := look(); !out.Truncated || len(out.Files) < 100 || len(out.Directories) < 100 || len(out.Languages) != 0 {
		t.Fatalf("%d files, %d directories, truncated %v", len(out.Files), len(out.Directories), out.Truncated)
	}
	fake.SetLanguages(bytes)
	if out := look(); !out.Truncated || len(out.Languages) != 50 || out.Languages[0].Name != "A Language With A Long Name 699" {
		t.Fatalf("languages %+v, truncated %v, want the 50 largest", out.Languages, out.Truncated)
	}

	// Cut by GitHub itself.
	fake.AddCommit("main", githubtest.Commit{SHA: "c2", Files: map[string]*string{"a": &text, "b": &text, "c": &text}})
	fake.SetLanguages(nil)
	if out := look(); out.Truncated || len(out.Files) != 3 {
		t.Fatalf("three files: %+v", out)
	}
	fake.SetTreeLimit(2)
	if out := look(); !out.Truncated || len(out.Files) != 2 {
		t.Fatalf("GitHub's own cut: %+v", out)
	}
}
