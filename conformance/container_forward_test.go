package conformance

import (
	"bufio"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// remoteForwarder is a provider whose containers run on another machine
// and reach the host at a private address it names.
type remoteForwarder struct{ addr string }

func (r remoteForwarder) Forward(context.Context, domain.Payload) (string, error) {
	return r.addr, nil
}

// onLoopback listens on loopback for an address the machine doesn't have.
func onLoopback(network, _ string) (net.Listener, error) { return net.Listen(network, "127.0.0.1:0") }

// over makes one HTTP call over a connection dial makes.
func over(dial func() (net.Conn, error)) (string, error) {
	c, err := dial()
	if err != nil {
		return "", err
	}
	defer c.Close()
	if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: toolbelt\r\nConnection: close\r\n\r\n"); err != nil {
		return "", err
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return string(b), err
}

func addrOf(portFile string) (string, error) {
	raw, err := os.ReadFile(portFile)
	if err != nil {
		return "", err
	}
	return net.JoinHostPort("127.0.0.1", strings.TrimSpace(string(raw))), nil
}

// verified is the run's client as the gateway is: extension.DialForward.
func verified(ctx context.Context, portFile string) (string, error) {
	return over(func() (net.Conn, error) { return extension.DialForward(ctx, portFile, "127.0.0.1") })
}

func TestCheckContainerForwarder(t *testing.T) {
	fixture := func(addr string, call func(context.Context, string) (string, error)) ForwarderFixture {
		return ForwarderFixture{Provider: remoteForwarder{addr}, Listen: onLoopback, Call: call}
	}
	if err := CheckContainerForwarder(fixture("10.0.0.5", verified)); err != nil {
		t.Fatalf("a provider forwarding to a private address over verified mutual TLS failed: %v", err)
	}
	broken := map[string]ForwarderFixture{
		"a public address": fixture("8.8.8.8", verified),
		"a name":           fixture("forward.example", verified),
		// Negative control: a client that falls back to cleartext calls a
		// forward served in cleartext.
		"falls back to cleartext": fixture("10.0.0.5", func(ctx context.Context, portFile string) (string, error) {
			if got, err := verified(ctx, portFile); err == nil {
				return got, nil
			}
			return over(func() (net.Conn, error) {
				addr, err := addrOf(portFile)
				if err != nil {
					return nil, err
				}
				return net.Dial("tcp", addr)
			})
		}),
		// A client that presents its certificate but doesn't verify the
		// host's.
		"doesn't verify the host": fixture("10.0.0.5", func(ctx context.Context, portFile string) (string, error) {
			cfg, err := extension.ForwardClientConfig(filepath.Dir(portFile))
			if err != nil {
				return "", err
			}
			cfg.InsecureSkipVerify = true
			return over(func() (net.Conn, error) {
				addr, err := addrOf(portFile)
				if err != nil {
					return nil, err
				}
				return tls.Dial("tcp", addr, cfg)
			})
		}),
		// A client that never speaks TLS can't reach the host's forward.
		"cleartext only": fixture("10.0.0.5", func(ctx context.Context, portFile string) (string, error) {
			return over(func() (net.Conn, error) {
				addr, err := addrOf(portFile)
				if err != nil {
					return nil, err
				}
				return net.Dial("tcp", addr)
			})
		}),
	}
	for name, f := range broken {
		if err := CheckContainerForwarder(f); err == nil {
			t.Errorf("%s: the check passed", name)
		}
	}
}
