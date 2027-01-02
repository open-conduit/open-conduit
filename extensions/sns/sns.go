// Package sns takes what an Amazon SNS topic sends an HTTPS endpoint, above
// all CloudWatch alarms, and opens Work for each alarm that fires. It is an
// installed package on protocol/sdk and uses only the public contracts.
//
// An entry is one URL to subscribe topics to. The package confirms a
// subscription by itself, checks that AWS signed each message and turns it
// into an Event: an alarm's change of state, or any other notification. An
// alarm's Events share a key, its ARN, so its Work hears it clear. The
// package holds no AWS credentials and needs none.
//
// It ships a playbook (playbooks) that files an alarm as an issue.
package sns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk"
	"github.com/open-conduit/open-conduit/storage"
)

// Name is the package's name, its extension and route type.
const Name = "sns"

// Version is this package build's own version.
const Version = "0.1.0"

// The kinds of Work a route creates: an alarm's, and that of a notification
// that isn't one.
const (
	KindAlarm   = "sns.alarm"
	KindMessage = "sns.message"
)

// PlaybooksDir is where the package's playbooks are, relative to its
// manifest.
const PlaybooksDir = "playbooks"

// TopicsNS keeps the topics whose subscription was confirmed, by
// <entry namespace>/<topic ARN>, for doctor and the entry's address to show.
const TopicsNS = "sns.topics"

// Settings is an sns entry's config.
type Settings struct {
	// Scope is the scope the entry is in (the host checks it).
	Scope string `json:"scope"`
	// WebhookSecret names the entry secret the URL's token is derived from.
	// Rotating it revokes the URL.
	WebhookSecret string `json:"webhook_secret"`
}

// ParseSettings parses and checks an entry's config against the secret
// names it may resolve (nil skips that check). Its refusal is an
// *extension.ConfigError naming every field that is wrong.
func ParseSettings(raw json.RawMessage, secrets []string) (Settings, error) {
	var s Settings
	if err := extension.DecodeConfig(raw, &s); err != nil {
		return s, err
	}
	ce := &extension.ConfigError{}
	if s.Scope == "" {
		ce.Add("/scope", "missing_scope", "scope must be the scope the entry is in")
	}
	if s.WebhookSecret == "" {
		ce.Add("/webhook_secret", "missing_webhook_secret", "webhook_secret must name one of the entry's secret_names, any long random value that its URL's token is derived from")
	} else if secrets != nil && !slices.Contains(secrets, s.WebhookSecret) {
		ce.Add("/webhook_secret", "secret_not_selected", "webhook_secret must be one of the entry's secret_names")
	}
	return s, ce.Err()
}

func strictJSON(raw json.RawMessage, v any) error {
	if len(raw) == 0 {
		raw = []byte("{}")
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// Namespace is an entry's source namespace, and its webhook mount below the
// listener: sns/<scope>/<entry>.
func Namespace(scope, entry string) string { return Name + "/" + scope + "/" + entry }

// entryNamespace is Namespace of an entry as configure sends it.
func entryNamespace(e protocol.ConfigEntry) string {
	if e.Name == "" {
		return Namespace(e.ScopeID, "entry")
	}
	return Namespace(e.ScopeID, e.Name)
}

// Options configure Build.
type Options struct {
	Now func() time.Time
	// Transport carries the requests to SNS (default http.DefaultTransport).
	Transport http.RoundTripper
	// Log is where what happened to a subscription, and each refused
	// message, is written (default JSON lines on stderr, the package's log).
	Log *slog.Logger
}

type entry struct {
	namespace, scope, config string
	settings                 Settings
	ingress                  *Ingress
}

type state struct {
	o       Options
	client  *Client
	host    atomic.Pointer[sdk.Host]
	mu      sync.Mutex
	entries map[string]*entry // by namespace
	public  string
	dryRun  bool
}

func (st *state) list() ([]*entry, string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make([]*entry, 0, len(st.entries))
	for _, e := range st.entries {
		out = append(out, e)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].namespace < out[b].namespace })
	return out, st.public
}

// secret resolves the entry's webhook secret.
func (st *state) secret(ctx context.Context, e *entry) (string, error) {
	name := e.settings.WebhookSecret
	values, err := st.host.Load().Secrets(ctx, domain.ID(e.scope), name)
	if err != nil || values[name] == "" {
		return "", ErrCredential
	}
	return values[name], nil
}

// topic is a confirmed topic's record.
type topic struct {
	ConfirmedAt time.Time `json:"confirmed_at"`
}

func (st *state) subscribed(ctx context.Context, e *entry, arn string, confirmed bool) error {
	return st.host.Load().Update(ctx, TopicsNS, e.namespace+"/"+arn, func([]byte, bool) ([]byte, error) {
		if !confirmed {
			return nil, nil
		}
		return json.Marshal(topic{ConfirmedAt: st.o.Now().UTC()})
	})
}

func families() []protocol.Family {
	var out []protocol.Family
	for _, f := range Families() {
		out = append(out, protocol.Family{Type: f.Type, ReDerivable: f.ReDerivable, Loss: f.Loss})
	}
	return out
}

// Build returns the served extension.
func Build(o Options) *sdk.Extension {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.New(slog.NewJSONHandler(os.Stderr, nil)).With("extension", Name)
	}
	st := &state{o: o, client: NewClient(o.Transport), entries: map[string]*entry{}}
	ext := sdk.New(Name, sdk.Version(Version), sdk.Command(protocol.HostRunCommand(Name)...),
		sdk.Summary("CloudWatch alarms from an SNS topic as Work, one for each alarm, with a playbook that files them as issues."))
	ext.Manifest.Title = "Amazon SNS"
	ext.Manifest.Provides.Webhooks = true
	ext.Manifest.Provides.Addresses = true
	ext.Manifest.Provides.Playbooks = PlaybooksDir
	ext.Manifest.Provides.Schemas = []protocol.SchemaDecl{{Name: "sns.alarm", Versions: []int{1}}, {Name: "sns.message", Versions: []int{1}}}
	ext.IngressType(Name, func(name string) (extension.Ingress, bool) {
		st.mu.Lock()
		defer st.mu.Unlock()
		e, ok := st.entries[name]
		if !ok {
			return nil, false
		}
		return e.ingress, true
	}, families()...)
	ext.EntrySources(Name, func(e protocol.ConfigEntry) ([]protocol.Source, error) {
		return []protocol.Source{{Namespace: entryNamespace(e), ScopeID: e.ScopeID}}, nil
	})
	ext.Manifest.Provides.Extensions[0].Fields = []protocol.FieldDecl{
		{Name: "scope", Help: "the containing scope's id, which it is when left out"},
		{Name: "webhook_secret", Help: "names a selected scope secret, any long random value, that the token in the entry's URL is derived from; rotating it revokes the URL", Required: true},
	}
	ext.Route(Name, Route{}, sdk.RouteConfig())
	ext.Manifest.Provides.Routes[len(ext.Manifest.Provides.Routes)-1].Fields = []protocol.FieldDecl{
		{Name: "triggers", Help: "what opens Work: alarm (a CloudWatch alarm going into ALARM) and message (any other notification, such as a budget's)", Default: `["alarm"]`},
	}
	ext.WorkKind(KindAlarm)
	ext.WorkKind(KindMessage)
	ext.Check(Name, func(ctx context.Context, _ *sdk.Host, _ bool) (string, error) { return st.check(ctx, false) })
	ext.Check(Name+"-urls", func(ctx context.Context, _ *sdk.Host, _ bool) (string, error) { return st.check(ctx, true) }, sdk.Deep())
	ext.Manifest.Provides.Checks = append(ext.Manifest.Provides.Checks, protocol.CheckDecl{Name: Name + "-config", Config: true})
	ext.CheckRuns = map[string]func(context.Context, *sdk.Host, protocol.CheckRunParams) (protocol.CheckRunResult, error){Name + "-config": configCheck(reviewConfig)}
	info := Setup{}.SetupInfo()
	ext.Manifest.Provides.Setup = protocol.DeclareSetup(info)
	ext.Setups = map[string]extension.Setup{info.Type: Setup{}}
	ext.Validate = func(_ context.Context, p protocol.ValidateParams) error {
		switch p.Kind {
		case protocol.ValidateExtension:
			_, err := ParseSettings(p.Config, p.SecretNames)
			return err
		case protocol.ValidateRoute:
			_, err := ParseRoute(p.Config)
			return err
		}
		return nil
	}
	ext.Configure = st.configure
	ext.OnWorkErased(sdk.NothingToErase)
	ext.Webhooks = st.webhook
	ext.Addresses = st.addresses
	ext.RevealAddress = st.reveal
	return ext
}

// Manifest is the package manifest.
func Manifest() protocol.Manifest { return Build(Options{}).Manifest }

func (st *state) webhook(path string) (http.Handler, bool) {
	entries, _ := st.list()
	st.mu.Lock()
	dryRun := st.dryRun
	st.mu.Unlock()
	for _, e := range entries {
		rest, ok := strings.CutPrefix(path, "/"+e.namespace+"/")
		if !ok {
			continue
		}
		return http.StripPrefix("/"+e.namespace, Handler{Namespace: e.namespace, Client: st.client, DryRun: dryRun, Log: st.o.Log, Now: st.o.Now,
			Secret: func(ctx context.Context) (string, error) { return st.secret(ctx, e) },
			Push: func(ctx context.Context, d extension.Delivery) error {
				_, err := st.host.Load().Deliver(ctx, e.namespace, protocol.FromDelivery(d))
				return err
			},
			Subscribed: func(ctx context.Context, topic string, confirmed bool) error {
				return st.subscribed(ctx, e, topic, confirmed)
			}}), rest != ""
	}
	return nil, false
}

// configure applies one generation; an unchanged entry keeps its ingress.
func (st *state) configure(_ context.Context, h *sdk.Host, p protocol.ConfigureParams) (protocol.ConfigureResult, error) {
	var out protocol.ConfigureResult
	st.host.Store(h)
	st.mu.Lock()
	prev := st.entries
	st.mu.Unlock()
	next := map[string]*entry{}
	var decl []protocol.EventFamily
	for _, f := range families() {
		decl = append(decl, protocol.EventFamily{Type: f.Type, ReDerivable: f.ReDerivable, Loss: f.Loss})
	}
	for _, e := range p.Entries {
		if e.Type != Name {
			continue
		}
		settings, err := ParseSettings(e.Config, e.Secrets)
		if err != nil || settings.Scope != e.ScopeID {
			return out, protocol.Errorf(protocol.CodeInvalid, "invalid sns entry")
		}
		ns := entryNamespace(e)
		digest, _ := json.Marshal(e)
		if old, ok := prev[ns]; ok && old.config == string(digest) {
			next[ns] = old
		} else {
			next[ns] = &entry{namespace: ns, scope: e.ScopeID, config: string(digest), settings: settings, ingress: &Ingress{Namespace: ns, Now: st.o.Now}}
		}
		out.Sources = append(out.Sources, protocol.SourceDecl{Name: ns, Source: protocol.Source{Namespace: ns, ScopeID: e.ScopeID}, Families: decl})
		out.WebhookPaths = append(out.WebhookPaths, "/"+ns)
	}
	st.mu.Lock()
	st.entries, st.public, st.dryRun = next, strings.TrimRight(p.PublicURL, "/"), p.DryRun
	st.mu.Unlock()
	return out, nil
}

// addresses are the entries' URLs, each a secret since its token is all it
// takes to send to it, with the topics whose subscription was confirmed.
func (st *state) addresses(ctx context.Context, _ *sdk.Host) ([]extension.DeliveryAddress, error) {
	entries, _ := st.list()
	var out []extension.DeliveryAddress
	for _, e := range entries {
		topics, err := st.confirmed(ctx, e)
		if err != nil {
			return nil, err
		}
		// The latest first, so those are the ones named if there are more
		// than an address takes.
		slices.SortStableFunc(topics, func(a, b extension.AddressSender) int { return b.Since.Compare(a.Since) })
		out = append(out, extension.DeliveryAddress{Source: e.namespace, Secret: true, Senders: topics[:min(len(topics), extension.MaxAddressSenders)]})
	}
	return out, nil
}

// reveal is an entry's path with its token.
func (st *state) reveal(ctx context.Context, _ *sdk.Host, source, name string) (string, error) {
	st.mu.Lock()
	e := st.entries[source]
	st.mu.Unlock()
	if e == nil || name != "" {
		return "", storage.ErrNotFound
	}
	secret, err := st.secret(ctx, e)
	if err != nil {
		return "", &extension.OperationError{Code: "secret_unavailable", Message: "the entry's webhook_secret is unavailable, so its URL can't be worked out"}
	}
	return "/" + e.namespace + "/" + Token(secret, e.namespace), nil
}

// maxTopics bounds the topics doctor names for an entry.
const maxTopics = 10

// check says where each entry takes messages and which topics are subscribed
// to it (doctor's sns check). With urls (sns-urls, doctor --check-secrets)
// it prints each entry's whole URL, which is a capability derived from the
// entry's secret, and fails when that secret is unavailable.
func (st *state) check(ctx context.Context, urls bool) (string, error) {
	entries, public := st.list()
	var items []string
	var failed error
	for _, e := range entries {
		token := "<token>"
		if urls {
			secret, err := st.secret(ctx, e)
			if err != nil {
				items = append(items, e.namespace+": webhook secret unavailable")
				failed = errors.New("a webhook secret is unavailable")
				continue
			}
			token = Token(secret, e.namespace)
		}
		line := fmt.Sprintf("%s: subscribe %s/%s/%s", e.namespace, public, e.namespace, token)
		if !urls {
			line += " (doctor --check-secrets prints the URL)"
		}
		if public == "" {
			line += ", under the webhook listener's public address, which isn't set (settings.webhooks)"
		}
		topics, err := st.topics(ctx, e)
		if err != nil {
			return "", errors.New("the confirmed topics could not be read")
		}
		items = append(items, line+"; "+topics)
	}
	if len(items) == 0 {
		return "no sns entries are configured", nil
	}
	return strings.Join(items, "; "), failed
}

// confirmed are the topics whose subscription to e was confirmed, by ARN;
// empty, and never nil, when there are none.
func (st *state) confirmed(ctx context.Context, e *entry) ([]extension.AddressSender, error) {
	kvs, err := st.host.Load().List(ctx, TopicsNS, e.namespace+"/")
	if err != nil {
		return nil, err
	}
	out := make([]extension.AddressSender, 0, len(kvs))
	for _, kv := range kvs {
		var t topic
		_ = json.Unmarshal(kv.Value, &t)
		out = append(out, extension.AddressSender{ID: strings.TrimPrefix(kv.Key, e.namespace+"/"), Since: t.ConfirmedAt})
	}
	return out, nil
}

// topics words the topics whose subscription to e was confirmed.
func (st *state) topics(ctx context.Context, e *entry) (string, error) {
	topics, err := st.confirmed(ctx, e)
	if err != nil {
		return "", err
	}
	if len(topics) == 0 {
		return "no topic has been confirmed yet", nil
	}
	var out []string
	for i, t := range topics {
		if i == maxTopics {
			out = append(out, fmt.Sprintf("and %d more", len(topics)-i))
			break
		}
		out = append(out, t.ID+" confirmed at "+t.Since.Format(time.RFC3339))
	}
	return strings.Join(out, ", "), nil
}
