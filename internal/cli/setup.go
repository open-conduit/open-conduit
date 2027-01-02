package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	goruntime "runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/charmbracelet/x/term"
	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extension"
)

// Setup (03-05; extension-owned since 04-02): `init <type>` hosts the
// optional extension.Setup of a registered extension. Core supplies only the
// setup host (prompts, opening a URL, the secret store, the run of a helper
// command), merges the result into the local config file and validates it
// offline against the daemon's registrations before saving; a running daemon
// changes only through `config apply`. Nothing here knows any service.

// SetupRequest starts a coding agent with the setup guide (`init --with`).
type SetupRequest struct {
	Agent, ConfigPath, StateDir, Cwd string
}

var (
	scopeIDPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)
)

func (o *operator) configPath(flag string) string {
	if flag != "" {
		return o.abs(flag)
	}
	if v := o.env.Getenv("OPEN_CONDUIT_CONFIG"); v != "" {
		return o.abs(v)
	}
	return defaultConfigPath(o.env)
}

func toNode(v any) *node {
	b, _ := json.Marshal(v)
	n, _ := parseNode(b)
	return n
}

// MergeSetup merges a setup result into a config document (nil starts a new
// one). A connection whose id already exists is kept; an existing scope with
// the result's id is replaced only with force. Key order and untouched text
// of the existing document are preserved.
func MergeSetup(doc []byte, r extension.SetupResult, force bool) ([]byte, error) {
	var root *node
	if len(bytes.TrimSpace(doc)) == 0 {
		root, _ = parseNode([]byte(`{"version": 1, "settings": {"concurrency": 2}, "connections": [], "scopes": []}`))
	} else {
		var err error
		if root, err = parseNode(doc); err != nil || root.kind != 'o' {
			return nil, fmt.Errorf("existing config is not a JSON object")
		}
	}
	for _, k := range []string{"connections", "scopes"} {
		if root.field(k) == nil {
			_ = root.set([]string{k}, toNode([]any{}))
		}
	}
	id := func(raw json.RawMessage) (*node, string, error) {
		n, err := parseNode(raw)
		if err != nil || n.kind != 'o' {
			return nil, "", fmt.Errorf("setup returned an invalid object")
		}
		var v struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &v) != nil || !scopeIDPattern.MatchString(v.ID) {
			return nil, "", fmt.Errorf("setup returned an object without a valid id")
		}
		return n, v.ID, nil
	}
	conns := root.field("connections")
	for _, raw := range r.Connections {
		n, cid, err := id(raw)
		if err != nil {
			return nil, err
		}
		if _, ok := conns.index(cid); !ok {
			conns.arr = append(conns.arr, n)
		}
	}
	if len(r.Scope) == 0 {
		return root.bytes(), nil
	}
	scope, sid, err := id(r.Scope)
	if err != nil {
		return nil, err
	}
	scopes := root.field("scopes")
	if i, ok := scopes.index(sid); ok {
		if !force {
			return nil, fmt.Errorf("scope %s already exists; choose --scope or pass --force to replace it", sid)
		}
		scopes.arr[i] = scope
	} else {
		scopes.arr = append(scopes.arr, scope)
	}
	return root.bytes(), nil
}

// writePrivate writes data atomically with owner-only permissions.
func writePrivate(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err = tmp.Chmod(0o600); err == nil {
		if _, err = tmp.Write(data); err == nil {
			err = tmp.Sync()
		}
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// validate checks a candidate offline; problems are printed as pointer,
// code and remedy (like `config validate`).
func (o *operator) validate(path string, data []byte) bool {
	if !json.Valid(data) {
		fmt.Fprintln(o.errOut, "open-conduit: config is not valid JSON")
		return false
	}
	o.warnConfig(path, data)
	if o.env.ValidateConfig == nil && o.env.ValidateConfigAt == nil {
		return true
	}
	details, err := o.validateConfig(path, data)
	if err != nil {
		fmt.Fprintf(o.errOut, "open-conduit: config could not be validated: %s\n", err)
		return false
	}
	for _, d := range details {
		fmt.Fprintf(o.errOut, "  %s  %s  %s\n", d.Path, d.Code, d.Message)
	}
	return len(details) == 0
}

// warnConfig prints the entrypoint's warnings about the config (a cmd:
// program not on the resolver's PATH, a setting with no effect); they never
// fail it.
func (o *operator) warnConfig(path string, data []byte) {
	if o.env.ConfigWarnings == nil {
		return
	}
	for _, w := range o.env.ConfigWarnings(path, data) {
		fmt.Fprintf(o.errOut, "open-conduit: warning: %s\n", w)
	}
}

// splitInitFlags removes the host's own flags (--config, --force, --dry-run,
// --with) wherever they appear; everything else belongs to the extension.
func splitInitFlags(args []string) (config, with string, force, dry bool, rest []string, err error) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		name, value, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if !strings.HasPrefix(a, "-") || a == "-" || a == "--" {
			rest = append(rest, a)
			continue
		}
		switch name {
		case "force", "dry-run":
			b := true
			if hasValue {
				if b, err = strconv.ParseBool(value); err != nil {
					return
				}
			}
			if name == "force" {
				force = b
			} else {
				dry = b
			}
		case "config", "with":
			if !hasValue {
				if i+1 >= len(args) {
					err = fmt.Errorf("--%s needs a value", name)
					return
				}
				i++
				value = args[i]
			}
			if name == "config" {
				config = value
			} else {
				with = value
			}
		default:
			rest = append(rest, a)
		}
	}
	return
}

func (o *operator) setups(configPath string) []extension.Setup {
	out := append([]extension.Setup(nil), o.env.Setups...)
	if o.env.Extensions != nil && o.env.Extensions.Setups != nil {
		out = append(out, o.env.Extensions.Setups(configPath, o.stateDir())...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SetupInfo().Type < out[j].SetupInfo().Type })
	return out
}

// initWidth is the widest line init's help prints: it is among the first
// things a newcomer reads, often in an 80-column terminal.
const initWidth = 80

func (o *operator) listSetups(w io.Writer, configPath string) {
	fmt.Fprint(w, `Usage: open-conduit init TYPE [flags]
       open-conduit init --with EXECUTOR

init TYPE adds one scope to the config: where work comes from, the agent that
does it and what that agent may do. init --with starts an executor's CLI on the
setup guide, to set it up with you (--with claude, --with codex, --with agy).

Types (from the registered extensions):
`)
	list := o.setups(configPath)
	if len(list) == 0 {
		fmt.Fprintln(w, "  none: no registered extension offers setup")
		return
	}
	column := 0
	for _, s := range list {
		column = max(column, len(s.SetupInfo().Type))
	}
	for _, s := range list {
		info := s.SetupInfo()
		fmt.Fprint(w, wrapHelp(fmt.Sprintf("  %-*s  ", column, info.Type), strings.Repeat(" ", column+4), info.Summary, initWidth))
	}
	fmt.Fprintf(w, "\nTo see what a type's flags do: open-conduit init TYPE --help, for example\n  open-conduit init %s --help\n", list[0].SetupInfo().Type)
}

// hostSetupFlags are the flags init itself takes, whatever the type.
var hostSetupFlags = []extension.SetupFlag{
	{Name: "config", Value: "PATH", Summary: "the config file to add the scope to; left out, it is the one open-conduit config path prints"},
	{Name: "force", Summary: "replace a scope that has the same ID"},
	{Name: "dry-run", Summary: "print the config it would save, and save nothing"},
}

// initHelp is `init --help` (every setup) or `init TYPE --help` (that
// setup's usage and flags).
func (o *operator) initHelp(w io.Writer, args []string) {
	configFlag, _, _, _, rest, _ := splitInitFlags(args)
	path := o.configPath(configFlag)
	for _, a := range rest {
		if strings.HasPrefix(a, "-") || a == "help" {
			continue
		}
		for _, s := range o.setups(path) {
			info := s.SetupInfo()
			if info.Type != a {
				continue
			}
			fmt.Fprint(w, wrapHelp("Usage: ", "         ", "open-conduit init "+a+" "+info.Usage+" [--config PATH] [--force] [--dry-run]", initWidth))
			fmt.Fprint(w, "\n"+wrapHelp("", "", info.Summary, initWidth)+"\n")
			if len(info.Flags) > 0 {
				printSetupFlags(w, info.Flags)
				fmt.Fprintln(w, "\nFlags every type takes:")
			}
			printSetupFlags(w, hostSetupFlags)
			return
		}
		break
	}
	o.listSetups(w, path)
}

// printSetupFlags lists flags with what each does, starting the text on the
// next line when a flag is too long to share one with it.
func printSetupFlags(w io.Writer, flags []extension.SetupFlag) {
	const column = 26
	indent := strings.Repeat(" ", column)
	for _, f := range flags {
		lead := "  " + strings.TrimSpace("--"+f.Name+" "+f.Value)
		if n := utf8.RuneCountInString(lead); n <= column-2 {
			lead += strings.Repeat(" ", column-n)
		} else {
			fmt.Fprintln(w, lead)
			lead = indent
		}
		fmt.Fprint(w, wrapHelp(lead, indent, f.Summary, initWidth))
	}
}

func (o *operator) init(args []string) int {
	configFlag, with, force, dry, rest, err := splitInitFlags(args)
	if err != nil {
		return usageError(o.errOut, "invalid init flags")
	}
	path := o.configPath(configFlag)
	if with != "" {
		if o.env.Setup == nil {
			fmt.Fprintln(o.errOut, "open-conduit: init --with is not available in this binary")
			return 1
		}
		return o.env.Setup(SetupRequest{Agent: with, ConfigPath: path, StateDir: o.stateDir(), Cwd: o.env.Cwd})
	}
	if len(rest) == 0 {
		o.listSetups(o.out, path)
		return 0
	}
	if strings.HasPrefix(rest[0], "-") {
		o.listSetups(o.errOut, path)
		return usageError(o.errOut, "init needs a TYPE first, for example init github")
	}
	var setup extension.Setup
	for _, s := range o.setups(path) {
		if s.SetupInfo().Type == rest[0] {
			setup = s
		}
	}
	if setup == nil {
		o.listSetups(o.errOut, path)
		return usageError(o.errOut, fmt.Sprintf("no registered extension offers setup %q", rest[0]))
	}
	existing, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return o.emit(nil, fmt.Errorf("config file unreadable"))
	}
	host := &setupHost{o: o, config: existing, configPath: path, dry: dry}
	result, err := setup.Setup(context.Background(), host, rest[1:])
	if errors.Is(err, extension.ErrSetupUsage) {
		return usageError(o.errOut, strings.TrimPrefix(err.Error(), extension.ErrSetupUsage.Error()+": "))
	}
	if err != nil {
		return o.emit(nil, fmt.Errorf("init %s: %w", rest[0], err))
	}
	out, err := MergeSetup(existing, result, force)
	if err != nil {
		return o.emit(nil, err)
	}
	if !o.validate(path, out) {
		fmt.Fprintln(o.errOut, "open-conduit: not saved; nothing changed")
		return 1
	}
	if dry {
		_, _ = o.out.Write(out)
		return 0
	}
	if err = writePrivate(path, out); err != nil {
		return o.emit(nil, fmt.Errorf("could not save the config"))
	}
	fmt.Fprintf(o.out, "Saved %s\n\n", path)
	for _, line := range result.Summary {
		fmt.Fprintf(o.out, "  %s\n", line)
	}
	if len(result.Next) > 0 {
		fmt.Fprintln(o.out, "\nNext:")
		for _, line := range result.Next {
			fmt.Fprintf(o.out, "  %s\n", line)
		}
	}
	if existing != nil {
		fmt.Fprintf(o.out, "A running daemon, even after a restart, keeps its stored configuration until you run: open-conduit config apply %s (or, if the stored configuration no longer validates, adopts this file when it next starts)\n", path)
	}
	return 0
}

// setupHost is the terminal host of an extension setup.
type setupHost struct {
	o          *operator
	config     []byte
	configPath string
	dry        bool
	reader     *bufio.Reader
}

func (h *setupHost) Printf(format string, args ...any) { fmt.Fprintf(h.o.errOut, format, args...) }
func (h *setupHost) Config() []byte                    { return h.config }
func (h *setupHost) Cwd() string                       { return h.o.env.Cwd }
func (h *setupHost) StateDir() string                  { return h.o.stateDir() }
func (h *setupHost) DryRun() bool                      { return h.dry }

func (h *setupHost) stdin() io.Reader {
	if h.o.env.Stdin != nil {
		return h.o.env.Stdin
	}
	return os.Stdin
}

// readLine reads one answer; a terminal does not echo a secret.
func (h *setupHost) readLine(secret bool) (string, error) {
	in := h.stdin()
	if file, ok := in.(*os.File); ok && secret && term.IsTerminal(file.Fd()) {
		b, err := term.ReadPassword(file.Fd())
		fmt.Fprintln(h.o.errOut)
		return string(b), err
	}
	if h.reader == nil {
		h.reader = bufio.NewReader(io.LimitReader(in, 1<<20))
	}
	line, err := h.reader.ReadString('\n')
	if err != nil && (!errors.Is(err, io.EOF) || line == "") {
		if errors.Is(err, io.EOF) {
			return "", extension.ErrSetupNoInput
		}
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func (h *setupHost) Prompt(question string, p extension.Prompt) (string, error) {
	if p.Default != "" && !p.Secret {
		fmt.Fprintf(h.o.errOut, "%s [%s]: ", question, p.Default)
	} else {
		fmt.Fprintf(h.o.errOut, "%s: ", question)
	}
	answer, err := h.readLine(p.Secret)
	if err != nil {
		if errors.Is(err, extension.ErrSetupNoInput) && p.Default != "" {
			return p.Default, nil
		}
		return "", err
	}
	if p.Secret {
		fmt.Fprintln(h.o.errOut)
	}
	if strings.TrimSpace(answer) == "" {
		return p.Default, nil
	}
	return strings.TrimSpace(answer), nil
}

func (h *setupHost) Choose(question string, options []string) (int, error) {
	if len(options) == 0 {
		return -1, errors.New("nothing to choose from")
	}
	fmt.Fprintln(h.o.errOut, question)
	for i, opt := range options {
		fmt.Fprintf(h.o.errOut, "  %d) %s\n", i+1, opt)
	}
	for tries := 0; tries < 3; tries++ {
		answer, err := h.Prompt("Choose a number", extension.Prompt{Default: "1"})
		if err != nil {
			return -1, err
		}
		if n, err := strconv.Atoi(answer); err == nil && n >= 1 && n <= len(options) {
			return n - 1, nil
		}
		fmt.Fprintf(h.o.errOut, "Enter a number from 1 to %d.\n", len(options))
	}
	return -1, errors.New("no valid choice")
}

func (h *setupHost) OpenURL(url string) error {
	fmt.Fprintf(h.o.errOut, "Opening %s\n", url)
	if h.o.env.OpenURL != nil {
		return h.o.env.OpenURL(url)
	}
	name := pageOpener()
	if _, err := exec.LookPath(name); err != nil {
		fmt.Fprintln(h.o.errOut, "No browser opener found: open the URL above yourself.")
		return nil
	}
	return exec.Command(name, url).Run()
}

func (h *setupHost) StoreSecret(name, value string) (string, error) {
	if !scopeIDPattern.MatchString(name) {
		return "", errors.New("secret names match [a-z][a-z0-9_-]*")
	}
	if h.dry {
		return "keyring:" + name, nil
	}
	return h.o.storeSecret(name, value, "", h.configPath)
}

func (h *setupHost) LookPath(name string) (string, bool) {
	if h.o.env.LookPath != nil {
		return h.o.env.LookPath(name)
	}
	p, err := exec.LookPath(name)
	return p, err == nil
}

func (h *setupHost) Run(ctx context.Context, dir, name string, args ...string) error {
	if h.o.env.RunCommand != nil {
		return h.o.env.RunCommand(ctx, dir, name, args...)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Stdin, cmd.Stdout, cmd.Stderr = h.stdin(), h.o.errOut, h.o.errOut
	return cmd.Run()
}

func (o *operator) secretsPath(flag string) string {
	return filepath.Join(filepath.Dir(o.configPath(flag)), "secrets.json")
}

// keyringStore stores a secret in the platform keyring under the
// open-conduit service. The value travels on stdin, never in arguments.
var keyringStore = func(name, value string) error {
	switch goruntime.GOOS {
	case "darwin":
		cmd := exec.Command("/usr/bin/security", "-i")
		cmd.Stdin = strings.NewReader(fmt.Sprintf("add-generic-password -U -s open-conduit -a %s -X %s\n", name, hex.EncodeToString([]byte(value))))
		return cmd.Run()
	case "linux":
		cmd := exec.Command("secret-tool", "store", "--label=open-conduit "+name, "service", "open-conduit", "account", name)
		cmd.Stdin = strings.NewReader(value)
		return cmd.Run()
	}
	return errors.New("no platform keyring")
}

// secret stores one secret value read from stdin (a terminal line, or all
// of piped input) in the store --store names, else settings.secret_store's,
// and prints the reference to put in secret_refs (storeSecret). The value
// is never echoed, logged or taken as an argument.
func (o *operator) secret(args []string) int {
	if len(args) == 0 {
		return usageError(o.errOut, "expected secret set NAME | secret path")
	}
	f := newFlags(args[0], "store", "config")
	pos, err := f.parse(args[1:])
	if err != nil {
		return usageError(o.errOut, "invalid secret flags")
	}
	switch args[0] {
	case "path":
		fmt.Fprintln(o.out, o.secretsPath(f.get("config")))
		return 0
	case "set":
	default:
		return usageError(o.errOut, "expected secret set NAME | secret path")
	}
	if len(pos) != 1 || !scopeIDPattern.MatchString(pos[0]) {
		return usageError(o.errOut, "secret set takes one NAME matching [a-z][a-z0-9_-]*")
	}
	name, store := pos[0], f.get("store")
	if store != "" && !scopeIDPattern.MatchString(store) {
		return usageError(o.errOut, "--store is keyring, file or a writable provider scheme such as aws-sm")
	}
	stdin := o.env.Stdin
	if stdin == nil {
		stdin = os.Stdin
	}
	fmt.Fprintf(o.errOut, "Enter the value for %s, then press Enter (input is read from stdin and never shown again):\n", name)
	var line string
	if file, ok := stdin.(*os.File); ok && term.IsTerminal(file.Fd()) {
		// A terminal does not echo the value.
		b, err := term.ReadPassword(file.Fd())
		fmt.Fprintln(o.errOut)
		if err != nil {
			return o.emit(nil, errors.New("could not read the value"))
		}
		line = string(b)
	} else {
		// Piped input is read whole, so a multi-line value such as a
		// GitHub App's PEM private key (`secret set NAME < key.pem`)
		// survives intact.
		read, err := io.ReadAll(io.LimitReader(stdin, 64<<10))
		if err != nil {
			return o.emit(nil, errors.New("could not read the value"))
		}
		line = string(read)
	}
	value := strings.TrimRight(line, "\r\n")
	if value == "" {
		return usageError(o.errOut, "empty value; nothing stored")
	}
	ref, err := o.storeSecret(name, value, store, f.get("config"))
	if err != nil {
		return o.emit(nil, err)
	}
	return o.emit(map[string]string{"reference": ref}, nil)
}

// localConfig implements the file-level config commands; ok is false for
// subcommands that go to the daemon.
func (o *operator) localConfig(args []string) (int, bool) {
	switch args[0] {
	case "path", "show", "check", "get", "set", "unset":
	case "include":
		return o.includeConfig(args[1:]), true
	default:
		return 0, false
	}
	f := newFlags(args[0], "file")
	pos, err := f.parse(args[1:])
	if err != nil {
		return usageError(o.errOut, "invalid config flags"), true
	}
	path := o.configPath(f.get("file"))
	if args[0] == "path" {
		fmt.Fprintln(o.out, path)
		return 0, true
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return o.emit(nil, fmt.Errorf("no config at %s; create one with open-conduit init, or write the running daemon's with open-conduit config export", path)), true
	}
	root, err := parseNode(data)
	if err != nil || root.kind != 'o' {
		return o.emit(nil, fmt.Errorf("config is not a JSON object")), true
	}
	switch args[0] {
	case "show":
		root.redact()
		_, _ = o.out.Write(root.bytes())
		return 0, true
	case "check":
		if !o.validate(path, data) {
			return 1, true
		}
		o.checkEnds(path, data)
		fmt.Fprintln(o.out, "valid")
		return 0, true
	case "get":
		if len(pos) != 1 {
			return usageError(o.errOut, "expected config get POINTER"), true
		}
		parts, err := pointer(pos[0])
		if err != nil {
			return usageError(o.errOut, err.Error()), true
		}
		n, err := root.lookup(parts)
		if err != nil {
			return o.emit(nil, err), true
		}
		n.redact()
		_, _ = o.out.Write(n.bytes())
		return 0, true
	}
	var parts []string
	switch {
	case args[0] == "set" && len(pos) == 2, args[0] == "unset" && len(pos) == 1:
		if parts, err = pointer(pos[0]); err != nil {
			return usageError(o.errOut, err.Error()), true
		}
	default:
		return usageError(o.errOut, "expected config set POINTER JSON | config unset POINTER"), true
	}
	if args[0] == "set" {
		value, err := parseNode([]byte(pos[1]))
		if err != nil {
			return usageError(o.errOut, "the value must be JSON (quote strings: '\"text\"')"), true
		}
		if err = checkSecretRef(parts, value); err != nil {
			return usageError(o.errOut, err.Error()), true
		}
		err = root.set(parts, value)
		if err != nil {
			return o.emit(nil, err), true
		}
	} else if err = root.unset(parts); err != nil {
		return o.emit(nil, err), true
	}
	return o.saveConfig(path, root.bytes()), true
}

// checkEnds prints the unfinished Work that applying the valid config at path
// would end or leave without news, as config apply does: the running daemon's, or a stopped one's from
// its state. The config is valid either way, so not being able to tell is only
// said. The file is this machine's daemon's, so a daemon the CLI is pointed at
// instead isn't asked: its Work has nothing to do with the file.
func (o *operator) checkEnds(path string, data []byte) {
	if !o.localDaemon() {
		fmt.Fprintf(o.errOut, "open-conduit: this check asks nothing of the daemon you have selected; to see which unfinished Work applying this config there would end, run: open-conduit config validate %s\n", path)
		return
	}
	cx, cancel := ctx()
	defer cancel()
	var ends MovedWork
	c, _, err := o.client()
	if err == nil {
		var v client.ConfigValidation
		v, err = c.ValidateConfig(cx, data)
		ends = MovedWork{v.EndsWork, v.UnheardWork}
	}
	if _, down := daemonDown(err); down {
		if o.env.State == nil || o.env.State.EndsWork == nil {
			return
		}
		ends, err = o.env.State.EndsWork(cx, o.stateDir(), path, data)
	}
	if err != nil {
		fmt.Fprintf(o.errOut, "open-conduit: could not tell which unfinished Work applying this config would end: %s\n", said(err))
	} else {
		o.sayEnds("Applying this config", ends)
	}
}

// saveConfig validates an edited config and saves it, or leaves the file
// unchanged.
func (o *operator) saveConfig(path string, out []byte) int {
	if !o.validate(path, out) {
		fmt.Fprintln(o.errOut, "open-conduit: not saved; the config file is unchanged")
		return 1
	}
	if err := writePrivate(path, out); err != nil {
		return o.emit(nil, fmt.Errorf("could not save the config"))
	}
	fmt.Fprintf(o.errOut, "Saved %s. A running daemon, even after a restart, keeps its stored configuration until you run: open-conduit config apply %s (or, if the stored configuration no longer validates, adopts this file when it next starts)\n", path, path)
	return 0
}

// includeConfig adds or removes an include in the config file's includes:
// a folder with `config include add [FOLDER] --parent SCOPE` (FOLDER
// defaults to the current directory) and `config include remove [FOLDER]`,
// or a submitted include with `--name NAME` in place of FOLDER. `config
// include show|apply NAME` read and apply a submitted include's fragment on
// the running daemon.
func (o *operator) includeConfig(args []string) int {
	const usage = "expected config include add [FOLDER] --parent SCOPE | config include add --name NAME --parent SCOPE | config include remove [FOLDER] | config include remove --name NAME (config file) or config include show NAME | config include apply NAME FILE [--hash H] (running daemon)"
	if len(args) > 0 && (args[0] == "show" || args[0] == "apply") {
		return o.submittedInclude(args, usage)
	}
	if len(args) == 0 || (args[0] != "add" && args[0] != "remove") {
		return usageError(o.errOut, usage)
	}
	f := newFlags("include", "file", "parent", "name")
	pos, err := f.parse(args[1:])
	if err != nil || len(pos) > 1 || (args[0] == "add") != (f.get("parent") != "") || (f.get("name") != "" && len(pos) > 0) {
		return usageError(o.errOut, usage)
	}
	name := f.get("name")
	folder := o.env.Cwd
	if len(pos) == 1 {
		folder = pos[0]
	}
	if !filepath.IsAbs(folder) {
		folder = filepath.Join(o.env.Cwd, folder)
	}
	folder = filepath.Clean(folder)
	path := o.configPath(f.get("file"))
	data, err := os.ReadFile(path)
	if err != nil {
		return o.emit(nil, fmt.Errorf("no config at %s; create one with open-conduit init", path))
	}
	root, err := parseNode(data)
	if err != nil || root.kind != 'o' {
		return o.emit(nil, fmt.Errorf("config is not a JSON object"))
	}
	includes := root.field("includes")
	if includes == nil {
		includes = &node{kind: 'a'}
	} else if includes.kind != 'a' {
		return o.emit(nil, fmt.Errorf("includes is not a list"))
	}
	at := -1
	for i, el := range includes.arr {
		if el.kind != 'o' {
			continue
		}
		var p, n string
		if nn := el.field("name"); name != "" && nn != nil && json.Unmarshal(nn.scalar, &n) == nil && n == name {
			at = i
		}
		if pn := el.field("path"); name == "" && pn != nil && json.Unmarshal(pn.scalar, &p) == nil {
			if !filepath.IsAbs(p) {
				p = filepath.Join(filepath.Dir(path), p)
			}
			if filepath.Clean(p) == folder {
				at = i
			}
		}
	}
	what := folder
	if name != "" {
		what = "include " + name
	}
	switch {
	case args[0] == "add" && at >= 0:
		return o.emit(nil, fmt.Errorf("%s is already included", what))
	case args[0] == "add":
		entry, _ := json.Marshal(map[string]string{"path": folder, "parent": f.get("parent")})
		if name != "" {
			entry, _ = json.Marshal(map[string]string{"name": name, "parent": f.get("parent")})
		}
		n, _ := parseNode(entry)
		includes.arr = append(includes.arr, n)
	case at < 0:
		return o.emit(nil, fmt.Errorf("%s is not included", what))
	default:
		includes.arr = append(includes.arr[:at], includes.arr[at+1:]...)
	}
	if err = root.set([]string{"includes"}, includes); err != nil {
		return o.emit(nil, err)
	}
	return o.saveConfig(path, root.bytes())
}

// submittedInclude reads (`config include show NAME`) or applies (`config
// include apply NAME FILE`) a submitted include's fragment on the running
// daemon. apply goes over the fragment current when it runs unless --hash
// asks to apply only over that one, and first prints the unfinished Work it
// ends.
func (o *operator) submittedInclude(args []string, usage string) int {
	f := newFlags("include", "hash", "key")
	pos, err := f.parse(args[1:])
	if err != nil || (args[0] == "show" && (len(pos) != 1 || f.get("hash") != "")) || (args[0] == "apply" && len(pos) != 2) {
		return usageError(o.errOut, usage)
	}
	c, _, err := o.client()
	if err != nil {
		return o.emit(nil, err)
	}
	cx, cancel := ctx()
	defer cancel()
	if args[0] == "show" {
		return o.emit(c.Include(cx, pos[0]))
	}
	data, err := os.ReadFile(o.abs(pos[1]))
	if err != nil {
		return o.emit(nil, fmt.Errorf("fragment file unreadable"))
	}
	hash := f.get("hash")
	if hash == "" {
		current, err := c.Include(cx, pos[0])
		if err != nil {
			return o.emit(nil, err)
		}
		hash = current.Hash
	}
	v, err := c.ValidateFragmentText(cx, pos[0], data)
	var api *client.Error
	// A daemon too old to know the route answers 404, as one does for an
	// include it doesn't have, which the apply then says.
	if err != nil && !(errors.As(err, &api) && api.Status == 404) {
		return o.emit(nil, err)
	}
	o.sayEnds("This apply", MovedWork{v.EndsWork, v.UnheardWork})
	return o.emit(c.ApplyFragmentText(cx, pos[0], data, hash, f.key()))
}

// storeSecret stores a value where the installation stores secrets and
// returns its reference. store names the store, else the config file's
// settings.secret_store does, else it is the keyring with the owner-only
// secrets.json beside the config as fallback. A provider store is written
// by its package, which only the running daemon runs, so that write goes to
// the daemon (PUT /v1/secrets) and fails when it isn't running. The keyring
// and the file are written here, under the daemon policy
// OPEN_CONDUIT_POLICY names when the entrypoint supplies StoreSecret, and a
// running daemon is told, so the new value takes effect at once. The value is
// never echoed or logged.
func (o *operator) storeSecret(name, value, store, configFlag string) (string, error) {
	if store == "" {
		store = o.fileSecretStore(configFlag)
	}
	if store != "" && store != "keyring" && store != "file" {
		return o.storeInDaemon(name, value, store)
	}
	ref, err := o.storeHere(name, value, store, configFlag)
	if err == nil {
		o.refreshInDaemon(name)
	}
	return ref, err
}

// refreshInDaemon has a running daemon read name afresh. The value is stored
// by now, and a daemon that can't be told reads it within a minute, so a
// failure is only said. A daemon still starting holds nothing yet, and one
// too old to know the route never does.
func (o *operator) refreshInDaemon(name string) {
	c, _, err := o.client()
	if err == nil {
		cx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err = c.RefreshSecret(cx, name)
	}
	var api *client.Error
	_, down := daemonDown(err)
	_, starting := client.Starting(err)
	if err == nil || down || starting || errors.As(err, &api) && api.Status == http.StatusNotFound {
		return
	}
	fmt.Fprintf(o.errOut, "open-conduit: stored, but the running daemon couldn't be told (%v); a webhook secret it already uses changes within a minute, or at the next config apply\n", err)
}

// storeHere is storeSecret's keyring and file write.
func (o *operator) storeHere(name, value, store, configFlag string) (string, error) {
	if o.env.StoreSecret != nil {
		cx, cancel := ctx()
		defer cancel()
		ref, fellBack, err := o.env.StoreSecret(cx, o.configPath(configFlag), name, value, store)
		if err != nil {
			return "", err
		}
		if fellBack {
			fmt.Fprintln(o.errOut, "open-conduit: no usable keyring; falling back to the owner-only secrets file")
		}
		if strings.HasPrefix(ref, "file:") {
			fmt.Fprintf(o.errOut, "Stored in %s (0600)\n", o.secretsPath(configFlag))
		}
		return ref, nil
	}
	return o.storeLocally(name, value, store, configFlag)
}

// fileSecretStore is the config file's settings.secret_store scheme, "" when
// it sets none or there is no readable config yet.
func (o *operator) fileSecretStore(configFlag string) string {
	data, err := os.ReadFile(o.configPath(configFlag))
	if err != nil {
		return ""
	}
	var doc struct {
		Settings struct {
			SecretStore struct {
				Scheme string `json:"scheme"`
			} `json:"secret_store"`
		} `json:"settings"`
	}
	if json.Unmarshal(data, &doc) != nil {
		return ""
	}
	return doc.Settings.SecretStore.Scheme
}

// storeInDaemon writes value to the provider store scheme through the
// running daemon, which holds the policy, the store's config and the record
// stored: references read.
func (o *operator) storeInDaemon(name, value, scheme string) (string, error) {
	var out client.StoredSecret
	c, _, err := o.client()
	if err == nil {
		cx, cancel := ctx()
		defer cancel()
		out, err = c.SetSecret(cx, name, value, scheme)
	}
	if _, down := daemonDown(err); down {
		return "", fmt.Errorf("%s is a provider's secret store, which only the running daemon writes to; start it (open-conduit serve) and store the value again, on the Secrets page or with open-conduit secret set", scheme)
	}
	if err != nil {
		return "", err
	}
	fmt.Fprintf(o.errOut, "Stored in %s through the daemon\n", scheme)
	return out.Reference, nil
}

// storeLocally is storeSecret's keyring and file write for a binary whose
// entrypoint supplies no StoreSecret.
func (o *operator) storeLocally(name, value, store, configFlag string) (string, error) {
	path := o.secretsPath(configFlag)
	values := map[string]string{}
	if data, err := os.ReadFile(path); err == nil {
		if json.Unmarshal(data, &values) != nil {
			return "", fmt.Errorf("%s is not a JSON object of strings; fix it by hand", path)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", errors.New("secrets file unreadable")
	}
	// A name the file holds stays there, as the daemon's store keeps it, so
	// a stored: reference never reads a stale copy.
	_, held := values[name]
	if held && store == "keyring" {
		return "", fmt.Errorf("%s already holds %s; store it there (omit --store, or --store file)", path, name)
	}
	ref := ""
	if store != "file" && !held {
		if err := keyringStore(name, value); err == nil {
			ref = "keyring:" + name
		} else if store == "keyring" {
			return "", errors.New("the platform keyring refused the secret")
		} else {
			fmt.Fprintln(o.errOut, "open-conduit: no usable keyring; falling back to the owner-only secrets file")
		}
	}
	if ref == "" {
		values[name] = value
		names := make([]string, 0, len(values))
		for k := range values {
			names = append(names, k)
		}
		sort.Strings(names)
		var b bytes.Buffer
		b.WriteString("{\n")
		for i, k := range names {
			kb, _ := marshal(k)
			vb, _ := marshal(values[k])
			fmt.Fprintf(&b, "  %s: %s", kb, vb)
			if i < len(names)-1 {
				b.WriteByte(',')
			}
			b.WriteByte('\n')
		}
		b.WriteString("}\n")
		if err := writePrivate(path, b.Bytes()); err != nil {
			return "", errors.New("could not save the secrets file")
		}
		ref = "file:" + name
		fmt.Fprintf(o.errOut, "Stored in %s (0600)\n", path)
	}
	return ref, nil
}
