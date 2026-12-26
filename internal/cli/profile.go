package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/open-conduit/open-conduit/client"
)

// cliConfig is the CLI's own config file (cli.json beside the daemon's
// config.json): the named profiles it can reach daemons with, and the one
// `profile use` made current. It never holds a credential, only where one is.
type cliConfig struct {
	Current  string              `json:"current,omitempty"`
	Profiles map[string]*profile `json:"profiles,omitempty"`
}

// profile is how to reach one daemon: its endpoint, where its operator
// token comes from (a file, or the environment variable token_env names)
// and the TLS files for an https endpoint. Relative paths and ~/ are
// resolved against the file's directory and $HOME.
type profile struct {
	Endpoint   string `json:"endpoint"`
	TokenFile  string `json:"token_file,omitempty"`
	TokenEnv   string `json:"token_env,omitempty"`
	CAFile     string `json:"ca_file,omitempty"`
	ClientCert string `json:"client_cert,omitempty"`
	ClientKey  string `json:"client_key,omitempty"`
}

var profileName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (p *profile) validate() error {
	if !strings.HasPrefix(p.Endpoint, "unix://") && !strings.HasPrefix(p.Endpoint, "https://") {
		return errors.New("endpoint must be unix:///path or https://host:port")
	}
	// Exactly one: with neither, the local daemon's token would go to
	// this profile's endpoint.
	if (p.TokenFile == "") == (p.TokenEnv == "") {
		return errors.New("give one of token_file or token_env (where this daemon's token is)")
	}
	if p.TokenEnv != "" && !envName.MatchString(p.TokenEnv) {
		return errors.New("token_env must name an environment variable (it holds the token; the token never goes in this file)")
	}
	if (p.ClientCert == "") != (p.ClientKey == "") {
		return errors.New("give both client_cert and client_key")
	}
	if strings.HasPrefix(p.Endpoint, "unix://") && (p.CAFile != "" || p.ClientCert != "") {
		return errors.New("ca_file, client_cert and client_key are for an https endpoint")
	}
	return nil
}

// cliConfigPath is ${XDG_CONFIG_HOME:-$HOME/.config}/open-conduit/cli.json.
func (o *operator) cliConfigPath() string {
	return filepath.Join(filepath.Dir(defaultConfigPath(o.env)), "cli.json")
}

// loadCLIConfig reads the CLI's config; a missing file is an empty one.
// Unknown fields are refused, so a token pasted in as "token" is caught.
func (o *operator) loadCLIConfig() (*cliConfig, error) {
	path := o.cliConfigPath()
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &cliConfig{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("CLI config %s unreadable: %w", path, err)
	}
	var c cliConfig
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err = d.Decode(&c); err != nil {
		return nil, fmt.Errorf("CLI config %s is malformed: %w", path, err)
	}
	for name, p := range c.Profiles {
		if !profileName.MatchString(name) {
			return nil, fmt.Errorf("CLI config %s: profile name %q must be letters, digits, '.', '_' or '-'", path, name)
		}
		if p == nil {
			return nil, fmt.Errorf("CLI config %s: profile %q is empty", path, name)
		}
		if err = p.validate(); err != nil {
			return nil, fmt.Errorf("CLI config %s: profile %q: %w", path, name, err)
		}
	}
	if c.Current != "" && c.Profiles[c.Current] == nil {
		return nil, fmt.Errorf("CLI config %s: current profile %q is not defined; run open-conduit profile use NAME or profile use --none", path, c.Current)
	}
	return &c, nil
}

// selectedProfile is the profile in use and what selected it: --profile,
// then OPEN_CONDUIT_PROFILE, then `profile use`. With none, name is "" and
// the CLI reaches the local daemon as it always has.
func (o *operator) selectedProfile() (name, by string, p *profile, err error) {
	switch {
	case o.profile != "":
		name, by = o.profile, "--profile"
	case o.env.Getenv("OPEN_CONDUIT_PROFILE") != "":
		name, by = o.env.Getenv("OPEN_CONDUIT_PROFILE"), "OPEN_CONDUIT_PROFILE"
	}
	c, err := o.loadCLIConfig()
	if err != nil {
		return "", "", nil, err
	}
	if name == "" {
		if c.Current == "" {
			return "", "", nil, nil
		}
		name, by = c.Current, "profile use"
	}
	if p = c.Profiles[name]; p == nil {
		return "", "", nil, fmt.Errorf("no profile named %q in %s (%s)", name, o.cliConfigPath(), by)
	}
	return name, by, o.resolvePaths(p), nil
}

// resolvePaths returns p with its file paths made absolute: ~/ against
// $HOME, anything else relative against the CLI config's directory.
func (o *operator) resolvePaths(p *profile) *profile {
	r := *p
	dir := filepath.Dir(o.cliConfigPath())
	for _, f := range []*string{&r.TokenFile, &r.CAFile, &r.ClientCert, &r.ClientKey} {
		switch {
		case *f == "" || filepath.IsAbs(*f):
		case strings.HasPrefix(*f, "~/"):
			*f = filepath.Join(o.env.Getenv("HOME"), (*f)[2:])
		default:
			*f = filepath.Join(dir, *f)
		}
	}
	return &r
}

// endpointGiven reports whether a flag or environment variable names the
// daemon (--endpoint, OPEN_CONDUIT_ENDPOINT, --socket, OPEN_CONDUIT_SOCKET).
func (o *operator) endpointGiven() bool {
	return o.endpoint != "" || o.socket != "" || o.env.Getenv("OPEN_CONDUIT_ENDPOINT") != "" || o.env.Getenv("OPEN_CONDUIT_SOCKET") != ""
}

// localDaemon reports whether calls go to the daemon of this machine's state
// directory, not to one a flag, the environment or a profile names.
func (o *operator) localDaemon() bool {
	_, _, p, err := o.selectedProfile()
	return err == nil && p == nil && !o.endpointGiven()
}

// connection is where the CLI's daemon calls go and with what credential:
// each part from its flag, then its environment variable, then the
// selected profile, then the local daemon's default. A profile applies only
// when its endpoint is the one used.
type connection struct {
	endpoint string
	// tokenPath is the token file; tokenEnv, when set instead, names the
	// environment variable holding the token.
	tokenPath, tokenEnv string
	// tokenProfile names the profile the token source came from, so an
	// error about it points at the profile rather than the local daemon.
	tokenProfile string
	tls          client.Options
}

func (o *operator) connection() (connection, error) {
	name, _, p, err := o.selectedProfile()
	if err != nil {
		return connection{}, err
	}
	var c connection
	if p != nil && !o.endpointGiven() {
		c.endpoint = p.Endpoint
	} else {
		// An endpoint from a flag or the environment is another daemon: the
		// profile's credential and TLS files are its daemon's, so none of
		// it goes there.
		p = nil
		c.endpoint = client.DiscoverEndpoint(o.endpoint, o.abs(o.socket), o.stateDir(), o.env.Getenv)
	}
	// The token: --token-file, then the token itself in OPEN_CONDUIT_TOKEN,
	// then OPEN_CONDUIT_TOKEN_FILE, then the profile's, then the state
	// directory's file.
	switch {
	case o.tokenFile == "" && o.env.Getenv("OPEN_CONDUIT_TOKEN") != "":
		c.tokenEnv = "OPEN_CONDUIT_TOKEN"
	case o.tokenFile != "" || o.env.Getenv("OPEN_CONDUIT_TOKEN_FILE") != "" || p == nil:
		c.tokenPath = o.tokenPath()
	case p.TokenEnv != "":
		c.tokenEnv, c.tokenProfile = p.TokenEnv, name
	default:
		c.tokenPath, c.tokenProfile = p.TokenFile, name
	}
	c.tls = o.tlsOptions(c.endpoint, p)
	return c, nil
}

// token reads the connection's operator token. One from an environment
// variable is a bearer credential on its own, or the JSON a token file
// holds. No error names the token's value.
func (c connection) token(env func(string) string) (client.TokenFile, error) {
	if c.tokenEnv == "" {
		return client.ReadTokenFile(c.tokenPath)
	}
	raw := env(c.tokenEnv)
	if strings.TrimSpace(raw) == "" {
		return client.TokenFile{}, fmt.Errorf("operator token unavailable: the profile's token_env %s is unset or empty", c.tokenEnv)
	}
	f, err := client.ParseToken(raw)
	if err != nil {
		return f, fmt.Errorf("%s is malformed: set it to an operator token, or the contents of a token file", c.tokenEnv)
	}
	return f, nil
}

// profileCmd implements `profile list|show|use|path`.
func (o *operator) profileCmd(args []string) int {
	const usage = "expected profile list | profile show [NAME] | profile use NAME | profile use --none | profile path"
	if len(args) == 0 {
		return usageError(o.errOut, usage)
	}
	f := newFlags(args[0])
	asJSON := f.fs.Bool("json", false, "")
	none := f.fs.Bool("none", false, "")
	pos, err := f.parse(args[1:])
	if err != nil {
		return usageError(o.errOut, usage)
	}
	switch {
	case args[0] == "path" && len(pos) == 0:
		fmt.Fprintln(o.out, o.cliConfigPath())
		return 0
	case args[0] == "list" && len(pos) == 0:
		return o.profileList(*asJSON)
	case args[0] == "show" && len(pos) <= 1:
		return o.profileShow(pos)
	case args[0] == "use" && (len(pos) == 1) != *none:
		name := ""
		if len(pos) == 1 {
			name = pos[0]
		}
		return o.profileUse(name)
	}
	return usageError(o.errOut, usage)
}

func (o *operator) profileList(asJSON bool) int {
	c, err := o.loadCLIConfig()
	if err != nil {
		return o.emit(nil, err)
	}
	active, _, _, err := o.selectedProfile()
	if err != nil {
		// A --profile or OPEN_CONDUIT_PROFILE naming nothing still lists.
		active = ""
	}
	type row struct {
		Name     string `json:"name"`
		Endpoint string `json:"endpoint"`
		Active   bool   `json:"active"`
	}
	rows := []row{}
	for name, p := range c.Profiles {
		rows = append(rows, row{name, p.Endpoint, name == active})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Name < rows[j].Name })
	if asJSON {
		return o.emit(rows, nil)
	}
	if len(rows) == 0 {
		fmt.Fprintf(o.out, "none (define profiles in %s)\n", o.cliConfigPath())
		return 0
	}
	w := tabwriter.NewWriter(o.out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "\tNAME\tENDPOINT")
	for _, r := range rows {
		mark := ""
		if r.Active {
			mark = "*"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\n", mark, r.Name, r.Endpoint)
	}
	return o.emit(nil, w.Flush())
}

// profileShow prints a profile as defined, NAME's or the one in use, and
// what selected it when it is in use.
func (o *operator) profileShow(pos []string) int {
	active, by, _, err := o.selectedProfile()
	if err != nil {
		return o.emit(nil, err)
	}
	name := active
	if len(pos) == 1 {
		name = pos[0]
	}
	if name == "" {
		return o.emit(map[string]any{"profile": nil, "endpoint": client.DiscoverEndpoint(o.endpoint, o.abs(o.socket), o.stateDir(), o.env.Getenv), "note": "no profile is in use; the CLI reaches the daemon its flags and environment name, else the local one"}, nil)
	}
	c, err := o.loadCLIConfig()
	if err != nil {
		return o.emit(nil, err)
	}
	p := c.Profiles[name]
	if p == nil {
		return o.emit(nil, fmt.Errorf("no profile named %q in %s", name, o.cliConfigPath()))
	}
	out := struct {
		Name       string `json:"name"`
		SelectedBy string `json:"selected_by,omitempty"`
		*profile
		Note string `json:"note,omitempty"`
	}{Name: name, profile: o.resolvePaths(p)}
	if name == active {
		out.SelectedBy = by
		if o.endpointGiven() {
			out.Note = "not in use: an endpoint from a flag or the environment (--endpoint, OPEN_CONDUIT_ENDPOINT, --socket, OPEN_CONDUIT_SOCKET) overrides it"
		}
	}
	return o.emit(out, nil)
}

// profileUse makes name the current profile, or with "" goes back to the
// local daemon. --profile and OPEN_CONDUIT_PROFILE still override it.
func (o *operator) profileUse(name string) int {
	c, err := o.loadCLIConfig()
	if err != nil {
		return o.emit(nil, err)
	}
	if name != "" && c.Profiles[name] == nil {
		return o.emit(nil, fmt.Errorf("no profile named %q in %s", name, o.cliConfigPath()))
	}
	// Edit only "current", leaving the rest of the file as it was written.
	path := o.cliConfigPath()
	doc, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		doc, err = []byte("{}"), nil
	}
	var n *node
	if err == nil {
		n, err = parseNode(doc)
	}
	if err == nil && name != "" {
		err = n.set([]string{"current"}, toNode(name))
	} else if err == nil && n.field("current") != nil {
		err = n.unset([]string{"current"})
	}
	if err == nil {
		if err = os.MkdirAll(filepath.Dir(path), 0o700); err == nil {
			err = writePrivateFile(path, n.bytes())
		}
	}
	if err != nil {
		return o.emit(nil, fmt.Errorf("CLI config %s could not be saved: %w", path, err))
	}
	if v := o.env.Getenv("OPEN_CONDUIT_PROFILE"); v != "" {
		fmt.Fprintf(o.errOut, "open-conduit: OPEN_CONDUIT_PROFILE=%s still takes precedence in this shell\n", v)
	}
	return o.emit(map[string]any{"current": name}, nil)
}
