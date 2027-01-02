package tracker

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// The agent-facing tracker tools as
// toolbelt operations, the same for every tracker type. Every handler
// receives validated authority, reads the Work it serves from durable state
// and acts on that Work's issue, on the issues of its own scope's entries or,
// where the scope's authorization allows it, on those of another scope's.
// Comments go through the projector's durable intents, so a retried call never
// posts twice.

// Operation suffixes; a tracker's operations are its type plus a suffix.
const (
	OpContext      = ".context"
	OpIssueView    = ".issue.view"
	OpIssueComment = ".issue.comment"
	OpIssueList    = ".issue.list"
	OpIssueCreate  = ".issue.create"
)

// Operations lists a tracker's tool operations.
func Operations(typ string) []string { return extension.OperationNames(Declared(typ)) }

// Declared declares a tracker's operations: each one's name, one-line
// summary and input (inproc.Declarer); the host gives the registered
// operations both.
func Declared(typ string) []extension.Operation {
	return []extension.Operation{
		{Name: typ + OpContext, Summary: "Show the tracker and where the rules are and, when this Work is an issue's, the issue and its URL, the branch to push, how a PR refers to the issue and the status finishing moves the issue to.",
			Input: extension.InputSchema[struct{}]()},
		{Name: typ + OpIssueView, Summary: "Read an issue with its status, labels and every comment, saying which are by people outside the organisation: this Work's, another of this project's or, with project, another project's.",
			Input: extension.InputSchema[issueViewInput]()},
		{Name: typ + OpIssueComment, Summary: "Comment on this Work's issue, another of this project's or, with project, another project's; a retried call never posts twice.",
			Input: extension.InputSchema[issueCommentInput]()},
		{Name: typ + OpIssueList, Summary: "List the open issues of this project's tracker or, with project, another project's (up to 200), to check for one before opening another.",
			Input: extension.InputSchema[issueListInput]()},
		{Name: typ + OpIssueCreate, Summary: "Open an issue in this project's tracker or, with project, another project's; a retried call never opens it twice.",
			Input: extension.InputSchema[issueCreateInput]()},
	}
}

// AgentOperations are the operations an agent binding gets for a tracker
// scope: the builtins it uses plus the tracker's tools.
func AgentOperations(typ string) []string {
	return append([]string{"read_context", "wait", "declare_outcome"}, Operations(typ)...)
}

// Source is one registered entry the tools can act on.
type Source struct {
	Settings  Settings
	Service   Service
	Projector *Projector
}

// ToolsOptions configure Tools.
type ToolsOptions struct {
	Type  string
	Store storage.Store
	// Sources returns the registered entries of this type (the host's live registry).
	Sources func() []Source
	Now     func() time.Time
	// MayRead answers whether a scope may read another's issues (its
	// authorization.read_scopes), and MayFile whether it may also open and
	// comment on them (authorization.file_scopes), as inproc.Host.Authorize
	// does. Nil allows no other scope.
	MayRead, MayFile func(from, to domain.ID) error
	// Opened declares an issue an agent opened to the host, in the transaction
	// that records it (inproc.Host.OpenedInTx). Nil declares nothing.
	Opened func(tx storage.Tx, o extension.Opened) error
}

// opened declares the issue a call opens: as it is asked for, when its key isn't
// known yet, and again once it is. An issue may start Work in any entry that
// reads its project, so each one's key for it is declared.
func (t *Tools) opened(tx storage.Tx, b *bound, in target, id, title string, issue Issue) error {
	if t.o.Opened == nil {
		return nil
	}
	o := extension.Opened{ID: id, WorkID: b.work.ID, ExecutionID: b.a.ExecutionID, ScopeID: domain.ID(in.src.Settings.Scope),
		Display: &domain.WorkDisplay{Title: extension.Clip(title, extension.MaxDisplayTitle), Ref: extension.Clip(issue.Key, extension.MaxDisplayRef)}}
	if issue.Key != "" {
		o.Display.Links = linkTo(issue.Key, issue.URL)
		o.Keys = []domain.CorrelationKey{{Source: in.src.Settings.Namespace, ExternalID: IssueKey(issue.Key, "")}}
		team, _, _ := strings.Cut(issue.Key, "-")
		for _, s := range t.o.Sources() {
			reads := slices.ContainsFunc(s.Settings.Keys, func(k string) bool { return strings.EqualFold(k, team) })
			if s.Settings.Namespace != in.src.Settings.Namespace && reads && len(o.Keys) < extension.MaxOpenedKeys {
				o.Keys = append(o.Keys, domain.CorrelationKey{Source: s.Settings.Namespace, ExternalID: IssueKey(issue.Key, "")})
			}
		}
	}
	return t.o.Opened(tx, o)
}

// Tools implements one tracker type's operations.
type Tools struct{ o ToolsOptions }

// NewTools validates options.
func NewTools(o ToolsOptions) (*Tools, error) {
	if o.Store == nil || o.Sources == nil || o.Type == "" {
		return nil, storage.ErrInvalid
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Tools{o: o}, nil
}

// Registration is the toolbelt registration of the tracker's operations.
func (t *Tools) Registration() extension.Registration {
	h := func(f func(context.Context, *bound, json.RawMessage) (any, error)) func(context.Context, extension.Authority, domain.Payload) (domain.Payload, error) {
		return func(ctx context.Context, a extension.Authority, in domain.Payload) (domain.Payload, error) {
			b, err := t.bind(ctx, a)
			if err != nil {
				return domain.Payload{}, err
			}
			out, err := f(ctx, b, in.Data)
			if err != nil {
				return domain.Payload{}, refusal(t.o.Type, err)
			}
			data, err := json.Marshal(out)
			if err != nil {
				return domain.Payload{}, err
			}
			return domain.Payload{Schema: t.o.Type + ".tool.v1", Data: data}, nil
		}
	}
	typ := t.o.Type
	return extension.Registration{Version: extension.ContractVersion, Name: typ, Operations: []extension.Operation{
		{Name: typ + OpContext, Handler: h(t.context)},
		{Name: typ + OpIssueView, Handler: h(t.issueView)},
		{Name: typ + OpIssueComment, Handler: h(t.issueComment)},
		{Name: typ + OpIssueList, Handler: h(t.issueList)},
		{Name: typ + OpIssueCreate, Handler: h(t.issueCreate)},
	}}
}

func refuse(code, format string, args ...any) error {
	return &extension.OperationError{Code: code, Message: fmt.Sprintf(format, args...)}
}

// refusal maps failures of the service named name (a tracker's type) onto safe
// refusals: the caller learns what to do next, never a token, a reference or a
// raw service body.
func refusal(name string, err error) error {
	var op *extension.OperationError
	var limit *RateLimitError
	switch {
	case errors.As(err, &op), errors.Is(err, extension.ErrUnauthorized), errors.Is(err, extension.ErrInvalid):
		return err
	case errors.As(err, &limit):
		return refuse(name+"_rate_limited", "the %s rate limit is in force until %s; try again after that", name, limit.Until.UTC().Format(time.RFC3339))
	case errors.Is(err, ErrCredential):
		return refuse(name+"_credential", "the %s connection's credential could not be used; report it as a problem", name)
	case errors.Is(err, ErrNotFound):
		return refuse("not_found", "%s has no such item (or this connection cannot see it)", name)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	}
	if Refused(err) {
		var s *StatusError
		status := ""
		if errors.As(err, &s) {
			status = fmt.Sprintf(" (HTTP %d)", s.Status)
		}
		return refuse(name+"_refused", "%s refused the request%s%s", name, status, RefusalReason(err))
	}
	return refuse(name+"_unavailable", "%s could not be reached or answered with an error; try again", name)
}

// bound is the Work a call serves. Work that is no issue of the tracker's (a
// job, a thread, another service's issue) has neither src nor issue.
type bound struct {
	a     extension.Authority
	work  domain.Work
	src   Source
	issue string
}

func (t *Tools) bind(ctx context.Context, a extension.Authority) (*bound, error) {
	var w domain.Work
	if err := t.o.Store.Transact(ctx, storage.Guard{Now: t.o.Now()}, func(tx storage.Tx) error {
		var err error
		w, err = tx.Work(a.WorkID)
		return err
	}); err != nil {
		return nil, extension.ErrUnauthorized
	}
	if w.ScopeID != a.ScopeID {
		return nil, extension.ErrUnauthorized
	}
	sources := t.o.Sources()
	for _, k := range w.CorrelationKeys {
		key, _, ok := ParseIssueKey(k.ExternalID)
		if !ok {
			continue
		}
		for _, s := range sources {
			if s.Settings.Scope == string(w.ScopeID) && s.Settings.Namespace == k.Source {
				return &bound{a: a, work: w, src: s, issue: key}, nil
			}
		}
	}
	return &bound{a: a, work: w}, nil
}

// target is what an issue call acts on: an entry and, for a call about one
// issue, its key. project is the other project the call named, "" for the
// Work's own.
type target struct {
	src          Source
	key, project string
}

// target resolves the entry, and with about the issue, that a call means: the
// Work's own unless it names another of its scope's entries or, with project,
// of another scope's. To write there (filing) the Work's scope needs that one
// in its authorization.file_scopes, and to read it file_scopes or read_scopes.
// A refusal names the grant to add, so the agent can tell its operator.
func (t *Tools) target(ctx context.Context, b *bound, project, key string, about, filing bool) (target, error) {
	scope, err := t.scopeNamed(ctx, b, project)
	if err != nil {
		return target{}, err
	}
	var in target
	var entries []Source
	if scope == b.work.ScopeID {
		if b.issue != "" {
			entries = append(entries, b.src)
		}
	} else {
		in.project = string(scope)
		if err := t.allowed(b.work.ScopeID, scope, filing); err != nil {
			return target{}, err
		}
	}
	for _, s := range t.o.Sources() {
		if s.Settings.Scope == string(scope) && !slices.ContainsFunc(entries, func(e Source) bool { return e.Settings.Namespace == s.Settings.Namespace }) {
			entries = append(entries, s)
		}
	}
	if len(entries) == 0 {
		return target{}, refuse("no_tracker", "project %s has no %s entry registered; name another project with project", scope, t.o.Type)
	}
	in.src = entries[0]
	if !about {
		return in, nil
	}
	if in.key = strings.ToUpper(strings.TrimSpace(key)); in.key == "" {
		if in.key = b.issue; in.key == "" || in.project != "" {
			return target{}, refuse("key_required", "name the issue with key: this Work isn't a %s issue of project %s", t.o.Type, scope)
		}
		return in, nil
	}
	i := slices.IndexFunc(entries, func(s Source) bool { return ValidKey(in.key) && s.Service.Owns(in.key) })
	if i < 0 {
		return target{}, refuse("not_found", "%s is not an issue of project %s's %s entries", in.key, scope, t.o.Type)
	}
	in.src = entries[i]
	return in, nil
}

// allowed refuses scope from the issues of scope to unless the operator's
// authorization gives it them.
func (t *Tools) allowed(from, to domain.ID, filing bool) error {
	may := func(ask func(from, to domain.ID) error) bool { return ask != nil && ask(from, to) == nil }
	switch {
	case may(t.o.MayFile), !filing && may(t.o.MayRead):
		return nil
	case filing:
		return refuse("not_allowed", "project %s may not file issues in %s; to allow it, add %q to %s's authorization.file_scopes", from, to, string(to), from)
	}
	return refuse("not_allowed", "project %s may not read %s's issues; to allow it, add %q to %s's authorization.file_scopes (or read_scopes)", from, to, string(to), from)
}

// scopeNamed is the scope a call names by its ID or its name, the Work's own
// for none. The host shows this extension only the scopes with an entry of it.
func (t *Tools) scopeNamed(ctx context.Context, b *bound, project string) (domain.ID, error) {
	project = strings.TrimSpace(project)
	if project == "" || project == string(b.work.ScopeID) {
		return b.work.ScopeID, nil
	}
	var scopes []domain.Scope
	if err := t.o.Store.Transact(ctx, storage.Guard{Now: t.o.Now()}, func(tx storage.Tx) (err error) {
		scopes, err = tx.ListScopes()
		return err
	}); err != nil {
		return "", err
	}
	i := slices.IndexFunc(scopes, func(s domain.Scope) bool { return string(s.ID) == project })
	if i < 0 {
		i = slices.IndexFunc(scopes, func(s domain.Scope) bool { return strings.EqualFold(s.Name, project) })
	}
	if i < 0 {
		return "", refuse("no_project", "no Open Conduit project with a %s entry is called %s; project names one of those, not a team or project in the tracker", t.o.Type, project)
	}
	return scopes[i].ID, nil
}

// admits is who src's entry admits as the config stands now, which the route
// reads too, so a view and the route agree about an author.
func (t *Tools) admits(ctx context.Context, src Source) (func(kind string) bool, error) {
	var scope domain.Scope
	if err := t.o.Store.Transact(ctx, storage.Guard{Now: t.o.Now()}, func(tx storage.Tx) (err error) {
		scope, err = tx.Scope(domain.ID(src.Settings.Scope))
		return err
	}); err != nil {
		return nil, err
	}
	if now, ok := settingsFor(t.o.Type, scope, src.Settings.Namespace); ok {
		return now.Admits, nil
	}
	return src.Settings.Admits, nil
}

func decode(data json.RawMessage, v any) error {
	if err := Strict(data, v); err != nil {
		msg := err.Error()
		if len(msg) > 120 {
			msg = msg[:120]
		}
		return refuse("invalid_input", "the input is malformed or has unknown fields: %s", msg)
	}
	return nil
}

// intentID is a call's stable write identity: its request ID when the agent
// supplied one, else the digest of the operation and input.
func intentID(ctx context.Context, b *bound, op string, data json.RawMessage) string {
	if id := extension.CallRequestID(ctx); id != "" {
		return "call/" + string(b.a.ExecutionID) + "/" + id
	}
	return "call/" + string(b.a.ExecutionID) + "/" + op + "/" + digest(string(data))[:24]
}

// Branch is the branch w works on: the one its workspace was made on, or until
// it has one, the executors' `agent/{key}` template, whose {key} is the item w is
// on. So Work that follows other Work on an issue takes over what that pushed.
func Branch(a extension.Authority, w domain.Work) string {
	return cmp.Or(a.Line(), "agent/"+extension.ItemOf(w))
}

func (t *Tools) context(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in struct{}
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	if b.issue == "" {
		in, err := t.target(ctx, b, "", "", false, false)
		if err != nil {
			return nil, err
		}
		return map[string]any{"tracker": t.o.Type, "keys": in.src.Settings.Keys, "work": string(b.work.ID), "scope": string(b.work.ScopeID),
			"note":  "this Work is no issue of this tracker: name the one you mean with key",
			"rules": "the repository's CLAUDE.md or AGENTS.md (and any rule skills they list)"}, nil
	}
	out := map[string]any{"tracker": t.o.Type, "issue": b.issue, "issue_url": b.src.Service.IssueURL(b.issue),
		"ref": b.src.Service.RefFor(b.issue), "branch": Branch(b.a, b.work), "work": string(b.work.ID), "scope": string(b.work.ScopeID),
		"rules": "the repository's CLAUDE.md or AGENTS.md (and any rule skills they list)"}
	// Whether a merge that leaves the issue open is the agent's to finish on:
	// with a status to move it to, finishing is what moves it. Without one the
	// agent stays, or a comment there would reach nobody.
	if to := b.src.Settings.Transitions["finished"]; to != "" && !b.src.Settings.Projection.Disabled {
		out["finished_status"] = to
	}
	return out, nil
}

// AuthorView says who wrote an issue or a comment when they are outside the
// team: their kind, in the service's words, and whether the entry admits it.
type AuthorView struct {
	Kind        string `json:"author_kind,omitempty"`
	Outside     bool   `json:"outside_organisation,omitempty"`
	NotAdmitted bool   `json:"not_admitted,omitempty"`
}

// author is the view of an author on svc's tracker, whose entry admits admits. When the connection's own account can't be
// read now, one outside the team is shown as that rather than failing the
// read, since a thread can be read again.
func author(ctx context.Context, svc Service, admits func(kind string) bool, id, kind string) AuthorView {
	if k, err := outsider(ctx, svc, id, kind); err == nil {
		kind = k
	}
	return AuthorView{Kind: kind, Outside: kind != "", NotAdmitted: !admits(kind)}
}

type commentView struct {
	ID     string `json:"id"`
	Author string `json:"author,omitempty"`
	AuthorView
	Agent string `json:"agent,omitempty"`
	Bot   bool   `json:"bot,omitempty"`
	At    string `json:"at,omitempty"`
	URL   string `json:"url,omitempty"`
	Body  string `json:"body"`
}

type issueViewInput struct {
	Key     string `json:"key,omitempty" doc:"the issue to read, such as ABC-123; defaults to this Work's own, when it has one"`
	Project string `json:"project,omitempty" doc:"another Open Conduit project (its ID or name) whose tracker the issue is in; this project must be allowed to read there"`
}

func (t *Tools) issueView(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in issueViewInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	at, err := t.target(ctx, b, in.Project, in.Key, true, false)
	if err != nil {
		return nil, err
	}
	key, svc := at.key, at.src.Service
	admits, err := t.admits(ctx, at.src)
	if err != nil {
		return nil, err
	}
	i, err := svc.Issue(ctx, key)
	if err != nil {
		return nil, err
	}
	comments, err := svc.Comments(ctx, key)
	if err != nil {
		return nil, err
	}
	state := "open"
	if !i.Open {
		state = "closed"
	}
	views := []commentView{}
	for _, c := range comments {
		v := commentView{ID: c.ID, Author: c.Author, AuthorView: author(ctx, svc, admits, c.AuthorID, c.AuthorKind), Bot: c.Bot, URL: c.URL, Body: strings.TrimSpace(c.Body)}
		if !c.CreatedAt.IsZero() {
			v.At = c.CreatedAt.UTC().Format(time.RFC3339)
		}
		if mark := c.marked(v.Kind); mark != nil {
			v.Agent = "agent"
			if mark.Work != "" {
				v.Agent = "agent on " + mark.Work
			}
		}
		views = append(views, v)
	}
	out := map[string]any{"key": key, "title": i.Title, "url": i.URL, "state": state, "status": i.Status, "author": i.Author,
		"labels": i.Labels, "attrs": i.Attrs, "body": strings.TrimSpace(i.Body), "comments": views,
		"reply": fmt.Sprintf("call %s {%s\"body\": …}", t.o.Type+OpIssueComment, at.named(b))}
	if by := author(ctx, svc, admits, i.AuthorID, i.AuthorKind); by.Outside {
		out["author_kind"], out["outside_organisation"] = by.Kind, true
		if by.NotAdmitted {
			out["not_admitted"] = true
		}
	}
	return out, nil
}

// named are the fields a reply to what in is names it with, "" for the Work's
// own issue.
func (in target) named(b *bound) string {
	out := ""
	if in.project != "" {
		out = fmt.Sprintf("\"project\": %q, ", in.project)
	}
	if in.project != "" || in.key != b.issue {
		out += fmt.Sprintf("\"key\": %q, ", in.key)
	}
	return out
}

type issueCommentInput struct {
	Body    string `json:"body" doc:"the comment, in Markdown; must not be empty"`
	Key     string `json:"key,omitempty" doc:"the issue to comment on, such as ABC-123; defaults to this Work's own, when it has one"`
	Project string `json:"project,omitempty" doc:"another Open Conduit project (its ID or name) whose tracker the issue is in; this project must be allowed to file there"`
}

func (t *Tools) issueComment(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in issueCommentInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Body) == "" {
		return nil, refuse("empty_body", "the body is empty")
	}
	at, err := t.target(ctx, b, in.Project, in.Key, true, true)
	if err != nil {
		return nil, err
	}
	intent := Intent{ID: intentID(ctx, b, t.o.Type+OpIssueComment, data), Work: b.work.ID, Issue: at.key, Body: in.Body, Durable: true}
	state, err := at.src.Projector.Deliver(ctx, intent)
	if err != nil && state != StateAttempted && state != StatePending {
		return nil, err
	}
	out := map[string]any{"state": state}
	if id, url, ok, e := at.src.Projector.IntentComment(ctx, intent.ID); e == nil && ok {
		out["state"], out["comment_id"], out["url"] = StatePosted, id, url
		return out, nil
	}
	if at.src.Settings.Projection.DryRun {
		out["state"], out["note"] = "dry_run", "dry run: nothing was posted"
		return out, nil
	}
	out["state"], out["note"] = "pending", t.pendingNote(err)
	return out, nil
}

// pendingNote tells the agent what became of a comment not yet posted, from
// the failure that left it so: a later pass finishes it either way.
func (t *Tools) pendingNote(err error) string {
	var limit *RateLimitError
	switch {
	case errors.As(err, &limit):
		return fmt.Sprintf("the %s rate limit is in force until %s, so the comment isn't posted yet; it will be posted once after that; do not post it again", t.o.Type, limit.Until.UTC().Format(time.RFC3339))
	case errors.Is(err, ErrCredential):
		return fmt.Sprintf("the %s connection's credential could not be used, so the comment isn't posted yet; it will be posted once the credential works; report it as a problem and do not post it again", t.o.Type)
	}
	return "the comment is being confirmed and will appear once; do not post it again"
}

type issueListInput struct {
	Project string `json:"project,omitempty" doc:"another Open Conduit project (its ID or name) whose open issues to list; this Work's project if omitted"`
}

func (t *Tools) issueList(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in issueListInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	at, err := t.target(ctx, b, in.Project, "", false, false)
	if err != nil {
		return nil, err
	}
	type item struct {
		Key     string   `json:"key"`
		Title   string   `json:"title"`
		Status  string   `json:"status,omitempty"`
		Labels  []string `json:"labels"`
		Waiting bool     `json:"waiting,omitempty"`
		URL     string   `json:"url,omitempty"`
	}
	out := []item{}
	cursor := ""
	for pages := 0; pages < 10; pages++ {
		page, err := at.src.Service.ListIssues(ctx, t.o.Now(), cursor)
		if err != nil {
			return nil, err
		}
		for _, i := range page.Issues {
			if i.Open && len(out) < 200 {
				out = append(out, item{Key: i.Key, Title: i.Title, Status: i.Status, Labels: i.Labels, Waiting: i.Waiting, URL: i.URL})
			}
		}
		if page.Next == "" || len(out) >= 200 {
			break
		}
		cursor = page.Next
	}
	return map[string]any{"issues": out}, nil
}

type createRecord struct {
	State string `json:"state"`
	Key   string `json:"key,omitempty"`
	URL   string `json:"url,omitempty"`
}

// issueCreate opens a follow-up issue once per call identity. An ambiguous
// creation (the answer was lost) is never repeated: the agent is told to
// look for it instead. One the tracker refused, or that was never sent, made
// no issue: it is forgotten, and the agent told why, so the call can be made
// again.
type issueCreateInput struct {
	Title   string   `json:"title" doc:"the new issue's title; must not be empty"`
	Body    string   `json:"body,omitempty" doc:"the new issue's description, in Markdown"`
	Labels  []string `json:"labels,omitempty" doc:"label names to put on the new issue; Linear skips names it does not have and Jira refuses names with spaces"`
	Project string   `json:"project,omitempty" doc:"another Open Conduit project (its ID or name) to open the issue in; this project must be allowed to file there, and that project's own routes decide whether it is worked"`
}

func (t *Tools) issueCreate(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in issueCreateInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Title) == "" {
		return nil, refuse("empty_title", "the title is empty")
	}
	at, err := t.target(ctx, b, in.Project, "", false, true)
	if err != nil {
		return nil, err
	}
	if at.src.Settings.Projection.DryRun {
		return map[string]any{"state": "dry_run", "note": "dry run: nothing was created"}, nil
	}
	ns, key := t.o.Type+".tools."+digest(at.src.Settings.Namespace)[:16], "create/"+digest(intentID(ctx, b, t.o.Type+OpIssueCreate, data))[:40]
	var rec createRecord
	err = t.o.Store.Transact(ctx, storage.Guard{Now: t.o.Now()}, func(tx storage.Tx) error {
		rec = createRecord{}
		raw, err := tx.Get(ns, key)
		if err == nil {
			return json.Unmarshal(raw, &rec)
		}
		if !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		if err := t.opened(tx, b, at, key, in.Title, Issue{}); err != nil {
			return err
		}
		rec = createRecord{State: StateAttempted}
		raw, _ = json.Marshal(rec)
		rec.State = ""
		return tx.Put(ns, key, raw)
	})
	if err != nil {
		return nil, err
	}
	switch rec.State {
	case StatePosted:
		return map[string]any{"state": StatePosted, "key": rec.Key, "url": rec.URL}, nil
	case StateAttempted:
		return nil, refuse("creation_uncertain", "an earlier identical call may already have created this issue; list the issues to find it rather than creating it again")
	}
	issue, err := at.src.Service.CreateIssue(ctx, NewIssue{Title: in.Title, Body: in.Body, Labels: in.Labels})
	if err != nil {
		if !Refused(err) && !Unsent(err) {
			return nil, refuse("creation_uncertain", "%s's answer was lost, so this issue may have been created; list the issues to find it rather than creating it again", t.o.Type)
		}
		if e := t.o.Store.Transact(context.WithoutCancel(ctx), storage.Guard{Now: t.o.Now()}, func(tx storage.Tx) error { return tx.Delete(ns, key) }); e != nil {
			return nil, e
		}
		return nil, err
	}
	done := createRecord{State: StatePosted, Key: issue.Key, URL: issue.URL}
	if err := t.o.Store.Transact(ctx, storage.Guard{Now: t.o.Now()}, func(tx storage.Tx) error {
		if err := t.opened(tx, b, at, key, in.Title, issue); err != nil {
			return err
		}
		raw, _ := json.Marshal(done)
		return tx.Put(ns, key, raw)
	}); err != nil {
		return nil, err
	}
	return map[string]any{"state": StatePosted, "key": issue.Key, "url": issue.URL}, nil
}
