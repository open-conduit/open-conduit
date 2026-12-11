package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/protocol"
)

// TestBindingSecrets: a package resolves the secrets a binding selects only
// when the binding's executor is one of its own, and only names the binding
// selects; another executor's binding, an unselected name, an unknown
// binding or scope and a disabled scope are refused.
func TestBindingSecrets(t *testing.T) {
	binding := func(name, executor string, secrets ...any) map[string]any {
		return map[string]any{"name": name, "executor": executor, "requires": map[string]any{"toolbelt": "mcp"}, "operations": []any{}, "secret_names": secrets, "config": map[string]any{}}
	}
	scope := func(id string, enabled bool) map[string]any {
		return map[string]any{"id": id, "name": id, "enabled": enabled,
			"authorization": map[string]any{"connections": []any{}, "operations": []any{}, "read_scopes": []any{}},
			"bindings":      []any{binding("agent", "agent", "key"), binding("other", "other", "key")}, "routes": []any{}, "extensions": []any{},
			"secret_refs": map[string]any{"key": "env:KEY", "spare": "env:SPARE"}}
	}
	doc := map[string]any{"version": 1, "settings": map[string]any{}, "connections": []any{}, "scopes": []any{scope("work", true), scope("off", false)}}
	raw, _ := json.Marshal(doc)
	s, err := config.Validate(raw, config.Registry{Executors: map[string]extension.Executor{"agent": connTestExecutor{}, "other": connTestExecutor{}}})
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	env := map[string]string{"KEY": "the-key", "SPARE": "spare"}
	d := &daemon{resolver: &config.Resolver{LookupEnv: func(k string) (string, bool) { v, ok := env[k]; return v, ok }}}
	d.external.current.Store(&generationSnapshot{s: s, gen: 1})
	resolve := d.bindingSecrets(protocol.Manifest{Name: "agent-pkg", Provides: protocol.Provides{Executors: []protocol.ExecutorDecl{{Name: "agent"}}}})
	ctx := context.Background()
	if got, err := resolve(ctx, "work", "agent", []string{"key"}); err != nil || got["key"] != "the-key" {
		t.Fatalf("own binding: %v %v", got, err)
	}
	for _, c := range []struct {
		name, scope, binding string
		names                []string
	}{
		{"another executor's binding", "work", "other", []string{"key"}},
		{"a name the binding doesn't select", "work", "agent", []string{"spare"}},
		{"an unknown binding", "work", "nope", []string{"key"}},
		{"an unknown scope", "nope", "agent", []string{"key"}},
		{"a disabled scope", "off", "agent", []string{"key"}},
	} {
		if got, err := resolve(ctx, domain.ID(c.scope), c.binding, c.names); !errors.Is(err, extension.ErrUnauthorized) {
			t.Errorf("%s: %v %v, want refused", c.name, got, err)
		}
	}
}

// TestUnresolvedBindingSecrets: a package learns which of a binding's
// secrets don't resolve, by name and code and never by value, only for a
// binding one of its route handlers serves in the scope, with grants the
// binding offers; any other binding, an unoffered grant, an unknown scope
// and a disabled scope are refused.
func TestUnresolvedBindingSecrets(t *testing.T) {
	binding := func(name string, secrets ...any) map[string]any {
		return map[string]any{"name": name, "executor": "agent", "requires": map[string]any{"toolbelt": "mcp"}, "operations": []any{}, "secret_names": secrets, "config": map[string]any{},
			"grants": []any{map[string]any{"name": "model", "secret_names": []any{"model-key"}}}}
	}
	scope := func(id string, enabled bool) map[string]any {
		return map[string]any{"id": id, "name": id, "enabled": enabled,
			"authorization": map[string]any{"connections": []any{}, "operations": []any{}, "read_scopes": []any{}},
			"bindings":      []any{binding("session", "key", "gone"), binding("other", "key")},
			"routes":        []any{map[string]any{"name": "setup", "handler": "setup", "binding": "session", "active_policy": "drop"}, map[string]any{"name": "issues", "handler": "issues", "binding": "other", "active_policy": "drop"}},
			"extensions":    []any{},
			"secret_refs":   map[string]any{"key": "env:KEY", "gone": "env:GONE", "model-key": "setup:model"}}
	}
	doc := map[string]any{"version": 1, "settings": map[string]any{}, "connections": []any{}, "scopes": []any{scope("work", true), scope("off", false)}}
	raw, _ := json.Marshal(doc)
	s, err := config.Validate(raw, config.Registry{Executors: map[string]extension.Executor{"agent": connTestExecutor{}}, Handlers: map[string]bool{"setup": true, "issues": true}, SecretSchemes: map[string]string{"setup": "setup"}})
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	env := map[string]string{"KEY": "the-key"}
	// The asking package serves the grant's secret through its own scheme.
	// A run resolves it as the host, so the check must too: resolving for
	// the package would report provider_cycle for a secret a run gets.
	served := servedSecrets(func(_ context.Context, r extension.SecretRequest) (string, error) {
		if v := env["SERVED_"+r.Reference]; v != "" {
			return v, nil
		}
		return "", &extension.SecretRefusal{Code: "not_found"}
	})
	d := &daemon{resolver: &config.Resolver{LookupEnv: func(k string) (string, bool) { v, ok := env[k]; return v, ok },
		Providers: func(scheme string) (extension.SecretProvider, string, bool) {
			return served, "setup", scheme == "setup"
		}}}
	d.external.current.Store(&generationSnapshot{s: s, gen: 1})
	unresolved := d.unresolvedBindingSecrets(protocol.Manifest{Name: "setup", Provides: protocol.Provides{Routes: []protocol.RouteDecl{{Handler: "setup"}}}})
	ctx := context.Background()
	got, err := unresolved(ctx, "work", "session", nil)
	if err != nil || len(got) != 1 || got[0].Name != "gone" || got[0].Code == "" {
		t.Fatalf("own route's binding: %+v %v", got, err)
	}
	got, err = unresolved(ctx, "work", "session", []string{"model"})
	if err != nil || len(got) != 2 || got[1] != (extension.UnresolvedSecret{Name: "model-key", Code: "not_found"}) {
		t.Fatalf("with a grant: %+v %v", got, err)
	}
	env["GONE"], env["SERVED_model"] = "back", "m"
	if got, err := unresolved(ctx, "work", "session", []string{"model"}); err != nil || len(got) != 0 {
		t.Fatalf("all stored: %+v %v", got, err)
	}
	for _, c := range []struct {
		name, scope, binding string
		grants               []string
	}{
		{"a binding only another handler's route binds", "work", "other", nil},
		{"a grant the binding doesn't offer", "work", "session", []string{"shell"}},
		{"an unknown binding", "work", "nope", nil},
		{"an unknown scope", "nope", "session", nil},
		{"a disabled scope", "off", "session", nil},
	} {
		if got, err := unresolved(ctx, domain.ID(c.scope), c.binding, c.grants); !errors.Is(err, extension.ErrUnauthorized) {
			t.Errorf("%s: %+v %v, want refused", c.name, got, err)
		}
	}
}

type servedSecrets func(context.Context, extension.SecretRequest) (string, error)

func (f servedSecrets) Serve(ctx context.Context, r extension.SecretRequest) (string, error) {
	return f(ctx, r)
}
