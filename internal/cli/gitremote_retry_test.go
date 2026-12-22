package cli

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// tryContext is a deadline the test says has passed.
type tryContext struct {
	context.Context
	once sync.Once
	done chan struct{}
}

func (c *tryContext) expire()               { c.once.Do(func() { close(c.done) }) }
func (c *tryContext) Done() <-chan struct{} { return c.done }
func (c *tryContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// A daemon too loaded to answer in time doesn't fail git's command: the
// helper opens the session, and reads the advertisement, again (#1130). One
// that never answers is given up on, saying nothing reached the repository.
func TestGitRemoteAsksAgainWhenUnanswered(t *testing.T) {
	const refs = "001e# service=git-upload-pack\n0000000eversion 2\n0000"
	for _, tc := range []struct {
		name               string
		opens, advertises  int32 // unanswered before the first answer
		code               int
		wantOut, wantError string
	}{
		{"session", 2, 0, 0, "000eversion 2\n0000", "trying again"},
		{"advertisement", 0, 2, 0, "000eversion 2\n0000", "trying again"},
		{"never", 99, 0, 1, "", "in 3 tries"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, err := os.MkdirTemp("", "ocgr")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.RemoveAll(dir) })
			ln, err := net.Listen("unix", filepath.Join(dir, "s"))
			if err != nil {
				t.Fatal(err)
			}
			var opens, advertises atomic.Int32
			// An unanswered request is one whose try runs out while the
			// daemon holds it.
			try := make(chan *tryContext, 1)
			stall := func(r *http.Request) {
				(<-try).expire()
				<-r.Context().Done()
			}
			srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/v1/toolbelt/git":
					if opens.Add(1) <= tc.opens {
						stall(r)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"data":{"session":"gs_1","expires_at":"2026-12-22T10:00:00Z"}}`)
				case r.Method == http.MethodGet:
					if advertises.Add(1) <= tc.advertises {
						// Part of an answer: none of it may reach git.
						fmt.Fprint(w, refs[:40])
						w.(http.Flusher).Flush()
						stall(r)
						return
					}
					fmt.Fprint(w, refs)
				default:
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"data":{}}`)
				}
			})}
			go srv.Serve(ln)
			t.Cleanup(func() { srv.Close() })
			prev := gitTryContext
			t.Cleanup(func() { gitTryContext = prev })
			gitTryContext = func() (context.Context, context.CancelFunc) {
				c := &tryContext{Context: context.Background(), done: make(chan struct{})}
				select {
				case <-try:
				default:
				}
				try <- c
				return c, func() {}
			}
			env := Env{Getenv: func(k string) string {
				return map[string]string{"OS_ENDPOINT": "unix://" + filepath.Join(dir, "s"), "OS_TOKEN": "token"}[k]
			}}
			var out, errOut bytes.Buffer
			code := RunToolbelt("t", "c", []string{"git-remote", "origin", "https://github.com/octo/widgets.git"}, env, strings.NewReader("connect git-upload-pack\n0000"), &out, &errOut)
			if code != tc.code || !strings.Contains(errOut.String(), tc.wantError) {
				t.Fatalf("exit %d, want %d: %s", code, tc.code, errOut.String())
			}
			if got := strings.TrimPrefix(out.String(), "\n"); got != tc.wantOut {
				t.Fatalf("git read %q, want %q once", got, tc.wantOut)
			}
			if tc.name == "never" && opens.Load() != gitTries {
				t.Fatalf("asked %d times", opens.Load())
			}
		})
	}
}
