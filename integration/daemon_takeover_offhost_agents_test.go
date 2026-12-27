package integration_test

// Takeover drills for a Claude Code or Codex turn off the host (#1016), as
// the shell's (daemon_takeover_offhost_test.go): the turn runs in the ssh
// provider's run on a fake remote, served by the third-party package
// (testdata/offhost), in a workspace the git provider made there from a
// repository, since a workspace on the holder's host would go with it.
// The CLIs are fakes that write a line, wait for their release and then
// end their turn, so the turn is in flight when the holder's host goes.
// The successor adopts the attempt, reattaches to the run, and the turn's
// result, settled from the whole output the successor's helper relays,
// lands once under the successor. The control: a turn the provider can't
// prove (gone from the remote) is fenced and retried.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
)

// drillClaude plays claude -p on the remote: it takes the prompt, writes
// its init line, counts its start and waits for its release, then empties
// its run directory and ends the turn with a status.
const drillClaude = `#!/bin/sh
R=$DRILL_ROOT
for a in "$@"; do [ "$p" = --mcp-config ] && RUN=${a%/*}; p=$a; done
IFS= read -r line
echo '{"type":"system","subtype":"init","model":"drill","note":"before the takeover"}'
echo x >> "$R/starts"
: > "$R/started"
while [ ! -e "$R/release" ]; do sleep 0.05; done
` + drillEmpty + `
echo '{"type":"assistant","parent_tool_use_id":null,"message":{"content":[{"type":"text","text":"carried on"}],"usage":{"input_tokens":1,"output_tokens":1}}}'
echo '{"type":"result","subtype":"success","is_error":false,"result":"carried on","num_turns":1,"total_cost_usd":0.01,"structured_output":{"state":"review","summary":"carried on off the host","handoff":"note"}}'
`

// drillCodex plays codex exec --json on the remote, as drillClaude does,
// with its status its last message.
const drillCodex = `#!/bin/sh
R=$DRILL_ROOT
for a in "$@"; do [ "$p" = --output-last-message ] && { RUN=${a%/*}; exec 6>"$a"; }; p=$a; done
cat > /dev/null
echo '{"type":"thread.started","thread_id":"thread-drill"}'
echo '{"type":"turn.started"}'
echo x >> "$R/starts"
: > "$R/started"
while [ ! -e "$R/release" ]; do sleep 0.05; done
` + drillEmpty + `
echo '{"type":"item.completed","item":{"type":"agent_message","text":"carried on"}}'
printf '%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"{\"state\":\"review\",\"summary\":\"carried on off the host\",\"handoff\":\"note\",\"report\":\"\"}"}}'
echo '{"state":"review","summary":"carried on off the host","handoff":"note","report":""}' >&6
echo '{"type":"turn.completed","usage":{"input_tokens":1,"cached_input_tokens":0,"output_tokens":1}}'
`

// agentBinding is a binding of executor running the fake CLI on the
// remote, in a clone of a repository the drill makes, made at the remote.
func agentBinding(t *testing.T, executor, fake, api string) offhostBinding {
	return func(o *offhostDrill, container map[string]any) map[string]any {
		// The grant: the workspace, and the model's API (the remote's
		// network is the host's, so nothing holds it to that).
		grant := map[string]any{"write": []string{"{workspace}"}, "network": map[string]any{"allow": []string{api}}}
		for k, v := range container["config"].(map[string]any) {
			grant[k] = v
		}
		container = map[string]any{"provider": container["provider"], "config": grant}
		repo := filepath.Join(o.d.root, "repo.git")
		seed := filepath.Join(o.d.root, "seed")
		for _, args := range [][]string{{"init", "-q", "--bare", "-b", "main", repo}, {"init", "-q", "-b", "main", seed}} {
			if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
		gitIn(t, seed, "-c", "user.name=drill", "-c", "user.email=drill@example.com", "commit", "-q", "--allow-empty", "-m", "seed")
		gitIn(t, seed, "push", "-q", repo, "main")
		bin := filepath.Join(o.d.root, "fakes", executor)
		writeFile(t, bin, fake, 0o755)
		cfg := map[string]any{"binary": bin, "playbook": "-", "workspace_mode": "clone", "env": map[string]string{"DRILL_ROOT": o.root}}
		return map[string]any{"name": "run", "executor": executor, "requires": map[string]any{"toolbelt": "mcp"}, "operations": []string{"read_context", "declare_outcome", "wait"}, "secret_names": []any{},
			"config":    cfg,
			"resource":  map[string]any{"provider": "git", "config": map[string]any{"repository": "file://" + repo, "mode": "clone"}},
			"container": container}
	}
}

func TestDaemonTakeoverAdoptsAClaudeCodeTurnOffTheHost(t *testing.T) {
	agentTakeover(t, "claude-code", drillClaude, "api.anthropic.com", "before the takeover")
}

func TestDaemonTakeoverAdoptsACodexTurnOffTheHost(t *testing.T) {
	agentTakeover(t, "codex", drillCodex, "api.openai.com", "thread-drill")
}

func TestDaemonTakeoverRetriesAClaudeCodeTurnItCantProve(t *testing.T) {
	agentRetried(t, "claude-code", drillClaude, "api.anthropic.com")
}

func TestDaemonTakeoverRetriesACodexTurnItCantProve(t *testing.T) {
	agentRetried(t, "codex", drillCodex, "api.openai.com")
}

// agentTakeover drills a turn carried on: adopted under a new epoch,
// reattached, released, and its result settled under the successor from
// the run's whole output, whose transcript holds early (written before the
// takeover).
func agentTakeover(t *testing.T, executor, fake, api, early string) {
	if testing.Short() {
		t.Skip("process kill drills")
	}
	o := newOffhostDrill(t, agentBinding(t, executor, fake, api))
	o.loseHolder(t)
	waitFor(t, "the standby serving", o.standby.serving)
	ctx := context.Background()
	waitFor(t, "the successor adopting the attempt", func() bool {
		xs := o.executions(t)
		return len(xs) == 1 && xs[0].ID == o.attempt.ID && xs[0].State == "running" && xs[0].Lease.Epoch != o.attempt.Lease.Epoch && xs[0].Lease.Owner != o.attempt.Lease.Owner
	})
	run, err := o.standby.c.Run(ctx, o.attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	reattached := func(run client.Run) bool {
		for _, g := range run.Segments {
			for _, p := range g.Launch {
				if g.Recovered && p.Name == "container reattach" && p.Outcome == "ok" {
					return true
				}
			}
		}
		return false
	}
	waitFor(t, "the successor reattaching to the run", func() bool {
		run, err = o.standby.c.Run(ctx, o.attempt.ID)
		return err == nil && reattached(run)
	})
	writeFile(t, filepath.Join(o.root, "release"), "", 0o600)
	var x client.Execution
	waitFor(t, "the attempt ending under the successor", func() bool {
		xs := o.executions(t)
		if len(xs) != 1 {
			t.Fatalf("the attempt was retried: %+v", xs)
		}
		x = xs[0]
		return x.State != "running"
	})
	if x.Outcome == nil || x.Outcome.Summary != "carried on off the host" {
		t.Fatalf("the attempt ended %s %+v, want the status its turn reported under the successor", x.State, x.Outcome)
	}
	if starts, _ := os.ReadFile(filepath.Join(o.root, "starts")); strings.Count(string(starts), "x") != 1 {
		t.Fatalf("the turn started %q times, want once", starts)
	}
	o.emptied(t)
	// The transcript is the run's whole output, from before the takeover,
	// settled in the successor's run directory and not the old host's.
	found := false
	for _, a := range x.Artifacts {
		var b strings.Builder
		if err := o.standby.c.ArtifactContent(ctx, a.ID, "", &b); err == nil && strings.Contains(b.String(), early) && strings.Contains(b.String(), "carried on") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no transcript holds the run's output from its start (%q): %+v", early, x.Artifacts)
	}
	if matches, _ := filepath.Glob(filepath.Join(o.standby.state, "executors", executor, "runs", "*", "*", "result.json")); len(matches) != 1 {
		t.Fatalf("the successor's run directory has results %v, want the one turn's", matches)
	}
	if matches, _ := filepath.Glob(filepath.Join(o.holder.state, "executors", executor, "runs", "*", "*", "result.json")); len(matches) != 0 {
		t.Fatalf("the turn settled in the old host's run directory: %v", matches)
	}
}

// agentRetried is the control: the remote loses the run with the host, so
// the successor can't prove it and fences and retries the attempt.
func agentRetried(t *testing.T, executor, fake, api string) {
	if testing.Short() {
		t.Skip("process kill drills")
	}
	o := newOffhostDrill(t, agentBinding(t, executor, fake, api))
	o.loseHolder(t)
	if err := reapUnder(filepath.Join(o.machine, "home")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(o.machine, "home", ".open-conduit", "runs")); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(o.root, "started"))
	waitFor(t, "the standby serving", o.standby.serving)
	var xs []client.Execution
	waitFor(t, "the attempt failing and retrying", func() bool {
		xs = o.executions(t)
		return len(xs) >= 2
	})
	for _, x := range xs {
		if x.ID == o.attempt.ID && (x.State == "running" || x.State == "completed") {
			t.Fatalf("the unproved attempt was adopted: %+v", x)
		}
	}
	waitFor(t, "the retry running on the remote", func() bool {
		_, err := os.Stat(filepath.Join(o.root, "started"))
		return err == nil
	})
}
