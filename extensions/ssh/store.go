package ssh

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// Every run on a remote is the same account there, so nothing that account
// can write is out of a run's reach. A remote's store (extension.ContainerStorer)
// is therefore another account's, which the binding names (Settings.StoreUser)
// and the operator makes: its directories are that account's alone, and what
// a command there writes is handed to the run's account through a file it can
// only read.
//
// A command in the store reaches the toolbelt at paths of its own, since the
// run's are in directories the store's account can't enter.

const (
	// storeDir is where the store's account keeps it, under its home: a
	// directory for each key, a <key>.used file as old as the key's last use,
	// and one for each command running, under run.
	storeDir = ".open-conduit/store"
	// storeDays is how long a key nothing uses is kept.
	storeDays = 14
	// spoolDir holds what a store command wrote until the run's account has
	// read it. It is on a disk, where /tmp can be memory.
	spoolDir = "/var/tmp"
)

// Scripts for the store, run as its account but for scriptStoreTake. A file is
// made with true, not ":", and tried before an exec opens it: when one of a
// POSIX shell's special builtins can't open a file the shell exits there, with
// a code of its own.
const (
	storePrelude = `umask 077; B="$HOME/` + storeDir + `"
`
	// scriptStoreHealth: the store made, and who and where its account is.
	scriptStoreHealth = storePrelude + `mkdir -p "$B/run" && chmod 700 "$B" "$B/run" && [ -O "$B" ] || { echo "unwritable $B"; exit 0; }
echo "uid $(id -u)"; echo "home $HOME"`
	// scriptStoreRunner: who the run's account is, and whether it could be
	// the store's, as root or by asking sudo.
	scriptStoreRunner = `echo "uid $(id -u)"
if command -v sudo >/dev/null 2>&1 && sudo -n true >/dev/null 2>&1; then echo sudo; fi`
	// scriptStorePrepare <key> <nonce>: the key's directory and one for the
	// command, with the execution's toolbelt token, from stdin, and an empty
	// home.
	scriptStorePrepare = storePrelude + `mkdir -p "$B/$1" && true > "$B/$1.used" && mkdir "$B/run/$2" "$B/run/$2/home" && cat > "$B/run/$2/token"`
	// scriptStoreRun <key> <nonce> <spool> <env and argv>...: the command in
	// the key's directory, with an empty environment but its home, a PATH and
	// its own. With a spool, its output goes to that file, which others can
	// read, in a directory whose names they can't list.
	scriptStoreRun = storePrelude + `k=$1 n=$2 s=$3; shift 3
cd "$B/$k" || exit 125
if [ -n "$s" ]; then
  mkdir -p "$R` + spoolDir + `" && mkdir -m 711 "$R${s%/*}" && true > "$R$s" && chmod 644 "$R$s" || exit 125
  exec > "$R$s"
fi
exec env -i HOME="$B/run/$n/home" PATH=` + sitePath + ` "$@"`
	// scriptStoreTake <spool> <dir> <env and argv>...: the command in dir,
	// as a site command, with the spool as its stdin.
	scriptStoreTake = `[ -r "$R$1" ] || exit 125
exec < "$R$1"; shift
` + scriptSiteRun
	// scriptStoreDone <nonce> <spool>: what the command had removed, with
	// what an earlier one that was cut short left, and the keys nothing has
	// used for a while.
	scriptStoreDone = storePrelude + `rm -rf -- "$B/run/$1"
[ -z "$2" ] || rm -rf -- "$R${2%/*}"
find "$B/run" -mindepth 1 -maxdepth 1 -mtime +0 -exec rm -rf {} + 2>/dev/null
find "$R` + spoolDir + `" -maxdepth 1 -name 'open-conduit-*' -user "$(id -u)" -mtime +0 -exec rm -rf {} + 2>/dev/null
for u in "$B"/*.used; do
  if [ -n "$(find "$u" -mtime +"$3" 2>/dev/null)" ]; then rm -rf -- "${u%.used}" "$u"; fi
done
exit 0`
)

// store is a remote's store: its account, and that account's home.
type store struct {
	s    Settings
	home string
	at   time.Time
}

func (r store) id() string { return r.s.Endpoint() }

// storeOf is the store of a binding's remote. An error says why it has none,
// errNoStore that the binding names none. A remote whose store was fine in
// the last ten minutes isn't asked again.
func (p *Provider) storeOf(ctx context.Context, s Settings) (store, error) {
	if s.StoreUser == "" {
		return store{}, errNoStore
	}
	as := s
	as.User, as.StoreUser = s.StoreUser, ""
	key := s.Endpoint() + "\x00" + s.HostKey + "\x00" + s.StoreUser + "\x00" + s.Identity
	p.mu.Lock()
	known, ok := p.stores[key]
	p.mu.Unlock()
	if ok && p.o.Now().Sub(known.at) < healthTTL {
		return known, nil
	}
	out, err := p.ssh(ctx, as, nil, scriptStoreHealth)
	if err != nil {
		return store{}, err
	}
	mine := facts(out)
	if why, bad := mine["unwritable"]; bad || mine["home"] == "" {
		return store{}, fmt.Errorf("%s can't keep a store in %s", as.Endpoint(), why)
	}
	if out, err = p.ssh(ctx, s, nil, scriptStoreRunner); err != nil {
		return store{}, err
	}
	runs := facts(out)
	_, sudo := runs["sudo"]
	switch {
	case runs["uid"] == "" || mine["uid"] == "":
		return store{}, fmt.Errorf("%s doesn't say which accounts it has", s.Host)
	case runs["uid"] == mine["uid"]:
		return store{}, fmt.Errorf("%s and %s are one account, so a run could change what is kept for others", s.Endpoint(), as.Endpoint())
	case runs["uid"] == "0" || sudo:
		return store{}, fmt.Errorf("runs on %s can act as root, so one could change what is kept for others", s.Endpoint())
	}
	got := store{s: as, home: mine["home"], at: p.o.Now()}
	p.mu.Lock()
	p.stores[key] = got
	p.mu.Unlock()
	return got, nil
}

var errNoStore = errors.New("the binding names no store_user")

// facts are a script's lines, each a name and what it says of it.
func facts(out []byte) map[string]string {
	got := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		name, rest, _ := strings.Cut(line, " ")
		got[name] = rest
	}
	return got
}

// StoreRun runs a command in the store of a remote a binding uses, and then
// one at the remote, as the run's account, with what it wrote.
func (p *Provider) StoreRun(ctx context.Context, placement string, cmd extension.StoreCommand) (extension.StoreResult, error) {
	s, err := p.remote(placement)
	if err != nil {
		return extension.StoreResult{}, err
	}
	if !extension.ValidStoreKey(cmd.Key) || len(cmd.From.Stdin) > 0 {
		return extension.StoreResult{}, errors.New("store command: a key of the host's is needed, and the command in the store takes no input")
	}
	for _, c := range []*extension.SiteCommand{&cmd.From, cmd.To} {
		if err := checkCommand(c); err != nil {
			return extension.StoreResult{}, err
		}
	}
	at, err := p.storeOf(ctx, s)
	if err != nil {
		return extension.StoreResult{}, fmt.Errorf("%w: %v", extension.ErrSiteUnavailable, err)
	}
	var token []byte
	if cmd.From.Toolbelt != "" {
		if token, err = toolbeltToken(cmd.From); err != nil {
			return extension.StoreResult{}, err
		}
	}
	nonce, err := newNonce()
	if err != nil {
		return extension.StoreResult{}, err
	}
	spool := ""
	if cmd.To != nil {
		name, err := newNonce()
		if err != nil {
			return extension.StoreResult{}, err
		}
		spool = spoolDir + "/open-conduit-" + nonce + "/" + name
	}
	parent := ctx
	defer func() {
		// Whatever became of the command, and of ctx.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		_, _ = p.ssh(ctx, at.s, nil, scriptStoreDone, nonce, spool, fmt.Sprint(storeDays))
	}()
	ctx, cancel := context.WithTimeout(ctx, commandTimeout(cmd.From))
	defer cancel()
	if _, err := p.ssh(ctx, at.s, bytes.NewReader(token), scriptStorePrepare, cmd.Key, nonce); err != nil {
		return extension.StoreResult{}, fmt.Errorf("%w: %v", extension.ErrSiteUnavailable, err)
	}
	env, forward := cmd.From.Env, []string(nil)
	if cmd.From.Toolbelt != "" {
		own := at.home + "/" + storeDir + "/run/" + nonce
		forward = forwardSocket(own+"/s", cmd.From.Toolbelt)
		env = slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
			return strings.HasPrefix(kv, "OS_ENDPOINT=") || strings.HasPrefix(kv, "OS_TOKEN_FILE=")
		})
		env = append(env, "OS_ENDPOINT=unix://"+own+"/s", "OS_TOKEN_FILE="+own+"/token")
	}
	from, err := p.run(ctx, at.s, forward, nil, scriptStoreRun, append(append([]string{cmd.Key, nonce, spool}, env...), cmd.From.Argv...)...)
	if err != nil || cmd.To == nil || from.ExitCode != 0 {
		return extension.StoreResult{From: from}, err
	}
	ctx, cancel = context.WithTimeout(parent, commandTimeout(*cmd.To))
	defer cancel()
	to, err := p.run(ctx, s, nil, nil, scriptStoreTake, append(append([]string{spool, cmd.To.Dir}, cmd.To.Env...), cmd.To.Argv...)...)
	if err != nil {
		return extension.StoreResult{}, err
	}
	return extension.StoreResult{From: from, To: &to}, nil
}

// forwardSocket is ssh's arguments that make the host's socket reachable at
// path on the remote.
func forwardSocket(path, socket string) []string {
	return []string{"-R", path + ":" + socket, "-o", "ExitOnForwardFailure=yes", "-o", "StreamLocalBindUnlink=yes"}
}

// toolbeltToken is the token a command's toolbelt is reached with.
func toolbeltToken(cmd extension.SiteCommand) ([]byte, error) {
	if cmd.TokenFile == "" {
		return nil, errors.New("site command: a toolbelt needs its token file")
	}
	token, err := os.ReadFile(cmd.TokenFile)
	if err != nil {
		return nil, fmt.Errorf("site command: the toolbelt's token: %v", err)
	}
	return token, nil
}

// run runs a script of a command's as s's account, and gives what it did. An
// error means the command didn't run, or ssh lost it.
func (p *Provider) run(ctx context.Context, s Settings, forward []string, stdin []byte, script string, args ...string) (extension.SiteResult, error) {
	argv := append(append(p.sshArgv(s), forward...), "-T", s.Host, command(p.o.Root, script, args...))
	c := exec.CommandContext(ctx, argv[0], argv[1:]...)
	c.Env = p.cliEnv()
	c.Stdin = bytes.NewReader(stdin)
	stdout, stderr := &bounded{max: siteOutput}, &bounded{max: siteOutput}
	c.Stdout, c.Stderr = stdout, stderr
	err := c.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exit) && exit.ExitCode() != 255 && ctx.Err() == nil:
		// The command ran and failed; ssh's own failures are 255.
	default:
		return extension.SiteResult{}, fmt.Errorf("%w: %v", extension.ErrSiteUnavailable, &sshError{endpoint: s.Endpoint(), stderr: stderr.String(), hint: authHint(stderr.String(), c.Env), err: err})
	}
	return extension.SiteResult{ExitCode: c.ProcessState.ExitCode(), Stdout: stdout.Bytes(), Stderr: stderr.Bytes(), Truncated: stdout.over || stderr.over}, nil
}

// commandTimeout is how long a site command may take.
func commandTimeout(cmd extension.SiteCommand) time.Duration {
	if cmd.Timeout <= 0 {
		return siteTimeout
	}
	return cmd.Timeout
}

// newNonce is a name nobody can guess.
func newNonce() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}
