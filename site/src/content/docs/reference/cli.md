---
title: Command line
description: "Every open-conduit command and flag, as the CLI's own help prints them."
---

This page is generated from the CLI's help (`open-conduit help flags` and `open-conduit COMMAND --help`) by `make docs-gen`; `make docs-check` fails when it falls behind. Edit the source, not this page.

Every command takes the global flags before it, and `--help` after it:

```text
Usage: open-conduit [flags] COMMAND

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
```

```text
Lists print a table; --json prints the records as JSON. Lists accept --limit and --cursor.
Controls without --revision act on the current revision; pass --revision N to act only if it is
still N. Mutations accept --key to retry safely with the same Idempotency-Key.
The flags that go before a command are in open-conduit help flags.
```

## Set up

### `open-conduit try`

```text
Usage: open-conduit try [TASK] [--dir DIR] [--with AGENT] [--web-addr 127.0.0.1:PORT]

Watch a coding agent do one small task before you connect anything. You need the agent's CLI
(Claude Code, Codex or Antigravity), installed and signed in, and nothing else.

It says what the agent may do and asks before it starts. Then it runs a daemon with a config and
state of its own in a temporary directory, gives the agent the task, prints what the agent does, and
says where to watch in a browser or the terminal UI. What you have already set up is left as it is.
Ctrl-C stops everything and removes the directory.

  TASK                   what to ask for, in quotes (default: a task that shows an agent work, wait
                         and carry on)
  --dir DIR              the folder the agent works in, which is yours and stays (default: an empty
                         one in the temporary directory, removed with it)
  --with AGENT           the agent to use, such as claude, codex or agy (default: the first whose
                         CLI is installed)
  --web-addr ADDR        where the web view listens (default: a free port on 127.0.0.1)
```

### `open-conduit init`

```text
Usage: open-conduit init TYPE [flags]
       open-conduit init --with EXECUTOR

init TYPE adds one scope to the config: where work comes from, the agent that
does it and what that agent may do. init --with starts an executor's CLI on the
setup guide, to set it up with you (--with claude, --with codex, --with agy).

Types (from the registered extensions):
  antigravity  add a scope where Antigravity does tasks you give it by hand, in
               a folder (package antigravity 0.1.0)
  claude-code  add a scope where Claude Code does tasks you give it by hand, in
               a folder (package claude-code 0.1.0)
  codex        add a scope where Codex does tasks you give it by hand, in a
               folder (package codex 0.1.0)
  email        add a workspace-free scope whose agent answers mail sent to an
               address of yours (package email 0.1.0)
  github       add a scope that works a GitHub repository's issues (package
               github 0.1.0)
  jira         add a scope that works Jira projects' issues (package jira 0.1.0)
  linear       add a scope that works Linear teams' issues (package linear
               0.1.0)
  setup        a scope for setting Open Conduit up from the web view (package
               setup 0.1.0)
  slack        add a workspace-free scope whose agent works Slack threads
               (package slack 0.1.0)
  sns          add a scope that files CloudWatch alarms from an SNS topic as
               issues (package sns 0.1.0)

To see what a type's flags do: open-conduit init TYPE --help, for example
  open-conduit init antigravity --help
```

#### `open-conduit init antigravity`

```text
Usage: open-conduit init antigravity [--dir DIR] [--scope ID] [--config PATH]
         [--force] [--dry-run]

add a scope where Antigravity does tasks you give it by hand, in a folder
(package antigravity 0.1.0)

  --dir DIR               the folder the agent works in: a DIR that exists; left
                          out, the current directory
  --scope ID              the ID to give the scope this adds (default tasks)

Flags every type takes:
  --config PATH           the config file to add the scope to; left out, it is
                          the one open-conduit config path prints
  --force                 replace a scope that has the same ID
  --dry-run               print the config it would save, and save nothing
```

#### `open-conduit init claude-code`

```text
Usage: open-conduit init claude-code [--dir DIR] [--scope ID] [--config PATH]
         [--force] [--dry-run]

add a scope where Claude Code does tasks you give it by hand, in a folder
(package claude-code 0.1.0)

  --dir DIR               the folder the agent works in: a DIR that exists; left
                          out, the current directory
  --scope ID              the ID to give the scope this adds (default tasks)

Flags every type takes:
  --config PATH           the config file to add the scope to; left out, it is
                          the one open-conduit config path prints
  --force                 replace a scope that has the same ID
  --dry-run               print the config it would save, and save nothing
```

#### `open-conduit init codex`

```text
Usage: open-conduit init codex [--dir DIR] [--scope ID] [--config PATH]
         [--force] [--dry-run]

add a scope where Codex does tasks you give it by hand, in a folder (package
codex 0.1.0)

  --dir DIR               the folder the agent works in: a DIR that exists; left
                          out, the current directory
  --scope ID              the ID to give the scope this adds (default tasks)

Flags every type takes:
  --config PATH           the config file to add the scope to; left out, it is
                          the one open-conduit config path prints
  --force                 replace a scope that has the same ID
  --dry-run               print the config it would save, and save nothing
```

#### `open-conduit init email`

```text
Usage: open-conduit init email [--address ADDRESS] [--admit LIST]
         [--provider NAME | --imap HOST[:PORT] --smtp HOST[:PORT]]
         [--username NAME] [--password REF] [--dir FOLDER] [--scope ID]
         [--connection ID] [--config PATH] [--force] [--dry-run]

add a workspace-free scope whose agent answers mail sent to an address of yours
(package email 0.1.0)

  --address ADDRESS       the ADDRESS people write to, and the agent answers
                          from; left out, init asks
  --admit LIST            who is heard: a LIST of addresses and domains, with
                          commas between; left out, init asks
  --provider NAME         the mailbox's provider by NAME: gmail, fastmail,
                          icloud, yahoo; left out, init tells it from the
                          address or asks
  --imap HOST             for any other provider, the server mail is read from,
                          as HOST or HOST:PORT
  --smtp HOST             for any other provider, the server mail is sent
                          through, as HOST or HOST:PORT
  --username NAME         the NAME the mailbox signs in as, when it isn't the
                          address
  --password REF          where to read the mailbox's password, never the
                          password itself: a REF such as env:NAME or
                          keyring:NAME; left out, init asks for it, signs in
                          with it and stores it
  --dir FOLDER            the FOLDER agents run in, as it is, with its CLAUDE.md
                          and files; left out, init asks, and with none each
                          conversation gets a private folder
  --scope ID              the ID to give the scope this adds (default email)
  --connection ID         the ID of the email connection to add (default email)

Flags every type takes:
  --config PATH           the config file to add the scope to; left out, it is
                          the one open-conduit config path prints
  --force                 replace a scope that has the same ID
  --dry-run               print the config it would save, and save nothing
```

#### `open-conduit init github`

```text
Usage: open-conduit init github [--repo OWNER/NAME] [--require LABEL]
         [--checkout DIR | --no-workspace]
         [--executor claude-code|codex|antigravity] [--holds] [--scope ID]
         [--token REF | --broker URL --broker-id ID --broker-key REF]
         [--connection ID] [--config PATH] [--force] [--dry-run]

add a scope that works a GitHub repository's issues (package github 0.1.0)

  --repo OWNER/NAME       work the issues of OWNER/NAME; left out, of the GitHub
                          checkout you run this in
  --require LABEL         start an agent only on issues labelled LABEL, such as
                          agent; left out, on every open issue the repository's
                          owner, members or collaborators opened
  --checkout DIR          work each issue in a worktree of its own, made from
                          your clone in DIR; left out, from the current
                          directory when it is a clone of the repository
  --no-workspace          use no clone: agents get the GitHub tools and an empty
                          directory
  --executor AGENT        have AGENT do the work: claude-code, codex or
                          antigravity (default claude-code)
  --holds                 let an issue labelled scheduled wait for the time,
                          pull request or issue it names before an agent starts
                          on it
  --scope ID              the ID to give the scope this adds; left out, it is
                          the repository's name
  --token REF             where to read the GitHub token, never the token
                          itself: a REF such as env:GITHUB_TOKEN or
                          keyring:NAME; left out, it is the gh CLI's login
  --broker URL            sign in as a GitHub App whose key is held by the
                          broker at URL, instead of with --token
  --broker-id ID          with --broker, the ID the broker knows this daemon by
  --broker-key REF        with --broker, where to read the private key
                          registered with it: a REF, as for --token
  --connection ID         the ID of the GitHub connection to add, or to use if
                          the config has it; left out, it is github

Flags every type takes:
  --config PATH           the config file to add the scope to; left out, it is
                          the one open-conduit config path prints
  --force                 replace a scope that has the same ID
  --dry-run               print the config it would save, and save nothing
```

#### `open-conduit init jira`

```text
Usage: open-conduit init jira --site https://acme.atlassian.net
         --projects PROJ[,WEB] [--email E | --auth bearer] [--jql JQL]
         [--checkout DIR | --no-workspace]
         [--executor claude-code|codex|antigravity]
         [--github OWNER/REPO | --bitbucket WORKSPACE/SLUG --bitbucket-username EMAIL --bitbucket-token REF]
         [--fields customfield_1,…] [--scope ID] [--token REF] [--connection ID]
         [--config PATH] [--force] [--dry-run]

add a scope that works Jira projects' issues (package jira 0.1.0)

  --site URL              your Jira site's URL, such as
                          https://acme.atlassian.net; left out, init asks for it
  --projects PROJ[,WEB]   work the issues of these projects, by key: PROJ[,WEB];
                          left out, init asks for them
  --email EMAIL           the EMAIL of the Atlassian account the API token
                          belongs to; left out, init asks for it
  --auth KIND             how to sign in, a KIND: basic, with an email and API
                          token, or bearer, with a Data Center personal access
                          token (default basic)
  --jql JQL               work only the issues this JQL also matches
  --checkout DIR          work each issue in a worktree of its own, made from
                          your clone in DIR
  --no-workspace          use no clone: agents get the tracker's tools and an
                          empty directory, as they do without --checkout
  --executor AGENT        have AGENT do the work: claude-code, codex or
                          antigravity (default claude-code)
  --github OWNER/REPO     have agents open pull requests on the GitHub
                          repository OWNER/REPO; without it or --bitbucket they
                          can't open any
  --bitbucket WORKSPACE/SLUG
                          have agents open pull requests on the Bitbucket Cloud
                          repository WORKSPACE/SLUG instead
  --bitbucket-username EMAIL
                          with --bitbucket, the EMAIL of the account its API
                          token belongs to; left out, the token is an access
                          token
  --bitbucket-token REF   with --bitbucket, where to read its token: a REF, as
                          for --token
  --fields customfield_1,…
                          let routes match on these extra fields too, by ID:
                          customfield_1,…
  --scope ID              the ID to give the scope this adds; left out, it is
                          the first project's key
  --token REF             where to read the Jira token, never the token itself:
                          a REF such as env:NAME or keyring:NAME; left out, init
                          asks for the token and stores it
  --connection ID         the ID of the Jira connection to add, or to use if the
                          config has it; left out, it is jira
  --bitbucket-connection ID
                          with --bitbucket, the ID of its connection; left out,
                          it is bitbucket
  --github-connection ID  with --github, the ID of the GitHub connection to add,
                          or to use if the config has it; left out, it is github
  --github-token REF      with --github, where to read its token: a REF, as for
                          --token; left out, it is the gh CLI's login

Flags every type takes:
  --config PATH           the config file to add the scope to; left out, it is
                          the one open-conduit config path prints
  --force                 replace a scope that has the same ID
  --dry-run               print the config it would save, and save nothing
```

#### `open-conduit init linear`

```text
Usage: open-conduit init linear --teams ENG[,OPS] [--states unstarted,started]
         [--checkout DIR | --no-workspace]
         [--executor claude-code|codex|antigravity]
         [--github OWNER/REPO | --bitbucket WORKSPACE/SLUG --bitbucket-username EMAIL --bitbucket-token REF]
         [--agent-account NAME] [--scope ID] [--token REF] [--connection ID]
         [--config PATH] [--force] [--dry-run]

add a scope that works Linear teams' issues (package linear 0.1.0)

  --teams ENG[,OPS]       work the issues of these teams, by key: ENG[,OPS];
                          left out, init asks for them
  --states TYPE[,TYPE]    start an agent only on issues whose status has one of
                          these types: TYPE[,TYPE]; left out, unstarted or
                          started
  --checkout DIR          work each issue in a worktree of its own, made from
                          your clone in DIR
  --no-workspace          use no clone: agents get the tracker's tools and an
                          empty directory, as they do without --checkout
  --executor AGENT        have AGENT do the work: claude-code, codex or
                          antigravity (default claude-code)
  --github OWNER/REPO     have agents open pull requests on the GitHub
                          repository OWNER/REPO; without it or --bitbucket they
                          can't open any
  --bitbucket WORKSPACE/SLUG
                          have agents open pull requests on the Bitbucket Cloud
                          repository WORKSPACE/SLUG instead
  --bitbucket-username EMAIL
                          with --bitbucket, the EMAIL of the account its API
                          token belongs to; left out, the token is an access
                          token
  --bitbucket-token REF   with --bitbucket, where to read its token: a REF, as
                          for --token
  --agent-account NAME    the NAME of a Linear user whose comments always count
                          as an agent's, not a person's
  --scope ID              the ID to give the scope this adds; left out, it is
                          the first team's key
  --token REF             where to read the Linear token, never the token
                          itself: a REF such as env:NAME or keyring:NAME; left
                          out, init asks for the token and stores it
  --connection ID         the ID of the Linear connection to add, or to use if
                          the config has it; left out, it is linear
  --bitbucket-connection ID
                          with --bitbucket, the ID of its connection; left out,
                          it is bitbucket
  --github-connection ID  with --github, the ID of the GitHub connection to add,
                          or to use if the config has it; left out, it is github
  --github-token REF      with --github, where to read its token: a REF, as for
                          --token; left out, it is the gh CLI's login

Flags every type takes:
  --config PATH           the config file to add the scope to; left out, it is
                          the one open-conduit config path prints
  --force                 replace a scope that has the same ID
  --dry-run               print the config it would save, and save nothing
```

#### `open-conduit init setup`

```text
Usage: open-conduit init setup [--scope ID]
         [--base-url URL --models M1,M2 [--api-key-secret NAME | --no-api-key]]
         [--config PATH] [--force] [--dry-run]

a scope for setting Open Conduit up from the web view (package setup 0.1.0)

  --scope ID              the ID to give the scope this adds (default setup)
  --base-url URL          run sessions on the OpenAI-compatible endpoint
                          (OpenRouter, LiteLLM, a local server) at URL, such as
                          https://openrouter.ai/api/v1; left out, they run on
                          Claude Code
  --models M1,M2          with --base-url, the endpoint's models a session may
                          choose from: M1,M2, the first being the default
  --api-key-secret NAME   with --base-url, the NAME of the stored secret that
                          holds the endpoint's API key, never the key itself;
                          left out, it is model-api-key
  --no-api-key            with --base-url, send no API key, for an endpoint that
                          takes none

Flags every type takes:
  --config PATH           the config file to add the scope to; left out, it is
                          the one open-conduit config path prints
  --force                 replace a scope that has the same ID
  --dry-run               print the config it would save, and save nothing
```

#### `open-conduit init slack`

```text
Usage: open-conduit init slack [--channel C…] [--start all|mention]
         [--dir FOLDER] [--name APP] [--scope ID] [--receiver socket|http]
         [--public-url URL]
         [--bot-token REF (--app-token REF | --signing-secret REF) --team T…]
         [--via slack-cli] [--no-open] [--connection ID] [--config PATH]
         [--force] [--dry-run]

add a workspace-free scope whose agent works Slack threads (package slack 0.1.0)

  --channel C…            watch the channel with the ID C… (or G…), not its
                          name; left out, init offers the channels the app is in
  --start WHICH           WHICH new threads start an agent: all, or mention for
                          only those that mention the app (default all)
  --dir FOLDER            the FOLDER agents run in, as it is, with its CLAUDE.md
                          and files; left out, init asks, and with none each
                          conversation gets a private folder
  --name APP              what to call the Slack APP, up to 35 characters
                          (default Open Conduit)
  --scope ID              the ID to give the scope this adds (default slack)
  --receiver HOW          HOW Slack's events arrive: socket, over a connection
                          the daemon opens, or http, posted to its webhook
                          listener (default socket)
  --public-url URL        with --receiver http, the https URL Slack reaches the
                          webhook listener at; left out, it is the config's
                          settings.webhooks.public_url
  --bot-token REF         where to read the app's bot token, never the token
                          itself: a REF such as env:NAME or keyring:NAME, given
                          with --team and --channel; left out, init creates the
                          app with you and asks for its tokens
  --app-token REF         with --bot-token, where to read the app-level token
                          (xapp-…): a REF
  --signing-secret REF    with --bot-token and --receiver http, where to read
                          the app's signing secret, instead of --app-token: a
                          REF
  --team T…               with --bot-token, the workspace's ID, T…
  --via slack-cli         create the app with slack-cli, the slack command,
                          instead of on Slack's page in the browser
  --no-open               print the page to open instead of opening the browser
  --connection ID         the ID of the Slack connection to add, or to use if
                          the config has it (default slack)
  --api-url URL           call Slack's API at URL instead of slack.com, for a
                          proxy or a test
  --bot-user ID           with --bot-token, the app's bot user ID (U…), which
                          --start mention needs; without --bot-token, init reads
                          it from Slack

Flags every type takes:
  --config PATH           the config file to add the scope to; left out, it is
                          the one open-conduit config path prints
  --force                 replace a scope that has the same ID
  --dry-run               print the config it would save, and save nothing
```

#### `open-conduit init sns`

```text
Usage: open-conduit init sns --file-in SCOPE [--scope ID] [--webhook-secret REF]
         [--config PATH] [--force] [--dry-run]

add a scope that files CloudWatch alarms from an SNS topic as issues (package
sns 0.1.0)

  --file-in SCOPE         the SCOPE whose GitHub repository the issues are
                          opened in; left out, init asks which
  --scope ID              the ID to give the scope this adds for the alarms
                          (default alarms)
  --webhook-secret REF    where to read the secret the webhook's URL is made
                          from, never the secret itself: a REF such as env:NAME
                          or keyring:NAME; left out, init makes one and stores
                          it

Flags every type takes:
  --config PATH           the config file to add the scope to; left out, it is
                          the one open-conduit config path prints
  --force                 replace a scope that has the same ID
  --dry-run               print the config it would save, and save nothing
```

### `open-conduit config`

```text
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
```

### `open-conduit profile`

```text
profile list [--json]      the named daemons in the CLI's own config (cli.json beside config.json)
profile show [NAME]        one of them
profile use NAME           use it for every command
profile use --none         go back to the local daemon
profile path               where cli.json is

Each profile has an endpoint, a token_file or token_env (the variable holding the token, never the
token) and, for https, ca_file, client_cert and client_key. --profile NAME or OPEN_CONDUIT_PROFILE
picks one for a single command. Flags and environment variables still win, and an endpoint from
either sets the profile aside.
```

### `open-conduit secret`

```text
secret set NAME [--store keyring|file|SCHEME]
                           store a value read from stdin, never an argument, and print the
                           reference to put in the config
secret path                where the secrets file is
```

### `open-conduit adapters`

```text
adapters [TYPE] [--json]   the registered integrations and the fields each takes
```

### `open-conduit serve`

```text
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
```

### `open-conduit service`

```text
Usage: open-conduit service install [--no-start] [serve flags] | uninstall | start | stop | status

Runs the daemon in the background as a per-user service: a launchd LaunchAgent
on macOS (~/Library/LaunchAgents/com.open-conduit.daemon.plist), a systemd user unit on
Linux (~/.config/systemd/user/open-conduit.service). It starts at login and restarts
if the daemon exits with an error.

install takes the same flags as serve (for example --webhook-addr 127.0.0.1:8787
--tunnel cloudflared) and the global --data-dir and --socket, and records the
config path, the state directory and a PATH that finds claude, codex or agy, git
and gh (and keeps the installer's own, where a tunnel's tool is found). Run it again
to change the flags or after installing a tool the daemon needs. Output goes to
<state>/logs/service.log. --no-start installs it without starting it.
```

## Observe

### `open-conduit health`

```text
health                     the daemon's state and components; exits 1 unless it is ready
```

### `open-conduit quiescence`

```text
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
```

### `open-conduit drain`

```text
drain [--reason TEXT]      stop starting attempts so the state can be moved; exits 1 until it is
                           safe to move
drain status               whether it is
drain end                  start attempts again
```

### `open-conduit doctor`

```text
doctor [--check-secrets] [--json]
                           check the config, its bindings, the agent CLIs and the daemon;
                           --check-secrets also signs in to each service with its credential
```

### `open-conduit plan-usage`

```text
plan-usage [--json]        how much of each Claude or ChatGPT plan your agents run on is used, and
                           when it resets, as the last turn on it was told
```

### `open-conduit spend`

```text
spend [--days N | --months N] [--top N] [--json]
                           tokens and cost by model, then by day (the last 30) or month, with what
                           a plan's turns would have cost kept apart from what a key's did, and
                           each budget with how much of it is used and when it resets; --top
                           lists the N Work and runs that cost the most instead
spend --person KIND:ID [--json]
                           what one person, such as github:octocat, has used of their own limits
```

### `open-conduit scopes`

```text
scopes list [--parent-id ID] [--enabled true|false]
scopes get ID
scopes reconcile ID [--revision N]
                           look for news on the scope's sources now
```

### `open-conduit work`

```text
work list [--scope S] [--state STATE] [--kind KIND] [--parent-id ID] [--json]
work get ID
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
```

### `open-conduit runs`

```text
runs list [--scope S] [--work-id ID] [--state STATE] [--executor-binding NAME] [--executor NAME]
          [--work-kind KIND] [--outcome OUTCOME] [--json]
runs get ID
runs log ID [--follow] [--transcript] [--range bytes=A-B]
                           a run's output; --follow follows a running turn
```

### `open-conduit events`

```text
events list [--scope S] [--work-id ID] [--type TYPE] [--after-sequence N] [--json]
events get ID
events chain ID            the Events that caused it, back to the first
events skip ID [--reason TEXT]
events reroute ID [--reason TEXT]
events emit --scope S --type T --delivery-id D [--key-source S --key-external-id X] [--work-id W]
            [--causation-id E] [--schema S --data JSON] [--key K]
```

### `open-conduit executions`

```text
executions list [--scope S] [--work-id ID] [--state STATE] [--json]
executions get ID
executions cancel ID [--revision N] [--reason TEXT] [--key K]
```

### `open-conduit waits`

```text
waits list [--scope S] [--work-id ID] [--execution-id ID] [--state STATE] [--json]
waits get ID
```

### `open-conduit artifacts`

```text
artifacts list [--work-id ID] [--execution-id ID] [--kind KIND] [--json]
artifacts cat ID [--range bytes=A-B]
```

### `open-conduit route`

```text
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
```

### `open-conduit actions`

```text
actions list (--scope S | --work W) [--json]
                           the actions extensions offer there now
actions run PROVIDER ID (--scope S | --work W) [--input TEXT] [--opening TEXT] [--key K]
                           invoke one as the local operator
```

### `open-conduit tui`

```text
tui                        the run history in the terminal
```

### `open-conduit web`

```text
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
```

## Control

### `open-conduit container`

```text
container attach ID [--stream]
                           attach to held Work's session in a container, as work attach does for
                           Work that ran in one
```

### `open-conduit claim`

```text
claim [SCOPE#]ITEM [--scope S] [--entry NAME]
                           start work by hand on an issue (12 on GitHub, ENG-12 on Linear or
                           Jira), whatever its labels, or on an open PR a pull_requests route
                           admits (the scope's claim action). SCOPE may be left out when only one
                           scope's claim takes such an ITEM. Where a scope reads several GitHub
                           repositories, acme/tracker#12 says which one's 12
```

## Maintain

### `open-conduit auth`

```text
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
```

### `open-conduit backup`

```text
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
```

### `open-conduit state`

```text
state check [--json]       (daemon stopped) diagnose the state directory: permissions, schema,
                           integrity, artifacts, drain status
```

### `open-conduit portability`

```text
portability                what is tied to this machine, before a move; exits 1 unless nothing is
                           and it is drained
```

### `open-conduit extension`

```text
Usage: open-conduit extension COMMAND [--config PATH]
  new NAME [--lang go|ts] [--dir DIR] [--module PATH] [--replace DIR] [--json]
                                start a package repository in DIR (default ./NAME) whose make check
                                passes first time: one operation, NAME.hello, its tests, a Makefile,
                                CI, a playbook and a README; it requires this release of
                                open-conduit (Go) or @open-conduit/sdk (--lang ts); --replace builds
                                against a checkout instead
  list [--json]                 installed packages (in <config dir>/extensions)
  inspect DIR [--json]          check a package directory offline
  check DIR [--json] [--allow NAME,…]
                                lint a package without starting it: manifest, compatibility with
                                this binary, the operations its playbooks name, certification.json;
                                says what to change for each problem
  install SOURCE | update SOURCE [--sha256 HEX] [--signature PATH|URL]
                                install a package, or replace an installed one (the old release is
                                kept for rollback); SOURCE is a package directory, or a release
                                .tar.gz as a path or URL (plain http needs --sha256); under
                                settings.extension_trust, a trusted publisher must have signed the
                                archive (its bundle is SOURCE.sigstore.json unless --signature names
                                it) or its digest be pinned
  rollback NAME                 swap back the release the last update replaced
  remove NAME [--force]         remove a package (refused while the config uses its types; its state
                                is kept)
  probe NAME [ARG=VALUE …] [--secret NAME=REFERENCE …] [--scope ID]
                                have the daemon run a read-only probe of one of its extensions, and
                                print what it found as JSON; --secret gives the probe a secret its
                                arguments name, as a reference, never a value; needs admin
                                  extension probe mcp.server url=https://mcp.example.com/mcp \
                                    bearer_secret=crm_token --secret crm_token=stored:crm_token
                                lists the tools an MCP server offers, as an entry takes them
  sign-in NAME [KIND] [ARG=VALUE …] [--secret NAME=REFERENCE …] [--port PORT]
                                sign in to an outside service in your browser, for an extension to
                                act with as you, and keep it as the stored secret NAME; needs admin
                                  extension sign-in linear mcp.server url=https://mcp.linear.app/mcp
                                signs in to an MCP server; extension sign-in linear does it again.
                                --port fixes the port of the address the browser comes back to,
                                http://127.0.0.1:PORT/callback, for a client registered with one
  sign-ins                      list the sign-ins, and which have to be made again
  sign-out NAME                 revoke a sign-in and forget it, unless the config uses it
  certify DIR [--json] [--report FILE]   run the conformance runner on a package
Changes take effect at the next open-conduit serve.
```

### `open-conduit dev`

```text
Usage: open-conduit dev [DIR] [--secret NAME=VALUE|NAME=env:VAR]... [--entry TYPE=JSON]...
                        [--agent PATH] [--web-addr 127.0.0.1:PORT]
Builds the extension package in DIR (default .), starts a daemon on a config and state directory of
its own in a temporary directory, with the scope extensiontest generates from the package's manifest
(an entry per extension type, a claude-code binding granted its operations, its routes and a manual
route), serves the web view and prints its URL. When the package's files change it rebuilds the
package and restarts the daemon on the same state; Ctrl-C stops everything and removes the
directory.
  --secret NAME=VALUE    a secret every generated entry selects (NAME=env:VAR reads it from the
                         environment)
  --entry TYPE=JSON      the config of the generated entry for TYPE ({} when not given)
  --agent PATH           the Claude Code CLI the binding runs (default: claude on PATH)
  --web-addr ADDR        where the web view listens (default: a free port on 127.0.0.1)
```

### `open-conduit upgrade`

```text
Usage: open-conduit upgrade [--check] [--version VERSION [--allow-unsigned]] [--no-restart] [--json]

Installs the latest release in place of this open-conduit and the os beside
it, then restarts the background service so the daemon runs the new version.
The release's checksums.txt must carry a signature made by its release
workflow on main, and the archive must match checksums.txt; otherwise
nothing is installed. When the release changes the stored record format, it
says how long its first start will take to back up the state.

  --check           only say whether a newer release is out
  --version V       install release V (for example 2.0.0) instead of the latest
  --allow-unsigned  with --version, allow a release from before v1.15.0,
                    which has no signature, on its checksums alone
  --no-restart      leave the background service running the old version
  --json            print the result as JSON

A Homebrew install is upgraded with brew: brew upgrade --cask open-conduit.
```

### `open-conduit version`

```text
open-conduit test (docs)
```
