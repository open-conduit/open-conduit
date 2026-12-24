//go:build unix

package sdk_test

import (
	"bufio"
	"os"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/protocol/internal/pipetest"
	"github.com/open-conduit/open-conduit/protocol/sdk"
)

// An extension waits for its host in Go's poller: a blocking read of stdin
// can stop the whole process while it owes the host an answer (pipe.Reader).
func TestServeReadsStdinThroughThePoller(t *testing.T) {
	in, host := pipetest.Blocking(t)
	answers, out, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer answers.Close()
	defer out.Close()
	stdin, stdout := os.Stdin, os.Stdout
	defer func() { os.Stdin, os.Stdout = stdin, stdout }()
	os.Stdin, os.Stdout = in, out
	served := make(chan error, 1)
	go func() { served <- sdk.Serve(&sdk.Extension{}) }()

	if _, err := host.WriteString(`{"jsonrpc":"2.0","id":1,"method":"configure"}` + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := answers.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := bufio.NewReader(answers).ReadString('\n'); err != nil {
		t.Fatalf("no answer: %v", err)
	}
	if !pipetest.NonBlocking(t, in) {
		t.Error("stdin is read in blocking mode")
	}
	_ = host.Close()
	select {
	case err := <-served:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the extension outlived its host")
	}
}
