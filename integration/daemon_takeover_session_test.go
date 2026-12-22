package integration_test

// The drill for a Work that waits between turns while its host is replaced
// (#1108): a Claude Code turn ends in a container, its workspace and home
// on hosts whose disks go with them. The successor has an empty state
// directory and shares only the store and the artifacts. The Work's next
// turn resumes the same session there, and is told its workspace was made
// again. The control: with artifacts on the holder's own disk, the next
// turn starts afresh from the handoff note, and is still told.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
)

// sessionClaude plays claude -p on the remote, whose files are under R. It
// keeps its session where claude does, in the Work's home by the
// workspace's path on a real machine, and records how it was started, the
// session it found and the prompt.
const sessionClaude = `#!/bin/sh
R=$DRILL_ROOT
session=; resume=0; prev=
for a in "$@"; do
	case $prev in
	--session-id) session=$a;;
	--resume) session=$a; resume=1;;
	esac
	prev=$a
done
IFS= read -r line
ref=$(pwd)
ref=${ref##*/}
state=${CLAUDE_CONFIG_DIR%/homes/*}
# The home is named by its resolved path and the workspace isn't, which
# differ where /tmp is a link (macOS).
state=${state#/private}
slug=$(printf '%s' "$state/resources/git/workspaces/$ref" | sed 's/[^A-Za-z0-9]/-/g')
dir="$R$CLAUDE_CONFIG_DIR/projects/$slug"
mkdir -p "$dir"
had=$(cat "$dir/$session.jsonl" 2>/dev/null | wc -l | tr -d ' ')
printf '%s\n' "$line" >> "$dir/$session.jsonl"
printf '%s\n' "$line" > "$R/prompt.$(cat "$R/turns" 2>/dev/null | wc -l | tr -d ' ')"
echo '{"type":"system","subtype":"init","model":"drill"}'
echo "a credential" > "$R$CLAUDE_CONFIG_DIR/.netrc"
echo "session=$session resume=$resume had=$had" >> "$R/turns"
: > "$R/started"
while [ ! -e "$R/release" ]; do sleep 0.05; done
echo '{"type":"result","subtype":"success","is_error":false,"result":"ok","num_turns":1,"total_cost_usd":0.01,"structured_output":{"state":"review","summary":"turn over","handoff":"the note"}}'
`

func TestDaemonTakeoverResumesASessionOnAnEmptyDisk(t *testing.T) {
	turns, prompt, o := sessionTakeover(t, true)
	first, second := strings.Fields(turns[0]), strings.Fields(turns[1])
	if first[1] != "resume=0" || second[0] != first[0] || second[1] != "resume=1" || second[2] != "had=1" {
		t.Fatalf("turns %q, want the second to resume the first's session with its transcript", turns)
	}
	if strings.Contains(prompt, "Handoff from your last session") {
		t.Fatalf("the resumed turn was handed the note: %s", prompt)
	}
	// Only the session travelled: what else the home held stayed behind.
	homes, _ := filepath.Glob(filepath.Join(o.standby.state, "homes", "*", ".claude.json"))
	if len(homes) != 1 {
		t.Fatalf("the successor's homes %v, want the Work's, seeded", homes)
	}
	if !strings.Contains(o.standby.log(), "restored the Work's session") {
		t.Fatal("the successor's log doesn't say it restored the session")
	}
}

func TestDaemonTakeoverWithoutSharedArtifactsStartsFromTheNote(t *testing.T) {
	turns, prompt, _ := sessionTakeover(t, false)
	if second := strings.Fields(turns[1]); second[1] != "resume=0" || second[2] != "had=0" || !strings.Contains(prompt, "Handoff from your last session") {
		t.Fatalf("turns %q and prompt %s, want a fresh session from the note", turns, prompt)
	}
}

// sessionTakeover runs a turn on the holder, loses its host with the Work
// waiting, and runs the Work's next turn on the successor. It returns how
// each turn started and the second's prompt, which must say the workspace
// was made again (and the first's must not).
func sessionTakeover(t *testing.T, shareArtifacts bool) ([]string, string, *offhostDrill) {
	t.Helper()
	if testing.Short() {
		t.Skip("process kill drills")
	}
	o := newOffhostDrillOn(t, agentBinding(t, "claude-code", sessionClaude, "api.anthropic.com"), shareArtifacts)
	ctx := context.Background()
	idle := func(c *client.Client, n int) func() bool {
		return func() bool {
			w, err := c.Work(ctx, o.work.ID)
			return err == nil && w.State != "running" && len(readTurns(o)) == n
		}
	}
	writeFile(t, filepath.Join(o.root, "release"), "", 0o600)
	waitFor(t, "the first turn ending", idle(o.holder.c, 1))
	o.loseHolder(t)
	// Its disk goes too. (The token the drill reads the API with is in its
	// private directory, so that stays.)
	for _, dir := range []string{"homes", "resources", "executors", "artifacts"} {
		if err := os.RemoveAll(filepath.Join(o.holder.state, dir)); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "the standby serving", o.standby.serving)
	if _, err := o.standby.c.SubmitEvent(ctx, client.EventRequest{ScopeID: "drill", Type: "drill.offhost", DeliveryID: "offhost-2", CorrelationKey: &client.Key{Source: "drill", ExternalID: "one"}}, "submit-offhost-2"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the second turn ending", idle(o.standby.c, 2))
	prompts := make([]string, 2)
	for i := range prompts {
		raw, err := os.ReadFile(filepath.Join(o.root, "prompt."+string(rune('0'+i))))
		if err != nil {
			t.Fatal(err)
		}
		prompts[i] = string(raw)
	}
	const told = "Your workspace was made again"
	if strings.Contains(prompts[0], told) || !strings.Contains(prompts[1], told) || !strings.Contains(prompts[1], "commits you hadn't pushed") {
		t.Fatalf("prompts %q, want only the second told its workspace was made again", prompts)
	}
	xs := o.executions(t)
	found := false
	for _, x := range xs {
		run, err := o.standby.c.Run(ctx, x.ID)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(run)
		found = found || strings.Contains(string(raw), "made again")
		for _, a := range x.Artifacts {
			if strings.Contains(a.MediaType, "open-conduit.home") {
				t.Fatalf("the saved home is listed as an attempt's artifact: %+v", a)
			}
		}
	}
	if !found {
		t.Fatal("no run's history says the workspace was made again")
	}
	return readTurns(o), prompts[1], o
}

func readTurns(o *offhostDrill) []string {
	raw, _ := os.ReadFile(filepath.Join(o.root, "turns"))
	if len(raw) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}
