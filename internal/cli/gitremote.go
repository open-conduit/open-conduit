package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extension"
)

// gitRemote is git's remote helper for the toolbelt's git transport
// (extension.GitTransport): git runs it, through the alias
// remote-open-conduit, for a remote URL open-conduit::https://host/path,
// as `os git-remote <remote> <url>`. It opens a session for the repository
// on the host, which asks the operations serving git.credential for a
// credential and keeps it, then carries git's own protocol over the
// toolbelt: protocol v2 to fetch (each request one exchange), and a push's
// one exchange. The host signs every request in, so git gets no credential
// and neither does anything else in the run.
//
// The URL can be an SSH address too (extension.GitTransportSSHLayer), which
// the host signs in to over https.
//
// A repository no granted operation gives a credential for is reached
// directly, as git would without the transport: by git's own https helper,
// or over SSH. If that fails, git's user is told why there was no credential.
// A gate that holds the sign-in fails the command with what the gate said,
// which git prints for the agent.
func (t *toolbelt) gitRemote(args []string) int {
	if len(args) < 1 || len(args) > 2 {
		return t.usage("git-remote takes the remote and its URL, as git runs it")
	}
	repo := args[len(args)-1]
	if _, err := t.client(); err != nil {
		fmt.Fprintf(t.errOut, "os: %s\n", err)
		return 1
	}
	sess := &gitSession{t: t, repo: repo}
	if err := sess.open(); refusedAs(err, "git_no_credential") {
		return t.gitDirect(args, err)
	} else if err != nil {
		return t.gitFailed(repo, err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if c, err := t.client(); err == nil {
			_ = c.GitSessionEnd(ctx, sess.id)
		}
	}()
	return t.gitHelper(func(service string, in *bufio.Reader, out *bufio.Writer) int {
		g := &gitConn{t: t, session: sess, service: service, in: in, out: out}
		serve := g.push
		if service == "git-upload-pack" {
			serve = g.fetch
		}
		if err := serve(); err != nil {
			return t.gitFailed(repo, err)
		}
		return 0
	})
}

// gitHelper speaks git's remote helper protocol until git asks to connect to
// one of its two services, which connect then carries.
func (t *toolbelt) gitHelper(connect func(service string, in *bufio.Reader, out *bufio.Writer) int) int {
	in := bufio.NewReader(t.stdin)
	out := bufio.NewWriter(t.out)
	for {
		line, err := in.ReadString('\n')
		if err != nil && line == "" {
			return 0
		}
		line = strings.TrimSuffix(line, "\n")
		switch {
		case line == "":
			return 0
		case line == "capabilities":
			fmt.Fprint(out, "connect\n\n")
			_ = out.Flush()
		case strings.HasPrefix(line, "connect "):
			service := strings.TrimPrefix(line, "connect ")
			if service != "git-upload-pack" && service != "git-receive-pack" {
				fmt.Fprintf(t.errOut, "os: Open Conduit's git transport fetches and pushes; it doesn't carry %s\n", oneLine(service))
				return 1
			}
			fmt.Fprint(out, "\n")
			_ = out.Flush()
			return connect(service, in, out)
		default:
			fmt.Fprintf(t.errOut, "os: git-remote doesn't know the command %q\n", oneLine(line))
			return 1
		}
	}
}

// gitFailed tells git's user why its command failed.
func (t *toolbelt) gitFailed(repo string, err error) int {
	var api *client.Error
	if refusedAs(err, "git_sign_in_held") && errors.As(err, &api) {
		fmt.Fprintf(t.errOut, "os: no git sign-in yet: %s\n", oneLine(api.Message))
		return 1
	}
	if refusedAs(err, "git_push_refused") && errors.As(err, &api) {
		fmt.Fprintf(t.errOut, "os: the push was refused: %s\n", oneLine(api.Message))
		return 1
	}
	fmt.Fprintf(t.errOut, "os: git can't reach %s: %s\n", oneLine(repo), oneLine(gitCallError(err)))
	return 1
}

func refusedAs(err error, code string) bool {
	var api *client.Error
	return errors.As(err, &api) && api.Code == code
}

// gitSession is one git command's way to its repository, open on the host.
type gitSession struct {
	t        *toolbelt
	repo, id string
}

func (s *gitSession) open() error {
	return s.t.gitCall(func(ctx context.Context, c *client.Client) error {
		sess, err := c.GitSessionOpen(ctx, s.repo)
		s.id = sess.Session
		return err
	})
}

// use makes a request of the session. The daemon keeps sessions, with their
// credentials, only in memory, so one that restarted knows none: it says so
// before it does anything, and the request is made again of a new session.
func (s *gitSession) use(request func() error) error {
	err := request()
	if !refusedAs(err, "git_session_unknown") {
		return err
	}
	if err := s.open(); err != nil {
		return err
	}
	return request()
}

// gitTries is how many times gitCall makes a request the daemon doesn't
// answer.
const gitTries = 3

// gitTryContext bounds one of those tries; tests replace it.
var gitTryContext = func() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), callTimeout)
}

// errGitUnanswered is a request the daemon answered none of the tries of.
var errGitUnanswered = errors.New("no answer from the management endpoint")

// gitCall makes one of the requests before git's own exchange (opening the
// session, reading the advertisement) and makes it again when the daemon
// doesn't answer in time (a loaded host): neither changes the repository,
// and git has no way to ask again itself.
func (t *toolbelt) gitCall(request func(context.Context, *client.Client) error) error {
	for try := 1; ; try++ {
		err := t.withRecovery(context.Background(), func(c *client.Client) error {
			ctx, cancel := gitTryContext()
			defer cancel()
			return request(ctx, c)
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		if try == gitTries {
			return fmt.Errorf("%w in %d tries of %s each; nothing was sent to the repository, so run the git command again", errGitUnanswered, gitTries, callTimeout)
		}
		fmt.Fprintf(t.errOut, "os: no answer from Open Conduit within %s; trying again\n", callTimeout)
	}
}

// gitCallError is callError for git's requests, which have no request ID
// to retry with.
func gitCallError(err error) string {
	if errors.Is(err, errGitUnanswered) || errors.Is(err, errPushCut) || errors.Is(err, errPushUnsent) {
		return err.Error()
	}
	return callError(err)
}

// gitDirect has git reach a repository the toolbelt has no credential for
// directly, as it would without the transport. unsigned is the host's refusal
// of the credential, whose reason is printed when git can't: a public
// repository needs none, so nothing is said of one.
func (t *toolbelt) gitDirect(args []string, unsigned error) int {
	var code int
	if host, path, ok := extension.ParseGitSSHAddress(args[len(args)-1]); ok {
		code = t.gitHelper(func(service string, in *bufio.Reader, _ *bufio.Writer) int { return t.gitSSH(service, host, path, in) })
	} else {
		cmd := exec.Command("git", append([]string{"remote-https"}, args...)...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = t.stdin, t.out, t.errOut
		code = t.exitCode("git's https helper", cmd.Run())
	}
	var api *client.Error
	if code != 0 && errors.As(unsigned, &api) {
		fmt.Fprintf(t.errOut, "os: %s\n", oneLine(api.Message))
	}
	return code
}

// gitSSH connects git to a service of a repository over SSH, with the command
// git itself would run (sshCommand). git has no helper to hand this to that
// ends when ssh does (remote-ext waits on git, which waits on it).
func (t *toolbelt) gitSSH(service, host, path string, in io.Reader) int {
	argv := append(t.sshCommand(), "git@"+host, service+" '"+strings.ReplaceAll(path, "'", `'\''`)+"'")
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdout, cmd.Stderr = t.out, t.errOut
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return t.exitCode("ssh", err)
	}
	if err := cmd.Start(); err != nil {
		return t.exitCode("ssh", err)
	}
	// Not waited for: git keeps its side open until this process ends, which
	// is when ssh does.
	go func() {
		_, _ = io.Copy(stdin, in)
		_ = stdin.Close()
	}()
	return t.exitCode("ssh", cmd.Wait())
}

// sshCommand is the command git connects over SSH with: GIT_SSH_COMMAND or
// core.sshCommand, which a shell runs, else GIT_SSH, else ssh.
func (t *toolbelt) sshCommand() []string {
	shell := t.env.Getenv("GIT_SSH_COMMAND")
	if shell == "" {
		out, _ := exec.Command("git", "config", "--get", "core.sshCommand").Output()
		shell = strings.TrimSpace(string(out))
	}
	if shell != "" {
		return []string{"sh", "-c", shell + ` "$@"`, shell}
	}
	if program := t.env.Getenv("GIT_SSH"); program != "" {
		return []string{program}
	}
	return []string{"ssh"}
}

// exitCode is the exit code of a command, what, that ended with err. One that
// didn't run is reported.
func (t *toolbelt) exitCode(what string, err error) int {
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exit) && exit.ExitCode() > 0:
		return exit.ExitCode()
	case errors.As(err, &exit):
		return 1 // ended by a signal
	}
	fmt.Fprintf(t.errOut, "os: %s didn't run: %s\n", what, err)
	return 1
}

// gitConn is one service's connection, as git's connect gives it: git
// writes its side of the protocol to in and reads the repository's from
// out.
type gitConn struct {
	t       *toolbelt
	session *gitSession
	service string
	in      *bufio.Reader
	out     *bufio.Writer
}

// fetch carries git-upload-pack in protocol v2, whose requests each stand
// alone: the advertisement, then each request git sends (up to its flush)
// as one exchange, until git sends a bare flush or closes.
func (g *gitConn) fetch() error {
	const v2 = "version=2"
	if err := g.advertise(v2, true); err != nil {
		return err
	}
	for {
		req, err := readRequest(g.in)
		if errors.Is(err, io.EOF) && len(req) == 0 {
			return nil
		}
		if err != nil {
			return err
		}
		if string(req) == "0000" {
			return nil
		}
		// Each request stands alone and changes nothing, so it can be sent
		// again until some of its answer has reached git.
		body, err := g.exchange(v2, func() io.Reader { return bytes.NewReader(req) }, func(err error) error { return err })
		if err != nil {
			return err
		}
		if err := g.relay(body); err != nil {
			return err
		}
	}
}

// push carries git-receive-pack: the advertisement, then git's one
// request: its commands up to their flush, its push options when it
// negotiated them, and the pack git sends when a command isn't a delete,
// which ends when git closes its side.
func (g *gitConn) push() error {
	if err := g.advertise("", false); err != nil {
		return err
	}
	var head bytes.Buffer
	commands, pack, options := 0, false, false
	for first := true; ; first = false {
		raw, payload, err := readPkt(g.in)
		if errors.Is(err, io.EOF) && head.Len() == 0 {
			return nil
		}
		if err != nil {
			return err
		}
		head.Write(raw)
		if payload == nil {
			break
		}
		line := payload
		if i := bytes.IndexByte(line, 0); i >= 0 {
			if first {
				for _, c := range strings.Fields(string(line[i+1:])) {
					options = options || c == "push-options"
				}
			}
			line = line[:i]
		}
		f := strings.Fields(string(line))
		if len(f) == 3 && objectID(f[0]) && objectID(f[1]) {
			commands++
			pack = pack || strings.Trim(f[1], "0") != ""
		}
	}
	if commands == 0 {
		// Nothing to update: git sent only its flush.
		return nil
	}
	if options {
		for {
			raw, payload, err := readPkt(g.in)
			if err != nil {
				return err
			}
			head.Write(raw)
			if payload == nil {
				break
			}
		}
	}
	body := &packReader{r: g.in}
	send := func() io.Reader {
		if !pack {
			return io.MultiReader(bytes.NewReader(head.Bytes()))
		}
		return io.MultiReader(bytes.NewReader(head.Bytes()), body)
	}
	answer, err := g.exchange("", send, func(err error) error {
		switch {
		case errors.Is(err, client.ErrInterrupted):
			return errPushCut
		case body.read.Load() && (daemonAway(err) || authorityRecovering(err) || refusedAs(err, "git_session_unknown")):
			return errPushUnsent
		}
		return err
	})
	if err != nil {
		return err
	}
	if err := g.relay(answer); err != nil {
		return errPushCut
	}
	return nil
}

var (
	// errPushCut is a push whose answer was lost, which may have landed.
	errPushCut = errors.New("the connection to Open Conduit broke before the push was answered, so it may or may not have reached the repository: compare the branch with git ls-remote, and push again if it hasn't")
	// errPushUnsent is a push the host turned away once git had begun to send
	// its pack, which can't be read a second time.
	errPushUnsent = errors.New("the daemon restarted as the push began, and nothing reached the repository: push again")
)

// packReader is the pack git sends, noting when any of it has been read: from
// then on the push can't be sent again.
type packReader struct {
	r    io.Reader
	read atomic.Bool
}

func (p *packReader) Read(b []byte) (int, error) {
	p.read.Store(true)
	return p.r.Read(b)
}

// advertise relays the service's advertisement, without the "# service="
// header smart HTTP puts before it. With v2, the repository must answer in
// protocol v2: the transport carries no other fetch.
func (g *gitConn) advertise(protocol string, v2 bool) error {
	// Read whole before any of it reaches git, so a try that ends part way
	// leaves nothing behind.
	var refs []byte
	if err := g.session.use(func() error {
		return g.t.gitCall(func(ctx context.Context, c *client.Client) error {
			body, err := c.GitAdvertise(ctx, g.session.id, g.service, protocol)
			if err != nil {
				return err
			}
			defer body.Close()
			refs, err = io.ReadAll(body)
			return err
		})
	}); err != nil {
		return err
	}
	r := bufio.NewReader(bytes.NewReader(refs))
	raw, payload, err := readPkt(r)
	if err != nil {
		return fmt.Errorf("the repository's advertisement is unreadable: %w", err)
	}
	if bytes.HasPrefix(payload, []byte("# service=")) {
		if _, p, err := readPkt(r); err != nil || p != nil {
			return errors.New("the repository's advertisement is unreadable")
		}
		if raw, payload, err = readPkt(r); err != nil {
			return fmt.Errorf("the repository's advertisement is unreadable: %w", err)
		}
	}
	if v2 && strings.TrimSuffix(string(payload), "\n") != "version 2" {
		return errors.New("the repository doesn't speak git protocol v2, the only one Open Conduit's git transport fetches with")
	}
	g.out.Write(raw)
	if _, err := io.Copy(g.out, r); err != nil {
		return err
	}
	return g.out.Flush()
}

// exchange sends one request, whose body send gives afresh for each try, and
// returns the repository's answer. failed is asked of each error: it returns
// one that isn't tried again in place of one that would be, when the request
// can't be sent twice. A daemon that turns the request away does so before it
// reads the body (GitExchange), so even a push can wait for the next one.
func (g *gitConn) exchange(protocol string, send func() io.Reader, failed func(error) error) (body io.ReadCloser, err error) {
	err = g.session.use(func() error {
		return g.t.withRecovery(context.Background(), func(c *client.Client) (e error) {
			if body, e = c.GitExchange(context.Background(), g.session.id, g.service, protocol, send()); e != nil {
				return failed(e)
			}
			return nil
		})
	})
	return body, err
}

// relay copies the repository's answer to git.
func (g *gitConn) relay(body io.ReadCloser) error {
	defer body.Close()
	if _, err := io.Copy(g.out, body); err != nil {
		return err
	}
	return g.out.Flush()
}

// readRequest reads one protocol v2 request: pkt-lines up to and including
// its flush.
func readRequest(r *bufio.Reader) ([]byte, error) {
	var req bytes.Buffer
	for {
		raw, payload, err := readPkt(r)
		req.Write(raw)
		if err != nil {
			if errors.Is(err, io.EOF) && req.Len() > 0 {
				err = io.ErrUnexpectedEOF
			}
			return req.Bytes(), err
		}
		if payload == nil && string(raw) == "0000" {
			return req.Bytes(), nil
		}
	}
}

// readPkt reads one pkt-line: raw is it as sent, payload its data (nil for
// a flush, delim or response-end packet).
func readPkt(r *bufio.Reader) (raw, payload []byte, err error) {
	head := make([]byte, 4)
	if _, err := io.ReadFull(r, head); err != nil {
		return nil, nil, err
	}
	n, err := strconv.ParseUint(string(head), 16, 16)
	if err != nil {
		return nil, nil, errors.New("malformed pkt-line")
	}
	if n < 4 {
		if n == 3 {
			return nil, nil, errors.New("malformed pkt-line")
		}
		return head, nil, nil
	}
	raw = make([]byte, n)
	copy(raw, head)
	if _, err := io.ReadFull(r, raw[4:]); err != nil {
		return nil, nil, io.ErrUnexpectedEOF
	}
	return raw, raw[4:], nil
}

// objectID reports whether s is a hex object name (SHA-1 or SHA-256).
func objectID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

// oneLine keeps a message on one line.
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
}
