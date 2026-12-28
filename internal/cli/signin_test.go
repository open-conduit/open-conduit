package cli

import (
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

// A sign-in is completed by the answer that carries its state and no other,
// whether the browser reaches this machine or the person pastes the address it
// ended at.
func TestSignInTakesOnlyItsOwnAnswer(t *testing.T) {
	for _, pasted := range []bool{false, true} {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		back := "http://" + l.Addr().String() + signInPath
		get := func(address string) (int, string) {
			res, err := http.Get(address)
			if err != nil {
				t.Error(err)
				return 0, ""
			}
			defer res.Body.Close()
			b, _ := io.ReadAll(res.Body)
			return res.StatusCode, string(b)
		}
		in, paste := io.Pipe()
		defer paste.Close()
		answered := make(chan string, 1)
		var out, errOut bytes.Buffer
		o := &operator{out: &out, errOut: &errOut}
		o.env.Stdin = in
		o.env.OpenURL = func(page string) error {
			if page != "https://x.example/authorize" {
				t.Errorf("opened %s", page)
			}
			go func() {
				for _, other := range []string{back + "?code=theirs&state=other", back + "?code=theirs", strings.Replace(back, signInPath, "/elsewhere", 1) + "?code=theirs&state=mine"} {
					if status, _ := get(other); status != 400 {
						t.Errorf("%s: %d", other, status)
					}
				}
				if pasted {
					_, _ = io.WriteString(paste, "what do I paste?\n"+back+"?code=theirs&state=other\n"+back+"?code=ours&state=mine\n")
					answered <- ""
					return
				}
				_, text := get(back + "?code=ours&state=mine")
				answered <- text
			}()
			return nil
		}
		var sent []string
		done, err := o.awaitSignIn(l, client.SignInPage{URL: "https://x.example/authorize", State: "mine", ExpiresAt: time.Now().Add(time.Minute)}, func(query string) (client.SignIn, error) {
			sent = append(sent, query)
			return client.SignIn{Name: "crm"}, nil
		})
		if err != nil || done.Name != "crm" || len(sent) != 1 {
			t.Fatalf("pasted %v: %+v %v, sent %q", pasted, done, err, sent)
		}
		if q, _ := url.ParseQuery(sent[0]); q.Get("code") != "ours" {
			t.Fatalf("pasted %v: completed with %q", pasted, sent[0])
		}
		if text := <-answered; !pasted && !strings.Contains(text, "You're signed in") {
			t.Fatalf("the browser was told %q", text)
		}
	}
}

// A sign-in the service refused is said to have failed in the browser too.
func TestSignInRefusedIsSaidInTheBrowser(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	answered := make(chan string, 1)
	o := &operator{out: io.Discard, errOut: io.Discard}
	o.env.OpenURL = func(string) error {
		go func() {
			res, err := http.Get("http://" + l.Addr().String() + signInPath + "?error=access_denied&state=mine")
			if err != nil {
				answered <- err.Error()
				return
			}
			defer res.Body.Close()
			b, _ := io.ReadAll(res.Body)
			answered <- string(b)
		}()
		return nil
	}
	want := errors.New("declined")
	if _, err := o.awaitSignIn(l, client.SignInPage{State: "mine", ExpiresAt: time.Now().Add(time.Minute)}, func(string) (client.SignIn, error) { return client.SignIn{}, want }); !errors.Is(err, want) {
		t.Fatal(err)
	}
	if text := <-answered; !strings.Contains(text, "aren't signed in") {
		t.Fatalf("the browser was told %q", text)
	}
}
