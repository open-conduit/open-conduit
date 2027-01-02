// Package bitbuckettest is an in-memory fake of the parts of Bitbucket
// Cloud's 2.0 REST API the Bitbucket extension uses (test support only; no
// real service is ever called).
package bitbuckettest

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// PR is a fake pull request.
type PR struct {
	ID                 int
	Title, Description string
	State              string // OPEN, MERGED, DECLINED
	Branch, Base, SHA  string
	Author             string
	// App marks the author an app's or an access token's account.
	App bool
	// From is the repository the branch is in, "" for this one and "-" for a
	// fork since deleted.
	From             string
	Created, Updated time.Time
}

// Comment is a fake PR comment.
type Comment struct {
	ID, PR           int
	Body, User       string
	App              bool
	Path             string
	Line, Parent     int
	Created, Updated time.Time
}

// Status is a fake commit status.
type Status struct {
	SHA, Key, Name, State, URL string
	Updated                    time.Time
}

// Fake is the fake repository host.
type Fake struct {
	mu       sync.Mutex
	Server   *httptest.Server
	Repo     string
	User     string
	Token    string
	Now      func() time.Time
	PRs      map[int]*PR
	Comments []*Comment
	Statuses []*Status
	Hooks    map[string]map[string]any
	Calls    map[string]int
	PageSize int
	// Outside names the accounts that aren't members of the workspace.
	Outside map[string]bool
	// NoAccount refuses to say who is signed in and who the members are, as
	// Bitbucket does for a token without the account scope. HideMembers says
	// instead that there is no such workspace.
	NoAccount, HideMembers bool
	// TokenUser makes what is written an access token's, not a person's.
	TokenUser bool
	// RefuseWrite turns the next comment down with this status (429 with
	// Retry-After) and WriteReason, making nothing.
	RefuseWrite int
	WriteReason string
	// LoseCommentResponse creates the next comments but answers 502.
	LoseCommentResponse int
	// RateLimitPath, unless "", turns the next request whose path ends in it
	// down with a rate limit that lifts in a minute.
	RateLimitPath string
	seq           int
}

// New starts a fake for one repository ("workspace/slug").
func New(repo, user, token string) *Fake {
	f := &Fake{Repo: repo, User: user, Token: token, Now: time.Now, PRs: map[int]*PR{}, Outside: map[string]bool{}, Hooks: map[string]map[string]any{}, Calls: map[string]int{}, PageSize: 50}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	return f
}

// URL is the API base.
func (f *Fake) URL() string { return f.Server.URL + "/2.0" }

// Close stops the server.
func (f *Fake) Close() { f.Server.Close() }

// HookURLs are the URLs of the webhooks it has, sorted.
func (f *Fake) HookURLs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, h := range f.Hooks {
		out = append(out, fmt.Sprint(h["url"]))
	}
	sort.Strings(out)
	return out
}

// AddPR opens a PR.
func (f *Fake) AddPR(id int, title, branch, sha string) *PR {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.Now().UTC()
	p := &PR{ID: id, Title: title, State: "OPEN", Branch: branch, Base: "main", SHA: sha, Author: "Ada", Created: now.Add(time.Duration(id) * time.Millisecond), Updated: now}
	f.PRs[id] = p
	return p
}

// SetState changes a PR's state.
func (f *Fake) SetState(id int, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.PRs[id].State, f.PRs[id].Updated = state, f.Now().UTC()
}

// AddComment adds a PR comment.
func (f *Fake) AddComment(pr int, user, body string) *Comment {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	now := f.Now().UTC()
	c := &Comment{ID: 500 + f.seq, PR: pr, Body: body, User: user, Created: now, Updated: now}
	f.Comments = append(f.Comments, c)
	return c
}

// EditComment changes a comment's body now.
func (f *Fake) EditComment(id int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.Comments {
		if c.ID == id {
			c.Body, c.Updated = body, f.Now().UTC()
		}
	}
}

// SetStatus sets a commit status.
func (f *Fake) SetStatus(sha, key, state, url string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.Statuses {
		if s.SHA == sha && s.Key == key {
			s.State, s.URL, s.Updated = state, url, f.Now().UTC()
			return
		}
	}
	f.Statuses = append(f.Statuses, &Status{SHA: sha, Key: key, Name: key, State: state, URL: url, Updated: f.Now().UTC()})
}

// PRComments returns a PR's comments.
func (f *Fake) PRComments(pr int) []Comment {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Comment
	for _, c := range f.Comments {
		if c.PR == pr {
			out = append(out, *c)
		}
	}
	return out
}

// account is the account called name.
func account(name string, app bool) map[string]any {
	typ := "user"
	if app {
		typ = "app_user"
	}
	return map[string]any{"uuid": "{" + name + "}", "display_name": name, "type": typ}
}

func (f *Fake) prJSON(p *PR) map[string]any {
	from := any(map[string]any{"full_name": f.Repo})
	if p.From == "-" {
		from = nil
	} else if p.From != "" {
		from = map[string]any{"full_name": p.From}
	}
	return map[string]any{"id": p.ID, "title": p.Title, "description": p.Description, "state": p.State,
		"author": account(p.Author, p.App), "created_on": p.Created.Format(time.RFC3339Nano), "updated_on": p.Updated.Format(time.RFC3339Nano),
		"source":      map[string]any{"repository": from, "branch": map[string]any{"name": p.Branch}, "commit": map[string]any{"hash": p.SHA}},
		"destination": map[string]any{"repository": map[string]any{"full_name": f.Repo}, "branch": map[string]any{"name": p.Base}},
		"links":       map[string]any{"html": map[string]any{"href": "https://bitbucket.org/" + f.Repo + "/pull-requests/" + strconv.Itoa(p.ID)}}}
}

func (f *Fake) commentJSON(c *Comment) map[string]any {
	out := map[string]any{"id": c.ID, "content": map[string]any{"raw": c.Body}, "user": account(c.User, c.App),
		"created_on": c.Created.Format(time.RFC3339Nano), "updated_on": c.Updated.Format(time.RFC3339Nano),
		"links": map[string]any{"html": map[string]any{"href": fmt.Sprintf("https://bitbucket.org/%s/pull-requests/%d#comment-%d", f.Repo, c.PR, c.ID)}}}
	if c.Path != "" {
		out["inline"] = map[string]any{"path": c.Path, "to": c.Line}
	}
	if c.Parent > 0 {
		out["parent"] = map[string]any{"id": c.Parent}
	}
	return out
}

func (f *Fake) write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if v != nil {
		_ = json.NewEncoder(w).Encode(v)
	}
}

func (f *Fake) page(w http.ResponseWriter, r *http.Request, values []any) {
	start, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if start < 1 {
		start = 1
	}
	size := f.PageSize
	from := (start - 1) * size
	to := min(from+size, len(values))
	out := map[string]any{"values": values[min(from, len(values)):to]}
	if to < len(values) {
		q := r.URL.Query()
		q.Set("page", strconv.Itoa(start+1))
		out["next"] = f.URL() + strings.TrimPrefix(r.URL.Path, "/2.0") + "?" + q.Encode()
	}
	f.write(w, 200, out)
}

var (
	branchQ  = regexp.MustCompile(`source\.branch\.name="([^"]*)"`)
	descQ    = regexp.MustCompile(`description ~ "([^"]*)"`)
	updatedQ = regexp.MustCompile(`updated_on >= (\S+)`)
)

func (f *Fake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if auth := r.Header.Get("Authorization"); auth != "Basic "+base64.StdEncoding.EncodeToString([]byte(f.User+":"+f.Token)) && auth != "Bearer "+f.Token {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	base := "/2.0/repositories/" + f.Repo
	members := "/2.0/workspaces/" + strings.Split(f.Repo, "/")[0] + "/members"
	p := r.URL.Path
	if f.RateLimitPath != "" && strings.HasSuffix(p, f.RateLimitPath) {
		f.RateLimitPath = ""
		w.Header().Set("Retry-After", "60")
		f.write(w, http.StatusTooManyRequests, nil)
		return
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	switch {
	case f.NoAccount && (p == "/2.0/user" || strings.HasPrefix(p, members)):
		f.write(w, 403, map[string]any{"type": "error", "error": map[string]any{"message": "Your credentials lack one or more required privilege scopes."}})
	case p == "/2.0/user":
		me := account("Agent", f.TokenUser)
		me["display_name"] = "Fake Owner"
		f.write(w, 200, me)
	case p == "/2.0/repositories":
		f.write(w, 200, map[string]any{"values": []any{}})
	case p == members && !f.HideMembers:
		f.write(w, 200, map[string]any{"values": []any{}})
	case strings.HasPrefix(p, members+"/{"):
		f.Calls["member"]++
		if name := strings.Trim(strings.TrimPrefix(p, members+"/"), "{}"); f.HideMembers || f.Outside[name] {
			f.write(w, 404, nil)
			return
		}
		f.write(w, 200, map[string]any{"type": "workspace_membership"})
	case p == base:
		f.write(w, 200, map[string]any{"mainbranch": map[string]any{"name": "main"}})
	case p == base+"/pullrequests" && r.Method == http.MethodPost:
		f.Calls["create"]++
		src, _ := body["source"].(map[string]any)
		dst, _ := body["destination"].(map[string]any)
		id := len(f.PRs) + 1
		for f.PRs[id] != nil {
			id++
		}
		now := f.Now().UTC()
		pr := &PR{ID: id, Title: fmt.Sprint(body["title"]), Description: fmt.Sprint(body["description"]), State: "OPEN",
			Branch: fmt.Sprint(src["branch"].(map[string]any)["name"]), Base: fmt.Sprint(dst["branch"].(map[string]any)["name"]),
			SHA: "abc" + strconv.Itoa(id), Author: "Agent", App: f.TokenUser, Created: now, Updated: now}
		f.PRs[id] = pr
		f.write(w, 201, f.prJSON(pr))
	case p == base+"/pullrequests":
		f.Calls["list"]++
		q := r.URL.Query().Get("q")
		states := r.URL.Query()["state"]
		var list []*PR
		for _, pr := range f.PRs {
			ok := len(states) == 0
			for _, s := range states {
				ok = ok || s == pr.State
			}
			if m := branchQ.FindStringSubmatch(q); m != nil && pr.Branch != m[1] {
				ok = false
			}
			if m := descQ.FindStringSubmatch(q); m != nil && !strings.Contains(pr.Description, m[1]) {
				ok = false
			}
			if m := updatedQ.FindStringSubmatch(q); m != nil {
				since, _ := time.Parse("2006-01-02T15:04:05Z", m[1])
				if pr.State != "OPEN" && pr.Updated.Before(since) {
					ok = false
				}
			}
			if ok {
				list = append(list, pr)
			}
		}
		sort.Slice(list, func(a, b int) bool { return list[a].Created.Before(list[b].Created) })
		var values []any
		for _, pr := range list {
			values = append(values, f.prJSON(pr))
		}
		f.page(w, r, values)
	case strings.HasPrefix(p, base+"/pullrequests/"):
		rest := strings.Split(strings.TrimPrefix(p, base+"/pullrequests/"), "/")
		id, _ := strconv.Atoi(rest[0])
		pr := f.PRs[id]
		if pr == nil {
			f.write(w, 404, nil)
			return
		}
		switch {
		case len(rest) == 1:
			f.write(w, 200, f.prJSON(pr))
		case len(rest) == 2 && rest[1] == "comments" && r.Method == http.MethodPost && f.RefuseWrite != 0:
			status := f.RefuseWrite
			f.RefuseWrite = 0
			if status == http.StatusTooManyRequests {
				w.Header().Set("Retry-After", "30")
			}
			f.write(w, status, map[string]any{"type": "error", "error": map[string]any{"message": "Bad request", "fields": map[string]any{"content": []string{f.WriteReason}}}})
		case len(rest) == 2 && rest[1] == "comments" && r.Method == http.MethodPost:
			f.Calls["comment"]++
			f.seq++
			now := f.Now().UTC()
			content, _ := body["content"].(map[string]any)
			c := &Comment{ID: 500 + f.seq, PR: id, Body: fmt.Sprint(content["raw"]), User: "Agent", App: f.TokenUser, Created: now, Updated: now}
			if parent, ok := body["parent"].(map[string]any); ok {
				c.Parent = int(parent["id"].(float64))
			}
			f.Comments = append(f.Comments, c)
			if f.LoseCommentResponse > 0 {
				f.LoseCommentResponse--
				f.write(w, 502, nil)
				return
			}
			f.write(w, 201, f.commentJSON(c))
		case len(rest) == 2 && rest[1] == "comments":
			var values []any
			for _, c := range f.Comments {
				if c.PR == id {
					values = append(values, f.commentJSON(c))
				}
			}
			f.page(w, r, values)
		case len(rest) == 3 && rest[1] == "comments":
			cid, _ := strconv.Atoi(rest[2])
			for _, c := range f.Comments {
				if c.PR == id && c.ID == cid {
					f.write(w, 200, f.commentJSON(c))
					return
				}
			}
			f.write(w, 404, nil)
		default:
			f.write(w, 404, nil)
		}
	case strings.HasPrefix(p, base+"/commit/") && strings.HasSuffix(p, "/statuses"):
		sha := strings.TrimSuffix(strings.TrimPrefix(p, base+"/commit/"), "/statuses")
		var values []any
		for _, s := range f.Statuses {
			if s.SHA == sha {
				values = append(values, map[string]any{"key": s.Key, "name": s.Name, "state": s.State, "url": s.URL, "updated_on": s.Updated.Format(time.RFC3339Nano)})
			}
		}
		f.page(w, r, values)
	case p == base+"/hooks" && r.Method == http.MethodGet:
		ids := make([]string, 0, len(f.Hooks))
		for id := range f.Hooks {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		var values []any
		for _, id := range ids {
			values = append(values, map[string]any{"uuid": id, "url": f.Hooks[id]["url"]})
		}
		f.page(w, r, values)
	case p == base+"/hooks" && r.Method == http.MethodPost:
		f.seq++
		id := fmt.Sprintf("{hook-%d}", f.seq)
		f.Hooks[id] = body
		f.Calls["hook"]++
		f.write(w, 201, map[string]any{"uuid": id})
	case strings.HasPrefix(p, base+"/hooks/") && r.Method == http.MethodPut:
		id := strings.TrimPrefix(p, base+"/hooks/")
		if _, ok := f.Hooks[id]; !ok {
			f.write(w, 404, nil)
			return
		}
		f.Hooks[id] = body
		f.Calls["hook"]++
		f.write(w, 200, map[string]any{"uuid": id})
	default:
		f.write(w, 404, nil)
	}
}
