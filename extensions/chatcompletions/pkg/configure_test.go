package chatcompletionsext_test

import (
	"context"
	"testing"

	chatcompletionsext "github.com/open-conduit/open-conduit/extensions/chatcompletions/pkg"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk/sdktest"
)

// A call that reaches the package before configure is refused, and the
// package works once it is configured. The refusal used to be kept for the
// life of the process, so a run that arrived while the package was still
// starting left every later run, control and task answering internal.
func TestCallBeforeConfigureIsNotKept(t *testing.T) {
	ctx := context.Background()
	h := sdktest.New(t, chatcompletionsext.Build())
	if err := h.RunTask(ctx, "chat-completions-maintain"); err == nil {
		t.Fatal("the maintain task ran before configure")
	}
	if _, err := h.Configure(ctx, protocol.ConfigureParams{}); err != nil {
		t.Fatal(err)
	}
	if err := h.RunTask(ctx, "chat-completions-maintain"); err != nil {
		t.Fatalf("the maintain task once configured, after a call refused before it: %v", err)
	}
}
