package jira

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/extensions/tracker"
)

// MarkProperty is the comment entity property that marks an agent's comment.
const MarkProperty = "open-conduit"

// formerMarkProperty is the key Open Conduit wrote its mark under before
// MarkProperty, still read so the comments it posted then stay its own (and
// an intent attempted across the change is found by its mark, not reposted).
const formerMarkProperty = "open-supervisor"

// MarkValue is the property's value.
type MarkValue struct {
	Agent  bool   `json:"agent"`
	Work   string `json:"work,omitempty"`
	Intent string `json:"intent,omitempty"`
}

// ClientOptions tune a Client.
type ClientOptions struct {
	HTTP *http.Client
	Now  func() time.Time
	// DryRun makes every write a no-op (reads still go to Jira).
	DryRun bool
}

// Client is a Jira site bound to one entry's projects. It implements
// tracker.Service.
type Client struct {
	conn     ConnectionConfig
	s        Settings
	api      *tracker.JSONClient
	cred     *tracker.Credential
	now      func() time.Time
	dryRun   bool
	refRe    *regexp.Regexp
	pageSize int

	account tracker.AccountMemo

	mu       sync.Mutex
	statuses map[string]rawStatus // by id
	// notThere is when leadsHere last found that a name doesn't lead to a
	// status.
	notThere map[string]time.Time
}

var _ tracker.Service = (*Client)(nil)

// NewClient binds a connection to an entry.
func NewClient(conn ConnectionConfig, s Settings, secrets tracker.SecretFunc, o ClientOptions) (*Client, error) {
	if len(s.Projects) == 0 {
		return nil, errors.New("jira client: no projects")
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	quoted := make([]string, len(s.Projects))
	for i, p := range s.Projects {
		quoted[i] = regexp.QuoteMeta(p)
	}
	c := &Client{conn: conn, s: s, now: o.Now, dryRun: o.DryRun, pageSize: 50,
		cred:  &tracker.Credential{Name: SecretToken, Secrets: secrets},
		refRe: regexp.MustCompile(`(?i)\b(?:` + strings.Join(quoted, "|") + `)-\d+\b`)}
	c.api = &tracker.JSONClient{HTTP: o.HTTP, Now: o.Now, UserAgent: "open-conduit", Explain: explain, OnUnauthorized: c.cred.Invalidate,
		Auth: func(ctx context.Context, r *http.Request) error {
			token, err := c.cred.Get(ctx)
			if err != nil {
				return err
			}
			if conn.Auth == "bearer" {
				r.Header.Set("Authorization", "Bearer "+token)
			} else {
				r.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(conn.Email+":"+token)))
			}
			return nil
		}}
	return c, nil
}

func (c *Client) url(path string) string { return c.conn.BaseURL + "/" + strings.TrimPrefix(path, "/") }

// explain is Jira's account of a refusal: its error messages, then what is
// wrong with each field.
func explain(body []byte) string {
	var e struct {
		Messages []string          `json:"errorMessages"`
		Errors   map[string]string `json:"errors"`
	}
	_ = json.Unmarshal(body, &e)
	parts := e.Messages
	for _, field := range slices.Sorted(maps.Keys(e.Errors)) {
		parts = append(parts, field+": "+e.Errors[field])
	}
	return tracker.Reason(parts...)
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	_, err := c.api.Do(ctx, method, c.url(path), in, out)
	return err
}

// Verify reads the signed-in account.
func (c *Client) Verify(ctx context.Context) (string, error) {
	var me struct {
		DisplayName string `json:"displayName"`
	}
	if err := c.do(ctx, http.MethodGet, "rest/api/2/myself", nil, &me); err != nil {
		return "", err
	}
	return "signed in as " + me.DisplayName, nil
}

// Account is the signed-in account, as authorID gives it.
func (c *Client) Account(ctx context.Context) (string, error) {
	return c.account.Get(c.now(), func() (string, error) {
		var me rawUser
		err := c.do(ctx, http.MethodGet, "rest/api/2/myself", nil, &me)
		return me.id(), err
	})
}

// Owns reports whether an issue key is in one of the entry's projects.
func (c *Client) Owns(key string) bool {
	for _, p := range c.s.Projects {
		if strings.HasPrefix(strings.ToUpper(key), p+"-") {
			return true
		}
	}
	return false
}

// IssueURL is the issue's page.
func (c *Client) IssueURL(key string) string { return c.conn.BaseURL + "/browse/" + key }

// RefFor is how a PR refers to the issue (refFor).
func (c *Client) RefFor(key string) string { return refFor(key) }

// refFor is the key itself: Jira links a PR that mentions it.
func refFor(key string) string { return key }

// RefsIn returns the entry's issue keys a text mentions.
func (c *Client) RefsIn(text string) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range c.refRe.FindAllString(text, -1) {
		k := strings.ToUpper(m)
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	return out
}

// ProjectJQL selects the entry's projects.
func (c *Client) ProjectJQL() string {
	if len(c.s.Projects) == 1 {
		return fmt.Sprintf("project = %q", c.s.Projects[0])
	}
	q := make([]string, len(c.s.Projects))
	for i, p := range c.s.Projects {
		q[i] = fmt.Sprintf("%q", p)
	}
	return "project in (" + strings.Join(q, ", ") + ")"
}

// ---- issues ---------------------------------------------------------------

type rawUser struct {
	AccountID    string `json:"accountId"`
	Name         string `json:"name"`
	Key          string `json:"key"`
	EmailAddress string `json:"emailAddress"`
	DisplayName  string `json:"displayName"`
	AccountType  string `json:"accountType"`
}

// id is the account's ID on Cloud, and its key or name on Data Center.
func (u rawUser) id() string {
	for _, id := range []string{u.AccountID, u.Key, u.Name} {
		if id != "" {
			return id
		}
	}
	return ""
}

// Kinds of author, as a user's accountType has them.
const (
	KindAtlassian = "atlassian"
	KindCustomer  = "customer"
	KindApp       = "app"
)

// authorKinds are what admit.authors may name.
func authorKinds() tracker.AuthorKinds {
	return tracker.AuthorKinds{Own: KindAtlassian, Outside: []string{KindCustomer, KindApp}}
}

// author is who wrote something: their account and, when Jira says they are a
// service desk's customer or an app, that. Data Center gives no account type,
// and an account that agent_account names is the operator's own.
func (c *Client) author(u *rawUser) (name, id, kind string, agents bool) {
	if u == nil {
		return "", "", "", false
	}
	a := c.conn.AgentAccount
	agents = a != "" && (a == u.AccountID || a == u.Name || a == u.Key || strings.EqualFold(a, u.EmailAddress))
	if !agents && (u.AccountType == KindCustomer || u.AccountType == KindApp) {
		kind = u.AccountType
	}
	return u.DisplayName, u.id(), kind, agents
}

type rawStatus struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	StatusCategory struct {
		Key string `json:"key"`
	} `json:"statusCategory"`
}

type rawNamed struct {
	Key  string `json:"key"`
	Name string `json:"name"`
}

type rawFields struct {
	Summary     string     `json:"summary"`
	Description string     `json:"description"`
	Labels      []string   `json:"labels"`
	Status      rawStatus  `json:"status"`
	Created     string     `json:"created"`
	Updated     string     `json:"updated"`
	Reporter    *rawUser   `json:"reporter"`
	Assignee    *rawUser   `json:"assignee"`
	Project     *rawNamed  `json:"project"`
	IssueType   *rawNamed  `json:"issuetype"`
	Priority    *rawNamed  `json:"priority"`
	Components  []rawNamed `json:"components"`
	FixVersions []rawNamed `json:"fixVersions"`
	Parent      *rawNamed  `json:"parent"`
	Resolution  *rawNamed  `json:"resolution"`
	// all are every field as it came, for the extra ones routes match on.
	all map[string]json.RawMessage
}

// open is false once the status is in the done category or, where the
// category can't be read, once the issue has a resolution.
func (f *rawFields) open() bool {
	if k := f.Status.StatusCategory.Key; k != "" {
		return k != "done"
	}
	return f.Resolution == nil
}

func (f *rawFields) UnmarshalJSON(data []byte) error {
	type plain rawFields
	if err := json.Unmarshal(data, (*plain)(f)); err != nil {
		return err
	}
	return json.Unmarshal(data, &f.all)
}

type rawIssue struct {
	ID        string    `json:"id"`
	Key       string    `json:"key"`
	Fields    rawFields `json:"fields"`
	Changelog *struct {
		Histories []rawHistory `json:"histories"`
		Total     int          `json:"total"`
	} `json:"changelog"`
}

type rawHistory struct {
	Created string    `json:"created"`
	Changes []rawItem `json:"items"`
}

type rawItem struct {
	Field      string `json:"field"`
	From       string `json:"from"`
	FromString string `json:"fromString"`
	To         string `json:"to"`
	ToString   string `json:"toString"`
}

const issueFields = "summary,labels,status,created,updated,description,reporter,assignee,project,issuetype,priority,components,fixVersions,parent,resolution"

func (c *Client) fields() []string { return append(strings.Split(issueFields, ","), c.s.Fields...) }

func parseTime(s string) time.Time {
	for _, l := range []string{"2006-01-02T15:04:05.000-0700", "2006-01-02T15:04:05-0700", time.RFC3339Nano} {
		if t, err := time.Parse(l, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// flatten reads a field's value as strings: a string or number as it is, an
// option or user by its value or name, a list as each of its items.
func flatten(raw json.RawMessage) []string {
	var v any
	if len(raw) == 0 || json.Unmarshal(raw, &v) != nil {
		return nil
	}
	var out []string
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case string:
			out = append(out, x)
		case float64:
			out = append(out, strconv.FormatFloat(x, 'f', -1, 64))
		case bool:
			out = append(out, strconv.FormatBool(x))
		case []any:
			for _, y := range x {
				walk(y)
			}
		case map[string]any:
			for _, k := range []string{"value", "name", "key", "displayName"} {
				if s, ok := x[k].(string); ok && s != "" {
					out = append(out, s)
					return
				}
			}
		}
	}
	walk(v)
	return out
}

func (c *Client) issue(r rawIssue) tracker.Issue {
	f := r.Fields
	i := tracker.Issue{Key: strings.ToUpper(r.Key), ID: r.ID, Title: f.Summary, Body: ToMarkdown(f.Description), URL: c.IssueURL(r.Key),
		Labels: f.Labels, Open: f.open(), Status: f.Status.Name,
		CreatedAt: parseTime(f.Created), UpdatedAt: parseTime(f.Updated), Attrs: map[string][]string{}}
	set := func(name string, vs ...string) {
		for _, v := range vs {
			if v != "" {
				i.Attrs[name] = append(i.Attrs[name], v)
			}
		}
	}
	var agents bool
	if i.Author, i.AuthorID, i.AuthorKind, agents = c.author(f.Reporter); !agents && i.AuthorKind != KindApp {
		i.PersonID = i.AuthorID
	}
	if f.Project != nil {
		set("project", f.Project.Key, f.Project.Name)
	}
	if f.IssueType != nil {
		set("issuetype", f.IssueType.Name)
	}
	if f.Priority != nil {
		set("priority", f.Priority.Name)
	}
	if f.Assignee != nil {
		set("assignee", f.Assignee.DisplayName, f.Assignee.EmailAddress)
	}
	if f.Parent != nil {
		set("parent", f.Parent.Key)
	}
	for _, x := range f.Components {
		set("components", x.Name)
	}
	for _, v := range f.FixVersions {
		set("fixversions", v.Name)
	}
	for _, id := range c.s.Fields {
		set(strings.ToLower(id), flatten(f.all[id])...)
	}
	return i
}

func (c *Client) query(closedSince time.Time) string {
	minutes := int(math.Ceil(c.now().Sub(closedSince).Minutes()))
	if minutes < 1 {
		minutes = 1
	}
	q := c.ProjectJQL() + fmt.Sprintf(" AND (statusCategory != Done OR updated >= -%dm)", minutes)
	if c.s.JQL != "" {
		q += " AND (" + c.s.JQL + ")"
	}
	return q + " ORDER BY created ASC, key ASC"
}

// ListIssues lists the projects' issues in creation order: open ones and
// those updated since closedSince. It uses the enhanced search (Cloud,
// token pages) and falls back to the classic search (offsets) when the site
// has no enhanced search.
func (c *Client) ListIssues(ctx context.Context, closedSince time.Time, cursor string) (tracker.IssuePage, error) {
	body := map[string]any{"jql": c.query(closedSince), "fields": c.fields(), "maxResults": c.pageSize}
	var raw []rawIssue
	next := ""
	switch {
	case cursor == "" || strings.HasPrefix(cursor, "t:"):
		if token := strings.TrimPrefix(cursor, "t:"); token != "" {
			body["nextPageToken"] = token
		}
		var page struct {
			Issues        []rawIssue `json:"issues"`
			NextPageToken string     `json:"nextPageToken"`
			IsLast        bool       `json:"isLast"`
		}
		err := c.do(ctx, http.MethodPost, "rest/api/2/search/jql", body, &page)
		if errors.Is(err, tracker.ErrNotFound) && cursor == "" {
			return c.ListIssues(ctx, closedSince, "s:0")
		}
		if err != nil {
			return tracker.IssuePage{}, err
		}
		raw = page.Issues
		if !page.IsLast && page.NextPageToken != "" {
			next = "t:" + page.NextPageToken
		}
	case strings.HasPrefix(cursor, "s:"):
		start, err := strconv.Atoi(strings.TrimPrefix(cursor, "s:"))
		if err != nil || start < 0 {
			return tracker.IssuePage{}, errors.New("jira: invalid cursor")
		}
		body["startAt"] = start
		var page struct {
			Issues []rawIssue `json:"issues"`
			Total  int        `json:"total"`
		}
		if err := c.do(ctx, http.MethodPost, "rest/api/2/search", body, &page); err != nil {
			return tracker.IssuePage{}, err
		}
		raw = page.Issues
		if end := start + len(page.Issues); len(page.Issues) > 0 && end < page.Total {
			next = "s:" + strconv.Itoa(end)
		}
	default:
		return tracker.IssuePage{}, errors.New("jira: invalid cursor")
	}
	out := tracker.IssuePage{Next: next}
	for _, r := range raw {
		out.Issues = append(out.Issues, c.issue(r))
	}
	return out, nil
}

// Issue reads one issue.
func (c *Client) Issue(ctx context.Context, key string) (tracker.Issue, error) {
	var r rawIssue
	if err := c.do(ctx, http.MethodGet, "rest/api/2/issue/"+url.PathEscape(key)+"?fields="+url.QueryEscape(strings.Join(c.fields(), ",")), nil, &r); err != nil {
		return tracker.Issue{}, err
	}
	if r.Key == "" {
		return tracker.Issue{}, tracker.ErrNotFound
	}
	return c.issue(r), nil
}

// LeftOut is "jql" when the entry's jql doesn't select an open issue. A
// listing puts the jql to Jira (query), and only Jira can judge it, so a
// pushed issue is put to the same search. Jira Cloud's search index runs a
// little behind an issue just changed, unless it is told which to bring up to
// date (reconcileIssues).
func (c *Client) LeftOut(ctx context.Context, i tracker.Issue) (string, error) {
	if c.s.JQL == "" {
		return "", nil
	}
	body := map[string]any{"jql": fmt.Sprintf("key = %q AND (%s)", i.Key, c.s.JQL), "fields": []string{"summary"}, "maxResults": 1}
	var page struct {
		Issues []json.RawMessage `json:"issues"`
	}
	if id, err := strconv.ParseInt(i.ID, 10, 64); err == nil {
		body["reconcileIssues"] = []int64{id}
	}
	if err := c.search(ctx, body, &page); err != nil {
		return "", err
	}
	if len(page.Issues) == 0 {
		return "jql", nil
	}
	return "", nil
}

// search reads a search's first page, from the classic search when the site
// has no enhanced one (Data Center), as ListIssues does.
func (c *Client) search(ctx context.Context, body map[string]any, page any) error {
	err := c.do(ctx, http.MethodPost, "rest/api/2/search/jql", body, page)
	if errors.Is(err, tracker.ErrNotFound) {
		delete(body, "reconcileIssues")
		err = c.do(ctx, http.MethodPost, "rest/api/2/search", body, page)
	}
	return err
}

// siteStatuses are the site's statuses by id, read once.
func (c *Client) siteStatuses(ctx context.Context) (map[string]rawStatus, error) {
	c.mu.Lock()
	cached := c.statuses
	c.mu.Unlock()
	if cached != nil {
		return cached, nil
	}
	var all []rawStatus
	if err := c.do(ctx, http.MethodGet, "rest/api/2/status", nil, &all); err != nil {
		return nil, err
	}
	m := map[string]rawStatus{}
	for _, s := range all {
		m[s.ID] = s
	}
	c.mu.Lock()
	c.statuses = m
	c.mu.Unlock()
	return m, nil
}

// History reads the issue's whole changelog: every status change out of a
// done-category status (or, without the categories, every time the
// resolution was cleared), and the keys it had in other projects.
func (c *Client) History(ctx context.Context, key string) (tracker.History, error) {
	histories, err := c.changelog(ctx, key)
	if err != nil {
		return tracker.History{}, err
	}
	var out tracker.History
	if len(histories) == 0 {
		return out, nil
	}
	statuses, statusErr := c.siteStatuses(ctx)
	closed := func(id string) bool { return statuses[id].StatusCategory.Key == "done" }
	for _, h := range histories {
		at, to := parseTime(h.Created), ""
		for _, it := range h.Changes {
			if it.Field == "status" {
				// By its id where that can be told: the issue itself gives the
				// status's name now, and the changelog the one it had then.
				if to = statuses[it.To].Name; to == "" {
					to = it.ToString
				}
			}
		}
		for _, it := range h.Changes {
			reopen := false
			switch {
			case strings.EqualFold(it.Field, "key") && it.FromString != "":
				out.PreviousKeys = append(out.PreviousKeys, strings.ToUpper(it.FromString))
			case statusErr == nil && it.Field == "status":
				reopen = closed(it.From) && !closed(it.To)
			case statusErr != nil && it.Field == "resolution":
				reopen = it.From != "" && it.To == ""
			}
			if reopen && !at.IsZero() {
				out.Reopens = append(out.Reopens, tracker.Reopen{At: at, Status: to})
			}
		}
	}
	sort.Slice(out.Reopens, func(i, j int) bool { return out.Reopens[i].At.Before(out.Reopens[j].At) })
	return out, nil
}

// changelog reads every entry of the issue's changelog. The issue's own
// expansion holds the whole of a short one, and on Data Center of any; when
// it says it left some out, the changelog is read a page at a time.
func (c *Client) changelog(ctx context.Context, key string) ([]rawHistory, error) {
	path := "rest/api/2/issue/" + url.PathEscape(key)
	var r rawIssue
	if err := c.do(ctx, http.MethodGet, path+"?fields=status&expand=changelog", nil, &r); err != nil {
		return nil, err
	}
	if r.Changelog == nil {
		return nil, nil
	}
	if len(r.Changelog.Histories) >= r.Changelog.Total {
		return r.Changelog.Histories, nil
	}
	var out []rawHistory
	for n := 0; n < 100; n++ {
		var page struct {
			Values []rawHistory `json:"values"`
			Total  int          `json:"total"`
			IsLast bool         `json:"isLast"`
		}
		if err := c.do(ctx, http.MethodGet, fmt.Sprintf("%s/changelog?maxResults=100&startAt=%d", path, len(out)), nil, &page); err != nil {
			return nil, err
		}
		out = append(out, page.Values...)
		if page.IsLast || page.Total > 0 && len(out) >= page.Total {
			return out, nil
		}
		if len(page.Values) == 0 {
			break
		}
	}
	// An unfinished listing is an error, never a short success.
	return nil, errors.New("jira: changelog listing did not finish")
}

// ---- comments ---------------------------------------------------------------

type rawComment struct {
	ID         string   `json:"id"`
	Author     *rawUser `json:"author"`
	Body       string   `json:"body"`
	Created    string   `json:"created"`
	Updated    string   `json:"updated"`
	Properties []struct {
		Key   string          `json:"key"`
		Value json.RawMessage `json:"value"`
	} `json:"properties"`
}

func (c *Client) comment(key string, r rawComment) tracker.Comment {
	out := tracker.Comment{ID: r.ID, Body: ToMarkdown(r.Body), URL: c.IssueURL(key) + "?focusedCommentId=" + r.ID,
		CreatedAt: parseTime(r.Created), UpdatedAt: parseTime(r.Updated)}
	var agents bool
	if out.Author, out.AuthorID, out.AuthorKind, agents = c.author(r.Author); agents {
		out.Agent = &tracker.Agent{}
	}
	out.Bot = r.Author != nil && r.Author.AccountType == KindApp
	for _, p := range r.Properties {
		if p.Key != MarkProperty && p.Key != formerMarkProperty {
			continue
		}
		var v MarkValue
		if json.Unmarshal(p.Value, &v) == nil && v.Agent {
			out.Agent = &tracker.Agent{Work: v.Work, Intent: v.Intent}
		}
	}
	return out
}

// Comments lists every comment on the issue, oldest first.
func (c *Client) Comments(ctx context.Context, key string) ([]tracker.Comment, error) {
	var out []tracker.Comment
	for start := 0; start < 10000; {
		var page struct {
			Comments []rawComment `json:"comments"`
			Total    int          `json:"total"`
		}
		path := fmt.Sprintf("rest/api/2/issue/%s/comment?expand=properties&orderBy=created&maxResults=100&startAt=%d", url.PathEscape(key), start)
		if err := c.do(ctx, http.MethodGet, path, nil, &page); err != nil {
			return nil, err
		}
		for _, r := range page.Comments {
			out = append(out, c.comment(key, r))
		}
		start += len(page.Comments)
		if len(page.Comments) == 0 || start >= page.Total {
			sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
			return out, nil
		}
	}
	return nil, errors.New("jira: comment listing did not finish")
}

// ReadComment reads one comment (Jira deliveries leave out its properties).
func (c *Client) ReadComment(ctx context.Context, ref tracker.CommentRef) (string, tracker.Comment, error) {
	if ref.Issue == "" {
		return "", tracker.Comment{}, tracker.ErrNotFound
	}
	var r rawComment
	path := "rest/api/2/issue/" + url.PathEscape(ref.Issue) + "/comment/" + url.PathEscape(ref.ID) + "?expand=properties"
	if err := c.do(ctx, http.MethodGet, path, nil, &r); err != nil {
		return "", tracker.Comment{}, err
	}
	return strings.ToUpper(ref.Issue), c.comment(ref.Issue, r), nil
}

// PostComment posts on the issue with the property that marks it as an agent's.
func (c *Client) PostComment(ctx context.Context, key, body string, m tracker.Mark) (tracker.Posted, error) {
	if c.dryRun {
		return tracker.Posted{}, nil
	}
	req := map[string]any{
		"body":       ToWiki(body),
		"properties": []map[string]any{{"key": MarkProperty, "value": MarkValue{Agent: true, Work: m.Work, Intent: m.Intent}}},
	}
	var r rawComment
	if err := c.do(ctx, http.MethodPost, "rest/api/2/issue/"+url.PathEscape(key)+"/comment", req, &r); err != nil {
		return tracker.Posted{}, err
	}
	if r.ID == "" {
		return tracker.Posted{}, errors.New("jira: the comment was not confirmed")
	}
	return tracker.Posted{ID: r.ID, URL: c.IssueURL(key) + "?focusedCommentId=" + r.ID}, nil
}

// CreateIssue opens a Task in the entry's first project.
func (c *Client) CreateIssue(ctx context.Context, n tracker.NewIssue) (tracker.Issue, error) {
	if c.dryRun {
		return tracker.Issue{}, nil
	}
	for _, l := range n.Labels {
		if strings.ContainsAny(l, " \t") {
			return tracker.Issue{}, &tracker.RefusedError{Message: "labels cannot contain spaces"}
		}
	}
	fields := map[string]any{"project": map[string]string{"key": c.s.Projects[0]}, "summary": n.Title,
		"description": ToWiki(n.Body), "issuetype": map[string]string{"name": "Task"}}
	if len(n.Labels) > 0 {
		fields["labels"] = n.Labels
	}
	var r struct {
		Key string `json:"key"`
	}
	if err := c.do(ctx, http.MethodPost, "rest/api/2/issue", map[string]any{"fields": fields}, &r); err != nil {
		return tracker.Issue{}, err
	}
	if r.Key == "" {
		return tracker.Issue{}, errors.New("jira: the issue was not confirmed")
	}
	return tracker.Issue{Key: r.Key, Title: n.Title, Body: n.Body, URL: c.IssueURL(r.Key), Labels: n.Labels, Open: true}, nil
}

// ---- labels and workflow ------------------------------------------------------

// ErrLabelSpace means a label contains a space, which Jira labels cannot.
var ErrLabelSpace = errors.New("jira: labels cannot contain spaces")

// EditLabels adds and removes labels in one update (Jira labels exist once used).
func (c *Client) EditLabels(ctx context.Context, key string, add, remove []string) error {
	var ops []map[string]string
	for _, l := range add {
		if strings.ContainsAny(l, " \t") {
			return ErrLabelSpace
		}
		ops = append(ops, map[string]string{"add": l})
	}
	for _, l := range remove {
		if strings.ContainsAny(l, " \t") {
			return ErrLabelSpace
		}
		ops = append(ops, map[string]string{"remove": l})
	}
	if len(ops) == 0 || c.dryRun {
		return nil
	}
	return c.do(ctx, http.MethodPut, "rest/api/2/issue/"+url.PathEscape(key), map[string]any{"update": map[string]any{"labels": ops}}, nil)
}

// ErrNoTransition means the issue's workflow offers no transition to the status.
var ErrNoTransition = fmt.Errorf("jira: no transition to that status from here: %w", tracker.ErrNoStatus)

type rawTransition struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	To   struct {
		Name string `json:"name"`
	} `json:"to"`
}

func transitionsPath(key string) string {
	return "rest/api/2/issue/" + url.PathEscape(key) + "/transitions"
}

// transitions are the moves Jira offers an issue from the status it is in.
func (c *Client) transitions(ctx context.Context, key string) ([]rawTransition, error) {
	var res struct {
		Transitions []rawTransition `json:"transitions"`
	}
	err := c.do(ctx, http.MethodGet, transitionsPath(key), nil, &res)
	return res.Transitions, err
}

// Transition moves the issue to the named status (by the transition's target
// status first, else by the transition's own name).
func (c *Client) Transition(ctx context.Context, key, status string, record func(string) error) error {
	if status == "" || c.dryRun {
		return nil
	}
	offered, err := c.transitions(ctx, key)
	if err != nil {
		return err
	}
	id, lands := "", ""
	for _, tr := range offered {
		if strings.EqualFold(tr.To.Name, status) {
			id, lands = tr.ID, tr.To.Name
			break
		}
	}
	if id == "" {
		for _, tr := range offered {
			if strings.EqualFold(tr.Name, status) {
				id, lands = tr.ID, tr.To.Name
				break
			}
		}
	}
	if id == "" {
		here, err := c.leadsHere(ctx, key, status)
		if err != nil {
			return err
		}
		if here {
			return tracker.ErrThere
		}
		return ErrNoTransition
	}
	if err := record(lands); err != nil {
		return err
	}
	return c.do(ctx, http.MethodPost, transitionsPath(key), map[string]any{"transition": map[string]string{"id": id}}, nil)
}

// askAgain is how long leadsHere keeps the answer that a name doesn't lead to
// a status: a move that fails is tried again every few seconds.
const askAgain = 15 * time.Minute

// leadsHere reports whether name is a transition that leads to the status the
// issue is already in. Jira lists only the transitions out of an issue's
// current status, and only an administrator can read a workflow, so it asks
// what is offered to issues of the same project and type (which share a
// workflow), one in each other status.
func (c *Client) leadsHere(ctx context.Context, key, name string) (bool, error) {
	type named struct {
		ID   string `json:"id"`
		Key  string `json:"key"`
		Name string `json:"name"`
	}
	type placed struct {
		Key    string `json:"key"`
		Fields struct {
			Project   named `json:"project"`
			IssueType named `json:"issuetype"`
			Status    named `json:"status"`
		} `json:"fields"`
	}
	var issue placed
	if err := c.do(ctx, http.MethodGet, "rest/api/2/issue/"+url.PathEscape(key)+"?fields=project,issuetype,status", nil, &issue); err != nil {
		return false, err
	}
	project, kind, status := issue.Fields.Project.Key, issue.Fields.IssueType.ID, issue.Fields.Status
	if project == "" || kind == "" || status.ID == "" {
		return false, nil
	}
	memo := strings.Join([]string{project, kind, status.ID, strings.ToLower(name)}, "\x00")
	c.mu.Lock()
	asked, known := c.notThere[memo]
	c.mu.Unlock()
	if known && c.now().Sub(asked) < askAgain {
		return false, nil
	}
	tried := []string{status.ID}
	for more := true; more; {
		var page struct {
			Issues []placed `json:"issues"`
		}
		jql := fmt.Sprintf("project = %q AND issuetype = %s AND status not in (%s) ORDER BY updated DESC", project, kind, strings.Join(tried, ", "))
		if err := c.search(ctx, map[string]any{"jql": jql, "fields": []string{"status"}, "maxResults": c.pageSize}, &page); err != nil {
			return false, err
		}
		more = false
		for _, other := range page.Issues {
			from := other.Fields.Status.ID
			if from == "" || slices.Contains(tried, from) {
				continue
			}
			tried, more = append(tried, from), true
			offered, err := c.transitions(ctx, other.Key)
			if errors.Is(err, tracker.ErrNotFound) {
				continue // deleted since
			}
			if err != nil {
				return false, err
			}
			for _, tr := range offered {
				if strings.EqualFold(tr.Name, name) && strings.EqualFold(tr.To.Name, status.Name) {
					return true, nil
				}
			}
		}
	}
	c.mu.Lock()
	if c.notThere == nil {
		c.notThere = map[string]time.Time{}
	}
	c.notThere[memo] = c.now()
	c.mu.Unlock()
	return false, nil
}

// ---- webhooks -----------------------------------------------------------------

// ErrHookPermission means only a Jira administrator can register the webhook:
// add it by hand (System → WebHooks) or rely on reconcile.
var ErrHookPermission = errors.New("jira: only an administrator can register webhooks")

// EnsureWebhook registers the projects' hook through the admin API,
// updating the one already at hookURL rather than adding another.
func (c *Client) EnsureWebhook(ctx context.Context, hookURL, secret, existing string) (string, error) {
	body := map[string]any{
		"name":        "open-conduit " + strings.Join(c.s.Projects, ","),
		"url":         hookURL,
		"events":      []string{"jira:issue_created", "jira:issue_updated", "comment_created", "comment_updated"},
		"filters":     map[string]string{"issue-related-events-section": c.ProjectJQL()},
		"secret":      secret,
		"excludeBody": false,
	}
	if c.dryRun {
		if existing == "" {
			existing = "dry-run"
		}
		return existing, nil
	}
	var res struct {
		Self string `json:"self"`
	}
	manual := func(err error) error {
		if errors.Is(err, tracker.ErrCredential) || tracker.IsStatus(err, http.StatusForbidden) {
			return ErrHookPermission
		}
		return err
	}
	update := func(id string) (bool, error) {
		err := c.do(ctx, http.MethodPut, "rest/webhooks/1.0/webhook/"+url.PathEscape(id), body, &res)
		if err == nil || errors.Is(err, tracker.ErrNotFound) {
			return err == nil, nil
		}
		// Only a hook that is gone is replaced; any other failure would leave the old one behind.
		return false, manual(err)
	}
	if existing != "" {
		if ok, err := update(existing); ok || err != nil {
			return existing, err
		}
	}
	// No hook known, or the known one gone: adopt the one already at the
	// URL (an earlier run's, or one made by hand), so a restart never adds
	// a second.
	var hooks []struct {
		Self string `json:"self"`
		URL  string `json:"url"`
	}
	if err := c.do(ctx, http.MethodGet, "rest/webhooks/1.0/webhook", nil, &hooks); err != nil {
		return "", manual(err)
	}
	for _, h := range hooks {
		id := h.Self[strings.LastIndex(h.Self, "/")+1:]
		if h.URL != hookURL || id == "" || id == existing {
			continue
		}
		if ok, err := update(id); ok || err != nil {
			return id, err
		}
	}
	if err := c.do(ctx, http.MethodPost, "rest/webhooks/1.0/webhook", body, &res); err != nil {
		return "", manual(err)
	}
	id := res.Self[strings.LastIndex(res.Self, "/")+1:]
	if id == "" {
		return "", errors.New("jira: the webhook was registered without an id")
	}
	return id, nil
}

var deliveryID = regexp.MustCompile(`^[A-Za-z0-9-]{1,128}$`)

// SignatureHeader is the header Jira signs a delivery in.
func (c *Client) SignatureHeader() string { return "X-Hub-Signature" }

// ParseHook checks the delivery's signature (X-Hub-Signature, HMAC-SHA256)
// and says what it is about. An unsigned delivery is
// refused: reconcile recovers whatever it would have reported.
func (c *Client) ParseHook(h http.Header, body []byte, secret string, _ time.Time) (tracker.Hook, error) {
	if !tracker.VerifyHMAC(secret, body, h.Get(c.SignatureHeader())) {
		return tracker.Hook{}, tracker.ErrSignature
	}
	var p struct {
		WebhookEvent string `json:"webhookEvent"`
		Issue        *struct {
			Key string `json:"key"`
		} `json:"issue"`
		Comment *struct {
			ID string `json:"id"`
		} `json:"comment"`
	}
	if err := json.Unmarshal(body, &p); err != nil {
		return tracker.Hook{}, errors.New("jira: a delivery that isn't JSON")
	}
	hook := tracker.Hook{Event: p.WebhookEvent}
	if id := h.Get("X-Atlassian-Webhook-Identifier"); deliveryID.MatchString(id) {
		hook.ID = id
	} else {
		hook.ID = tracker.Digest(string(body))[:32]
	}
	if p.Issue == nil || !c.Owns(p.Issue.Key) {
		return hook, nil
	}
	key := strings.ToUpper(p.Issue.Key)
	switch p.WebhookEvent {
	case "jira:issue_created", "jira:issue_updated":
		hook.Issues = []string{key}
	case "comment_created", "comment_updated":
		if p.Comment != nil && p.Comment.ID != "" {
			hook.Comments = []tracker.CommentRef{{Issue: key, ID: p.Comment.ID}}
		}
	}
	return hook, nil
}

// PausedUntil reports a rate limit in force (doctor).
func (c *Client) PausedUntil() (time.Time, bool) { return c.api.PausedUntil() }
