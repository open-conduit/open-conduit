package cli

// helpWidth is the widest line the help prints, and helpScreen the most
// lines `open-conduit --help` takes. TestHelpFitsTheScreen holds every
// command to them: give a new flag a line of its own under its command.
const (
	helpWidth  = 100
	helpScreen = 40
)

// helpGroups is the command reference: `open-conduit --help` lists every
// command by its about, and `open-conduit COMMAND --help` prints COMMAND's
// texts from whichever groups list it. A command with no text here prints a
// help of its own (printHelp).
var helpGroups = []helpGroup{
	{"Set up", []helpEntry{
		{"try", "watch an agent do a task", ``},
		{"init", "connect GitHub, Slack, …", ``},
		{"config", "check or change config", `
  The config file (--file F names another than the default). Saved only when it is valid:
    config check               validate it offline (no daemon needed), and list the unfinished Work
                               applying it would end
    config path                print where it is
    config show                print it
    config get POINTER         print the value at a JSON pointer
    config set POINTER JSON    set the value at a JSON pointer
    config unset POINTER       remove it
    config edit                full-screen editor with the adapters' documented fields

  Includes, which bring other folders' or teams' config in:
    config include add [FOLDER] --parent SCOPE
                               include a folder's .open-conduit/config.json under SCOPE
    config include remove [FOLDER]
    config include add --name NAME --parent SCOPE
                               declare an include whose fragment is submitted to the daemon
    config include remove --name NAME
    config include show NAME   read a submitted include's fragment
    config include apply NAME FILE [--hash H] [--key K]
                               submit one (needs configure covering its parent)

  The running daemon (needs the daemon):
    config validate FILE       validate against its registrations
    config apply FILE [--generation N] [--key K]
                               make FILE its next generation; --generation applies only if N is
                               still current, for scripted compare-and-swap
    config export [FILE]       write the running generation as a config file, secret references as
                               references (needs the admin role). FILE defaults to the daemon's
                               config file, and - prints it; it never replaces a file

  A stored generation the daemon refuses to serve (daemon stopped):
    config export --offline FILE
                               write it out whole, with every included scope in it (FILE - prints
                               it)
    config apply --offline FILE [--generation N] [--config PATH]
                               publish the edited copy, or a config file, as the next generation,
                               under the rules of any apply. A submitted include FILE gives no
                               scopes for keeps its stored ones. FILE is checked against the
                               packages beside the daemon's config file (--config) and the policy
                               OPEN_CONDUIT_POLICY names

    Both take these, to work from the store alone, with no state directory:
      --database-location LOC              where the store is
      --database-backend NAME              the storage backend it is in
      --database-password-command PATH     a command that prints its password
      --database-password-arg ARG          an argument for that command; give it once for each
      --database-password-file PATH        or a file that holds the password
`},
		{"profile", "pick a remote daemon", `
  profile list [--json]      the named daemons in the CLI's own config (cli.json beside config.json)
  profile show [NAME]        one of them
  profile use NAME           use it for every command
  profile use --none         go back to the local daemon
  profile path               where cli.json is

  Each profile has an endpoint, a token_file or token_env (the variable holding the token, never the
  token) and, for https, ca_file, client_cert and client_key. --profile NAME or OPEN_CONDUIT_PROFILE
  picks one for a single command. Flags and environment variables still win, and an endpoint from
  either sets the profile aside.
`},
		{"secret", "store a token or key", `
  secret set NAME [--store keyring|file|SCHEME]
                             store a value read from stdin, never an argument, and print the
                             reference to put in the config
  secret path                where the secrets file is
`},
		{"adapters", "list the integrations", `
  adapters [TYPE] [--json]   the registered integrations and the fields each takes
`},
		{"serve", "run the daemon here", `
  serve [flags]              run the daemon in this terminal (service runs it in the background)

  What it runs on:
    --config PATH                    the config file (default ~/.config/open-conduit/config.json, or
                                     OPEN_CONDUIT_CONFIG)
    --policy FILE                    limits the config can't raise, read once at start (or
                                     OPEN_CONDUIT_POLICY)
    --toolbelt-dir DIR               where the os binary is (default beside open-conduit)
    --lifecycle-log PATH             where its lifecycle records go (default
                                     DATA_DIR/logs/lifecycle.jsonl)
    --dry-run                        make no external writes, and run agents as cheap stubs
    --no-telemetry                   turn off the anonymous usage reports, as
                                     OPEN_CONDUIT_NO_TELEMETRY=1 and DO_NOT_TRACK=1 do
    --no-updates                     install no release through the daemon or its web view, for a
                                     binary a package manager, an image or a fleet manages;
                                     open-conduit upgrade still works on the machine

  How often it does things:
    --poll-interval 1s               look for work to start
    --lease-duration 1m              how long after a crash a running attempt waits to be recovered
    --retention-interval 10m         remove history past what the config keeps
    --sweep-interval 6h              remove workspaces nothing uses
    --call-timeout 5s                how long a route or a container runtime may take to answer

  Webhooks (these override the config's settings.webhooks for this run):
    --webhook-addr 127.0.0.1:8787    listen for webhooks here; any free local port will do
    --tunnel TYPE                    reach it through a tunnel a package provides, such as ngrok or
                                     cloudflared
    --tunnel-config JSON             that tunnel's config
    --public-url URL                 or the URL that already reaches it
    --no-tunnel                      start no tunnel

  The web view (any --web flag turns it on; open-conduit web url prints its sign-in URL):
    --web                            serve the web view from the daemon
    --web-addr 127.0.0.1:7420        where it listens
    --web-host open-conduit.localhost
                                     the name it answers to
    --web-subject-header HEADER      behind a sign-in proxy that passes each person's own credential
                                     in HEADER, act for that person
    --web-token-file FILE            with it, the credential to use in place of yours
                                     (auth add … --act-for operator)
    --web-name NAME                  name the deployment beside the wordmark
    --web-portal-url URL             link back to the portal in front of the view: https:// or a
                                     path starting with /
    --web-portal-label LABEL         what that link says (default Portal)
    --web-theme-domain DOMAIN        share the light or dark choice with your own site, in a cookie
                                     on DOMAIN (the view's host or a domain above it); without it
                                     the choice is the view's alone
    --web-no-shell                   leave out the commands it would suggest, for people who can't
                                     run any on the daemon's machine (someone else hosts it)
    --web-bar-script PATH            let a script the proxy in front serves at PATH on the view's
                                     own origin draw the bar at the top, and show the status and
                                     administration pages as one group

  The management API over the network (off by default):
    --management-addr HOST:PORT      serve it here, over TLS
    --management-tls-cert FILE       the certificate
    --management-tls-key FILE        its private key
    --management-client-ca FILE      ask for client certificates from this CA (mutual TLS)
    --management-trusted-proxy       or serve plaintext on a loopback address, to a local proxy that
                                     terminates TLS

  Under an orchestrator:
    --probe-addr 0.0.0.0:8080        also serve /livez and /readyz, with no credential, for its
                                     probes
    --after-stop exit|park           once stopped while quiescent, exit 0 (the default), or let go
                                     of everything and park, for a manager that restarts any process
                                     that exits; a start parks too until open-conduit quiescence
                                     release
    --release-stop INSTANCE          release that instance's stop as part of this start, and run
                                     instead of parking, as after an upgrade that quiescence release
                                     refuses; it names one stop, so it releases no later one

  Backups:
    --backup-interval 24h            take an online backup this often; 0 turns them off
    --backups-kept 7                 how many to keep
    --backup-dir DIR                 where they go (default DATA_DIR/backups)

  Before a first start on a newer record format, a verified pre-upgrade-<time> bundle goes in the
  backup directory, and the daemon won't start without one:
    --upgrade-bundles-kept 3         how many of these to keep
    --upgrade-bundles-max-age 0      and for how long (0: no limit)
    --no-upgrade-bundle              take none for this run

  State shared with other hosts:
    --accept-policy sha256:DIGEST|none
                                     run under this policy, or none, in place of the one the state
                                     last ran under; it names one policy, so it accepts no later
                                     change
    --adopt-config GENERATION        replace this stored generation, which doesn't validate on this
                                     host, with this host's config file for every host; it names one
                                     generation

  Restore a bundle in place before serving, as backup restore --in-place does. It happens once: a
  start that finds the directory restored from the bundle serves it as it is:
    --restore BUNDLE                 the bundle
    --restore-start-config FILE      start on this config instead of the bundle's
    --restore-trust-key KEYS         the keys that may have signed it
    --restore-accept-unsigned        take a bundle with no signature
    --restore-database-location LOC  put the database here
    --restore-database-password-command PATH
                                     a command that prints its password
    --restore-database-password-arg ARG
                                     an argument for that command; give it once for each
    --restore-database-password-file PATH
                                     or a file that holds the password
    --restore-archive NAME           put the archived Events in this event archive
    --restore-archive-location LOC   at this location
    --restore-archive-password-command PATH, --restore-archive-password-arg ARG,
    --restore-archive-password-file PATH
                                     its password, as for the database
    --restore-artifacts NAME         put the artifacts in this artifact store
    --restore-artifacts-location LOC
                                     at this location
    --restore-artifacts-command PATH
                                     the provider that serves the store, when open-conduit doesn't
    --restore-artifacts-arg ARG      an argument for that command; give it once for each

  Or restore a raw database replica into a state directory holding no database, drained. A start
  that finds a database serves it and leaves the replica alone:
    --restore-replica DATABASE       the replica
    --restore-artifacts-from DIR     copy the artifacts from here, or name a store with
                                     --restore-artifacts and its flags above
    --restore-archive-from DIR       copy the archived Events from here
    --restore-start-config FILE      start on this config instead of the replica's
`},
		{"service", "run it in the background", ``},
	}},
	{"Observe", []helpEntry{
		{"health", "is the daemon ready", `
  health                     the daemon's state and components; exits 1 unless it is ready
`},
		{"quiescence", "is anything in flight", `
  quiescence                 what is in flight, or when the daemon is next due; exits 1 unless it is
                             quiescent
  quiescence stop            stop the daemon only if it is quiescent, recording when it is next due
  quiescence last-stop       with the daemon stopped, read that record (open-conduit.last-stop.v1)
  quiescence release         let the next start under serve --after-stop park run instead of
                             parking; exits 0 unless it failed, including when there is nothing to
                             release

  last-stop and release take these, to work from the store alone, with no state directory:
    --database-location LOC              where the store is
    --database-backend NAME              the storage backend it is in
    --database-password-command PATH     a command that prints its password
    --database-password-arg ARG          an argument for that command; give it once for each
    --database-password-file PATH        or a file that holds the password
`},
		{"drain", "stop starting new runs", `
  drain [--reason TEXT]      stop starting attempts so the state can be moved; exits 1 until it is
                             safe to move
  drain status               whether it is
  drain end                  start attempts again
`},
		{"doctor", "check the whole setup", `
  doctor [--check-secrets] [--json]
                             check the config, its bindings, the agent CLIs and the daemon;
                             --check-secrets also signs in to each service with its credential
`},
		{"plan-usage", "how much plan is left", `
  plan-usage [--json]        how much of each Claude or ChatGPT plan your agents run on is used, and
                             when it resets, as the last turn on it was told
`},
		{"spend", "tokens and cost by model", `
  spend [--days N | --months N] [--top N] [--json]
                             tokens and cost by model, then by day (the last 30) or month, with what
                             a plan's turns would have cost kept apart from what a key's did, and
                             each budget with how much of it is used and when it resets; --top
                             lists the N Work and runs that cost the most instead
  spend --person KIND:ID [--json]
                             what one person, such as github:octocat, has used of their own limits
`},
		{"scopes", "list the scopes", `
  scopes list [--parent-id ID] [--enabled true|false]
  scopes get ID
`},
		{"work", "list the Work", `
  work list [--scope S] [--state STATE] [--kind KIND] [--parent-id ID] [--json]
  work get ID
`},
		{"runs", "list runs, read a log", `
  runs list [--scope S] [--work-id ID] [--state STATE] [--executor-binding NAME] [--executor NAME]
            [--work-kind KIND] [--outcome OUTCOME] [--json]
  runs get ID
  runs log ID [--follow] [--transcript] [--range bytes=A-B]
                             a run's output; --follow follows a running turn
`},
		{"events", "list the Events", `
  events list [--scope S] [--work-id ID] [--type TYPE] [--after-sequence N] [--json]
  events get ID
  events chain ID            the Events that caused it, back to the first
`},
		{"executions", "list the executions", `
  executions list [--scope S] [--work-id ID] [--state STATE] [--json]
  executions get ID
`},
		{"waits", "what Work is waiting for", `
  waits list [--scope S] [--work-id ID] [--execution-id ID] [--state STATE] [--json]
  waits get ID
`},
		{"artifacts", "files that runs kept", `
  artifacts list [--work-id ID] [--execution-id ID] [--kind KIND] [--json]
  artifacts cat ID [--range bytes=A-B]
`},
		{"route", "how an Event was routed", `
  route KEY [--scope S] [--limit N]
                             explain how a key's newest N Events (50) were routed (KEY: ENG-12,
                             issue/ENG-12, #12 or an external ID)
  route --trace TYPE|SAMPLE --scope S
                             dry-run how an Event would route now (nothing is recorded)
      [--source SRC]                       the Event's source
      [--key-source S --key-external-id X] the key it carries
      [--work-id W]                        the Work it is about
      [--schema S --data JSON]             its payload
  route --samples --scope S  the sample Events the scope's routes offer for --trace
`},
		{"actions", "", `
  actions list (--scope S | --work W) [--json]
                             the actions extensions offer there now
`},
		{"tui", "watch in the terminal", `
  tui                        the run history in the terminal
`},
		{"web", "watch in a browser", `
  web [flags]                serve the web view on this machine, and print its sign-in URL
  web url [--addr ADDR] [--host NAME]
                             print the sign-in URL again (it lasts across restarts)

    --addr 127.0.0.1:7420            where it listens (or OPEN_CONDUIT_WEB_ADDR)
    --host open-conduit.localhost    the name it answers to (or OPEN_CONDUIT_WEB_HOST)
    --no-updates                     leave out the update page (installing a release from it needs
                                     the admin role)

  Behind a sign-in proxy, or for other people:
    --subject-header HEADER          act for the person whose credential the proxy passes in HEADER;
                                     the view's own credential needs --act-for operator, and the
                                     proxy is the only sign-in
    --name NAME                      name the deployment beside the wordmark
    --portal-url URL                 link back to the portal in front of the view: https:// or a
                                     path starting with /
    --portal-label LABEL             what that link says (default Portal)
    --theme-domain DOMAIN            share the light or dark choice with your own site, in a cookie
                                     on DOMAIN (the view's host or a domain above it)
    --no-shell                       leave out the commands it would suggest, for people who can't
                                     run any on the daemon's machine
    --bar-script PATH                let a script the proxy in front serves at PATH on the view's
                                     own origin draw the bar at the top
`},
	}},
	{"Control", []helpEntry{
		{"work", "create, retry, cancel, …", `
  work create --scope S --binding B [--title T] [--text TEXT] [--key K | --idempotency-key K]
                             give a binding a task by hand, as Start Work does in the web view: a
                             title, some text or both
      [--kind K]             its kind, when not manual.task: a namespace, a dot and a name
      [--schema S --data JSON]
                             in place of a title and text, a payload of another schema, which is
                             named as a kind is; it needs a --kind
      [--wait [--timeout D] [--cancel-on-timeout] [--accept-handoff] [--fail-fast]]
                             with --wait, wait for the Work to end as work wait does (--timeout
                             counts creation)
  work wait ID [--timeout D] [--cancel-on-timeout] [--accept-handoff] [--fail-fast]
                             wait for the Work to end; prints {result, work, latest_run} and exits
                             0 completed, 1 failed, 2 cancelled, 3 timed out, 4 handed back,
                             5 invalid request or config, 6 conflict, 7 daemon unavailable,
                             8 credential refused, 9 not found, 10 other error, 64 usage (never
                             renumbered)

                             A retry that is due, input to read, or a wait on an event is still in
                             progress; a failed attempt ends it with 1 once its retries are
                             exhausted or blocked, or at once with --fail-fast. So does a run an
                             operator cancels, as the Work stays open but only a retry starts it
                             again; 2 is for the Work itself being cancelled. Work left ready with
                             no input to read and no retry due ends it too, as nothing runs until
                             more arrives: with 4 when its latest run handed back (0 with
                             --accept-handoff), 1 when that was interrupted or failed, and 0 when
                             it completed, as a scheduled job's does.
                             --timeout (e.g. 30m) exits 3, and --cancel-on-timeout cancels the Work
                             first. An unreachable daemon is ridden out for 2m before exiting 7
  work cancel|retry|hold|release ID [--revision N] [--reason TEXT] [--key K]
                             release also starts new Work past its scope's finish_first, and says
                             how much started Work waiting for a slot it then starts ahead of
  work interrupt ID [--revision N] [--reason TEXT] [--key K]
                             stop the running turn; the Work and its queued input stay for the next
  work rebind ID --binding B [--revision N] [--reason TEXT] [--key K]
                             run it on another binding
  work attach ID [--keep-held] [--stream]
                             hold, attach to the executor's session, release on exit; --stream
                             (automatic over https) runs it through the daemon
  work continuity ID [--json]
                             what the executor keeps for the Work between turns, such as its stored
                             conversation
  work continuity ID --clear [--revision N] [--reason TEXT] [--key K]
                             discard it, so the next turn starts as the first did (not while a turn
                             runs)
  work erase ID [--shared]
                             erase every word and file the daemon holds for ended Work, for good:
                             its messages, title, answers, summaries, artifacts and what its
                             executors and extensions keep. Its records stay, with their times,
                             states and usage. Needs the admin role. --shared also erases the
                             Events that other Work holds; without it, Work with any is refused.
                             Prints whether it is done or still going, which work get ID says too
  work wake ID --type T --delivery-id D --key-source S --key-external-id X [--revision N]
            [--schema S --data JSON] [--key K]
                             wake it with an Event
`},
		{"container", "attach to a container", `
  container attach ID [--stream]
                             attach to held Work's session in a container, as work attach does for
                             Work that ran in one
`},
		{"claim", "start on an issue or PR", `
  claim [SCOPE#]ITEM [--scope S] [--entry NAME]
                             start work by hand on an issue (12 on GitHub, ENG-12 on Linear or
                             Jira), whatever its labels, or on an open PR a pull_requests route
                             admits (the scope's claim action). SCOPE may be left out when only one
                             scope's claim takes such an ITEM. Where a scope reads several GitHub
                             repositories, acme/tracker#12 says which one's 12
`},
		{"actions", "what extensions offer", `
  actions run PROVIDER ID (--scope S | --work W) [--input TEXT] [--opening TEXT] [--key K]
                             invoke one as the local operator
`},
		{"events", "skip, reroute or emit", `
  events skip ID [--reason TEXT]
  events reroute ID [--reason TEXT]
  events emit --scope S --type T --delivery-id D [--key-source S --key-external-id X] [--work-id W]
              [--causation-id E] [--schema S --data JSON] [--key K]
`},
		{"executions", "cancel one", `
  executions cancel ID [--revision N] [--reason TEXT] [--key K]
`},
		{"scopes", "look for news now", `
  scopes reconcile ID [--revision N]
                             look for news on the scope's sources now
`},
	}},
	{"Maintain", []helpEntry{
		{"auth", "tokens and operators", `
  Your own token:
    auth rotate                      replace it
    auth recover                     (daemon stopped) revoke every operator credential and write a
                                     fresh token file

  Other people's and programs':
    auth operators                   list the operator credentials
    auth add NAME --out FILE         issue one, recorded as operator:NAME, and write it to FILE
      --role admin|configure|operate|view
                                     what it may do (default operate, or only its --grants)
      --grants SCOPE=ROLE,...        view, operate or configure at each scope's subtree
      --ttl DURATION                 expire after this long, e.g. 8h
      --act-for KIND                 let it act for KIND:ID subjects (operator: for operators,
                                     within both's authority)
      --for-host                     mark one you made for the host's own use, not a person's, which
                                     the web view lists apart
    auth revoke TOKEN_ID [--reason TEXT] [--key K]

  Sign-in through an identity provider (needs the admin role):
    auth issuers                     list the issuers you trust
    auth issuer set ID --type TYPE   trust one; its credentials are recorded as operator:ID:SUBJECT
      --config JSON                  the type's config
      --groups JSON                  the role each of their groups gets
      --grants JSON                  the scoped roles their groups get: rows of {group, scope, role}
    auth issuer remove ID            stop trusting it
`},
		{"backup", "back up and restore", `
  Bundles (create and restore --in-place need the daemon stopped):
    backup create DEST               write a verified bundle of the state directory to DEST, signed
                                     with settings.backup.signing_key
      --unsigned                     or not signed
    backup verify BUNDLE             check one without restoring anything
    backup keygen FILE               write a new signing key to FILE, and print its public key

    backup restore BUNDLE            put a bundle's database, artifacts and archived Events in
                                     place, write a fresh operator token, and report why the config
                                     generation would not validate against the installed packages
      --to DIR                       in a new state directory
      --in-place                     or in the daemon's own, moving what it replaces to
                                     before-restore-*
      --start-config FILE            start on this config instead of the bundle's
      --database-location LOC        put the database in this empty location, claimed for the
                                     bundle's installation
      --database-backend NAME        in this storage backend rather than the bundle's own,
                                     converting its state
      --database-password-command PATH
                                     a command that prints the database's password
      --database-password-arg ARG    an argument for that command; give it once for each
      --database-password-file PATH  or a file that holds the password
      --archive NAME                 put the archived Events in this event archive
      --archive-location LOC         at this empty location
      --archive-password-command PATH, --archive-password-arg ARG, --archive-password-file PATH
                                     its password, as for the database
      --artifacts NAME               put the artifacts in this artifact store
      --artifacts-location LOC       at this empty location
      --artifacts-command PATH       the provider that serves the store, when open-conduit doesn't
      --artifacts-arg ARG            an argument for that command; give it once for each
      --take-over-storage            replace another installation's claim on a named location

    backup restore-replica DATABASE  publish a directory from a raw database replica, drained, never
                                     over a database, and report the artifacts and retired Events it
                                     couldn't bring back
      --to DIR | --in-place          where, as for restore
      --artifacts-from DIR           copy the artifacts from here, or name a store with --artifacts
                                     and its flags, as for restore
      --archive-from DIR             copy the archived Events from here
      --start-config FILE            start on this config instead of the replica's

  Destinations (the ones named in settings.backup.destinations):
    backup list DESTINATION          list its bundles
    backup fetch DESTINATION BUNDLE DIR
                                     download a bundle to DIR
    backup prune DESTINATION         delete old bundles, counting only those that pass the signature
                                     check: manifest first, then the shared parts no remaining
                                     bundle names, leaving anything stored in the last 24 hours that
                                     no bundle names yet
      --keep N                       keep the newest N scheduled ones, by their manifests' time
      --keep-within DURATION         and any newer than this

  Signatures and config (verify, restore, fetch and prune):
      --trust-key KEYS               the keys that may have signed a bundle, in place of
                                     settings.backup.trust_keys; fetch and prune need one or the
                                     other, or --accept-unsigned
      --accept-unsigned              take a bundle with no signature
      --config FILE                  the config file to read settings.backup from
`},
		{"state", "check the stored state", `
  state check [--json]       (daemon stopped) diagnose the state directory: permissions, schema,
                             integrity, artifacts, drain status
`},
		{"portability", "what a move would break", `
  portability                what is tied to this machine, before a move; exits 1 unless nothing is
                             and it is drained
`},
		{"extension", "manage packages", ``},
		{"dev", "try a package you write", ``},
		{"upgrade", "install a new release", ``},
		{"version", "print the version", ``},
	}},
}

// globalHelp is `open-conduit help flags`: the flags that go before a
// command, with what each falls back to.
const globalHelp = `Usage: open-conduit [flags] COMMAND

These go before the command and say which daemon it talks to. On the daemon's own machine you need
none of them.

  --endpoint URL       the daemon's address, unix:///path or https://host:port; then
                       OPEN_CONDUIT_ENDPOINT, then the socket
  --socket PATH        its socket; then OPEN_CONDUIT_SOCKET, then DATA_DIR/management.sock
  --token-file PATH    your token's file, which must be a private 0600 file; then OPEN_CONDUIT_TOKEN
                       (the token itself, as CI hands over a secret), then OPEN_CONDUIT_TOKEN_FILE,
                       then DATA_DIR/private/operator.token. There is no flag for the token itself,
                       and it is never printed
  --data-dir DIR       the daemon's state directory; then OPEN_CONDUIT_DATA_DIR, then
                       $XDG_STATE_HOME/open-conduit or ~/.local/state/open-conduit
  --profile NAME       a daemon named in the CLI's own config (open-conduit profile --help); then
                       OPEN_CONDUIT_PROFILE

  For an https endpoint:
  --ca-file PEM        the CA its certificate must chain to; then OPEN_CONDUIT_CA_FILE
  --client-cert PEM    a client certificate to present; then OPEN_CONDUIT_CLIENT_CERT
  --client-key PEM     its private key; then OPEN_CONDUIT_CLIENT_KEY
`

const helpFooter = `
Lists print a table; --json prints the records as JSON. Lists accept --limit and --cursor.
Controls without --revision act on the current revision; pass --revision N to act only if it is
still N. Mutations accept --key to retry safely with the same Idempotency-Key.
The flags that go before a command are in open-conduit help flags.
`
