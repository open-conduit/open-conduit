package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/cli"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/observability"
)

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

func TestUsageNoticeIsShownOncePerStateDirectory(t *testing.T) {
	on := func(dir string) Options {
		return Options{StateDir: dir, Version: "1.2.3", TelemetryKey: "phc_test"}
	}
	shown := func(o Options) string {
		t.Helper()
		var out bytes.Buffer
		if err := UsageNotice(&out, o); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	dir := filepath.Join(t.TempDir(), "state")

	// While nothing would be sent there is nothing to say, and saying nothing
	// doesn't use up the one time.
	for name, o := range map[string]Options{
		"opted out": {StateDir: dir, Version: "1.2.3", NoTelemetry: true, TelemetryKey: "phc_test"},
		"dev build": {StateDir: dir, Version: "dev", TelemetryKey: "phc_test"},
		"no key":    {StateDir: dir, Version: "1.2.3"},
	} {
		if got := shown(o); got != "" {
			t.Errorf("%s: shown %q", name, got)
		}
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("with reports off, the notice touched the state directory: %v", err)
	}
	// Nor does a notice that nobody could have seen.
	if err := UsageNotice(failingWriter{}, on(dir)); err == nil {
		t.Fatal("a notice that couldn't be written reported no error")
	}

	first := shown(on(dir))
	for _, want := range []string{
		"anonymous usage reports", "version and operating system", "random install ID", "scopes", "Work items and runs", "built-in extensions",
		"code, repositories, issues or prompts", "IP address",
		"serve --no-telemetry", "service install --no-telemetry", "OPEN_CONDUIT_NO_TELEMETRY=1", "DO_NOT_TRACK=1",
		"https://open-conduit.github.io/open-conduit/reference/telemetry/",
	} {
		if !strings.Contains(first, want) {
			t.Errorf("the notice lacks %q:\n%s", want, first)
		}
	}
	if again := shown(on(dir)); again != "" {
		t.Errorf("shown a second time: %q", again)
	}
	if other := shown(on(t.TempDir())); other != first {
		t.Errorf("another state directory's first start: %q", other)
	}
	// An install that was reporting before there was a notice was never told.
	old := t.TempDir()
	if _, _, err := installID(old); err != nil {
		t.Fatal(err)
	}
	if got := shown(on(old)); got != first {
		t.Errorf("an install that was already reporting: %q", got)
	}
}

// A daemon says its reports are on before it sends the first, and never
// again on that state directory; one that service install announced says
// nothing, and one with reports off says and sends nothing.
func TestServeShowsTheUsageNoticeBeforeItSends(t *testing.T) {
	// serve runs a daemon until it has reported its start (or, with reports
	// off, until it serves) and returns its log as it was at the first event,
	// its whole log and the events.
	serve := func(t *testing.T, state string, off bool) (atFirst, log string, events []string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(state, "config.json"), []byte(takeoverConfig), 0o600); err != nil {
			t.Fatal(err)
		}
		w := &signalWriter{want: "open-conduit serving", seen: make(chan struct{})}
		started := make(chan struct{})
		var once sync.Once
		srv, got := fakePostHog(t, func(c captured) {
			once.Do(func() { atFirst = w.text() })
			if c.Event == "daemon_started" {
				close(started)
			}
		})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			done <- Serve(ctx, Options{StateDir: state, ConfigPath: filepath.Join(state, "config.json"), Socket: filepath.Join(state, "m.sock"),
				ToolbeltDir: state, Log: w, NoTunnel: true, NoTelemetry: off, BackupInterval: -1, PollInterval: 10 * time.Millisecond,
				Version: "1.2.3", TelemetryURL: srv.URL, TelemetryKey: "phc_test"})
		}()
		ready := started
		if off {
			ready = w.seen
		}
		select {
		case <-ready:
		case err := <-done:
			t.Fatalf("the daemon stopped: %v\n%s", err, w.text())
		case <-time.After(time.Minute):
			t.Fatalf("the daemon never got going\n%s", w.text())
		}
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("stop: %v\n%s", err, w.text())
			}
		case <-time.After(time.Minute):
			t.Fatalf("the daemon didn't stop\n%s", w.text())
		}
		for _, e := range got() {
			events = append(events, e.Event)
		}
		return atFirst, w.text(), events
	}

	t.Run("first start", func(t *testing.T) {
		state := shortDir(t)
		atFirst, log, events := serve(t, state, false)
		if len(events) == 0 || events[0] != "install" {
			t.Fatalf("events %v", events)
		}
		if !strings.Contains(atFirst, usageNotice) || strings.Count(log, usageNotice) != 1 {
			t.Fatalf("the log at the first event:\n%s\nand at the end:\n%s", atFirst, log)
		}
		if _, log, events := serve(t, state, false); strings.Contains(log, usageNotice) || len(events) == 0 {
			t.Fatalf("a second start sent %v and logged:\n%s", events, log)
		}
	})
	t.Run("after service install", func(t *testing.T) {
		state := shortDir(t)
		var out bytes.Buffer
		env := cli.Env{Getenv: func(k string) string { return map[string]string{"HOME": state}[k] }, Cwd: state,
			Service: &cli.ServiceHost{GOOS: "linux", Executable: "/opt/oc/open-conduit", LookPath: func(string) (string, error) { return "", errors.New("not found") },
				Run: func(string, ...string) (string, error) { return "ActiveState=inactive\nMainPID=0\n", nil }},
			UsageNotice: func(w io.Writer, stateDir string, off bool) error {
				return UsageNotice(w, Options{Version: "1.2.3", TelemetryKey: "phc_test", StateDir: stateDir, NoTelemetry: off})
			}}
		if code := cli.RunOperator("1.2.3", "abc", []string{"--data-dir", state, "service", "install", "--no-start"}, env, &out, &out); code != 0 || strings.Count(out.String(), usageNotice) != 1 {
			t.Fatalf("service install: %d\n%s", code, out.String())
		}
		// The install event is still the daemon's to send.
		if _, log, events := serve(t, state, false); strings.Contains(log, usageNotice) || len(events) == 0 || events[0] != "install" {
			t.Fatalf("the service's first start sent %v and logged:\n%s", events, log)
		}
	})
	t.Run("reports off", func(t *testing.T) {
		if _, log, events := serve(t, shortDir(t), true); strings.Contains(log, usageNotice) || len(events) != 0 {
			t.Fatalf("with reports off it sent %v and logged:\n%s", events, log)
		}
	})
}

// The notice points at the telemetry page for the full list of what is sent,
// so the page's tables name each event and, for each, every field it carries
// and none it doesn't.
func TestTheTelemetryPageListsEverythingSent(t *testing.T) {
	// Each kind of event, as the daemon sends it.
	sent := map[string][]string{}
	var mu sync.Mutex
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("capture body: %v", err)
			return
		}
		var fields []string
		properties, _ := body["properties"].(map[string]any)
		delete(body, "properties")
		for _, m := range []map[string]any{body, properties} {
			for k := range m {
				fields = append(fields, k)
			}
		}
		slices.Sort(fields)
		event, _ := body["event"].(string)
		mu.Lock()
		sent[event] = fields
		mu.Unlock()
		if event == "daemon_heartbeat" {
			cancel()
		}
	}))
	defer srv.Close()
	u, err := newUsageReporter(Options{StateDir: t.TempDir(), Version: "1.2.3", TelemetryURL: srv.URL, TelemetryKey: "phc_test"})
	if err != nil {
		t.Fatal(err)
	}
	// Something of everything the reports count, so that no field is left out
	// for want of it.
	snap := &config.Snapshot{
		Scopes: map[domain.ID]*config.EffectiveScope{"a": {Enabled: true,
			Extensions: []config.Extension{{Name: "gh", Type: "github"}, {Name: "mine", Type: "acme"}},
			Bindings:   []config.Binding{{Name: "agent", Executor: "claude-code"}}}},
		Connections: []config.Connection{{ID: "gh", Type: "github"}},
	}
	u.known = map[string]bool{"github": true, "claude-code": true}
	_ = u.Export(ctx, []observability.Record{{Name: "work.created"}, {Name: "execution.completed"}, {Name: "execution.failed"}})
	u.run(ctx, time.Millisecond, func() *config.Snapshot { return snap })
	u.stop(snap, errors.New("boom"))

	data, err := os.ReadFile("../../site/src/content/docs/reference/telemetry.md")
	if err != nil {
		t.Fatal(err)
	}
	page := string(data)
	listed := map[string][]string{}
	for _, row := range tableRows(t, page, "| Event |") {
		for _, event := range codeWords(row[0]) {
			listed[event] = []string{}
		}
	}
	for _, row := range tableRows(t, page, "| Field |") {
		events := codeWords(row[1])
		if row[1] == "every event" {
			for event := range listed {
				events = append(events, event)
			}
		}
		if len(events) == 0 {
			t.Errorf("the page doesn't say which events carry %s: %q", row[0], row[1])
		}
		for _, event := range events {
			if _, ok := listed[event]; !ok {
				t.Errorf("the page has %s on %s, which its events table lacks", row[0], event)
			}
			listed[event] = append(listed[event], codeWords(row[0])...)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	for event, fields := range sent {
		if _, ok := listed[event]; !ok {
			t.Errorf("the telemetry page doesn't list the event %s", event)
			continue
		}
		for _, f := range fields {
			if !slices.Contains(listed[event], f) {
				t.Errorf("%s carries %s, which the telemetry page doesn't list for it", event, f)
			}
		}
	}
	for event, fields := range listed {
		for _, f := range fields {
			if !slices.Contains(sent[event], f) {
				t.Errorf("the telemetry page lists %s on %s, which isn't sent", f, event)
			}
		}
	}
}

// tableRows are the cells of each row of the page's table whose header row
// starts with header.
func tableRows(t *testing.T, page, header string) [][]string {
	t.Helper()
	_, table, ok := strings.Cut(page, "\n"+header)
	if !ok {
		t.Fatalf("the page has no table starting %q", header)
	}
	table, _, _ = strings.Cut(table, "\n\n")
	var rows [][]string
	for _, line := range strings.Split(table, "\n")[2:] {
		cells := strings.Split(strings.Trim(line, "| "), "|")
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
		}
		rows = append(rows, cells)
	}
	return rows
}

// codeWords are what s has in backticks.
func codeWords(s string) []string {
	var out []string
	for i, part := range strings.Split(s, "`") {
		if i%2 == 1 {
			out = append(out, part)
		}
	}
	return out
}
