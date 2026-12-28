package cli

import (
	"bufio"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	goruntime "runtime"
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

const signInUsage = "expected extension sign-in NAME [KIND] [ARG=VALUE …] [--secret NAME=REFERENCE …] [--port PORT]"

// signInPath is where a browser comes back to on this machine. The client
// document a service reads names it (site/public/oauth/client.json).
const signInPath = "/callback"

// signIn is `extension sign-in`: a person signs in to an outside service in
// their browser, for an extension to act with. The daemon runs the sign-in;
// this opens its page, and takes what comes back at a loopback address.
func (o *operator) signIn(args []string) int {
	f := newFlags("sign-in", "port")
	secrets := f.repeated("secret")
	pos, err := f.parse(args)
	if err != nil || len(pos) == 0 || strings.Contains(pos[0], "=") {
		return usageError(o.errOut, signInUsage)
	}
	name, rest, kind := pos[0], pos[1:], ""
	if len(rest) > 0 && !strings.Contains(rest[0], "=") {
		kind, rest = rest[0], rest[1:]
	}
	r := client.SignInRequest{Args: map[string]string{}, Secrets: map[string]string{}}
	if !pairs(rest, r.Args) || !pairs(*secrets, r.Secrets) {
		return usageError(o.errOut, signInUsage)
	}
	port := f.get("port")
	if port == "" {
		port = "0"
	}
	c, _, err := o.client()
	if err != nil {
		return o.emit(nil, err)
	}
	if kind == "" {
		cx, cancel := ctx()
		defer cancel()
		list, err := c.SignIns(cx)
		if err != nil {
			return o.emit(nil, err)
		}
		i := slices.IndexFunc(list.SignIns, func(s client.SignIn) bool { return s.Name == name })
		if i < 0 {
			return o.emit(nil, fmt.Errorf("there is no sign-in called %s yet: say what kind it is and what it is for, such as extension sign-in %s mcp.server url=https://mcp.example.com/mcp", name, name))
		}
		kind = list.SignIns[i].Kind
	}
	r.Kind = kind
	l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		return o.emit(nil, fmt.Errorf("the browser has nowhere to come back to: %w", err))
	}
	defer l.Close()
	r.RedirectURI = "http://" + l.Addr().String() + signInPath
	cx, cancel := ctx()
	page, err := c.StartSignIn(cx, name, r)
	cancel()
	if err != nil {
		return o.emit(nil, err)
	}
	done, err := o.awaitSignIn(l, page, func(query string) (client.SignIn, error) {
		cx, cancel := ctx()
		defer cancel()
		return c.CompleteSignIn(cx, name, query)
	})
	if err != nil {
		return o.emit(nil, err)
	}
	fmt.Fprintf(o.errOut, "Signed in. A scope's secret_refs reads it as %s.\n", done.Reference)
	return o.emit(done, nil)
}

// pairs reads NAME=VALUE arguments, each name once.
func pairs(in []string, into map[string]string) bool {
	for _, pair := range in {
		k, v, ok := strings.Cut(pair, "=")
		if _, twice := into[k]; !ok || k == "" || twice {
			return false
		}
		into[k] = v
	}
	return true
}

type signInOutcome struct {
	done client.SignIn
	err  error
}

// awaitSignIn sends the person to the page and completes the sign-in with the
// answer that carries its state: from the browser, or pasted when the browser
// is on another machine and can't reach this one.
func (o *operator) awaitSignIn(l net.Listener, page client.SignInPage, complete func(query string) (client.SignIn, error)) (client.SignIn, error) {
	queries := make(chan string, 1)
	answered := make(chan signInOutcome, 1)
	ours := func(query string) bool {
		q, err := url.ParseQuery(query)
		return err == nil && subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(page.State)) == 1
	}
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if r.URL.Path != signInPath || !ours(r.URL.RawQuery) {
			http.Error(w, "This isn't the sign-in that is under way.", http.StatusBadRequest)
			return
		}
		select {
		case queries <- r.URL.RawQuery:
		default:
			http.Error(w, "This sign-in has been answered already.", http.StatusConflict)
			return
		}
		out := <-answered
		if out.err != nil {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "You aren't signed in. The terminal says why.\n")
			return
		}
		_, _ = io.WriteString(w, "You're signed in. You can close this page.\n")
	})}
	go func() { _ = srv.Serve(l) }()
	defer func() {
		cx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(cx)
	}()
	fmt.Fprintf(o.errOut, "Sign in at:\n\n  %s\n\n", page.URL)
	o.openPage(page.URL)
	if o.env.Stdin != nil {
		fmt.Fprintln(o.errOut, "If that browser is on another machine, paste the address it ends at here.")
		go func() {
			sc := bufio.NewScanner(o.env.Stdin)
			sc.Buffer(nil, 64<<10)
			for sc.Scan() {
				u, err := url.Parse(strings.TrimSpace(sc.Text()))
				if err != nil || !ours(u.RawQuery) {
					continue
				}
				select {
				case queries <- u.RawQuery:
				default:
				}
				return
			}
		}()
	}
	timeout := time.NewTimer(time.Until(page.ExpiresAt))
	defer timeout.Stop()
	select {
	case q := <-queries:
		done, err := complete(q)
		answered <- signInOutcome{done, err}
		return done, err
	case <-timeout.C:
		return client.SignIn{}, errors.New("nobody signed in in time; run the command again")
	}
}

// openPage opens the person's browser, where there is one. The address is
// printed too, so a failure is no more than that.
func (o *operator) openPage(page string) {
	if o.env.OpenURL != nil {
		_ = o.env.OpenURL(page)
		return
	}
	if _, err := exec.LookPath(pageOpener()); err == nil {
		_ = exec.Command(pageOpener(), page).Run()
	}
}

// pageOpener is the platform's command that opens a page in the browser.
func pageOpener() string {
	if goruntime.GOOS == "darwin" {
		return "open"
	}
	return "xdg-open"
}

// signIns is `extension sign-ins`.
func (o *operator) signIns(args []string) int {
	if len(args) > 0 {
		return usageError(o.errOut, "expected extension sign-ins")
	}
	c, _, err := o.client()
	if err != nil {
		return o.emit(nil, err)
	}
	cx, cancel := ctx()
	defer cancel()
	return o.emit(c.SignIns(cx))
}

// signOut is `extension sign-out`.
func (o *operator) signOut(args []string) int {
	if len(args) != 1 {
		return usageError(o.errOut, "expected extension sign-out NAME")
	}
	c, _, err := o.client()
	if err != nil {
		return o.emit(nil, err)
	}
	cx, cancel := ctx()
	defer cancel()
	if err := c.ForgetSignIn(cx, args[0]); err != nil {
		return o.emit(nil, err)
	}
	fmt.Fprintf(o.out, "signed out of %s\n", args[0])
	return 0
}
