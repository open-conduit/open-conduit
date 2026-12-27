package email

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/email/playbooks"
)

// Setup is `open-conduit init email`: a mailbox the operator already has, signed
// in to before anything is saved, who may write to it, and a scope whose agent
// answers what they write.
type Setup struct{ tls *tls.Config }

var _ extension.Setup = Setup{}

// ThreadOperations are the toolbelt operations of the binding init writes.
// email.list and email.read aren't among them: they show mail from people
// nobody admitted, so an operator grants them to a binding that needs them.
var ThreadOperations = []string{"read_context", "wait", "declare_outcome", OpContext, OpThread, OpFile, OpReply}

// ThreadWaitSeconds is the playbook's wait on its thread: seven days, as
// Slack's.
const ThreadWaitSeconds = 7 * 24 * 60 * 60

var refPattern = regexp.MustCompile(`^(stored:[a-z][a-z0-9_-]{0,62}|keyring:[a-z][a-z0-9_-]{0,62}|file:[a-z][a-z0-9_-]{0,62}|env:[A-Za-z_][A-Za-z0-9_]*|cmd:[^\r\n]+)$`)

const setupSynopsis = "[--address ADDRESS] [--admit LIST] [--provider NAME | --imap HOST[:PORT] --smtp HOST[:PORT]] [--username NAME] [--password REF] [--dir FOLDER] [--scope ID] [--connection ID]"

func (Setup) SetupInfo() extension.SetupInfo {
	return extension.SetupInfo{Type: Type, Summary: "add a workspace-free scope whose agent answers mail sent to an address of yours",
		Usage: setupSynopsis, Flags: extension.SetupFlags(new(setupFlags).set(), setupSynopsis)}
}

type setupFlags struct {
	address, admit, provider, imap, smtp, username, password, dir, scope, connection string
}

func (f *setupFlags) set() *flag.FlagSet {
	fs := flag.NewFlagSet("init email", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&f.address, "address", "", "the `ADDRESS` people write to, and the agent answers from; left out, init asks")
	fs.StringVar(&f.admit, "admit", "", "who is heard: a `LIST` of addresses and domains, with commas between; left out, init asks")
	fs.StringVar(&f.provider, "provider", "", "the mailbox's provider by `NAME`: "+strings.Join(providerNames(), ", ")+"; left out, init tells it from the address or asks")
	fs.StringVar(&f.imap, "imap", "", "for any other provider, the server mail is read from, as `HOST` or HOST:PORT")
	fs.StringVar(&f.smtp, "smtp", "", "for any other provider, the server mail is sent through, as `HOST` or HOST:PORT")
	fs.StringVar(&f.username, "username", "", "the `NAME` the mailbox signs in as, when it isn't the address")
	fs.StringVar(&f.password, "password", "", "where to read the mailbox's password, never the password itself: a `REF` such as env:NAME or keyring:NAME; left out, init asks for it, signs in with it and stores it")
	fs.StringVar(&f.dir, "dir", "", "the `FOLDER` agents run in, as it is, with its CLAUDE.md and files; left out, init asks, and with none each conversation gets a private folder")
	fs.StringVar(&f.scope, "scope", "email", "the `ID` to give the scope this adds")
	fs.StringVar(&f.connection, "connection", Type, "the `ID` of the email connection to add")
	return fs
}

// provider is a mail provider init knows the settings of.
type provider struct {
	name, title string
	// domains are those whose addresses are the provider's own. Anybody can
	// have one, so none is ever offered as who to admit.
	domains    []string
	imap, smtp string
	// allow is what the owner of the mailbox does first.
	allow string
	// shortIMAP is that IMAP signs in as the address up to its @.
	shortIMAP bool
	// trusted is the server whose Authentication-Results the entry trusts, ""
	// for a provider whose servers go by many names.
	trusted string
}

var providers = []provider{
	{name: "gmail", title: "Gmail or Google Workspace", domains: []string{"gmail.com", "googlemail.com"}, imap: "imap.gmail.com", smtp: "smtp.gmail.com", trusted: "mx.google.com",
		// Google's help (accounts/answer/185833) rules out only security keys
		// as the one second step. An authenticator app alone got none either,
		// and a phone brought them (#1873).
		allow: `Google takes an app password here, not your own, and doesn't let every account make one. To find out, open https://myaccount.google.com/apppasswords signed in as the mailbox.
If it won't make one, turn on 2-Step Verification, add a phone to it as a second step (an authenticator app or a security key alone isn't enough), and open it again. An account with Advanced Protection can't have one, and a work or school account may be refused.
If yours is refused, press Ctrl-C (nothing is saved yet) and use a mailbox at another provider, such as Fastmail. The Google address can be forwarded to it (the email guide says how).`},
	{name: "fastmail", title: "Fastmail", domains: []string{"fastmail.com", "fastmail.fm"}, imap: "imap.fastmail.com", smtp: "smtp.fastmail.com",
		allow: "Fastmail takes an app password here, not your own: make one in Settings, under Privacy & Security, with access to Mail. The Basic plan has no IMAP."},
	{name: "icloud", title: "iCloud Mail", domains: []string{"icloud.com", "me.com", "mac.com"}, imap: "imap.mail.me.com", smtp: "smtp.mail.me.com:587", shortIMAP: true,
		allow: "Apple takes an app-specific password here, not your own: make one at https://account.apple.com under Sign-In and Security."},
	{name: "yahoo", title: "Yahoo Mail", domains: []string{"yahoo.com", "yahoo.co.uk", "ymail.com"}, imap: "imap.mail.yahoo.com", smtp: "smtp.mail.yahoo.com",
		allow: "Yahoo takes an app password here, not your own: make one in your account's Security settings."},
}

// microsoft are domains of Microsoft's own, whose IMAP takes no password.
var microsoft = []string{"outlook.com", "hotmail.com", "live.com", "msn.com"}

const microsoftRefusal = "Microsoft 365 and Outlook.com take no password over IMAP, only a sign-in this version doesn't have. Use a mailbox elsewhere, and forward the address to it (the email guide says how)"

func providerNames() []string {
	out := make([]string, len(providers))
	for i, p := range providers {
		out[i] = p.name
	}
	return out
}

func setupUsage(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{extension.ErrSetupUsage}, args...)...)
}

func (s Setup) Setup(ctx context.Context, host extension.SetupHost, args []string) (extension.SetupResult, error) {
	var none extension.SetupResult
	var f setupFlags
	fs := f.set()
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return none, setupUsage("init email %s", setupSynopsis)
	}
	switch {
	case !idPattern.MatchString(f.scope) || !idPattern.MatchString(f.connection):
		return none, setupUsage("--scope and --connection must match [a-z][a-z0-9_-]*")
	case f.password != "" && !refPattern.MatchString(f.password):
		return none, setupUsage("--password takes a reference (stored:NAME, keyring:NAME, file:NAME, env:VAR or cmd:COMMAND), never a password")
	case f.address != "" && canonicalAddress(f.address) == "":
		return none, setupUsage("--address must be an email address")
	case (f.imap == "") != (f.smtp == ""):
		return none, setupUsage("give both --imap and --smtp, or neither")
	case f.provider != "" && f.imap != "":
		return none, setupUsage("--provider takes the place of --imap and --smtp: give one or the other")
	case f.provider != "" && !slices.Contains(providerNames(), f.provider):
		return none, setupUsage("--provider is one of %s; for another, give --imap and --smtp", strings.Join(providerNames(), ", "))
	}
	if f.dir != "" {
		dir, err := folderDir(host, f.dir)
		if err != nil {
			return none, setupUsage("--dir %s", err)
		}
		f.dir = dir
	}
	var authors []string
	if f.admit != "" {
		var err error
		if authors, err = readAuthors(f.admit); err != nil {
			return none, setupUsage("--admit: %s", err)
		}
	}
	address, err := askAddress(host, f.address)
	if err != nil {
		return none, err
	}
	conn, known, err := askServers(host, f, address)
	if err != nil {
		return none, err
	}
	verified := "verified   no (the password is a reference): run open-conduit doctor --check-secrets after serve starts"
	if f.password == "" {
		value, err := s.askPassword(ctx, host, conn, known)
		if err != nil {
			return none, err
		}
		if f.password, err = host.StoreSecret(f.connection+"-password", value); err != nil {
			return none, fmt.Errorf("storing the password: %w", err)
		}
		verified = "verified   signed in to " + conn.IMAP.Host + " and " + conn.SMTP.Host
	}
	if authors == nil {
		if authors, err = askAuthors(host, address); err != nil {
			return none, err
		}
	}
	if f.dir == "" {
		if f.dir, err = askDir(host); err != nil {
			return none, err
		}
	}
	folder := "a private folder per conversation (none given)"
	if f.dir != "" {
		folder = f.dir + " (its CLAUDE.md and files, used as-is)"
	}
	entry := ExtensionConfig{Namespace: "email/" + address, Scope: f.scope, Addresses: []string{address}, Admit: &Admit{Authors: authors}, AuthenticationResults: known.trusted}
	r, err := setupResult(f, conn, entry)
	if err != nil {
		return none, err
	}
	scheme, _, _ := strings.Cut(f.password, ":")
	r.Summary = []string{"scope      " + f.scope + " (workspace-free: no checkout, no Git provider)",
		"address    " + address,
		"heard      " + strings.Join(authors, ", "),
		"agent      claude-code on the " + playbooks.Thread + " playbook, active policy inject",
		"folder     " + folder,
		"password   " + f.connection + " connection: " + scheme + ":…", verified}
	r.Next = []string{"open-conduit serve                   start the daemon (it needs no public endpoint)",
		"open-conduit doctor --check-secrets  check the sign-in, and what became of the mail that came",
		"then write to " + address + " from an address you listed, not from " + address + " itself: its own mail is never heard",
		"no answer? look in the mailbox's spam folder: only the inbox is read"}
	return r, nil
}

// askAddress is the entry's address, asked for until it is one.
func askAddress(host extension.SetupHost, given string) (string, error) {
	for given == "" {
		answer, err := host.Prompt("Which address should people write to?", extension.Prompt{})
		if errors.Is(err, extension.ErrSetupNoInput) {
			return "", setupUsage("give --address, the address people write to")
		} else if err != nil {
			return "", err
		}
		if given = canonicalAddress(answer); given == "" {
			host.Printf("That isn't an email address.\n")
		}
	}
	return canonicalAddress(given), nil
}

// askServers is the mailbox's connection: a provider's, known by the address or
// chosen, or the servers the operator names.
func askServers(host extension.SetupHost, f setupFlags, address string) (ConnectionConfig, provider, error) {
	var p provider
	domain := domainOf(address)
	if f.imap == "" {
		if slices.Contains(microsoft, domain) {
			return ConnectionConfig{}, p, setupUsage("%s", microsoftRefusal)
		}
		i := slices.IndexFunc(providers, func(p provider) bool {
			return p.name == f.provider || f.provider == "" && slices.Contains(p.domains, domain)
		})
		if i < 0 {
			var options []string
			for _, p := range providers {
				options = append(options, p.title)
			}
			const other, office = "Another provider", "Microsoft 365 or Outlook.com"
			chosen, err := host.Choose("Who runs the mailbox?", append(options, office, other))
			if errors.Is(err, extension.ErrSetupNoInput) {
				return ConnectionConfig{}, p, setupUsage("give --provider (%s), or --imap and --smtp", strings.Join(providerNames(), ", "))
			} else if err != nil {
				return ConnectionConfig{}, p, err
			}
			if chosen == len(options) {
				return ConnectionConfig{}, p, setupUsage("%s", microsoftRefusal)
			}
			if i = chosen; chosen > len(options) {
				if f.imap, err = askServer(host, "Its IMAP server (as imap.example.com, or with a port)"); err != nil {
					return ConnectionConfig{}, p, err
				}
				if f.smtp, err = askServer(host, "Its SMTP server (as smtp.example.com, or with a port)"); err != nil {
					return ConnectionConfig{}, p, err
				}
			}
		}
		if i < len(providers) {
			p = providers[i]
			f.imap, f.smtp = p.imap, p.smtp
		}
	}
	c := ConnectionConfig{Username: f.username, IMAP: &IMAPConfig{ServerConfig: server(f.imap)}, SMTP: new(ServerConfig)}
	if *c.SMTP = server(f.smtp); c.Username == "" {
		c.Username = address
	}
	if p.shortIMAP && f.username == "" {
		c.IMAP.Username, _, _ = strings.Cut(address, "@")
	}
	data, err := json.Marshal(c)
	if err != nil {
		return c, p, err
	}
	if c, err = ParseConnection(data); err != nil {
		return c, p, setupUsage("%s", err)
	}
	return c, p, nil
}

func askServer(host extension.SetupHost, question string) (string, error) {
	for {
		answer, err := host.Prompt(question, extension.Prompt{})
		if answer = strings.TrimSpace(answer); err != nil || answer != "" {
			return answer, err
		}
	}
}

// server reads HOST or HOST:PORT. A server on this machine is taken to have no
// encryption, as a bridge or a relay there usually hasn't.
func server(s string) ServerConfig {
	out := ServerConfig{Host: strings.TrimSpace(s)}
	if h, p, err := net.SplitHostPort(out.Host); err == nil {
		out.Host = h
		if out.Port, err = strconv.Atoi(p); err != nil {
			out.Port = -1
		}
	}
	if loopback(out.Host) {
		out.Security = SecurityNone
	}
	return out
}

// appPassword is one as Google shows it, whose spaces aren't part of it. A copy
// from a web page may have no-break spaces, which Google refuses.
var appPassword = regexp.MustCompile(`^[a-z]{4}([ \x{a0}][a-z]{4}){3}$`)

// askPassword asks for the mailbox's password until it signs in to both servers.
func (s Setup) askPassword(ctx context.Context, host extension.SetupHost, c ConnectionConfig, p provider) (string, error) {
	if p.allow != "" {
		host.Printf("%s\n", p.allow)
	} else {
		host.Printf("The mailbox must allow IMAP and SMTP with a password. Many providers want an app password made for this, rather than your own.\n")
	}
	var failed error
	for range 3 {
		value, err := host.Prompt("Password for "+c.Username, extension.Prompt{Secret: true})
		if errors.Is(err, extension.ErrSetupNoInput) {
			return "", setupUsage("give --password, where to read the mailbox's password")
		} else if err != nil {
			return "", err
		}
		if value = strings.TrimSpace(value); value == "" {
			continue
		}
		if appPassword.MatchString(value) {
			value = strings.Join(strings.Fields(value), "")
		}
		m := &mailbox{cfg: c, password: func(context.Context) (string, error) { return value, nil }, tls: s.tls}
		limited, cancel := context.WithTimeout(ctx, time.Minute)
		said, err := m.check(limited)
		cancel()
		if err == nil {
			host.Printf("Verified: %s.\n", said)
			return value, nil
		}
		_, detail := failure(err)
		failed = errors.New(detail)
		host.Printf("That didn't work: %s.\n", detail)
	}
	if failed == nil {
		failed = errors.New("no password entered")
	}
	return "", failed
}

// readAuthors reads a list of addresses and domains, as admit.authors takes
// them.
func readAuthors(list string) ([]string, error) {
	out := strings.FieldsFunc(list, func(r rune) bool { return r == ',' || r == ' ' || r == ';' })
	ce := &extension.ConfigError{}
	var s Settings
	if s.readAdmit(ce, &Admit{Authors: out}); ce.RefusedAs(errExtension) != nil {
		return nil, errors.New("give addresses (ana@example.com) or domains (example.com), with commas between")
	}
	return s.Authors, nil
}

// askAuthors asks who is heard, offering the address's own domain when that is
// an organisation's.
func askAuthors(host extension.SetupHost, address string) ([]string, error) {
	domain, def := domainOf(address), ""
	if !slices.ContainsFunc(providers, func(p provider) bool { return slices.Contains(p.domains, domain) }) {
		def = domain
	}
	for {
		answer, err := host.Prompt("Whose mail should the agent act on? Addresses or whole domains, with commas between", extension.Prompt{Default: def})
		if errors.Is(err, extension.ErrSetupNoInput) {
			return nil, setupUsage("give --admit, whose mail the agent acts on")
		} else if err != nil {
			return nil, err
		}
		authors, err := readAuthors(answer)
		if err == nil {
			return authors, nil
		}
		host.Printf("Please %s.\n", err)
	}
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

// setupResult builds the connection and the scope.
func setupResult(f setupFlags, conn ConnectionConfig, entry ExtensionConfig) (extension.SetupResult, error) {
	type obj = map[string]any
	config := obj{"playbook": playbooks.Thread, "args": "{key}"}
	if f.dir != "" {
		config["dir"] = f.dir
	}
	c, err := json.Marshal(obj{"id": f.connection, "type": Type, "config": conn, "secret_refs": obj{SecretPassword: f.password}})
	if err != nil {
		return extension.SetupResult{}, err
	}
	s, err := json.Marshal(obj{"id": f.scope, "name": "Email",
		"authorization": obj{"connections": []string{f.connection}, "read_scopes": []string{}, "operations": ThreadOperations},
		"bindings": []any{obj{"name": "agent", "executor": "claude-code", "connection": f.connection,
			"requires":   obj{"toolbelt": "mcp", "inject": true, "resume": true, "workspace": false},
			"operations": ThreadOperations, "secret_names": []string{}, "config": config}},
		"routes":      []any{obj{"name": "conversations", "handler": Type, "binding": "agent", "active_policy": "inject", "config": obj{}}},
		"extensions":  []any{obj{"name": f.scope, "type": Type, "connection": f.connection, "secret_names": []string{}, "config": entry}},
		"secret_refs": obj{}})
	if err != nil {
		return extension.SetupResult{}, err
	}
	return extension.SetupResult{Connections: []json.RawMessage{c}, Scope: s}, nil
}
