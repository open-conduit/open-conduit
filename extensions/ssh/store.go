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
	"sync"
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
	// pipeDir holds the pipe between a store command and the one at the
	// site, in a directory of its own that only those told its name can use.
	pipeDir = "/var/tmp"
)

// Scripts for the store, run as its account but for scriptStoreTake. A file is
// made with true, not ":", and tried before an exec opens it: when one of a
// POSIX shell's special builtins can't open a file the shell exits there, with
// a code of its own.
const (
	storePrelude = `umask 077; B="$HOME/` + storeDir + `"
`
	// scriptStoreHealth: the store made, and who and where its account is,
	// unless another account but root could change what is there. That takes
	// more than a store that is closed to them: whoever can write a directory
	// above it can put another in its place, and whoever can write a file read
	// as the account signs in (its shell's, or sshd's in .ssh) runs commands as
	// it. So nothing in the home is another account's, or a link to what may
	// be. A directory above the home may be one that all can add to and none
	// can move another's from (/tmp).
	scriptStoreHealth = storePrelude + `mkdir -p "$B/run" && chmod 700 "$B" "$B/run" || { echo "unwritable $B"; exit 0; }
set -- $(ls -ldn "$B/run"); me=${3-}
case $me in ''|*[!0-9]*) echo "unwritable $B, whose owner ls doesn't say"; exit 0;; esac
others() {
  set -- "$1" $(ls -ldnL -- "$1" 2>/dev/null)
  case ${2-} in ?????w*|????????w*)
    case $where$2 in above?????????[tT]*) ;; *) return 0;; esac;;
  esac
  case ${4-} in 0|"$me") return 1;; esac
}
home=$(cd "$HOME" && pwd -P)
real=$(cd "$B/run" && pwd -P)
set -- "$B/run"; [ "$real" = "$1" ] || set -- "$1" "$real"
for d; do
  while :; do
    case $d/ in "$HOME"/*|"$home"/*) where=within;; *) where=above;; esac
    if others "$d"; then echo "exposed $d"; exit 0; fi
    [ "$d" != / ] || break
    d=${d%/*}; d=${d:-/}
  done
done
where=within
for f in "$HOME"/* "$HOME"/.[!.]* "$HOME"/..?* "$HOME"/.ssh/*; do
  if [ -L "$f" ]; then echo "exposed $f (a link)"; exit 0; fi
  if [ -e "$f" ] && others "$f"; then echo "exposed $f"; exit 0; fi
done
echo "uid $(id -u)"; echo "home $HOME"`
	// scriptStoreRunner <store's home>: who the run's account is, whether it
	// could be the store's by acting as root, and whether it can write the
	// store's home however that is allowed (an access list, say).
	scriptStoreRunner = `echo "uid $(id -u)"
if command -v sudo >/dev/null 2>&1 && sudo -n true >/dev/null 2>&1; then echo "root with sudo"; fi
for g in $(id -Gn); do
  case $g in docker|lxd|incus-admin|libvirt|disk) echo "root through the group $g";; esac
done
if [ -w "$1" ]; then echo "exposed $1"; fi`
	// scriptStorePrepare <key> <nonce> <pipe>: the key's directory and one
	// for the command, with the execution's toolbelt token, from stdin, and an
	// empty home; and, when there is one, the pipe its output goes through,
	// which others can read, in a directory whose names they can't list.
	scriptStorePrepare = storePrelude + `mkdir -p "$B/$1" && true > "$B/$1.used" && mkdir "$B/run/$2" "$B/run/$2/home" && cat > "$B/run/$2/token" || exit 1
[ -z "$3" ] || { mkdir -p "$R` + pipeDir + `" && mkdir -m 711 "$R${3%/*}" && mkfifo "$R$3" && chmod 644 "$R$3"; }`
	// scriptStoreRun <key> <nonce> <pipe> <env and argv>...: the command in
	// the key's directory, with an empty environment but its home, a PATH and
	// its own. With a pipe, its output goes there. Each end waits as it opens
	// the pipe for the other to, so it is opened before anything can fail.
	scriptStoreRun = storePrelude + `k=$1 n=$2 p=$3; shift 3
if [ -n "$p" ]; then
  [ -w "$R$p" ] || exit 125
  exec > "$R$p"
fi
cd "$B/$k" || exit 125
exec env -i HOME="$B/run/$n/home" PATH=` + sitePath + ` "$@"`
	// scriptStoreTake <pipe> <dir> <env and argv>...: the command in dir,
	// as a site command, with the pipe as its stdin.
	scriptStoreTake = `[ -r "$R$1" ] || { echo "$R$1 can't be read" >&2; exit 125; }
exec < "$R$1"; shift
` + scriptSiteRun
	// scriptStoreDone <nonce> <pipe> <days>: what the command had removed,
	// with what an earlier one that was cut short left, and the keys nothing
	// has used for a while. A pipe is held open at both ends as it goes, so
	// that a command still waiting for the other end is let go. Its directory
	// is moved first: one that hasn't opened it yet then can't, where it would
	// make a file in the place of a pipe that was only removed.
	scriptStoreDone = storePrelude + `end() {
  mv -- "$1" "$1.done" 2>/dev/null && set -- "$1.done"
  for p in "$1"/*; do
    if [ -p "$p" ]; then rm -rf -- "$1" 3<> "$p"; fi
  done
  rm -rf -- "$1"
}
rm -rf -- "$B/run/$1"
[ -z "$2" ] || end "$R${2%/*}"
find "$B/run" -mindepth 1 -maxdepth 1 -mtime +0 -exec rm -rf {} + 2>/dev/null
find "$R` + pipeDir + `" -maxdepth 1 -name 'open-conduit-*' -user "$(id -u)" -mtime +0 2>/dev/null | while IFS= read -r d; do end "$d"; done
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
	exposed := func(path string) error {
		return fmt.Errorf("accounts other than %s can write %s, so a run could change what is kept for others", as.Endpoint(), path)
	}
	if path, bad := mine["exposed"]; bad {
		return store{}, exposed(path)
	}
	if why, bad := mine["unwritable"]; bad || mine["home"] == "" {
		return store{}, fmt.Errorf("%s can't keep a store in %s", as.Endpoint(), why)
	}
	if out, err = p.ssh(ctx, s, nil, scriptStoreRunner, mine["home"]); err != nil {
		return store{}, err
	}
	runs := facts(out)
	how, root := runs["root"]
	if runs["uid"] == "0" {
		how, root = "themselves", true
	}
	path, bad := runs["exposed"]
	switch {
	case runs["uid"] == "" || mine["uid"] == "":
		return store{}, fmt.Errorf("%s doesn't say which accounts it has", s.Host)
	case runs["uid"] == mine["uid"]:
		return store{}, fmt.Errorf("%s and %s are one account, so a run could change what is kept for others", s.Endpoint(), as.Endpoint())
	case root:
		return store{}, fmt.Errorf("runs on %s can act as root (%s), so one could change what is kept for others", s.Endpoint(), how)
	case bad:
		return store{}, exposed(path)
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

// StoreRun runs a command in the store of a remote a binding uses, and one at
// the remote, as the run's account, with what it writes. The two run at once,
// joined by a pipe, so what the store gives is never on the remote's disk
// but where the second puts it.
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
	pipe := ""
	if cmd.To != nil {
		name, err := newNonce()
		if err != nil {
			return extension.StoreResult{}, err
		}
		pipe = pipeDir + "/open-conduit-" + nonce + "/" + name
	}
	done := sync.OnceFunc(func() {
		// Whatever became of the commands, and of ctx.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		_, _ = p.ssh(ctx, at.s, nil, scriptStoreDone, nonce, pipe, fmt.Sprint(storeDays))
	})
	defer done()
	timeout := commandTimeout(cmd.From)
	if cmd.To != nil {
		// Each waits for the other.
		timeout += commandTimeout(*cmd.To)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if _, err := p.ssh(ctx, at.s, bytes.NewReader(token), scriptStorePrepare, cmd.Key, nonce, pipe); err != nil {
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
	give := func() ran {
		res, err := p.run(ctx, at.s, forward, nil, scriptStoreRun, append(append([]string{cmd.Key, nonce, pipe}, env...), cmd.From.Argv...)...)
		return ran{res, err}
	}
	if cmd.To == nil {
		from := give()
		return extension.StoreResult{From: from.res}, from.err
	}
	giving, taking := make(chan ran, 1), make(chan ran, 1)
	go func() { giving <- give() }()
	go func() {
		res, err := p.run(ctx, s, nil, nil, scriptStoreTake, append(append([]string{pipe, cmd.To.Dir}, cmd.To.Env...), cmd.To.Argv...)...)
		taking <- ran{res, err}
	}()
	var from, to ran
	select {
	case from = <-giving:
		if from.unstarted() {
			done()
		}
		to = <-taking
	case to = <-taking:
		if to.unstarted() {
			done()
		}
		from = <-giving
	}
	switch {
	case from.err != nil:
		return extension.StoreResult{}, from.err
	case to.err != nil:
		return extension.StoreResult{}, to.err
	case to.unstarted():
		// However the store's command ended: it had nobody to read it, which
		// fails some commands and not others.
		return extension.StoreResult{}, fmt.Errorf("%w: %s", extension.ErrSiteUnavailable, bytes.TrimSpace(to.res.Stderr))
	}
	return extension.StoreResult{From: from.res, To: &to.res}, nil
}

// ran is how one end of a pipe went.
type ran struct {
	res extension.SiteResult
	err error
}

// unstarted reports whether the command may never have opened its end, which
// leaves the other waiting to open its own.
func (r ran) unstarted() bool { return r.err != nil || r.res.ExitCode == 125 }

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
