package extensiontest

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// fakeAntigravityEnv names the fake's directory when the test binary is run
// as the fake Antigravity CLI (see init).
const fakeAntigravityEnv = "OPEN_CONDUIT_EXTENSIONTEST_FAKE_ANTIGRAVITY"

func init() {
	if dir := os.Getenv(fakeAntigravityEnv); dir != "" {
		os.Exit(fakeAntigravityMain(dir, os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
	}
}

// Antigravity is a fake Antigravity CLI. Path is the binary to name in an
// antigravity binding's config.binary. Like Claude, it plays its turns in
// order, one per launch (a turn and any follow-up turn for injected input are
// two launches), so give each Work a fake of its own.
type Antigravity struct {
	Path string
	dir  string
}

// FakeAntigravity writes a fake Antigravity CLI into dir that plays turns. It
// is signed in, and speaks headless mode as the antigravity executor drives it:
// a fresh launch starts conversation fake-conversation and one with
// --conversation continues it, each call goes through the open-conduit server
// in the .agents/mcp_config.json of a folder --add-dir names, and each turn
// ends with its State as the structured output --json-schema asks for.
func FakeAntigravity(dir string, turns ...Turn) (*Antigravity, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	b, err := json.Marshal(turns)
	if err != nil {
		return nil, err
	}
	if err = os.WriteFile(filepath.Join(dir, "turns.json"), b, 0o600); err != nil {
		return nil, err
	}
	script := fmt.Sprintf("#!/bin/sh\n%s%s=%s exec %s \"$@\"\n", raceExitEnv(), fakeAntigravityEnv, shellQuote(dir), shellQuote(self))
	path := filepath.Join(dir, "agy")
	if err = os.WriteFile(path, []byte(script), 0o755); err != nil {
		return nil, err
	}
	return &Antigravity{Path: path, dir: dir}, nil
}

// Turn is the record of turn n (from 1), once that turn has made its calls.
func (a *Antigravity) Turn(n int) (TurnRecord, bool) { return readTurn(a.dir, n) }

// Turns are the records of the turns played so far.
func (a *Antigravity) Turns() []TurnRecord { return readTurns(a.dir) }

// antigravityMCP reads the toolbelt server from the workspace folders a launch
// is given.
func antigravityMCP(args []string) (mcpServer, bool, error) {
	for i := 0; i+1 < len(args); i++ {
		path := filepath.Join(args[i+1], ".agents", "mcp_config.json")
		if args[i] != "--add-dir" {
			continue
		}
		if _, err := os.Stat(path); err == nil {
			s, err := readMCPConfig(path)
			return s, true, err
		}
	}
	return mcpServer{}, false, nil
}

// fakeAntigravityMain is one launch of the fake.
func fakeAntigravityMain(dir string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "--version" {
		fmt.Fprintln(stdout, "9.9.9")
		return 0
	}
	if slices.Contains(args, "login") {
		fmt.Fprintln(stdout, "Signed in.")
		return 0
	}
	fail := func(err error) int {
		fmt.Fprintln(stderr, "fake agy:", err)
		return 1
	}
	conversation, resume := "fake-conversation", false
	if i := slices.Index(args, "--conversation"); i >= 0 && i+1 < len(args) {
		conversation, resume = args[i+1], true
	}
	if i := slices.Index(args, "--output-format"); i < 0 || i+1 >= len(args) || args[i+1] != "stream-json" {
		return fail(errors.New("not run with --output-format stream-json"))
	}
	var turns []Turn
	b, err := os.ReadFile(filepath.Join(dir, "turns.json"))
	if err != nil {
		return fail(err)
	}
	if err = json.Unmarshal(b, &turns); err != nil {
		return fail(err)
	}
	n, err := claimTurn(dir)
	if err != nil {
		return fail(err)
	}
	input, err := io.ReadAll(stdin)
	if err != nil {
		return fail(err)
	}
	if n > len(turns) {
		return fail(fmt.Errorf("launched for turn %d, but only %d are scripted", n, len(turns)))
	}
	// The CLI's events are in this order, with the conversation right after
	// the event's name.
	fmt.Fprintf(stdout, "{\"event\":\"init\",\"conversation_id\":%q,\"init\":{}}\n", conversation)
	out, steps := json.NewEncoder(stdout), 0
	step := func(kind string, more map[string]any) {
		s := map[string]any{"conversation_id": conversation, "step_index": n*100 + steps, "state": "DONE", "step_type": kind}
		for k, v := range more {
			s[k] = v
		}
		steps++
		_ = out.Encode(map[string]any{"event": "step_update", "step_update": s})
	}
	step("user_input", nil)
	turn := turns[n-1]
	rec := TurnRecord{Args: args, Input: string(input), Results: []Result{}}
	server, ok, err := antigravityMCP(args)
	if err != nil {
		return fail(err)
	}
	if ok {
		rec.Endpoint = server.Env["OS_ENDPOINT"]
		if tok, err := os.ReadFile(server.Env["OS_TOKEN_FILE"]); err == nil {
			rec.Token = strings.TrimSpace(string(tok))
		}
		if len(turn.Calls) > 0 {
			if rec.Results, err = server.calls(turn.Calls); err != nil {
				return fail(err)
			}
		}
		for i, r := range rec.Results {
			info := map[string]any{"name": "mcp_open-conduit_call", "parameters": turn.Calls[i], "output": r.Text}
			state := "DONE"
			if r.IsError {
				delete(info, "output")
				state, info["error"] = "ERROR", map[string]string{"type": "TOOL_ERROR", "message": r.Text}
			}
			step("tool", map[string]any{"state": state, "tool_name": "mcp_open-conduit_call", "tool_info": info})
		}
	} else if len(turn.Calls) > 0 {
		return fail(errors.New("the turn makes toolbelt calls but agy was given no open-conduit MCP server"))
	}
	if err = writeRecord(filepath.Join(dir, fmt.Sprintf("turn-%d.json", n)), rec); err != nil {
		return fail(err)
	}
	for turn.Barrier != "" {
		if _, err := os.Stat(turn.Barrier); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	summary := turn.Summary
	if summary == "" {
		summary = fmt.Sprintf("turn %d", n)
	}
	// Each turn uses one token in and one out; agy reports the conversation's
	// running total.
	total, totalFile := 0, filepath.Join(dir, "conversation-total")
	if b, err := os.ReadFile(totalFile); err == nil && resume {
		total, _ = strconv.Atoi(string(b))
	}
	total++
	if err = os.WriteFile(totalFile, []byte(strconv.Itoa(total)), 0o600); err != nil {
		return fail(err)
	}
	result := map[string]any{"conversation_id": conversation, "status": "SUCCESS", "response": summary, "usage": map[string]int{"input_tokens": total, "output_tokens": total, "cache_read_tokens": 0}}
	if slices.Contains(args, "--json-schema") {
		result["structured_output"] = map[string]string{"state": turn.State, "summary": summary, "handoff": turn.Handoff, "report": "", "result": turn.Result}
	}
	_ = out.Encode(map[string]any{"event": "result", "result": result})
	return 0
}
