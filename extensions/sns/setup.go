package sns

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/sns/playbooks"
)

// Setup is `open-conduit init sns`: a scope whose agent files each alarm as
// an issue in another project's GitHub repository. It makes the entry's
// webhook secret itself, so there is nothing to make up or paste.
type Setup struct{}

var _ extension.Setup = Setup{}

// entryName is the name of the entry init writes, which is in its URL.
const entryName = "cloudwatch"

// FileOperations are what the file-alarm playbook needs of the toolbelt,
// with what every agent binding has.
var FileOperations = []string{"read_context", "wait", "declare_outcome", "github.issue.list", "github.issue.view", "github.issue.create", "github.issue.comment"}

var (
	idPattern  = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)
	refPattern = regexp.MustCompile(`^(stored:[a-z][a-z0-9_-]{0,62}|keyring:[a-z][a-z0-9_-]{0,62}|file:[a-z][a-z0-9_-]{0,62}|env:[A-Za-z_][A-Za-z0-9_]*|cmd:[^\r\n]+)$`)
)

func (Setup) SetupInfo() extension.SetupInfo {
	return extension.SetupInfo{Type: Name, Summary: "add a scope that files CloudWatch alarms from an SNS topic as issues",
		Usage: setupSynopsis, Flags: extension.SetupFlags(new(setupFlags).set(), setupSynopsis)}
}

const setupSynopsis = "--file-in SCOPE [--scope ID] [--webhook-secret REF]"

// setupFlags are init sns's flags as given.
type setupFlags struct{ fileIn, scope, ref string }

// set is the FlagSet that reads f, with each flag's help.
func (f *setupFlags) set() *flag.FlagSet {
	fs := flag.NewFlagSet("init sns", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&f.fileIn, "file-in", "", "the `SCOPE` whose GitHub repository the issues are opened in; left out, init asks which")
	fs.StringVar(&f.scope, "scope", "alarms", "the `ID` to give the scope this adds for the alarms")
	fs.StringVar(&f.ref, "webhook-secret", "", "where to read the secret the webhook's URL is made from, never the secret itself: a `REF` such as env:NAME or keyring:NAME; left out, init makes one and stores it")
	return fs
}

func usage(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{extension.ErrSetupUsage}, args...)...)
}

func (Setup) Setup(_ context.Context, host extension.SetupHost, args []string) (extension.SetupResult, error) {
	var f setupFlags
	fs := f.set()
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return extension.SetupResult{}, usage("init sns %s", setupSynopsis)
	}
	if !idPattern.MatchString(f.scope) {
		return extension.SetupResult{}, usage("--scope must match [a-z][a-z0-9_-]*")
	}
	if f.ref != "" && !refPattern.MatchString(f.ref) {
		return extension.SetupResult{}, usage("--webhook-secret takes a reference (stored:NAME, keyring:NAME, file:NAME, env:VAR or cmd:COMMAND), never a value")
	}
	cfg := readConfig(host.Config())
	project, err := chooseProject(host, cfg.projects, f.fileIn)
	if err != nil {
		return extension.SetupResult{}, err
	}
	if project == f.scope {
		return extension.SetupResult{}, usage("--scope is the new scope for the alarms, so it can't be the project they are filed in")
	}
	ns := Namespace(f.scope, entryName)
	where := "open-conduit doctor --check-secrets prints it, as sns-urls, once the daemon runs"
	if f.ref == "" {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return extension.SetupResult{}, err
		}
		value := hex.EncodeToString(b)
		if f.ref, err = host.StoreSecret(f.scope+"-sns", value); err != nil {
			return extension.SetupResult{}, fmt.Errorf("storing the webhook secret: %w", err)
		}
		if cfg.publicURL != "" {
			where = strings.TrimRight(cfg.publicURL, "/") + "/" + ns + "/" + Token(value, ns)
		}
	}
	raw, err := json.Marshal(scopeConfig(f.scope, project, f.ref))
	if err != nil {
		return extension.SetupResult{}, err
	}
	next := []string{"open-conduit serve                   start the daemon",
		"open-conduit doctor --check-secrets  print the URL, and later the topics subscribed to it",
		"aws sns subscribe --topic-arn TOPIC_ARN --protocol https --notification-endpoint URL"}
	if !cfg.webhooks {
		next = append([]string{`open-conduit config set /settings/webhooks '{"addr": "127.0.0.1:8787", "tunnel": "cloudflared"}'  give AWS an address to reach (or "ngrok", or a public_url of your own)`}, next...)
	}
	return extension.SetupResult{Scope: raw, Next: next,
		Summary: []string{"scope      " + f.scope, "issues     filed in " + project, "agent      claude-code on the " + playbooks.FileAlarm + " playbook", "url        " + where}}, nil
}

// config is what the setup reads of the existing configuration.
type config struct {
	// projects are the scopes with a GitHub repository, which the playbook
	// can file in.
	projects  []string
	webhooks  bool
	publicURL string
}

func readConfig(raw []byte) config {
	var doc struct {
		Settings struct {
			Webhooks *struct {
				PublicURL string `json:"public_url"`
			} `json:"webhooks"`
		} `json:"settings"`
		Scopes []struct {
			ID         string `json:"id"`
			Extensions []struct {
				Type string `json:"type"`
			} `json:"extensions"`
		} `json:"scopes"`
	}
	_ = json.Unmarshal(raw, &doc)
	var c config
	if w := doc.Settings.Webhooks; w != nil {
		c.webhooks, c.publicURL = true, w.PublicURL
	}
	for _, s := range doc.Scopes {
		for _, x := range s.Extensions {
			if x.Type == "github" && !slices.Contains(c.projects, s.ID) {
				c.projects = append(c.projects, s.ID)
			}
		}
	}
	return c
}

// chooseProject is the scope alarms are filed in: the one named, or else
// the operator's choice of those with a GitHub repository.
func chooseProject(host extension.SetupHost, projects []string, named string) (string, error) {
	if len(projects) == 0 {
		return "", usage("no scope has a GitHub repository to file issues in: add one first with open-conduit init github")
	}
	if named != "" {
		if !slices.Contains(projects, named) {
			return "", usage("--file-in must be a scope with a GitHub repository: %s", strings.Join(projects, ", "))
		}
		return named, nil
	}
	i, err := host.Choose("Which project should alarms be filed in?", projects)
	if errors.Is(err, extension.ErrSetupNoInput) {
		return "", usage("give --file-in, the scope to file issues in: %s", strings.Join(projects, ", "))
	}
	if err != nil {
		return "", err
	}
	return projects[i], nil
}

// scopeConfig is the scope init writes. It holds no connection: the issues
// are filed with the project's own, which file_scopes allows.
func scopeConfig(scope, project, ref string) map[string]any {
	type obj = map[string]any
	return obj{"id": scope, "name": "Alarms",
		"authorization": obj{"connections": []string{}, "operations": FileOperations, "read_scopes": []string{}, "file_scopes": []string{project}},
		"extensions":    []any{obj{"name": entryName, "type": Name, "secret_names": []string{Name}, "config": obj{"scope": scope, "webhook_secret": Name}}},
		"routes":        []any{obj{"name": "alarms", "handler": Name, "binding": "file", "active_policy": "inject", "config": obj{}}},
		"bindings": []any{obj{"name": "file", "executor": "claude-code", "requires": obj{"toolbelt": "mcp", "inject": true, "resume": true},
			"operations": FileOperations, "secret_names": []string{}, "config": obj{"playbook": playbooks.FileAlarm, "args": project}}},
		"secret_refs": obj{Name: ref}}
}
