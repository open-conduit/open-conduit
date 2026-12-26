package slack

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// Setup (04-02) is the Slack extension's `open-conduit init slack`, behind
// the generic extension.Setup hook: create the app from the manifest (Slack's
// create-app page, or the slack CLI when it is on PATH and asked for), take
// the bot and app-level tokens, verify them (auth.test, granted scopes,
// apps.connections.open), pick a channel the bot is in and return a
// workspace-free scope: a claude-code binding on the slack-thread playbook
// with the slack.* tools, the slack route with
// active policy inject, and the Socket Mode ingress entry.
//
// With --receiver http the app receives over HTTP instead (issue #743): its
// manifest has Socket Mode off and the connection's Events API and
// interactivity Request URLs under the URL that reaches the webhook
// listener (--public-url, or settings.webhooks.public_url), and it takes the
// bot token and the app's signing secret, which the connection holds. No
// app-level token is needed.
type Setup struct{}

// ThreadOperations are the toolbelt operations of the binding init writes.
var ThreadOperations = []string{"read_context", "wait", "declare_outcome", OpContext, OpThread, OpFile, OpReply}

// ThreadWaitSeconds is the thread playbook's default wait on the thread
// (seven days): long enough that a conversation stays parked over a weekend,
// bounded so an abandoned one is handed back.
const ThreadWaitSeconds = 7 * 24 * 60 * 60

// ThreadPlaybook is the skill the binding init writes starts its turns on.
const ThreadPlaybook = "slack-thread"

var (
	refPattern     = regexp.MustCompile(`^(stored:[a-z][a-z0-9_-]{0,62}|keyring:[a-z][a-z0-9_-]{0,62}|file:[a-z][a-z0-9_-]{0,62}|env:[A-Za-z_][A-Za-z0-9_]*|cmd:[^\r\n]+)$`)
	channelPattern = regexp.MustCompile(`^[CG][A-Z0-9]{2,31}$`)
)

func (Setup) SetupInfo() extension.SetupInfo {
	return extension.SetupInfo{Type: Type, Summary: "add a workspace-free scope whose agent works Slack threads",
		Usage: setupSynopsis, Flags: extension.SetupFlags(new(setupFlags).set(), setupSynopsis)}
}

const setupSynopsis = "[--channel C…] [--start all|mention] [--dir FOLDER] [--name APP] [--scope ID] [--receiver socket|http] [--public-url URL] [--bot-token REF (--app-token REF | --signing-secret REF) --team T…] [--via slack-cli] [--no-open] [--connection ID]"

func setupUsage(msg string) error { return fmt.Errorf("%w: %s", extension.ErrSetupUsage, msg) }

// setupHTTP checks the flags of --receiver http: an https public URL with
// no path beyond the listener's root, and no app-level token.
func setupHTTP(f setupFlags) error {
	if f.appRef != "" {
		return setupUsage("--receiver http needs no --app-token: give --signing-secret instead")
	}
	if f.publicURL == "" {
		return setupUsage("--receiver http needs the URL Slack reaches the webhook listener at: give --public-url https://… or set settings.webhooks.public_url")
	}
	u, err := url.Parse(f.publicURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return setupUsage("--public-url must be an https URL (Slack posts only to https), without a query")
	}
	return nil
}

type setupFlags struct {
	scope, name, connection, channel, start, apiURL, botRef, appRef, team, botUser, via, dir string
	// receiver is socket or http; http takes signingRef instead of appRef,
	// and publicURL is the URL that reaches the webhook listener.
	receiver, signingRef, publicURL string
	noOpen                          bool
}

// set is the FlagSet that reads f, with each flag's help.
func (f *setupFlags) set() *flag.FlagSet {
	fs := flag.NewFlagSet("init slack", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&f.channel, "channel", "", "watch the channel with the ID `C…` (or G…), not its name; left out, init offers the channels the app is in")
	fs.StringVar(&f.start, "start", StartAll, "`WHICH` new threads start an agent: all, or mention for only those that mention the app")
	fs.StringVar(&f.dir, "dir", "", "the `FOLDER` agents run in, as it is, with its CLAUDE.md and files; left out, init asks, and with none each conversation gets a private folder")
	fs.StringVar(&f.name, "name", "Open Conduit", "what to call the Slack `APP`, up to 35 characters")
	fs.StringVar(&f.scope, "scope", "slack", "the `ID` to give the scope this adds")
	fs.StringVar(&f.receiver, "receiver", ReceiverSocket, "`HOW` Slack's events arrive: socket, over a connection the daemon opens, or http, posted to its webhook listener")
	fs.StringVar(&f.publicURL, "public-url", "", "with --receiver http, the https `URL` Slack reaches the webhook listener at; left out, it is the config's settings.webhooks.public_url")
	fs.StringVar(&f.botRef, "bot-token", "", "where to read the app's bot token, never the token itself: a `REF` such as env:NAME or keyring:NAME, given with --team and --channel; left out, init creates the app with you and asks for its tokens")
	fs.StringVar(&f.appRef, "app-token", "", "with --bot-token, where to read the app-level token (xapp-…): a `REF`")
	fs.StringVar(&f.signingRef, "signing-secret", "", "with --bot-token and --receiver http, where to read the app's signing secret, instead of --app-token: a `REF`")
	fs.StringVar(&f.team, "team", "", "with --bot-token, the workspace's ID, `T…`")
	fs.StringVar(&f.via, "via", "", "create the app with `slack-cli`, the slack command, instead of on Slack's page in the browser")
	fs.BoolVar(&f.noOpen, "no-open", false, "print the page to open instead of opening the browser")
	fs.StringVar(&f.connection, "connection", Type, "the `ID` of the Slack connection to add, or to use if the config has it")
	fs.StringVar(&f.apiURL, "api-url", "", "call Slack's API at `URL` instead of slack.com, for a proxy or a test")
	fs.StringVar(&f.botUser, "bot-user", "", "with --bot-token, the app's bot user `ID` (U…), which --start mention needs; without --bot-token, init reads it from Slack")
	return fs
}

// http reports whether the app receives over HTTP (--receiver http).
func (f setupFlags) http() bool { return f.receiver == ReceiverHTTP }

// urls are an HTTP app's Request URLs, nil for Socket Mode.
func (f setupFlags) urls() *AppURLs {
	if !f.http() {
		return nil
	}
	u := HTTPURLs(f.publicURL, f.connection)
	return &u
}

// storedPublicURL is settings.webhooks.public_url of the existing config.
func storedPublicURL(host extension.SetupHost) string {
	if host == nil {
		return ""
	}
	var doc struct {
		Settings struct {
			Webhooks struct {
				PublicURL string `json:"public_url"`
			} `json:"webhooks"`
		} `json:"settings"`
	}
	if json.Unmarshal(host.Config(), &doc) != nil {
		return ""
	}
	return doc.Settings.Webhooks.PublicURL
}

func (Setup) Setup(ctx context.Context, host extension.SetupHost, args []string) (extension.SetupResult, error) {
	var f setupFlags
	fs := f.set()
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return extension.SetupResult{}, setupUsage("init slack " + setupSynopsis)
	}
	if f.receiver != ReceiverSocket && f.receiver != ReceiverHTTP {
		return extension.SetupResult{}, setupUsage("--receiver is socket or http")
	}
	if f.http() {
		if f.publicURL == "" {
			f.publicURL = storedPublicURL(host)
		}
		if err := setupHTTP(f); err != nil {
			return extension.SetupResult{}, err
		}
		// The second credential is the signing secret: the checks below
		// read it where they read the app-level token.
		f.appRef = f.signingRef
	} else if f.signingRef != "" || f.publicURL != "" {
		return extension.SetupResult{}, setupUsage("--signing-secret and --public-url are for --receiver http")
	}
	second := "--app-token"
	if f.http() {
		second = "--signing-secret"
	}
	switch {
	case !idPattern.MatchString(f.scope) || !idPattern.MatchString(f.connection):
		return extension.SetupResult{}, setupUsage("--scope and --connection must match [a-z][a-z0-9_-]*")
	case f.start != StartAll && f.start != StartMention:
		return extension.SetupResult{}, setupUsage("--start is all or mention")
	case f.channel != "" && !channelPattern.MatchString(f.channel):
		return extension.SetupResult{}, setupUsage("--channel takes a channel ID (C… or G…), not a name")
	case f.via != "" && f.via != "slack-cli":
		return extension.SetupResult{}, setupUsage("--via takes slack-cli")
	case (f.botRef == "") != (f.appRef == ""):
		return extension.SetupResult{}, setupUsage("give both --bot-token and " + second + " references, or neither (to be prompted)")
	case f.botRef != "" && (!refPattern.MatchString(f.botRef) || !refPattern.MatchString(f.appRef)):
		return extension.SetupResult{}, setupUsage("--bot-token and " + second + " take references (stored:NAME, keyring:NAME, file:NAME, env:VAR or cmd:COMMAND), never tokens")
	case f.botRef != "" && (!slackIDPattern.MatchString(f.team) || f.channel == ""):
		return extension.SetupResult{}, setupUsage("with token references, also give --team T… and --channel C… (nothing can be verified without the tokens)")
	case strings.TrimSpace(f.name) == "" || len(f.name) > 35:
		return extension.SetupResult{}, setupUsage("--name is the app's name (1-35 characters)")
	}
	if f.dir != "" {
		dir, err := folderDir(host, f.dir)
		if err != nil {
			return extension.SetupResult{}, setupUsage("--dir " + err.Error())
		}
		f.dir = dir
	}
	conn := ConnectionConfig{APIURL: f.apiURL}
	if f.apiURL != "" {
		if _, err := ParseConnection([]byte(`{"api_url":` + quote(f.apiURL) + `}`)); err != nil {
			return extension.SetupResult{}, setupUsage("--api-url must be an http(s) URL")
		}
	}
	var summary []string
	if f.botRef == "" {
		if err := createApp(ctx, host, f); err != nil {
			return extension.SetupResult{}, err
		}
		v, err := verifyTokens(ctx, host, f, conn)
		if err != nil {
			return extension.SetupResult{}, err
		}
		f.team, f.botUser, f.channel = v.team, v.botUser, v.channel
		if f.botRef, err = host.StoreSecret(f.connection+"-bot-token", v.bot); err != nil {
			return extension.SetupResult{}, fmt.Errorf("storing the bot token: %w", err)
		}
		if f.http() {
			if f.appRef, err = host.StoreSecret(f.connection+"-signing-secret", v.app); err != nil {
				return extension.SetupResult{}, fmt.Errorf("storing the signing secret: %w", err)
			}
			summary = append(summary, "verified   auth.test as "+v.botUser+" in "+v.team)
		} else {
			if f.appRef, err = host.StoreSecret(f.connection+"-app-token", v.app); err != nil {
				return extension.SetupResult{}, fmt.Errorf("storing the app token: %w", err)
			}
			summary = append(summary, "verified   auth.test as "+v.botUser+" in "+v.team+"; Socket Mode connection opened")
		}
		if len(v.missing) > 0 {
			summary = append(summary, "warning    the bot token lacks "+strings.Join(v.missing, ", ")+": reinstall the app from the manifest")
		}
		if f.dir == "" {
			if f.dir, err = askDir(host); err != nil {
				return extension.SetupResult{}, err
			}
		}
	} else {
		summary = append(summary, "verified   no (token references given): run open-conduit doctor --check-secrets after serve starts")
	}
	r, err := result(f, conn)
	if err != nil {
		return extension.SetupResult{}, err
	}
	folder := "a private folder per conversation (none given)"
	if f.dir != "" {
		folder = f.dir + " (its CLAUDE.md and files, used as-is)"
	}
	tokens := "tokens     " + f.connection + " connection: bot " + refScheme(f.botRef) + ", app " + refScheme(f.appRef)
	next := []string{"open-conduit serve                   start the daemon (Socket Mode needs no public endpoint)",
		"open-conduit doctor --check-secrets  check the tokens, granted scopes and the socket"}
	if f.http() {
		u := f.urls()
		tokens = "tokens     " + f.connection + " connection: bot " + refScheme(f.botRef) + ", signing secret " + refScheme(f.appRef)
		summary = append(summary, "events     POST "+u.Events+" (the app's Events API Request URL)",
			"presses    POST "+u.Interactivity+" (the app's Interactivity Request URL)")
		next = []string{"open-conduit serve                   start the daemon; " + f.publicURL + " must reach its webhook listener",
			"in the app's Event Subscriptions page, retry the Request URL if Slack could not verify it before serve started",
			"open-conduit doctor --check-secrets  check the token, granted scopes and the routes"}
	}
	r.Summary = append([]string{"scope      " + f.scope + " (workspace-free: no checkout, no Git provider)",
		"channel    " + f.channel + " in team " + f.team + " (receiver " + f.receiver + ", start " + f.start + ")",
		"agent      claude-code on the " + ThreadPlaybook + " playbook, active policy inject",
		"folder     " + folder,
		tokens}, summary...)
	r.Next = append(next, "invite the app to more channels and add their IDs with: open-conduit config set /scopes/"+f.scope+"/extensions/"+f.scope+"/config/channels '[…]'")
	return r, nil
}

// askDir asks for the folder of instructions and knowledge the agent runs in,
// until it names an existing directory or is left empty for none.
func askDir(host extension.SetupHost) (string, error) {
	for {
		answer, err := host.Prompt("Folder of instructions and knowledge for the agent (its CLAUDE.md is read); Enter for none", extension.Prompt{})
		if errors.Is(err, extension.ErrSetupNoInput) || err == nil && strings.TrimSpace(answer) == "" {
			return "", nil
		} else if err != nil {
			return "", err
		}
		dir, err := folderDir(host, strings.TrimSpace(answer))
		if err == nil {
			return dir, nil
		}
		host.Printf("That folder %s.\n", err)
	}
}

// folderDir resolves a folder against the operator's working directory and
// checks it is an existing directory.
func folderDir(host extension.SetupHost, dir string) (string, error) {
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(host.Cwd(), dir)
	}
	dir = filepath.Clean(dir)
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return "", errors.New("must be an existing directory")
	}
	return dir, nil
}

func quote(s string) string { b, _ := json.Marshal(s); return string(b) }

func refScheme(ref string) string {
	scheme, _, _ := strings.Cut(ref, ":")
	return scheme + ":…"
}

// createApp opens Slack's create-app page with the manifest, or creates the
// app with the slack CLI (--via slack-cli, only when it is on PATH).
func createApp(ctx context.Context, host extension.SetupHost, f setupFlags) error {
	_, haveCLI := host.LookPath("slack")
	if f.via == "slack-cli" {
		if !haveCLI {
			return setupUsage("--via slack-cli needs the slack CLI on PATH; leave --via out to use the create-app page")
		}
		dir := filepath.Join(host.StateDir(), "slack-app", f.scope)
		if err := writeCLIProject(dir, f.name, f.urls()); err != nil {
			return fmt.Errorf("preparing the slack CLI project: %w", err)
		}
		host.Printf("Creating the app %q with the slack CLI from %s (the manifest is the project's local manifest).\n", f.name, dir)
		if host.DryRun() {
			host.Printf("Dry run: would run `slack app install --environment deployed` in %s.\n", dir)
		} else if err := host.Run(ctx, dir, "slack", "app", "install", "--environment", "deployed"); err != nil {
			return fmt.Errorf("slack app install failed: %w", err)
		}
	} else {
		url := CreateAppURLFor(f.name, f.urls())
		if f.http() {
			host.Printf("Step 1. Create the Slack app from Open Conduit's manifest (a bot user, the scopes and events it needs, and its Request URLs under %s).\n", f.publicURL)
		} else {
			host.Printf("Step 1. Create the Slack app from Open Conduit's manifest (Socket Mode, a bot user, the scopes and events it needs).\n")
		}
		if f.noOpen {
			host.Printf("Open: %s\n", url)
		} else if err := host.OpenURL(url); err != nil {
			host.Printf("Could not open a browser; open: %s\n", url)
		}
		host.Printf("Choose the workspace, check the manifest and press Create, then Install to Workspace.\n")
		if haveCLI {
			host.Printf("(The slack CLI is on PATH: init slack --via slack-cli creates the app with it instead.)\n")
		}
	}
	if f.http() {
		host.Printf("\nStep 2. Copy the credentials:\n" +
			"  - Bot token: OAuth & Permissions -> Bot User OAuth Token (xoxb-...).\n" +
			"  - Signing secret: Basic Information -> App Credentials -> Signing Secret.\n" +
			"Then invite the app to the channel it should watch: /invite @" + f.name + "\n\n")
		return nil
	}
	host.Printf("\nStep 2. Copy the tokens:\n" +
		"  - Bot token: OAuth & Permissions -> Bot User OAuth Token (xoxb-...).\n" +
		"  - App-level token: Basic Information -> App-Level Tokens -> Generate Token and Scopes,\n" +
		"    add the scope connections:write, generate, and copy it (xapp-...). Slack has no API for this step.\n" +
		"Then invite the app to the channel it should watch: /invite @" + f.name + "\n\n")
	return nil
}

// writeCLIProject is a minimal slack CLI project whose manifest is local:
// the get-manifest hook prints manifest.json.
func writeCLIProject(dir, name string, urls *AppURLs) error {
	if err := os.MkdirAll(filepath.Join(dir, ".slack"), 0o700); err != nil {
		return err
	}
	files := map[string][]byte{
		"manifest.json":      AppManifestJSON(name, urls),
		".slack/hooks.json":  []byte(`{"hooks": {"get-manifest": "cat manifest.json"}}` + "\n"),
		".slack/config.json": []byte(`{"manifest": {"source": "local"}}` + "\n"),
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// signingPattern is the shape of a Slack app's signing secret.
var signingPattern = regexp.MustCompile(`^[0-9a-f]{16,128}$`)

// askSigningSecret prompts for the app's signing secret.
func askSigningSecret(host extension.SetupHost) (string, error) {
	for tries := 0; tries < 3; tries++ {
		value, err := host.Prompt("Signing secret (Basic Information -> App Credentials)", extension.Prompt{Secret: true})
		if err != nil {
			return "", err
		}
		if value = strings.TrimSpace(value); signingPattern.MatchString(value) {
			return value, nil
		}
		host.Printf("That does not look like a signing secret; paste the hex string from App Credentials.\n")
	}
	return "", errors.New("no valid signing secret entered")
}

// setupCallLimit bounds each Slack API call setup makes.
const setupCallLimit = 30 * time.Second

type verified struct {
	bot, app, team, botUser, channel string
	missing                          []string
}

// verifyTokens prompts for both tokens (the bot token and the signing
// secret, for an HTTP app), checks them against Slack and picks the
// channel. Nothing is stored until both verify.
func verifyTokens(ctx context.Context, host extension.SetupHost, f setupFlags, conn ConnectionConfig) (verified, error) {
	var v verified
	ask := func(question, prefix string) (string, error) {
		for tries := 0; tries < 3; tries++ {
			value, err := host.Prompt(question, extension.Prompt{Secret: true})
			if err != nil {
				return "", err
			}
			if strings.HasPrefix(value, prefix) {
				return value, nil
			}
			host.Printf("That does not look like a %s token; paste the token itself.\n", prefix+"…")
		}
		return "", errors.New("no valid token entered")
	}
	var err error
	if v.bot, err = ask("Bot token (xoxb-…)", "xoxb-"); err != nil {
		return v, err
	}
	if f.http() {
		if v.app, err = askSigningSecret(host); err != nil {
			return v, err
		}
	} else if v.app, err = ask("App-level token (xapp-…, connections:write)", "xapp-"); err != nil {
		return v, err
	}
	cfg, err := ParseConnection(mustJSON(conn))
	if err != nil {
		return v, err
	}
	secrets := map[string]string{SecretBotToken: v.bot, SecretAppToken: v.app}
	// The limit is on each API call, never on the whole check: it waits for
	// the operator to invite the bot, for as long as that takes.
	client, err := NewClient(cfg, func(_ context.Context, name string) (string, error) { return secrets[name], nil }, ClientOptions{HTTP: &http.Client{Timeout: setupCallLimit}})
	if err != nil {
		return v, err
	}
	id, err := client.AuthTest(ctx)
	if err != nil {
		return v, fmt.Errorf("the bot token was refused (auth.test %s)", ErrorCode(err))
	}
	v.team, v.botUser, v.missing = id.Team, id.User, MissingScopes(id.Scopes)
	if id.Scopes == nil {
		v.missing = nil
	}
	if len(v.missing) > 0 {
		host.Printf("Warning: the bot token lacks %s; reinstall the app from the manifest to grant them.\n", strings.Join(v.missing, ", "))
	}
	if f.http() {
		// Slack has no API to check a signing secret: the first signed
		// request does, and doctor reports one it refused.
		host.Printf("Verified: bot %s in workspace %s.\n", id.User, id.Team)
	} else {
		if _, err := client.OpenConnection(ctx); err != nil {
			return v, fmt.Errorf("the app-level token cannot open Socket Mode (apps.connections.open %s): it needs connections:write and Socket Mode on", ErrorCode(err))
		}
		host.Printf("Verified: bot %s in workspace %s; Socket Mode connection allowed.\n", id.User, id.Team)
	}
	v.channel, err = pickChannel(ctx, host, client, f)
	return v, err
}

func pickChannel(ctx context.Context, host extension.SetupHost, client *Client, f setupFlags) (string, error) {
	for round := 0; round < 2; round++ {
		channels, truncated, err := client.Channels(ctx)
		if err != nil {
			host.Printf("Could not list the bot's channels (%s).\n", ErrorCode(err))
			channels = nil
		}
		if f.channel != "" {
			for _, c := range channels {
				if c.ID == f.channel {
					return f.channel, nil
				}
			}
			if err == nil && !truncated {
				host.Printf("Warning: the bot is not a member of %s yet; invite it there (/invite @%s) or it reads nothing.\n", f.channel, f.name)
			}
			return f.channel, nil
		}
		if len(channels) > 0 {
			if truncated {
				host.Printf("The bot is in more channels than the %d listed here; pass --channel C… to watch another.\n", len(channels))
			}
			names := make([]string, len(channels))
			for i, c := range channels {
				names[i] = "#" + c.Name + " (" + c.ID + ")"
			}
			i, err := host.Choose("Which channel should the agent watch?", names)
			if err != nil {
				return "", err
			}
			return channels[i].ID, nil
		}
		if round == 0 {
			host.Printf("The bot is in no channel yet. Invite it (/invite @%s) in the channel it should watch.\n", f.name)
			answer, err := host.Prompt("Press Enter once it is invited, or paste the channel ID", extension.Prompt{})
			if err != nil {
				return "", err
			}
			if channelPattern.MatchString(answer) {
				return answer, nil
			}
		}
	}
	return "", errors.New("no channel: invite the app to a channel and run init slack again (or pass --channel C…)")
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }

// result builds the connection and the workspace-free scope.
func result(f setupFlags, conn ConnectionConfig) (extension.SetupResult, error) {
	refs := map[string]any{SecretBotToken: f.botRef, SecretAppToken: f.appRef}
	if f.http() {
		// The connection's signing secret serves its Request URLs, for
		// every receiver http entry of the app.
		refs = map[string]any{SecretBotToken: f.botRef, SecretSigning: f.appRef}
	}
	connection := map[string]any{"id": f.connection, "type": Type, "config": conn, "secret_refs": refs}
	requires := map[string]any{"toolbelt": "mcp", "inject": true, "resume": true, "workspace": false}
	config := map[string]any{"playbook": ThreadPlaybook, "args": "{key}"}
	if f.dir != "" {
		config["dir"] = f.dir
	}
	agent := map[string]any{"name": "agent", "executor": "claude-code", "connection": f.connection, "requires": requires,
		"operations": ThreadOperations, "secret_names": []string{}, "config": config}
	entry := ExtensionConfig{Namespace: "slack/" + f.team, Scope: f.scope, Team: f.team, Channels: []string{f.channel}, Start: f.start, BotUserID: f.botUser, Receiver: f.receiver}
	scope := map[string]any{"id": f.scope, "name": "Slack",
		"authorization": map[string]any{"connections": []string{f.connection}, "read_scopes": []string{}, "operations": ThreadOperations},
		"bindings":      []any{agent},
		"routes":        []any{map[string]any{"name": "conversations", "handler": Type, "binding": "agent", "active_policy": "inject", "config": map[string]any{}}},
		"extensions":    []any{map[string]any{"name": f.scope, "type": Type, "connection": f.connection, "secret_names": []string{}, "config": entry}},
		"secret_refs":   map[string]any{}}
	c, err := json.Marshal(connection)
	if err != nil {
		return extension.SetupResult{}, err
	}
	s, err := json.Marshal(scope)
	if err != nil {
		return extension.SetupResult{}, err
	}
	return extension.SetupResult{Connections: []json.RawMessage{c}, Scope: s}, nil
}
