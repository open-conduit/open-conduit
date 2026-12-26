package integration_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	githubext "github.com/open-conduit/open-conduit/extensions/github/pkg"
	sc "github.com/open-conduit/open-conduit/extensions/schedule"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// The release's scale check (#1704): the daemon and its extensions' own
// processes, on a store the size a busy installation has after a year, taken
// through what an operator does on the day they upgrade, one timed step at a
// time. TestLoadScale (load_scale_test.go) is the check, which release.yml
// runs. What is here is what TestScaleHoldStep needs too, which shows in
// ordinary CI that the check fails on the fault it was written for.

const (
	// scaleEventsMost is the most Events one step may have the host send an
	// extension. A read that goes through the log is quick on a fast machine
	// and still sends it all.
	scaleEventsMost = 5000
	// scaleMemoryMost is the resident memory, in KB, that the daemon and its
	// extensions may use together: a small container's.
	scaleMemoryMost = 512 << 10

	scaleRepo   = "widgets"
	scaleSource = "github/github.com/octo/" + scaleRepo
)

// scaleStore is how much history a store has.
type scaleStore struct {
	// deliveries and others are the Events that opened no Work: raw webhook
	// deliveries, and the rest.
	deliveries, others int
	// finished is how many Works finished, each after one run and with each
	// Events.
	finished, each int
	// parked is how many issues' Work waits for a comment.
	parked int
	// runs is how many runs the job "backup" has finished.
	runs int
	// comments is how many comments the GitHub extension has on record as
	// posted.
	comments int
}

// scaleConfig is one scope with a repository, whose issues an agent works and
// those labelled scheduled are held, and a job run by hand. The agent parks on
// the first turn of an issue whose title says so, until someone comments.
// Everything reaches the daemon by webhook: the scans are an hour apart.
func scaleConfig(apiURL string) map[string]any {
	var cfg, hooked map[string]any
	_ = json.Unmarshal(jobHistoryConfig(apiURL), &cfg)
	_ = json.Unmarshal(webhookConfig(apiURL), &hooked)
	scope, from := cfg["scopes"].([]any)[0].(map[string]any), hooked["scopes"].([]any)[0].(map[string]any)
	cfg["settings"], scope["secret_refs"] = hooked["settings"], from["secret_refs"]
	scope["extensions"].([]any)[0] = from["extensions"].([]any)[0]
	allowed := scope["authorization"].(map[string]any)
	allowed["operations"] = append(allowed["operations"].([]any), "wait")
	for _, b := range scope["bindings"].([]any) {
		if b := b.(map[string]any); b["name"] == "run" {
			b["operations"] = append(b["operations"].([]any), "wait")
			c := b["config"].(map[string]any)
			c["command"] = `if grep -q "Parked issue" "$OS_INPUT_FILE"; then exec os wait --type ` + gh.TypeCommentHuman + ` --timeout 2592000 --request-id park >/dev/null; fi; ` + c["command"].(string)
		}
	}
	return cfg
}

// scaleRun is the check under way.
type scaleRun struct {
	t *testing.T
	d *drill
	// fakes are the GitHub of each repository, by its name.
	fakes map[string]*githubtest.Server
	// hooks is the running daemon's webhook listener.
	hooks string
	guids int

	steps []scaleStep
	// giveUp is when the step under way stops waiting.
	giveUp time.Time
	// sent is how many Events each extension had been sent when the last step
	// ended.
	sent map[string]int
	// peak, when set, is the most memory used since it was last asked, in KB.
	peak func() int64
}

// scaleStep is one step and what it took.
type scaleStep struct {
	name        string
	limit, took time.Duration
	// sent is how many Events each extension was sent in it, those of what
	// the step before left running included, and peak the most memory used.
	sent map[string]int
	peak int64
	// err is why it never finished, or finished wrongly.
	err error
}

var (
	scaleAlice = githubtest.User{Login: "alice", Type: "User"}
	eventsSent = regexp.MustCompile(`^(\S+) .*, (\d+) event\(s\) sent`)
)

// newScaleRun is a check on d, with want's history in its database. It leaves
// the daemon stopped.
//
// A daemon that has run for a year keeps its place in the log, and has an
// agent on each open issue. So the daemon itself makes those first, over a
// log with nothing in it. The history is then written beneath them, dated
// before them, and the extensions' places are moved past it.
func newScaleRun(t *testing.T, d *drill, want scaleStore) *scaleRun {
	t.Helper()
	r := &scaleRun{t: t, d: d, fakes: map[string]*githubtest.Server{}, sent: map[string]int{}}
	t.Setenv("OC_TEST_GITHUB_TOKEN", "tok")
	t.Setenv("OC_TEST_HOOK_SECRET", "hook-secret")
	fake := r.fake(scaleRepo)
	for i := range want.parked {
		fake.OpenIssue(fmt.Sprintf("Parked issue %d", i), "", scaleAlice, "bug")
	}
	d.extra = append(d.extra, "--webhook-addr", "127.0.0.1:0", "--public-url", "https://hooks.example.test", "--probe-addr", "127.0.0.1:0")
	r.write(scaleConfig(fake.URL))

	if err := r.launch(time.Minute); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	d.until("an agent parked on each open issue", 2*time.Minute, func() bool {
		page, err := d.c.Works(ctx, url.Values{"scope_id": {"eng"}, "kind": {gh.WorkKind}, "state": {"waiting"}, "limit": {"200"}})
		return err == nil && len(page.Items) == want.parked
	})
	if err := r.trigger("first"); err != nil {
		t.Fatal(err)
	}
	d.until("the job's first run announced", 30*time.Second, func() bool {
		page, err := d.c.Events(ctx, url.Values{"type": {sc.TypeRunCompleted}})
		return err == nil && len(page.Items) == 1
	})
	d.stop()

	started := time.Now()
	seedScale(t, filepath.Join(d.state, "conduit.db"), want)
	t.Logf("wrote the history in %s", time.Since(started).Round(time.Second))
	return r
}

// fake is a repository's GitHub, whose clock says now.
func (r *scaleRun) fake(repo string) *githubtest.Server {
	f := githubtest.New("octo/"+repo, "tok")
	r.t.Cleanup(f.Close)
	f.Advance(time.Since(f.Now()))
	r.fakes[repo] = f
	return f
}

func (r *scaleRun) write(cfg map[string]any) {
	r.t.Helper()
	b, err := json.Marshal(cfg)
	if err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(r.d.config, b, 0o600); err != nil {
		r.t.Fatal(err)
	}
}

// launch starts the daemon as an operator does, with the pace a release has,
// and waits until it is ready.
func (r *scaleRun) launch(most time.Duration) error {
	r.d.spawn("")
	r.giveUp = time.Now().Add(most)
	gone := false
	if err := r.until("the daemon ready", func() bool {
		select {
		case <-r.d.exited:
			gone = true
			return true
		default:
		}
		addr := r.d.probeAddr()
		if addr == "" {
			return false
		}
		res, err := http.Get("http://" + addr + "/readyz")
		if err != nil {
			return false
		}
		res.Body.Close()
		return res.StatusCode == http.StatusOK
	}); err != nil {
		return err
	}
	if gone {
		return errors.New("the daemon exited, and its log says why")
	}
	return r.until("the webhook listener", func() bool {
		if !r.d.answers() {
			return false
		}
		report, err := r.d.c.Doctor(context.Background(), false)
		if err != nil {
			return false
		}
		m := listenerAddr.FindStringSubmatch(check(report, "webhooks").Detail)
		if m == nil {
			return false
		}
		r.hooks = "http://" + m[1]
		return true
	})
}

// until waits for ok, as long as the step under way may take.
func (r *scaleRun) until(what string, ok func() bool) error {
	if !eventually(time.Until(r.giveUp), ok) {
		return fmt.Errorf("still waiting for %s", what)
	}
	return nil
}

// step times do, which waits with until, and records what it took and what it
// had the extensions sent. A step over its limit has as long again, twice, to
// finish, so the check can say how slow it was. It reports whether it finished.
func (r *scaleRun) step(name string, limit time.Duration, do func() error) bool {
	r.t.Helper()
	if r.peak != nil {
		r.peak()
	}
	began := time.Now()
	r.giveUp = began.Add(3 * limit)
	s := scaleStep{name: name, limit: limit, err: do(), took: time.Since(began)}
	if r.peak != nil {
		s.peak = r.peak()
	}
	now, err := r.eventsSent()
	if s.err == nil {
		s.err = err
	}
	s.sent = map[string]int{}
	for name, n := range now {
		// A daemon started again counts from nothing.
		if s.sent[name] = n - r.sent[name]; n < r.sent[name] {
			s.sent[name] = n
		}
	}
	r.sent = now
	r.steps = append(r.steps, s)
	return s.err == nil
}

// eventsSent is how many Events the daemon has sent each extension since it
// started, as doctor says.
func (r *scaleRun) eventsSent() (map[string]int, error) {
	report, err := r.d.c.Doctor(context.Background(), false)
	if err != nil {
		return nil, err
	}
	out := map[string]int{}
	for _, item := range check(report, "extensions").Items {
		if m := eventsSent.FindStringSubmatch(item); m != nil {
			out[m[1]], _ = strconv.Atoi(m[2])
		}
	}
	return out, nil
}

// problems are the limits the steps so far broke, each naming its step, what
// it used and its limit.
func (r *scaleRun) problems() []string {
	var out []string
	for _, s := range r.steps {
		switch {
		case s.err != nil:
			out = append(out, fmt.Sprintf("%s: %v after %s (its limit is %s)", s.name, s.err, roundSeconds(s.took), s.limit))
		case s.took > s.limit:
			out = append(out, fmt.Sprintf("%s took %s, and its limit is %s", s.name, roundSeconds(s.took), s.limit))
		}
		for _, name := range slices.Sorted(maps.Keys(s.sent)) {
			if n := s.sent[name]; n > scaleEventsMost {
				out = append(out, fmt.Sprintf("%s: the %s extension was sent %d events, and the limit is %d", s.name, name, n, scaleEventsMost))
			}
		}
		if s.peak > scaleMemoryMost {
			out = append(out, fmt.Sprintf("%s: the daemon and its extensions used %d MB, and the limit is %d MB", s.name, s.peak>>10, scaleMemoryMost>>10))
		}
	}
	return out
}

func roundSeconds(d time.Duration) string { return d.Round(10 * time.Millisecond).String() }

// deliver posts one signed webhook of a repository's.
func (r *scaleRun) deliver(repo, event string, body []byte) error {
	r.guids++
	req, err := http.NewRequest(http.MethodPost, r.hooks+"/github/eng/"+repo, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header = githubtest.Sign("hook-secret", event, "scale-"+strconv.Itoa(r.guids), body)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	res.Body.Close()
	if res.StatusCode != http.StatusAccepted {
		return fmt.Errorf("the %s webhook was answered %d", event, res.StatusCode)
	}
	return nil
}

// trigger runs the job "backup".
func (r *scaleRun) trigger(delivery string) error {
	_, err := r.d.c.SubmitEvent(context.Background(), client.EventRequest{ScopeID: "eng", Type: "schedule.run", DeliveryID: delivery, CorrelationKey: &client.Key{Source: jobNS, ExternalID: sc.JobKey("backup")}}, "scale-"+delivery)
	return err
}

// work is an issue's Work, once it has one.
func (r *scaleRun) work(repo string, n int) (client.Work, bool) {
	key := client.Key{Source: "github/github.com/octo/" + repo, ExternalID: gh.IssueKey(n, "")}
	page, err := r.d.c.Works(context.Background(), url.Values{"key": {key.ExternalID}})
	if err != nil {
		return client.Work{}, false
	}
	i := slices.IndexFunc(page.Items, func(w client.Work) bool { return slices.Contains(w.CorrelationKeys, key) })
	if i < 0 {
		return client.Work{}, false
	}
	return page.Items[i], true
}

// hold opens an issue held on condition, and waits until it is.
func (r *scaleRun) hold(condition string) (n int, err error) {
	fake := r.fakes[scaleRepo]
	n = fake.OpenIssue("Held on "+condition, "<!-- waitFor: "+condition+" -->", scaleAlice, "scheduled")
	if err := r.deliver(scaleRepo, "issues", fake.IssuesHook("opened", n)); err != nil {
		return n, err
	}
	return n, r.until("the issue held on "+condition, func() bool {
		w, ok := r.work(scaleRepo, n)
		return ok && w.State == "waiting"
	})
}

// holdOnIssue is the step that 10.2.0 couldn't finish on a large store.
func (r *scaleRun) holdOnIssue() (first, held int, ok bool) {
	first = r.fakes[scaleRepo].OpenIssue("Groundwork", "", scaleAlice, "backlog")
	ok = r.step("Set up a hold on an issue", 15*time.Second, func() (err error) {
		held, err = r.hold("issue:" + strconv.Itoa(first) + ":closed")
		return err
	})
	return first, held, ok
}

// githubDigest is how the GitHub extension names what it keeps.
func githubDigest(part string) string {
	h := sha256.Sum256([]byte(strconv.Itoa(len(part)) + ":" + part + "|"))
	return hex.EncodeToString(h[:])
}

// seedScale writes want's history through storage, as seedHistory does, into
// the SQLite database at path, all of it older than what is there.
func seedScale(t *testing.T, path string, want scaleStore) {
	t.Helper()
	ctx, now := context.Background(), time.Now().UTC()
	store, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	pad := strings.Repeat("x", 600)
	event := func(tx storage.Tx, at time.Time, id, typ, schema string, issue int, work domain.ID, data any) error {
		raw, err := json.Marshal(data)
		if err != nil {
			return err
		}
		e := domain.Event{ID: domain.ID(id), Type: typ, Source: scaleSource, DeliveryID: id, OccurredAt: at, ReceivedAt: at, Data: domain.Payload{Schema: schema, Data: raw}}
		if issue != 0 {
			e.CorrelationKey = &domain.CorrelationKey{Source: scaleSource, ExternalID: gh.IssueKey(issue, "")}
		}
		if _, _, err = runtime.AcceptInTx(tx, "eng", e); err != nil {
			return err
		}
		disposition := "unmatched"
		if work != "" {
			disposition = "queue"
		}
		return tx.MarkRouted(e.ID, work, disposition)
	}
	comment := func(at time.Time, i, issue int, body string) gh.CommentPayload {
		return gh.CommentPayload{Repo: "octo/" + scaleRepo, ID: int64(1_000_000 + i), Kind: "issue", Number: issue, Author: "alice", AuthorType: "User", Body: body, CreatedAt: at, UpdatedAt: at,
			URL: fmt.Sprintf("https://github.com/octo/%s/issues/%d#issuecomment-%d", scaleRepo, issue, 1_000_000+i)}
	}
	delivery := func(tx storage.Tx, at time.Time, i int) error {
		id := fmt.Sprintf("old-delivery-%d", i)
		p := gh.DeliveryPayload{Event: "issue_comment", Action: "created", Delivery: id, Repo: "octo/" + scaleRepo}
		switch i % 3 {
		case 0: // what a job on pushes to main takes
			p.Event, p.Action, p.Ref, p.Commits = "push", "", "refs/heads/main", 1
		case 1:
			p.Event, p.Action, p.Ref, p.Conclusion = "check_suite", "completed", "refs/heads/main", "failure"
		}
		p.After = githubDigest(id)[:40]
		for f := range 12 {
			p.Files = append(p.Files, fmt.Sprintf("internal/component-%d/a-file-the-push-changed-%02d.go", i%97, f))
		}
		return event(tx, at, id, gh.TypeDelivery, gh.SchemaDelivery, 0, "", p)
	}
	// said is the i-th Event about an issue, one in five of them a person's
	// comment.
	said := func(tx storage.Tx, at time.Time, id string, i, issue int, work domain.ID) error {
		switch i % 5 {
		case 0:
			return event(tx, at, id, gh.TypeCommentHuman, gh.SchemaComment, issue, work, comment(at, i, issue, pad))
		case 1, 2:
			return event(tx, at, id, gh.TypeCommentAgent, gh.SchemaComment, issue, work, comment(at, i, issue, pad))
		case 3:
			return event(tx, at, id, gh.TypeCommentBot, gh.SchemaComment, issue, work, comment(at, i, issue, pad))
		}
		checks := gh.ChecksPayload{Repo: "octo/" + scaleRepo, Number: issue, SHA: githubDigest(id)[:40], Complete: true}
		for c := range 6 {
			checks.Runs = append(checks.Runs, gh.CheckRun{Kind: "check_run", ID: int64(i*10 + c), Name: fmt.Sprintf("integration (%d/6)", c+1), State: "success", URL: fmt.Sprintf("https://github.com/octo/%s/runs/%d", scaleRepo, i*10+c)})
		}
		return event(tx, at, id, gh.TypeChecksPassed, gh.SchemaChecks, issue, work, checks)
	}
	other := func(tx storage.Tx, at time.Time, i int) error {
		return said(tx, at, fmt.Sprintf("old-other-%d", i), i, 200_000+i/10, "")
	}
	finished := func(tx storage.Tx, at time.Time, i int) error {
		issue := 100_000 + i
		name := "old-" + strconv.Itoa(i)
		work, run := domain.ID("work/"+name), domain.ID("work/"+name+"/attempt/1")
		if err := tx.PutWork(domain.Work{ID: work, Kind: gh.WorkKind, ScopeID: "eng", State: domain.WorkReady, CorrelationKeys: []domain.CorrelationKey{{Source: scaleSource, ExternalID: gh.IssueKey(issue, "")}}}, 0); err != nil {
			return err
		}
		for j := range want.each {
			if err := said(tx, at, fmt.Sprintf("%s-event-%d", name, j), 1_000_000+i*want.each+j, issue, work); err != nil {
				return err
			}
		}
		if err := tx.PutExecution(domain.Execution{ID: run, WorkID: work, ExecutorBinding: "run", Attempt: 1, State: domain.ExecutionPending, TriggerID: domain.ID(name + "-event-0")}, 0); err != nil {
			return err
		}
		if _, err := tx.Claim(run, "seed", time.Minute); err != nil {
			return err
		}
		x, err := tx.Execution(run)
		if err != nil {
			return err
		}
		x.State, x.Outcome, x.FinishedAt = domain.ExecutionCompleted, &domain.Outcome{Kind: domain.OutcomeCompleted, Summary: "fixed"}, &at
		if err := tx.PutExecution(x, x.Revision); err != nil {
			return err
		}
		w, err := tx.Work(work)
		if err != nil {
			return err
		}
		w.State = domain.WorkCompleted
		return tx.PutWork(w, w.Revision)
	}

	// The kinds take turns through the log, a thousand Events to a batch, over
	// the ten days before the store's own.
	const span = 10 * 24 * time.Hour
	batches := max(1, (want.deliveries+want.others+want.finished*want.each)/1000)
	for b := range batches {
		at := now.Add(-span + time.Duration(b)*(span-time.Hour)/time.Duration(batches))
		if err := store.Transact(ctx, storage.Guard{Now: at}, func(tx storage.Tx) error {
			for _, kind := range []struct {
				n   int
				put func(storage.Tx, time.Time, int) error
			}{{want.deliveries, delivery}, {want.others, other}, {want.finished, finished}} {
				for i := kind.n * b / batches; i < kind.n*(b+1)/batches; i++ {
					if err := kind.put(tx, at, i); err != nil {
						return err
					}
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	projection := "github.projection." + githubDigest(scaleSource)[:16]
	job := domain.ID(sc.WorkID(jobNS, "backup"))
	var like domain.Execution
	if err := store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		for i := range want.comments {
			id := fmt.Sprintf("tool/old-comment-%d", i)
			at := now.Add(-span)
			raw, _ := json.Marshal(map[string]any{"id": id, "work": fmt.Sprintf("work/old-%d", i%want.finished), "repo": "octo/" + scaleRepo, "number": 100_000 + i%want.finished, "body_digest": githubDigest(pad), "state": "posted",
				"attempts": 1, "created_at": at, "attempted_at": at, "comment_id": 5_000_000 + i, "url": fmt.Sprintf("https://github.com/octo/%s/issues/%d#issuecomment-%d", scaleRepo, 100_000+i%want.finished, 5_000_000+i)})
			if err := tx.Put(projection, "intent/"+githubDigest(id)[:40], raw); err != nil {
				return err
			}
		}
		latest, err := tx.LatestSequence()
		if err != nil {
			return err
		}
		// What each extension keeps its place by, moved past the history (the
		// store dates a change no earlier than the last, so the history's Work
		// changed just now). One that isn't there means the extension keeps it
		// some other way, and this would be the store of a daemon that had
		// been away for all of the history.
		for _, place := range []struct {
			ns, key string
			value   any
		}{
			{projection, "ack/cursor", map[string]any{"after": latest}},
			{projection, "works/cursor", map[string]any{"since": time.Now().UTC()}},
			{"schedule.deliveries", "cursor", latest},
		} {
			if _, err := tx.Get(place.ns, place.key); err != nil {
				return fmt.Errorf("%s in %s: %w", place.key, place.ns, err)
			}
			raw, _ := json.Marshal(place.value)
			if err := tx.Put(place.ns, place.key, raw); err != nil {
				return err
			}
		}
		var found bool
		if like, found, err = storage.LatestAttempt(tx, job); err == nil && !found {
			err = errors.New("the job has no run")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// The first run's files are its own.
	like.Artifacts, like.Outcome = nil, &domain.Outcome{Kind: domain.OutcomeCompleted}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repeatRun(t, db, false, like, want.runs-1, "job ran")
	if err := store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		return sc.MarkEndedInTx(tx, job, uint32(want.runs))
	}); err != nil {
		t.Fatal(err)
	}
}

// installScanningGitHub puts the GitHub extension that reads one key's Events
// from the whole log (scanninggithub) beside d's config, where it is used in
// place of the bundled one.
func installScanningGitHub(t *testing.T, d *drill) {
	t.Helper()
	built, err := sharedBuild("scanninggithub", []string{"race=" + strconv.FormatBool(raceEnabled)}, func(dir string) error {
		args := []string{"build", "-o", filepath.Join(dir, "scanninggithub")}
		if raceEnabled {
			args = append(args, "-race")
		}
		if out, err := exec.Command("go", append(args, "./scanninggithub")...).CombinedOutput(); err != nil {
			return fmt.Errorf("build scanninggithub: %v\n%s", err, out)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(filepath.Dir(d.config), "extensions", githubext.Name)
	if err := os.MkdirAll(filepath.Join(dir, githubext.PlaybooksDir), 0o700); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(built, "scanninggithub")
	manifest, err := exec.Command(bin, "package-manifest").Output()
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{protocol.ManifestFile: string(manifest)}
	for name, text := range githubext.Playbooks() {
		files[filepath.Join(githubext.PlaybooksDir, name)] = text
	}
	for name, text := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(bin, filepath.Join(dir, "scanninggithub")); err != nil {
		t.Fatal(err)
	}
}

// TestScaleHoldStep is the negative control of the release's scale check
// (TestLoadScale). Its step that sets up a hold, on a small store, passes with
// the GitHub extension as it is, and fails once that is replaced by one whose
// SDK store answers CorrelationEvents from the whole log, as 10.2.0's did
// (#1688).
func TestScaleHoldStep(t *testing.T) {
	if testing.Short() {
		t.Skip("process drills")
	}
	d := newDrill(t)
	r := newScaleRun(t, d, scaleStore{deliveries: 4000, others: 1000, finished: 10, each: 25, parked: 2, runs: 20, comments: 50})
	// problems is what the step says is wrong.
	problems := func() []string {
		t.Helper()
		r.steps = nil
		if err := r.launch(time.Minute); err != nil {
			t.Fatal(err)
		}
		var err error
		if r.sent, err = r.eventsSent(); err != nil {
			t.Fatal(err)
		}
		if _, _, ok := r.holdOnIssue(); !ok {
			t.Fatalf("the hold was never set up: %q", r.problems())
		}
		d.stop()
		return r.problems()
	}
	if got := problems(); len(got) != 0 {
		t.Errorf("the step failed: %q", got)
	}
	installScanningGitHub(t, d)
	if got := problems(); !slices.ContainsFunc(got, func(p string) bool {
		return strings.HasPrefix(p, "Set up a hold on an issue: the github extension was sent ")
	}) {
		t.Errorf("negative control: the step passed (%q) with %v events sent", got, r.steps[0].sent)
	}
}
