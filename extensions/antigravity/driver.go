package antigravity

import (
	"encoding/json"
	"fmt"
	"path/filepath"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
)

// A segment's driver is one /bin/sh loop wherever the segment runs: on the
// host, in the host's process sandbox or in a container, neither of which can
// run the executor's own binary. It checks that the CLI is signed in, runs a
// turn on the segment's prompt, then one on the same conversation for whatever
// was injected meanwhile, until nothing is pending.
//
// The driver is as confined as the agent is, so it reaches none of the host's
// records: the CLI's events and its own are its output, which the host's
// wrapper keeps. What it needs of a turn's events itself it reads as they
// pass, and it holds everything else it reads after a turn, but for the inbox,
// in its arguments: a turn may empty the run directory, or change what is
// there, at any time.

// Files in a segment's run directory: the prompt, which the host writes, and
// those the driver makes.
const (
	promptFile = "prompt.md"
	// followUpFile is a follow-up turn's message.
	followUpFile = "follow-up.md"
	// toolbeltFolder is a workspace folder of the run's own, which holds the
	// toolbelt's MCP server in mcpFile. The CLI has no flag for one: it reads
	// its home's, which every run shares, and each workspace folder's
	// (--add-dir). The project's own folder is left alone.
	toolbeltFolder = "toolbelt"
	mcpFile        = toolbeltFolder + "/.agents/mcp_config.json"
)

// Files in a segment's records.
const (
	eventsFile = "events.jsonl"
	errFile    = "err.log"
)

const maxFollowUp = 20

// The driver's own events, on its output among the CLI's. takenEvent says
// which injected Events a follow-up turn is about to be given, and
// consumedEvent that it has had them, by their digests. signedOutEvent and
// noToolbeltEvent say why no turn was started.
const (
	takenEvent      = "open-conduit.taken"
	consumedEvent   = "open-conduit.consumed"
	signedOutEvent  = "open-conduit.signed_out"
	noToolbeltEvent = "open-conduit.no_toolbelt"
)

// segmentSpec is what a segment's driver is told of its turns.
type segmentSpec struct {
	// Binary is the Antigravity CLI, Settings its settings for these runs
	// (--settings) and Args the other options every turn passes.
	Binary   string
	Settings string
	Args     []string
	// Conversation is the one to resume; empty starts a new one.
	Conversation string
	// MCP is the content of mcpFile, and Toolbelt the `os` it runs; both are
	// empty without a toolbelt.
	MCP, Toolbelt string
}

// shellDriver's arguments are the run directory, the conversation to resume
// ("" for a new one), what a follow-up turn's events come under, mcpFile's
// content and the `os` in it ("" for none), then the CLI, --settings, its
// value and the options every turn passes. It exits with the last turn's
// status.
//
// Signed out, a run opens a browser if it can, waits a minute for someone to
// sign in and only then fails, so the driver asks first. It takes the CLI's
// word only where that says plainly that there is no sign-in: any other failure
// to answer, such as an older version that can't, is left for the turn. The
// CLI also carries on without an MCP server it couldn't start, and says
// nothing, so the driver looks for `os` itself.
//
// turn leaves the CLI's status in c and, in e, a line "t <id>" for the
// conversation its first event says it is on. That event comes before
// anything else, so pass reads its output a line at a time only until then, and
// tee takes the rest: read takes nothing past its line from a pipe. Nothing is
// opened by name while the CLI runs, as a copy tee made would be: a turn may
// have removed a file by then, and Seatbelt refuses to open /dev/fd. pass
// outlives a stop's signals, so what the CLI says as it ends is kept; what
// turn learns, and the CLI's status, come past the pipe on 3.
var shellDriver = `d=$1 t=$2 h=$3 m=$4 o=$5 nl='
'; shift 5
say() { printf '\n{"event":"%s"}\n' "$1"; }
pass() {
  trap '' HUP INT TERM
  i=
  while [ -z "$i" ]; do
    IFS= read -r l && z=$nl || z=
    printf '%s' "$l$z"
    case $l in
      '{"event":"init"'*'"conversation_id":"'*)
        i=${l#*'"conversation_id":"'} i=${i%%'"'*}; printf 't %s\n' "$i" >&3 ;;
    esac
    [ -n "$z" ] || return 0
  done
  exec tee 3>&-
}
turn() {
  p=$1; shift
  mkdir -p "$d"
  if [ -n "$m" ]; then mkdir -p "$d/` + toolbeltFolder + `/.agents" && printf '%s\n' "$m" >"$d/` + mcpFile + `"; fi
  if [ -n "$t" ]; then set -- "$@" --conversation "$t"; fi
  { e=$nl$({ { "$@" <"$p" 3>&- 4>&-; echo "c $?" >&3; } | (pass >&4 4>&-); } 3>&1); } 4>&1
  c=${e##*"${nl}c "} c=${c%%"$nl"*}
  c=${c:-143}
}
note() { printf '\n{"event":"%s","inputs":[%s]}\n' "$1" "$j"; }
if [ -n "$o" ] && ! command -v "$o" >/dev/null 2>&1; then
  echo "the toolbelt's os command is not there: $o" >&2
  say ` + noToolbeltEvent + `
  exit 1
fi
if w=$("$1" "$2" "$3" login --status 2>&1 </dev/null); then :; else
  case $w in *'not signed in'*|*'is not set'*)
    printf '%s\n' "$w" >&2
    say ` + signedOutEvent + `
    exit 1 ;;
  esac
fi
turn "$d/` + promptFile + `" "$@"
n=0 a=
while :; do
  [ -n "$t" ] || t=$(printf '%s\n' "$e" | sed -n 's/^t //p' | head -n 1)
  if [ "$c" -ne 0 ] || [ -z "$t" ] || [ "$n" -ge ` + fmt.Sprint(maxFollowUp) + ` ]; then exit "$c"; fi
  b= q= j=
  for f in "$d/` + inboxDir + `"/*.md; do
    [ -e "${f%.md}.json" ] || continue
    k=${f##*/}; k=${k%.md}; g=${k##*-}
    case " $a $q " in *" $g "*) continue ;; esac
    b="$b $k" q="$q $g" j="$j${j:+,}\"$g\""
  done
  [ -n "$b" ] || exit 0
  mkdir -p "$d"
  {
    printf '%s' "$h"; sep=
    for k in $b; do printf '%s' "$sep"; cat "$d/` + inboxDir + `/$k.md"; sep='

'; done
  } >"$d/` + followUpFile + `"
  note ` + takenEvent + `
  turn "$d/` + followUpFile + `" "$@"
  if [ "$c" -ne 0 ]; then case $e in *"${nl}t "*) ;; *) exit "$c" ;; esac; fi
  note ` + consumedEvent + `
  a="$a $q" n=$((n+1))
done`

// driverArgv is the command that runs a segment in dir.
func driverArgv(dir string, spec segmentSpec) []string {
	return append([]string{"/bin/sh", "-c", shellDriver, "antigravity-segment", dir, spec.Conversation, interjectionHeader, spec.MCP, spec.Toolbelt,
		spec.Binary, "--settings", spec.Settings}, spec.Args...)
}

// toolbeltTools are the tools `os mcp` always serves. The agent is given
// them outright: any other, it finds by reading the schema files the CLI
// leaves in its home.
var toolbeltTools = []string{"guide", "call", "read_context", "emit", "create_work", "cancel_work", "wait", "declare_outcome"}

// mcpConfig is mcpFile's content: the toolbelt's server, which runs os with
// env. Without env the server takes its endpoint and token file from the CLI's
// own environment, as in a container.
func mcpConfig(os string, env map[string]string) string {
	tools := map[string]any{}
	for _, name := range toolbeltTools {
		tools[name] = map[string]any{"eager": true}
	}
	// The CLI gives up on a tool call after three minutes unless told, which
	// is sooner than one that waits for the daemon to be upgraded.
	server := map[string]any{"command": os, "args": []string{"mcp"}, "timeoutSeconds": int(extension.MaxToolCall.Seconds()), "tools": tools}
	if len(env) > 0 {
		server["env"] = env
	}
	b, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{mcpServer: server}})
	return string(b)
}

// turnArgs are the CLI's settings for a segment's runs and the options every
// turn passes. keyed says the run has a Gemini API key, which the CLI uses
// only when its settings say so, asker who the turn's status answers, and deny
// is every deny rule the launch keeps to (denied).
func (c Config) turnArgs(dir string, asker modelprovider.Asker, deny []string, keyed, toolbelt bool) (settings string, args []string) {
	set, permissions := map[string]any{}, map[string]any{}
	if keyed {
		set["modelProvider"] = "gemini"
	}
	if c.PermissionMode == AlwaysProceed {
		args = append(args, "--dangerously-skip-permissions")
	} else {
		args = append(args, "--mode", c.PermissionMode)
		// These take the place of the allow rules in the CLI's own settings.
		allow := append([]string{}, c.Allow...)
		if toolbelt {
			allow = append(allow, "mcp("+mcpServer+"/*)")
		}
		permissions["allow"] = allow
	}
	if len(deny) > 0 {
		permissions["deny"] = deny
	}
	if len(permissions) > 0 {
		set["permissions"] = permissions
	}
	// A message that starts with a slash is a message.
	args = append(args, "--disable-slash-commands", "--output-format", "stream-json")
	if c.Model != "" {
		args = append(args, "--model", c.Model)
	}
	if c.Effort != "" {
		args = append(args, "--effort", c.Effort)
	}
	if *c.Structured {
		schema, _ := json.Marshal(statusSchema(asker))
		args = append(args, "--json-schema", string(schema))
	}
	if toolbelt {
		args = append(args, "--add-dir", filepath.Join(dir, toolbeltFolder))
	}
	b, _ := json.Marshal(set)
	return string(b), append(args, c.ExtraArgs...)
}
