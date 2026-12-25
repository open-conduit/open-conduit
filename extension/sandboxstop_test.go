//go:build unix

package extension_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// provingSandbox is a provider whose proof the test controls.
type provingSandbox struct {
	fakeSandbox
	refuse error
}

func (p *provingSandbox) Adopt(ctx context.Context, plan extension.SandboxPlan, parent, root int) error {
	_ = p.fakeSandbox.Adopt(ctx, plan, parent, root)
	return p.refuse
}

// TestStopSandbox: the host stops the sandbox a segment runs in without its
// executor, by the pid its own records hold, once the provider has proved the
// process group is the pinned plan's: with TERM, and with KILL for a run that
// ignores it. Nothing is signalled that the provider can't prove, or under
// another plan's digest, and a sandbox that has gone needs no stop.
func TestStopSandbox(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name, script string
		grace        time.Duration
	}{
		{"on TERM", `exec sleep 60`, 20 * time.Second},
		{"ignoring TERM", `trap '' TERM; while :; do sleep 0.05; done`, 50 * time.Millisecond},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newSandboxHost(t)
			p := &provingSandbox{}
			p.plan = &extension.SandboxPlan{Argv: []string{"/bin/sh", "-c", c.script}, Signals: extension.SandboxTerm, Data: fakePolicy}
			plan, err := extension.WrapLaunch(ctx, h.bind(p, ""), extension.SandboxNeeds{Write: []string{h.ws}}, h.launch())
			if err != nil {
				t.Fatal(err)
			}
			// The executor's wrapper leads the group the sandbox runs in.
			cmd := exec.Command("/bin/sh", append([]string{"-c", `"$@"; :`, "wrapper"}, plan.Argv...)...)
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			ended := make(chan struct{})
			go func() { _ = cmd.Wait(); close(ended) }()
			t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); <-ended })
			for until := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				if found, _ := filepath.Glob(filepath.Join(h.records, "*", "root")); len(found) == 1 {
					break
				}
				if time.Now().After(until) {
					t.Fatal("the sandbox recorded no root")
				}
			}
			running := func() bool {
				select {
				case <-ended:
					return false
				default:
					return true
				}
			}

			p.refuse = errors.New("not the sandbox")
			if err := extension.StopSandbox(ctx, p, h.records, plan.Digest, time.Millisecond); !errors.Is(err, p.refuse) || !running() {
				t.Fatalf("a stop the provider couldn't prove: %v, running %v", err, running())
			}
			p.refuse = nil
			if err := extension.StopSandbox(ctx, p, h.records, "sha256:other", time.Millisecond); err == nil || !running() {
				t.Fatalf("a stop under another plan: %v, running %v", err, running())
			}
			if err := extension.StopSandbox(ctx, nil, h.records, plan.Digest, time.Millisecond); err == nil || !running() {
				t.Fatalf("a stop with no provider: %v, running %v", err, running())
			}

			if err := extension.StopSandbox(ctx, p, h.records, plan.Digest, c.grace); err != nil {
				t.Fatalf("stop: %v", err)
			}
			<-ended
			if p.adopt.parent != cmd.Process.Pid || p.adopt.root <= 1 || p.adopt.root == cmd.Process.Pid {
				t.Fatalf("the provider was asked about %+v, want the sandbox's root under the wrapper %d", p.adopt, cmd.Process.Pid)
			}
			if err := extension.StopSandbox(ctx, p, h.records, plan.Digest, c.grace); err != nil {
				t.Fatalf("a second stop: %v", err)
			}
		})
	}
}

// TestStopSandboxNeverStarted: a plan whose root the stub never recorded has
// nothing to stop.
func TestStopSandboxNeverStarted(t *testing.T) {
	h := newSandboxHost(t)
	p := &provingSandbox{}
	plan, err := extension.WrapLaunch(context.Background(), h.bind(p, ""), extension.SandboxNeeds{Write: []string{h.ws}}, h.launch())
	if err != nil {
		t.Fatal(err)
	}
	if err := extension.StopSandbox(context.Background(), p, h.records, plan.Digest, time.Second); err != nil || p.adopt.called {
		t.Fatalf("stop: %v, provider asked %v", err, p.adopt.called)
	}
	if err := os.RemoveAll(h.records); err != nil {
		t.Fatal(err)
	}
	if err := extension.StopSandbox(context.Background(), p, h.records, plan.Digest, time.Second); err == nil {
		t.Fatal("a stop with no records said the sandbox was stopped")
	}
}
