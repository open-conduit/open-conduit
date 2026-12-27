package codex

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/open-conduit/open-conduit/extension"
)

// A container binding runs the segment in a container the host owns
// (ExecutionContext.Container). The host's segment driver (RunSegment) is
// this package's own binary, which the container doesn't have, so in a
// container the driver is shellDriver: the same loop in /bin/sh, run
// as the container's command. A sandboxed binding runs it too (sandbox.go). It runs each turn as RunSegment does and
// takes the follow-up turn's events from the .md beside each inbox entry,
// which Inject renders on the host. As for the host's driver, an entry is
// delivered only once its .json is there, and each Event is taken once.
//
// The driver is as confined as codex is, so it reaches none of the host's
// records: codex's events and its own (takenEvent, consumedEvent) are its
// output, which the host's wrapper keeps. What it needs of a turn's events
// itself it reads as they pass, and it holds everything else it reads after a
// turn, but for the inbox and the turn's last message (lastMessageFile), in its
// arguments: a turn may empty the run directory, or change what is there, at any
// time.

// containerPath is a container's PATH unless the binding's env sets one:
// the daemon's own names host directories.
const containerPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// openaiHost is the API a binding without a provider reaches.
const openaiHost = "api.openai.com"

// shellDriver is RunSegment in /bin/sh: $1 is the run directory, $2
// the thread to resume ("" for a new one), $3 the status's schema ("" for an
// unstructured segment), $4 what a follow-up turn's events come under, $5 what
// asks for a status, and the rest codex and the options every turn passes. It
// exits with the last turn's exit status.
//
// turn leaves codex's status in c and, in e, a line "t <thread>" for the
// thread its events say it started and "s" once they say its turn did. Those
// are codex's first events, so pass reads its output a line at a time only
// until it has both, and tee takes the rest: read takes nothing past its line
// from a pipe. Nothing is opened by name while codex runs, as a copy tee made
// would be: codex may have removed a file by then, and Seatbelt refuses to open
// /dev/fd. pass outlives a stop's signals, so what codex says as it ends is
// kept; what turn learns, and codex's status, come past the pipe on 3.
//
// ended reports whether the turn ended with a status, which it looks for in the
// file codex leaves the turn's last message in. That is opened, on 5, before
// codex starts, so a turn that removes it changes nothing. The shell can't parse
// JSON as the host does (statusOf), so it takes only an object on one line whose
// values are all strings, which is what the turn was asked for. It checks that by
// taking out the escapes and then what is in the strings, which leaves "":"" for
// each field. For anything else it asks again, which costs a short turn where
// taking a broken status would fail the whole segment: a model may end one with a
// stray quote (#1972).
var shellDriver = `d=$1 t=$2 s=$3 h=$4 a=$5 nl='
'; shift 5
pass() {
  trap '' HUP INT TERM
  i=$t k=
  while [ -z "$i" ] || [ -z "$k" ]; do
    IFS= read -r l && z=$nl || z=
    printf '%s' "$l$z"
    case $l in
      *'"type":"thread.started"'*'"thread_id":"'*|*'"thread_id":"'*'"type":"thread.started"'*)
        i=${l#*'"thread_id":"'} i=${i%%'"'*}; printf 't %s\n' "$i" >&3 ;;
      *'"turn.started"'*) k=1; echo s >&3 ;;
    esac
    [ -n "$z" ] || return 0
  done
  exec tee 3>&-
}
turn() {
  m=$1 y=$2 b=$3; shift 3
  mkdir -p "$d"
  if [ -n "$t" ]; then set -- exec resume "$@"; else set -- exec "$@"; fi
  set -- "$@" --json
  if [ -n "$y" ]; then
    printf '%s\n' "$y" >"$d/` + schemaFile + `"; set -- "$@" --output-schema "$d/` + schemaFile + `"
  elif [ -n "$s" ]; then
    rm -rf "$d/` + lastMessageFile + `"; exec 5<>"$d/` + lastMessageFile + `"; set -- "$@" --output-last-message "$d/` + lastMessageFile + `"
  fi
  if [ -n "$t" ]; then set -- "$@" "$t"; fi
  { e=$nl$({ { "$b" "$@" - <"$m" 3>&- 4>&- 5>&-; echo "c $?" >&3; } | (pass >&4 4>&-); } 3>&1); } 4>&1
  c=${e##*"${nl}c "} c=${c%%"$nl"*}
  c=${c:-143}
}
ended() {
  l=$(sed -e '/^[[:space:]]*` + "```" + `/d' -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//' -e '/^$/d' -e 's/"state"[[:space:]]*:[[:space:]]*"/"state":"/' <&5)
  case $l in
    *"$nl"*) return 1 ;;
    ` + statusPattern() + `) ;;
    *) return 1 ;;
  esac
  l=$(printf '%s\n' "$l" | sed -E -e 's#\\(["\\/bfnrt]|u[0-9A-Fa-f]{4})##g' -e 's#"[^"\\[:cntrl:]]*"#""#g' -e 's#[[:space:]]##g' -e 's#^[{]"":""(,"":"")*[}]$#ok#')
  [ "$l" = ok ]
}
note() { printf '\n{"type":"%s","inputs":[%s]}\n' "$1" "$j"; }
turn "$d/` + promptFile + `" '' "$@"
n=0 o= r=
while :; do
  [ -n "$t" ] || t=$(printf '%s\n' "$e" | sed -n 's/^t //p' | head -n 1)
  if [ "$c" -ne 0 ] || [ -z "$t" ]; then exit "$c"; fi
  p= q= j=
  [ "$n" -ge ` + fmt.Sprint(maxFollowUp) + ` ] || for f in "$d/` + inboxDir + `"/*.md; do
    [ -e "${f%.md}.json" ] || continue
    b=${f##*/}; b=${b%.md}; g=${b##*-}
    case " $o $q " in *" $g "*) continue ;; esac
    p="$p $b" q="$q $g" j="$j${j:+,}\"$g\""
  done
  if [ -z "$p" ]; then
    if [ -z "$s" ] || [ -n "$r" ] || ended; then exit 0; fi
    mkdir -p "$d"; printf '%s' "$a" >"$d/` + askFile + `"
    r=1; turn "$d/` + askFile + `" "$s" "$@"
    continue
  fi
  r=
  mkdir -p "$d"
  {
    printf '%s' "$h"; sep=
    for b in $p; do printf '%s' "$sep"; cat "$d/` + inboxDir + `/$b.md"; sep='

'; done
  } >"$d/` + followUpFile + `"
  note ` + takenEvent + `
  turn "$d/` + followUpFile + `" '' "$@"
  if [ "$c" -ne 0 ]; then case $e in *"${nl}s"*) ;; *) exit "$c" ;; esac; fi
  note ` + consumedEvent + `
  o="$o $q" n=$((n+1))
done`

// Files the shell driver makes in its run directory.
const (
	// followUpFile is a follow-up turn's message, and askFile that of the turn
	// that asks for a status.
	followUpFile = "follow-up.md"
	askFile      = "ask-status.md"
	// lastMessageFile is the --output-last-message of a turn that is to end with
	// its status.
	lastMessageFile = "last-message.txt"
)

// statusPattern is the shell pattern of a status on one line: an object with one
// of the states statusOf takes. A quote in one of its strings is escaped, so
// text that quotes a status isn't taken for one.
func statusPattern() string {
	var p []string
	for _, state := range []string{StateBuilding, StateReview, StateHelp, StateDone, StateFinished} {
		p = append(p, `'{'*'"state":"`+state+`"'*'}'`)
	}
	return strings.Join(p, "|")
}

// shellArgv is a container's or sandbox's command for a segment: the
// driver, its run directory, the thread, the schema, the follow-up turns'
// heading, what asks for a status and codex's argv.
func shellArgv(dir string, spec segmentSpec) []string {
	return append([]string{"/bin/sh", "-c", shellDriver, "codex-segment", dir, spec.Thread, spec.Schema, interjectionHeader, spec.Ask, spec.Binary}, spec.Args...)
}

// credentialSuffixes mark a variable as a credential by its name.
var credentialSuffixes = []string{"_TOKEN", "_API_KEY", "_SECRET", "_PASSWORD"}

func credentialVar(name string) bool {
	for _, s := range credentialSuffixes {
		if strings.HasSuffix(strings.ToUpper(name), s) {
			return true
		}
	}
	return false
}

// containerHome points a container launch's codex at the Work's home
// (HOME, and CODEX_HOME in it, where codex keeps its sessions and any
// login made there) and a Linux PATH, and moves every credential out of
// env into the secrets the provider keeps in a file: each selected secret,
// the provider's key and any variable named as a credential
// (credentialVar). The host's own codex login is never in the home: a
// container binding signs in with a selected secret.
func containerHome(cfg Config, home string, env []string, selected map[string]string) ([]string, []string, error) {
	if home == "" || !filepath.IsAbs(home) {
		return nil, nil, fmt.Errorf("%w: the host gave the container no home for the Work", extension.ErrSandboxUnavailable)
	}
	codexHome := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexHome, 0o700); err != nil {
		return nil, nil, fmt.Errorf("%w: could not prepare the Work's home: %v", extension.ErrSandboxUnavailable, err)
	}
	secret := map[string]bool{}
	for name := range selected {
		if cfg.providerKey(name) {
			secret[providerKeyVar] = true
		} else {
			secret[cfg.secretVariable(name)] = true
		}
	}
	var out, secrets []string
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		switch {
		case k == "HOME" || k == "CODEX_HOME" || k == "TMPDIR" || k == "PATH" && cfg.Env["PATH"] == "":
		case secret[k] || credentialVar(k):
			secrets = append(secrets, kv)
		default:
			out = append(out, kv)
		}
	}
	out = append(out, "HOME="+home, "CODEX_HOME="+codexHome)
	if cfg.Env["PATH"] == "" {
		out = append(out, "PATH="+containerPath)
	}
	sort.Strings(out)
	sort.Strings(secrets)
	return out, secrets, nil
}

// apiHost is the host a binding's turns reach: its provider's, else
// OpenAI's.
func (c Config) apiHost() string {
	if c.Provider != nil {
		if u, err := url.Parse(c.Provider.BaseURL); err == nil && u.Hostname() != "" {
			if port := u.Port(); port != "" {
				return net.JoinHostPort(u.Hostname(), port)
			}
			return u.Hostname()
		}
	}
	return openaiHost
}

// SessionPaths are what resuming a session reads from the Work's container
// home (extension.SessionKeeper): the sessions in its CODEX_HOME, and
// nothing else there, such as a sign-in.
func SessionPaths() []string { return []string{".codex/sessions"} }

// LaunchNeeds is what every confined launch of a binding config needs
// (extension.LaunchNeeder): to write its working directory and to reach its
// model's API; none for a config the executor refuses.
func LaunchNeeds(raw json.RawMessage) extension.SandboxNeeds {
	c, err := ParseConfig(raw)
	if err != nil {
		return extension.SandboxNeeds{}
	}
	return extension.SandboxNeeds{Write: []string{"{workspace}"}, Hosts: []string{c.apiHost()}}
}

// VersionProbe is `<binary> --version` with the PATH a container launch
// runs it with (extension.VersionProber), so a container binding's codex
// is checked in its image; none for a config the executor refuses.
func VersionProbe(raw json.RawMessage) ([]string, []string) {
	c, err := ParseConfig(raw)
	if err != nil {
		return nil, nil
	}
	path := c.Env["PATH"]
	if path == "" {
		path = containerPath
	}
	return []string{c.Binary, "--version"}, []string{"PATH=" + path}
}
