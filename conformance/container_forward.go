package conformance

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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
