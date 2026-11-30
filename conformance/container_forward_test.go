package conformance

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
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

// machineForwarder is a provider whose runs are on machines of their own,
// directories standing in for them: delivery writes the material into the
// run's machine, and the run's call reads only that.
type machineForwarder struct {
	remoteForwarder
	root string
	// once delivers only the first material, as a provider that carries it
	// at the launch and never again; noToken leaves the token out.
	once, noToken bool
	delivered     map[string]bool
}

func (m *machineForwarder) DeliverForward(_ context.Context, ref extension.ContainerRef, fm extension.ForwardMaterial) error {
	if m.once && m.delivered[ref.ID] {
		return nil
	}
	m.delivered[ref.ID] = true
	dir := filepath.Join(m.root, ref.ID, "toolbelt")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for name, content := range fm.Files() {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			return err
		}
	}
	if m.noToken {
		return nil
	}
	return os.WriteFile(filepath.Join(m.root, ref.ID, "token"), []byte(fm.Token+"\n"), 0o600)
}

func (m *machineForwarder) run(context.Context) (extension.ContainerRef, error) {
	id := fmt.Sprintf("run-%d", len(m.delivered)+1)
	return extension.ContainerRef{ID: id}, os.MkdirAll(filepath.Join(m.root, id), 0o700)
}

// call is the run's client: the gateway's dial (the host the delivered
// files name) and the token it holds.
func (m *machineForwarder) call(ctx context.Context, ref extension.ContainerRef) (string, error) {
	machine := filepath.Join(m.root, ref.ID)
	token, _ := os.ReadFile(filepath.Join(machine, "token"))
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return extension.DialForward(ctx, filepath.Join(machine, "toolbelt", extension.ForwardPortFile), "")
	}}}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://toolbelt/", nil)
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	resp, err := c.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s: %s", resp.Status, b)
	}
	return string(b), err
}

func TestCheckContainerForwardDelivery(t *testing.T) {
	fixture := func(m *machineForwarder) ForwardDeliveryFixture {
		m.root, m.delivered = t.TempDir(), map[string]bool{}
		if m.addr == "" {
			m.addr = "127.0.0.1"
		}
		return ForwardDeliveryFixture{Provider: m, Run: m.run, Call: m.call}
	}
	if err := CheckContainerForwardDelivery(fixture(&machineForwarder{})); err != nil {
		t.Fatalf("a provider that delivers the forward's material to its runs each time failed: %v", err)
	}
	// Negative control: a provider that carries the material to the run
	// once, at its launch, leaves it with a CA and port that are gone
	// after a restart.
	err := CheckContainerForwardDelivery(fixture(&machineForwarder{once: true}))
	if err == nil || !strings.Contains(err.Error(), "served the forward again") {
		t.Errorf("a provider that delivered only at the launch passed, or failed for another reason: %v", err)
	}
	if err := CheckContainerForwardDelivery(fixture(&machineForwarder{noToken: true})); err == nil {
		t.Error("a provider that doesn't deliver the token passed")
	}
	if err := CheckContainerForwardDelivery(fixture(&machineForwarder{remoteForwarder: remoteForwarder{"8.8.8.8"}})); err == nil {
		t.Error("a provider forwarding to a public address passed")
	}
}
