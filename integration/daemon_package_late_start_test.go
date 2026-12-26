package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/internal/extproc"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/protocol/examples/notes"
)

// gatedPackage puts the package bin serves beside the drill's config, with a
// command that dies before its handshake unless the file it returns exists.
func gatedPackage(t *testing.T, d *drill, bin string) (gate string) {
	t.Helper()
	dir, m := assemble(t, filepath.Join(d.root, "extensions"), bin)
	command := filepath.Join(dir, filepath.Base(m.Command[0]))
	if err := os.Remove(command); err != nil {
		t.Fatal(err)
	}
	gate = filepath.Join(d.root, m.Name+".gate")
	if err := os.WriteFile(command, []byte("#!/bin/sh\n[ -e '"+gate+"' ] || exit 1\nexec '"+bin+"' \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return gate
}

// lateConfig is a scope whose first route is the notes package's and whose
// second, for everything else, runs on the runner package's executor. Without
// packages it has neither.
func lateConfig(service string, packages bool) []byte {
	scope := map[string]any{"id": "ops", "name": "Operations", "secret_refs": map[string]any{},
		"authorization": map[string]any{"connections": []any{}, "operations": []any{}, "read_scopes": []any{}}}
	if packages {
		scope["extensions"] = []any{map[string]any{"name": "notes", "type": "notes", "config": map[string]any{"service": service, "scope": "ops"}, "secret_names": []any{}}}
		scope["bindings"] = []any{
			map[string]any{"name": "note", "executor": "shell", "requires": map[string]any{"toolbelt": "cli"}, "operations": []any{}, "secret_names": []any{}, "config": map[string]any{"command": "true"}},
			map[string]any{"name": "job", "executor": "runner", "requires": map[string]any{"toolbelt": "none"}, "operations": []any{}, "secret_names": []any{}, "config": map[string]any{"auto": true}},
		}
		scope["routes"] = []any{
			map[string]any{"name": "notes", "handler": "notes", "binding": "note", "active_policy": "queue", "config": map[string]any{}},
			map[string]any{"name": "incoming", "handler": "manual", "binding": "job", "active_policy": "queue", "config": map[string]any{}},
		}
	}
	b, _ := json.Marshal(map[string]any{"version": 1, "settings": map[string]any{}, "connections": []any{}, "scopes": []any{scope}})
	return b
}

// TestDaemonStartsAPackageThatFailedItsFirstStart (#1352): an apply starts
// two packages for the first time and both die at their handshake. Until they
// start, the daemon keeps trying without an apply or a restart, says which
// packages they are and why, keeps the Events that reach their routes, a later
// route's included, and answers their webhooks 503. Once they start they are
// composed as if they had started first time, and nothing was failed.
func TestDaemonStartsAPackageThatFailedItsFirstStart(t *testing.T) {
	if testing.Short() {
		t.Skip("process drills")
	}
	ctx := context.Background()
	bins := packageBinaries(t)
	d := newDrill(t)
	notesGate, runnerGate := gatedPackage(t, d, bins["notes-extension"]), gatedPackage(t, d, bins["runner-extension"])
	open := func(gates ...string) {
		for _, g := range gates {
			if err := os.WriteFile(g, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	service := filepath.Join(d.root, "service.json")
	raw, _ := json.Marshal(notes.ServiceFile{Notes: []notes.Note{{ID: "read", Rev: "r1", Text: "from the source", At: extensionNoteTime}}})
	if err := os.WriteFile(service, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d.config, lateConfig(service, false), 0o600); err != nil {
		t.Fatal(err)
	}
	d.extra = []string{"--webhook-addr", "127.0.0.1:0"}
	d.start("")
	pid := d.cmd.Process.Pid

	// The packages check their config in processes of their own, which start;
	// those the apply then starts don't.
	open(notesGate, runnerGate)
	with := lateConfig(service, true)
	v, err := d.c.ValidateConfig(ctx, with)
	if err != nil || !v.Valid {
		t.Fatalf("validate: %+v %v", v, err)
	}
	for _, g := range []string{notesGate, runnerGate} {
		if err := os.Remove(g); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.c.ApplyConfig(ctx, with, v.CandidateHash, "1", "add-packages"); err != nil {
		t.Fatal(err)
	}

	packages := func() string {
		h, err := d.c.Health(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return h.Components["packages"]
	}
	if got := packages(); got != "not_started" {
		t.Fatalf("packages component %q, want not_started", got)
	}
	doctor := func(name string) client.Check {
		r, err := d.c.Doctor(ctx, false)
		if err != nil {
			t.Fatal(err)
		}
		return check(r, name)
	}
	for _, name := range []string{"notes", "runner"} {
		if c := doctor("extensions"); c.Status != "fail" || !slices.ContainsFunc(c.Items, func(i string) bool {
			return strings.HasPrefix(i, name+": ") && strings.Contains(i, "handshake_failed") && strings.Contains(i, "trying again at")
		}) {
			t.Fatalf("doctor doesn't say why %s isn't running: %+v", name, c)
		}
	}

	if c := doctor("config"); c.Status != "warn" || c.Code != "disk_unchecked" || !slices.Equal(c.Items, []string{"notes", "runner"}) {
		t.Fatalf("doctor on the config of packages that haven't started: %+v", c)
	}

	addr := listenerAddr.FindStringSubmatch(doctor("webhooks").Detail)
	if addr == nil {
		t.Fatal("no webhook listener")
	}
	post := func(path string) (int, string) {
		res, err := http.Post("http://"+addr[1]+path, "application/json", bytes.NewReader([]byte(`{}`)))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		return res.StatusCode, res.Header.Get("Retry-After")
	}
	if code, after := post("/notes/ops"); code != http.StatusServiceUnavailable || after == "" {
		t.Fatalf("webhook of a package that isn't running: %d, Retry-After %q", code, after)
	}
	// The control: a path no package has is still not found.
	if code, _ := post("/nobody/ops"); code != http.StatusNotFound {
		t.Fatalf("webhook of no package: %d", code)
	}

	submit := func(typ, id string) string {
		e, err := d.c.SubmitEvent(ctx, client.EventRequest{ScopeID: "ops", Type: typ, DeliveryID: id, CorrelationKey: &client.Key{Source: "late", ExternalID: id}}, "submit-"+id)
		if err != nil {
			t.Fatal(err)
		}
		return e.ID
	}
	route := func(id string) client.EventRoute {
		r, err := d.c.EventRoute(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	own, later := submit(notes.Changed, "own"), submit("ops.deploy", "later")
	for _, id := range []string{own, later} {
		d.until("the event tried and kept", 20*time.Second, func() bool { return route(id).Attempts >= 2 })
		if r := route(id); r.Routed || r.Reason != runtime.RouteHandlerNotRunning {
			t.Fatalf("event for a route whose package isn't running: %+v", r)
		}
	}

	// The notes package starts: both Events are routed, the second to Work on
	// an executor whose package still hasn't started, which waits for it.
	open(notesGate)
	d.until("the kept events routed", 40*time.Second, func() bool { return route(own).Routed && route(later).Routed })
	if r := route(own); r.Route != "notes" || r.RoutedWorkID != "notes/own" {
		t.Fatalf("the package's own event: %+v", r)
	}
	r := route(later)
	if r.Route != "incoming" || r.RoutedWorkID == "" {
		t.Fatalf("the later route's event: %+v", r)
	}
	d.settle()
	if w, err := d.c.Work(ctx, r.RoutedWorkID); err != nil || w.State != "ready" || len(d.executions(r.RoutedWorkID)) != 0 {
		t.Fatalf("work on an executor that isn't running: %+v %v, runs %+v", w, err, d.executions(r.RoutedWorkID))
	}
	open(runnerGate)
	completed := func(id string) func() bool {
		return func() bool { w, err := d.c.Work(ctx, id); return err == nil && w.State == "completed" }
	}
	d.until("the work on the late executor", 40*time.Second, completed(r.RoutedWorkID))
	d.until("the note's work", 20*time.Second, completed("notes/own"))

	// Its source is read and its webhook taken, as if it had started first
	// time.
	d.until("the note its source reads", 20*time.Second, completed("notes/read"))
	if code, _ := post("/notes/ops"); code == http.StatusServiceUnavailable || code == http.StatusNotFound {
		t.Fatalf("webhook of the started package: %d", code)
	}
	if got := packages(); got != "ready" {
		t.Fatalf("packages component %q, want ready", got)
	}
	for _, id := range []string{own, later} {
		if r := route(id); r.Disposition == runtime.DispositionFailed {
			t.Fatalf("a kept event was failed: %+v", r)
		}
	}
	if d.cmd.Process.Pid != pid || d.starts != 1 {
		t.Fatal("the daemon restarted")
	}
}

// TestDaemonSaysAPackageStoppedAndCannotStart (#1564): a running package is
// killed and can't be started again. Until it can, doctor fails and says when
// it stopped and why it isn't back, and neither the health endpoint nor the
// extension list has it running. Once it is back, doctor says when.
//
// Its part of the config can't be checked meanwhile (#1619): doctor says that,
// not that the config is wrong, without waiting for the package, and an apply
// is refused.
func TestDaemonSaysAPackageStoppedAndCannotStart(t *testing.T) {
	if testing.Short() {
		t.Skip("process drills")
	}
	ctx := context.Background()
	bins := packageBinaries(t)
	d := newDrill(t)
	gates := []string{gatedPackage(t, d, bins["notes-extension"]), gatedPackage(t, d, bins["runner-extension"])}
	service := filepath.Join(d.root, "service.json")
	raw, _ := json.Marshal(notes.ServiceFile{})
	for path, data := range map[string][]byte{gates[0]: nil, gates[1]: nil, service: raw, d.config: lateConfig(service, true)} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	d.start("")
	// state is the packages component and whether notes is listed as running;
	// doctor is the extensions check with its item for notes.
	state := func() (component string, running bool) {
		h, err := d.c.Health(ctx)
		if err != nil {
			t.Fatal(err)
		}
		listed, err := d.c.Extensions(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return h.Components["packages"], slices.ContainsFunc(listed, func(x client.ExtensionTitle) bool { return x.Name == "notes" && x.Running })
	}
	var disk client.Check
	doctor := func() (c client.Check, item string) {
		began := time.Now()
		r, err := d.c.Doctor(ctx, false)
		if err != nil {
			t.Fatal(err)
		}
		if took := time.Since(began); took >= extproc.ValidateTimeout {
			t.Fatalf("doctor took %s", took)
		}
		c, disk = check(r, "extensions"), check(r, "config")
		if i := slices.IndexFunc(c.Items, func(i string) bool { return strings.HasPrefix(i, "notes ") }); i >= 0 {
			item = c.Items[i]
		}
		return c, item
	}
	if component, running := state(); component != "ready" || !running {
		t.Fatalf("control: packages %q, notes running %t", component, running)
	}
	if c, item := doctor(); c.Status != "ok" || !strings.Contains(item, ": running, ") || !strings.Contains(item, ", 0 restart(s)") {
		t.Fatalf("control: %q, %+v", item, c)
	}
	if disk.Code != "current" {
		t.Fatalf("control: config %+v", disk)
	}
	cfg := lateConfig(service, true)
	valid, err := d.c.ValidateConfig(ctx, cfg)
	if err != nil || !valid.Valid {
		t.Fatalf("control: validate: %+v %v", valid, err)
	}

	if err := os.Remove(gates[0]); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("pkill", "-KILL", "-P", strconv.Itoa(d.cmd.Process.Pid), "-f", bins["notes-extension"]).CombinedOutput(); err != nil {
		t.Fatalf("pkill: %v %s", err, out)
	}
	d.until("the package stopped", 20*time.Second, func() bool { component, running := state(); return component == "stopped" && !running })
	if c, item := doctor(); c.Status != "fail" || c.Code != "handshake_failed" || !strings.Contains(item, ": stopped at ") || !strings.Contains(item, " time(s); trying again at ") {
		t.Fatalf("stopped: %q, %+v", item, c)
	}
	if disk.Status != "warn" || disk.Code != "disk_unchecked" || !slices.Equal(disk.Items, []string{"notes"}) {
		t.Fatalf("stopped: config %+v", disk)
	}
	if _, err := d.c.ApplyConfig(ctx, cfg, valid.CandidateHash, "1", "while-stopped"); err == nil || !strings.Contains(err.Error(), "the notes extension isn't running or didn't answer") || strings.Contains(err.Error(), "rejected by") {
		t.Fatalf("stopped: apply: %v", err)
	}

	if err := os.WriteFile(gates[0], nil, 0o600); err != nil {
		t.Fatal(err)
	}
	d.until("the package back", 60*time.Second, func() bool { component, running := state(); return component == "ready" && running })
	if c, item := doctor(); c.Status != "warn" || c.Code != "extension_restarted" || !strings.Contains(item, ": running, ") || !strings.Contains(item, ", 1 restart(s), 1 in the last hour, last at ") {
		t.Fatalf("back: %q, %+v", item, c)
	}
	if disk.Code != "current" {
		t.Fatalf("back: config %+v", disk)
	}
}
