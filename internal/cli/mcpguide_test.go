package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"
)

// guideHost is a host that answers what an execution is granted.
type guideHost struct {
	t      *testing.T
	env    Env
	status int
	answer string
}

func newGuideHost(t *testing.T) *guideHost {
	t.Helper()
	dir, err := os.MkdirTemp("", "ocmcp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	h := &guideHost{t: t, status: http.StatusOK}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != "GET" || r.URL.Path != "/v1/toolbelt/guidance" || r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":{"code":"not_found","message":"unknown endpoint"}}`)
			return
		}
		w.WriteHeader(h.status)
		fmt.Fprint(w, h.answer)
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	h.env = Env{Getenv: func(k string) string {
		return map[string]string{"OS_ENDPOINT": "unix://" + socket, "OS_TOKEN": "tok"}[k]
	}}
	return h
}

// grants answers a grant of n operations, the last described by its name
// alone, with the guidance given.
func (h *guideHost) grants(n int, guidance ...string) (names []string) {
	h.t.Helper()
	granted, operations := []string{"read_context", "wait"}, []map[string]any{}
	for i := range n {
		name := fmt.Sprintf("fixture.operation-%03d", i)
		names, granted = append(names, name), append(granted, name)
		if i < n-1 {
			operations = append(operations, map[string]any{"name": name, "summary": strings.Repeat("Does a thing. ", 8), "input": map[string]any{
				"type": "object", "required": []string{"text"}, "properties": map[string]any{
					"text": map[string]any{"type": "string", "description": "what to say in <" + name + ">"}, "tag": map[string]any{"type": "string"}}}})
		}
	}
	b, err := json.Marshal(map[string]any{"data": map[string]any{"guidance": guidance, "operations": operations, "granted": granted}})
	if err != nil {
		h.t.Fatal(err)
	}
	h.answer = string(b)
	return names
}

// request is the result of one MCP request to os mcp.
func (h *guideHost) request(method, params string, result any) {
	h.t.Helper()
	var out, errOut bytes.Buffer
	in := `{"jsonrpc":"2.0","id":1,"method":"` + method + `","params":` + params + "}\n"
	if code := RunToolbelt("t", "c", []string{"mcp"}, h.env, strings.NewReader(in), &out, &errOut); code != 0 {
		h.t.Fatalf("mcp exited %d: %s", code, errOut.String())
	}
	resp := struct {
		Result any `json:"result"`
	}{result}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		h.t.Fatalf("response %q: %v", out.String(), err)
	}
}

func (h *guideHost) instructions() string {
	h.t.Helper()
	var r struct {
		Instructions string `json:"instructions"`
	}
	h.request("initialize", `{"protocolVersion":"2025-06-18"}`, &r)
	return r.Instructions
}

func (h *guideHost) guide(arguments string) (text string, failed bool) {
	h.t.Helper()
	var r struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	h.request("tools/call", `{"name":"guide","arguments":`+arguments+`}`, &r)
	if len(r.Content) != 1 {
		h.t.Fatalf("guide %s answered %d parts", arguments, len(r.Content))
	}
	return r.Content[0].Text, r.IsError
}

var nextPage = regexp.MustCompile("\n\n\\(Page \\d+ of \\d+\\. Call `guide` with `(.*)` for the next\\.\\)$")

// all follows the guide's own directions from page to page.
func (h *guideHost) all(arguments string) string {
	h.t.Helper()
	var pages []string
	for range 100 {
		text, failed := h.guide(arguments)
		if failed {
			h.t.Fatalf("guide %s failed: %s", arguments, text)
		}
		m := nextPage.FindStringSubmatch(text)
		page := nextPage.ReplaceAllString(text, "")
		if len(page) > maxGuidePage {
			h.t.Fatalf("guide %s answered %d bytes", arguments, len(page))
		}
		pages = append(pages, page)
		if m == nil {
			return strings.Join(pages, "\n")
		}
		arguments = m[1]
	}
	h.t.Fatal("the guide never ends")
	return ""
}

// A guide that fits in the instructions is there whole: the operations with
// their summaries and input fields, required ones first and optional ones
// marked with ?, then the guidance. The guide tool answers the same.
func TestMCPInstructionsCarryASmallGuide(t *testing.T) {
	h := newGuideHost(t)
	h.answer = `{"data":{"guidance":["Note things with fixture.note.","Ask with fixture.ask."],"operations":[` +
		`{"name":"fixture.note","summary":"Note a thing.","input":{"type":"object","properties":{"text":{"type":"string"},"tag":{"type":"string"},"body":{"type":"string"}},"required":["text"]}},` +
		`{"name":"fixture.ping","summary":"Answer pong.","input":{"type":"object","properties":{}}}],` +
		`"granted":["read_context","fixture.note","fixture.bare","wait","fixture.ping"]}}`
	want := "## Operations\n\nCall these with the `call` tool, giving the `operation` and its `input` object. For the full schema of an input, call `guide` with the `operation`.\n" +
		"\n- `fixture.note`: Note a thing. Input: `text`, `body`?, `tag`?.\n- `fixture.bare`\n- `fixture.ping`: Answer pong.\n\nNote things with fixture.note.\n\nAsk with fixture.ask."
	if got := h.instructions(); got != mcpBaseInstructions+"\n\n"+want {
		t.Fatalf("instructions = %q", got)
	}
	if got, failed := h.guide(`{}`); failed || got != want {
		t.Fatalf("guide = %v %q", failed, got)
	}
	// A daemon that names no grant: the operations it describes.
	h.answer = `{"data":{"guidance":[],"operations":[{"name":"fixture.ping","summary":"Answer pong."}]}}`
	if got := h.instructions(); !strings.HasSuffix(got, "\n- `fixture.ping`: Answer pong.") {
		t.Fatalf("instructions with no grant named = %q", got)
	}
	// Nothing to say.
	h.answer = `{"data":{"guidance":[],"operations":[],"granted":["read_context"]}}`
	if got := h.instructions(); got != mcpBaseInstructions {
		t.Fatalf("instructions with nothing granted = %q", got)
	}
	if got, failed := h.guide(`{}`); failed || !strings.Contains(got, "no operations beyond") {
		t.Fatalf("guide with nothing granted = %v %q", failed, got)
	}
}

// A guide too long for the instructions leaves them within what every client
// keeps, naming the guide tool and every operation, and the tool gives all of
// it: each operation and every piece of guidance, a page at a time.
func TestMCPGuideGivesWhatInstructionsCannot(t *testing.T) {
	h := newGuideHost(t)
	guidance := []string{"## First\n\n" + strings.Repeat("Prosé to follow. ", 230) + "FIRST-END", "## Last\n\n" + strings.Repeat("More to follow.\n", 250) + "LAST-END"}
	names := h.grants(60, guidance...)
	instructions := h.instructions()
	if len(instructions) > maxInstructions || !strings.HasPrefix(instructions, mcpBaseInstructions+"\n\n"+guidePointer) {
		t.Fatalf("%d bytes of instructions: %q", len(instructions), instructions)
	}
	whole := h.all(`{}`)
	for _, name := range names {
		if !strings.Contains(instructions, "`"+name+"`") {
			t.Errorf("the instructions don't name %s", name)
		}
		if !strings.Contains(whole, "\n- `"+name+"`") {
			t.Errorf("the guide doesn't list %s", name)
		}
	}
	for _, g := range guidance {
		if !strings.Contains(whole, g[len(g)-200:]) {
			t.Errorf("the guide lacks the end of %q", g[:10])
		}
	}
	// More names than fit: as many as do, and how many are left.
	names = h.grants(400)
	instructions = h.instructions()
	listed := strings.Count(instructions, "`fixture.operation-")
	if len(instructions) > maxInstructions || listed < 100 || !strings.HasSuffix(instructions, fmt.Sprintf(" and %d more, which `guide` lists.", len(names)-listed)) {
		t.Fatalf("%d bytes of instructions naming %d: …%q", len(instructions), listed, instructions[len(instructions)-120:])
	}
	if whole = h.all(`null`); !strings.Contains(whole, names[len(names)-1]) {
		t.Fatal("the guide lacks the last operation")
	}
}

// The guide gives one operation's input in full, and refuses in words an
// agent can act on.
func TestMCPGuideOfOneOperation(t *testing.T) {
	h := newGuideHost(t)
	names := h.grants(60)
	if got := h.all(`{"operation":"` + names[58] + `"}`); !strings.HasPrefix(got, "`"+names[58]+"`: Does a thing.") || !strings.Contains(got, `"description": "what to say in <`+names[58]+`>"`) || strings.Contains(got, names[57]) {
		t.Fatalf("guide of one operation = %q", got)
	}
	if got := h.all(`{"operation":"` + names[59] + `"}`); !strings.Contains(got, "doesn't say what input") {
		t.Fatalf("guide of an undescribed operation = %q", got)
	}
	for arguments, want := range map[string]string{
		`{"operation":"fixture.other"}`: `granted no operation "fixture.other"`,
		`{"operation":"wait"}`:          "describes its input itself",
		`{"page":99}`:                   "there is no page 99: the last is",
		`{"page":"two"}`:                "a whole number",
	} {
		if got, failed := h.guide(arguments); !failed || !strings.Contains(got, want) {
			t.Errorf("guide %s = %v %q", arguments, failed, got)
		}
	}
}

// A host that didn't answer at the start leaves instructions that name the
// guide, which asks it again and says what went wrong while it still fails.
func TestMCPGuideAsksAgain(t *testing.T) {
	h := newGuideHost(t)
	h.status, h.answer = http.StatusServiceUnavailable, `{"error":{"code":"unavailable","message":"starting"}}`
	if got := h.instructions(); got != mcpBaseInstructions+"\n\n"+guidePointer {
		t.Fatalf("instructions with no answer = %q", got)
	}
	if got, failed := h.guide(`{}`); !failed || !strings.Contains(got, "unavailable") {
		t.Fatalf("guide with no answer = %v %q", failed, got)
	}
	h.status = http.StatusOK
	names := h.grants(3)
	if got, failed := h.guide(`{}`); failed || !strings.Contains(got, names[2]) {
		t.Fatalf("guide once the host answers = %v %q", failed, got)
	}
}

// Pages hold all of the text in order, none over the limit, whatever it has
// to break at.
func TestGuidePages(t *testing.T) {
	for name, text := range map[string]string{
		"paragraphs": strings.Repeat("A paragraph of words.\n\n", 40) + "end",
		"lines":      strings.Repeat("a line of words\n", 60) + "end",
		"characters": strings.Repeat("é", 500),
		"early gap":  "Heading\n\n" + strings.Repeat("x", 500),
	} {
		pages := guidePages(text, 101)
		for i, p := range pages {
			if len(p) > 101 || !utf8.ValidString(p) || (i < len(pages)-1 && len(p) < 50) {
				t.Errorf("%s: page %d of %d is %q", name, i+1, len(pages), p)
			}
		}
		if got := strings.ReplaceAll(strings.Join(pages, ""), "\n", ""); got != strings.ReplaceAll(text, "\n", "") {
			t.Errorf("%s: the pages lost text", name)
		}
	}
	if pages := guidePages("short", 101); len(pages) != 1 || pages[0] != "short" {
		t.Errorf("short text = %q", pages)
	}
}
