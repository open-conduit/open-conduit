// Package jiratest is an in-memory fake of the parts of Jira's REST API v2
// the Jira extension uses (test support only; no real service is ever
// called).
package jiratest

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Status is a workflow status.
type Status struct {
	ID, Name, Category string // category: new, indeterminate, done
}

// Issue is a fake issue.
type Issue struct {
	Key, Summary, Description, Project, Priority, Reporter string
	Labels                                                 []string
	Status                                                 string // status id
	Created, Updated                                       time.Time
	Custom                                                 map[string]any
	// ReporterType is the reporter's accountType ("" leaves it out, as Data
	// Center does).
	ReporterType string
	// Unindexed says the search index hasn't caught up with the issue, so
	// only a search told to reconcile it finds it.
	Unindexed bool
	History   []Change
	// Previous are the keys it had in other projects (MoveProject).
	Previous []string
	reads    int
}

// Change is a status change or, with Key, a move to another project.
type Change struct {
	At       time.Time
	From, To string
	Key      bool
}

// Comment is a fake comment.
type Comment struct {
	ID, Issue, Body, Author string
	App                     bool
	// AuthorType is the author's accountType when it is neither App's nor an
	// ordinary user's ("-" leaves it out).
	AuthorType       string
	Created, Updated time.Time
	Properties       map[string]json.RawMessage
}

// Fake is the fake site.
type Fake struct {
	mu       sync.Mutex
	Server   *httptest.Server
	Email    string
	Token    string
	Now      func() time.Time
	Statuses []Status
	Issues   map[string]*Issue
	Comments []*Comment
	Webhooks map[string]map[string]any
	Calls    map[string]int
	// NoEnhancedSearch answers the enhanced search with 404 (Data Center).
	NoEnhancedSearch bool
	// Global offers an issue the move to the status it is in as well, as a
	// workflow does whose transitions start from any status.
	Global bool
	// NotAdmin refuses the webhook admin API with 403.
	NotAdmin bool
	// NoCategories leaves the status category out of issues and refuses
	// the status list with 403; done-category issues still carry a
	// resolution.
	NoCategories bool
	// ChangelogLimit is how many of the newest changelog entries an issue's
	// expansion holds (0 for all, as on Data Center).
	ChangelogLimit int
	// LoseCommentResponse creates the next comments but answers 502.
	LoseCommentResponse int
	// RefuseWrite turns the next comment or issue creation down with this
	// status (429 with Retry-After) and WriteReason, making nothing.
	RefuseWrite int
	WriteReason string
	// LoseWrite makes the next comment or issue creation but loses the answer.
	LoseWrite bool
	// TooMany answers the next N calls 429 with Retry-After.
	TooMany int
	// Me is the signed-in account's name, whose ID and type its issues and
	// comments carry (default Agent, an ordinary user's).
	Me, MeType string
	seq        int
}

// New starts a fake site with standard statuses.
func New(email, token string) *Fake {
	f := &Fake{Email: email, Token: token, Now: time.Now, Issues: map[string]*Issue{}, Webhooks: map[string]map[string]any{}, Calls: map[string]int{},
		Statuses: []Status{{"1", "To Do", "new"}, {"3", "In Progress", "indeterminate"}, {"4", "In Review", "indeterminate"}, {"10", "Done", "done"}, {"11", "Canceled", "done"}}}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	return f
}

// Close stops the server.
func (f *Fake) Close() { f.Server.Close() }

// HookURLs are the URLs of the webhooks it has, sorted.
func (f *Fake) HookURLs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, h := range f.Webhooks {
		out = append(out, fmt.Sprint(h["url"]))
	}
	sort.Strings(out)
	return out
}

func (f *Fake) status(id string) Status {
	for _, s := range f.Statuses {
		if s.ID == id || s.Name == id {
			return s
		}
	}
	return Status{}
}

// AddIssue adds an issue in a status (by name).
func (f *Fake) AddIssue(key, summary, status string, labels ...string) *Issue {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.Now().UTC()
	project, num, _ := strings.Cut(key, "-")
	n, _ := strconv.Atoi(num)
	i := &Issue{Key: key, Summary: summary, Description: "Fix *this*", Project: project, Priority: "High", Reporter: "Ada",
		Labels: labels, Status: f.status(status).ID, Created: now.Add(time.Duration(n) * time.Millisecond), Updated: now, Custom: map[string]any{}}
	f.Issues[key] = i
	return i
}

// Label adds a label to an issue.
func (f *Fake) Label(key, label string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := f.Issues[key]
	i.Labels, i.Updated = append(slices.Clone(i.Labels), label), f.Now().UTC()
}

// Move changes an issue's status by name, recording history.
func (f *Fake) Move(key, status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := f.Issues[key]
	to := f.status(status).ID
	now := f.Now().UTC()
	i.History = append(i.History, Change{At: now, From: i.Status, To: to})
	i.Status, i.Updated = to, now
}

// MoveProject moves an issue to another project as Jira does: it gets a new
// key, its changelog says so, and it is still found by the keys it had.
func (f *Fake) MoveProject(key, to string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i, now := f.Issues[key], f.Now().UTC()
	delete(f.Issues, key)
	i.Previous = append(i.Previous, key)
	i.History = append(i.History, Change{At: now, From: key, To: to, Key: true})
	i.Key, i.Updated = to, now
	i.Project, _, _ = strings.Cut(to, "-")
	f.Issues[to] = i
	for _, c := range f.Comments {
		if c.Issue == key {
			c.Issue = to
		}
	}
}

// Reads is how often an issue was read by a key of its own, and not in a
// search or for its changelog.
func (f *Fake) Reads(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.find(key).reads
}

// find is the issue with a key, or that had it before a move.
func (f *Fake) find(key string) *Issue {
	if i := f.Issues[key]; i != nil {
		return i
	}
	for _, i := range f.Issues {
		for _, p := range i.Previous {
			if p == key {
				return i
			}
		}
	}
	return nil
}

func (f *Fake) changelogJSON(changes []Change) []any {
	hs := []any{}
	for _, h := range changes {
		if h.Key {
			hs = append(hs, map[string]any{"created": h.At.Format(jiraTime), "items": []any{map[string]any{"field": "Key", "from": nil, "fromString": h.From, "to": nil, "toString": h.To}}})
			continue
		}
		items := []any{map[string]any{"field": "status", "from": h.From, "fromString": f.status(h.From).Name, "to": h.To, "toString": f.status(h.To).Name}}
		// Entering a done-category status sets the resolution; leaving one clears it.
		switch from, to := f.status(h.From).Category == "done", f.status(h.To).Category == "done"; {
		case !from && to:
			items = append(items, map[string]any{"field": "resolution", "from": "", "to": "10000"})
		case from && !to:
			items = append(items, map[string]any{"field": "resolution", "from": "10000", "to": ""})
		}
		hs = append(hs, map[string]any{"created": h.At.Format(jiraTime), "items": items})
	}
	return hs
}

// AddComment adds a comment.
func (f *Fake) AddComment(key, author, body string) *Comment {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.Now().UTC()
	f.seq++
	c := &Comment{ID: strconv.Itoa(10000 + f.seq), Issue: key, Body: body, Author: author, Created: now, Updated: now}
	f.Comments = append(f.Comments, c)
	f.Issues[key].Updated = now
	return c
}

// EditComment changes a comment's body now.
func (f *Fake) EditComment(id string, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.Comments {
		if c.ID == id {
			c.Body, c.Updated = body, f.Now().UTC()
			f.Issues[c.Issue].Updated = c.Updated
		}
	}
}

// Snapshot returns an issue's labels, status name and comments.
func (f *Fake) Snapshot(key string) (labels []string, status string, comments []Comment) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := f.Issues[key]
	labels = append(labels, i.Labels...)
	sort.Strings(labels)
	for _, c := range f.Comments {
		if c.Issue == key {
			comments = append(comments, *c)
		}
	}
	return labels, f.status(i.Status).Name, comments
}

const jiraTime = "2006-01-02T15:04:05.000-0700"

func (f *Fake) me() string {
	if f.Me != "" {
		return f.Me
	}
	return "Agent"
}

func (f *Fake) issueJSON(i *Issue) map[string]any {
	st := f.status(i.Status)
	status := map[string]any{"id": st.ID, "name": st.Name, "statusCategory": map[string]any{"key": st.Category}}
	if f.NoCategories {
		delete(status, "statusCategory")
	}
	var resolution any
	if st.Category == "done" {
		resolution = map[string]any{"name": "Done"}
	}
	reporter := map[string]any{"accountId": "acc-" + strings.ToLower(i.Reporter), "displayName": i.Reporter}
	if i.ReporterType != "" {
		reporter["accountType"] = i.ReporterType
	}
	fields := map[string]any{"summary": i.Summary, "description": i.Description, "labels": i.Labels,
		"status": status, "resolution": resolution,
		"created": i.Created.Format(jiraTime), "updated": i.Updated.Format(jiraTime),
		"reporter": reporter, "project": map[string]any{"key": i.Project, "name": i.Project + " project"},
		"issuetype": map[string]any{"id": "10001", "name": "Task"}, "priority": map[string]any{"name": i.Priority},
		"components": []any{map[string]any{"name": "Web"}}}
	for k, v := range i.Custom {
		fields[k] = v
	}
	return map[string]any{"id": i.id(), "key": i.Key, "fields": fields}
}

func (f *Fake) commentJSON(c *Comment, props bool) map[string]any {
	acct := "atlassian"
	if c.App {
		acct = "app"
	} else if c.AuthorType != "" {
		acct = c.AuthorType
	}
	author := map[string]any{"accountId": "acc-" + strings.ToLower(c.Author), "displayName": c.Author, "accountType": acct}
	if acct == "-" {
		delete(author, "accountType")
	}
	out := map[string]any{"id": c.ID, "body": c.Body, "created": c.Created.Format(jiraTime), "updated": c.Updated.Format(jiraTime),
		"author": author}
	if props {
		var ps []any
		for k, v := range c.Properties {
			ps = append(ps, map[string]any{"key": k, "value": v})
		}
		out["properties"] = ps
	}
	return out
}

var (
	reIssue       = regexp.MustCompile(`^/rest/api/2/issue/([A-Z][A-Z0-9_]*-\d+)$`)
	reComments    = regexp.MustCompile(`^/rest/api/2/issue/([A-Z][A-Z0-9_]*-\d+)/comment$`)
	reComment     = regexp.MustCompile(`^/rest/api/2/issue/([A-Z][A-Z0-9_]*-\d+)/comment/(\d+)$`)
	reTransitions = regexp.MustCompile(`^/rest/api/2/issue/([A-Z][A-Z0-9_]*-\d+)/transitions$`)
	reChangelog   = regexp.MustCompile(`^/rest/api/2/issue/([A-Z][A-Z0-9_]*-\d+)/changelog$`)
	reHook        = regexp.MustCompile(`^/rest/webhooks/1.0/webhook/(.+)$`)
	reProject     = regexp.MustCompile(`project (?:= "([A-Z0-9_]+)"|in \(([^)]*)\))`)
	reUpdated     = regexp.MustCompile(`updated >= -(\d+)m`)
	reKey         = regexp.MustCompile(`^key = "([A-Z0-9_]+-\d+)"`)
	reLabel       = regexp.MustCompile(`labels = ([a-z0-9-]+)`)
	reStatus      = regexp.MustCompile(`status = "([^"]+)"`)
	reNotStatus   = regexp.MustCompile(`status not in \(([^)]*)\)`)
)

func (f *Fake) write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if v != nil {
		_ = json.NewEncoder(w).Encode(v)
	}
}

// id is an issue's own ID, which stays when its key changes.
func (i *Issue) id() string { return strconv.FormatInt(i.Created.UnixMilli()%1e9, 10) }

// search answers the parts of JQL the extension writes (projects or one key,
// the open filter and "status not in") and, of an operator's own, "labels = x" and
// `status = "X"`. reconcile are the issues to find even when the index is
// behind.
func (f *Fake) search(jql string, reconcile any) []*Issue {
	fresh := map[string]bool{}
	if ids, ok := reconcile.([]any); ok {
		for _, id := range ids {
			fresh[fmt.Sprintf("%.0f", id)] = true
		}
	}
	label := ""
	if m := reLabel.FindStringSubmatch(jql); m != nil {
		label = m[1]
	}
	status := ""
	if m := reStatus.FindStringSubmatch(jql); m != nil {
		status = f.status(m[1]).ID
	}
	var not []string
	if m := reNotStatus.FindStringSubmatch(jql); m != nil {
		not = strings.Split(m[1], ", ")
	}
	takes := func(i *Issue) bool {
		return !slices.Contains(not, i.Status) && (!i.Unindexed || fresh[i.id()]) && (label == "" || slices.Contains(i.Labels, label)) && (status == "" || i.Status == status)
	}
	if m := reKey.FindStringSubmatch(jql); m != nil {
		if i := f.find(m[1]); i != nil && takes(i) {
			return []*Issue{i}
		}
		return nil
	}
	var projects []string
	if m := reProject.FindStringSubmatch(jql); m != nil {
		if m[1] != "" {
			projects = []string{m[1]}
		} else {
			for _, p := range strings.Split(m[2], ",") {
				projects = append(projects, strings.Trim(strings.TrimSpace(p), `"`))
			}
		}
	}
	since := time.Time{}
	if m := reUpdated.FindStringSubmatch(jql); m != nil {
		n, _ := strconv.Atoi(m[1])
		since = f.Now().Add(-time.Duration(n) * time.Minute)
	}
	var out []*Issue
	for _, i := range f.Issues {
		in := false
		for _, p := range projects {
			in = in || i.Project == p
		}
		if in && takes(i) && (f.status(i.Status).Category != "done" || !i.Updated.Before(since)) {
			out = append(out, i)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Created.Before(out[b].Created) })
	return out
}

func (f *Fake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.TooMany > 0 {
		f.TooMany--
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte(f.Email+":"+f.Token))
	if f.Email == "" {
		want = "Bearer " + f.Token
	}
	if r.Header.Get("Authorization") != want {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var body map[string]any
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	p := r.URL.Path
	if r.Method == http.MethodPost && (p == "/rest/api/2/issue" || reComments.MatchString(p)) {
		if status := f.RefuseWrite; status != 0 {
			f.RefuseWrite = 0
			if status == http.StatusTooManyRequests {
				w.Header().Set("Retry-After", "30")
			}
			f.write(w, status, map[string]any{"errorMessages": []string{}, "errors": map[string]string{"description": f.WriteReason}})
			return
		}
		if f.LoseWrite {
			f.LoseWrite = false
			answer := w
			w = httptest.NewRecorder()
			defer answer.WriteHeader(http.StatusBadGateway)
		}
	}
	switch {
	case p == "/rest/api/2/myself":
		f.Calls["myself"]++
		me := map[string]any{"accountId": "acc-" + strings.ToLower(f.me()), "displayName": "Fake Owner"}
		if f.MeType != "" {
			me["accountType"] = f.MeType
		}
		f.write(w, 200, me)
	case p == "/rest/api/2/status":
		if f.NoCategories {
			f.write(w, 403, nil)
			return
		}
		var out []any
		for _, s := range f.Statuses {
			out = append(out, map[string]any{"id": s.ID, "name": s.Name, "statusCategory": map[string]any{"key": s.Category}})
		}
		f.write(w, 200, out)
	case p == "/rest/api/2/search/jql" && r.Method == http.MethodPost:
		f.Calls["search/jql"]++
		if f.NoEnhancedSearch {
			f.write(w, 404, nil)
			return
		}
		list := f.search(fmt.Sprint(body["jql"]), body["reconcileIssues"])
		max := int(body["maxResults"].(float64))
		start := 0
		if tok, ok := body["nextPageToken"].(string); ok {
			start, _ = strconv.Atoi(strings.TrimPrefix(tok, "tok"))
		}
		end := min(start+max, len(list))
		var issues []any
		for _, i := range list[min(start, len(list)):end] {
			issues = append(issues, f.issueJSON(i))
		}
		out := map[string]any{"issues": issues, "isLast": end >= len(list)}
		if end < len(list) {
			out["nextPageToken"] = fmt.Sprintf("tok%d", end)
		}
		f.write(w, 200, out)
	case p == "/rest/api/2/search" && r.Method == http.MethodPost:
		f.Calls["search"]++
		list := f.search(fmt.Sprint(body["jql"]), nil)
		max := int(body["maxResults"].(float64))
		at, _ := body["startAt"].(float64)
		start := int(at)
		end := min(start+max, len(list))
		var issues []any
		for _, i := range list[min(start, len(list)):end] {
			issues = append(issues, f.issueJSON(i))
		}
		f.write(w, 200, map[string]any{"issues": issues, "total": len(list)})
	case p == "/rest/api/2/issue" && r.Method == http.MethodPost:
		f.Calls["create"]++
		fields, _ := body["fields"].(map[string]any)
		project, _ := fields["project"].(map[string]any)
		n := 100
		for range f.Issues {
			n++
		}
		now := f.Now().UTC()
		i := &Issue{Key: fmt.Sprintf("%s-%d", project["key"], n), Summary: fmt.Sprint(fields["summary"]), Description: fmt.Sprint(fields["description"]),
			Project: fmt.Sprint(project["key"]), Status: "1", Created: now, Updated: now, Reporter: f.me(), ReporterType: f.MeType, Custom: map[string]any{}}
		if ls, ok := fields["labels"].([]any); ok {
			for _, l := range ls {
				i.Labels = append(i.Labels, fmt.Sprint(l))
			}
		}
		f.Issues[i.Key] = i
		f.write(w, 201, map[string]any{"key": i.Key})
	case reComment.MatchString(p):
		m := reComment.FindStringSubmatch(p)
		if i := f.find(m[1]); i != nil {
			m[1] = i.Key
		}
		for _, c := range f.Comments {
			if c.Issue == m[1] && c.ID == m[2] {
				f.write(w, 200, f.commentJSON(c, true))
				return
			}
		}
		f.write(w, 404, nil)
	case reComments.MatchString(p) && r.Method == http.MethodPost:
		f.Calls["comment"]++
		i := f.find(reComments.FindStringSubmatch(p)[1])
		if i == nil {
			f.write(w, 404, nil)
			return
		}
		key := i.Key
		now := f.Now().UTC()
		f.seq++
		c := &Comment{ID: strconv.Itoa(10000 + f.seq), Issue: key, Body: fmt.Sprint(body["body"]), Author: f.me(), App: f.MeType == "app", Created: now, Updated: now, Properties: map[string]json.RawMessage{}}
		if ps, ok := body["properties"].([]any); ok {
			for _, x := range ps {
				prop, _ := x.(map[string]any)
				raw, _ := json.Marshal(prop["value"])
				c.Properties[fmt.Sprint(prop["key"])] = raw
			}
		}
		f.Comments = append(f.Comments, c)
		if f.LoseCommentResponse > 0 {
			f.LoseCommentResponse--
			f.write(w, 502, nil)
			return
		}
		f.write(w, 201, f.commentJSON(c, false))
	case reComments.MatchString(p):
		i := f.find(reComments.FindStringSubmatch(p)[1])
		if i == nil {
			f.write(w, 404, nil)
			return
		}
		key := i.Key
		var list []any
		for _, c := range f.Comments {
			if c.Issue == key {
				list = append(list, f.commentJSON(c, r.URL.Query().Get("expand") == "properties"))
			}
		}
		f.write(w, 200, map[string]any{"comments": list, "total": len(list)})
	case reChangelog.MatchString(p) && r.Method == http.MethodGet:
		f.Calls["changelog"]++
		i := f.find(reChangelog.FindStringSubmatch(p)[1])
		if i == nil {
			f.write(w, 404, nil)
			return
		}
		start, _ := strconv.Atoi(r.URL.Query().Get("startAt"))
		size, _ := strconv.Atoi(r.URL.Query().Get("maxResults"))
		end := min(start+min(size, 100), len(i.History))
		f.write(w, 200, map[string]any{"values": f.changelogJSON(i.History[min(start, end):end]), "startAt": start, "total": len(i.History), "isLast": end >= len(i.History)})
	case reTransitions.MatchString(p):
		i := f.find(reTransitions.FindStringSubmatch(p)[1])
		if i == nil {
			f.write(w, 404, nil)
			return
		}
		if r.Method == http.MethodPost {
			f.Calls["transition"]++
			tr, _ := body["transition"].(map[string]any)
			to := strings.TrimPrefix(fmt.Sprint(tr["id"]), "t")
			i.History = append(i.History, Change{At: f.Now().UTC(), From: i.Status, To: to})
			i.Status, i.Updated = to, f.Now().UTC()
			f.write(w, 204, nil)
			return
		}
		var list []any
		for _, s := range f.Statuses {
			if s.ID != i.Status || f.Global {
				list = append(list, map[string]any{"id": "t" + s.ID, "name": "Move to " + s.Name, "to": map[string]any{"name": s.Name}})
			}
		}
		f.write(w, 200, map[string]any{"transitions": list})
	case reIssue.MatchString(p):
		i := f.find(reIssue.FindStringSubmatch(p)[1])
		if i == nil {
			f.write(w, 404, nil)
			return
		}
		if r.Method == http.MethodPut {
			f.Calls["labels"]++
			update, _ := body["update"].(map[string]any)
			ops, _ := update["labels"].([]any)
			for _, x := range ops {
				op, _ := x.(map[string]any)
				if a, ok := op["add"].(string); ok {
					found := false
					for _, l := range i.Labels {
						found = found || l == a
					}
					if !found {
						i.Labels = append(i.Labels, a)
					}
				}
				if rm, ok := op["remove"].(string); ok {
					var keep []string
					for _, l := range i.Labels {
						if l != rm {
							keep = append(keep, l)
						}
					}
					i.Labels = keep
				}
			}
			f.write(w, 204, nil)
			return
		}
		out := f.issueJSON(i)
		if r.URL.Query().Get("expand") != "changelog" {
			i.reads++
		} else {
			held := i.History
			if f.ChangelogLimit > 0 && len(held) > f.ChangelogLimit {
				held = held[len(held)-f.ChangelogLimit:]
			}
			out["changelog"] = map[string]any{"histories": f.changelogJSON(held), "total": len(i.History)}
		}
		f.write(w, 200, out)
	case p == "/rest/webhooks/1.0/webhook" && r.Method == http.MethodGet:
		if f.NotAdmin {
			f.write(w, 403, nil)
			return
		}
		ids := make([]string, 0, len(f.Webhooks))
		for id := range f.Webhooks {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		out := []any{}
		for _, id := range ids {
			out = append(out, map[string]any{"self": f.Server.URL + "/rest/webhooks/1.0/webhook/" + id, "url": f.Webhooks[id]["url"], "name": f.Webhooks[id]["name"]})
		}
		f.write(w, 200, out)
	case p == "/rest/webhooks/1.0/webhook" && r.Method == http.MethodPost:
		if f.NotAdmin {
			f.write(w, 403, nil)
			return
		}
		f.seq++
		id := strconv.Itoa(f.seq)
		f.Webhooks[id] = body
		f.write(w, 201, map[string]any{"self": f.Server.URL + "/rest/webhooks/1.0/webhook/" + id})
	case reHook.MatchString(p) && r.Method == http.MethodPut:
		if f.NotAdmin {
			f.write(w, 403, nil)
			return
		}
		id := reHook.FindStringSubmatch(p)[1]
		if _, ok := f.Webhooks[id]; !ok {
			f.write(w, 404, nil)
			return
		}
		f.Webhooks[id] = body
		f.write(w, 200, map[string]any{"self": f.Server.URL + "/rest/webhooks/1.0/webhook/" + id})
	default:
		f.write(w, 404, nil)
	}
}
