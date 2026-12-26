//go:build loadtest

package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	sc "github.com/open-conduit/open-conduit/extensions/schedule"
	"github.com/open-conduit/open-conduit/internal/storage/postgres"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// releaseScale is a busy installation after a year or two.
var releaseScale = scaleStore{deliveries: 300_000, others: 100_000, finished: 4_000, each: 25, parked: 49, runs: 10_000, comments: 5_000}

// TestLoadScale is the check a release has to pass (#1704, make load-scale
// and make load-scale-postgres): each step within its limit, no step sending an
// extension more than scaleEventsMost Events, and the daemon and its
// extensions never using more than scaleMemoryMost together. The limits are
// several times what each step takes, so that a slow runner doesn't fail a
// release. It prints the same table whether it passes or fails.
//
// A step over a limit doesn't end it, so one run says all that is wrong.
func TestLoadScale(t *testing.T) {
	began := time.Now()
	bin := releaseBinary(t)
	d := newDrillOf(t, bin)
	d.extra = []string{"--web", "--web-addr", "127.0.0.1:0"}
	want := releaseScale
	// A part of the store, for working on the check itself.
	if percent := loadEnv(t, "OC_SCALE_PERCENT", 100)[0]; percent != 100 {
		for _, n := range []*int{&want.deliveries, &want.others, &want.finished, &want.runs, &want.comments} {
			*n = *n * percent / 100
		}
	}
	r := newScaleRun(t, d, want)
	if loadBackendName(t) == "postgres" {
		moveToPostgres(t, d)
	}
	report := newLoadReport(t, loadTitle(t, "Scale check"))
	report.note("%d raw deliveries and %d other Events that opened no Work, %d Events on %d finished Works, %d unfinished Works, one a job with %d finished runs, and %d posted comments. The store took %s to make.",
		want.deliveries, want.others, want.finished*want.each, want.finished, want.parked+1, want.runs, want.comments, time.Since(began).Round(time.Second))
	r.peak = sampleMemory(t, d.state)

	whole := r.take()
	var rows [][]string
	for _, s := range r.steps {
		most := "none"
		for _, name := range slices.Sorted(maps.Keys(s.sent)) {
			if n := s.sent[name]; n > 0 && n == slices.Max(slices.Collect(maps.Values(s.sent))) {
				most = fmt.Sprintf("%d (%s)", n, name)
				break
			}
		}
		rows = append(rows, []string{s.name, roundSeconds(s.took), s.limit.String(), most, fmt.Sprintf("%d MB", s.peak>>10)})
	}
	report.table([]string{"Step", "Took", "Limit", fmt.Sprintf("Most events sent to an extension (limit %d)", scaleEventsMost), fmt.Sprintf("Most memory (limit %d MB)", scaleMemoryMost>>10)}, rows)
	if !whole {
		report.note("Nothing after the last of these was tried.")
	}
	for _, p := range r.problems() {
		report.note("**Failed.** %s", p)
		t.Error(p)
	}
}

// take is the check's steps, in order. It reports whether it got to the end:
// a step that never finishes ends it, since those after it need what it does.
func (r *scaleRun) take() (whole bool) {
	ctx, fake := context.Background(), r.fakes[scaleRepo]
	if !r.step("Start, until /readyz answers", 30*time.Second, func() error { return r.launch(3 * 30 * time.Second) }) {
		return false
	}
	if !r.step("Take a webhook for a new issue, until its Work exists", 5*time.Second, func() error {
		n := fake.OpenIssue("Header wobbles", "", scaleAlice, "bug")
		if err := r.deliver(scaleRepo, "issues", fake.IssuesHook("opened", n)); err != nil {
			return err
		}
		return r.until("the issue's Work", func() bool { _, ok := r.work(scaleRepo, n); return ok })
	}) {
		return false
	}

	first, heldOnIssue, ok := r.holdOnIssue()
	if !ok {
		return false
	}
	pull := fake.OpenPull("Feature", "", "feature", "h1", scaleAlice)
	fake.SetCheck("h1", "test", "in_progress", "")
	heldOnChecks := 0
	if !r.step("Set up a hold on a pull request's checks", 15*time.Second, func() (err error) {
		heldOnChecks, err = r.hold("pr:" + strconv.Itoa(pull) + ":checks")
		return err
	}) {
		return false
	}
	if !r.step("Close the issue and pass the checks, until both held issues start", 15*time.Second, func() error {
		fake.CloseIssue(first, "completed")
		fake.SetCheck("h1", "test", "completed", "success")
		if err := errors.Join(r.deliver(scaleRepo, "issues", fake.IssuesHook("closed", first)), r.deliver(scaleRepo, "check_run", fake.FinishedCheckHook("h1", "test", pull))); err != nil {
			return err
		}
		return r.until("an agent on both held issues", func() bool { return r.worked(heldOnIssue) && r.worked(heldOnChecks) })
	}) {
		return false
	}

	cfg := scaleConfig(fake.URL)
	if !r.step("Add a second repository and comment there, until the comment has its reaction", 30*time.Second, func() error { return r.addRepository(cfg) }) {
		return false
	}
	pushed := ""
	if !r.step("Add a first job with `on` and push, until it runs once, for that push", 15*time.Second, func() (err error) {
		pushed, err = r.addPushJob(cfg)
		return err
	}) {
		return false
	}
	held := 0
	if !r.step("Set up a hold on the job with 10,000 runs", 15*time.Second, func() (err error) {
		held, err = r.hold("job:backup")
		return err
	}) {
		return false
	}
	if !r.step("Run the job with 10,000 runs, until a wait on it wakes", 15*time.Second, func() error {
		if err := r.trigger("next"); err != nil {
			return err
		}
		return r.until("an agent on the issue held for the job", func() bool { return r.worked(held) })
	}) {
		return false
	}

	for _, list := range []string{"work", "events", "executions"} {
		r.step("`"+list+" list`, 20 rows", 3*time.Second, func() error {
			out, err := r.command(list, "list", "--limit", "20")
			if lines := strings.Count(out, "\n"); err == nil && lines < 20 {
				err = fmt.Errorf("it printed %d lines", lines)
			}
			return err
		})
	}
	r.step("`doctor`", 3*time.Second, func() error {
		_, err := r.d.c.Doctor(ctx, false)
		return err
	})
	page, err := r.webPage()
	if err != nil {
		r.t.Error(err)
		return false
	}
	r.step("A finished Work's page", 3*time.Second, func() error { return page("work/old-17") })
	r.step("The page of the job with 10,000 runs", 3*time.Second, func() error { return page(sc.WorkID(jobNS, "backup")) })
	file, err := r.runFile(heldOnIssue)
	if err != nil {
		r.t.Error(err)
		return false
	}
	r.step("One run's file", 3*time.Second, func() error {
		_, err := r.command("artifacts", "cat", file)
		return err
	})
	if !r.step("Take a backup", 2*time.Minute, func() error {
		asked, err := r.d.c.RequestBackup(ctx)
		if err != nil {
			return err
		}
		var failed error
		return errors.Join(r.until("the backup "+asked.Bundle, func() bool {
			b, err := r.d.c.Backup(ctx, asked.Bundle)
			if err == nil && b.State == "failed" {
				failed = fmt.Errorf("the backup failed: %+v", b)
			}
			return failed != nil || err == nil && b.State == "published"
		}), failed)
	}) {
		return false
	}
	// Whatever old deliveries the new job was still to be given, it has by now.
	if err := r.ranOnlyFor(pushed); err != nil {
		r.t.Errorf("the job with `on`: %v", err)
	}
	r.step("Stop, and start again", 30*time.Second, func() error {
		_ = r.d.cmd.Process.Signal(syscall.SIGTERM)
		if err := r.until("the daemon to stop", func() bool {
			select {
			case <-r.d.exited:
				return true
			default:
				return false
			}
		}); err != nil {
			return err
		}
		return r.launch(time.Until(r.giveUp))
	})
	return true
}

// worked says whether an agent has started on an issue, past any hold.
func (r *scaleRun) worked(n int) bool {
	w, ok := r.work(scaleRepo, n)
	if !ok {
		return false
	}
	page, err := r.d.c.Executions(context.Background(), url.Values{"work_id": {w.ID}})
	return err == nil && slices.ContainsFunc(page.Items, func(x client.Execution) bool { return x.ExecutorBinding == "run" && x.StartedAt != "" })
}

func (r *scaleRun) apply(cfg map[string]any, key string) error {
	ctx := context.Background()
	raw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	current, err := r.d.c.Config(ctx)
	if err != nil {
		return err
	}
	v, err := r.d.c.ValidateConfig(ctx, raw)
	if err != nil {
		return err
	}
	if !v.Valid {
		return fmt.Errorf("the config is not valid: %+v", v)
	}
	_, err = r.d.c.ApplyConfig(ctx, raw, v.CandidateHash, current.Generation, key)
	return err
}

// addRepository adds octo/second to cfg and applies it, and has a person
// comment on an issue there that an agent is waiting on.
func (r *scaleRun) addRepository(cfg map[string]any) error {
	const repo = "second"
	fake := r.fake(repo)
	n := fake.OpenIssue("Parked issue there", "", scaleAlice, "bug")
	scope := cfg["scopes"].([]any)[0].(map[string]any)
	allowed := scope["authorization"].(map[string]any)
	allowed["connections"] = append(allowed["connections"].([]any), repo)
	cfg["connections"] = append(cfg["connections"].([]any), map[string]any{"id": repo, "type": "github", "config": map[string]any{"api_url": fake.URL}, "secret_refs": map[string]any{"token": "env:OC_TEST_GITHUB_TOKEN"}})
	scope["extensions"] = append(scope["extensions"].([]any), map[string]any{"name": repo, "type": "github", "connection": repo, "secret_names": []string{"hook"},
		"config": map[string]any{"namespace": "github/github.com/octo/" + repo, "scope": "eng", "repo": "octo/" + repo, "webhook_secret": "hook", "manage_webhook": true}})
	if err := r.apply(cfg, "add-repository"); err != nil {
		return err
	}
	var refused error
	if err := r.until("the new repository's webhook", func() bool {
		refused = r.deliver(repo, "issues", fake.IssuesHook("opened", n))
		return refused == nil
	}); err != nil {
		return errors.Join(err, refused)
	}
	if err := r.until("an agent waiting on the new repository's issue", func() bool {
		w, ok := r.work(repo, n)
		return ok && w.State == "waiting"
	}); err != nil {
		return err
	}
	c := fake.AddComment(n, scaleAlice, "please")
	if err := r.deliver(repo, "issue_comment", fake.CommentHook("created", c)); err != nil {
		return err
	}
	return r.until("the comment's reaction", func() bool { return fake.Reactions(c)["+1"] == 1 })
}

// addPushJob adds a job that runs on pushes to main to cfg and applies it, and
// pushes. It returns the push's delivery.
func (r *scaleRun) addPushJob(cfg map[string]any) (delivery string, err error) {
	for _, x := range cfg["scopes"].([]any)[0].(map[string]any)["extensions"].([]any) {
		if x := x.(map[string]any); x["type"] == "schedule" {
			c := x["config"].(map[string]any)
			c["jobs"] = append(c["jobs"].([]any), map[string]any{"name": "deploy", "on": map[string]any{"events": []string{"push"}, "branches": []string{"main"}}})
		}
	}
	if err := r.apply(cfg, "add-job"); err != nil {
		return "", err
	}
	if err := r.deliver(scaleRepo, "push", r.fakes[scaleRepo].PushHook("refs/heads/main", strings.Repeat("a", 40), strings.Repeat("b", 40), "main.go")); err != nil {
		return "", err
	}
	delivery = "scale-" + strconv.Itoa(r.guids)
	if err := r.until("the job's run", func() bool {
		page, err := r.d.c.Executions(context.Background(), url.Values{"work_id": {sc.WorkID(jobNS, "deploy")}})
		return err == nil && slices.ContainsFunc(page.Items, func(x client.Execution) bool { return x.StartedAt != "" })
	}); err != nil {
		return "", err
	}
	return delivery, r.ranOnlyFor(delivery)
}

// ranOnlyFor says whether the job with `on` has been triggered once, by that
// delivery and none that was there before the job.
func (r *scaleRun) ranOnlyFor(delivery string) error {
	page, err := r.d.c.Events(context.Background(), url.Values{"type": {sc.TypeEvent}, "limit": {"200"}})
	if err != nil {
		return err
	}
	var by []string
	for _, e := range page.Items {
		var p sc.TriggerPayload
		if err := json.Unmarshal(e.Data.Data, &p); err != nil {
			return err
		}
		by = append(by, p.Delivery)
	}
	if !slices.Equal(by, []string{delivery}) {
		return fmt.Errorf("it was triggered %d times, first by %v, and only the push %s should have", len(by), by[:min(len(by), 3)], delivery)
	}
	return nil
}

// command runs the CLI beside the daemon, as an operator does.
func (r *scaleRun) command(args ...string) (string, error) {
	out, err := exec.Command(r.d.bin, append([]string{"--data-dir", r.d.state}, args...)...).CombinedOutput()
	if err != nil {
		err = fmt.Errorf("open-conduit %s: %w\n%s", strings.Join(args, " "), err, out)
	}
	return string(out), err
}

// webPage signs in to the web view, and returns what opens a Work's page.
func (r *scaleRun) webPage() (func(work string) error, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	browser := &http.Client{Jar: jar}
	at := r.d.webSignInURL()
	if at == "" {
		return nil, errors.New("the web view gave no sign-in URL")
	}
	get := func(at string) (string, error) {
		res, err := browser.Get(at)
		if err != nil {
			return "", err
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err == nil && res.StatusCode != http.StatusOK {
			err = fmt.Errorf("the web view answered %s", res.Status)
		}
		return string(body), err
	}
	if _, err := get(at); err != nil {
		return nil, err
	}
	base, _, _ := strings.Cut(at, "/login")
	return func(work string) error {
		body, err := get(base + "/work?" + url.Values{"id": {work}}.Encode())
		if err == nil && !strings.Contains(body, work) {
			err = errors.New("the page isn't the Work's")
		}
		return err
	}, nil
}

// runFile is a file that a run of the issue's agent kept.
func (r *scaleRun) runFile(n int) (string, error) {
	w, _ := r.work(scaleRepo, n)
	var file string
	if !eventually(30*time.Second, func() bool {
		page, err := r.d.c.Artifacts(context.Background(), url.Values{"work_id": {w.ID}})
		if err == nil && len(page.Items) > 0 {
			file = page.Items[0].ID
		}
		return file != ""
	}) {
		return "", fmt.Errorf("no run of %q kept a file", w.ID)
	}
	return file, nil
}

// releaseBinary is open-conduit as a release builds it, with its toolbelt and
// bundled packages beside it.
func releaseBinary(t *testing.T) string {
	t.Helper()
	dir, err := sharedBuild("release-bin", nil, func(dir string) error {
		for _, name := range []string{"open-conduit", "os"} {
			cmd := exec.Command("go", "build", "-trimpath", "-o", filepath.Join(dir, name), "./cmd/"+name)
			cmd.Dir, cmd.Env = "..", append(os.Environ(), "CGO_ENABLED=0")
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("build %s: %v\n%s", name, err, out)
			}
		}
		return bundleHostPackages(dir)
	})
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "open-conduit")
}

// moveToPostgres converts a stopped drill's own database into a schema of the
// server OPEN_CONDUIT_TEST_POSTGRES names, as an installation that changes
// database does, and has the daemon use it. So the two databases are tried on
// the same history, and it is written in minutes: each Event takes the store
// several round trips to accept, and the conversion one.
func moveToPostgres(t *testing.T, d *drill) {
	t.Helper()
	began, ctx, path := time.Now(), context.Background(), filepath.Join(d.state, "conduit.db")
	store, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(d.root, "snapshot.db")
	err = errors.Join(store.Snapshot(ctx, snapshot, func(storage.Tx) error { return nil }), store.Close())
	if err != nil {
		t.Fatal(err)
	}
	from, to, err := storage.Converter(sqlite.Name, postgres.Name)
	if err != nil {
		t.Fatal(err)
	}
	b := useLoadBackend(t, d)
	now := time.Now()
	if err := to.Import(ctx, b.location, now, func(emit func(storage.Record) error) error { return from.Dump(ctx, snapshot, now, emit) }); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{snapshot, path, path + "-wal", path + "-shm"} {
		if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	// State that several hosts can reach records the policy it last ran
	// under, and what was moved there has none to show.
	d.extra = append(d.extra, "--accept-policy", "none")
	t.Logf("moved the history to PostgreSQL in %s", time.Since(began).Round(time.Second))
}

// sampleMemory samples, each second until the test ends, the resident memory
// of the daemon on state and of its extensions, whose processes are its
// children. It returns what gives the most used since it was last asked, in KB.
func sampleMemory(t *testing.T, state string) (peak func() int64) {
	t.Helper()
	var mu sync.Mutex
	var most int64
	sample := func() {
		out, err := exec.Command("ps", "-A", "-ww", "-o", "pid=,ppid=,rss=,args=").Output()
		if err != nil {
			return
		}
		rss, daemon := map[string]int64{}, ""
		for _, line := range strings.Split(string(out), "\n") {
			f := strings.Fields(line)
			if len(f) < 4 {
				continue
			}
			kb, _ := strconv.ParseInt(f[2], 10, 64)
			if strings.Contains(line, "--data-dir "+state+" serve") {
				daemon = f[0]
				rss[daemon] += kb
			} else {
				rss[f[1]] += kb
			}
		}
		mu.Lock()
		defer mu.Unlock()
		most = max(most, rss[daemon])
	}
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			sample()
			select {
			case <-tick.C:
			case <-stop:
				return
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-stopped })
	return func() int64 {
		sample()
		mu.Lock()
		defer mu.Unlock()
		was := most
		most = 0
		return was
	}
}
