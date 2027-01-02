package tracker

import (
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
// and acts only on that Work's issue (or the entry's issues). Comments go
// through the projector's durable intents, so a retried call never posts
// twice.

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
		{Name: typ + OpContext, Summary: "Show the tracker, this Work's issue and its URL, the branch to push, how a PR refers to the issue, the status finishing moves the issue to and where the rules are.",
			Input: extension.InputSchema[struct{}]()},
		{Name: typ + OpIssueView, Summary: "Read an issue with its status, labels and every comment, saying which are by people outside the organisation; this Work's issue unless another is named.",
			Input: extension.InputSchema[issueViewInput]()},
		{Name: typ + OpIssueComment, Summary: "Comment on this Work's issue, or another issue of the same tracker; a retried call never posts twice.",
			Input: extension.InputSchema[issueCommentInput]()},
		{Name: typ + OpIssueList, Summary: "List the open issues of this tracker entry (up to 200), to check for one before opening another.",
			Input: extension.InputSchema[struct{}]()},
		{Name: typ + OpIssueCreate, Summary: "Open a follow-up issue in the tracker; a retried call never opens it twice.",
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
	// Opened declares an issue an agent opened to the host, in the transaction
	// that records it (inproc.Host.OpenedInTx). Nil declares nothing.
	Opened func(tx storage.Tx, o extension.Opened) error
}

// opened declares the issue a call opens: as it is asked for, when its key isn't
// known yet, and again once it is. An issue may start Work in any entry that
// reads its project, so each one's key for it is declared.
func (t *Tools) opened(tx storage.Tx, b *bound, id, title string, issue Issue) error {
	if t.o.Opened == nil {
		return nil
	}
	o := extension.Opened{ID: id, WorkID: b.work.ID, ExecutionID: b.a.ExecutionID, ScopeID: domain.ID(b.src.Settings.Scope),
		Display: &domain.WorkDisplay{Title: extension.Clip(title, extension.MaxDisplayTitle), Ref: extension.Clip(issue.Key, extension.MaxDisplayRef)}}
	if issue.Key != "" {
		o.Display.Links = linkTo(issue.Key, issue.URL)
		o.Keys = []domain.CorrelationKey{{Source: b.src.Settings.Namespace, ExternalID: IssueKey(issue.Key, "")}}
		team, _, _ := strings.Cut(issue.Key, "-")
		for _, s := range t.o.Sources() {
			reads := slices.ContainsFunc(s.Settings.Keys, func(k string) bool { return strings.EqualFold(k, team) })
			if s.Settings.Namespace != b.src.Settings.Namespace && reads && len(o.Keys) < extension.MaxOpenedKeys {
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

type bound struct {
	a     extension.Authority
	work  domain.Work
	src   Source
	issue string
	// admits is who the entry admits as the config stands now, which the
	// route reads too, so a view and the route agree about an author.
	admits func(kind string) bool
}

func (t *Tools) bind(ctx context.Context, a extension.Authority) (*bound, error) {
	var w domain.Work
	var scope domain.Scope
	if err := t.o.Store.Transact(ctx, storage.Guard{Now: t.o.Now()}, func(tx storage.Tx) error {
		var err error
		if w, err = tx.Work(a.WorkID); err != nil {
			return err
		}
		scope, err = tx.Scope(w.ScopeID)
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
				admits := s.Settings.Admits
				if now, ok := settingsFor(t.o.Type, scope, k.Source); ok {
					admits = now.Admits
				}
				return &bound{a: a, work: w, src: s, issue: key, admits: admits}, nil
			}
		}
	}
	return nil, refuse("no_issue", "this Work is not a %s issue of a registered entry", t.o.Type)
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

// otherIssue resolves an optional issue key argument within the entry.
func (b *bound) otherIssue(key string) (string, error) {
	if key == "" {
		return b.issue, nil
	}
	key = strings.ToUpper(strings.TrimSpace(key))
	if !ValidKey(key) || !b.src.Service.Owns(key) {
		return "", refuse("not_found", "%s is not an issue of this entry", key)
	}
	return key, nil
}

// Branch is the branch w works on: the executors' `agent/{key}` template, whose
// {key} is the item w is on. So Work that follows other Work on an issue takes
// over what that pushed.
func Branch(w domain.Work) string { return "agent/" + extension.ItemOf(w) }

func (t *Tools) context(_ context.Context, b *bound, data json.RawMessage) (any, error) {
	var in struct{}
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	out := map[string]any{"tracker": t.o.Type, "issue": b.issue, "issue_url": b.src.Service.IssueURL(b.issue),
		"ref": b.src.Service.RefFor(b.issue), "branch": Branch(b.work), "work": string(b.work.ID), "scope": string(b.work.ScopeID),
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

// author is the view of an author. When the connection's own account can't be
// read now, one outside the team is shown as that rather than failing the
// read, since a thread can be read again.
func (b *bound) author(ctx context.Context, id, kind string) AuthorView {
	if k, err := outsider(ctx, b.src.Service, id, kind); err == nil {
		kind = k
	}
	return AuthorView{Kind: kind, Outside: kind != "", NotAdmitted: !b.admits(kind)}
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
	Key string `json:"key,omitempty" doc:"another issue of the same tracker entry to read, such as ABC-123; defaults to this Work's issue"`
}

func (t *Tools) issueView(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in issueViewInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	key, err := b.otherIssue(in.Key)
	if err != nil {
		return nil, err
	}
	i, err := b.src.Service.Issue(ctx, key)
	if err != nil {
		return nil, err
	}
	comments, err := b.src.Service.Comments(ctx, key)
	if err != nil {
		return nil, err
	}
	state := "open"
	if !i.Open {
		state = "closed"
	}
	views := []commentView{}
	for _, c := range comments {
		v := commentView{ID: c.ID, Author: c.Author, AuthorView: b.author(ctx, c.AuthorID, c.AuthorKind), Bot: c.Bot, URL: c.URL, Body: strings.TrimSpace(c.Body)}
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
		"reply": fmt.Sprintf("call %s {\"body\": …}", t.o.Type+OpIssueComment)}
	if by := b.author(ctx, i.AuthorID, i.AuthorKind); by.Outside {
		out["author_kind"], out["outside_organisation"] = by.Kind, true
		if by.NotAdmitted {
			out["not_admitted"] = true
		}
	}
	return out, nil
}

type issueCommentInput struct {
	Body string `json:"body" doc:"the comment, in Markdown; must not be empty"`
	Key  string `json:"key,omitempty" doc:"another issue of the same tracker entry to comment on, such as ABC-123; defaults to this Work's issue"`
}

func (t *Tools) issueComment(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in issueCommentInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Body) == "" {
		return nil, refuse("empty_body", "the body is empty")
	}
	key, err := b.otherIssue(in.Key)
	if err != nil {
		return nil, err
	}
	intent := Intent{ID: intentID(ctx, b, t.o.Type+OpIssueComment, data), Work: b.work.ID, Issue: key, Body: in.Body, Durable: true}
	state, err := b.src.Projector.Deliver(ctx, intent)
	if err != nil && state != StateAttempted && state != StatePending {
		return nil, err
	}
	out := map[string]any{"state": state}
	if id, url, ok, e := b.src.Projector.IntentComment(ctx, intent.ID); e == nil && ok {
		out["state"], out["comment_id"], out["url"] = StatePosted, id, url
		return out, nil
	}
	if b.src.Settings.Projection.DryRun {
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

func (t *Tools) issueList(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in struct{}
	if err := decode(data, &in); err != nil {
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
		page, err := b.src.Service.ListIssues(ctx, t.o.Now(), cursor)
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
	Title  string   `json:"title" doc:"the new issue's title; must not be empty"`
	Body   string   `json:"body,omitempty" doc:"the new issue's description, in Markdown"`
	Labels []string `json:"labels,omitempty" doc:"label names to put on the new issue; Linear skips names it does not have and Jira refuses names with spaces"`
}

func (t *Tools) issueCreate(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in issueCreateInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Title) == "" {
		return nil, refuse("empty_title", "the title is empty")
	}
	if b.src.Settings.Projection.DryRun {
		return map[string]any{"state": "dry_run", "note": "dry run: nothing was created"}, nil
	}
	ns, key := t.o.Type+".tools."+digest(b.src.Settings.Namespace)[:16], "create/"+digest(intentID(ctx, b, t.o.Type+OpIssueCreate, data))[:40]
	var rec createRecord
	err := t.o.Store.Transact(ctx, storage.Guard{Now: t.o.Now()}, func(tx storage.Tx) error {
		rec = createRecord{}
		raw, err := tx.Get(ns, key)
		if err == nil {
			return json.Unmarshal(raw, &rec)
		}
		if !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		if err := t.opened(tx, b, key, in.Title, Issue{}); err != nil {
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
	issue, err := b.src.Service.CreateIssue(ctx, NewIssue{Title: in.Title, Body: in.Body, Labels: in.Labels})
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
		if err := t.opened(tx, b, key, in.Title, issue); err != nil {
			return err
		}
		raw, _ := json.Marshal(done)
		return tx.Put(ns, key, raw)
	}); err != nil {
		return nil, err
	}
	return map[string]any{"state": StatePosted, "key": issue.Key, "url": issue.URL}, nil
}
