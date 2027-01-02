// Package cli provides the operator commands (RunOperator) and the execution
// toolbelt CLI used by os (RunToolbelt), both over the public local client.
package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/cli/upgrade"
)

// Env carries process inputs so operator commands are testable.
type Env struct {
	Getenv func(string) string
	Cwd    string
	// TUI runs the interactive history view; the open-conduit entrypoint
	// supplies it so the os toolbelt binary carries no terminal UI.
	TUI func(*client.Client) error
	// Web serves the browser view until interrupted; the open-conduit
	// entrypoint supplies it so the os toolbelt binary carries no web UI.
	Web func(WebRequest) error
	// Serve runs the daemon; only the open-conduit entrypoint supplies it.
	Serve func(ServeRequest) int
	// Stdin is the terminal input for interactive commands (default os.Stdin).
	Stdin io.Reader
	// Attach runs an attach command (default: with the terminal).
	Attach func(argv []string, dir string) error
	// ValidateConfig validates a config file offline against the daemon's
	// registrations; only the open-conduit entrypoint supplies it.
	ValidateConfig func(data []byte) ([]client.Detail, error)
	// ValidateConfigAt is ValidateConfig for a config file at path, so the
	// extension packages installed beside it (07-03) are known; it takes
	// precedence when set.
	ValidateConfigAt func(path string, data []byte) ([]client.Detail, error)
	// ConfigWarnings names what in the config is accepted but suspect: cmd:
	// secret references whose program is not found on the resolver's PATH,
	// settings that have no effect yet, and included folders that have gone.
	// path is the config file's. Only the open-conduit entrypoint supplies
	// it. Warnings never fail a check.
	ConfigWarnings func(path string, data []byte) []string
	// StoreSecret writes value to the keyring or the secrets file beside
	// configPath as the daemon's secret store does (store is keyring, file
	// or "" for the keyring with the file as fallback), under the daemon
	// policy OPEN_CONDUIT_POLICY names, and returns the reference that
	// reads it. Only the open-conduit entrypoint supplies it.
	StoreSecret func(ctx context.Context, configPath, name, value, store string) (ref string, fellBack bool, err error)
	// OfflineChecks are the doctor checks that need no daemon (the config,
	// its bindings, the agent CLIs); doctor runs them when no daemon is
	// reachable. Only the open-conduit entrypoint supplies it.
	OfflineChecks func(ctx context.Context, configPath string, data []byte) []client.Check
	// FilesystemCheck reports the state directory's filesystem, so doctor
	// can say why a daemon refuses to start on it. Only the open-conduit
	// entrypoint supplies it.
	FilesystemCheck func(stateDir string) client.Check
	// OwnershipCheck reports whether another installation has claimed the
	// stopped daemon's artifact store or event archive, so doctor can say
	// why it refuses to start; ok is false when it can't look. Only the
	// open-conduit entrypoint supplies it.
	OwnershipCheck func(ctx context.Context, stateDir string) (check client.Check, ok bool)
	// Extensions manages installed extension packages and runs the
	// conformance runner (07-03); only the open-conduit entrypoint
	// supplies it.
	Extensions *ExtensionOps
	// Setup starts a coding agent with the setup guide (init --with).
	Setup func(SetupRequest) int
	// Setups are the registered extensions' optional setup flows that
	// `init <type>` hosts; only the open-conduit entrypoint supplies them,
	// so this package never imports an extension.
	Setups []extension.Setup
	// Adapters is the registered integrations' catalog (`adapters`, the
	// config editor), with the packages discovery refused, which it lacks;
	// only the open-conduit entrypoint supplies it.
	Adapters func(configPath string) ([]Adapter, []error)
	// EditConfig runs the full-screen config editor and reports whether it
	// saved; only the open-conduit entrypoint supplies it (the os binary
	// carries no terminal UI).
	EditConfig func(EditRequest) (bool, error)
	// State runs the offline backup, restore, diagnosis and credential
	// recovery. Only the open-conduit entrypoint supplies it.
	State *StateOps
	// UsageNotice writes to w what the daemon's usage reports hold and how
	// to turn them off, unless stateDir's daemon has been announced already
	// or won't send any (off is its --no-telemetry); only the open-conduit
	// entrypoint supplies it.
	UsageNotice func(w io.Writer, stateDir string, off bool) error
	// Service runs the background service commands and doctor's service
	// check; only the open-conduit entrypoint supplies it.
	Service *ServiceHost
	// Updater checks for and installs releases (`upgrade`); only the
	// open-conduit entrypoint supplies it.
	Updater *upgrade.Updater
	// OpenURL, LookPath and RunCommand replace the setup host's browser
	// opener, PATH lookup and attached command runner (tests).
	OpenURL    func(string) error
	LookPath   func(string) (string, bool)
	RunCommand func(ctx context.Context, dir, name string, args ...string) error
	// Now and Sleep replace the clock `work wait` polls by (tests).
	Now   func() time.Time
	Sleep func(time.Duration)
}

type operator struct {
	out, errOut io.Writer
	env         Env
	endpoint    string
	tokenFile   string
	socket      string
	dataDir     string
	// profile is --profile: the named profile in the CLI's own config
	// (selectedProfile) its daemon calls use.
	profile string
	// caFile, clientCert and clientKey reach an https endpoint (tlsOptions).
	caFile, clientCert, clientKey string
	build                         string
	version                       string
	// stopped is the signal that ended an offline command (offline).
	stopped func() (stopSignal, bool)
}

func usageError(errOut io.Writer, msg string) int {
	fmt.Fprintf(errOut, "open-conduit: %s; use --help\n", msg)
	return 2
}

func defaultStateDir(env Env) string {
	if v := env.Getenv("XDG_STATE_HOME"); v != "" {
		return filepath.Join(v, "open-conduit")
	}
	return filepath.Join(env.Getenv("HOME"), ".local", "state", "open-conduit")
}
func (o *operator) abs(p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(o.env.Cwd, p)
}

// RunOperator dispatches operator commands through the public client only.
func RunOperator(version, commit string, args []string, env Env, out, errOut io.Writer) int {
	o := &operator{out: out, errOut: errOut, env: env, build: version + " (" + commit + ")", version: version}
	global := flag.NewFlagSet("open-conduit", flag.ContinueOnError)
	global.SetOutput(io.Discard)
	global.StringVar(&o.endpoint, "endpoint", "", "")
	global.StringVar(&o.tokenFile, "token-file", "", "")
	global.StringVar(&o.socket, "socket", "", "")
	global.StringVar(&o.dataDir, "data-dir", "", "")
	global.StringVar(&o.caFile, "ca-file", "", "")
	global.StringVar(&o.clientCert, "client-cert", "", "")
	global.StringVar(&o.clientKey, "client-key", "", "")
	global.StringVar(&o.profile, "profile", "", "")
	showVersion := global.Bool("version", false, "")
	if err := global.Parse(args); errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(out, operatorHelp)
		return 0
	} else if err != nil {
		fmt.Fprintln(errOut, "open-conduit: invalid global flag; open-conduit help flags lists them")
		return 2
	}
	rest := global.Args()
	if *showVersion && len(rest) == 0 {
		rest = []string{"version"}
	}
	if len(rest) == 0 {
		fmt.Fprint(out, operatorHelp)
		return 0
	}
	// help alone is the first screen, help flags the flags before a command,
	// and help COMMAND what COMMAND --help prints.
	if rest[0] == "help" {
		switch {
		case len(rest) == 1 || strings.HasPrefix(rest[1], "-"):
			fmt.Fprint(out, operatorHelp)
			return 0
		case rest[1] == "flags":
			fmt.Fprint(out, globalHelp)
			return 0
		}
		rest = append(rest[1:len(rest):len(rest)], "--help")
	}
	if *showVersion || rest[0] == "version" || rest[0] == "--version" {
		fmt.Fprintf(out, "open-conduit %s (%s)\n", version, commit)
		return 0
	}
	commands := map[string]func([]string) int{"health": o.health, "plan-usage": o.planUsage, "spend": o.spend, "quiescence": o.quiescence, "drain": o.drain, "portability": o.portability, "scopes": o.scopes, "work": o.work, "events": o.events, "executions": o.executions, "waits": o.waits, "artifacts": o.artifacts, "config": o.config, "auth": o.auth, "runs": o.runs, "doctor": o.doctor, "tui": o.tui, "web": o.web, "serve": o.serve, "claim": o.claim, "actions": o.actions, "init": o.init, "secret": o.secret, "adapters": o.adapters, "route": o.route, "backup": o.backup, "state": o.state, "extension": o.extension, "dev": o.dev, "try": o.try, "service": o.service, "container": o.container, "upgrade": o.selfUpgrade, "profile": o.profileCmd}
	cmd, ok := commands[rest[0]]
	if !ok {
		return unknownCommand(errOut, rest[0])
	}
	// Help never needs the daemon, whichever command asks for it.
	if helpRequested(rest[1:]) {
		o.printHelp(out, rest[0], rest[1:])
		return 0
	}
	// A command that needs a subcommand shows what it takes.
	if len(rest) == 1 && needsSubcommand[rest[0]] {
		fmt.Fprint(errOut, commandHelp(rest[0]))
		return 2
	}
	return cmd(rest[1:])
}

func (o *operator) stateDir() string {
	if o.dataDir != "" {
		return o.abs(o.dataDir)
	}
	if v := o.env.Getenv("OPEN_CONDUIT_DATA_DIR"); v != "" {
		return o.abs(v)
	}
	return defaultStateDir(o.env)
}
func (o *operator) tokenPath() string {
	if o.tokenFile != "" {
		return o.abs(o.tokenFile)
	}
	if v := o.env.Getenv("OPEN_CONDUIT_TOKEN_FILE"); v != "" {
		return o.abs(v)
	}
	return filepath.Join(o.stateDir(), "private", "operator.token")
}

func (o *operator) client() (*client.Client, client.TokenFile, error) {
	conn, err := o.connection()
	if err != nil {
		return nil, client.TokenFile{}, err
	}
	endpoint := conn.endpoint
	file, err := conn.token(o.env.Getenv)
	if err != nil {
		if conn.tokenEnv != "" {
			return nil, file, err
		}
		// A profile's token file is its daemon's, which may be remote:
		// name the profile, not the local daemon.
		if conn.tokenProfile != "" {
			return nil, file, fmt.Errorf("profile %s's token_file %s: %w", conn.tokenProfile, conn.tokenPath, err)
		}
		// The first serve writes the token: with none and nothing listening,
		// say the daemon has never run rather than that a file is missing.
		if _, statErr := os.Lstat(conn.tokenPath); errors.Is(statErr, os.ErrNotExist) {
			if !listening(endpoint) {
				return nil, file, &notRunningError{neverStarted: true}
			}
			return nil, file, fmt.Errorf("operator token file unavailable: %s does not exist, but a daemon is running at %s; pass that daemon's token with --token-file or OPEN_CONDUIT_TOKEN_FILE", conn.tokenPath, endpoint)
		}
		return nil, file, err
	}
	c, err := client.NewWithOptions(endpoint, file.Token, conn.tls)
	return c, file, err
}

// tlsOptions are how the CLI reaches an https endpoint: --ca-file (or
// OPEN_CONDUIT_CA_FILE, then the profile's ca_file) pins the CA its
// certificate must chain to, and --client-cert and --client-key
// (OPEN_CONDUIT_CLIENT_CERT and OPEN_CONDUIT_CLIENT_KEY, then the
// profile's client_cert and client_key) present a client certificate for
// mutual TLS. A Unix socket takes none: environment and profile values are
// ignored for one, and the client refuses flags given for one.
func (o *operator) tlsOptions(endpoint string, p *profile) client.Options {
	if p == nil {
		p = &profile{}
	}
	pick := func(flag, env, fromProfile string) string {
		if flag != "" {
			return o.abs(flag)
		}
		if !strings.HasPrefix(endpoint, "https://") {
			return ""
		}
		if v := o.env.Getenv(env); v != "" {
			return o.abs(v)
		}
		return fromProfile
	}
	return client.Options{CAFile: pick(o.caFile, "OPEN_CONDUIT_CA_FILE", p.CAFile), ClientCertFile: pick(o.clientCert, "OPEN_CONDUIT_CLIENT_CERT", p.ClientCert), ClientKeyFile: pick(o.clientKey, "OPEN_CONDUIT_CLIENT_KEY", p.ClientKey)}
}

// notRunningError reports that no daemon answers on the management endpoint.
type notRunningError struct{ neverStarted bool }

func (e *notRunningError) Error() string {
	if e.neverStarted {
		return "no Open Conduit daemon is running (it has never been started on this machine); start one with `open-conduit serve`"
	}
	return "no Open Conduit daemon is running; start one with `open-conduit serve`"
}

// listening reports whether something accepts connections on an endpoint:
// its Unix socket, or an https endpoint's host and port. An endpoint that
// does not parse is left to the client to report.
func listening(endpoint string) bool {
	network, addr := "unix", ""
	if u, err := client.ParseNetworkEndpoint(endpoint); err == nil {
		port := u.Port()
		if port == "" {
			port = "443"
		}
		network, addr = "tcp", net.JoinHostPort(u.Hostname(), port)
	} else if addr, err = client.ParseEndpoint(endpoint); err != nil {
		return true
	}
	conn, err := net.DialTimeout(network, addr, 2*time.Second)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// daemonDown reports whether err means no daemon is reachable at all: never
// started, or nothing listening on its socket.
func daemonDown(err error) (*notRunningError, bool) {
	var nr *notRunningError
	if errors.As(err, &nr) {
		return nr, true
	}
	if errors.Is(err, client.ErrUnreachable) && (errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED)) {
		return &notRunningError{}, true
	}
	return nil, false
}

// said is err as an operator is told it.
func said(err error) string {
	var api *client.Error
	if nr, ok := daemonDown(err); ok {
		return nr.Error()
	} else if message, ok := client.Starting(err); ok {
		return message
	} else if errors.As(err, &api) {
		return api.Error()
	}
	return err.Error()
}

func (o *operator) emit(v any, err error) int {
	if err != nil {
		if by, code := o.stoppedCode(); code != 0 {
			why := ": " + said(err)
			if err == context.Canceled || err == error(by) {
				why = "" // Only the signal again.
			}
			fmt.Fprintf(o.errOut, "open-conduit: %s before it finished%s\n", by, why)
			return code
		}
		fmt.Fprintf(o.errOut, "open-conduit: %s\n", said(err))
		return 1
	}
	enc := json.NewEncoder(o.out)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
	return 0
}

func ctx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 60*time.Second)
}

func randomKey() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return "cli-" + hex.EncodeToString(b)
}

type flags struct {
	fs     *flag.FlagSet
	values map[string]*string
}

func newFlags(name string, names ...string) *flags {
	f := &flags{fs: flag.NewFlagSet(name, flag.ContinueOnError), values: map[string]*string{}}
	f.fs.SetOutput(io.Discard)
	for _, n := range names {
		f.values[n] = f.fs.String(n, "", "")
	}
	// --scope and --scope-id name the same thing on every command.
	for n, alias := range map[string]string{"scope-id": "scope", "scope": "scope-id"} {
		if v, ok := f.values[n]; ok && f.values[alias] == nil {
			f.fs.StringVar(v, alias, "", "")
		}
	}
	return f
}
func (f *flags) get(n string) string { return *f.values[n] }

// given is the flags that were set, as arguments with their parsed values,
// leaving out the names in except.
func (f *flags) given(except ...string) []string {
	var out []string
	f.fs.Visit(func(g *flag.Flag) {
		if slices.Contains(except, g.Name) {
			return
		}
		if b, ok := g.Value.(interface{ IsBoolFlag() bool }); ok && b.IsBoolFlag() {
			// A boolean takes its value only after "=".
			out = append(out, "--"+g.Name+"="+g.Value.String())
			return
		}
		out = append(out, "--"+g.Name, g.Value.String())
	})
	return out
}

// repeated is a flag given once per value, in order (--artifacts-arg).
func (f *flags) repeated(n string) *[]string {
	var out []string
	f.fs.Func(n, "", func(v string) error { out = append(out, v); return nil })
	return &out
}

// parse permits flags before and after positional arguments.
func (f *flags) parse(args []string) ([]string, error) {
	var positional []string
	for {
		if err := f.fs.Parse(args); err != nil {
			return nil, err
		}
		args = f.fs.Args()
		if len(args) == 0 {
			return positional, nil
		}
		positional = append(positional, args[0])
		args = args[1:]
	}
}
func (f *flags) query(names ...string) url.Values {
	q := url.Values{}
	for _, n := range append(names, "limit", "cursor") {
		if v := *f.values[n]; v != "" {
			q.Set(strings.ReplaceAll(n, "-", "_"), v)
		}
	}
	return q
}
func (f *flags) key() string {
	if k := f.get("key"); k != "" {
		return k
	}
	return randomKey()
}
func (f *flags) payload() (*client.Payload, error) {
	schema, data := f.get("schema"), f.get("data")
	if schema == "" && data == "" {
		return nil, nil
	}
	if data != "" && !json.Valid([]byte(data)) {
		return nil, fmt.Errorf("--data must be JSON")
	}
	return &client.Payload{Schema: schema, Data: json.RawMessage(data)}, nil
}

// listOrGet implements "<noun> list|get" with shared filter flags. A list
// prints a table of columns (JSON field names, dotted for nested ones)
// unless --json asks for the records.
func (o *operator) listOrGet(args []string, filters, columns []string, list func(*client.Client, url.Values) (any, error), get func(*client.Client, string) (any, error)) int {
	if len(args) == 0 {
		return usageError(o.errOut, "missing subcommand")
	}
	f := newFlags(args[0], append(filters, "limit", "cursor")...)
	asJSON := f.fs.Bool("json", false, "")
	pos, err := f.parse(args[1:])
	if err != nil {
		return usageError(o.errOut, "invalid flag")
	}
	switch {
	case args[0] == "list" && len(pos) == 0:
	case args[0] == "get" && len(pos) == 1:
	default:
		return usageError(o.errOut, "expected list or get ID")
	}
	c, _, err := o.client()
	if err != nil {
		return o.emit(nil, err)
	}
	if args[0] == "get" {
		return o.emit(get(c, pos[0]))
	}
	v, err := list(c, f.query(filters...))
	if err != nil || *asJSON {
		return o.emit(v, err)
	}
	return o.table(v, columns)
}

func (o *operator) health(args []string) int {
	if len(args) != 0 {
		return usageError(o.errOut, "health takes no arguments")
	}
	c, _, err := o.client()
	if err != nil {
		return o.emit(nil, err)
	}
	cx, cancel := ctx()
	defer cancel()
	h, err := c.Health(cx)
	// The JSON is printed either way; the exit code is for a probe or a
	// script: 0 only when the daemon is ready.
	if code := o.emit(h, err); code != 0 || h.State == "ready" {
		return code
	}
	return 1
}

// quiescence prints what the daemon has in flight and when it next has
// something to do; it exits 0 only when it is quiescent, for a script or a
// service manager deciding whether to stop it. With stop, the daemon stops
// only if it is quiescent, exiting 0 once it is stopping; with last-stop,
// the stopped daemon's record says when it next has to be started.
func (o *operator) quiescence(args []string) int {
	const usage = "expected quiescence | quiescence stop | quiescence last-stop|release [--database-location LOC [--database-backend NAME] [--database-password-command PATH [--database-password-arg ARG]... | --database-password-file PATH]]"
	if len(args) > 0 && (args[0] == "last-stop" || args[0] == "release") {
		return o.lastStop(args[0] == "release", args[1:], usage)
	}
	if len(args) > 1 {
		return usageError(o.errOut, usage)
	}
	action := ""
	if len(args) == 1 {
		action = args[0]
	}
	switch action {
	case "", "stop":
	default:
		return usageError(o.errOut, usage)
	}
	c, _, err := o.client()
	if err != nil {
		return o.emit(nil, err)
	}
	cx, cancel := ctx()
	defer cancel()
	if action == "stop" {
		out, err := c.StopIfQuiescent(cx)
		if code := o.emit(out, err); code != 0 || out.Stopped {
			return code
		}
		return 1
	}
	q, err := c.Quiescence(cx)
	if code := o.emit(q, err); code != 0 || q.Quiescent {
		return code
	}
	return 1
}

// lastStop reads, offline, the record of the latest stop while quiescent:
// through the state directory, or with --database-location from the store
// alone. It exits 0 only when there is one and nothing has started since,
// and prints the document whenever it could read the store, so a script
// tells "no stop" (a document, exit 1) from a failure (none, exit 1). With
// release it releases that stop first, so the next start under
// --after-stop park runs, and exits 0 unless it failed: once the stop is
// released, or when there was nothing to release (no state, no stop, or a
// start since).
func (o *operator) lastStop(release bool, args []string, usage string) int {
	if o.env.State == nil || o.env.State.LastStop == nil || o.env.State.LastStopIn == nil || o.env.State.ReleaseStop == nil || o.env.State.ReleaseStopIn == nil {
		return usageError(o.errOut, "offline state commands are not available in this binary")
	}
	f := newFlags("quiescence last-stop", "database-backend", "database-location", "database-password-command", "database-password-file")
	passwordArgs := f.repeated("database-password-arg")
	if pos, err := f.parse(args); err != nil || len(pos) != 0 {
		return usageError(o.errOut, usage)
	}
	at := StoreLocation{Backend: f.get("database-backend"), Location: f.get("database-location"), Password: passwordSource(f.get("database-password-command"), o.abs(f.get("database-password-file")), *passwordArgs)}
	if at.Location == "" && (at.Backend != "" || at.Password != nil) {
		return usageError(o.errOut, "--database-backend and the password flags go with --database-location")
	}
	cx, cancel := o.offline()
	defer cancel()
	var r LastStop
	var err error
	switch {
	case release && at.Location != "":
		r, err = o.env.State.ReleaseStopIn(cx, at)
	case release:
		r, err = o.env.State.ReleaseStop(cx, o.stateDir())
	case at.Location != "":
		r, err = o.env.State.LastStopIn(cx, at)
	default:
		r, err = o.env.State.LastStop(cx, o.stateDir())
	}
	if release {
		return o.emit(r, err)
	}
	if code := o.emit(r, err); code != 0 || r.Stop != nil && r.StartedAfter == nil {
		return code
	}
	return 1
}

// drain begins a drain, or with status reads it and with end ends it. It
// exits 0 only once the state is safe to move, so a script can rerun it until
// then; ending a drain exits 0.
func (o *operator) drain(args []string) int {
	const usage = "expected drain [--reason TEXT] | drain status | drain end"
	action := ""
	if len(args) > 0 && (args[0] == "status" || args[0] == "end") {
		action, args = args[0], args[1:]
	}
	f := newFlags("drain", "reason")
	pos, err := f.parse(args)
	if err != nil || len(pos) != 0 || action != "" && f.get("reason") != "" {
		return usageError(o.errOut, usage)
	}
	c, _, err := o.client()
	if err != nil {
		return o.emit(nil, err)
	}
	cx, cancel := ctx()
	defer cancel()
	var status client.DrainStatus
	switch action {
	case "status":
		status, err = c.DrainStatus(cx)
	case "end":
		status, err = c.EndDrain(cx)
		return o.emit(status, err)
	default:
		status, err = c.BeginDrain(cx, f.get("reason"))
	}
	if code := o.emit(status, err); code != 0 || status.Safe {
		return code
	}
	return 1
}

// portability prints what is tied to this machine; it exits 0 only when
// nothing is and the daemon is drained.
func (o *operator) portability(args []string) int {
	if len(args) != 0 {
		return usageError(o.errOut, "portability takes no arguments")
	}
	c, _, err := o.client()
	if err != nil {
		return o.emit(nil, err)
	}
	cx, cancel := ctx()
	defer cancel()
	p, err := c.Portability(cx)
	if code := o.emit(p, err); code != 0 || p.Portable {
		return code
	}
	return 1
}

func (o *operator) scopes(args []string) int {
	if len(args) > 0 && args[0] == "reconcile" {
		return o.reconcileScope(args[1:])
	}
	return o.listOrGet(args, []string{"parent-id", "enabled"}, scopeColumns, func(c *client.Client, q url.Values) (any, error) {
		cx, cancel := ctx()
		defer cancel()
		return c.Scopes(cx, q)
	}, func(c *client.Client, id string) (any, error) {
		cx, cancel := ctx()
		defer cancel()
		return c.Scope(cx, id)
	})
}

// control runs a revisioned control on ID. Without --revision it acts on
// the current revision (current fetches it, refetching once if the record
// moved meanwhile); with it, only if that revision is still current.
func (o *operator) control(args []string, current func(c *client.Client, id string) (string, error), run func(c *client.Client, id, revision, reason, key string) (any, error)) int {
	f := newFlags("control", "revision", "reason", "key")
	pos, err := f.parse(args)
	if err != nil || len(pos) != 1 {
		return usageError(o.errOut, "expected ID [--revision N]")
	}
	c, _, err := o.client()
	if err != nil {
		return o.emit(nil, err)
	}
	key := f.key()
	return o.emit(withRevision(c, pos[0], f.get("revision"), current, func(rev string) (any, error) {
		return run(c, pos[0], rev, f.get("reason"), key)
	}))
}

// withRevision runs fn at revision, or, when revision is "", at the
// record's current one, fetching it again if a concurrent change made it
// stale before fn ran.
func withRevision(c *client.Client, id, revision string, current func(c *client.Client, id string) (string, error), fn func(rev string) (any, error)) (any, error) {
	if revision != "" {
		return fn(revision)
	}
	var (
		v   any
		err error
	)
	for attempt := 0; attempt < 3; attempt++ {
		var rev string
		if rev, err = current(c, id); err != nil {
			return nil, err
		}
		v, err = fn(rev)
		var api *client.Error
		if !errors.As(err, &api) || api.Code != "revision_conflict" {
			return v, err
		}
	}
	return v, err
}

func workRevision(c *client.Client, id string) (string, error) {
	cx, cancel := ctx()
	defer cancel()
	w, err := c.Work(cx, id)
	return w.Revision, err
}

func executionRevision(c *client.Client, id string) (string, error) {
	cx, cancel := ctx()
	defer cancel()
	e, err := c.Execution(cx, id)
	return e.Revision, err
}

func (o *operator) work(args []string) int {
	if len(args) == 0 {
		return usageError(o.errOut, "missing work subcommand")
	}
	switch args[0] {
	case "create":
		start := o.now()
		f := newFlags("create", "scope-id", "kind", "binding", "parent-id", "title", "text", "schema", "data", "key")
		f.fs.StringVar(f.values["key"], "idempotency-key", "", "")
		wait := f.fs.Bool("wait", false, "")
		w := addWaitFlags(f)
		pos, err := f.parse(args[1:])
		// With --wait, the command ends with the wait's exit codes, usage
		// included.
		usage := usageError
		if *wait || slices.Contains(args[1:], "--wait") {
			usage = func(_ io.Writer, msg string) int { return o.waitUsage(msg) }
		}
		if err != nil || len(pos) != 0 {
			return usage(o.errOut, "invalid work create flags")
		}
		if msg := w.check(); msg != "" || !*wait && (w.limit > 0 || *w.cancelOnTimeout || *w.acceptHandoff || *w.fails) {
			if msg == "" {
				msg = "--timeout, --cancel-on-timeout, --accept-handoff and --fail-fast need --wait"
			}
			return usage(o.errOut, msg)
		}
		p, err := f.payload()
		if err != nil {
			return usage(o.errOut, err.Error())
		}
		if title, text := f.get("title"), f.get("text"); title != "" || text != "" {
			if p != nil || f.get("schema") != "" {
				return usage(o.errOut, "--title and --text give a task, and --schema and --data any other payload: use one pair")
			}
			if p, err = taskPayload(title, text); err != nil {
				return usage(o.errOut, err.Error())
			}
			if f.get("kind") == "" {
				*f.values["kind"] = extension.KindOperatorTask
			}
		}
		c, _, err := o.client()
		if err != nil {
			if *wait {
				return o.waitFailed(clientError(err))
			}
			return o.emit(nil, err)
		}
		req := client.WorkRequest{ScopeID: f.get("scope-id"), Kind: f.get("kind"), Binding: f.get("binding"), ParentID: f.get("parent-id"), Context: p}
		if *wait {
			return o.workCreateWait(c, req, f.key(), w, start)
		}
		cx, cancel := ctx()
		defer cancel()
		return o.emit(c.CreateWork(cx, req, f.key()))
	case "wait":
		return o.workWait(args[1:])
	case "cancel":
		return o.control(args[1:], workRevision, func(c *client.Client, id, rev, reason, key string) (any, error) {
			cx, cancel := ctx()
			defer cancel()
			return c.CancelWork(cx, id, rev, reason, key)
		})
	case "retry":
		return o.control(args[1:], workRevision, func(c *client.Client, id, rev, reason, key string) (any, error) {
			cx, cancel := ctx()
			defer cancel()
			return c.RetryWork(cx, id, rev, reason, key)
		})
	case "interrupt":
		return o.control(args[1:], workRevision, func(c *client.Client, id, rev, reason, key string) (any, error) {
			cx, cancel := ctx()
			defer cancel()
			return c.InterruptWork(cx, id, rev, reason, key)
		})
	case "hold", "release", "rebind", "attach", "continuity", "erase":
		return o.workControl(args[0], args[1:])
	case "wake":
		f := newFlags("wake", "revision", "type", "delivery-id", "key-source", "key-external-id", "schema", "data", "key")
		pos, err := f.parse(args[1:])
		if err != nil || len(pos) != 1 {
			return usageError(o.errOut, "expected work wake ID with flags")
		}
		p, err := f.payload()
		if err != nil {
			return usageError(o.errOut, err.Error())
		}
		c, _, err := o.client()
		if err != nil {
			return o.emit(nil, err)
		}
		key := f.key()
		return o.emit(withRevision(c, pos[0], f.get("revision"), workRevision, func(rev string) (any, error) {
			cx, cancel := ctx()
			defer cancel()
			return c.Wake(cx, pos[0], client.WakeRequest{ExpectedRevision: rev, Type: f.get("type"), DeliveryID: f.get("delivery-id"), Data: p, CorrelationKey: &client.Key{Source: f.get("key-source"), ExternalID: f.get("key-external-id")}}, key)
		}))
	}
	return o.listOrGet(args, []string{"scope-id", "state", "kind", "parent-id"}, workColumns, func(c *client.Client, q url.Values) (any, error) {
		cx, cancel := ctx()
		defer cancel()
		return c.Works(cx, q)
	}, func(c *client.Client, id string) (any, error) {
		cx, cancel := ctx()
		defer cancel()
		return c.Work(cx, id)
	})
}

func (o *operator) events(args []string) int {
	if len(args) > 0 && args[0] == "chain" {
		if len(args) != 2 {
			return usageError(o.errOut, "expected events chain ID")
		}
		c, _, err := o.client()
		if err != nil {
			return o.emit(nil, err)
		}
		cx, cancel := ctx()
		defer cancel()
		return o.emit(c.EventChain(cx, args[1]))
	}
	if len(args) > 0 && (args[0] == "skip" || args[0] == "reroute") {
		sub := args[0]
		f := newFlags(sub, "reason", "key")
		pos, err := f.parse(args[1:])
		if err != nil || len(pos) != 1 {
			return usageError(o.errOut, "expected events "+sub+" ID [--reason TEXT]")
		}
		c, _, err := o.client()
		if err != nil {
			return o.emit(nil, err)
		}
		cx, cancel := ctx()
		defer cancel()
		if sub == "skip" {
			return o.emit(c.SkipEvent(cx, pos[0], f.get("reason"), f.key()))
		}
		return o.emit(c.RerouteEvent(cx, pos[0], f.get("reason"), f.key()))
	}
	if len(args) > 0 && args[0] == "emit" {
		f := newFlags("emit", "scope-id", "type", "delivery-id", "work-id", "causation-id", "schema", "data", "key", "key-source", "key-external-id")
		pos, err := f.parse(args[1:])
		if err != nil || len(pos) != 0 || (f.get("key-source") == "") != (f.get("key-external-id") == "") {
			return usageError(o.errOut, "invalid events emit flags")
		}
		var correlation *client.Key
		if f.get("key-source") != "" {
			correlation = &client.Key{Source: f.get("key-source"), ExternalID: f.get("key-external-id")}
		}
		p, err := f.payload()
		if err != nil {
			return usageError(o.errOut, err.Error())
		}
		c, _, err := o.client()
		if err != nil {
			return o.emit(nil, err)
		}
		cx, cancel := ctx()
		defer cancel()
		return o.emit(c.SubmitEvent(cx, client.EventRequest{ScopeID: f.get("scope-id"), Type: f.get("type"), DeliveryID: f.get("delivery-id"), WorkID: f.get("work-id"), CausationID: f.get("causation-id"), CorrelationKey: correlation, Data: p}, f.key()))
	}
	return o.listOrGet(args, []string{"scope-id", "work-id", "type", "after-sequence"}, eventColumns, func(c *client.Client, q url.Values) (any, error) {
		cx, cancel := ctx()
		defer cancel()
		return c.Events(cx, q)
	}, func(c *client.Client, id string) (any, error) {
		cx, cancel := ctx()
		defer cancel()
		return c.EventWithRoute(cx, id)
	})
}

func (o *operator) executions(args []string) int {
	if len(args) > 0 && args[0] == "cancel" {
		return o.control(args[1:], executionRevision, func(c *client.Client, id, rev, reason, key string) (any, error) {
			cx, cancel := ctx()
			defer cancel()
			return c.CancelExecution(cx, id, rev, reason, key)
		})
	}
	return o.listOrGet(args, []string{"scope-id", "work-id", "state"}, executionColumns, func(c *client.Client, q url.Values) (any, error) {
		cx, cancel := ctx()
		defer cancel()
		return c.Executions(cx, q)
	}, func(c *client.Client, id string) (any, error) {
		cx, cancel := ctx()
		defer cancel()
		return c.Execution(cx, id)
	})
}

func (o *operator) waits(args []string) int {
	return o.listOrGet(args, []string{"scope-id", "work-id", "execution-id", "state"}, waitColumns, func(c *client.Client, q url.Values) (any, error) {
		cx, cancel := ctx()
		defer cancel()
		return c.Waits(cx, q)
	}, func(c *client.Client, id string) (any, error) {
		cx, cancel := ctx()
		defer cancel()
		return c.Wait(cx, id)
	})
}

func (o *operator) artifacts(args []string) int {
	if len(args) > 0 && args[0] == "cat" {
		f := newFlags("cat", "range")
		pos, err := f.parse(args[1:])
		if err != nil || len(pos) != 1 {
			return usageError(o.errOut, "expected artifacts cat ID")
		}
		c, _, err := o.client()
		if err != nil {
			return o.emit(nil, err)
		}
		cx, cancel := ctx()
		defer cancel()
		if err = c.ArtifactContent(cx, pos[0], f.get("range"), o.out); err != nil {
			return o.emit(nil, err)
		}
		return 0
	}
	if len(args) == 0 || args[0] != "list" {
		return usageError(o.errOut, "expected artifacts list or cat ID")
	}
	f := newFlags("list", "work-id", "execution-id", "kind", "limit", "cursor")
	asJSON := f.fs.Bool("json", false, "")
	if pos, err := f.parse(args[1:]); err != nil || len(pos) != 0 {
		return usageError(o.errOut, "invalid artifacts list flags")
	}
	c, _, err := o.client()
	if err != nil {
		return o.emit(nil, err)
	}
	cx, cancel := ctx()
	defer cancel()
	page, err := c.Artifacts(cx, f.query("work-id", "execution-id", "kind"))
	if err != nil || *asJSON {
		return o.emit(page, err)
	}
	return o.table(page, artifactColumns)
}

func (o *operator) config(args []string) int {
	const configUsage = "expected config check|path|show|get|set|unset|include|edit (local file), config validate|apply FILE|export [FILE] (running daemon) or config export|apply --offline FILE (daemon stopped)"
	if len(args) == 0 {
		return usageError(o.errOut, configUsage)
	}
	if args[0] == "edit" {
		return o.editConfig(args[1:])
	}
	if code, ok := o.localConfig(args); ok {
		return code
	}
	if offline, rest := cutOffline(args); offline {
		return o.offlineConfig(args[0], rest)
	}
	if args[0] == "export" {
		return o.exportConfig(args[1:])
	}
	f := newFlags(args[0], "generation", "key")
	pos, err := f.parse(args[1:])
	if args[0] != "validate" && args[0] != "apply" {
		return usageError(o.errOut, configUsage)
	}
	if err != nil || len(pos) != 1 {
		return usageError(o.errOut, "expected config "+args[0]+" FILE")
	}
	data, err := os.ReadFile(o.abs(pos[0]))
	if err != nil {
		return o.emit(nil, fmt.Errorf("config file unreadable"))
	}
	if !json.Valid(data) {
		return o.emit(nil, fmt.Errorf("config file is not valid JSON"))
	}
	c, _, err := o.client()
	if err != nil {
		return o.emit(nil, err)
	}
	cx, cancel := ctx()
	defer cancel()
	switch args[0] {
	case "validate":
		return o.emit(c.ValidateConfig(cx, data))
	case "apply":
		// Without --generation, apply over whatever is current; with it,
		// only if that generation is still current (compare-and-swap).
		generation := f.get("generation")
		if generation == "" {
			current, err := c.Config(cx)
			if err != nil {
				return o.emit(nil, err)
			}
			generation = current.Generation
		}
		v, err := c.ValidateConfig(cx, data)
		if err != nil {
			return o.emit(nil, err)
		}
		o.sayEnds("This apply", MovedWork{v.EndsWork, v.UnheardWork})
		return o.emit(c.ApplyConfigText(cx, data, v.CandidateHash, generation, f.key()))
	}
	return usageError(o.errOut, configUsage)
}

// sayEnds prints the unfinished Work that apply, a phrase naming one, ends, and
// that it leaves without news it follows. It prints nothing when there is none.
func (o *operator) sayEnds(apply string, works MovedWork) {
	if len(works.Ends) > 0 {
		fmt.Fprintf(o.errOut, "%s ends %d unfinished Work, because it moves the entry each came from to another scope:\n", apply, len(works.Ends))
	}
	for _, w := range works.Ends {
		fmt.Fprintf(o.errOut, "  %s in scope %s (from %s)\n", w.WorkID, w.ScopeID, w.Source)
	}
	if len(works.Unheard) > 0 {
		fmt.Fprintf(o.errOut, "%s leaves %d unfinished Work without news it follows, because it moves the entry that reads it to another scope. Each goes on, and is told:\n", apply, len(works.Unheard))
	}
	for _, w := range works.Unheard {
		fmt.Fprintf(o.errOut, "  %s in scope %s (no longer hears from %s)\n", w.WorkID, w.ScopeID, w.Source)
	}
}

func (o *operator) auth(args []string) int {
	if len(args) == 0 {
		return usageError(o.errOut, "missing auth subcommand")
	}
	switch args[0] {
	case "recover":
		if len(args) != 1 {
			return usageError(o.errOut, "auth recover takes no arguments")
		}
		return o.recoverOperator()
	case "rotate":
		if len(args) != 1 {
			return usageError(o.errOut, "auth rotate takes no arguments")
		}
		conn, err := o.connection()
		if err != nil {
			return o.emit(nil, err)
		}
		if conn.tokenEnv == "OPEN_CONDUIT_TOKEN" {
			// The replacement could only be printed or written to a file,
			// and the old token, still in the secret store, would stop working.
			return o.emit(nil, fmt.Errorf("auth rotate replaces the credential in a token file, but this one came from OPEN_CONDUIT_TOKEN; unset it and pass the token file with --token-file or OPEN_CONDUIT_TOKEN_FILE"))
		}
		if conn.tokenEnv != "" {
			return o.emit(nil, fmt.Errorf("the profile's token comes from %s, which auth rotate cannot rewrite; rotate it where it is issued, or use a token_file", conn.tokenEnv))
		}
		c, file, err := o.client()
		if err != nil {
			return o.emit(nil, err)
		}
		cx, cancel := ctx()
		defer cancel()
		replacement, err := c.Rotate(cx, file.TokenID)
		if err != nil {
			return o.emit(nil, err)
		}
		if err = writePrivateJSON(conn.tokenPath, replacement); err != nil {
			return o.emit(nil, fmt.Errorf("rotation committed but the credential file could not be saved; stop the daemon and run open-conduit auth recover"))
		}
		return o.emit(map[string]string{"token_id": replacement.TokenID}, nil)
	case "revoke":
		f := newFlags("revoke", "reason", "key")
		pos, err := f.parse(args[1:])
		if err != nil || len(pos) != 1 {
			return usageError(o.errOut, "expected auth revoke TOKEN_ID")
		}
		c, _, err := o.client()
		if err != nil {
			return o.emit(nil, err)
		}
		cx, cancel := ctx()
		defer cancel()
		return o.emit(c.Revoke(cx, pos[0], f.get("reason"), f.key()))
	case "operators":
		if len(args) != 1 {
			return usageError(o.errOut, "auth operators takes no arguments")
		}
		c, _, err := o.client()
		if err != nil {
			return o.emit(nil, err)
		}
		cx, cancel := ctx()
		defer cancel()
		return o.emit(c.Operators(cx))
	case "add":
		f := newFlags("add", "out", "role", "grants", "ttl", "act-for")
		forHost := f.fs.Bool("for-host", false, "")
		pos, err := f.parse(args[1:])
		if err != nil || len(pos) != 1 || f.get("out") == "" {
			return usageError(o.errOut, "expected auth add NAME --out FILE [--role admin|configure|operate|view] [--grants SCOPE=ROLE,...] [--ttl DURATION] [--act-for KIND] [--for-host]")
		}
		grants, ok := parseGrants(f.get("grants"))
		if !ok {
			return usageError(o.errOut, "--grants takes SCOPE=ROLE pairs separated by commas, each role view, operate or configure, for example team-a=operate,team-b=view")
		}
		role := f.get("role")
		if role == "" && len(grants) == 0 {
			role = "operate"
		}
		out := o.abs(f.get("out"))
		// Never overwrite: the file may be someone's live credential.
		if _, err := os.Lstat(out); err == nil {
			return o.emit(nil, fmt.Errorf("%s already exists; choose another --out", out))
		}
		if info, err := os.Stat(filepath.Dir(out)); err != nil || !info.IsDir() {
			return o.emit(nil, fmt.Errorf("--out must be in an existing directory"))
		}
		c, _, err := o.client()
		if err != nil {
			return o.emit(nil, err)
		}
		cx, cancel := ctx()
		defer cancel()
		file, err := c.IssueOperator(cx, client.OperatorRequest{Name: pos[0], Role: role, Grants: grants, TTL: f.get("ttl"), ActFor: f.get("act-for"), ForHost: *forHost})
		if err != nil {
			return o.emit(nil, err)
		}
		if err = writePrivateJSON(out, client.TokenFile{TokenID: file.TokenID, Token: file.Token}); err != nil {
			return o.emit(nil, fmt.Errorf("operator %s was added but its token file could not be saved; revoke %s with auth revoke and add it again", pos[0], file.TokenID))
		}
		added := map[string]any{"name": pos[0], "role": role, "token_id": file.TokenID, "token_file": out}
		if len(grants) > 0 {
			added["grants"] = grants
		}
		if file.ExpiresAt != "" {
			added["expires_at"] = file.ExpiresAt
		}
		if v := f.get("act-for"); v != "" {
			added["act_for"] = v
		}
		if *forHost {
			added["for_host"] = true
		}
		return o.emit(added, nil)
	case "issuers":
		if len(args) != 1 {
			return usageError(o.errOut, "auth issuers takes no arguments")
		}
		c, _, err := o.client()
		if err != nil {
			return o.emit(nil, err)
		}
		cx, cancel := ctx()
		defer cancel()
		return o.emit(c.Issuers(cx))
	case "issuer":
		if len(args) < 2 {
			return usageError(o.errOut, "expected auth issuer set|remove ID")
		}
		switch args[1] {
		case "set":
			f := newFlags("issuer set", "type", "config", "groups", "grants")
			pos, err := f.parse(args[2:])
			if err != nil || len(pos) != 1 || f.get("type") == "" {
				return usageError(o.errOut, "expected auth issuer set ID --type TYPE [--config JSON] [--groups JSON] [--grants JSON]")
			}
			config := json.RawMessage(`{}`)
			if v := f.get("config"); v != "" {
				if !json.Valid([]byte(v)) {
					return usageError(o.errOut, "--config must be a JSON object")
				}
				config = json.RawMessage(v)
			}
			groups := map[string]string{}
			if v := f.get("groups"); v != "" {
				if json.Unmarshal([]byte(v), &groups) != nil {
					return usageError(o.errOut, `--groups must be a JSON object of group to role, for example {"platform":"admin"}`)
				}
			}
			var grants []client.GroupGrant
			if v := f.get("grants"); v != "" {
				if json.Unmarshal([]byte(v), &grants) != nil {
					return usageError(o.errOut, `--grants must be a JSON array of {group, scope, role}, for example [{"group":"team-a-oncall","scope":"team-a","role":"operate"}]`)
				}
			}
			c, _, err := o.client()
			if err != nil {
				return o.emit(nil, err)
			}
			cx, cancel := ctx()
			defer cancel()
			return o.emit(c.PutIssuer(cx, client.Issuer{ID: pos[0], Type: f.get("type"), Config: config, Groups: groups, Grants: grants}))
		case "remove":
			if len(args) != 3 {
				return usageError(o.errOut, "expected auth issuer remove ID")
			}
			c, _, err := o.client()
			if err != nil {
				return o.emit(nil, err)
			}
			cx, cancel := ctx()
			defer cancel()
			return o.emit(map[string]string{"id": args[2]}, c.DeleteIssuer(cx, args[2]))
		}
		return usageError(o.errOut, "expected auth issuer set|remove ID")
	}
	return usageError(o.errOut, "expected auth rotate|revoke|recover|operators|add|issuers|issuer")
}

// parseGrants reads --grants: SCOPE=ROLE pairs separated by commas. The
// daemon checks the roles and scopes; this checks only the shape.
func parseGrants(v string) ([]client.Grant, bool) {
	if v == "" {
		return nil, true
	}
	var out []client.Grant
	for _, pair := range strings.Split(v, ",") {
		scope, role, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if !ok || scope == "" || role == "" {
			return nil, false
		}
		out = append(out, client.Grant{Scope: scope, Role: role})
	}
	return out, true
}

func writePrivateJSON(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writePrivateFile(path, append(b, '\n'))
}

// writePrivateFile replaces path with b, mode 0600, atomically and durably.
func writePrivateFile(path string, b []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".token-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err = tmp.Chmod(0o600); err == nil {
		if _, err = tmp.Write(b); err == nil {
			err = tmp.Sync()
		}
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// exportConfig writes the running daemon's active generation as config file
// text to FILE (the daemon's config file when omitted; - prints it), for
// when the file is gone or out of step. Secret references are written as
// reference text, never values. It never replaces an existing file.
func (o *operator) exportConfig(args []string) int {
	f := newFlags("export", "file")
	pos, err := f.parse(args)
	if err != nil || len(pos) > 1 || len(pos) == 1 && f.get("file") != "" {
		return usageError(o.errOut, "expected config export [FILE]")
	}
	path := f.get("file")
	if len(pos) == 1 {
		path = pos[0]
	}
	c, _, err := o.client()
	if err != nil {
		return o.emit(nil, err)
	}
	cx, cancel := ctx()
	defer cancel()
	out, err := c.ExportConfig(cx)
	if err != nil {
		return o.emit(nil, err)
	}
	if path == "-" {
		_, _ = io.WriteString(o.out, out.ConfigText)
		return 0
	}
	if path == "" {
		path = out.Path
	}
	path = o.abs(path)
	if _, err := os.Stat(path); err == nil {
		return o.emit(nil, fmt.Errorf("%s exists; export to another file (or - to print it), or move it aside first", path))
	}
	if err = writePrivate(path, []byte(out.ConfigText)); err != nil {
		return o.emit(nil, fmt.Errorf("could not write %s: %w", path, err))
	}
	fmt.Fprintf(o.out, "wrote generation %s (%s) to %s\n", out.Generation, out.Hash, path)
	return 0
}
