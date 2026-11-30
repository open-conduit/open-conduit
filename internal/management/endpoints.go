package management

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// Endpoints gives each execution its own toolbelt endpoint in a host-owned
// run directory, StateDir/runs/<key>/:
//
//   - toolbelt.sock serves only that execution's toolbelt calls
//     (Server.ExecutionHandler);
//   - token/token holds its current toolbelt credential, written then
//     renamed inside token/, so a directory mount sees a rotated token;
//   - execution names the execution, so a restarted daemon can tell which
//     run directories belong to terminal executions.
//
// When the run directory's socket path would pass the platform limit, the
// socket goes in an owner-only directory keyed by execution under a short
// root (/tmp/open-conduit-<uid>) instead; the token stays in the run dir.
type Endpoints struct {
	root, short string
	handler     func(domain.ID) http.Handler

	mu     sync.Mutex
	served map[domain.ID]*endpoint
	// forward is the CA the toolbelt forwards are served under, made on
	// the first ServeTCP and kept only in memory.
	forward *extension.ForwardAuthority
	// listen listens for a forward (net.Listen; a test stands in for an
	// address the machine doesn't have).
	listen func(network, addr string) (net.Listener, error)
}

type endpoint struct {
	dir, socket string
	srv         *http.Server
	// tcp serves the same handler on a port over mutual TLS, for a
	// container's gateway that can't reach the socket (ServeTCP).
	tcp *http.Server
	// forward is the material ServeTCP wrote beside the socket, without
	// the token (ForwardMaterial).
	forward extension.ForwardMaterial
}

const (
	endpointSocket = "toolbelt.sock"
	endpointTokens = "token"
	endpointToken  = "token"
	endpointID     = "execution"
	// endpointPort, beside the socket, names the port ServeTCP serves on.
	endpointPort = extension.ForwardPortFile
)

// NewEndpoints prepares StateDir/runs. The caller must hold the daemon lock.
// handler returns the toolbelt-only handler for one execution; short
// overrides the fallback socket root (empty uses /tmp/open-conduit-<uid>).
func NewEndpoints(_ *Lock, stateDir, short string, handler func(domain.ID) http.Handler) (*Endpoints, error) {
	if !filepath.IsAbs(stateDir) || handler == nil {
		return nil, errors.New("endpoints need an absolute state directory and a handler")
	}
	if short == "" {
		short = fmt.Sprintf("/tmp/open-conduit-%d", os.Getuid())
	}
	root := filepath.Join(stateDir, "runs")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	if err := checkPrivateDir(root); err != nil {
		return nil, err
	}
	return &Endpoints{root: root, short: short, handler: handler, served: map[domain.ID]*endpoint{}, listen: net.Listen}, nil
}

// endpointKey is short so the socket path fits the platform limit; the run
// directory's execution file resolves the rare collision.
func endpointKey(id domain.ID) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:8])
}

// Dir is the execution's run directory.
func (e *Endpoints) Dir(id domain.ID) string { return filepath.Join(e.root, endpointKey(id)) }

// TokenFile is the file Serve keeps the execution's current toolbelt
// token in.
func (e *Endpoints) TokenFile(id domain.ID) string {
	return filepath.Join(e.Dir(id), endpointTokens, endpointToken)
}

// Socket is the path of the execution's served socket, "" while it is not
// served.
func (e *Endpoints) Socket(id domain.ID) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if ep := e.served[id]; ep != nil {
		return ep.socket
	}
	return ""
}

// ShortRoot is the root of the fallback socket directories, which every
// execution's socket may be in.
func (e *Endpoints) ShortRoot() string { return e.short }

// Serve writes the execution's current token into its token directory and
// serves its socket, if it is not served already. It returns the endpoint
// (unix:///…) and the token file. Every claim, recovery and resume calls it
// with that attempt's fresh token, so a restarted daemon serves the socket
// again for an adopted attempt and the token is rotated in place.
func (e *Endpoints) Serve(_ context.Context, id domain.ID, token string) (string, string, error) {
	if id == "" || token == "" || strings.ContainsAny(token, "\n\x00") {
		return "", "", errors.New("toolbelt endpoint needs an execution and a token")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	dir := e.Dir(id)
	if err := e.claim(dir, id); err != nil {
		return "", "", err
	}
	tokens := filepath.Join(dir, endpointTokens)
	file := filepath.Join(tokens, endpointToken)
	if err := writePrivate(file, []byte(token+"\n")); err != nil {
		return "", "", err
	}
	if ep := e.served[id]; ep != nil {
		return "unix://" + ep.socket, file, nil
	}
	socket, err := e.socketPath(id, dir)
	if err != nil {
		return "", "", err
	}
	l, err := listenUnix(socket)
	if err != nil {
		return "", "", fmt.Errorf("toolbelt socket %s: %w", socket, err)
	}
	ep := &endpoint{dir: dir, socket: socket, srv: &http.Server{Handler: e.handler(id), ReadHeaderTimeout: 5 * time.Second}}
	go func() { _ = ep.srv.Serve(l) }()
	e.served[id] = ep
	return "unix://" + socket, file, nil
}

// endpointFiles, in the token directory, holds the files extensions'
// run layers carry (extension.RunLayer), one directory per extension.
const endpointFiles = "files"

// FilesDir is the directory of the files an extension's run layer carries
// for the execution: a directory under the execution's token directory,
// which every executor already lets the run read at the same path (it
// holds the token file the run reads). It is "" when the execution has no
// token directory, as a run without a toolbelt has none.
func (e *Endpoints) FilesDir(id domain.ID, extension string) string {
	tokens := filepath.Join(e.Dir(id), endpointTokens)
	if st, err := os.Stat(tokens); err != nil || !st.IsDir() || extension == "" || strings.ContainsAny(extension, "/\\") || extension == "." || extension == ".." {
		return ""
	}
	return filepath.Join(tokens, endpointFiles, extension)
}

// WriteFiles replaces the files in dir (a FilesDir) with files, each
// owner-only and written whole.
func WriteFiles(dir string, files map[string]string) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if len(files) == 0 {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for name, content := range files {
		if name != filepath.Base(name) || name == "." || name == ".." {
			return fmt.Errorf("run file %q is not a file name", name)
		}
		if err := writePrivate(filepath.Join(dir, name), []byte(content)); err != nil {
			return err
		}
	}
	return nil
}

// ServeTCP also serves the execution's served socket's handler on a port
// of its own at host (a loopback or private IP the provider named), for a
// container whose gateway can't reach a host socket. It is always mutual
// TLS (extension.ForwardAuthority): beside the socket it writes the port
// in toolbelt.port, the address in toolbelt.host, the CA's certificate and
// the execution's client certificate and key, where the gateway reads them
// for each connection (ForwardMaterial gives the same to a provider that
// delivers them to a run on another machine),
// and it accepts only a client that verifies and presents that
// certificate. A port already served is kept. Calls are still authorised
// by the execution's token; Close and Shutdown stop it with the socket.
func (e *Endpoints) ServeTCP(id domain.ID, host string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	ep := e.served[id]
	if ep == nil {
		return "", errors.New("the execution's toolbelt is not served")
	}
	if ep.tcp != nil {
		return ep.tcp.Addr, nil
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return "", fmt.Errorf("toolbelt port: %q is not an IP address", host)
	}
	if e.forward == nil {
		ca, err := extension.NewForwardAuthority()
		if err != nil {
			return "", fmt.Errorf("toolbelt forward CA: %w", err)
		}
		e.forward = ca
	}
	creds, err := e.forward.Credentials(string(id), ip)
	if err != nil {
		return "", fmt.Errorf("toolbelt forward certificate: %w", err)
	}
	dir := filepath.Dir(ep.socket)
	l, err := e.listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		return "", fmt.Errorf("toolbelt port: %w", err)
	}
	_, port, _ := net.SplitHostPort(l.Addr().String())
	files := creds.Files()
	m := extension.ForwardMaterial{Host: ip.String(), Port: port, CA: files[extension.ForwardCAFile], Client: files[extension.ForwardCertFile]}
	// The port file last: a client reading the files between two writes
	// finds the old port, which nothing serves, rather than a new port
	// under the old CA.
	for _, name := range []string{extension.ForwardCAFile, extension.ForwardCertFile, extension.ForwardHostFile, endpointPort} {
		if err := writePrivate(filepath.Join(dir, name), []byte(m.Files()[name])); err != nil {
			l.Close()
			return "", err
		}
	}
	ep.forward = m
	// A failed handshake (a scan, a client in cleartext) is refused, not
	// logged; everything else the server logs (a handler's panic, an
	// accept error) goes where the socket's does.
	ep.tcp = &http.Server{Addr: l.Addr().String(), Handler: e.handler(id), ReadHeaderTimeout: 5 * time.Second, ErrorLog: quietHandshakes(log.Default())}
	go func(srv *http.Server) { _ = srv.Serve(creds.Listen(l)) }(ep.tcp)
	return ep.tcp.Addr, nil
}

// ForwardMaterial is the execution's forward as ServeTCP serves it, with
// its current token: what a provider whose runs share no filesystem with
// the host delivers to the run (extension.ContainerForwardDeliverer). ok is
// false while no forward is served for it.
func (e *Endpoints) ForwardMaterial(id domain.ID) (extension.ForwardMaterial, bool, error) {
	e.mu.Lock()
	ep := e.served[id]
	var m extension.ForwardMaterial
	if ep != nil && ep.tcp != nil {
		m = ep.forward
	}
	e.mu.Unlock()
	if m.Port == "" {
		return extension.ForwardMaterial{}, false, nil
	}
	token, err := os.ReadFile(e.TokenFile(id))
	if err != nil {
		return extension.ForwardMaterial{}, false, fmt.Errorf("the execution's token: %w", err)
	}
	m.Token = strings.TrimSpace(string(token))
	return m, true, nil
}

// handshakeError is how net/http logs a connection whose TLS handshake
// failed.
const handshakeError = "http: TLS handshake error"

// quietHandshakes logs to base's writer, with its prefix and flags, all
// but failed TLS handshakes.
func quietHandshakes(base *log.Logger) *log.Logger {
	return log.New(handshakeFilter{base.Writer()}, base.Prefix(), base.Flags())
}

// handshakeFilter drops each log line about a failed TLS handshake; the
// logger writes one whole line per Write.
type handshakeFilter struct{ w io.Writer }

func (f handshakeFilter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(handshakeError)) {
		return len(p), nil
	}
	return f.w.Write(p)
}

// claim makes the owner-only run directory and its token directory, and
// refuses one that names another execution.
func (e *Endpoints) claim(dir string, id domain.ID) error {
	if err := os.MkdirAll(filepath.Join(dir, endpointTokens), 0o700); err != nil {
		return err
	}
	for _, d := range []string{dir, filepath.Join(dir, endpointTokens)} {
		if err := checkPrivateDir(d); err != nil {
			return err
		}
	}
	b, err := os.ReadFile(filepath.Join(dir, endpointID))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return writePrivate(filepath.Join(dir, endpointID), []byte(id))
	case err != nil:
		return err
	case string(b) != string(id):
		return fmt.Errorf("run directory %s belongs to another execution", dir)
	}
	return nil
}

// socketPath is the run directory's socket, or a short owner-only directory
// keyed by execution when that path is too long for a Unix socket.
func (e *Endpoints) socketPath(id domain.ID, dir string) (string, error) {
	socket := filepath.Join(dir, endpointSocket)
	if len(socket) <= maxSocketPath {
		return socket, nil
	}
	short := filepath.Join(e.short, endpointKey(id), endpointSocket)
	if !filepath.IsAbs(short) || len(short) > maxSocketPath {
		return "", fmt.Errorf("toolbelt socket path %s is longer than the platform's %d-byte limit, and so is the fallback %s; use a shorter state directory", socket, maxSocketPath, short)
	}
	for _, d := range []string{e.short, filepath.Dir(short)} {
		if err := os.Mkdir(d, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return "", fmt.Errorf("toolbelt socket directory %s: %w", d, err)
		}
		if err := checkPrivateDir(d); err != nil {
			return "", fmt.Errorf("toolbelt socket directory %s: %w", d, err)
		}
	}
	return short, nil
}

// Close stops serving the execution's socket and removes its run directory
// (and its fallback socket directory). Its token is revoked already: an
// execution's tokens never outlive its authority.
func (e *Endpoints) Close(id domain.ID) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.close(id)
}

func (e *Endpoints) close(id domain.ID) error {
	if ep := e.served[id]; ep != nil {
		_ = ep.srv.Close()
		if ep.tcp != nil {
			_ = ep.tcp.Close()
		}
		delete(e.served, id)
	}
	short := filepath.Join(e.short, endpointKey(id))
	if info, err := os.Lstat(short); err == nil && info.IsDir() && checkPrivateDir(short) == nil {
		_ = os.RemoveAll(short)
	}
	return os.RemoveAll(e.Dir(id))
}

// Reconcile closes every endpoint, served or only left on disk by an earlier
// daemon, whose execution live does not report as nonterminal.
func (e *Endpoints) Reconcile(live func([]domain.ID) (map[domain.ID]bool, error)) error {
	_, err := e.reconcile(live)
	return err
}

// ForgetRuns removes the run directories (and fallback socket
// directories) in stateDir/runs whose execution keep does not report,
// offline: an in-place restore calls it for the executions the restored
// database doesn't know. It returns the executions whose directories it
// removed. The caller must hold the daemon lock.
func ForgetRuns(lock *Lock, stateDir string, keep func([]domain.ID) (map[domain.ID]bool, error)) ([]domain.ID, error) {
	if _, err := os.Lstat(filepath.Join(stateDir, "runs")); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	e, err := NewEndpoints(lock, stateDir, "", func(domain.ID) http.Handler { return http.NotFoundHandler() })
	if err != nil {
		return nil, err
	}
	return e.reconcile(keep)
}

func (e *Endpoints) reconcile(live func([]domain.ID) (map[domain.ID]bool, error)) ([]domain.ID, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	ids := map[domain.ID]bool{}
	for id := range e.served {
		ids[id] = true
	}
	entries, err := os.ReadDir(e.root)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if b, err := os.ReadFile(filepath.Join(e.root, entry.Name(), endpointID)); err == nil && len(b) > 0 {
			ids[domain.ID(b)] = true
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	list := make([]domain.ID, 0, len(ids))
	for id := range ids {
		list = append(list, id)
	}
	sort.Slice(list, func(i, j int) bool { return list[i] < list[j] })
	keep, err := live(list)
	if err != nil {
		return nil, err
	}
	var errs []error
	var closed []domain.ID
	for _, id := range list {
		if !keep[id] {
			if err := e.close(id); err != nil {
				errs = append(errs, err)
			} else {
				closed = append(closed, id)
			}
		}
	}
	return closed, errors.Join(errs...)
}

// Shutdown stops serving every socket and keeps the run directories: the
// next daemon serves them again when it adopts their attempts.
func (e *Endpoints) Shutdown(ctx context.Context) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for id, ep := range e.served {
		_ = ep.srv.Shutdown(ctx)
		if ep.tcp != nil {
			_ = ep.tcp.Shutdown(ctx)
		}
		delete(e.served, id)
	}
}

// writePrivate writes a 0600 file through a temporary file in the same
// directory and a rename, so a reader never sees a partial credential.
func writePrivate(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
