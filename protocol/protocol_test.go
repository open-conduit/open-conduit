package protocol_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/observability"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// firstParty are the shipped extensions and executors the 07-01 inventory
// read; every wire method must name at least one of them.
var firstParty = map[string]bool{
	"github": true, "slack": true, "linear": true, "jira": true, "bitbucket": true, "schedule": true,
	"introspection": true, "human": true, "posthog": true, "git": true, "shell": true, "claude-code": true, "chat-completions": true, "setup": true,
	"srt": true, "codex": true, "antigravity": true, "docker": true, "ssh": true, "ngrok": true, "cloudflared": true, "oidc": true, "aws": true,
	"mcp": true, "otlp": true,
}

// useCases is the 07-01 inventory: the shipped first-party extensions and
// executors that need each wire method. It lives with the test, not the
// catalogue, so the public protocol names no service or executor (#354).
var useCases = map[string][]string{
	"initialize":                   {"github", "slack", "linear", "jira", "bitbucket", "schedule", "introspection", "posthog", "git", "shell", "claude-code", "codex", "antigravity", "srt", "docker", "ssh", "ngrok", "cloudflared"},
	"configure":                    {"github", "slack", "linear", "jira", "bitbucket", "schedule", "introspection", "posthog", "docker", "ssh"},
	"validate":                     {"setup", "github", "slack", "linear", "jira", "bitbucket", "schedule", "introspection", "posthog", "git", "shell", "claude-code", "srt", "docker", "ssh"},
	"shutdown":                     {"posthog", "introspection", "slack"},
	"$/cancel":                     {"github", "slack", "claude-code", "shell"},
	"ingress.push":                 {"github", "slack", "linear", "jira", "bitbucket", "schedule"},
	"ingress.reconcile":            {"github", "slack", "linear", "jira", "bitbucket", "schedule"},
	"webhook.handle":               {"github", "slack", "linear", "jira", "bitbucket", "schedule"},
	"address.list":                 {"github", "slack", "linear", "jira", "bitbucket", "schedule"},
	"address.reveal":               {"schedule"},
	"choice.list":                  {"slack"},
	"ingress.deliver":              {"slack"},
	"route.match":                  {"github", "slack", "linear", "jira", "bitbucket", "schedule", "introspection"},
	"route.samples":                {"slack"},
	"work_kind.trigger":            {"schedule"},
	"recurrence.next":              {"schedule", "introspection"},
	"operation.call":               {"github", "slack", "linear", "jira", "bitbucket", "introspection"},
	"operation.wait":               {"github"},
	"operation.emit":               {"introspection"},
	"emit.commit":                  {"introspection"},
	"wait.progress":                {"github"},
	"operation.gate":               {"human"},
	"work.admit":                   {"human"},
	"work.settle_hold":             {"human"},
	"dependency.filter":            {"github"},
	"event.describe":               {"github", "slack", "human", "linear"},
	"event.render":                 {"github", "slack", "introspection"},
	"executor.run":                 {"shell", "claude-code", "github"},
	"executor.wait":                {"shell", "claude-code", "github"},
	"executor.recover":             {"shell", "claude-code"},
	"executor.resume":              {"shell", "claude-code"},
	"executor.interrupt":           {"shell", "claude-code"},
	"executor.inject":              {"shell", "claude-code"},
	"executor.stop":                {"shell", "claude-code"},
	"executor.forget":              {"shell", "claude-code"},
	"executor.sweep":               {"shell", "claude-code", "codex", "antigravity"},
	"executor.known":               {"shell", "claude-code", "codex", "antigravity"},
	"executor.attach":              {"claude-code"},
	"executor.container_attach":    {"claude-code"},
	"executor.live":                {"claude-code"},
	"executor.taken_in":            {"shell", "claude-code", "codex", "antigravity", "chat-completions"},
	"executor.account":             {"claude-code", "codex", "antigravity", "chat-completions"},
	"executor.continuity":          {"chat-completions"},
	"executor.clear_continuity":    {"chat-completions"},
	"executor.interactive_launch":  {"claude-code", "codex", "antigravity"},
	"execution.persist_recovery":   {"shell", "claude-code", "github"},
	"execution.answered":           {"claude-code", "codex", "chat-completions"},
	"resource.acquire":             {"claude-code"},
	"resource.lookup":              {"claude-code"},
	"provider.acquire":             {"git"},
	"provider.lookup":              {"git"},
	"provider.refresh":             {"git"},
	"provider.read":                {"git"},
	"provider.reconcile":           {"git"},
	"provider.owner_status":        {"git"},
	"provider.step":                {"git"},
	"provider.sweep":               {"git"},
	"provider.unsaved":             {"git"},
	"sandbox_provider.plan":        {"srt"},
	"sandbox_provider.adopt":       {"srt"},
	"container_provider.plan":      {"docker", "ssh"},
	"container_provider.create":    {"docker", "ssh"},
	"container_provider.signal":    {"docker", "ssh"},
	"container_provider.stop":      {"docker", "ssh"},
	"container_provider.inspect":   {"docker", "ssh"},
	"container_provider.list":      {"docker", "ssh"},
	"container_provider.remove":    {"docker", "ssh"},
	"container_provider.forward":   {"docker"},
	"container_provider.place":     {"ssh"},
	"container_provider.collect":   {"ssh"},
	"container_provider.reattach":  {"ssh"},
	"container_provider.site_run":  {"ssh"},
	"container_provider.store_run": {"ssh"},
	"site.run":                     {"git"},
	"site.store_run":               {"git"},
	"tunnel.run":                   {"ngrok", "cloudflared"},
	"backup_destination.write":     {"aws"},
	"backup_destination.abort":     {"aws"},
	"backup_destination.list":      {"aws"},
	"backup_destination.files":     {"aws"},
	"backup_destination.read":      {"aws"},
	"backup_destination.stored":    {"aws"},
	"backup_destination.delete":    {"aws"},
	"tunnel.url":                   {"ngrok", "cloudflared"},
	"credential.verify":            {"oidc"},
	"secret.serve":                 {"aws"},
	"secret.store":                 {"aws"},
	"secret.delete":                {"aws"},
	"kv.get":                       {"github", "slack", "linear", "jira", "bitbucket", "schedule", "introspection", "claude-code", "codex", "antigravity"},
	"kv.list":                      {"github", "slack", "linear", "jira", "introspection", "claude-code", "codex", "antigravity"},
	"kv.commit":                    {"github", "slack", "linear", "jira", "bitbucket", "schedule", "introspection", "claude-code", "codex", "antigravity"},
	"state.work":                   {"github", "slack", "linear", "jira", "bitbucket", "claude-code", "codex", "antigravity"},
	"state.works":                  {"github", "slack", "linear", "jira", "schedule", "introspection"},
	"state.executions":             {"github", "slack", "linear", "jira", "schedule"},
	"state.execution":              {"github", "human", "aws"},
	"state.event":                  {"github"},
	"state.events":                 {"github", "schedule"},
	"state.scopes":                 {"github", "introspection", "claude-code", "codex", "antigravity"},
	"state.timers":                 {"schedule", "introspection"},
	"state.waits":                  {"human"},
	"state.pending":                {"github", "slack"},
	"state.retry":                  {"slack"},
	"state.hold":                   {"slack"},
	"state.start_delay":            {"github"},
	"state.sequence":               {"human"},
	"timer.arm":                    {"schedule", "introspection"},
	"timer.cancel":                 {"schedule", "introspection"},
	"event.accept":                 {"github", "schedule", "introspection"},
	"work.cancel":                  {"introspection"},
	"artifact.create":              {"shell", "claude-code"},
	"artifact.write":               {"shell", "claude-code"},
	"artifact.commit":              {"shell", "claude-code"},
	"artifact.abort":               {"shell", "claude-code"},
	"artifact.read":                {"github", "slack"},
	"secret.resolve":               {"github", "slack", "linear", "jira", "bitbucket", "schedule", "posthog"},
	"secret.unresolved":            {"setup"},
	"secret.keep":                  {"mcp"},
	"secret.kept":                  {"mcp"},
	"secret.drop":                  {"mcp"},
	"signin.start":                 {"mcp"},
	"signin.complete":              {"mcp"},
	"signin.list":                  {"mcp"},
	"signin.forget":                {"mcp"},
	"task.run":                     {"github", "slack", "linear", "jira", "bitbucket", "schedule", "introspection", "claude-code", "codex", "antigravity"},
	"task.wake":                    {"github", "slack"},
	"telemetry.export":             {"posthog", "introspection"},
	"telemetry.metrics":            {"otlp"},
	"telemetry.traces":             {"otlp"},
	"telemetry.sink":               {"posthog"},
	"telemetry.capture":            {"introspection", "posthog"},
	"action.list":                  {"slack"},
	"request.list":                 {"slack"},
	"action.submit":                {"github"},
	"probe.serve":                  {"github", "claude-code"},
	"sandbox.plan":                 {"shell", "claude-code"},
	"sandbox.entry_plan":           {"mcp"},
	"sandbox.adopt":                {"shell", "claude-code"},
	"container.launch":             {"shell", "claude-code"},
	"container.adopt":              {"shell", "claude-code"},
	"container.reattach":           {"shell"},
	"probe.list":                   {"setup"},
	"probe.run":                    {"setup"},
	"config.base":                  {"setup"},
	"config.edit":                  {"setup"},
	"config.validate":              {"setup"},
	"config.candidate":             {"setup"},
	"config.trace":                 {"setup"},
	"check.run":                    {"github", "slack", "linear", "jira", "bitbucket", "schedule", "introspection", "posthog", "git", "claude-code", "srt", "docker", "ssh", "ngrok", "cloudflared"},
	"run.environment":              {"github"},
	"event.render_owned":           {"claude-code", "chat-completions", "codex", "antigravity"},
	"target.resolve":               {"schedule"},
	"wait.target":                  {"github"},
	"scope.authorize":              {"github"},
	"segment.ended":                {"github"},
	"work.erased":                  {"github", "slack", "linear", "jira", "bitbucket", "human", "introspection", "mcp", "git", "claude-code", "codex", "antigravity", "chat-completions"},
	"work.annotate":                {"github"},
	"work.actions":                 {"github"},
	"work.act":                     {"github"},
	"work.requests":                {"human"},
	"view.render":                  {"human"},
	"setup.run":                    {"github", "slack", "linear", "jira"},
	"setup.print":                  {"slack", "linear", "jira"},
	"setup.prompt":                 {"slack", "linear", "jira"},
	"setup.choose":                 {"slack"},
	"setup.open_url":               {"slack", "linear", "jira"},
	"setup.store_secret":           {"slack", "linear", "jira"},
	"setup.look_path":              {"slack"},
	"setup.run_command":            {"slack"},
}

// contractOnly are methods no shipped extension calls yet but a public
// contract needs over the wire, with why: sdk.Store keeping a storage.Tx
// read's promise, or a provider capability no bundled provider has a use
// for. A method listed here still carries its contract.
var contractOnly = map[string]string{
	// storage.Tx.WorkEvents' cost follows the Work's own events; without
	// it sdk.Store would scan the whole log through state.events (#536).
	"state.work_events": "storage.Tx.WorkEvents",
	// storage.Tx.EventByDelivery's cost follows one Event; without it
	// sdk.Store would scan the whole log through state.events (#707).
	"state.delivery": "storage.Tx.EventByDelivery",
	// A provider whose runs share no filesystem with the host is handed
	// the forward's material when it changes (#1014). The bundled
	// providers don't need it: docker's runs share the host's files and
	// ssh's reach the socket over ssh's own forward.
	"container_provider.deliver_forward": "extension.ContainerForwardDeliverer.DeliverForward",
	// No bundled provider makes anything a run can use where it already is: a
	// workspace isn't, and is what they make (#1298). The branches example is.
	"provider.make":   "extension.InstanceProvider.MakeInstance",
	"provider.reach":  "extension.InstanceProvider.ReachInstance",
	"provider.remove": "extension.InstanceProvider.RemoveInstance",
}

func TestCatalogueMapsEveryMethodToAShippedUse(t *testing.T) {
	names := map[string]bool{}
	for _, m := range protocol.Methods {
		if names[m.Name] {
			t.Errorf("duplicate method %s", m.Name)
		}
		names[m.Name] = true
		if contract, ok := contractOnly[m.Name]; ok {
			if !slices.Contains(m.Contract, contract) || len(useCases[m.Name]) > 0 {
				t.Errorf("%s: a contract-only method carries %s and has no shipped use case yet; once one ships, list it in useCases instead", m.Name, contract)
			}
		} else if len(useCases[m.Name]) == 0 || len(m.Contract) == 0 {
			t.Errorf("%s: needs a shipped use case and the contract it carries", m.Name)
		}
		for _, u := range useCases[m.Name] {
			if !firstParty[u] {
				t.Errorf("%s: unknown use case %q", m.Name, u)
			}
		}
		switch m.Direction {
		case protocol.HostToExtension, protocol.ExtensionToHost:
		case protocol.Both:
			if !m.Notification {
				t.Errorf("%s: only notifications go both ways", m.Name)
			}
		default:
			t.Errorf("%s: direction %q", m.Name, m.Direction)
		}
		// In-transaction calls are host-initiated, answered and bounded.
		if m.InTransaction && (m.Direction != protocol.HostToExtension || m.Notification) {
			t.Errorf("%s: an in-transaction method must be a host-to-extension request", m.Name)
		}
	}
	for name := range useCases {
		if !names[name] {
			t.Errorf("use cases for %s, which the catalogue doesn't have", name)
		}
	}
	if _, ok := protocol.Lookup("kv.commit"); !ok {
		t.Fatal("lookup")
	}
}

// TestCatalogueCoversThePublicContract checks mechanically that every method
// of the public in-process contracts an extension implements or consumes is
// carried by some wire method, so the subprocess boundary loses no shipped
// interaction.
func TestCatalogueCoversThePublicContract(t *testing.T) {
	carried := map[string]bool{}
	for _, m := range protocol.Methods {
		for _, c := range m.Contract {
			carried[strings.Fields(c)[0]] = true
		}
	}
	interfaces := map[string]reflect.Type{
		"extension.Ingress":                 reflect.TypeFor[extension.Ingress](),
		"extension.RouteHandler":            reflect.TypeFor[extension.RouteHandler](),
		"extension.RouteSampler":            reflect.TypeFor[extension.RouteSampler](),
		"extension.Executor":                reflect.TypeFor[extension.Executor](),
		"extension.RunHandle":               reflect.TypeFor[extension.RunHandle](),
		"extension.InterruptExecutor":       reflect.TypeFor[extension.InterruptExecutor](),
		"extension.InjectExecutor":          reflect.TypeFor[extension.InjectExecutor](),
		"extension.ResumeExecutor":          reflect.TypeFor[extension.ResumeExecutor](),
		"extension.ForgetExecutor":          reflect.TypeFor[extension.ForgetExecutor](),
		"extension.StopExecutor":            reflect.TypeFor[extension.StopExecutor](),
		"extension.AttachExecutor":          reflect.TypeFor[extension.AttachExecutor](),
		"extension.ContainerAttachExecutor": reflect.TypeFor[extension.ContainerAttachExecutor](),
		"extension.IntakeExecutor":          reflect.TypeFor[extension.IntakeExecutor](),
		"extension.LiveExecutor":            reflect.TypeFor[extension.LiveExecutor](),
		"extension.ContinuityExecutor":      reflect.TypeFor[extension.ContinuityExecutor](),
		"extension.InteractiveLauncher":     reflect.TypeFor[extension.InteractiveLauncher](),
		"extension.ResourceProvider":        reflect.TypeFor[extension.ResourceProvider](),
		"extension.ResourceBroker":          reflect.TypeFor[extension.ResourceBroker](),
		"extension.ResourceModeDefaulter":   reflect.TypeFor[extension.ResourceModeDefaulter](),
		"extension.ResourceSandboxChecker":  reflect.TypeFor[extension.ResourceSandboxChecker](),
		"extension.ResourceModer":           reflect.TypeFor[extension.ResourceModer](),
		"extension.FolderConfigurer":        reflect.TypeFor[extension.FolderConfigurer](),
		"extension.Setup":                   reflect.TypeFor[extension.Setup](),
		"extension.SetupProbes":             reflect.TypeFor[extension.SetupProbes](),
		"extension.SandboxBroker":           reflect.TypeFor[extension.SandboxBroker](),
		"extension.SandboxProvider":         reflect.TypeFor[extension.SandboxProvider](),
		"extension.TunnelProvider":          reflect.TypeFor[extension.TunnelProvider](),
		"extension.BackupDestination":       reflect.TypeFor[extension.BackupDestination](),
		"extension.CredentialVerifier":      reflect.TypeFor[extension.CredentialVerifier](),
		"extension.SecretProvider":          reflect.TypeFor[extension.SecretProvider](),
		"extension.ContainerBroker":         reflect.TypeFor[extension.ContainerBroker](),
		"extension.SetupHost":               reflect.TypeFor[extension.SetupHost](),
		"observability.Exporter":            reflect.TypeFor[observability.Exporter](),
	}
	for name, typ := range interfaces {
		for i := 0; i < typ.NumMethod(); i++ {
			if key := name + "." + typ.Method(i).Name; !carried[key] {
				t.Errorf("%s is not carried by any wire method", key)
			}
		}
	}
	// Storage: the namespaced KV and the read views extensions use. Writes
	// to core records (AcceptEvent, PutWork, leases, timers) are never
	// exposed; they go through event.accept, timer.arm and work.cancel.
	for _, m := range []string{"Get", "Put", "Delete", "List", "Work", "ListWorks", "LiveWorks", "QueryWorks", "WorkByCorrelation", "ListExecutions", "QueryExecutions", "Execution", "Event", "EventByDelivery", "Events", "WorkEvents", "ScopeEvents", "TypeEvents", "CorrelationEvents", "QueryEvents", "ListScopes", "Scope", "ListTimers"} {
		if _, ok := reflect.TypeFor[storage.Tx]().MethodByName(m); !ok || !carried["storage.Tx."+m] {
			t.Errorf("storage.Tx.%s is not carried", m)
		}
	}
	for _, forbidden := range []string{"AcceptEvent", "PutWork", "Claim", "Renew", "Release", "PutTimer", "FireTimer", "PutWait", "PutScope", "PutExecution", "MarkRouted", "SetEventScope"} {
		if carried["storage.Tx."+forbidden] {
			t.Errorf("storage.Tx.%s must not cross the boundary", forbidden)
		}
	}
	for _, f := range []string{"Handler", "Wait", "Emit"} {
		if !carried["extension.Operation."+f] {
			t.Errorf("extension.Operation.%s is not carried", f)
		}
	}
	for _, f := range []string{"PersistRecovery", "Answered", "Render"} {
		if !carried["extension.RunRequest."+f] {
			t.Errorf("extension.RunRequest.%s is not carried", f)
		}
	}
	if !carried["extension.Registration.DependencyFilter"] || !carried["extension.Registration.Gate"] || !carried["extension.EmitPlan.Commit"] {
		t.Error("pure registration callbacks are not carried")
	}
}

func load(t *testing.T, name string) protocol.Manifest {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	m, err := protocol.ParseManifest(data)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return m
}

// TestExampleManifests covers a workspace-free ingress workload and an
// execution workload (plus timers and committed emissions) with one manifest
// format and one method catalogue: neither needs a special-case path.
func TestExampleManifests(t *testing.T) {
	ingress := load(t, "ingress-support.json").Enabled()
	for _, want := range []string{"initialize", "configure", "ingress.push", "ingress.reconcile", "ingress.deliver", "webhook.handle", "route.match", "operation.call", "task.run", "kv.commit", "state.works", "setup.prompt", "event.render", "check.run"} {
		if !slices.Contains(ingress, want) {
			t.Errorf("ingress example lacks %s", want)
		}
	}
	for _, absent := range []string{"executor.run", "resource.acquire", "provider.acquire", "timer.arm", "emit.commit", "telemetry.export"} {
		if slices.Contains(ingress, absent) {
			t.Errorf("ingress example enables %s", absent)
		}
	}
	exec := load(t, "executor-workspace.json").Enabled()
	for _, want := range []string{"executor.run", "executor.wait", "executor.recover", "executor.resume", "executor.interrupt", "executor.inject", "executor.stop", "executor.forget", "executor.attach", "execution.persist_recovery", "resource.acquire", "provider.reconcile", "provider.owner_status", "artifact.write", "kv.get"} {
		if !slices.Contains(exec, want) {
			t.Errorf("executor example lacks %s", want)
		}
	}
	for _, absent := range []string{"ingress.push", "route.match", "operation.call", "setup.run"} {
		if slices.Contains(exec, absent) {
			t.Errorf("executor example enables %s", absent)
		}
	}
	sched := load(t, "scheduled-reporting.json").Enabled()
	for _, want := range []string{"recurrence.next", "timer.arm", "work_kind.trigger", "operation.emit", "emit.commit", "event.accept", "work.cancel", "telemetry.export"} {
		if !slices.Contains(sched, want) {
			t.Errorf("scheduled example lacks %s", want)
		}
	}
}

// TestEveryMethodIsReachable checks that a manifest declaring every surface
// enables the whole catalogue, so no Method.Provides key is misspelled.
func TestEveryMethodIsReachable(t *testing.T) {
	m := load(t, "ingress-support.json")
	e := load(t, "executor-workspace.json").Provides
	m.Provides.Executors, m.Provides.Resources = e.Executors, e.Resources
	m.Provides.Recurrences, m.Provides.Exporters, m.Provides.Annotate, m.Provides.Actions, m.Provides.Panels = []string{"chat.calendar"}, true, true, true, true
	m.Provides.Operations = append(m.Provides.Operations, protocol.OperationDecl{Name: "chat.wait", Kind: protocol.OperationWait}, protocol.OperationDecl{Name: "chat.note", Kind: protocol.OperationEmit, Commit: true})
	m.Provides.DependencyFilter, m.Provides.RunEnvironment, m.Provides.ConfigCandidate, m.Provides.OperationGate, m.Provides.StartGate = true, true, true, true, true
	m.Provides.Pages = []protocol.PageDecl{{ID: "chat", Title: "Chat", Entry: "chat", WorkKind: "chat.conversation", Start: "start", Compose: []string{"message"}, Route: "chat"}}
	m.Provides.Routes[0].Samples, m.Provides.Addresses = true, true
	m.Provides.Extensions[0].Choices = []string{"channels"}
	m.Provides.Targets, m.Provides.SegmentEnd, m.Provides.WorkErased = []string{"chat"}, true, true
	m.Provides.Sandboxes = []protocol.SandboxDecl{{Type: "chat-jail"}}
	m.Provides.Extensions[0].Sandbox = protocol.EntrySandboxOptional
	m.Provides.Containers = []protocol.ContainerDecl{{Type: "chat-pod", Forward: true, Place: true, Store: true, Collect: true, Reattach: true, DeliverForward: true}}
	m.Provides.Tunnels = []protocol.TunnelDecl{{Type: "chat-tunnel"}}
	m.Provides.Verifiers = []protocol.VerifierDecl{{Type: "chat-idp"}}
	m.Provides.SecretSchemes = []protocol.SecretSchemeDecl{{Scheme: "chat-vault", Writable: true}}
	m.Provides.BackupDestinations = []protocol.BackupDestinationDecl{{Type: "chat-bucket", Prune: true}}
	m.Provides.Resources[0].Sweep, m.Provides.Resources[0].Unsaved, m.Provides.Resources[0].Refresh, m.Provides.Resources[0].Read, m.Provides.Resources[0].Sites = true, true, true, true, true
	m.Provides.Resources[0].Accesses = []extension.ResourceAccess{{Name: "connect", Kind: "branch"}}
	m.Provides.Probes = []protocol.ProbeInfo{{Name: "accounts", Summary: "the signed-in accounts"}}
	m.Provides.SignIns = []protocol.SignInDecl{{Name: "account", Summary: "an account to chat as"}}
	for _, p := range protocol.KnownPermissions {
		m.Permissions = append(m.Permissions, p.Name)
	}
	m.Provides.WorkKinds = append(m.Provides.WorkKinds, protocol.WorkKindDecl{Kind: "chat.job", Standing: true, Trigger: true})
	m.Provides.Executors[0].Name, m.Provides.Resources[0].Type = "chat-runner", "chat-ws"
	m.Provides.Executors[0].Capabilities.Sandbox, m.Provides.Executors[0].Capabilities.Container = true, true
	m.Provides.Executors[0].Controls.ContainerAttach, m.Provides.Executors[0].Controls.Live, m.Provides.Executors[0].Controls.InteractiveLaunch, m.Provides.Executors[0].Controls.Sweep, m.Provides.Executors[0].Controls.Continuity, m.Provides.Executors[0].Controls.TakenIn, m.Provides.Executors[0].Controls.Account = true, true, true, true, true, true, true
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	enabled := m.Enabled()
	for _, method := range protocol.Methods {
		if !slices.Contains(enabled, method.Name) {
			t.Errorf("%s is unreachable (provides %q)", method.Name, method.Provides)
		}
	}
}

// A package can't declare a secret scheme the host resolves itself, even
// when its name would let it.
func TestBuiltinSecretSchemesAreReserved(t *testing.T) {
	for _, scheme := range protocol.BuiltinSecretSchemes {
		m := protocol.Manifest{Protocol: []int{1}, Name: scheme, Version: "1", Command: []string{"./x"}, Provides: protocol.Provides{SecretSchemes: []protocol.SecretSchemeDecl{{Scheme: scheme}}}}
		if err := m.Validate(); err == nil || !strings.Contains(err.Error(), "resolves itself") {
			t.Errorf("%s: %v", scheme, err)
		}
		m.Provides.SecretSchemes[0].Scheme = scheme + "-x"
		if err := m.Validate(); err != nil {
			t.Errorf("%s-x: %v", scheme, err)
		}
	}
}

func TestManifestRejections(t *testing.T) {
	base, err := os.ReadFile(filepath.Join("testdata", "ingress-support.json"))
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string][2]string{
		"candidate edits, no candidate": {`"webhooks": true,`, `"webhooks": true, "candidate_edits": true,`},
		"secret actions, no actions":    {`"webhooks": true,`, `"webhooks": true, "secret_actions": true,`},
		"ingress scope unknown":         {`"type": "chat", "ingress": true`, `"type": "chat", "ingress": true, "ingress_scope": "everywhere"`},
		"ingress scope, no ingress":     {`"type": "chat", "ingress": true`, `"type": "chat", "ingress": true}, {"type": "chat-notes", "ingress_scope": "in_effect"`},
		"unknown toolbelt":              {`"setup":`, `"executors": [{"name": "chat-agent", "capabilities": {"toolbelt": "http"}}], "setup":`},
		"unsupported protocol":          {`"protocol": [1]`, `"protocol": [2]`},
		"reserved name":                 {`"name": "chat"`, `"name": "core"`},
		"operator name":                 {`"name": "chat"`, `"name": "operator"`},
		"foreign family":                {`"chat.message.edited"`, `"other.message.edited"`},
		"family without loss":           {`"re_derivable": false, "loss": "Deletions arrive only by push; a deletion missed while push is down is never observed."`, `"re_derivable": false`},
		"foreign operation":             {`"chat.reply"`, `"slack.reply"`},
		"operation kind":                {`{"name": "chat.reply", "kind": "handler"}`, `{"name": "chat.reply", "kind": "effect"}`},
		"duplicate operation":           {`{"name": "chat.reply", "kind": "handler"}`, `{"name": "chat.thread", "kind": "handler"}`},
		"launch names, no launch":       {`"setup":`, `"executors": [{"name": "chat-agent", "capabilities": {"toolbelt": "cli"}, "launch_names": ["talk"]}], "setup":`},
		"launch name, an executor's":    {`"setup":`, `"executors": [{"name": "chat-agent", "capabilities": {"toolbelt": "cli"}, "controls": {"interactive_launch": true}, "launch_names": ["chat-run"]}, {"name": "chat-run", "capabilities": {"toolbelt": "none"}}], "setup":`},
		"launch name not a name":        {`"setup":`, `"executors": [{"name": "chat-agent", "capabilities": {"toolbelt": "cli"}, "controls": {"interactive_launch": true}, "launch_names": ["Talk Now"]}], "setup":`},
		"foreign executor":              {`"setup":`, `"executors": [{"name": "shell", "capabilities": {"toolbelt": "cli"}}], "setup":`},
		"command escape":                {`"./chat-extension"`, `"../chat-extension"`},
		"host command, another name":    {`["./chat-extension"]`, `["open-conduit", "extension-run", "slack"]`},
		"host command, extra args":      {`["./chat-extension"]`, `["open-conduit", "extension-run", "chat", "--debug"]`},
		"playbooks escape":              {`"playbooks": "playbooks"`, `"playbooks": "/etc"`},
		"task interval":                 {`"interval_seconds": 5`, `"interval_seconds": 0`},
		"resource mode":                 {`"setup":`, `"resources": [{"type": "chat-ws", "modes": ["pooled"]}], "setup":`},
		"external store":                {`"setup":`, `"external_stores": [{"connection": "chat-index", "description": "search index"}], "setup":`},
		"commit on handler":             {`{"name": "chat.reply", "kind": "handler"}`, `{"name": "chat.reply", "kind": "handler", "commit": true}`},
		"guidance too long":             {`{"name": "chat.reply", "kind": "handler"}`, `{"name": "chat.reply", "kind": "handler", "guidance": "` + strings.Repeat("x", extension.MaxGuidance+1) + `"}`},
		"serves bad name":               {`{"name": "chat.reply", "kind": "handler"}`, `{"name": "chat.reply", "kind": "handler", "serves": "Git Credential"}`},
		"target kind":                   {`"webhooks": true,`, `"webhooks": true, "targets": ["Job"],`},
		"target twice":                  {`"webhooks": true,`, `"webhooks": true, "targets": ["job", "job"],`},
		"serves on wait":                {`{"name": "chat.reply", "kind": "handler"}`, `{"name": "chat.reply", "kind": "wait", "serves": "git.credential"}`},
		"read-only, serving nothing":    {`{"name": "chat.reply", "kind": "handler"}`, `{"name": "chat.reply", "kind": "handler", "read_only": true}`},
		"secret output on emit":         {`{"name": "chat.reply", "kind": "handler"}`, `{"name": "chat.reply", "kind": "emit", "secret_output": ["token"]}`},
		"secret output field twice":     {`{"name": "chat.reply", "kind": "handler"}`, `{"name": "chat.reply", "kind": "handler", "secret_output": ["token", "token"]}`},
		"answers an event twice":        {`{"name": "chat.reply", "kind": "handler"}`, `{"name": "chat.reply", "kind": "handler", "answers": ["chat.message", "chat.message"]}`},
		"secret output empty field":     {`{"name": "chat.reply", "kind": "handler"}`, `{"name": "chat.reply", "kind": "handler", "secret_output": [""]}`},
		"input not an object":           {`{"name": "chat.reply", "kind": "handler"}`, `{"name": "chat.reply", "kind": "handler", "input": ["city"]}`},
		"filter without wait":           {`"webhooks": true,`, `"webhooks": true, "dependency_filter": true,`},
		"webhook limit over bound":      {`"webhooks": true,`, `"webhooks": true, "webhook_max_bytes": ` + strconv.Itoa(protocol.MaxWebhookBodyBytes+1) + `,`},
		"webhook limit negative":        {`"webhooks": true,`, `"webhooks": true, "webhook_max_bytes": -1,`},
		"webhook limit, no webhooks":    {`"webhooks": true,`, `"webhook_max_bytes": 1024,`},
		"addresses, no webhooks":        {`"webhooks": true,`, `"addresses": true,`},
		"choices of no field":           {`"ingress": true}`, `"ingress": true, "choices": ["a field"]}`},
		"choices listed twice":          {`"ingress": true}`, `"ingress": true, "choices": ["team", "team"]}`},
		"kinds without routes":          {`"routes": [{"handler": "chat", "config": true}],`, ``},
		"duplicate permission":          {`"name": "chat"`, `"name": "chat", "permissions": ["probes", "probes"]`},
		"setting type":                  {`"ingress": true}`, `"ingress": true, "settings": [{"field": "team", "type": "object"}]}`},
		"entry sandbox mode":            {`"ingress": true}`, `"ingress": true, "sandbox": "always"}`},
		"setting default":               {`"ingress": true}`, `"ingress": true, "settings": [{"field": "team", "type": "boolean", "default": "yes"}]}`},
		"duplicate setting":             {`"ingress": true}`, `"ingress": true, "settings": [{"field": "team", "type": "string"}, {"field": "team", "type": "string"}]}`},
		"describe fields":               {`"ingress": true}`, `"ingress": true, "describe": {"list": "", "name": "name"}}`},
		"page without actions":          {`"setup":`, `"pages": [{"id": "chat", "title": "Chat", "entry": "chat", "work_kind": "chat.conversation", "start": "start"}], "setup":`},
		"foreign page":                  {`"setup":`, `"actions": true, "pages": [{"id": "talk", "title": "Chat", "entry": "chat", "work_kind": "chat.conversation", "start": "start"}], "setup":`},
		"page undeclared kind":          {`"setup":`, `"actions": true, "pages": [{"id": "chat", "title": "Chat", "entry": "chat", "work_kind": "chat.other", "start": "start"}], "setup":`},
		"foreign secret scheme":         {`"setup":`, `"secret_schemes": [{"scheme": "vault"}], "setup":`},
		"page without start":            {`"setup":`, `"actions": true, "pages": [{"id": "chat", "title": "Chat", "entry": "chat", "work_kind": "chat.conversation", "start": ""}], "setup":`},
	}
	for name, c := range cases {
		mutated := strings.Replace(string(base), c[0], c[1], 1)
		if mutated == string(base) {
			t.Fatalf("%s: mutation did not apply", name)
		}
		if _, err := protocol.ParseManifest([]byte(mutated)); !errors.Is(err, protocol.ErrManifest) {
			t.Errorf("%s: accepted (%v)", name, err)
		}
	}
	// The secret output cases' positive control: a handler and a wait name
	// their secret fields.
	for _, kind := range []string{"handler", "wait"} {
		secret := strings.Replace(string(base), `{"name": "chat.reply", "kind": "handler"}`, `{"name": "chat.reply", "kind": "`+kind+`", "secret_output": ["token"]}`, 1)
		m, err := protocol.ParseManifest([]byte(secret))
		if err != nil {
			t.Fatalf("a %s's secret output was refused: %v", kind, err)
		}
		if i := slices.IndexFunc(m.Provides.Operations, func(o protocol.OperationDecl) bool { return o.Name == "chat.reply" }); i < 0 || !slices.Equal(m.Provides.Operations[i].SecretOutput, []string{"token"}) {
			t.Fatalf("a %s's secret output was lost: %+v", kind, m.Provides.Operations)
		}
	}
	// The launch-name cases' positive control: an executor with the
	// interactive_launch control may take another name.
	launch := strings.Replace(string(base), `"setup":`, `"executors": [{"name": "chat-agent", "capabilities": {"toolbelt": "cli"}, "controls": {"interactive_launch": true}, "launch_names": ["talk"]}], "setup":`, 1)
	if m, err := protocol.ParseManifest([]byte(launch)); err != nil || !slices.Equal(m.Provides.Executors[0].LaunchNames, []string{"talk"}) {
		t.Fatalf("a launch name was refused: %v", err)
	}
}

// A field this module does not know is refused as needing a newer Open
// Conduit, not as a broken package: additive surfaces arrive in a release
// without a protocol version bump. That includes any attempt to negotiate
// storage (KV is mandatory and implicit) or to claim semantic suitability
// (executors declare only mechanical labels).
func TestManifestUnknownFieldNeedsNewerHost(t *testing.T) {
	base, err := os.ReadFile(filepath.Join("testdata", "ingress-support.json"))
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string][2]string{
		"provides field":     {`"webhooks": true,`, `"webhooks": true, "gadgets": [{"name": "chat-gadget"}],`},
		"top-level field":    {`"name": "chat"`, `"name": "chat", "requires": "2.0"`},
		"storage capability": {`"webhooks": true,`, `"webhooks": true, "storage": {"kv": true},`},
		"semantic label":     {`"setup":`, `"executors": [{"name": "chat-agent", "capabilities": {"toolbelt": "mcp", "coding": true}}], "setup":`},
		"unknown permission": {`"name": "chat"`, `"name": "chat", "permissions": ["config.write"]`},
	} {
		mutated := strings.Replace(string(base), c[0], c[1], 1)
		if mutated == string(base) {
			t.Fatalf("%s: mutation did not apply", name)
		}
		_, err := protocol.ParseManifest([]byte(mutated))
		if !errors.Is(err, protocol.ErrNewerManifest) || errors.Is(err, protocol.ErrManifest) {
			t.Errorf("%s: %v", name, err)
		} else if !strings.Contains(err.Error(), "newer Open Conduit") {
			t.Errorf("%s: %q does not say a newer Open Conduit is needed", name, err)
		}
	}
}

func TestNamespacesAndNegotiation(t *testing.T) {
	for ns, want := range map[string]bool{"chat": true, "chat.tools": true, "chat.": false, "chatter": false, "other.chat": false} {
		if protocol.Namespace("chat", ns) != want {
			t.Errorf("KV namespace %q", ns)
		}
	}
	for ns, want := range map[string]bool{"chat": true, "chat/ops": true, "chat/": false, "chatter/x": false} {
		if protocol.SourceNamespace("chat", ns) != want {
			t.Errorf("source namespace %q", ns)
		}
	}
	if v, err := protocol.Negotiate([]int{1, 2}, protocol.Versions); err != nil || v != 1 {
		t.Fatalf("negotiate %d %v", v, err)
	}
	if _, err := protocol.Negotiate([]int{2}, protocol.Versions); !errors.Is(err, protocol.ErrIncompatible) {
		t.Fatalf("mismatch %v", err)
	}
}

// access needs operations to hold a binding to it, and reaches one as the
// authority of its call.
func TestAccessDecl(t *testing.T) {
	base, err := os.ReadFile(filepath.Join("testdata", "ingress-support.json"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := protocol.ParseManifest(base)
	if err != nil {
		t.Fatal(err)
	}
	m.Provides.Access = &protocol.AccessDecl{Fields: []protocol.FieldDecl{{Name: "rooms"}}}
	if err := m.Validate(); err != nil {
		t.Fatalf("with operations: %v", err)
	}
	m.Provides.Operations = nil
	if err := m.Validate(); !errors.Is(err, protocol.ErrManifest) || !strings.Contains(err.Error(), "access needs operations") {
		t.Fatalf("with no operations: %v", err)
	}
	a := extension.Authority{ScopeID: "s", Access: json.RawMessage(`{"rooms":["a"]}`)}
	raw, _ := json.Marshal(protocol.FromAuthority(a))
	var wire protocol.Authority
	if err := json.Unmarshal(raw, &wire); err != nil || string(wire.Extension().Access) != string(a.Access) {
		t.Fatalf("%s %v", raw, err)
	}
}

// entry_gated needs operations to gate and an extension type whose entries
// gate them; a handler's binding check crosses as validate with its binding.
func TestEntryGatedAndBindingCheck(t *testing.T) {
	base, err := os.ReadFile(filepath.Join("testdata", "ingress-support.json"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := protocol.ParseManifest(base)
	if err != nil {
		t.Fatal(err)
	}
	m.Provides.EntryGated = true
	if err := m.Validate(); err != nil {
		t.Fatalf("gated with operations and entries: %v", err)
	}
	m.Provides.Operations = nil
	if err := m.Validate(); !errors.Is(err, protocol.ErrManifest) {
		t.Fatalf("gated with no operations accepted: %v", err)
	}
	b := extension.RouteBinding{Executor: "claude-code", Capabilities: domain.Capabilities{Toolbelt: "mcp", NoProcess: true}, Operations: []string{"wait"}, Config: json.RawMessage(`{"builtin_tools":[]}`),
		Grants: []domain.BindingGrant{{Name: "shell", Label: "Shell", Operations: []string{"x.y"}, Config: json.RawMessage(`{"a":1}`)}}}
	raw, _ := json.Marshal(protocol.ValidateParams{Kind: protocol.ValidateBinding, Type: "h", Binding: protocol.WireBinding(b)})
	var p protocol.ValidateParams
	if err := json.Unmarshal(raw, &p); err != nil || p.Binding == nil {
		t.Fatalf("%s %v", raw, err)
	}
	if got := p.Binding.Contract(); !reflect.DeepEqual(got, b) {
		t.Fatalf("binding round trip: %+v want %+v", got, b)
	}
	if !strings.Contains(string(raw), `"grants":[{"name":"shell","label":"Shell"`) || !strings.Contains(string(raw), `"capabilities":{"toolbelt":"mcp","no_process":true}`) {
		t.Fatalf("wire form: %s", raw)
	}
	// A host that sends no capabilities declares nothing.
	var old protocol.RouteBinding
	if err := json.Unmarshal([]byte(`{"executor":"x"}`), &old); err != nil || old.Contract().Capabilities != (domain.Capabilities{}) {
		t.Fatalf("no capabilities: %+v %v", old.Contract(), err)
	}
}

// A route decision's Work context and grants, and a binding's grants,
// survive the wire, so a package's route sets them as an in-process one
// does (the setup package's session model and grants, #243).
func TestRouteDecisionAndBindingGrantsRoundTrip(t *testing.T) {
	d := extension.RouteDecision{Match: true, Kind: "acme.session", Context: domain.Payload{Schema: "acme.context.v1", Data: json.RawMessage(`{"model":"opus"}`)}, Grants: []string{"shell"}}
	raw, err := json.Marshal(protocol.FromRouteDecision(d))
	if err != nil {
		t.Fatal(err)
	}
	var wire protocol.RouteDecision
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	got := wire.Extension()
	if got.Context.Schema != d.Context.Schema || string(got.Context.Data) != string(d.Context.Data) || !slices.Equal(got.Grants, d.Grants) {
		t.Fatalf("decision: %+v", got)
	}
	if renew := protocol.FromRouteDecision(extension.RouteDecision{Match: true, Renew: true}); !renew.Renew || !renew.Extension().Renew {
		t.Fatalf("renew was lost on the wire: %+v", renew)
	}
	if wake := protocol.FromRouteDecision(extension.RouteDecision{Match: true, Wake: true}); !wake.Wake || !wake.Extension().Wake {
		t.Fatalf("wake was lost on the wire: %+v", wake)
	}
	if last := protocol.FromRouteDecision(extension.RouteDecision{Match: true, Finishing: true}); !last.Finishing || !last.Extension().Finishing {
		t.Fatalf("finishing was lost on the wire: %+v", last)
	}
	if about := protocol.FromRouteDecision(extension.RouteDecision{Match: true, Topic: "point/1", Settles: []string{"point/2"}}).Extension(); about.Topic != "point/1" || !slices.Equal(about.Settles, []string{"point/2"}) {
		t.Fatalf("a topic or what is settled was lost on the wire: %+v", about)
	}
	if bare := protocol.FromRouteDecision(extension.RouteDecision{Match: true}); bare.Context != nil || bare.Grants != nil {
		t.Fatalf("an empty context or grants went on the wire: %+v", bare)
	}
	s := domain.Scope{ID: "s", Bindings: []domain.Binding{{Name: "agent", Executor: "claude-code", Grants: []domain.BindingGrant{{Name: "shell", Label: "Shell", Operations: []string{"x.y"}, Config: json.RawMessage(`{"builtin_tools":["Bash"]}`)}}}}}
	raw, err = json.Marshal(protocol.FromScope(s))
	if err != nil {
		t.Fatal(err)
	}
	var ws protocol.Scope
	if err := json.Unmarshal(raw, &ws); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ws.Domain().Bindings[0].Grants, s.Bindings[0].Grants) {
		t.Fatalf("grants: %+v", ws.Domain().Bindings[0].Grants)
	}
}

// entry_named goes by the name of one of the extension's entries, so it
// needs an extension type to have entries at all.
func TestEntryNamedNeedsAnExtensionType(t *testing.T) {
	m := protocol.Manifest{Protocol: protocol.Versions, Name: "asker", Version: "1.0.0", Command: []string{"./asker"}, Provides: protocol.Provides{Actions: true, EntryNamed: true}}
	raw, _ := json.Marshal(m)
	if _, err := protocol.ParseManifest(raw); !errors.Is(err, protocol.ErrManifest) {
		t.Fatalf("entry_named without an extension type: %v", err)
	}
	m.Provides.Extensions = []protocol.ExtensionDecl{{Type: "asker"}}
	raw, _ = json.Marshal(m)
	if _, err := protocol.ParseManifest(raw); err != nil {
		t.Fatalf("entry_named with one: %v", err)
	}
}

// A package may declare a webhook body limit up to the host's bound; the
// rejections above refuse one over it.
func TestManifestWebhookLimit(t *testing.T) {
	base, err := os.ReadFile(filepath.Join("testdata", "ingress-support.json"))
	if err != nil {
		t.Fatal(err)
	}
	at := strings.Replace(string(base), `"webhooks": true,`, `"webhooks": true, "webhook_max_bytes": `+strconv.Itoa(protocol.MaxWebhookBodyBytes)+`,`, 1)
	m, err := protocol.ParseManifest([]byte(at))
	if err != nil {
		t.Fatalf("a limit at the bound: %v", err)
	}
	if m.Provides.WebhookMaxBytes != protocol.MaxWebhookBodyBytes {
		t.Fatalf("limit %d", m.Provides.WebhookMaxBytes)
	}
	// The bound fits one framed message once base64 encoded.
	if enc := int64(protocol.MaxWebhookBodyBytes+2) / 3 * 4; enc >= protocol.MaxMessageBytes {
		t.Fatalf("an encoded body of %d bytes does not fit a %d-byte message", enc, protocol.MaxMessageBytes)
	}
}

// An operation's inline file fits its input once base64 encoded, with room
// for the rest of the input, and the input fits one message with room for
// the envelope.
func TestOperationInputBounds(t *testing.T) {
	enc := (protocol.MaxOperationFileBytes + 2) / 3 * 4
	if enc+(256<<10) > protocol.MaxOperationInputBytes {
		t.Fatalf("a %d-byte file is %d bytes of base64, without room in a %d-byte input", protocol.MaxOperationFileBytes, enc, protocol.MaxOperationInputBytes)
	}
	if protocol.MaxOperationInputBytes+(1<<20) > protocol.MaxMessageBytes {
		t.Fatalf("a %d-byte input leaves no room for the envelope in a %d-byte message", protocol.MaxOperationInputBytes, protocol.MaxMessageBytes)
	}
	// The operation.call a full input becomes fits one framed message. Base64 is
	// sent a byte to a byte, so all but the first of the file's is added to the
	// size rather than encoded (see sentSize).
	const file = protocol.MaxOperationInputBytes - (64 << 10)
	input, _ := json.Marshal(map[string]any{"data": map[string]string{"name": "results.tar.gz", "content_base64": "A"}})
	params := protocol.OperationParams{Operation: "github.attachment.upload", Authority: protocol.FromAuthority(extension.Authority{ScopeID: "scope", WorkID: domain.ID("work/" + strings.Repeat("w", 64)), ExecutionID: domain.ID("execution/" + strings.Repeat("x", 64)), Operations: []string{"github.attachment.upload", "github.issue.comment"}}), Input: protocol.Payload{Data: input}, RequestID: strings.Repeat("r", 128)}
	msg, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "operation.call", "params": params})
	if size := len(msg) + file - 1; err != nil || size >= protocol.MaxMessageBytes {
		t.Fatalf("an operation.call of a full input is %d bytes, not under the %d-byte message: %v", size, protocol.MaxMessageBytes, err)
	}
}

// An idle result hands the waiting back with no time asked for; naming a time
// as well contradicts it, and an empty wake still names nothing.
func TestTaskRunResultIdle(t *testing.T) {
	at := time.Unix(1, 0)
	for _, tc := range []struct {
		name   string
		r      protocol.TaskRunResult
		sleeps bool
		ok     bool
	}{
		{"empty", protocol.TaskRunResult{}, false, true},
		{"idle", protocol.TaskRunResult{Idle: true}, true, true},
		{"idle with a wake", protocol.TaskRunResult{Idle: true, Wake: &protocol.TaskWake{Work: true}}, true, true},
		{"idle with a time", protocol.TaskRunResult{Idle: true, NextRunAt: &at}, true, false},
		{"a wake naming nothing", protocol.TaskRunResult{Wake: &protocol.TaskWake{}}, true, false},
	} {
		if got := tc.r.Sleeps(); got != tc.sleeps {
			t.Errorf("%s: sleeps %t, want %t", tc.name, got, tc.sleeps)
		}
		if err := tc.r.Validate(); (err == nil) != tc.ok {
			t.Errorf("%s: validate %v, want ok %t", tc.name, err, tc.ok)
		}
	}
}
