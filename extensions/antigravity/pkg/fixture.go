package antigravityext

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk"
)

// Certification is the package's certification.json: a fixture command
// that writes a fake Antigravity CLI into the runner's directory and names it as
// the binding's binary, so certification never runs the real one.
func Certification() protocol.CertificationFile {
	return protocol.CertificationFile{Command: append(protocol.HostRunCommand(Name), "certify-fixture")}
}

// barrierEnv names a file every turn of the fake waits for.
const barrierEnv = "AGY_FAKE_BARRIER"

// Fixture is the certification fixture for a fake agy at binary: one
// turn for the executor case, and for the inject case turns that wait for
// the runner's finish file, so the segment's first turn is still running
// when the runner injects and the injected Event becomes its follow-up
// turn. The first turn may resume a thread: the cases share a Work, and
// the executor case has already started one for it.
func Fixture(binary string) protocol.Fixture {
	run, _ := json.Marshal(map[string]any{"binary": binary})
	inject, _ := json.Marshal(map[string]any{"binary": binary, "env": map[string]string{barrierEnv: "{tmp}/inject-go"}})
	return protocol.Fixture{
		Executor:      &protocol.ExecutorCase{Executor: Name, Config: protocol.Payload{Data: run}},
		Inject:        &protocol.InjectCase{Executor: Name, Config: protocol.Payload{Data: inject}, FinishFile: "{tmp}/inject-go"},
		ExecutorModes: []protocol.ExecutorModeCase{{Executor: Name, Config: json.RawMessage(`{}`), Mode: "work"}, {Executor: Name, Config: json.RawMessage(`{"workspace_mode":"clone"}`), Mode: "clone"}},
	}
}

// ServeFixture is `open-conduit extension-run antigravity certify-fixture`: in the runner's fresh
// directory it writes ./agy, which runs this binary's fake-agy, prints
// the fixture and serves until stdin closes.
func ServeFixture(stdin io.Reader, stdout io.Writer) error {
	self, err := sdk.Self()
	if err != nil {
		return err
	}
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	quoted := make([]string, len(self))
	for i, a := range self {
		quoted[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	script := fmt.Sprintf("#!/bin/sh\nexec %s fake-agy \"$@\"\n", strings.Join(quoted, " "))
	if err = os.WriteFile(filepath.Join(dir, "agy"), []byte(script), 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(Fixture("{tmp}/agy"))
	if err != nil {
		return err
	}
	if _, err = fmt.Fprintf(stdout, "%s\n", b); err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, stdin)
	return nil
}

// FakeAgy is `open-conduit extension-run antigravity fake-agy`: signed in,
// and one headless turn of a conversation called fake-conversation. A turn,
// fresh or resumed, waits for the barrier file when AGY_FAKE_BARRIER names one.
// Every turn ends with the status review.
func FakeAgy(args []string, stdin io.Reader, stdout io.Writer) int {
	if slices.Contains(args, "login") {
		return 0
	}
	_, _ = io.Copy(io.Discard, stdin)
	const id = "fake-conversation"
	// The CLI's events are Go structs, so their keys keep this order, which the
	// driver goes by.
	fmt.Fprintf(stdout, "{\"event\":\"init\",\"conversation_id\":%q,\"init\":{}}\n", id)
	if barrier := os.Getenv(barrierEnv); barrier != "" {
		for {
			if _, err := os.Stat(barrier); err == nil {
				break
			}
			// A case that failed never makes it, and its folder goes.
			if _, err := os.Stat(filepath.Dir(barrier)); err != nil {
				return 1
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	_ = json.NewEncoder(stdout).Encode(map[string]any{"event": "result", "result": map[string]any{"conversation_id": id, "status": "SUCCESS",
		"structured_output": map[string]string{"state": "review", "summary": "certified", "handoff": "", "report": ""},
		"usage":             map[string]int{"input_tokens": 1, "output_tokens": 1}}})
	return 0
}
