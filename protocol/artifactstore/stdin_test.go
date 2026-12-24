//go:build unix

package artifactstore_test

import (
	"bufio"
	"context"
	"os"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/protocol/artifactstore"
	"github.com/open-conduit/open-conduit/protocol/internal/pipetest"
)

// A provider waits for its host in Go's poller, as an extension does.
func TestServeReadsStdinThroughThePoller(t *testing.T) {
	in, host := pipetest.Blocking(t)
	answers, out, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer answers.Close()
	defer out.Close()
	served := make(chan error, 1)
	go func() { served <- artifactstore.Serve(context.Background(), in, out, nil) }()

	if _, err := host.WriteString(`{"jsonrpc":"2.0","id":1,"method":"` + artifactstore.MethodList + `"}` + "\n"); err != nil {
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
		t.Fatal("the provider outlived its host")
	}
}
