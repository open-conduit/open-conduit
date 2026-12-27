package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
)

// flagHost runs `os` against a toolbelt endpoint that accepts every call and
// keeps what it was sent.
type flagHost struct {
	env   Env
	calls []client.ToolCall
}

func newFlagHost(t *testing.T) *flagHost {
	t.Helper()
	// A unix socket's path has to be short, which t.TempDir's may not be.
	dir, err := os.MkdirTemp("", "ocfl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{"OS_ENDPOINT": "unix://" + socket, "OS_TOKEN": "tok"}
	h := &flagHost{env: Env{Getenv: func(k string) string { return vars[k] }}}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call client.ToolCall
		if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
			t.Error(err)
		}
		h.calls = append(h.calls, call)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":{}}`)
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return h
}

func (h *flagHost) run(args ...string) (int, string) {
	var out, errOut bytes.Buffer
	code := RunToolbelt("t", "c", args, h.env, strings.NewReader(""), &out, &errOut)
	return code, errOut.String()
}

// Every flag that takes one value refuses a second, on every command: the
// error names the flag, echoes neither value, and nothing is called.
func TestToolbeltRefusesARepeatedFlag(t *testing.T) {
	h := newFlagHost(t)
	for _, c := range []struct {
		command string
		flags   []string
	}{
		{"context", nil},
		{"emit", []string{"type", "delivery-id", "schema", "data", "data-file", "occurred-at"}},
		{"work create", []string{"kind", "id", "schema", "data", "data-file"}},
		{"work cancel", []string{"id", "reason"}},
		{"wait", []string{"timeout", "after-sequence", "description"}},
		{"outcome completed", []string{"summary", "schema", "data", "data-file"}},
		{"call fixture.op", []string{"schema", "data", "data-file", "output"}},
	} {
		for _, name := range append(c.flags, "request-id") {
			args := append(strings.Fields(c.command), "--"+name, "first-value", "--"+name+"=second-value")
			code, errOut := h.run(args...)
			if code != 2 || !strings.Contains(errOut, "--"+name+" takes one value") {
				t.Errorf("%v: exit %d: %q", args, code, errOut)
			}
			if strings.Contains(errOut, "first-value") || strings.Contains(errOut, "second-value") {
				t.Errorf("%v: the error echoes a value: %q", args, errOut)
			}
		}
	}
	// The repeat is caught on either side of a positional argument, and when
	// the first value was empty.
	for _, args := range [][]string{
		{"outcome", "--summary", "a", "completed", "--summary", "b"},
		{"outcome", "completed", "--summary", "", "--summary", "b"},
	} {
		if code, errOut := h.run(args...); code != 2 || !strings.Contains(errOut, "--summary takes one value") {
			t.Errorf("%v: exit %d: %q", args, code, errOut)
		}
	}
	// An Event has one correlation key, so emit takes one pair.
	code, errOut := h.run("emit", "--type", "t", "--delivery-id", "d", "--key-source", "a", "--key-external-id", "1", "--key-source", "b", "--key-external-id", "2")
	if code != 2 || !strings.Contains(errOut, "--key-source") {
		t.Errorf("emit with two keys: exit %d: %q", code, errOut)
	}
	if len(h.calls) != 0 {
		t.Fatalf("a refused command called the toolbelt: %+v", h.calls)
	}
	// Control: the same command with the flag given once is carried out.
	if code, errOut := h.run("outcome", "completed", "--summary", "a"); code != 0 || len(h.calls) != 1 {
		t.Fatalf("given once: exit %d: %q, %d calls", code, errOut, len(h.calls))
	}
}

// wait takes every --type it is given, as a list, repeated or both, and every
// key pair; work create takes every key pair too.
func TestToolbeltTakesRepeatedTypesAndKeys(t *testing.T) {
	type match struct {
		Types []string     `json:"types"`
		Keys  []client.Key `json:"keys"`
	}
	keyFlags := []string{"--key-source", "ops", "--key-external-id", "1", "--key-source", "eng", "--key-external-id", "2"}
	keys := []client.Key{{Source: "ops", ExternalID: "1"}, {Source: "eng", ExternalID: "2"}}
	for _, c := range []struct {
		args []string
		want match
	}{
		{[]string{"--type", "a", "--type", "b"}, match{[]string{"a", "b"}, []client.Key{}}},
		{[]string{"--type", "a,b", "--timeout", "60", "--type", "c"}, match{[]string{"a", "b", "c"}, []client.Key{}}},
		{keyFlags, match{[]string{}, keys}},
		{[]string{"--timeout", "15"}, match{[]string{}, []client.Key{}}},
		{append([]string{"--type", "a", "--type", "b"}, keyFlags...), match{[]string{"a", "b"}, keys}},
	} {
		h := newFlagHost(t)
		if code, errOut := h.run(append([]string{"wait"}, c.args...)...); code != 0 || len(h.calls) != 1 {
			t.Fatalf("wait %v: exit %d: %q, %d calls", c.args, code, errOut, len(h.calls))
		}
		var in struct {
			Match match `json:"match"`
		}
		if err := json.Unmarshal(h.calls[0].Input, &in); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(in.Match, c.want) {
			t.Errorf("wait %v: waits for %+v, want %+v", c.args, in.Match, c.want)
		}
	}
	h := newFlagHost(t)
	if code, errOut := h.run(append([]string{"work", "create", "--kind", "k"}, keyFlags...)...); code != 0 || len(h.calls) != 1 {
		t.Fatalf("work create: exit %d: %q, %d calls", code, errOut, len(h.calls))
	}
	var in struct {
		Keys []client.Key `json:"correlation_keys"`
	}
	if err := json.Unmarshal(h.calls[0].Input, &in); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(in.Keys, keys) {
		t.Errorf("work create: keys %+v, want %+v", in.Keys, keys)
	}
}
