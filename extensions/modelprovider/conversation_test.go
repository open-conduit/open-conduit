package modelprovider

import (
	"encoding/json"
	"testing"
)

// TestConversationReadsAsActivity: what an executor writes is rendered line for
// line, with a call's arguments as a person would type them.
func TestConversationReadsAsActivity(t *testing.T) {
	var c Conversation
	c.Started("")
	c.Started("model-1")
	c.Told("Fix it.\n")
	c.Told(" \n")
	c.Said("", " \n")
	c.Said("", "Looking.\n")
	c.Called("", "1", "run_command", Arguments(json.RawMessage(`{"CommandLine":"make 2\u003e\u00261","n":12345678901234567890}`)))
	c.Returned("", "1", "exit 2\n", true)
	c.Called("", "2", "finish", Arguments(nil))
	c.Returned("", "2", "ok", false)
	c.Ended("error", "quota\nreached")
	c.Ended("success", "not shown")
	want := `session started
session started (model-1)
user: Fix it.
assistant: Looking.
  tool run_command {"CommandLine":"make 2>&1","n":12345678901234567890}
  error exit 2
  tool finish {}
  result ok
turn ended (error): quota reached
turn ended (success)
`
	if got := RenderActivity(string(c.Bytes())); got != want {
		t.Fatalf("got\n%swant\n%s", got, want)
	}
}
