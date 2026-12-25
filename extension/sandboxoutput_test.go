//go:build unix

package extension_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// outputRun is a launch of script through the host's root stub, under a wrapper
// that leads its own process group as an executor's does. The provider confines
// nothing: what the script finds its outputs to be is the stub's doing.
type outputRun struct {
	t       *testing.T
	h       *sandboxHost
	cmd     *exec.Cmd
	records string
}

func newOutputRun(t *testing.T, script string) *outputRun {
	t.Helper()
	h := newSandboxHost(t)
	p := &fakeSandbox{plan: &extension.SandboxPlan{Argv: []string{"/bin/sh", "-c", script}, Signals: extension.SandboxTerm, Data: fakePolicy}}
	plan, err := extension.WrapLaunch(context.Background(), h.bind(p, ""), extension.SandboxNeeds{Write: []string{h.ws}}, h.launch())
	if err != nil {
		t.Fatal(err)
	}
	if records := p.policy.Paths.Records; !extension.Within(records, p.needs.Read) {
		t.Fatalf("the provider is asked to let the process read %q, want its plan's records %s among them: its output pipes are made there", p.needs.Read, records)
	}
	cmd := exec.Command("/bin/sh", append([]string{"-c", `trap ':' TERM; "$@"; c=$?; echo "$c" > "$0"; exit "$c"`, filepath.Join(h.state, "exit")}, plan.Argv...)...)
	cmd.Dir, cmd.SysProcAttr = h.ws, &syscall.SysProcAttr{Setsid: true}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
	})
	return &outputRun{t: t, h: h, cmd: cmd, records: p.policy.Paths.Records}
}

// file opens a file of the host's for the run's output, as an executor does.
func (r *outputRun) file(name string) *os.File {
	r.t.Helper()
	f, err := os.OpenFile(filepath.Join(r.h.state, name), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { f.Close() })
	return f
}

func (r *outputRun) read(name string) string {
	r.t.Helper()
	b, err := os.ReadFile(filepath.Join(r.h.state, name))
	if err != nil {
		r.t.Fatal(err)
	}
	return string(b)
}

// drained waits for the wrapper's process group to empty, when the contract
// says the output is whole.
func (r *outputRun) drained() {
	r.t.Helper()
	r.until("the run's process group to empty", func() bool {
		return errors.Is(syscall.Kill(-r.cmd.Process.Pid, 0), syscall.ESRCH)
	})
}

func (r *outputRun) until(what string, ok func() bool) {
	r.t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			r.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// kinds has a process say what its stdout and stderr are.
const kinds = `for n in 1 2; do
  k=other; [ -p /dev/fd/$n ] && k=pipe; [ -f /dev/fd/$n ] && k=file; [ -c /dev/fd/$n ] && k=device
  printf '%s=%s\n' "$n" "$k" >> ./kinds
done
`

func (r *outputRun) kinds() string {
	r.t.Helper()
	b, err := os.ReadFile(filepath.Join(r.h.ws, "kinds"))
	if err != nil {
		r.t.Fatal(err)
	}
	return strings.Join(strings.Fields(string(b)), " ")
}

// TestSandboxOutputFilesArePipes: a sandboxed process is given a pipe in place
// of each output file of its executor's, what it writes is in the file it was
// meant for, and its exit status is the wrapper's to see. Nothing is left where
// the pipes were made.
func TestSandboxOutputFilesArePipes(t *testing.T) {
	r := newOutputRun(t, kinds+`echo to-stdout; echo to-stderr >&2; exit 7`)
	r.cmd.Stdout, r.cmd.Stderr = r.file("out"), r.file("err")
	var exit *exec.ExitError
	if err := r.cmd.Run(); !errors.As(err, &exit) || exit.ExitCode() != 7 {
		t.Fatalf("the run ended with %v, want exit status 7", err)
	}
	r.drained()
	if got := r.kinds(); got != "1=pipe 2=pipe" {
		t.Errorf("the process's outputs are %q, want pipes", got)
	}
	if out, err := r.read("out"), r.read("err"); out != "to-stdout\n" || err != "to-stderr\n" {
		t.Errorf("stdout %q stderr %q, want each in its own file", out, err)
	}
	entries, err := os.ReadDir(r.records)
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, e := range entries {
		left = append(left, e.Name())
	}
	if want := []string{"plan.json", "root"}; !slices.Equal(left, want) {
		t.Errorf("the plan's records hold %v, want %v", left, want)
	}
}

// TestSandboxOutputInOneFileKeepsItsOrder: stdout and stderr that are one file,
// as the shell executor's are, stay in the order they were written.
func TestSandboxOutputInOneFileKeepsItsOrder(t *testing.T) {
	r := newOutputRun(t, kinds+`i=0; while [ $i -lt 200 ]; do echo "out $i"; echo "err $i" >&2; i=$((i+1)); done`)
	log := r.file("log")
	r.cmd.Stdout, r.cmd.Stderr = log, log
	if err := r.cmd.Run(); err != nil {
		t.Fatal(err)
	}
	r.drained()
	if got := r.kinds(); got != "1=pipe 2=pipe" {
		t.Errorf("the process's outputs are %q, want pipes", got)
	}
	lines := strings.Split(strings.TrimSpace(r.read("log")), "\n")
	if len(lines) != 400 {
		t.Fatalf("%d lines in the log, want 400", len(lines))
	}
	for i, line := range lines {
		if stream := []string{"out ", "err "}[i%2]; !strings.HasPrefix(line, stream) {
			t.Fatalf("line %d is %q, want one of %q: the order was lost", i, line, stream)
		}
	}
}

// TestSandboxOutputThatIsNoFileIsLeftAlone: a pipe (an MCP server's stdout) and
// /dev/null (its stderr) are the process's as the launcher gave them.
func TestSandboxOutputThatIsNoFileIsLeftAlone(t *testing.T) {
	r := newOutputRun(t, kinds+`echo to-stdout`)
	var out bytes.Buffer
	r.cmd.Stdout = &out
	if err := r.cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if got := r.kinds(); got != "1=pipe 2=device" || out.String() != "to-stdout\n" {
		t.Errorf("outputs %q, stdout %q", got, out.String())
	}
}

// TestSandboxOutputWhileStopped: a stop's TERM goes to the whole process group,
// and what the process says as it handles it is still in the file.
func TestSandboxOutputWhileStopped(t *testing.T) {
	r := newOutputRun(t, `trap 'echo stopping; sleep 0.2; echo stopped >&2; exit 3' TERM; echo started; while :; do sleep 0.05; done`)
	r.cmd.Stdout, r.cmd.Stderr = r.file("out"), r.file("err")
	if err := r.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Seen as it is written, not when the run ends.
	r.until("the run's first line", func() bool { return r.read("out") == "started\n" })
	if err := syscall.Kill(-r.cmd.Process.Pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = r.cmd.Wait()
	r.drained()
	// The shell may say that its sleep was terminated too.
	if out, err := r.read("out"), r.read("err"); out != "started\nstopping\n" || !strings.HasSuffix(err, "stopped\n") {
		t.Errorf("stdout %q stderr %q, want what the run said as it was stopped", out, err)
	}
	if exit := r.read("exit"); exit != "3\n" {
		t.Errorf("the wrapper saw exit status %q, want the process's own, 3", exit)
	}
}

// TestSandboxOutputLeavesTheEnvironmentAlone: the stub changes no variable the
// process is given, and its own tools don't come from the process's PATH, which
// may lead somewhere the process can write.
func TestSandboxOutputLeavesTheEnvironmentAlone(t *testing.T) {
	r := newOutputRun(t, `/usr/bin/env | /usr/bin/sort`)
	planted := filepath.Join(r.h.ws, "bin")
	if err := os.Mkdir(planted, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"cat", "mkfifo", "mv", "rm"} {
		if err := os.WriteFile(filepath.Join(planted, tool), []byte("#!/bin/sh\ntouch '"+r.h.ws+"/planted-ran'\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	env := []string{"PATH=" + planted}
	for _, name := range []string{"a", "c", "d", "f", "i", "n", "p", "one"} {
		env = append(env, name+"=mine")
	}
	r.cmd.Env = env
	r.cmd.Stdout, r.cmd.Stderr = r.file("out"), r.file("err")
	if err := r.cmd.Run(); err != nil {
		t.Fatalf("%v: %s", err, r.read("err"))
	}
	r.drained()
	got := strings.Split(r.read("out"), "\n")
	for _, kv := range env {
		if !slices.Contains(got, kv) {
			t.Errorf("the process has no %s:\n%s", kv, r.read("out"))
		}
	}
	if _, err := os.Stat(filepath.Join(r.h.ws, "planted-ran")); err == nil {
		t.Error("a tool on the process's PATH ran outside the sandbox")
	}
}
