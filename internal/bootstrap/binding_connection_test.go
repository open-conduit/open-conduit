package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/protocol"
)

type connTestExecutor struct{}

func (connTestExecutor) Capabilities() domain.Capabilities {
	return domain.Capabilities{Toolbelt: "mcp"}
}
func (connTestExecutor) Run(context.Context, extension.RunRequest) (extension.RunHandle, error) {
	return nil, errors.New("unused")
}
func (connTestExecutor) Recover(context.Context, extension.RunRequest, domain.Payload) (extension.RunHandle, error) {
	return nil, errors.New("unused")
}

// bindingConnectionDaemon is a daemon whose current generation has an
// `acme` extension entry in scope work naming acme-main, a binding there
// naming acme-reviewer, one naming the other-typed other-bot and one naming
// none; scope bare whose binding names acme-reviewer but which has no acme
// entry; and scope unbound with an acme entry whose authorization grants
// acme-reviewer though no binding names it.
func bindingConnectionDaemon(t *testing.T) *daemon {
	t.Helper()
	binding := func(name, conn string) map[string]any {
		b := map[string]any{"name": name, "executor": "agent", "requires": map[string]any{"toolbelt": "mcp"}, "operations": []any{}, "secret_names": []any{}, "config": map[string]any{}}
		if conn != "" {
			b["connection"] = conn
		}
		return b
	}
	entry := map[string]any{"name": "acme", "type": "acme", "connection": "acme-main", "config": map[string]any{}, "secret_names": []any{}}
	scope := func(id string, conns []any, bindings, extensions []any) map[string]any {
		return map[string]any{"id": id, "name": id,
			"authorization": map[string]any{"connections": conns, "operations": []any{}, "read_scopes": []any{}},
			"bindings":      bindings, "routes": []any{}, "extensions": extensions, "secret_refs": map[string]any{}}
	}
	conn := func(id, typ, env string) map[string]any {
		return map[string]any{"id": id, "type": typ, "config": map[string]any{"account": id}, "secret_refs": map[string]any{"token": "env:" + env}}
	}
	doc := map[string]any{"version": 1, "settings": map[string]any{}, "connections": []any{
		conn("acme-main", "acme", "ACME_MAIN"), conn("acme-reviewer", "acme", "ACME_REVIEWER"), conn("acme-spare", "acme", "ACME_SPARE"), conn("other-bot", "other", "OTHER_BOT"),
	}, "scopes": []any{
		scope("work", []any{"acme-main", "acme-reviewer", "other-bot"}, []any{binding("writer", ""), binding("reviewer", "acme-reviewer"), binding("other", "other-bot")}, []any{entry}),
		scope("bare", []any{"acme-reviewer"}, []any{binding("reviewer", "acme-reviewer")}, []any{}),
		scope("unbound", []any{"acme-main", "acme-reviewer"}, []any{binding("writer", "")}, []any{entry}),
	}}
	raw, _ := json.Marshal(doc)
	reg := config.Registry{
		Executors:   map[string]extension.Executor{"agent": connTestExecutor{}},
		Extensions:  map[string]config.ExtensionType{"acme": {}},
		Connections: map[string]func(json.RawMessage) error{"acme": nil, "other": nil},
	}
	s, err := config.Validate(raw, reg)
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	env := map[string]string{"ACME_MAIN": "main-token", "ACME_REVIEWER": "reviewer-token", "ACME_SPARE": "spare-token", "OTHER_BOT": "other-token"}
	d := &daemon{resolver: &config.Resolver{LookupEnv: func(k string) (string, bool) { v, ok := env[k]; return v, ok }}}
	d.external.current.Store(&generationSnapshot{s: s, gen: 1})
	return d
}

// TestBindingConnectionSecrets: the host resolver, which in-process
// extensions and installed packages share, lets the extension owning a
// connection's type resolve the secrets of a connection a binding in the
// scope names, as well as its entries' own, and refuses a connection that
// isn't granted, that no binding or entry names, or of another type. In a
// scope without one of its entries, a binding's connection is its only
// when it serves toolbelt operations, which act as the connection there
// (#1101).
func TestBindingConnectionSecrets(t *testing.T) {
	d := bindingConnectionDaemon(t)
	acme := d.scopedSecrets("acme", map[string]bool{"acme": true}, map[string]bool{"acme": true}, nil, true)
	ctx := context.Background()
	for conn, want := range map[string]string{"acme-main": "main-token", "acme-reviewer": "reviewer-token"} {
		got, err := acme(ctx, "work", conn, []string{"token"})
		if err != nil || got["token"] != want {
			t.Fatalf("%s: %v %v", conn, got, err)
		}
	}
	refused := []struct {
		name, scope, conn string
		names             []string
	}{
		{"not granted or named", "work", "acme-spare", []string{"token"}},
		{"of another type", "work", "other-bot", []string{"token"}},
		{"granted but named by no binding", "unbound", "acme-reviewer", []string{"token"}},
		{"a name the connection does not have", "work", "acme-reviewer", []string{"password"}},
		{"an unknown connection", "work", "nope", []string{"token"}},
	}
	for _, c := range refused {
		if got, err := acme(ctx, domain.ID(c.scope), c.conn, c.names); !errors.Is(err, extension.ErrUnauthorized) {
			t.Errorf("%s: %v %v", c.name, got, err)
		}
	}
	// Where the extension has no entry, the binding's connection is its
	// for its operations; without operations it isn't.
	if got, err := acme(ctx, "bare", "acme-reviewer", []string{"token"}); err != nil || got["token"] != "reviewer-token" {
		t.Fatalf("named by a binding where the extension has no entry: %v %v", got, err)
	}
	quiet := d.scopedSecrets("acme", map[string]bool{"acme": true}, map[string]bool{"acme": true}, nil, false)
	if got, err := quiet(ctx, "bare", "acme-reviewer", []string{"token"}); !errors.Is(err, extension.ErrUnauthorized) {
		t.Errorf("no entry and no operations: %v %v", got, err)
	}
	if got, err := quiet(ctx, "work", "acme-reviewer", []string{"token"}); err != nil || got["token"] != "reviewer-token" {
		t.Errorf("an entry and no operations: %v %v", got, err)
	}
	// The other type's owner gets its connection; acme's are refused to it.
	other := d.scopedSecrets("acme", map[string]bool{"acme": true}, map[string]bool{"other": true}, nil, true)
	if got, err := other(ctx, "work", "other-bot", []string{"token"}); err != nil || got["token"] != "other-token" {
		t.Fatalf("other-bot to its owner: %v %v", got, err)
	}
	if _, err := other(ctx, "work", "acme-reviewer", []string{"token"}); !errors.Is(err, extension.ErrUnauthorized) {
		t.Fatalf("acme-reviewer to the other type's owner: %v", err)
	}
}

// TestBindingConnectionConfigure: configure sends each entry the
// connections the scope's bindings name, of the extension's connection
// types, with their config and secret names; a binding without a
// connection adds nothing.
func TestBindingConnectionConfigure(t *testing.T) {
	d := bindingConnectionDaemon(t)
	params := d.configureParams(map[string]bool{"acme": true}, map[string]bool{"acme": true})
	got := map[string]protocol.ConfigEntry{}
	for _, e := range params.Entries {
		got[e.ScopeID] = e
	}
	work := got["work"]
	if work.Connection == nil || work.Connection.ID != "acme-main" {
		t.Fatalf("the entry's own connection: %+v", work.Connection)
	}
	want := []protocol.ConnectionEntry{{ID: "acme-reviewer", Type: "acme", Config: json.RawMessage(`{"account":"acme-reviewer"}`), Secrets: []string{"token"}}}
	if !reflect.DeepEqual(work.BindingConnections, want) {
		t.Fatalf("binding connections in work: %+v", work.BindingConnections)
	}
	if u, ok := got["unbound"]; !ok || len(u.BindingConnections) != 0 {
		t.Fatalf("a scope whose bindings name no connection: %+v", u)
	}
	if _, ok := got["bare"]; ok {
		t.Fatal("a scope without the extension's entry was configured")
	}
	// Every scope's binding connections, entry or not, so an operation can
	// act as one in a scope that takes no events from the extension.
	scoped := map[string][]protocol.ConnectionEntry{}
	for _, sc := range params.BindingConnections {
		scoped[sc.ScopeID] = sc.Connections
	}
	if !reflect.DeepEqual(scoped["bare"], want) || !reflect.DeepEqual(scoped["work"], want) {
		t.Fatalf("scope binding connections: %+v", params.BindingConnections)
	}
	if _, ok := scoped["unbound"]; ok {
		t.Fatalf("a scope whose bindings name no connection: %+v", scoped["unbound"])
	}
	other := d.configureParams(map[string]bool{"acme": true}, map[string]bool{"other": true})
	for _, e := range other.Entries {
		if e.ScopeID == "work" && (len(e.BindingConnections) != 1 || e.BindingConnections[0].ID != "other-bot") {
			t.Fatalf("the other type's owner: %+v", e.BindingConnections)
		}
	}
}

// containerConnectionDaemon is a daemon whose current generation has two
// connections of a container provider package's type, cloud: scope pods
// has binding a in a pod container naming cloud-a and binding b in one
// naming cloud-b; scope plain grants cloud-a but its binding runs in a pod
// container that names none; scope named has a binding naming cloud-a as
// its own connection, with no container. The package declares no entry
// type, so it is configured only through the bindings' containers.
func containerConnectionDaemon(t *testing.T) *daemon {
	t.Helper()
	const image = "ghcr.io/acme/agent@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	binding := func(name, container, own string) map[string]any {
		b := map[string]any{"name": name, "executor": "agent", "requires": map[string]any{"toolbelt": "mcp"}, "operations": []any{}, "secret_names": []any{}, "config": map[string]any{}}
		if container != "-" {
			cfg := map[string]any{"image": image}
			if container != "" {
				cfg["connection"] = container
			}
			b["container"] = map[string]any{"provider": "pod", "config": cfg}
		}
		if own != "" {
			b["connection"] = own
		}
		return b
	}
	scope := func(id string, conns []any, bindings ...any) map[string]any {
		return map[string]any{"id": id, "name": id,
			"authorization": map[string]any{"connections": conns, "operations": []any{}, "read_scopes": []any{}},
			"bindings":      bindings, "routes": []any{}, "extensions": []any{}, "secret_refs": map[string]any{}}
	}
	conn := func(id, env string) map[string]any {
		return map[string]any{"id": id, "type": "cloud", "config": map[string]any{"account": id}, "secret_refs": map[string]any{"token": "env:" + env}}
	}
	doc := map[string]any{"version": 1, "settings": map[string]any{}, "connections": []any{conn("cloud-a", "CLOUD_A"), conn("cloud-b", "CLOUD_B")}, "scopes": []any{
		scope("pods", []any{"cloud-a", "cloud-b"}, binding("a", "cloud-a", ""), binding("b", "cloud-b", "")),
		scope("plain", []any{"cloud-a"}, binding("a", "", "")),
		scope("named", []any{"cloud-a"}, binding("a", "-", "cloud-a")),
	}}
	raw, _ := json.Marshal(doc)
	reg := config.Registry{
		Executors:        map[string]extension.Executor{"agent": containerTestExecutor{}},
		Connections:      map[string]func(json.RawMessage) error{"cloud": nil},
		Containers:       map[string]func(json.RawMessage) error{"pod": nil},
		ContainerOwners:  map[string]string{"pod": "cloud"},
		ConnectionOwners: map[string]string{"cloud": "cloud"},
	}
	s, err := config.Validate(raw, reg)
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	env := map[string]string{"CLOUD_A": "account-a-token", "CLOUD_B": "account-b-token"}
	d := &daemon{resolver: &config.Resolver{LookupEnv: func(k string) (string, bool) { v, ok := env[k]; return v, ok }}}
	d.external.current.Store(&generationSnapshot{s: s, gen: 1})
	return d
}

type containerTestExecutor struct{ connTestExecutor }

func (containerTestExecutor) Capabilities() domain.Capabilities {
	return domain.Capabilities{Toolbelt: "mcp", Container: true}
}

// TestContainerConnectionSecrets: a package that provides only containers
// resolves the token of a connection its binding's container config names,
// each binding reaching its own account, and is refused one in a scope
// whose containers name none, or that a binding names only as its own
// connection (that is the executor's).
func TestContainerConnectionSecrets(t *testing.T) {
	d := containerConnectionDaemon(t)
	cloud := d.scopedSecrets("cloud", nil, map[string]bool{"cloud": true}, map[string]bool{"pod": true}, false)
	ctx := context.Background()
	for conn, want := range map[string]string{"cloud-a": "account-a-token", "cloud-b": "account-b-token"} {
		got, err := cloud(ctx, "pods", conn, []string{"token"})
		if err != nil || got["token"] != want {
			t.Fatalf("%s: %v %v", conn, got, err)
		}
	}
	for _, scope := range []domain.ID{"plain", "named"} {
		if got, err := cloud(ctx, scope, "cloud-a", []string{"token"}); !errors.Is(err, extension.ErrUnauthorized) {
			t.Errorf("%s: %v %v", scope, got, err)
		}
	}
	// Negative control: without its container types the package is
	// refused even where its containers name the connection, as before.
	if _, err := d.scopedSecrets("cloud", nil, map[string]bool{"cloud": true}, nil, false)(ctx, "pods", "cloud-a", []string{"token"}); !errors.Is(err, extension.ErrUnauthorized) {
		t.Fatalf("without container types: %v", err)
	}
}

// TestContainerCredentials: a launch's container is checked against the
// current values of the connection its config names, resolved for the
// package providing the container, whatever that package asked for
// before; none for a config naming no connection. A connection that can't
// be resolved, or a provider no running package declares, refuses the
// launch rather than skipping the check.
func TestContainerCredentials(t *testing.T) {
	d := containerConnectionDaemon(t)
	var m protocol.Manifest
	m.Name = "cloud"
	m.Provides.Containers = []protocol.ContainerDecl{{Type: "pod"}}
	d.external.byName = map[string]*installed{"cloud": {m: m}}
	ctx := context.Background()
	for conn, want := range map[string]string{"cloud-a": "account-a-token", "cloud-b": "account-b-token"} {
		got, err := d.containerCredentials(ctx, "pods", "pod", json.RawMessage(`{"image":"x","connection":"`+conn+`"}`))
		if err != nil || !reflect.DeepEqual(got, []string{want}) {
			t.Fatalf("%s: %v %v", conn, got, err)
		}
	}
	if got, err := d.containerCredentials(ctx, "plain", "pod", json.RawMessage(`{"image":"x"}`)); err != nil || got != nil {
		t.Fatalf("no connection: %v %v", got, err)
	}
	for name, c := range map[string]struct {
		provider, conn string
	}{
		"an unknown connection":       {"pod", "nope"},
		"a provider nobody runs":      {"docker", "cloud-a"},
		"a secret that can't resolve": {"pod", "cloud-a"},
	} {
		if name == "a secret that can't resolve" {
			d.resolver = &config.Resolver{LookupEnv: func(string) (string, bool) { return "", false }}
		}
		if _, err := d.containerCredentials(ctx, "pods", c.provider, json.RawMessage(`{"connection":"`+c.conn+`"}`)); !errors.Is(err, extension.ErrSandboxUnavailable) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestPackageReadsScopesGrantedItsOperations: a package may read a scope
// that grants a binding one of its operations, though nothing else there is
// the package's, since the operation has to look up the Work that calls it.
// Such a scope doesn't use the package otherwise, and lends it no
// connection or secret.
func TestPackageReadsScopesGrantedItsOperations(t *testing.T) {
	m := protocol.Manifest{Name: "acme", Provides: protocol.Provides{Extensions: []protocol.ExtensionDecl{{Type: "acme"}}, Connections: []protocol.TypeDecl{{Type: "acme"}},
		Operations: []protocol.OperationDecl{{Name: "acme.issue.create"}}}}
	scope := func(id string, enabled bool, entries []config.Extension, bindings ...config.Binding) *config.EffectiveScope {
		return &config.EffectiveScope{ID: domain.ID(id), Enabled: enabled, Extensions: entries, Bindings: bindings}
	}
	calls := config.Binding{Name: "agent", Operations: []string{"read_context", "acme.issue.create"}}
	scopes := []*config.EffectiveScope{
		scope("tracker", true, []config.Extension{{Name: "acme", Type: "acme"}}),
		scope("alarms", true, nil, calls),
		scope("granted", true, nil, config.Binding{Name: "agent", Grants: []config.Grant{{Name: "file", Operations: []string{"acme.issue.create"}}}}),
		scope("other", true, []config.Extension{{Name: "chat", Type: "chat"}}, config.Binding{Name: "agent", Operations: []string{"read_context", "chat.reply"}}),
		scope("off", false, nil, calls),
	}
	s := &config.Snapshot{Scopes: map[domain.ID]*config.EffectiveScope{}}
	for _, sc := range scopes {
		s.Order, s.Scopes[sc.ID] = append(s.Order, sc.ID), sc
	}
	d := &daemon{resolver: &config.Resolver{}}
	d.external.current.Store(&generationSnapshot{s: s, gen: 1})
	if got, want := d.packageScopes(m), []domain.ID{"tracker", "alarms", "granted"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("scopes the package may read: %v, want %v", got, want)
	}
	if usesExtension(s, s.Scopes["alarms"], m) {
		t.Fatal("a scope that only grants an operation counts as using the package")
	}
	secrets := d.scopedSecrets(m.Name, map[string]bool{"acme": true}, map[string]bool{"acme": true}, nil, true)
	for _, connection := range []string{"", "acme-main"} {
		if v, err := secrets(context.Background(), "alarms", connection, []string{"token"}); !errors.Is(err, extension.ErrUnauthorized) {
			t.Fatalf("the scope lent a secret of connection %q: %v %v", connection, v, err)
		}
	}
}
