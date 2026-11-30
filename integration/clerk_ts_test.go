package integration_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/cli"
	"github.com/open-conduit/open-conduit/internal/extproc"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// clerkBinary is the packaged TypeScript example clerk
// (protocol/examples/clerk), which `make ts-packages` lays out and
// OPEN_CONDUIT_TS_CLERK names (`make ts-config-check`). It needs Node, so
// the tests skip without it.
func clerkBinary(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("OPEN_CONDUIT_TS_CLERK")
	if dir == "" {
		t.Skip("run with make ts-config-check")
	}
	return filepath.Join(dir, "clerk-extension")
}

// clerkConfig is extproc.ConfigHost over one config file's text, as the
// daemon's is: text behind handles, edited by the daemon's own config
// document editor, answered with every secret_refs value redacted.
type clerkConfig struct {
	mu      sync.Mutex
	handles map[string][]byte
	base    []byte
}

func (c *clerkConfig) put(text []byte) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	h := fmt.Sprintf("handle-%d", len(c.handles)+1)
	c.handles[h] = text
	return h
}

func (c *clerkConfig) get(h string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	text, ok := c.handles[h]
	return text, ok
}

func redactRefs(text []byte) string {
	doc, err := cli.ParseConfigDoc(text)
	if err != nil {
		return ""
	}
	for _, e := range doc.Entries() {
		if strings.Contains(e.Pointer, "/secret_refs/") {
			_ = doc.Set(e.Pointer, `"[redacted]"`)
		}
	}
	return string(doc.Bytes())
}

func (c *clerkConfig) Base(context.Context) (protocol.ConfigBaseResult, error) {
	sum := sha256.Sum256(c.base)
	return protocol.ConfigBaseResult{Generation: "7", Hash: hex.EncodeToString(sum[:]), Handle: c.put(c.base), Text: redactRefs(c.base)}, nil
}

func (c *clerkConfig) Edit(_ context.Context, handle, op, pointer string, value json.RawMessage) (protocol.ConfigEditResult, error) {
	text, ok := c.get(handle)
	if !ok {
		return protocol.ConfigEditResult{}, extproc.ErrConfigHandle
	}
	doc, err := cli.ParseConfigDoc(text)
	if err != nil {
		return protocol.ConfigEditResult{}, err
	}
	before, _ := doc.Raw(pointer)
	switch op {
	case "add":
		err = doc.Add(pointer, string(value))
	case "replace":
		if before == nil {
			return protocol.ConfigEditResult{}, errors.New("nothing is at " + pointer + " to replace")
		}
		err = doc.Set(pointer, string(value))
	default:
		if before == nil {
			return protocol.ConfigEditResult{}, errors.New("nothing is at " + pointer + " to remove")
		}
		err = doc.Unset(pointer)
	}
	if err != nil {
		return protocol.ConfigEditResult{}, err
	}
	if strings.Contains(pointer, "/secret_refs/") && before != nil {
		before = json.RawMessage(`"[redacted]"`)
	}
	out := doc.Bytes()
	return protocol.ConfigEditResult{Handle: c.put(out), Text: redactRefs(out), Before: before}, nil
}

func (c *clerkConfig) Validate(_ context.Context, handle string) (string, []protocol.ConfigDiagnostic, error) {
	text, ok := c.get(handle)
	if !ok {
		return "", nil, extproc.ErrConfigHandle
	}
	if strings.Contains(string(text), `"name": ""`) {
		return "", []protocol.ConfigDiagnostic{{Path: "/scopes/team/name", Code: "required", Message: "a scope needs a name"}}, nil
	}
	sum := sha256.Sum256(text)
	return hex.EncodeToString(sum[:]), nil, nil
}

func (c *clerkConfig) Trace(context.Context, string, string, string) (protocol.ConfigTraceResult, error) {
	return protocol.ConfigTraceResult{}, errors.New("no samples")
}

const clerkBase = `{
  "scopes": {
    "team": {
      "name": "Team"
    }
  },
  "connections": [
    {
      "id": "prod",
      "type": "acme",
      "secret_refs": {
        "token": "keyring:acme-token"
      }
    }
  ]
}
`

// clerkRemote starts the package in mode under a real host, with its
// config service over clerkBase and a clerk entry in extensionScope that
// approves the team scope's name in advance.
func clerkRemote(t *testing.T, mode ...string) (*extproc.Remote, *clerkConfig) {
	t.Helper()
	bin := clerkBinary(t)
	raw, err := exec.Command(bin, append([]string{"package-manifest"}, mode...)...).Output()
	if err != nil {
		t.Fatalf("%s package-manifest: %v", bin, err)
	}
	m, err := protocol.ParseManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	e := newExtEnv(t)
	cfg := &clerkConfig{handles: map[string][]byte{}, base: []byte(clerkBase)}
	deps := e.deps()
	deps.Config = cfg
	o := e.options(m.Name)
	o.Configure = func() protocol.ConfigureParams {
		return protocol.ConfigureParams{Generation: "generation-1", Entries: []protocol.ConfigEntry{{
			ScopeID: string(extensionScope), Type: "clerk", Name: "clerk", Config: json.RawMessage(`{"approve":["/scopes/team/name"]}`),
		}}}
	}
	return e.load(e.install(m, bin), deps, o), cfg
}

// clerkPropose calls clerk.propose from Work clerk-w1 in extensionScope,
// as the toolbelt does.
func clerkPropose(t *testing.T, r *extproc.Remote, input map[string]any) (json.RawMessage, error) {
	t.Helper()
	for _, op := range r.Registration().Operations {
		if op.Name != "clerk.propose" {
			continue
		}
		raw, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		a := extension.Authority{ScopeID: extensionScope, WorkID: "clerk-w1", ExecutionID: "clerk-e1", ExpiresAt: time.Now().Add(time.Hour)}
		out, err := op.Handler(context.Background(), a, domain.Payload{Schema: "clerk.propose.request.v1", Data: raw})
		return out.Data, err
	}
	t.Fatal("clerk declares no operation clerk.propose")
	return nil, nil
}

var clerkWork = domain.Work{ID: "clerk-w1", Kind: "clerk.change", ScopeID: extensionScope, State: domain.WorkWaiting}

// The TypeScript config candidate and setup flow, served by the SDK in its
// own process, as the host reaches them: proposals made through the
// host's config service, which hands the package only redacted text; the
// candidate it answers built on handles the host holds, with the approved
// change alone; and `open-conduit init clerk` through the setup callbacks.
func TestTSClerk(t *testing.T) {
	r, cfg := clerkRemote(t)
	ctx := context.Background()

	if _, err := r.ConfigCandidate(ctx, clerkWork); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("a Work with nothing proposed: %v", err)
	}
	out, err := clerkPropose(t, r, map[string]any{"op": "replace", "pointer": "/scopes/team/name", "value": "Platform", "why": "renamed"})
	if err != nil || string(out) != `{"id":"c1","state":"approved","before":"Team"}` {
		t.Fatalf("propose the name: %s %v", out, err)
	}
	out, err = clerkPropose(t, r, map[string]any{"op": "replace", "pointer": "/connections/0/secret_refs/token", "value": "keyring:other", "why": "rotate"})
	if err != nil || string(out) != `{"id":"c2","state":"proposed","before":"[redacted]"}` {
		t.Fatalf("propose the reference: %s %v", out, err)
	}
	if _, err := clerkPropose(t, r, map[string]any{"op": "remove", "pointer": "/scopes/gone", "why": "tidy"}); !errors.Is(err, extension.ErrInvalid) {
		t.Fatalf("a change the configuration doesn't take: %v, want it refused as invalid", err)
	}

	c, err := r.ConfigCandidate(ctx, clerkWork)
	if err != nil {
		t.Fatalf("candidate: %v", err)
	}
	if c.BaseGeneration != "7" || len(c.Changes) != 2 {
		t.Fatalf("candidate %+v", c)
	}
	got := [][]string{}
	for _, ch := range c.Changes {
		got = append(got, []string{ch.ID, ch.State, string(ch.Before), string(ch.After)})
	}
	want := [][]string{{"c1", "approved", `"Team"`, `"Platform"`}, {"c2", "proposed", `"[redacted]"`, `"keyring:other"`}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("changes %v, want %v", got, want)
	}
	// The handle is one the host holds: the text with the approved change
	// alone, the reference the package never saw intact, and its hash.
	text, ok := cfg.get(c.Handle)
	if !ok || !strings.Contains(string(text), `"Platform"`) || !strings.Contains(string(text), "keyring:acme-token") || strings.Contains(string(text), "keyring:other") {
		t.Fatalf("the candidate's text: %s %v", text, ok)
	}
	sum := sha256.Sum256(text)
	if c.Hash != hex.EncodeToString(sum[:]) {
		t.Fatalf("hash %s", c.Hash)
	}

	s, ok := r.Setup()
	if !ok || s.SetupInfo().Type != "clerk" || s.SetupInfo().Usage == "" {
		t.Fatalf("setup %+v %v", s, ok)
	}
	host := &setupHostFake{answer: "team"}
	res, err := s.Setup(ctx, host, nil)
	if err != nil {
		t.Fatalf("init clerk: %v", err)
	}
	var scope map[string]any
	if err := json.Unmarshal(res.Scope, &scope); err != nil || scope["id"] != "team" || !reflect.DeepEqual(host.printed, []string{"%s"}) {
		t.Fatalf("init clerk: %s %v %v", res.Scope, err, host.printed)
	}
	if _, err := s.Setup(ctx, host, []string{"--force"}); !errors.Is(err, extension.ErrSetupUsage) {
		t.Fatalf("an unknown argument: %v, want a usage error", err)
	}
	if n := r.Service().Refused(); n != 0 {
		t.Fatalf("%d unauthorized host calls", n)
	}
}

// The negative control: the sloppy mode's pointer without its leading "/"
// is refused by the host's config service, so nothing is proposed.
func TestTSClerkSloppyRefused(t *testing.T) {
	r, _ := clerkRemote(t, "sloppy")
	_, err := clerkPropose(t, r, map[string]any{"op": "replace", "pointer": "/scopes/team/name", "value": "Platform", "why": "renamed"})
	if !errors.Is(err, extension.ErrInvalid) || !strings.Contains(err.Error(), "JSON pointer") {
		t.Fatalf("the sloppy proposal: %v, want it refused by the host", err)
	}
	if _, err := r.ConfigCandidate(context.Background(), clerkWork); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("the sloppy candidate: %v, want none", err)
	}
}
