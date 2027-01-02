package github

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
)

// Extension is the GitHub extension on the in-process contract: its config
// types, entries, ingress, webhooks, projection, tools, actions,
// annotations and doctor checks (host.go). It resolves the credentials it
// uses through the host's scoped resolver (inproc.Host.Secrets), for the
// entry's connection and for each `github` connection a binding in the
// scope names. NewExtension with a view reports a host's registrations
// instead of its own, for tests of the checks.
type Extension struct {
	view ViewFunc

	mu      sync.Mutex
	host    inproc.Host
	started bool
	entries []protocol.ConfigEntry
	// bound are the connections each scope's bindings name, entry or not
	// (protocol.ConfigureParams.BindingConnections).
	bound []protocol.ScopeConnections
	// disabled are the entries of disabled scopes, and configured is that a
	// generation's configure has said which there are (forgetNames).
	disabled   []protocol.ConfigEntry
	configured bool
	clients    *Writers

	// own is the entries the extension registers itself (New); nil when
	// view reports a host's (tests).
	own   *registry
	tools *Tools
}

// ViewFunc reports the host's GitHub registrations for the doctor checks.
type ViewFunc func(context.Context) View

// View is the host's GitHub registrations: the registered entries, and the
// failure code of each entry that could not be registered, by namespace.
type View struct {
	Entries []ViewEntry
	Failed  map[string]string
	// Unfinished are the repositories only a binding grants where a post
	// can't be finished for now.
	Unfinished []ViewUnfinished
}

// ViewUnfinished is a repository only a binding grants where an agent's post
// can't be finished: the last pass over it failed (Projection and
// ProjectionCause, as an entry's), or Lapsed, no binding in the scope may act
// as its connection any more.
type ViewUnfinished struct {
	Name                        string
	Lapsed                      bool
	Projection, ProjectionCause string
}

// ViewEntry is one registered entry as the doctor reports it.
type ViewEntry struct {
	// Name is the entry's ingress registration name.
	Name       string
	Scope      domain.ID
	Connection string
	Settings   Settings
	// Client is the client the entry reads and writes with, built when it
	// was registered. Doctor verifies through it, so it reports what the
	// daemon does rather than what the config says; nil verifies a client
	// built from the current config.
	Client *Client
	// PausedUntil is set while the entry's client is rate limited.
	PausedUntil time.Time
	// Scan is the entry's last reconcile, when the ingress reports one.
	Scan *Scan
	// Projection is the code of the entry's last failing projection pass,
	// and ProjectionCause why, when that is store_failed (inproc.HostAnswer).
	Projection, ProjectionCause string
	// Stale is that the entry takes the current config only at a restart.
	Stale bool
}

// Scan is an entry's reconcile state.
type Scan struct {
	LastError    string
	Failures     uint32
	LastComplete time.Time
}

// NewExtension returns the extension, unstarted. A nil view reports no
// entries (offline validation needs only the types).
func NewExtension(view ViewFunc) *Extension {
	x := &Extension{view: view}
	x.clients = NewWriters(x.connection, x.now)
	return x
}

var (
	_ inproc.Typed      = (*Extension)(nil)
	_ inproc.Starter    = (*Extension)(nil)
	_ inproc.Configurer = (*Extension)(nil)
	_ inproc.Checker    = (*Extension)(nil)
)

func (*Extension) Name() string { return Type }

// SetupFlow is `open-conduit init github` (inproc.SetupFlower).
func (*Extension) SetupFlow() extension.Setup { return Setup{} }

// Types are the `github` connection and ingress entry types.
func (*Extension) Types() []inproc.ConfigType {
	return []inproc.ConfigType{
		{Kind: protocol.ValidateConnection, Type: Type, Validate: func(raw json.RawMessage, _ []string) error { return ValidateConnection(raw) }, Fields: connectionFields()},
		{Kind: protocol.ValidateExtension, Type: Type, Connection: Type, Ingress: true, Validate: ValidateExtension, Sources: entrySources, Settings: ExtensionSettings, Fields: entryFields()},
		{Kind: protocol.ValidateRoute, Type: Type, Validate: func(raw json.RawMessage, _ []string) error { return ValidateRoute(raw) }, Fields: routeFields()},
		{Kind: protocol.ValidateAccess, Type: Type, Validate: func(raw json.RawMessage, _ []string) error { _, err := ParseAccess(raw); return err }, Fields: accessFields()},
	}
}

func (x *Extension) Start(_ context.Context, h inproc.Host) error {
	x.mu.Lock()
	x.host, x.started = h, true
	x.mu.Unlock()
	return x.startTools(h)
}

// Configure keeps the generation's entries, with the connection each names
// and those its scope's bindings name.
func (x *Extension) Configure(ctx context.Context, p protocol.ConfigureParams) {
	x.mu.Lock()
	x.entries, x.bound, x.disabled, x.configured = p.Entries, p.BindingConnections, p.Disabled, p.Generation != ""
	x.mu.Unlock()
	if x.own != nil {
		x.register(ctx, p)
		// Here as well as in the task, which could miss a login taken out by
		// one apply and put back by the next.
		if err := x.forgetNames(ctx); err != nil {
			if h := x.svc(); h.Log != nil {
				h.Log.Warn("github logins the config no longer names not forgotten; it is tried again", "error", err.Error())
			}
		}
		x.wakeTask("named_logins")
		// What the hooks task knows is this process's: it checks them afresh.
		x.wakeTask("webhooks")
	}
}

func (x *Extension) now() time.Time {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.host.Now != nil {
		return x.host.Now()
	}
	return time.Now()
}

// connection resolves a connection the extension may act as in scope (an
// entry's own, or one a binding there names, entry or not) from what
// configure sent, with its secrets through the host's scoped resolver.
func (x *Extension) connection(scope domain.ID, id string) (json.RawMessage, SecretFunc, bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if !x.started || x.host.Secrets == nil {
		return nil, nil, false
	}
	resolve := x.host.Secrets
	var conns []protocol.ConnectionEntry
	for _, e := range x.entries {
		if e.ScopeID != string(scope) {
			continue
		}
		conns = append(conns, e.BindingConnections...)
		if e.Connection != nil {
			conns = append(conns, *e.Connection)
		}
	}
	for _, sc := range x.bound {
		if sc.ScopeID == string(scope) {
			conns = append(conns, sc.Connections...)
		}
	}
	for _, c := range conns {
		if c.ID == id && c.Type == Type {
			return c.Config, func(ctx context.Context, name string) (string, error) {
				v, err := resolve(ctx, scope, id, []string{name})
				if err != nil {
					return "", ErrCredential
				}
				return v[name], nil
			}, true
		}
	}
	return nil, nil, false
}

// bindingConnections are the `github` connections the bindings in an
// entry's scope name.
func (x *Extension) bindingConnections(scope domain.ID) []string {
	x.mu.Lock()
	defer x.mu.Unlock()
	seen := map[string]bool{}
	var out []string
	for _, e := range x.entries {
		if e.ScopeID != string(scope) {
			continue
		}
		for _, c := range e.BindingConnections {
			if c.Type == Type && !seen[c.ID] {
				seen[c.ID] = true
				out = append(out, c.ID)
			}
		}
	}
	sort.Strings(out)
	return out
}

func (x *Extension) dryRun() bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.host.DryRun
}

func (x *Extension) registrations(ctx context.Context) View {
	if x.own != nil {
		return x.ownView()
	}
	if x.view == nil {
		return View{}
	}
	return x.view(ctx)
}

// Checks are `github` (registration, rate-limit, reconcile and projection
// state per entry, with no service calls), `github_allowance` (what is used of
// GitHub's hourly allowances, with none either), the configuration checks
// `github_capability`, `git_bot` and `github_access` (doctor.go, offline
// too), `github_config`, which config check runs as well, and, under
// check_secrets, `github_auth` (each entry's credentials and those of the
// connections its scope's bindings name, by reading its repository).
func (x *Extension) Checks() []inproc.Check {
	return []inproc.Check{{Run: x.check}, {Run: x.allowanceCheck}, {Offline: true, Run: capabilityCheck}, {Offline: true, Run: gitBotCheck}, {Offline: true, Run: accessCheck}, configCheck(), {Deep: true, Run: x.authCheck}}
}

func rank(status string) int {
	switch status {
	case inproc.CheckFail:
		return 3
	case inproc.CheckWarn:
		return 2
	case inproc.CheckInfo:
		return 1
	}
	return 0
}

func (x *Extension) check(ctx context.Context, _ protocol.CheckConfig) inproc.CheckResult {
	check := inproc.CheckResult{Name: "github", Status: inproc.CheckOK, Code: "ok"}
	raise := func(status, code string) {
		if rank(status) > rank(check.Status) {
			check.Status, check.Code = status, code
		}
	}
	v := x.registrations(ctx)
	if len(v.Entries) == 0 && len(v.Failed) == 0 && len(v.Unfinished) == 0 {
		check.Status, check.Code, check.Detail = inproc.CheckInfo, "not_configured", "no GitHub entries are configured"
		return check
	}
	for ns, code := range v.Failed {
		raise(inproc.CheckFail, code)
		check.Items = append(check.Items, ns+": not registered ("+code+")")
	}
	now, dry := x.now(), x.dryRun()
	hooks := map[string]string{}
	if x.own != nil {
		hooks = x.hookItems(raise)
	}
	for _, e := range v.Entries {
		var notes []string
		if e.Stale {
			raise(inproc.CheckWarn, inproc.CodeRestartRequired)
			notes = append(notes, inproc.RestartRequired(e.Name))
		}
		if !e.PausedUntil.IsZero() {
			raise(inproc.CheckWarn, "rate_limited")
			notes = append(notes, "rate limited until "+e.PausedUntil.UTC().Format(time.RFC3339))
		}
		if s := e.Scan; s != nil {
			switch {
			case s.LastError != "":
				raise(inproc.CheckWarn, "reconcile_failing")
				notes = append(notes, fmt.Sprintf("reconcile failing (%s, %d failures)", s.LastError, s.Failures))
			case s.LastComplete.IsZero():
				notes = append(notes, "first reconcile pending")
			default:
				notes = append(notes, "reconciled "+now.Sub(s.LastComplete).Truncate(time.Second).String()+" ago")
			}
		}
		if e.Projection != "" {
			raise(inproc.CheckWarn, "projection_failing")
			notes = append(notes, projectionNote(e.Projection, e.ProjectionCause))
		}
		moved, err := x.movedNames(ctx, e)
		if len(moved) > 0 {
			raise(inproc.CheckWarn, "login_moved")
			notes = append(notes, moved...)
		}
		if err != nil {
			raise(inproc.CheckWarn, storeFailed)
			notes = append(notes, "the accounts its logins name can't be read ("+cmp.Or(inproc.HostAnswer(err), inproc.InLog)+")")
			if h := x.svc(); h.Log != nil {
				h.Log.Warn("github named accounts not read", "name", e.Name, "error", err.Error())
			}
		}
		if item, ok := hooks[e.Settings.Namespace]; ok {
			notes = append(notes, item)
		}
		if dry || e.Settings.Projection.DryRun {
			notes = append(notes, "dry run (no GitHub writes)")
		}
		check.Items = append(check.Items, e.Settings.Namespace+": "+strings.Join(notes, "; "))
	}
	for _, u := range v.Unfinished {
		note := "a post is unfinished, and no binding in the scope may act as the connection any more"
		if !u.Lapsed {
			raise(inproc.CheckWarn, "projection_failing")
			note = projectionNote(u.Projection, u.ProjectionCause)
		}
		check.Items = append(check.Items, u.Name+": "+note)
	}
	check.Items = append(check.Items, x.unmatchedItems()...)
	sort.Strings(check.Items)
	return check
}

// projectionNote says how a projection pass failed. This process's own log
// isn't always within the operator's reach, so it says why too.
func projectionNote(code, cause string) string {
	if cause != "" {
		return "projection " + code + " (" + cause + ")"
	}
	return "projection " + code
}

// CallCode is a safe diagnostic code for a failed GitHub call.
func CallCode(err error) string {
	var limit *RateLimitError
	switch {
	case errors.Is(err, ErrCredential):
		return "credential_unavailable"
	case errors.As(err, &limit):
		return "rate_limited"
	case IsStatus(err, http.StatusNotFound), IsStatus(err, http.StatusForbidden):
		return "hook_permission_denied"
	case IsStatus(err, http.StatusUnauthorized):
		return "credential_rejected"
	}
	return "hook_update_failed"
}

// verifyCode is CallCode as the connection test reports it.
func verifyCode(err error) string {
	switch code := CallCode(err); code {
	case "hook_permission_denied":
		return "repo_unreachable"
	case "hook_update_failed":
		return "verify_failed"
	default:
		return code
	}
}

// verifyFailure is a failed connection test's code with what to do about it.
// It never says which reference the credential came from, so the gh login,
// which init github sets up by default, is named as one possibility.
func verifyFailure(code string) string {
	switch code {
	case "credential_unavailable":
		return code + ": the connection's credential doesn't resolve; if it is the gh login, run gh auth login as the daemon's user"
	case "credential_rejected":
		return code + ": GitHub refused the credential; replace it, or run gh auth login again if it is the gh login"
	case "repo_unreachable":
		return code + ": GitHub shows this credential no such repository; check the name, and that the credential's account or App has access to it"
	}
	return code
}

// authCheck resolves each entry's credentials privately and reads its
// repository: the connection test. It reports codes and permissions, never
// a reference or a token.
func (x *Extension) authCheck(ctx context.Context, cfg protocol.CheckConfig) inproc.CheckResult {
	check := inproc.CheckResult{Name: "github_auth", Status: inproc.CheckOK, Code: "verified"}
	raise := func(status, code string) {
		if rank(status) > rank(check.Status) {
			check.Status, check.Code = status, code
		}
	}
	warn := func(code string) {
		if check.Status == inproc.CheckOK {
			check.Status, check.Code = inproc.CheckWarn, code
		}
	}
	v := x.registrations(ctx)
	listed := x.accessItems(ctx, cfg)
	if len(v.Entries) == 0 && len(listed) == 0 {
		check.Status, check.Code = inproc.CheckInfo, "not_configured"
		return check
	}
	for _, w := range listed {
		raise(w.status, w.code)
		check.Items = append(check.Items, w.item)
	}
	dry := x.dryRun()
	for _, e := range v.Entries {
		s := e.Settings
		item := s.Namespace + ": "
		configured, cerr := x.clients.Client(e.Scope, e.Connection, nil)
		client := e.Client
		if client == nil {
			if cerr != nil {
				raise(inproc.CheckFail, "credential_unavailable")
				check.Items = append(check.Items, item+verifyFailure("credential_unavailable"))
				continue
			}
			client = configured
		}
		if cerr == nil {
			if drift := driftNotes(client, configured); len(drift) > 0 {
				raise(inproc.CheckWarn, "restart_required")
				check.Items = append(check.Items, item+"restart_required: "+strings.Join(drift, "; ")+"; restart the daemon to apply the config")
			}
		}
		cx, cancel := context.WithTimeout(ctx, 20*time.Second)
		a, err := client.Verify(cx, s.TrackerRepo)
		cancel()
		if err != nil {
			code := verifyCode(err)
			raise(inproc.CheckFail, code)
			check.Items = append(check.Items, item+verifyFailure(code))
			continue
		}
		var notes []string
		live := !dry && !s.Projection.DryRun
		switch {
		case a.Known:
			notes = append(notes, fmt.Sprintf("pull=%t push=%t admin=%t", a.Pull, a.Push, a.Admin))
			if !a.Push && !a.Writer && live {
				warn("read_only")
				notes = append(notes, "labels, comments and PRs need write access")
			}
			if s.ManageWebhook && !a.Admin {
				warn("hook_admin_missing")
				notes = append(notes, "manage_webhook needs admin (hooks) permission")
			}
		case !a.App:
			notes = append(notes, "authenticated (the token's permissions are not reported)")
		}
		for _, n := range installationNotes(ctx, s, a, client, live) {
			if n.code != "" {
				warn(n.code)
			}
			notes = append(notes, n.note)
		}
		if a.Writer {
			notes = append(notes, "bot writer authenticated")
		}
		switch a.Checks {
		case "workflow_runs":
			notes = append(notes, "check runs refused (a fine-grained token cannot hold Checks): CI is read from Actions workflow runs and commit statuses")
		case "unreadable":
			warn("checks_unreadable")
			notes = append(notes, "neither check runs nor Actions workflow runs are readable: only commit statuses are seen and no-checks is never reported; grant Actions: read or use a GitHub App")
		}
		note, unreadable, unguarded := requiredChecksNote(ctx, client, s, a)
		if note != "" {
			if unreadable {
				warn("required_checks_unreadable")
			}
			notes = append(notes, note)
		}
		if unguarded != "" {
			warn("base_unprotected")
			notes = append(notes, unguarded+" has no branch protection or ruleset, so nothing on GitHub stops a run's credential (contents: write) pushing straight to it; protect it or add a ruleset that requires a pull request")
		}
		if writers := x.workflowWriters(cfg, e, client); len(writers) > 0 {
			cx, cancel := context.WithTimeout(ctx, 20*time.Second)
			if base := checkBase(cx, client, s, a); base != "" {
				g, err := client.WorkflowGuards(cx, s.Repo, base)
				switch {
				case err != nil:
					notes = append(notes, "the protections for workflow changes on "+s.Repo+" could not be read")
				case len(g.Missing) > 0:
					warn("workflows_unguarded")
					notes = append(notes, fmt.Sprintf("%s can push with Workflows write (git_permissions), so a pushed change can alter what CI runs and reach its secrets, and on %s, %s; these protections are yours to choose, and Open Conduit doesn't require them", joinWords(writers), s.Repo, joinWords(g.Missing)))
				}
			}
			cancel()
		}
		if a.Public && len(s.Labels.Require) == 0 {
			if open := inproc.Unconfined(cfg, string(e.Scope), Type); len(open) > 0 {
				warn("public_unconfined")
				notes = append(notes, fmt.Sprintf("%s is public, no labels.require is set and %s run unsandboxed on this machine: an issue or comment is untrusted text an agent acts on with your access; set labels.require, or run the binding in a sandbox or container", s.TrackerRepo, strings.Join(open, ", ")))
			}
		}
		check.Items = append(check.Items, item+strings.Join(notes, "; "))
		for _, w := range slices.Concat(x.writerItems(ctx, e, client), x.permissionItems(ctx, cfg, e, client), x.readItems(ctx, cfg, e, client)) {
			raise(w.status, w.code)
			check.Items = append(check.Items, w.item)
		}
	}
	sort.Strings(check.Items)
	return check
}

// reportedPermissions are the App installation permissions doctor lists,
// in the order GitHub's settings show them: what the minimum permissions
// in the operator docs name.
var reportedPermissions = []string{"contents", "issues", "pull_requests", "checks", "statuses", "repository_hooks"}

type installNote struct{ code, note string }

// installationNotes reports, for an entry whose sign-in or writer is a
// GitHub App, what each App's installation holds (reportedPermissions) on
// each repository a configured feature acts on, read afresh, and each
// permission a feature needs there that it lacks. The sign-in App reads:
// Issues on the tracker repository and Contents, Pull requests, Checks and
// Commit statuses on the code repository, for reconcile; and it needs
// Webhooks write on the code repository for manage_webhook
// (hook_admin_missing). The App writes go out as needs, for live
// projection (labels, comments, PRs), Issues write on the tracker and
// Contents and Pull requests write on the code repository, and Contents
// write there for git as the bot (permission_missing). An installation
// GitHub doesn't answer for warns installation_unreadable. A token sign-in
// with no bot App adds nothing: GitHub reports a token's role on the
// repository instead (Access.Known).
func installationNotes(ctx context.Context, s Settings, a Access, c *Client, live bool) []installNote {
	type app struct {
		who   string
		read  func(context.Context, string) (map[string]string, bool, error)
		needs map[string]map[string]map[string][]string // repo → permission → level → features
	}
	need := func(x *app, repo, name, level, feature string) {
		if x.needs[repo] == nil {
			x.needs[repo] = map[string]map[string][]string{}
		}
		if x.needs[repo][name] == nil {
			x.needs[repo][name] = map[string][]string{}
		}
		x.needs[repo][name][level] = append(x.needs[repo][name][level], feature)
	}
	var apps []*app
	var writer *app
	if a.App {
		reader := &app{who: c.Reader(), read: c.ReaderPermissions, needs: map[string]map[string]map[string][]string{}}
		apps = append(apps, reader)
		need(reader, s.TrackerRepo, "issues", "read", "reconcile")
		for _, p := range []string{"contents", "pull_requests", "checks", "statuses"} {
			need(reader, s.Repo, p, "read", "reconcile")
		}
		if s.ManageWebhook {
			need(reader, s.Repo, "repository_hooks", "write", "manage_webhook")
		}
		writer = reader
	}
	if a.Writer {
		writer = &app{who: c.Writer(), read: c.WriterPermissions, needs: map[string]map[string]map[string][]string{}}
		apps = append(apps, writer)
	}
	if writer != nil {
		if live {
			need(writer, s.TrackerRepo, "issues", "write", "projection")
			need(writer, s.Repo, "contents", "write", "projection")
			need(writer, s.Repo, "pull_requests", "write", "projection")
		}
		if c.GitBot() {
			need(writer, s.Repo, "contents", "write", "git as the bot")
		}
	}
	var out []installNote
	for _, x := range apps {
		repos := make([]string, 0, len(x.needs))
		for repo := range x.needs {
			repos = append(repos, repo)
		}
		// The code repository first, then the tracker.
		sort.Slice(repos, func(i, j int) bool { return repos[i] == s.Repo && repos[j] != s.Repo })
		for _, repo := range repos {
			cx, cancel := context.WithTimeout(ctx, 20*time.Second)
			perms, known, err := x.read(cx, repo)
			cancel()
			if err != nil || !known {
				out = append(out, installNote{"installation_unreadable", fmt.Sprintf("%s's installation permissions on %s could not be read", x.who, repo)})
				continue
			}
			held := make([]string, len(reportedPermissions))
			for i, p := range reportedPermissions {
				held[i] = permissionLabel(p) + " " + heldLevel(perms[p])
			}
			out = append(out, installNote{"", fmt.Sprintf("%s holds %s on %s", x.who, strings.Join(held, ", "), repo)})
			for _, p := range reportedPermissions {
				var top string
				var features []string
				for _, level := range []string{"read", "write"} {
					if fs := x.needs[repo][p][level]; len(fs) > 0 && !covers(perms[p], level) {
						top, features = level, append(features, fs...)
					}
				}
				if top == "" {
					continue
				}
				code := "permission_missing"
				if p == "repository_hooks" {
					code = "hook_admin_missing"
				}
				verb := "needs"
				if len(features) > 1 {
					verb = "need"
				}
				want := Permission{p, top}
				out = append(out, installNote{code, fmt.Sprintf("%s %s %s on %s, but %s has %s %s there; grant %s in the App's settings", joinWords(features), verb, want, repo, x.who, permissionLabel(p), heldLevel(perms[p]), want)})
			}
		}
	}
	return out
}

// heldLevel is a permission level held, "none" for none.
func heldLevel(level string) string {
	if level == "" {
		return "none"
	}
	return level
}

// joinWords joins words as a list: "a", "a and b", "a, b and c".
func joinWords(words []string) string {
	if len(words) < 2 {
		return strings.Join(words, "")
	}
	return strings.Join(words[:len(words)-1], ", ") + " and " + words[len(words)-1]
}

// driftNotes says where the client an entry runs with differs from one
// built from the current connection config: who writes go out as,
// whether git works as the bot, what its git tokens are given, and whether
// what it writes is signed.
func driftNotes(live, configured *Client) []string {
	var out []string
	if live.Writer() != configured.Writer() {
		out = append(out, "writes still go out as "+live.Writer()+", the config names "+configured.Writer())
	}
	if live.GitBot() != configured.GitBot() {
		who := func(bot bool) string {
			if bot {
				return "the bot"
			}
			return "the owner"
		}
		out = append(out, "git still works as "+who(live.GitBot())+", the config says "+who(configured.GitBot()))
	}
	if l, c := live.GitPermissions(), configured.GitPermissions(); !slices.Equal(l, c) {
		out = append(out, "git tokens are still given "+permissionList(l)+", the config says "+permissionList(c))
	}
	if live.Signs() != configured.Signs() {
		out = append(out, fmt.Sprintf("what it writes is still written with attribution %t, the config says %t", live.Signs(), configured.Signs()))
	}
	return out
}

// permissionList names perms as GitHub's settings do ("Workflows write and
// Actions read"), or "nothing extra".
func permissionList(perms []Permission) string {
	if len(perms) == 0 {
		return "nothing extra"
	}
	words := make([]string, len(perms))
	for i, p := range perms {
		words[i] = p.String()
	}
	return joinWords(words)
}

type writerItem struct{ status, code, item string }

// writerItems verifies, for an entry, each other `github` connection its
// scope's bindings name, which those bindings' comments and reviews go out
// as, the way the entry's own bot writer is verified: signed in as that
// connection, it reads the entry's repository.
func (x *Extension) writerItems(ctx context.Context, e ViewEntry, entry *Client) []writerItem {
	s := e.Settings
	var out []writerItem
	for _, id := range x.bindingConnections(e.Scope) {
		if id == e.Connection {
			continue
		}
		item := s.Namespace + ": binding connection " + id + ": "
		client, err := x.clients.Client(e.Scope, id, entry)
		if err != nil {
			out = append(out, writerItem{inproc.CheckFail, "writer_unavailable", item + "writer_unavailable"})
			continue
		}
		cx, cancel := context.WithTimeout(ctx, 20*time.Second)
		a, err := client.Verify(cx, s.Repo)
		cancel()
		if err != nil {
			code := verifyCode(err)
			out = append(out, writerItem{inproc.CheckFail, code, item + verifyFailure(code)})
			continue
		}
		note := "authenticated"
		if a.Writer {
			note = "bot writer authenticated"
		}
		if a.Known && !a.Push && !a.Writer {
			out = append(out, writerItem{inproc.CheckWarn, "read_only", item + note + "; reviews and comments need write access"})
			continue
		}
		out = append(out, writerItem{inproc.CheckOK, "verified", item + note})
	}
	return out
}

// permissionItems warns about each binding in the entry's scope granted, and
// with access.github allowed in the entry's repository, an
// operation (opPermissions) whose GitHub App installation on the code
// repository lacks a permission it needs, so GitHub would refuse every
// call: github.pr.resolve without Contents write, say. Each operation is
// checked against the connection it writes as: a reply, review or resolve
// as the binding's own GitHub connection when it names one, opening or
// editing a PR always as the entry's (bindingWriterOps). A token connection, whose
// permissions GitHub doesn't report, and an installation that can't be read
// (the connection items say why) add nothing. It also warns
// (git_permission_missing) about a binding granted github.git.credential
// whose git token's App lacks a permission its other granted operations
// add to the token (gitOpPermissions): Issues write for an issue comment,
// say, without which a pushed closing keyword doesn't close its issue.
func (x *Extension) permissionItems(ctx context.Context, cfg protocol.CheckConfig, e ViewEntry, entry *Client) []writerItem {
	s := e.Settings
	github := map[string]bool{}
	for _, c := range cfg.Connections {
		if c.Type == Type {
			github[c.ID] = true
		}
	}
	type installed struct {
		perms map[string]string
		known bool
	}
	read := map[string]installed{}
	// installation is the client a connection writes with and its App
	// installation's permissions on the repository, read once; ok is false
	// for a connection that can't be built and for a token, whose
	// permissions GitHub doesn't report.
	installation := func(conn string) (*Client, installed, bool) {
		client := entry
		if conn != e.Connection {
			c, err := x.clients.Client(e.Scope, conn, entry)
			if err != nil {
				return nil, installed{}, false
			}
			client = c
		}
		h, ok := read[conn]
		if !ok {
			cx, cancel := context.WithTimeout(ctx, 20*time.Second)
			perms, known, err := client.WriterPermissions(cx, s.Repo)
			cancel()
			h = installed{perms, known && err == nil}
			read[conn] = h
		}
		return client, h, h.known
	}
	held := func(level string) string {
		if level == "" {
			return "none"
		}
		return level
	}
	var out []writerItem
	for _, scope := range cfg.Scopes {
		if scope.ID != string(e.Scope) {
			continue
		}
		for _, b := range scope.Bindings {
			b.Operations = operationsIn(b.Access, b.Operations, s.Repo)
			own := b.Connection
			if own == e.Connection || !github[own] {
				own = ""
			}
			byConn := grantedNeeds(b.Operations, own, e.Connection)
			conns := make([]string, 0, len(byConn))
			for conn := range byConn {
				conns = append(conns, conn)
			}
			sort.Strings(conns)
			for _, conn := range conns {
				needs := byConn[conn]
				client, h, ok := installation(conn)
				if !ok {
					continue
				}
				perms := make([]Permission, 0, len(needs))
				for p := range needs {
					perms = append(perms, p)
				}
				sort.Slice(perms, func(i, j int) bool { return perms[i].String() < perms[j].String() })
				for _, p := range perms {
					if covers(h.perms[p.Name], p.Level) {
						continue
					}
					out = append(out, writerItem{inproc.CheckWarn, "permission_missing", fmt.Sprintf("%s: binding %s is granted %s, but %s has %s %s on %s, not %s, so GitHub refuses it; grant %s in the App's settings, or take the operation off the binding", s.Namespace, b.Name, strings.Join(needs[p], ", "), client.Writer(), permissionLabel(p.Name), held(h.perms[p.Name]), s.Repo, p.Level, p)})
				}
			}
			// The git token: minted by the binding's own connection when it
			// names one, else the entry's, with the permissions its granted
			// operations need (gitOpPermissions). One the installation
			// lacks is left out of the token, so a push still works, but
			// what git does as the pusher with it doesn't: a pushed
			// closing keyword doesn't close its issue.
			if !slices.Contains(b.Operations, OpGitCredential) {
				continue
			}
			conn := e.Connection
			if own != "" {
				conn = own
			}
			client, h, ok := installation(conn)
			if !ok {
				continue
			}
			for _, p := range gitPermissionsFor(b.Operations) {
				if covers(h.perms[p.Name], p.Level) {
					continue
				}
				var ops []string
				for _, op := range b.Operations {
					if gitOpPermissions[op] == p {
						ops = append(ops, op)
					}
				}
				sort.Strings(ops)
				out = append(out, writerItem{inproc.CheckWarn, "git_permission_missing", fmt.Sprintf("%s: binding %s is granted %s and %s, but %s has %s %s on %s, not %s, so its git token goes without it and what git does as the pusher with it fails (a pushed \"Closes #N\" doesn't close the issue); grant %s in the App's settings", s.Namespace, b.Name, strings.Join(slices.Compact(ops), ", "), OpGitCredential, client.Writer(), permissionLabel(p.Name), held(h.perms[p.Name]), s.Repo, p.Level, p)})
			}
			// What the operator adds to the connection's git tokens
			// (git_permissions), each left out when the installation
			// doesn't hold it.
			for _, p := range client.GitPermissions() {
				if covers(h.perms[p.Name], p.Level) {
					continue
				}
				out = append(out, writerItem{inproc.CheckWarn, "git_permission_missing", fmt.Sprintf("%s: binding %s is granted %s, and its connection's git_permissions add %s to its git token, but %s has %s %s on %s, not %s, so the token goes without it and what it was added for fails; grant %s in the App's settings, or take it out of git_permissions", s.Namespace, b.Name, OpGitCredential, p, client.Writer(), permissionLabel(p.Name), held(h.perms[p.Name]), s.Repo, p.Level, p)})
			}
		}
	}
	return out
}

// readItems warns about the entry's read_repos, as cfg has them, on each
// connection its scope's git signs in as: the entry's, and those that the
// bindings whose git the host signs in name. On one whose git isn't the
// bot's, git has no use for the list (read_repos_unused), and on any other
// each listed repository needs the App installed on it
// (read_repo_unavailable). So it does on the entry's own, whatever its git,
// when that has an App: the operations that read a repository without a
// checkout sign in as it (Tools.readSource).
func (x *Extension) readItems(ctx context.Context, cfg protocol.CheckConfig, e ViewEntry, entry *Client) []writerItem {
	s := e.Settings
	var repos []string
	conns := []string{e.Connection}
	for _, scope := range cfg.Scopes {
		if scope.ID != string(e.Scope) {
			continue
		}
		for _, c := range scope.Entries {
			if now, err := ParseExtension(c.Config, c.SecretNames); c.Type == Type && err == nil && now.Namespace == s.Namespace {
				repos = now.ReadRepos
			}
		}
		for _, b := range scope.Bindings {
			github := slices.ContainsFunc(cfg.Connections, func(c protocol.CheckConnection) bool { return c.ID == b.Connection && c.Type == Type })
			if github && b.Access == nil && signsGitIn(b.Operations) && !slices.Contains(conns, b.Connection) {
				conns = append(conns, b.Connection)
			}
		}
	}
	if len(repos) == 0 {
		return nil
	}
	var out []writerItem
	for _, conn := range conns {
		client := entry
		if conn != e.Connection {
			c, err := x.clients.Client(e.Scope, conn, entry)
			if err != nil {
				continue // writerItems reports it
			}
			client = c
		}
		if !client.GitBot() {
			const git = "git signs in with a token or login of its own, whose access decides what it can read, and not as a GitHub App (git \"bot\")"
			if !entry.hasApp() {
				out = append(out, writerItem{inproc.CheckWarn, "read_repos_unused", fmt.Sprintf("%s: read_repos does nothing for runs on connection %s: their %s", s.Namespace, conn, git)})
				continue
			}
			out = append(out, writerItem{inproc.CheckWarn, "read_repos_unused", fmt.Sprintf("%s: read_repos does nothing for git in runs on connection %s, only for the operations that read files, commits and branches: their %s", s.Namespace, conn, git)})
			if conn != e.Connection {
				continue
			}
		}
		for _, repo := range repos {
			cx, cancel := context.WithTimeout(ctx, 20*time.Second)
			perms, known, err := client.WriterPermissions(cx, repo)
			cancel()
			switch {
			case noAccess(err):
				out = append(out, writerItem{inproc.CheckWarn, "read_repo_unavailable", fmt.Sprintf("%s: read_repos lists %s, but %s isn't installed on it, so runs on connection %s can't read it if it is private; install the App on it, or take it off the list", s.Namespace, repo, client.Writer(), conn)})
			case err != nil || !known:
				out = append(out, writerItem{inproc.CheckWarn, "installation_unreadable", fmt.Sprintf("%s: %s's installation on %s, which read_repos lists, could not be read", s.Namespace, client.Writer(), repo)})
			case !covers(perms["contents"], "read"):
				out = append(out, writerItem{inproc.CheckWarn, "read_repo_unavailable", fmt.Sprintf("%s: read_repos lists %s, but %s has Contents none on it, so runs on connection %s can't read it if it is private; grant Contents read in the App's settings", s.Namespace, repo, client.Writer(), conn)})
			}
		}
	}
	return out
}

// accessItems says, for each binding with access.github, whether the App its
// runs reach GitHub as can read every repository that lists, with a warning for
// each it can't.
func (x *Extension) accessItems(ctx context.Context, cfg protocol.CheckConfig) []writerItem {
	var out []writerItem
	for _, scope := range cfg.Scopes {
		for _, b := range scope.Bindings {
			access, err := ParseAccess(b.Access)
			if b.Access == nil || err != nil {
				continue
			}
			name := scope.ID + "/" + b.Name
			warn := func(code, format string, args ...any) {
				out = append(out, writerItem{inproc.CheckWarn, code, name + ": " + fmt.Sprintf(format, args...)})
			}
			bad, unknown := len(out), false
			var writers []string
			for _, r := range access.Repos {
				conn := x.accessConnection(cfg, scope, b, r.Repo)
				if conn == "" {
					warn("no_connection", "its access.github lists %s, which no entry of its scope registers, and there is no one GitHub connection to reach it on; set the binding's connection", r.Repo)
					continue
				}
				client, err := x.clients.Client(domain.ID(scope.ID), conn, nil)
				if err != nil {
					warn("writer_unavailable", "its access.github lists %s, but the GitHub connection %s can't be used", r.Repo, conn)
					continue
				}
				if !client.hasApp() {
					unknown = true // what its token can use, only GitHub knows
					continue
				}
				if w := client.Writer(); !slices.Contains(writers, w) {
					writers = append(writers, w)
				}
				cx, cancel := context.WithTimeout(ctx, 20*time.Second)
				perms, known, err := client.WriterPermissions(cx, r.Repo)
				cancel()
				switch {
				case noAccess(err):
					warn("access_repo_unavailable", "its access.github lists %s, but %s isn't installed on it, so its runs can't use it if it is private; install the App on it, or take it off the list", r.Repo, client.Writer())
				case err != nil || !known:
					warn("installation_unreadable", "%s's installation on %s, which its access.github lists, could not be read", client.Writer(), r.Repo)
				case !covers(perms["contents"], "read"):
					warn("access_repo_unavailable", "its access.github lists %s, but %s has Contents none on it, so its runs can't read it if it is private; grant Contents read in the App's settings", r.Repo, client.Writer())
				}
			}
			if len(out) == bad && !unknown && len(writers) > 0 {
				out = append(out, writerItem{inproc.CheckOK, "verified", fmt.Sprintf("%s: every repository its access.github lists has %s installed", name, strings.Join(writers, " or "))})
			}
		}
	}
	return out
}

// accessConnection is the connection b's runs reach repo on, one its
// access.github lists, as Tools.accessSource and Tools.bindingClient choose it:
// its own `github` one, else that of the scope's entry for repo, else the one
// the scope's entries share, or "".
func (x *Extension) accessConnection(cfg protocol.CheckConfig, scope protocol.CheckScope, b protocol.CheckBinding, repo string) string {
	if slices.ContainsFunc(cfg.Connections, func(c protocol.CheckConnection) bool { return c.ID == b.Connection && c.Type == Type }) {
		return b.Connection
	}
	var all []string
	for _, e := range scope.Entries {
		if e.Type != Type {
			continue
		}
		if s, err := ParseExtension(e.Config, e.SecretNames); err == nil && strings.EqualFold(s.Repo, repo) {
			return e.Connection
		}
		if !slices.Contains(all, e.Connection) {
			all = append(all, e.Connection)
		}
	}
	if len(all) != 1 {
		return ""
	}
	return all[0]
}

// checkBase is the entry's base branch: base_branch, else the code
// repository's default branch, or "" when it can't be read.
func checkBase(ctx context.Context, c *Client, s Settings, a Access) string {
	if s.BaseBranch != "" {
		return s.BaseBranch
	}
	if s.Repo == s.TrackerRepo && a.DefaultBranch != "" {
		return a.DefaultBranch
	}
	base, err := c.DefaultBranch(ctx, s.Repo)
	if err != nil {
		return ""
	}
	return base
}

// workflowWriters names the bindings in the entry's scope granted
// github.git.credential whose git token's connection (the binding's own
// `github` connection when it names one, else the entry's) adds Workflows
// write through git_permissions.
func (x *Extension) workflowWriters(cfg protocol.CheckConfig, e ViewEntry, entry *Client) []string {
	github := map[string]bool{}
	for _, c := range cfg.Connections {
		if c.Type == Type {
			github[c.ID] = true
		}
	}
	var out []string
	for _, scope := range cfg.Scopes {
		if scope.ID != string(e.Scope) {
			continue
		}
		for _, b := range scope.Bindings {
			if !slices.Contains(operationsIn(b.Access, b.Operations, e.Settings.Repo), OpGitCredential) {
				continue
			}
			client := entry
			if b.Connection != "" && b.Connection != e.Connection && github[b.Connection] {
				c, err := x.clients.Client(e.Scope, b.Connection, entry)
				if err != nil {
					continue
				}
				client = c
			}
			for _, p := range client.GitPermissions() {
				if p.Name == "workflows" && covers(p.Level, "write") {
					out = append(out, "binding "+b.Name)
					break
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

// requiredChecksNote reports where the checks the base branch requires
// (08-01) are read from: the branch protection and rulesets of the entry's
// base branch. A refused protection read warns, since a check it requires is
// then not waited for; refused rulesets (a plan without them) are a note.
// unguarded names the base branch when both reads answered and neither
// protects it.
func requiredChecksNote(ctx context.Context, c *Client, s Settings, a Access) (note string, unreadable bool, unguarded string) {
	cx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	base := checkBase(cx, c, s, a)
	if base == "" {
		return "", false, ""
	}
	req, err := c.RequiredChecks(cx, s.Repo, base)
	if err != nil {
		return "required checks on " + base + " could not be read", false, ""
	}
	if len(req.Refused) == 0 && !req.Guarded {
		unguarded = s.Repo + " " + base
	}
	var parts []string
	if len(req.Names) > 0 {
		parts = append(parts, fmt.Sprintf("%s requires %s (from %s)", base, strings.Join(req.Names, ", "), strings.Join(req.From, " and ")))
	}
	if note := RequiredNote(req, a.Checks); note != "" {
		parts = append(parts, note)
	}
	return strings.Join(parts, "; "), slices.Contains(req.Refused, RequiredFromProtection), unguarded
}

// entrySources are the sources an entry registers: its namespace, in the scope
// it is in (inproc.ConfigType.Sources). Configure leaves out an entry that
// doesn't parse or names another scope.
func entrySources(e protocol.ConfigEntry) ([]extension.Source, error) {
	s, err := ParseExtension(e.Config, e.Secrets)
	if err != nil || s.Scope != e.ScopeID {
		return nil, err
	}
	return []extension.Source{{Namespace: s.Namespace, ScopeID: domain.ID(e.ScopeID)}}, nil
}
