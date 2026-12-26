package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/cli/runview"
)

// Trial is a setup that needs no service (extension.SetupInfo.Trial).
type Trial struct {
	Setup extension.Setup
	// Names are what --with takes for it: its type, and the names its
	// package's executors go by.
	Names []string
	// Package is the directory of the package that offers it, when it is an
	// installed one: a daemon elsewhere has only the bundled ones.
	Package string
}

// ThrowawayRequest is a daemon to run only as long as a command does, with
// everything it keeps in Root, which the command makes and removes.
type ThrowawayRequest struct {
	Root   string
	Config []byte
	// Packages are the directories of installed packages it needs.
	Packages []string
	// WebAddr is where the web view listens (a free local port when empty).
	WebAddr string
	// ServeArgs are further arguments for serve.
	ServeArgs []string
}

// ThrowawayDaemon is the daemon while it runs.
type ThrowawayDaemon struct {
	Client   *client.Client
	StateDir string
	// SignInURLs are the web view's, by name and then by address, with what
	// to know about the second.
	SignInURLs     []string
	AddressWarning string
	// WorkPath is the path of a Work's page on the view.
	WorkPath func(id string) string
}

// ShortTempDir makes a private directory for a throwaway daemon. Unix socket
// paths are short (104 bytes on macOS), and the state directory holds the
// management socket and each run's toolbelt socket, so it is under /tmp rather
// than TMPDIR.
func ShortTempDir(prefix string) (string, error) {
	base := ""
	if fi, err := os.Stat("/tmp"); err == nil && fi.IsDir() {
		base = "/tmp"
	}
	return os.MkdirTemp(base, prefix)
}

// tryHelp is try's usage.
const tryHelp = `Usage: open-conduit try [TASK] [--dir DIR] [--with AGENT] [--web-addr 127.0.0.1:PORT]

Watch a coding agent do one small task before you connect anything. You need the agent's CLI
(Claude Code, Codex or Antigravity), installed and signed in, and nothing else.

It says what the agent may do and asks before it starts. Then it runs a daemon with a config and
state of its own in a temporary directory, gives the agent the task, prints what the agent does, and
says where to watch in a browser or the terminal UI. What you have already set up is left as it is.
Ctrl-C stops everything and removes the directory.

  TASK                   what to ask for, in quotes (default: a task that shows an agent work, wait
                         and carry on)
  --dir DIR              the folder the agent works in, which is yours and stays (default: an empty
                         one in the temporary directory, removed with it)
  --with AGENT           the agent to use, such as claude, codex or agy (default: the first whose
                         CLI is installed)
  --web-addr ADDR        where the web view listens (default: a free port on 127.0.0.1)
`

// The task given when none is: in an empty folder, one that shows a Work
// outlive its agent's process, and in the operator's own, one that changes
// nothing.
var (
	tryTask = extension.OperatorTask{Title: "Say hello, wait, then say how long you waited",
		Body: "Write hello.md in this folder, with one line that greets the reader. Then call Open Conduit's wait tool for the event type " + extension.TypeOperatorMessage + ", with timeout_seconds 15, and end your turn. Your process ends there, and Open Conduit starts you again when a message comes or the time is up. When it does, add a line to hello.md that says how long you waited and why it ended, and finish."}
	tryFolderTask = extension.OperatorTask{Title: "Say what this folder is for",
		Body: "Look around this folder, then say in three sentences at most what it holds and what it is for. Change nothing."}
)

// TryInterval is how often try asks for the agent's new output.
var TryInterval = 500 * time.Millisecond

// tryMisses is how many times in a row the daemon may fail to answer.
const tryMisses = 20

// taskTitle is the most of a task's first line used as its title.
const taskTitle = 80

// taskPayload is the task of a title, some text or both, as the web view's
// Start Work form sends it.
func taskPayload(title, text string) (*client.Payload, error) {
	task := extension.OperatorTask{Title: strings.TrimSpace(title), Body: strings.TrimSpace(text)}
	if task == (extension.OperatorTask{}) {
		return nil, errors.New("--title and --text are empty: say what the Work is for")
	}
	data, err := json.Marshal(task)
	return &client.Payload{Schema: extension.SchemaOperatorTask, Data: data}, err
}

// askedTask is the task a person typed as one argument: its first line is the
// title, and what the title leaves out is in the text.
func askedTask(text string) extension.OperatorTask {
	text = strings.TrimSpace(text)
	title := extension.Clip(text, taskTitle)
	if title == text {
		return extension.OperatorTask{Title: title}
	}
	return extension.OperatorTask{Title: title, Body: text}
}

// try is `open-conduit try`: one task for one agent, on a throwaway daemon.
func (o *operator) try(args []string) int {
	f := newFlags("try", "dir", "with", "web-addr")
	pos, err := f.parse(args)
	if err != nil || len(pos) > 1 {
		return usageError(o.errOut, `expected try ["TASK"] [--dir DIR] [--with AGENT] [--web-addr ADDR], with the task in quotes`)
	}
	x := o.env.Extensions
	if x == nil || x.Throwaway == nil || x.Trials == nil {
		fmt.Fprintln(o.errOut, "open-conduit: try is not available in this binary")
		return 1
	}
	dir := ""
	if f.get("dir") != "" {
		dir = filepath.Clean(o.abs(f.get("dir")))
		if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
			return usageError(o.errOut, "--dir must be a folder that exists: "+dir+" isn't one")
		}
	}
	task := tryTask
	if dir != "" {
		task = tryFolderTask
	}
	if len(pos) == 1 {
		if task = askedTask(pos[0]); task == (extension.OperatorTask{}) {
			return usageError(o.errOut, "the task is empty; leave it out for a small one")
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	root, err := ShortTempDir("oc-try-")
	if err != nil {
		return o.emit(nil, err)
	}
	t := &trial{o: o, root: root, task: task, webAddr: f.get("web-addr")}
	if t.dir = dir; dir == "" {
		t.dir = filepath.Join(root, "folder")
		err = os.Mkdir(t.dir, 0o700)
	}
	if err == nil {
		err = t.run(ctx, f.get("with"))
	}
	if rerr := os.RemoveAll(root); rerr != nil {
		fmt.Fprintf(o.errOut, "open-conduit: %s could not all be removed: %s\n", root, rerr)
	} else if t.started {
		fmt.Fprintf(o.out, "Stopped the daemon and removed %s\n", root)
	}
	switch {
	case errors.Is(err, errNotStarted):
		fmt.Fprintln(o.out, "Nothing was started.")
		return 1
	case err != nil:
		fmt.Fprintf(o.errOut, "open-conduit: try: %s\n", err)
		return 1
	case t.failed:
		return 1
	}
	return 0
}

// errNotStarted is the answer of someone who chose not to start.
var errNotStarted = errors.New("not started")

// trial is one `open-conduit try`.
type trial struct {
	o             *operator
	root, dir     string
	task          extension.OperatorTask
	webAddr       string
	scope, agent  string
	config        []byte
	pkg           string
	summary       []string
	started       bool
	failed        bool
	commandPrefix string
}

func (t *trial) run(ctx context.Context, with string) error {
	if err := t.choose(ctx, with); err != nil {
		return err
	}
	out := t.o.out
	fmt.Fprint(out, "One agent will do one task, on a daemon of its own. Nothing you have set up is touched.\n\n")
	for _, line := range t.summary {
		fmt.Fprintf(out, "  %s\n", line)
	}
	fmt.Fprintf(out, "  its own    %s holds the daemon's config and state, and is removed when you stop\n", t.root)
	fmt.Fprint(out, wrapHelp("  task       ", "             ", strings.TrimSpace(t.task.Title+".\n"+t.task.Body), helpWidth))
	if err := t.confirm(ctx); err != nil {
		return err
	}
	t.started = true
	req := ThrowawayRequest{Root: t.root, Config: t.config, WebAddr: t.webAddr,
		// It is a trial on this machine: it reports nothing, installs
		// nothing and has nothing worth a backup.
		ServeArgs: []string{"--no-telemetry", "--no-updates", "--backup-interval", "0"}}
	if t.pkg != "" {
		req.Packages = []string{t.pkg}
	}
	err := t.o.env.Extensions.Throwaway(ctx, req, t.watch)
	if ctx.Err() != nil {
		// Ctrl-C is how it ends.
		return nil
	}
	return err
}

// choose picks the agent: the one named, else the first whose checks that need
// no daemon find nothing wrong, such as a CLI that isn't installed. What is
// wrong is each package's to say.
func (t *trial) choose(ctx context.Context, with string) error {
	state := filepath.Join(t.root, "state")
	configPath := t.o.configPath("")
	var agents []Trial
	var names []string
	for _, tr := range t.o.env.Extensions.Trials(configPath, state) {
		names = append(names, strings.Join(tr.Names, " or "))
		if with == "" || slices.Contains(tr.Names, with) {
			agents = append(agents, tr)
		}
	}
	if len(names) == 0 {
		return errors.New("no package here offers an agent to try")
	}
	if len(agents) == 0 {
		return fmt.Errorf("no agent %q to try: --with takes %s", with, strings.Join(names, ", "))
	}
	// The setup sees the trial's state directory, never the operator's.
	own := *t.o
	own.dataDir = state
	var wrong []string
	for _, tr := range agents {
		host := &setupHost{o: &own, configPath: filepath.Join(t.root, "config.json")}
		result, err := tr.Setup.Setup(ctx, host, []string{"--dir", t.dir})
		if err == nil {
			t.config, err = MergeSetup(nil, result, false)
		}
		if err == nil {
			t.scope, t.agent, err = firstBinding(result.Scope)
		}
		kind := tr.Setup.SetupInfo().Type
		if err != nil {
			wrong = append(wrong, kind+": "+strings.TrimPrefix(err.Error(), extension.ErrSetupUsage.Error()+": "))
			continue
		}
		faults := t.faults(ctx, configPath)
		if len(faults) == 0 {
			t.summary, t.pkg = result.Summary, tr.Package
			return nil
		}
		for _, f := range faults {
			wrong = append(wrong, kind+": "+f)
		}
	}
	return errors.New("no agent is ready to try:\n  " + strings.Join(wrong, "\n  "))
}

// faults are what the checks that need no daemon find wrong with the config.
func (t *trial) faults(ctx context.Context, configPath string) []string {
	if t.o.env.OfflineChecks == nil {
		return nil
	}
	var out []string
	for _, c := range t.o.env.OfflineChecks(ctx, configPath, t.config) {
		if c.Status != "fail" {
			continue
		}
		if len(c.Items) > 0 {
			out = append(out, c.Items...)
		} else {
			out = append(out, c.Name+" "+c.Code+" "+c.Detail)
		}
	}
	return out
}

// firstBinding is the scope's ID and its first binding's name.
func firstBinding(scope json.RawMessage) (id, binding string, err error) {
	var s struct {
		ID       string `json:"id"`
		Bindings []struct {
			Name string `json:"name"`
		} `json:"bindings"`
	}
	if err := json.Unmarshal(scope, &s); err != nil || s.ID == "" || len(s.Bindings) == 0 {
		return "", "", errors.New("its setup gave no scope with a binding")
	}
	return s.ID, s.Bindings[0].Name, nil
}

// confirm waits for the person to say start. With nobody to ask it starts:
// running the command was the answer.
func (t *trial) confirm(ctx context.Context) error {
	fmt.Fprint(t.o.out, "\nPress Enter to start, or Ctrl-C to leave: ")
	type answer struct {
		text string
		err  error
	}
	got := make(chan answer, 1)
	go func() {
		text, err := (&setupHost{o: t.o}).readLine(false)
		got <- answer{text, err}
	}()
	select {
	case <-ctx.Done():
		fmt.Fprintln(t.o.out)
		return errNotStarted
	case a := <-got:
		if errors.Is(a.err, extension.ErrSetupNoInput) {
			fmt.Fprintln(t.o.out)
			return nil
		}
		if a.err != nil {
			return a.err
		}
		switch strings.ToLower(strings.TrimSpace(a.text)) {
		case "", "y", "yes":
			return nil
		}
		return errNotStarted
	}
}

// watch gives the running daemon the task and follows it until ctx ends.
func (t *trial) watch(ctx context.Context, d ThrowawayDaemon) error {
	out := t.o.out
	t.commandPrefix = "open-conduit --data-dir " + d.StateDir
	if !t.o.localDaemon() {
		// The environment or a profile names another daemon, which only a
		// flag overrides.
		t.commandPrefix += " --socket " + filepath.Join(d.StateDir, "management.sock")
	}
	fmt.Fprint(out, "\nThe daemon is running. Watch it here, or:\n")
	if len(d.SignInURLs) > 0 {
		fmt.Fprintf(out, "  in a browser       %s\n", d.SignInURLs[0])
	}
	if len(d.SignInURLs) > 1 {
		fmt.Fprintf(out, "                 or  %s\n                     (%s)\n", d.SignInURLs[1], d.AddressWarning)
	}
	fmt.Fprintf(out, "  in a new terminal  %s tui\n", t.commandPrefix)
	p, err := taskPayload(t.task.Title, t.task.Body)
	if err != nil {
		return err
	}
	begun := t.o.now()
	created, err := d.Client.CreateWork(ctx, client.WorkRequest{ScopeID: t.scope, Kind: extension.KindOperatorTask, Binding: t.agent, Context: p}, randomKey())
	if err != nil {
		return err
	}
	w := &follower{trial: t, c: d.Client, work: created.Work.ID, begun: begun, done: map[string]bool{}}
	if len(d.SignInURLs) > 0 {
		origin, _, _ := strings.Cut(d.SignInURLs[0], "/login?")
		w.page = origin + d.WorkPath(w.work)
	}
	for missed := 0; ; {
		// A busy daemon may miss an answer or two; ctx ends if it stops.
		if err := w.poll(ctx); err == nil {
			missed = 0
		} else if missed++; missed == tryMisses && ctx.Err() == nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(TryInterval):
		}
	}
}

// follower prints a Work's turns as they happen.
type follower struct {
	*trial
	c     *client.Client
	work  string
	begun time.Time
	// page is the Work's page in the browser.
	page string
	// done are the turns printed to their end, turns how many were begun and
	// turn the one being printed.
	done  map[string]bool
	turns int
	turn  string
	log   lineLog
	// atEnd says the executor shows no output while it runs.
	atEnd bool
	// said is what was last said of how the Work stands, and closed whether
	// what to do next was.
	said   string
	closed bool
}

// poll prints what is new.
func (w *follower) poll(ctx context.Context) error {
	page, err := w.c.Runs(ctx, url.Values{"work_id": {w.work}, "sort": {"created"}, "limit": {"200"}})
	if err != nil {
		return err
	}
	for _, run := range page.Items {
		for i, seg := range run.Segments {
			id := run.ID + "#" + strconv.Itoa(run.SegmentsDropped+i)
			if w.done[id] {
				continue
			}
			if w.turn != id {
				w.turns++
				w.turn, w.log = id, lineLog{out: w.printLine}
				trigger := run.CurrentTrigger
				if i == 0 && run.SegmentsDropped == 0 {
					trigger = run.Trigger
				}
				line := "\nTurn " + strconv.Itoa(w.turns)
				if trigger != nil {
					line += ", started by the event " + runview.Printable(trigger.Type)
				}
				fmt.Fprintln(w.o.out, line)
			}
			ended := seg.EndedAt != ""
			if err := w.output(ctx, run, seg, ended); err != nil {
				return err
			}
			if !ended || seg.ArtifactsPending {
				return nil
			}
			w.log.end()
			w.done[id] = true
		}
	}
	if n := len(page.Items); n > 0 {
		return w.stands(ctx, page.Items[n-1])
	}
	return nil
}

// output prints a turn's log as far as it has got: live, or what is left of it
// in its artifact once it has ended.
func (w *follower) output(ctx context.Context, run client.Run, seg client.RunSegment, ended bool) error {
	if !ended {
		if w.atEnd {
			return nil
		}
		live, err := w.c.RunLive(ctx, run.ID, liveTail)
		if client.IsNotLive(err) {
			return nil
		}
		var refused *client.Error
		if errors.As(err, &refused) && refused.Code == "live_unsupported" {
			w.atEnd = true
			fmt.Fprintln(w.o.out, "  (nothing shows while this agent works; its answer comes when the turn ends)")
			return nil
		}
		if err != nil {
			return err
		}
		if i, ok := runview.LiveLog(live.Outputs); ok {
			w.log.add(live.Outputs[i].Size, live.Outputs[i].Content)
		}
		return nil
	}
	a, ok := runview.LogArtifact(client.Run{Execution: client.Execution{Artifacts: seg.Artifacts}})
	if !ok || a.Size <= w.log.size {
		return nil
	}
	if runview.IsTranscript(a.MediaType) {
		// The raw form is for a program to read.
		w.log.size = a.Size
		fmt.Fprintf(w.o.out, "  Its raw transcript: %s runs log %s\n", w.commandPrefix, run.ID)
		return nil
	}
	var b bytes.Buffer
	if err := w.c.ArtifactContent(ctx, a.ID, "bytes="+strconv.FormatInt(w.log.size, 10)+"-", &b); err != nil {
		return err
	}
	w.log.add(a.Size, b.String())
	return nil
}

func (w *follower) printLine(s string) { fmt.Fprintf(w.o.out, "  %s\n", runview.Printable(s)) }

// stands says how the Work stands between turns, once each time it changes.
func (w *follower) stands(ctx context.Context, last client.Run) error {
	if runview.Running(last) {
		return nil
	}
	work, err := w.c.Work(ctx, w.work)
	if err != nil {
		return err
	}
	took := w.o.now().Sub(w.begun).Round(time.Second)
	summary := ""
	if last.Outcome != nil {
		summary = runview.Printable(last.Outcome.Summary)
	}
	key, say := "", ""
	result, _, done := waitVerdict(work, &last, true, false)
	if done && result == "failed" && last.State == "cancelled" {
		// The agent didn't fail: an operator stopped it, in the browser say.
		// Work whose turn was interrupted has nothing to retry.
		if result = "run_cancelled"; last.InterruptEventID != "" {
			result = "interrupted"
		}
	}
	switch {
	case done && result == "completed":
		key, say = result, fmt.Sprintf("Done after %s. %s", took, summary)
	case done && result == "handed_back":
		key, say = result, fmt.Sprintf("The agent handed back after %s. %s\nThe Work stays open: a message sent to it in the browser starts the next turn.", took, summary)
	case done && result == "run_cancelled":
		key, say = result, fmt.Sprintf("An operator cancelled the run after %s. The Work stays open. To start it again:\n  %s work retry %s", took, w.commandPrefix, w.work)
	case done && result == "interrupted":
		key, say = result, fmt.Sprintf("The turn was interrupted after %s. The Work stays open: a message sent to it in the browser starts the next turn.", took)
	case done && result == "failed":
		key, say = result, "The agent's run failed: "+summary
	case done:
		key, say = result, "The Work was "+result+". "+summary
	case last.State == "failed":
		key, say = "again", "That turn ended "+runview.Outcome(last)+". It will be tried again."
	case work.State == "waiting":
		if key, say, err = w.waits(ctx); err != nil {
			return err
		}
	}
	if key = w.turn + " " + key; say == "" || key == w.said {
		return nil
	}
	w.said = key
	fmt.Fprintf(w.o.out, "\n%s\n", strings.TrimSpace(say))
	if answer := turnAnswer(last); done && answer != "" {
		fmt.Fprintln(w.o.out)
		for _, line := range strings.Split(answer, "\n") {
			w.printLine(line)
		}
	}
	if done {
		w.failed = result == "failed"
		w.next(result)
	}
	return nil
}

// turnAnswer is what a turn hands back to the person who gave the task: its
// result, else the write-up for the operator an agent may end its turn with.
func turnAnswer(r client.Run) string {
	if r.Outcome == nil || r.Outcome.Data == nil {
		return ""
	}
	data := r.Outcome.Data
	if turn, _ := domain.TurnOf(&domain.Outcome{Data: domain.Payload{Schema: data.Schema, Data: data.Data}}); turn.HasResult() {
		var text string
		var b bytes.Buffer
		if json.Unmarshal(turn.Result, &text) != nil && json.Indent(&b, turn.Result, "", "  ") == nil {
			text = string(client.PlainJSON(b.Bytes()))
		}
		if text = strings.TrimSpace(text); text != "" {
			return text
		}
	}
	var end struct {
		Report string `json:"report"`
	}
	if json.Unmarshal(data.Data, &end) != nil {
		return ""
	}
	return strings.TrimSpace(end.Report)
}

// waits says what the parked Work waits for, with the Wait's ID.
func (w *follower) waits(ctx context.Context) (id, say string, err error) {
	page, err := w.c.Waits(ctx, url.Values{"work_id": {w.work}, "state": {string(domain.WaitActive)}})
	if err != nil || len(page.Items) == 0 {
		return "", "", err
	}
	wait := page.Items[0]
	say = "The agent's process has ended, and the Work waits"
	if at, err := time.Parse(time.RFC3339Nano, wait.DueAt); err == nil {
		say += " until " + at.Local().Format("15:04:05")
	}
	// A Wait only for a time is described by that time.
	if d := runview.Printable(wait.Description); d != "" && !strings.HasPrefix(d, "until ") {
		say += ": " + d
	}
	return wait.ID, say, nil
}

// next says what to do now the task is over. The daemon stays up, so its
// history can be read.
func (w *follower) next(result string) {
	if w.closed {
		return
	}
	w.closed = true
	if result == "failed" {
		fmt.Fprintf(w.o.out, `
What the agent said is above. If it isn't signed in, run its own CLI once, sign in, and try again.
Ctrl-C stops the daemon and removes %s
`, w.root)
		return
	}
	fmt.Fprintf(w.o.out, `
The daemon is still running, so you can look at what it recorded. Sign in with the link above, then
open the task's own page:
  %s
Or give the agent another task:
  %s work create --scope %s --binding %s --title "Say what this folder holds"
To have an agent work your GitHub issues next, see %sstart/quick-start/
Ctrl-C stops the daemon and removes %s
`, w.page, w.commandPrefix, w.scope, w.agent, docsURL, w.root)
}

// lineLog prints a growing text a whole line at a time.
type lineLog struct {
	out     func(string)
	size    int64
	partial string
}

// add takes the text's end so far: content is its last bytes and size its
// length.
func (l *lineLog) add(size int64, content string) {
	start := size - int64(len(content))
	if from := max(l.size, start) - start; from < int64(len(content)) {
		l.partial += content[from:]
	}
	l.size = max(l.size, size)
	for {
		line, rest, ok := strings.Cut(l.partial, "\n")
		if !ok {
			return
		}
		l.out(line)
		l.partial = rest
	}
}

// end prints what is left when the last line had no end.
func (l *lineLog) end() {
	if l.partial != "" {
		l.out(l.partial)
		l.partial = ""
	}
}
