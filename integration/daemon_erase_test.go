package integration_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
)

const (
	// erasedWord is in everything the erased Work holds, and keptWord in
	// everything the other Work does.
	erasedWord = "zanzibarword"
	keptWord   = "timbuktuword"
)

// eraseDrill is one daemon whose issues go to a chat-completions agent that
// can ask a person, on SQLite, or PostgreSQL when schemas names where its
// database (and its archive) are.
type eraseDrill struct {
	*drill
	fake *githubtest.Server
	chat *chatEndpoint
	// found is where any of words is in what the daemon keeps, and restoreInto
	// how a backup is restored beside it: the flags that say where, and found
	// for there.
	found       func(words ...string) []string
	restoreInto func(state string) (flags []string, found func(words ...string) []string)
}

// written are the forms a word can be stored in: itself, in hex as PostgreSQL
// prints bytes, and in base64 at each of its three alignments.
func written(word string) [][]byte {
	out := [][]byte{[]byte(word), []byte(hex.EncodeToString([]byte(word)))}
	for pad := range 3 {
		s := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("\x00", pad) + word))
		// Without the characters its neighbours change.
		out = append(out, []byte(s[(pad*8+5)/6:len(s)-4]))
	}
	return out
}

// filesHolding lists the files under dir whose bytes have one of the words.
func filesHolding(t *testing.T, dir string, words ...string) (found []string) {
	t.Helper()
	if err := filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil // The daemon removes files of its own as it runs.
		}
		if err != nil || !e.Type().IsRegular() && !e.IsDir() {
			return err
		}
		for _, word := range words {
			if strings.Contains(path, word) {
				found = append(found, path+" (its name)")
			}
		}
		if e.IsDir() {
			return nil
		}
		b, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, word := range words {
			for _, form := range written(word) {
				if at := bytes.Index(b, form); at >= 0 {
					rel, _ := filepath.Rel(dir, path)
					found = append(found, fmt.Sprintf("%s (%s): %q", rel, word, b[max(at-300, 0):min(at+100, len(b))]))
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return found
}

// rowsHolding lists the tables of a PostgreSQL schema with a row that has one
// of the words, with that row's start.
func rowsHolding(t *testing.T, dsn, schema string, words ...string) (found []string) {
	t.Helper()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	names, err := db.Query(`SELECT table_name FROM information_schema.tables WHERE table_schema=$1`, schema)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for names.Next() {
		var name string
		if err = names.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	if err = errors.Join(names.Err(), names.Close()); err != nil || len(tables) == 0 {
		t.Fatalf("schema %s has tables %v: %v", schema, tables, err)
	}
	for _, table := range tables {
		rows, err := db.Query(`SELECT row_to_json(r)::text FROM "` + schema + `"."` + table + `" r`)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var row string
			if err = rows.Scan(&row); err != nil {
				t.Fatal(err)
			}
			for _, word := range words {
				if slices.ContainsFunc(written(word), func(form []byte) bool { return strings.Contains(row, string(form)) }) {
					found = append(found, fmt.Sprintf("%s.%s (%s): %.300s", schema, table, word, row))
				}
			}
		}
		if err = errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatal(err)
		}
	}
	return found
}

func eraseConfig(github, chat string, archive bool) []byte {
	settings := map[string]any{"reconcile_seconds": 1, "retry_delays_seconds": []int{1}, "kept_finished_days": 3650}
	if archive {
		settings["archive_finished_days"], settings["archive_unmatched_days"] = 30, 30
	}
	ops := []string{"read_context", "declare_outcome", "human.ask"}
	cfg, _ := json.Marshal(map[string]any{
		"version": 1, "settings": settings,
		"connections": []any{map[string]any{"id": "github", "type": "github", "config": map[string]any{"api_url": github},
			"secret_refs": map[string]any{"token": "env:OC_TEST_GITHUB_TOKEN"}}},
		"scopes": []any{map[string]any{
			"id": "eng", "name": "Engineering",
			"authorization": map[string]any{"connections": []string{"github"}, "operations": ops, "read_scopes": []any{}},
			"bindings": []any{map[string]any{"name": "agent", "executor": "chat-completions", "requires": map[string]any{"toolbelt": "sdk", "inject": true, "resume": true}, "operations": ops, "secret_names": []any{},
				"config": map[string]any{"base_url": chat + "/v1", "model": "fake-model"}}},
			"routes": []any{map[string]any{"name": "issues", "handler": "github", "binding": "agent", "active_policy": "queue", "config": map[string]any{}}},
			"extensions": []any{
				map[string]any{"name": "widgets", "type": "github", "connection": "github", "secret_names": []any{},
					"config": map[string]any{"namespace": "github/github.com/octo/widgets", "scope": "eng", "repo": "octo/widgets"}},
				map[string]any{"name": "decisions", "type": "human", "secret_names": []any{}, "config": map[string]any{}},
			},
			"secret_refs": map[string]any{},
		}},
	})
	return cfg
}

func newEraseDrill(t *testing.T, postgres, archive bool) *eraseDrill {
	t.Helper()
	ask, _ := json.Marshal(map[string]any{"question": "Private: may I use " + erasedWord + "?", "options": []string{erasedWord + " yes", "no"}})
	done := func(word string) string {
		in, _ := json.Marshal(map[string]any{"kind": "completed", "summary": "Done with " + word, "data": map[string]any{"status": "done", "said": word}})
		return string(in)
	}
	call := func(id, name, args string) string {
		in, _ := json.Marshal(map[string]any{"id": id, "type": "function", "function": map[string]any{"name": name, "arguments": args}})
		return toolCalls(string(in))
	}
	d := &eraseDrill{
		fake: githubtest.New("octo/widgets", "tok"),
		chat: newChatEndpoint(t, call("c1", "human_ask", string(ask)), call("c2", "declare_outcome", done(erasedWord)), call("c3", "declare_outcome", done(keptWord))),
	}
	t.Cleanup(d.fake.Close)
	t.Setenv("OC_TEST_GITHUB_TOKEN", "tok")
	d.drill = newDrill(t)
	pkg, _ := hostPackage(t, t.TempDir(), "chat-completions")
	if out, err := exec.Command(daemonBinary(t), "--data-dir", d.state, "extension", "install", pkg, "--config", d.config).CombinedOutput(); err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	if err := os.WriteFile(d.config, eraseConfig(d.fake.URL, d.chat.URL, archive), 0o600); err != nil {
		t.Fatal(err)
	}
	// A backup from before is out of an erasure's reach, so none is taken by
	// itself here.
	d.extra = []string{"--retention-interval", "100ms", "--backup-interval", "0"}
	d.found = func(words ...string) []string { return filesHolding(t, d.state, words...) }
	d.restoreInto = func(state string) ([]string, func(...string) []string) {
		return nil, func(words ...string) []string { return filesHolding(t, state, words...) }
	}
	if postgres {
		dsn := pgDSN(t)
		schema, archived := pgSchema(t, dsn), pgSchema(t, dsn)
		choice, _ := json.Marshal(map[string]any{"backend": "postgres", "location": pgLocation(dsn, dsn.Host, schema, "drill-erase"),
			"archive": map[string]any{"backend": "postgres", "location": pgLocation(dsn, dsn.Host, archived, "drill-erase-archive")}})
		if err := errors.Join(os.MkdirAll(d.state, 0o700), os.WriteFile(filepath.Join(d.state, "storage.json"), choice, 0o600)); err != nil {
			t.Fatal(err)
		}
		d.found = func(words ...string) []string {
			return slices.Concat(filesHolding(t, d.state, words...), rowsHolding(t, dsn.String(), schema, words...), rowsHolding(t, dsn.String(), archived, words...))
		}
		d.restoreInto = func(state string) ([]string, func(...string) []string) {
			schemas := []string{pgSchema(t, dsn)}
			flags := []string{"--database-location", pgLocation(dsn, dsn.Host, schemas[0], "drill-restored")}
			if archive {
				schemas = append(schemas, pgSchema(t, dsn))
				flags = append(flags, "--archive", "postgres", "--archive-location", pgLocation(dsn, dsn.Host, schemas[1], "drill-restored-archive"))
			}
			return flags, func(words ...string) []string {
				held := filesHolding(t, state, words...)
				for _, schema := range schemas {
					held = append(held, rowsHolding(t, dsn.String(), schema, words...)...)
				}
				return held
			}
		}
	}
	return d
}

// listed is a Work as the API lists it: what erasing leaves as it was.
type listed struct {
	work   client.Work
	events []client.Event
	runs   []client.Run
	// spent is its line, and its runs', in the lists of what cost the most.
	spent     []client.UsageWork
	runsSpent []client.UsageRun
}

func (d *eraseDrill) listed(id string) listed {
	d.t.Helper()
	ctx := context.Background()
	w, err := d.c.Work(ctx, id)
	events, eventsErr := d.c.Events(ctx, url.Values{"work_id": {id}, "limit": {"200"}})
	runs, runsErr := d.c.Runs(ctx, url.Values{"work_id": {id}})
	now := time.Now().UTC()
	spent, spentErr := d.c.UsageTop(ctx, now.AddDate(0, 0, -1).Format(time.DateOnly), now.AddDate(0, 0, 1).Format(time.DateOnly), 100)
	if err = errors.Join(err, eventsErr, runsErr, spentErr); err != nil {
		d.t.Fatal(err)
	}
	return listed{w, events.Items, runs.Items,
		slices.DeleteFunc(spent.Work, func(u client.UsageWork) bool { return u.WorkID != id }),
		slices.DeleteFunc(spent.Runs, func(u client.UsageRun) bool { return u.WorkID != id })}
}

// places is l without its words, and without what erasing adds: one line for
// each record that must read the same before and after.
func (l listed) places(t *testing.T) string {
	t.Helper()
	var out strings.Builder
	line := func(v ...any) { fmt.Fprintln(&out, v...) }
	line("work", l.work.ID, l.work.Kind, l.work.ScopeID, l.work.State, l.work.CorrelationKeys, l.work.CreatedAt, l.work.UpdatedAt)
	for _, e := range l.events {
		line("event", e.ID, e.Sequence, e.Type, e.Source, e.DeliveryID, e.OccurredAt, e.ReceivedAt, e.CausationID, e.WorkID, e.ExecutionID, e.RoutedWorkID, e.Disposition)
	}
	for _, r := range l.runs {
		usage, _ := json.Marshal(r.Usage)
		line("run", r.ID, r.Attempt, r.State, r.TriggerID, r.Executor, r.StartedAt, r.FinishedAt, r.DurationMS, r.Outcome.Kind, string(usage))
	}
	for _, u := range l.spent {
		line("spent", u.Kind, u.State, u.Runs, fmt.Sprint(u.Uses))
	}
	for _, u := range l.runsSpent {
		line("run spent", u.RunID, u.Attempt, u.State, fmt.Sprint(u.Uses))
	}
	return out.String()
}

func (d *eraseDrill) issue(n int) client.Work {
	page, err := d.c.Works(context.Background(), url.Values{"scope_id": {"eng"}, "key": {"issue/" + strconv.Itoa(n)}})
	if err != nil || len(page.Items) != 1 {
		return client.Work{}
	}
	return page.Items[0]
}

func refusedAs(err error, code string) (*client.Error, bool) {
	var api *client.Error
	return api, errors.As(err, &api) && api.Code == code
}

// TestDaemonErasesWork runs the real daemon and erases Work whose issue, title,
// question, answer, summary, artifacts and saved conversation all have a known
// word, with and without the event archive.
func TestDaemonErasesWork(t *testing.T) {
	if testing.Short() {
		t.Skip("process kill drills")
	}
	for name, archive := range map[string]bool{"live": false, "archived": true} {
		t.Run(name, func(t *testing.T) { drillErase(t, newEraseDrill(t, false, archive), archive) })
	}
}

// The same on a real PostgreSQL server (make test-postgres).
func TestPostgresErasesWork(t *testing.T) {
	for name, archive := range map[string]bool{"live": false, "archived": true} {
		t.Run(name, func(t *testing.T) { drillErase(t, newEraseDrill(t, true, archive), archive) })
	}
}

func drillErase(t *testing.T, d *eraseDrill, archive bool) {
	ctx := context.Background()
	d.start("")
	n := d.fake.OpenIssue("Rotate "+erasedWord, "The password is "+erasedWord+".", githubtest.User{Login: erasedWord + "-alice", Type: "User"}, "bug")
	d.until("the agent waiting on its question", 60*time.Second, func() bool { return d.issue(n).State == "waiting" })
	id := d.issue(n).ID

	// It hasn't ended, so nothing changes, and the refusal gives the command.
	before := d.listed(id).places(t)
	_, err := d.c.EraseWork(ctx, id, false)
	if api, ok := refusedAs(err, "work_not_ended"); !ok || !strings.Contains(api.Message, "open-conduit work cancel "+id) {
		t.Fatalf("erasing Work that hasn't ended: %v", err)
	}
	if after := d.listed(id).places(t); after != before {
		t.Fatalf("a refusal changed the Work from\n%s\nto\n%s", before, after)
	}
	d.until("the question answered", 30*time.Second, func() bool {
		_, err = d.c.InvokeAction(ctx, client.ActionTarget{WorkID: id}, "decisions", "answer", erasedWord+" yes", "answer")
		return err == nil
	})
	d.until("the agent's Work completed", 60*time.Second, func() bool { return d.issue(n).State == "completed" })
	other := d.fake.OpenIssue("Keep "+keptWord, "It says "+keptWord+".", githubtest.User{Login: "bob", Type: "User"}, "bug")
	d.until("the other Work completed", 60*time.Second, func() bool { return d.issue(other).State == "completed" })
	otherID := d.issue(other).ID
	d.settle()

	if archive {
		d.kill()
		d.environ = []string{"OPEN_CONDUIT_CLOCK_SKEW=" + (40 * 24 * time.Hour).String()}
		d.start("")
		d.until("Events archived", 60*time.Second, func() bool { return archivedCount(t, d.drill) > 5 })
		d.settle()
	}
	was, others := d.listed(id), d.listed(otherID)
	before = was.places(t)
	if held := d.found(erasedWord); len(held) == 0 || was.work.Display == nil || !strings.Contains(was.work.Display.Title, erasedWord) {
		t.Fatalf("the word was never stored: %v %+v", held, was.work)
	}

	// Only an admin may.
	token, err := d.c.AddOperator(ctx, "olive", "operate")
	if err != nil {
		t.Fatal(err)
	}
	olive, err := client.New("unix://"+filepath.Join(d.state, "management.sock"), token.Token)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = olive.EraseWork(ctx, id, false); err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("an operator without admin: %v", err)
	}
	if after := d.listed(id); after.places(t) != before || after.work.Erased != nil {
		t.Fatalf("a refusal changed the Work: %+v", after.work)
	}

	// The daemon is killed partway through, and finishes after the restart.
	d.kill()
	d.start("kv:after:core.retention")
	_, err = d.c.EraseWork(ctx, id, false)
	d.killed()
	if err == nil {
		t.Fatal("the request was answered by a daemon that was killed")
	}
	d.start("")
	var now client.Work
	d.until("the erasure done after the restart", 60*time.Second, func() bool {
		now, err = d.c.Work(ctx, id)
		return err == nil && now.Erasure != nil && now.Erasure.State == client.ErasureDone
	})
	if now.Display != nil || now.Context != nil || now.Erased == nil || now.Erased.By != "operator:local" {
		t.Fatalf("the erased Work: %+v", now)
	}
	if held := d.found(erasedWord); len(held) > 0 {
		t.Fatalf("the word is still in:\n%s", strings.Join(held, "\n"))
	}
	after := d.listed(id)
	if got := after.places(t); got != before {
		t.Fatalf("the Work was listed as\n%s\nand is now\n%s", before, got)
	}
	for _, e := range after.events {
		if e.Erased == nil {
			t.Errorf("%s isn't marked as erased", e.Type)
		}
	}
	for _, r := range after.runs {
		if r.Erased == nil || r.Outcome.Summary != "" {
			t.Errorf("run %s isn't erased: %+v", r.ID, r.Outcome)
		}
	}
	if len(after.spent) != 1 || after.spent[0].Erased == nil || len(after.runsSpent) == 0 || after.runsSpent[0].Erased == nil {
		t.Errorf("what the Work cost isn't marked as erased: %+v %+v", after.spent, after.runsSpent)
	}
	sameJSON(t, "the other Work", others, d.listed(otherID))

	// Reading the same issue again brings nothing back, and asking again is no
	// error.
	d.settle()
	d.kill()
	d.start("")
	d.until("the issues read again", 30*time.Second, func() bool {
		r, err := d.c.Doctor(ctx, false)
		return err == nil && strings.Contains(strings.Join(check(r, "reconcile_lag").Items, " "), ": reconciled")
	})
	again, err := d.c.EraseWork(ctx, id, false)
	if err != nil || again.State != client.ErasureDone || again.By != now.Erased.By || again.At != now.Erased.At {
		t.Fatalf("erasing twice: %+v %v", again, err)
	}
	if len(again.NotAsked) > 0 {
		t.Fatalf("bundled extensions that don't erase what they keep: %v", again.NotAsked)
	}
	d.settle()
	if held := d.found(erasedWord); len(held) > 0 {
		t.Fatalf("reading the issue again brought the word back in:\n%s", strings.Join(held, "\n"))
	}
	if got := d.listed(id).places(t); got != before {
		t.Fatalf("reading the issue again changed the Work from\n%s\nto\n%s", before, got)
	}
	if held := d.found(keptWord); len(held) == 0 {
		t.Fatal("the other Work's word is gone")
	}

	// The ledger says who and which, and its chain holds.
	page, err := d.c.Audit(ctx, 0, 500)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = domain.VerifyAuditChain(0, "", page.Records); err != nil {
		t.Fatalf("the ledger doesn't chain: %v", err)
	}
	asked := 0
	for _, r := range page.Records {
		if r.Action == "POST /v1/work/{id}/erase" && r.Target == "work/"+id && r.Outcome == "ok" {
			asked++
			if r.Actor != "operator:local" {
				t.Fatalf("the ledger: %+v", r)
			}
		}
	}
	if asked != 2 {
		t.Fatalf("the ledger has %d records of the two requests: %+v", asked, page.Records)
	}
	cli := func(args ...string) string {
		t.Helper()
		out, err := exec.Command(daemonBinary(t), append([]string{"--data-dir", d.state}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	if out := cli("work", "list", "--scope", "eng"); !strings.Contains(out, "Erased by local on ") || !strings.Contains(out, keptWord) {
		t.Fatalf("work list:\n%s", out)
	}

	// A backup taken now doesn't have it either.
	d.kill()
	bundle, restored := filepath.Join(d.root, "bundle"), filepath.Join(d.root, "restored")
	cli("backup", "create", bundle, "--unsigned")
	to, found := d.restoreInto(restored)
	cli(append([]string{"backup", "restore", bundle, "--to", restored, "--accept-unsigned", "--config", d.config, "--start-config", d.config}, to...)...)
	if held := append(filesHolding(t, bundle, erasedWord), found(erasedWord)...); len(held) > 0 {
		t.Fatalf("the backup has the word in:\n%s", strings.Join(held, "\n"))
	}
	if held := found(keptWord); len(held) == 0 {
		t.Fatal("the backup is missing the other Work's word")
	}
}

func sameJSON(t *testing.T, what string, want, got listed) {
	t.Helper()
	for _, part := range [][2]any{{want.work, got.work}, {want.events, got.events}, {want.runs, got.runs}, {want.spent, got.spent}, {want.runsSpent, got.runsSpent}} {
		a, _ := json.Marshal(part[0])
		b, _ := json.Marshal(part[1])
		if !bytes.Equal(a, b) {
			t.Fatalf("%s changed from\n%s\nto\n%s", what, a, b)
		}
	}
}
