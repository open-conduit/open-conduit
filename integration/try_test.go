package integration_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensiontest"
	"github.com/open-conduit/open-conduit/extensiontest/devscope"
)

// TestTry runs `open-conduit try` as someone who has only installed it and
// Claude Code would, with a scripted agent as the claude on PATH. The agent
// does the task in the folder named, waits and carries on once a message
// comes, and the command prints each turn, the wait between and the agent's
// answer, which is on the task's page too. The Work is what Start Work makes. Everything the command makes is in one directory,
// gone with every process when it is interrupted, and the config, state and
// socket the person already has are left as they were.
func TestTry(t *testing.T) {
	bin := daemonBinary(t)
	dir := t.TempDir()
	home, folder, login := filepath.Join(dir, "home"), filepath.Join(dir, "bees"), filepath.Join(dir, "login")
	for path, text := range map[string]string{
		filepath.Join(home, ".config", "open-conduit", "config.json"):  `{"version": 1, "mine": true}`,
		filepath.Join(home, ".local", "state", "open-conduit", "mine"): "mine",
		filepath.Join(folder, "README.md"):                             "Notes about bees.\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	before := treeOf(t, home, folder)
	claude, err := extensiontest.FakeClaude(filepath.Join(dir, "agent"),
		extensiontest.Turn{Calls: []extensiontest.Call{{Operation: "wait", RequestID: "wait",
			Input: map[string]any{"match": map[string]any{"types": []string{extension.TypeOperatorMessage}}, "description": "word from the keeper"}}}, State: "building"},
		extensiontest.Turn{State: "finished", Summary: "counted the bees", Result: "Two **bees**.\n\nBoth asleep."})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "try", "Count the bees", "--dir", folder)
	cmd.Dir = dir
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "XDG_") || strings.HasPrefix(kv, "OPEN_CONDUIT_") }),
		"HOME="+home, "PATH="+filepath.Dir(claude.Path)+":"+os.Getenv("PATH"), "CLAUDE_CONFIG_DIR="+login,
		"OPEN_CONDUIT_SOCKET="+filepath.Join(home, "theirs.sock"))
	out := startReading(t, cmd)

	asked := out.await("may do")
	if !strings.Contains(asked, "anything you can") {
		t.Errorf("what the agent may do: %q", asked)
	}
	root := regexp.MustCompile(`/\S*oc-try-\d+`).FindString(out.await("its own"))
	state := filepath.Join(root, "state")
	out.await("Press Enter to start")
	if got := out.await("in a new terminal"); !strings.Contains(got, "--data-dir "+state) || !strings.HasSuffix(got, " tui") {
		t.Errorf("where to watch: %q", got)
	}
	out.await("Turn 1, started by the event core.work.created")
	out.await("Count the bees")
	if got := out.await("the Work waits"); !strings.HasSuffix(got, ": word from the keeper") {
		t.Errorf("the wait: %q", got)
	}

	c := devClient(t, state)
	ctx := context.Background()
	works, err := c.Works(ctx, url.Values{})
	if err != nil || len(works.Items) != 1 {
		t.Fatalf("the Work: %+v %v", works, err)
	}
	work := works.Items[0]
	if work.Kind != extension.KindOperatorTask || work.Context == nil || work.Context.Schema != extension.SchemaOperatorTask || string(work.Context.Data) != `{"title":"Count the bees"}` {
		t.Errorf("the Work isn't what Start Work makes: %+v %+v", work, work.Context)
	}
	data, _ := json.Marshal(extension.OperatorMessage{Text: "Go on."})
	if _, err := c.SubmitEvent(ctx, client.EventRequest{ScopeID: work.ScopeID, WorkID: work.ID, Type: extension.TypeOperatorMessage, DeliveryID: "go-on",
		Data: &client.Payload{Schema: extension.SchemaOperatorMessage, Data: data}}, "go-on"); err != nil {
		t.Fatal(err)
	}
	out.await("Turn 2, started by the event " + extension.TypeOperatorMessage)
	if got := out.await("Done after"); !strings.HasSuffix(got, "counted the bees") {
		t.Errorf("the end: %q", got)
	}
	// The answer itself follows, here and on the task's page (#1766).
	out.await("Two **bees**.")
	out.await("Both asleep.")
	page := out.await("/work?id=")
	if !strings.HasSuffix(page, url.QueryEscape(work.ID)) {
		t.Errorf("the task's page: %q, want one for %s", page, work.ID)
	}
	out.await("Ctrl-C stops the daemon and removes " + root)
	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar, Timeout: 10 * time.Second}
	signIn := regexp.MustCompile(`http://127\.0\.0\.1:\d+/login\?\S+`).FindString(strings.Join(out.seen, "\n"))
	if resp, err := browser.Get(signIn); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("sign in at %q: %v %v", signIn, resp, err)
	}
	origin, _, _ := strings.Cut(signIn, "/login?")
	resp, err := browser.Get(origin + "/work?id=" + url.QueryEscape(work.ID) + "&format=json")
	if err != nil {
		t.Fatal(err)
	}
	var shown struct {
		Work struct {
			Came struct{ Summary, Body string }
		}
	}
	err = json.NewDecoder(resp.Body).Decode(&shown)
	resp.Body.Close()
	if came := shown.Work.Came; err != nil || came.Summary != "counted the bees" || !strings.Contains(came.Body, "Two <strong>bees</strong>.") || !strings.Contains(came.Body, "Both asleep.") {
		t.Errorf("what came of it on the task's page: %+v %v", came, err)
	}

	// The agent ran in the folder, with the login the person keeps elsewhere.
	real, err := filepath.EvalSymlinks(folder)
	if err != nil {
		t.Fatal(err)
	}
	kept, _ := filepath.Glob(filepath.Join(login, "projects", "*"))
	if want := regexp.MustCompile(`[^A-Za-z0-9]`).ReplaceAllString(real, "-"); len(kept) != 1 || filepath.Base(kept[0]) != want {
		t.Errorf("the agent's sessions are in %v, want one for %s", kept, want)
	}

	started := devscope.Descendants(cmd.Process.Pid)
	if len(started) == 0 {
		t.Fatal("try runs no daemon")
	}
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	out.await("Stopped the daemon and removed " + root)
	if code := out.exit(); code != 0 {
		t.Errorf("try exited %d", code)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Errorf("try left %s: %v", root, err)
	}
	waitFor(t, "every process try started to exit", func() bool { return len(devscope.Alive(started)) == 0 })
	if after := treeOf(t, home, folder); !slices.Equal(before, after) {
		t.Errorf("what the person had was touched:\n%s\nwas\n%s", strings.Join(after, "\n"), strings.Join(before, "\n"))
	}
}

// treeOf is every file under dirs, with its size and when it was last written.
func treeOf(t *testing.T, dirs ...string) []string {
	t.Helper()
	var out []string
	for _, dir := range dirs {
		if err := filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			fi, err := os.Lstat(path)
			if err == nil {
				out = append(out, fmt.Sprint(path, " ", fi.Size(), " ", fi.ModTime()))
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// reading is a running command whose output a test waits on, line by line.
type reading struct {
	t      *testing.T
	cmd    *exec.Cmd
	lines  chan string
	seen   []string
	stderr strings.Builder
	exited chan struct{}
}

// startReading starts cmd, and kills it if it outlives the test.
func startReading(t *testing.T, cmd *exec.Cmd) *reading {
	t.Helper()
	r := &reading{t: t, cmd: cmd, lines: make(chan string, 1000), exited: make(chan struct{})}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = &r.stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		s := bufio.NewScanner(stdout)
		for s.Scan() {
			r.lines <- s.Text()
		}
		close(r.lines)
		_ = cmd.Wait()
		close(r.exited)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-r.exited
	})
	return r
}

// await reads on until a line contains want, and returns that line.
func (r *reading) await(want string) string {
	r.t.Helper()
	timeout := time.After(time.Minute)
	for {
		select {
		case l, ok := <-r.lines:
			if !ok {
				<-r.exited
				r.t.Fatalf("the command ended before it printed %q:\n%s\n%s", want, strings.Join(r.seen, "\n"), r.stderr.String())
			}
			r.seen = append(r.seen, l)
			if strings.Contains(l, want) {
				return l
			}
		case <-timeout:
			r.t.Fatalf("the command never printed %q:\n%s", want, strings.Join(r.seen, "\n"))
		}
	}
}

// exit is the command's exit code, once it has ended.
func (r *reading) exit() int {
	r.t.Helper()
	select {
	case <-r.exited:
	case <-time.After(time.Minute):
		r.t.Fatal("the command did not exit")
	}
	return r.cmd.ProcessState.ExitCode()
}
