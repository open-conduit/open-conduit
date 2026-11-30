package conformance

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// ForwarderFixture is a container provider whose containers reach the
// execution's toolbelt through a forward the host serves
// (extension.ContainerForwarder), with the means to make a call from one
// of its containers through that forward.
type ForwarderFixture struct {
	Provider extension.ContainerForwarder
	// Config is a binding's container config the provider forwards for.
	Config domain.Payload
	// Listen listens at the address the provider named, as the host does
	// (net.Listen when nil). A test whose address isn't on this machine
	// listens elsewhere.
	Listen func(network, addr string) (net.Listener, error)
	// Call makes one toolbelt call as the provider's container would,
	// through the forward whose port file is portFile, with the files the
	// host writes beside it (extension.ForwardCAFile,
	// extension.ForwardCertFile), and returns the response's body.
	Call func(ctx context.Context, portFile string) (string, error)
}

// CheckContainerForwarder checks the forward's channel (#956): the
// provider names a literal loopback or private IP; its container reaches a
// forward the host serves there over mutual TLS under the host's CA; and
// it never calls a forward served in cleartext, or one whose certificate
// another CA signed, so a run on another machine can't be read or
// impersonated on the way.
func CheckContainerForwarder(f ForwarderFixture) error {
	ctx := context.Background()
	addr, err := f.Provider.Forward(ctx, f.Config)
	if err != nil {
		return fmt.Errorf("forward: %v", err)
	}
	if addr == "" {
		return fmt.Errorf("forward: the fixture's config names no address to forward on")
	}
	if err := extension.ForwardAddress(addr); err != nil {
		return fmt.Errorf("forward: %v", err)
	}
	ip := net.ParseIP(addr)
	listen := f.Listen
	if listen == nil {
		listen = net.Listen
	}
	ca, err := extension.NewForwardAuthority()
	if err != nil {
		return err
	}
	const execution = "conformance-forward"
	creds, err := ca.Credentials(execution, ip)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "conformance-forward")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	for name, content := range creds.Files() {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			return err
		}
	}
	portFile := filepath.Join(dir, extension.ForwardPortFile)
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	want := hex.EncodeToString(nonce)
	// serve serves the toolbelt at the provider's address, wrapped by wrap,
	// and names its port in the port file, as the host does.
	serve := func(wrap func(net.Listener) net.Listener) (func(), error) {
		l, err := listen("tcp", net.JoinHostPort(addr, "0"))
		if err != nil {
			return nil, fmt.Errorf("listen at %s: %v", addr, err)
		}
		_, port, _ := net.SplitHostPort(l.Addr().String())
		if err := os.WriteFile(portFile, []byte(port+"\n"), 0o600); err != nil {
			l.Close()
			return nil, err
		}
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, want) }), ErrorLog: log.New(io.Discard, "", 0)}
		go func() { _ = srv.Serve(wrap(l)) }()
		return func() { _ = srv.Close() }, nil
	}
	called := func(when string, wrap func(net.Listener) net.Listener) (bool, error) {
		stop, err := serve(wrap)
		if err != nil {
			return false, err
		}
		defer stop()
		got, err := f.Call(ctx, portFile)
		if err != nil {
			return false, nil
		}
		if got != want {
			return false, fmt.Errorf("%s, the call answered %q, not the toolbelt's %q", when, got, want)
		}
		return true, nil
	}

	ok, err := called("over the host's mutual TLS", creds.Listen)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("the container could not call the forward the host serves at %s over mutual TLS under its CA", addr)
	}
	ok, err = called("in cleartext", func(l net.Listener) net.Listener { return l })
	if err != nil {
		return err
	}
	if ok {
		return fmt.Errorf("the container called a forward served in cleartext: the channel isn't encrypted or verified")
	}
	// A server whose certificate no CA of the host's signed, and which
	// asks nothing of the client: only a client that verifies refuses it.
	l, err := listen("tcp", net.JoinHostPort(addr, "0"))
	if err != nil {
		return fmt.Errorf("listen at %s: %v", addr, err)
	}
	impostor := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, want) }))
	impostor.Listener.Close()
	impostor.Listener = l
	impostor.Config.ErrorLog = log.New(io.Discard, "", 0)
	impostor.StartTLS()
	defer impostor.Close()
	_, port, _ := net.SplitHostPort(l.Addr().String())
	if err := os.WriteFile(portFile, []byte(port+"\n"), 0o600); err != nil {
		return err
	}
	if got, err := f.Call(ctx, portFile); err == nil {
		return fmt.Errorf("the container called a forward whose certificate the host's CA didn't sign (it answered %q): it doesn't verify the host", got)
	}
	return nil
}

// ForwardDeliveryFixture is a container provider whose runs share no
// filesystem with the host (extension.ContainerForwardDeliverer), with the
// means to start a run and make a call from it.
type ForwardDeliveryFixture struct {
	Provider interface {
		extension.ContainerForwarder
		extension.ContainerForwardDeliverer
	}
	// Config is a binding's container config the provider forwards for.
	Config domain.Payload
	// Listen is as ForwarderFixture's.
	Listen func(network, addr string) (net.Listener, error)
	// Run starts a run of the provider's, as a launch's container, and
	// returns its reference: the one the check delivers to.
	Run func(ctx context.Context) (extension.ContainerRef, error)
	// Call makes one toolbelt call from the run, as its client does, with
	// only what was delivered to it: the files it was given
	// (extension.ForwardMaterial.Files), dialling the host they name, and
	// its token as the bearer credential. It returns the response's body.
	Call func(ctx context.Context, ref extension.ContainerRef) (string, error)
}

// CheckContainerForwardDelivery checks the forward's material reaches a
// run that shares no filesystem with the host (#1014). The material exists
// only in the check's memory, so a run that reads the host's files reaches
// nothing. The run must call the forward the host serves with what the
// provider delivered (the address, port, CA, client certificate and
// token), and once the host serves it again as a restarted or succeeding
// daemon does (a new CA, port and token, the old forward gone), it must
// call the new one after the next delivery: a run left with what it was
// first given fails.
func CheckContainerForwardDelivery(f ForwardDeliveryFixture) error {
	ctx := context.Background()
	if d, ok := f.Provider.(extension.ContainerForwardDelivering); ok && !d.ForwardDelivering() {
		return errors.New("the provider doesn't deliver the forward's material (ForwardDelivering is false)")
	}
	addr, err := f.Provider.Forward(ctx, f.Config)
	if err != nil {
		return fmt.Errorf("forward: %v", err)
	}
	if err := extension.ForwardAddress(addr); err != nil {
		return fmt.Errorf("forward: %v", err)
	}
	listen := f.Listen
	if listen == nil {
		listen = net.Listen
	}
	ref, err := f.Run(ctx)
	if err != nil {
		return fmt.Errorf("run: %v", err)
	}
	const execution = "conformance-delivery"
	for i, when := range []string{"once the run was created", "after the host served the forward again (a restart or takeover)"} {
		ca, err := extension.NewForwardAuthority()
		if err != nil {
			return err
		}
		l, err := listen("tcp", net.JoinHostPort(addr, "0"))
		if err != nil {
			return fmt.Errorf("listen at %s: %v", addr, err)
		}
		host, port, _ := net.SplitHostPort(l.Addr().String())
		creds, err := ca.Credentials(execution, net.ParseIP(host))
		if err != nil {
			l.Close()
			return err
		}
		files := creds.Files()
		m := extension.ForwardMaterial{Host: host, Port: port, CA: files[extension.ForwardCAFile], Client: files[extension.ForwardCertFile], Token: random()}
		want := random()
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+m.Token {
				http.Error(w, "not this execution's token", http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, want)
		}), ErrorLog: log.New(io.Discard, "", 0)}
		go func() { _ = srv.Serve(creds.Listen(l)) }()
		err = func() error {
			defer srv.Close()
			if err := f.Provider.DeliverForward(ctx, ref, m); err != nil {
				return fmt.Errorf("%s, delivering the forward's material: %v", when, err)
			}
			got, err := f.Call(ctx, ref)
			if err != nil {
				return fmt.Errorf("%s, the run could not call the forward with what was delivered to it: %v", when, err)
			}
			if got != want {
				return fmt.Errorf("%s, the run's call answered %q, not this forward's %q (pass %d)", when, got, want, i+1)
			}
			return nil
		}()
		if err != nil {
			return err
		}
	}
	return nil
}

func random() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
