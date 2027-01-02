// Package webhook turns signed HTTP POSTs into Work, one Work for each
// delivery. It is an installed package on protocol/sdk and uses only the
// public contracts. An entry declares hooks, each served at a signed token
// URL. Every accepted POST is an Event. A hook's delivery key (a header or
// a JSON pointer into the body) makes a sender's retry the same delivery.
// Its correlation key, when set, sends a later delivery with the same value
// to the Work the first one opened, as a follow-up. Without one, each
// delivery is a Work of its own.
//
// A job webhook (the schedule extension) is the other kind of POST: it
// triggers the job's one standing Work, so deliveries coalesce into one
// run. Use this package when each delivery is a task of its own.
package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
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
const Name = "webhook"

// Version is this package build's own version.
const Version = "0.1.0"

// WorkKind is the kind of Work a webhook route creates.
const WorkKind = "webhook.delivery"

// Settings is a webhook entry's config.
type Settings struct {
	// Scope is the scope the entry is in (the host checks it).
	Scope string `json:"scope"`
	// WebhookSecret names the entry secret the hooks' URL tokens are
	// derived from. Rotating it revokes every URL of the entry.
	WebhookSecret string `json:"webhook_secret"`
	// Hooks are the entry's endpoints.
	Hooks []Hook `json:"hooks"`
}

// Hook is one endpoint of an entry.
type Hook struct {
	// Name is the hook's name, in its URL and its Work's title.
	Name string `json:"name"`
	// DeliveryKey names where a delivery's identity is read
	// ("header:Idempotency-Key", "body:/id"). A POST with the same value
	// is the same delivery, so a sender's retry makes no second Work. A
	// POST without it is refused. Without a delivery key each POST is a
	// new delivery.
	DeliveryKey string `json:"delivery_key,omitempty"`
	// CorrelationKey names where a delivery's thread is read
	// ("body:/ticket/id"). A later delivery with the same value is input
	// of the Work the first one opened. A delivery without it, or a hook
	// without a correlation key, opens Work of its own.
	CorrelationKey string `json:"correlation_key,omitempty"`
	// Version is signed into the hook's URL token (0 when unset). Bumping
	// it revokes this hook's URL alone, keeping its name, Work and threads;
	// doctor --check-secrets prints the new URL.
	Version int `json:"version,omitempty"`
	// FanOut names the targets one delivery goes to. Ingress accepts one
	// Event for each, with its own delivery ID and thread, so a route that
	// takes a target gives it Work of its own: one POST can start Work for
	// several bindings. Without it a delivery is one Event.
	FanOut []string `json:"fan_out,omitempty"`
	// Signature, when set, also checks the sender's own signature of each
	// delivery, refusing one that doesn't verify with 401.
	Signature *Signature `json:"signature,omitempty"`
}

// MaxFanOut bounds a hook's targets. Each target's Event carries the whole
// body, and every Event of a delivery is accepted in one ingress page.
const MaxFanOut = 4

// Key is a parsed delivery or correlation key: a header, or a JSON
// pointer into the body.
type Key struct {
	Header  string
	Pointer string
}

// Set reports whether a key is configured.
func (k Key) Set() bool { return k.Header != "" || k.Pointer != "" }

var (
	hookPattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	headerPattern = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]{1,128}$")
)

// ParseKey parses "header:<name>" or "body:<JSON pointer>". The empty
// string is no key. Its error never quotes the key.
func ParseKey(s string) (Key, error) {
	if s == "" {
		return Key{}, nil
	}
	if name, ok := strings.CutPrefix(s, "header:"); ok {
		if !headerPattern.MatchString(name) {
			return Key{}, errors.New("must have a header name after header:, such as header:X-Delivery-Id")
		}
		return Key{Header: http.CanonicalHeaderKey(name)}, nil
	}
	if ptr, ok := strings.CutPrefix(s, "body:"); ok {
		if _, err := splitPointer(ptr); err != nil {
			return Key{}, errors.New("must have a JSON pointer after body:, such as body:/ticket/id")
		}
		return Key{Pointer: ptr}, nil
	}
	return Key{}, errors.New("must be header:<name> or body:<JSON pointer>")
}

// Keys parses a hook's two keys; the hook has been validated.
func (h Hook) Keys() (delivery, correlation Key) {
	delivery, _ = ParseKey(h.DeliveryKey)
	correlation, _ = ParseKey(h.CorrelationKey)
	return delivery, correlation
}

// Hook finds a hook by name.
func (s Settings) Hook(name string) (Hook, bool) {
	for _, h := range s.Hooks {
		if h.Name == name {
			return h, true
		}
	}
	return Hook{}, false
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
		ce.Add("/webhook_secret", "missing_webhook_secret", "webhook_secret must name one of the entry's secret_names, any long random value that the hooks' URL tokens are derived from")
	} else if secrets != nil && !contains(secrets, s.WebhookSecret) {
		ce.Add("/webhook_secret", "secret_not_selected", "webhook_secret must be one of the entry's secret_names")
	}
	if len(s.Hooks) == 0 {
		ce.Add("/hooks", "missing_hooks", "hooks must list at least one hook")
	}
	seen := map[string]bool{}
	for i, h := range s.Hooks {
		at := extension.ConfigPointer("hooks", i)
		if !hookPattern.MatchString(h.Name) {
			ce.Add(at+"/name", "invalid_name", "a hook's name must be lower case letters, digits, _ and -, at most 64")
		} else if seen[h.Name] {
			ce.Add(at+"/name", "duplicate_name", "another hook has this name; give each hook its own")
		}
		seen[h.Name] = true
		for _, k := range [][2]string{{"delivery_key", h.DeliveryKey}, {"correlation_key", h.CorrelationKey}} {
			if _, err := ParseKey(k[1]); err != nil {
				ce.Add(at+"/"+k[0], "invalid_key", k[0]+" "+err.Error())
			}
		}
		if h.Version < 0 {
			ce.Add(at+"/version", "out_of_range", "version must not be negative")
		}
		checkTargets(ce, at+"/fan_out", h.FanOut)
		if h.Signature != nil {
			_, wrong := h.Signature.parse()
			ce.Merge(at+"/signature", wrong)
			if h.Signature.Secret != "" && secrets != nil && !contains(secrets, h.Signature.Secret) {
				ce.Add(at+"/signature/secret", "secret_not_selected", "the signature's secret must be one of the entry's secret_names")
			}
		}
	}
	return s, ce.Err()
}

// checkTargets adds what is wrong with a hook's fan-out targets, the list at
// path.
func checkTargets(ce *extension.ConfigError, path string, targets []string) {
	if len(targets) > MaxFanOut {
		ce.Add(path, "too_many_targets", fmt.Sprintf("fan_out takes at most %d targets", MaxFanOut))
	}
	seen := map[string]bool{}
	for i, t := range targets {
		if !hookPattern.MatchString(t) {
			ce.Add(path+extension.ConfigPointer(i), "invalid_target", "a target must be lower case letters, digits, _ and -, at most 64")
		} else if seen[t] {
			ce.Add(path+extension.ConfigPointer(i), "duplicate_target", "this target is already in fan_out; list each target once")
		}
		seen[t] = true
	}
}

// RouteConfig is a webhook route's config.
type RouteConfig struct {
	// Hooks limits the route to these hooks (every hook of the scope's
	// webhook entries when empty).
	Hooks []string `json:"hooks,omitempty"`
	// Targets limits the route to these fan-out targets. A route with
	// targets takes only a fan-out hook's deliveries for them; one without
	// takes every delivery of its hooks, whatever the target.
	Targets []string `json:"targets,omitempty"`
}

// ParseRoute parses a route's config. Its refusal is an
// *extension.ConfigError naming every field that is wrong.
func ParseRoute(raw json.RawMessage) (RouteConfig, error) {
	var c RouteConfig
	if err := extension.DecodeConfig(raw, &c); err != nil {
		return c, err
	}
	ce := &extension.ConfigError{}
	for _, l := range []struct {
		field string
		names []string
	}{{"hooks", c.Hooks}, {"targets", c.Targets}} {
		for i, n := range l.names {
			if !hookPattern.MatchString(n) {
				ce.Add(extension.ConfigPointer(l.field, i), "invalid_name", l.field+" must be names of lower case letters, digits, _ and -, at most 64")
			}
		}
	}
	return c, ce.Err()
}

func strictJSON(raw json.RawMessage, v any) error {
	if len(raw) == 0 {
		raw = []byte("{}")
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if x == y {
			return true
		}
	}
	return false
}

// Namespace is an entry's source namespace, and its webhook mount below
// the listener: webhook/<scope>/<entry>.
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
}

type entry struct {
	namespace, scope, config string
	settings                 Settings
	ingress                  *Ingress
}

type state struct {
	o       Options
	host    atomic.Pointer[sdk.Host]
	mu      sync.Mutex
	entries map[string]*entry // by namespace
	public  string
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

// secret resolves one of the entry's secrets by name: the webhook secret,
// or a hook's signature secret.
func (st *state) secret(e *entry) func(context.Context, string) (string, error) {
	return func(ctx context.Context, name string) (string, error) {
		h := st.host.Load()
		if h == nil {
			return "", ErrCredential
		}
		values, err := h.Secrets(ctx, domain.ID(e.scope), name)
		if err != nil || values[name] == "" {
			return "", ErrCredential
		}
		return values[name], nil
	}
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
	st := &state{o: o, entries: map[string]*entry{}}
	ext := sdk.New(Name, sdk.Version(Version), sdk.Command(protocol.HostRunCommand(Name)...),
		sdk.Summary("Signed webhooks where each delivery is Work of its own, deduplicated by a delivery key and threaded by a correlation key."))
	ext.Manifest.Provides.Webhooks = true
	ext.Manifest.Provides.Addresses = true
	ext.Manifest.Provides.Render = true
	ext.Manifest.Provides.Schemas = []protocol.SchemaDecl{{Name: "webhook.delivery", Versions: []int{1}}}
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
	ext.Manifest.Title = "Webhook"
	ext.Manifest.Provides.Extensions[0].Fields = []protocol.FieldDecl{
		{Name: "scope", Help: "the containing scope's id, which it is when left out"},
		{Name: "webhook_secret", Help: "names a selected scope secret the hooks' URL tokens are derived from; rotating it revokes every hook's URL", Required: true},
		{Name: "hooks", Help: `[{"name": "tickets", "correlation_key": "body:/ticket/id"}]: each hook. Optional: delivery_key and correlation_key (header:<name> or body:<JSON pointer>), fan_out (targets), version (signed into its URL) and the sender's signature {secret, header, prefix, algorithm (hmac-sha256, -sha1 or -sha512), encoding (hex or base64), signed (default {body}), timestamp, tolerance_seconds (default 300)}`, Required: true},
	}
	ext.Route(Name, Route{}, sdk.RouteConfig())
	ext.Manifest.Provides.Routes[len(ext.Manifest.Provides.Routes)-1].Fields = []protocol.FieldDecl{
		{Name: "hooks", Help: "the hooks the route takes (every hook of the scope's webhook entries when empty)"},
		{Name: "targets", Help: "the fan-out targets the route takes (every target when empty)"},
	}
	ext.WorkKind(WorkKind)
	registerTools(ext, o.Now)
	ext.Check(Name, func(ctx context.Context, _ *sdk.Host, _ bool) (string, error) { return st.check(ctx, false) })
	ext.Check(Name+"-urls", func(ctx context.Context, _ *sdk.Host, _ bool) (string, error) { return st.check(ctx, true) }, sdk.Deep())
	ext.Manifest.Provides.Checks = append(ext.Manifest.Provides.Checks, protocol.CheckDecl{Name: Name + "-config", Config: true})
	ext.CheckRuns = map[string]func(context.Context, *sdk.Host, protocol.CheckRunParams) (protocol.CheckRunResult, error){Name + "-config": configCheck(reviewConfig)}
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
	ext.Webhooks = func(path string) (http.Handler, bool) {
		entries, _ := st.list()
		for _, e := range entries {
			rest, ok := strings.CutPrefix(path, "/"+e.namespace+"/")
			if !ok {
				continue
			}
			push := func(ctx context.Context, d extension.Delivery) (Receipt, error) {
				accepted, added, err := st.host.Load().DeliverAdded(ctx, e.namespace, protocol.FromDelivery(d))
				return ReceiptOf(accepted, added, err)
			}
			return http.StripPrefix("/"+e.namespace, WebhookHandler(e.namespace, e.settings, st.secret(e), push, o.Now)), rest != ""
		}
		return nil, false
	}
	ext.Addresses = st.addresses
	ext.RevealAddress = st.reveal
	ext.Render = RenderEvent
	return ext
}

// Manifest is the package manifest.
func Manifest() protocol.Manifest { return Build(Options{}).Manifest }

// configure applies one generation; an unchanged entry keeps its ingress.
func (st *state) configure(_ context.Context, h *sdk.Host, p protocol.ConfigureParams) (protocol.ConfigureResult, error) {
	var out protocol.ConfigureResult
	st.host.Store(h)
	st.mu.Lock()
	prev := st.entries
	st.mu.Unlock()
	next := map[string]*entry{}
	decl := []protocol.EventFamily{}
	for _, f := range families() {
		decl = append(decl, protocol.EventFamily{Type: f.Type, ReDerivable: f.ReDerivable, Loss: f.Loss})
	}
	for _, e := range p.Entries {
		if e.Type != Name {
			continue
		}
		settings, err := ParseSettings(e.Config, e.Secrets)
		if err != nil || settings.Scope != e.ScopeID {
			return out, protocol.Errorf(protocol.CodeInvalid, "invalid webhook entry")
		}
		ns := entryNamespace(e)
		digest, _ := json.Marshal(e)
		if old, ok := prev[ns]; ok && old.config == string(digest) {
			next[ns] = old
		} else {
			next[ns] = &entry{namespace: ns, scope: e.ScopeID, config: string(digest), settings: settings,
				ingress: &Ingress{Namespace: ns, Settings: settings, Now: st.o.Now}}
		}
		out.Sources = append(out.Sources, protocol.SourceDecl{Name: ns, Source: protocol.Source{Namespace: ns, ScopeID: e.ScopeID}, Families: decl})
		out.WebhookPaths = append(out.WebhookPaths, "/"+ns)
	}
	st.mu.Lock()
	st.entries, st.public = next, strings.TrimRight(p.PublicURL, "/")
	st.mu.Unlock()
	return out, nil
}

// addresses are the hooks' URLs, each named for its hook and a secret,
// since it ends in the hook's token.
func (st *state) addresses(context.Context, *sdk.Host) ([]extension.DeliveryAddress, error) {
	entries, _ := st.list()
	var out []extension.DeliveryAddress
	for _, e := range entries {
		for _, h := range e.settings.Hooks {
			out = append(out, extension.DeliveryAddress{Source: e.namespace, Name: h.Name, Secret: true})
		}
	}
	return out, nil
}

// reveal is a hook's path with its token.
func (st *state) reveal(ctx context.Context, _ *sdk.Host, source, name string) (string, error) {
	st.mu.Lock()
	e := st.entries[source]
	st.mu.Unlock()
	if e == nil {
		return "", storage.ErrNotFound
	}
	h, ok := e.settings.Hook(name)
	if !ok {
		return "", storage.ErrNotFound
	}
	secret, err := st.secret(e)(ctx, e.settings.WebhookSecret)
	if err != nil {
		return "", &extension.OperationError{Code: "secret_unavailable", Message: "the entry's webhook_secret is unavailable, so the hook's URL can't be worked out"}
	}
	return "/" + e.namespace + "/" + h.Name + "/" + Token(secret, e.namespace, h.Name, h.Version), nil
}

// check lists each hook's path (doctor's webhook check); with urls
// (webhook-urls, doctor --check-secrets) it prints each hook's signed URL,
// which is a capability derived from the entry's secret, and fails when the
// entry's secret or a hook's signature secret is unavailable.
func (st *state) check(ctx context.Context, deep bool) (string, error) {
	entries, public := st.list()
	var items []string
	var failed error
	for _, e := range entries {
		for _, h := range e.settings.Hooks {
			token := "<token>"
			if deep {
				secret, err := st.secret(e)(ctx, e.settings.WebhookSecret)
				if err != nil {
					items = append(items, fmt.Sprintf("%s: hook %s: webhook secret unavailable", e.namespace, h.Name))
					failed = errors.New("a webhook secret is unavailable")
					continue
				}
				token = Token(secret, e.namespace, h.Name, h.Version)
				// A hook whose signature secret is unset would answer every
				// delivery 503, leaving no Event to notice it by.
				if h.Signature != nil {
					if _, err := st.secret(e)(ctx, h.Signature.Secret); err != nil {
						items = append(items, fmt.Sprintf("%s: hook %s: signature secret unavailable", e.namespace, h.Name))
						failed = errors.New("a webhook signature secret is unavailable")
						continue
					}
				}
			}
			line := fmt.Sprintf("%s: hook %s: POST %s/%s/%s/%s", e.namespace, h.Name, public, e.namespace, h.Name, token)
			if !deep {
				line += " (doctor --check-secrets prints the URL)"
			}
			items = append(items, line)
		}
	}
	if len(items) == 0 {
		return "no webhook entries are configured", nil
	}
	return strings.Join(items, "; "), failed
}
