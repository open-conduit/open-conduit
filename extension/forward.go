package extension

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The toolbelt forward (ContainerForwarder) is always mutual TLS. The host
// keeps one ForwardAuthority, a CA that lives only in its memory, and for
// each execution it forwards serves a listener whose certificate the CA
// signs and which accepts only a client certificate the CA signed for
// that execution. Beside the port file it writes the CA's certificate and
// the execution's client certificate and key, which reach the run with
// the rest of its run directory. A client (the gateway, DialForward)
// verifies the host's certificate against that CA and presents its own,
// so a forward that crosses a network is encrypted and authenticated both
// ways, and a process that reaches the port and reads a token still can't
// call without the execution's key. Calls are then authorised by the
// execution's token and grant, as on the socket.
const (
	// ForwardPortFile holds the port the host serves the forward on.
	ForwardPortFile = "toolbelt.port"
	// ForwardCAFile, beside it, holds the PEM certificate of the CA that
	// signs the forward's certificates.
	ForwardCAFile = "toolbelt-ca.pem"
	// ForwardCertFile, beside it, holds the execution's PEM client
	// certificate and its key.
	ForwardCertFile = "toolbelt-client.pem"
	// ForwardServerName is the name a client verifies the host's
	// certificate for, whatever host name or address it dials.
	ForwardServerName = "toolbelt.open-conduit.invalid"
)

// forwardValidity bounds every certificate the authority signs. The CA
// lives as long as the host's process and its files are rewritten on each
// launch and recovery, so this only needs to outlast one process.
const forwardValidity = 10 * 365 * 24 * time.Hour

// ForwardAddress checks the address a provider's Forward named: a literal
// loopback or private IP, never a name or a public or unspecified address.
func ForwardAddress(host string) error {
	ip := net.ParseIP(host)
	if ip == nil || ip.IsUnspecified() || !(ip.IsLoopback() || ip.IsPrivate()) {
		return fmt.Errorf("the provider named %q, not a loopback or private IP address", host)
	}
	return nil
}

// ForwardAuthority is the host's CA for toolbelt forwards.
type ForwardAuthority struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  string
	pool *x509.CertPool
}

// NewForwardAuthority makes a CA with a fresh key, kept only in memory.
func NewForwardAuthority() (*ForwardAuthority, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial(),
		Subject:               pkix.Name{CommonName: "Open Conduit toolbelt forward CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(forwardValidity),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &ForwardAuthority{cert: cert, key: key, pem: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), pool: pool}, nil
}

// ForwardCredentials are one execution's forward: the host's side, which
// Listen serves, and the run's, which Files holds.
type ForwardCredentials struct {
	execution string
	server    tls.Certificate
	pool      *x509.CertPool
	files     map[string]string
}

// Credentials signs a server certificate for ip (where the forward
// listens) and ForwardServerName, and a client certificate naming
// execution.
func (a *ForwardAuthority) Credentials(execution string, ip net.IP) (*ForwardCredentials, error) {
	if execution == "" {
		return nil, errors.New("a forward needs its execution")
	}
	server, _, err := a.sign(pkix.Name{CommonName: ForwardServerName}, x509.ExtKeyUsageServerAuth, ip)
	if err != nil {
		return nil, err
	}
	_, client, err := a.sign(pkix.Name{CommonName: execution}, x509.ExtKeyUsageClientAuth, nil)
	if err != nil {
		return nil, err
	}
	return &ForwardCredentials{
		execution: execution,
		server:    server,
		pool:      a.pool,
		files:     map[string]string{ForwardCAFile: a.pem, ForwardCertFile: client},
	}, nil
}

// sign makes a key and a certificate for it signed by the CA, returned
// both as a tls.Certificate and as PEM (certificate, then key).
func (a *ForwardAuthority) sign(subject pkix.Name, usage x509.ExtKeyUsage, ip net.IP) (tls.Certificate, string, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      subject,
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(forwardValidity),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
	}
	if usage == x509.ExtKeyUsageServerAuth {
		tmpl.DNSNames = []string{ForwardServerName}
		if ip != nil {
			tmpl.IPAddresses = []net.IP{ip}
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, a.cert, &key.PublicKey, a.key)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	return pair, string(certPEM) + string(keyPEM), nil
}

func serial() *big.Int {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		panic(err)
	}
	return n
}

// Files are the run's half, by name, to write owner-only beside the port
// file: the CA's certificate and the execution's client certificate and
// key.
func (c *ForwardCredentials) Files() map[string]string {
	out := make(map[string]string, len(c.files))
	for k, v := range c.files {
		out[k] = v
	}
	return out
}

// Listen serves l with TLS 1.3, accepting only a client certificate the CA
// signed for the execution. A client in cleartext, without a certificate,
// or with another execution's fails its handshake.
func (c *ForwardCredentials) Listen(l net.Listener) net.Listener {
	return tls.NewListener(l, c.config())
}

func (c *ForwardCredentials) config() *tls.Config {
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{c.server},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    c.pool,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 || cs.PeerCertificates[0].Subject.CommonName != c.execution {
				return errors.New("the client certificate is not this execution's")
			}
			return nil
		},
	}
}

// DialForward reaches an execution's toolbelt forward as a run does: the
// port in portFile at host, over TLS 1.3, verifying the host's certificate
// for ForwardServerName against the CA in ForwardCAFile beside it and
// presenting the client certificate in ForwardCertFile. It never falls
// back to cleartext: missing files, a host that doesn't speak TLS or one
// whose certificate the CA didn't sign are errors.
func DialForward(ctx context.Context, portFile, host string) (net.Conn, error) {
	raw, err := os.ReadFile(portFile)
	if err != nil {
		return nil, fmt.Errorf("no toolbelt port: %v", err)
	}
	cfg, err := ForwardClientConfig(filepath.Dir(portFile))
	if err != nil {
		return nil, err
	}
	d := tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second}, Config: cfg}
	return d.DialContext(ctx, "tcp", net.JoinHostPort(host, strings.TrimSpace(string(raw))))
}

// ForwardClientConfig is the TLS config DialForward uses, from the CA and
// client certificate in dir, for a client that dials the forward itself.
func ForwardClientConfig(dir string) (*tls.Config, error) {
	ca, err := os.ReadFile(filepath.Join(dir, ForwardCAFile))
	if err != nil {
		return nil, fmt.Errorf("no toolbelt forward CA: %v", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("toolbelt forward CA %s holds no certificate", filepath.Join(dir, ForwardCAFile))
	}
	pair, err := os.ReadFile(filepath.Join(dir, ForwardCertFile))
	if err != nil {
		return nil, fmt.Errorf("no toolbelt forward client certificate: %v", err)
	}
	cert, err := tls.X509KeyPair(pair, pair)
	if err != nil {
		return nil, fmt.Errorf("toolbelt forward client certificate: %v", err)
	}
	return &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: pool, ServerName: ForwardServerName, Certificates: []tls.Certificate{cert}}, nil
}
