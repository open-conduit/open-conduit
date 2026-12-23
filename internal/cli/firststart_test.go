package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/internal/cli/upgrade"
)

func TestFirstStartNotice(t *testing.T) {
	for bytes, want := range map[int64]string{
		0:              "depends on the size",
		100_000_000:    "(about 100 MB) before the daemon answers, and no agent runs meanwhile. That takes about a minute or less.",
		2_600_000_000:  "(about 2.6 GB) before the daemon answers, and no agent runs meanwhile. That takes roughly 1 to 3 minutes.",
		20_000_000_000: "roughly 6 to 17 minutes",
	} {
		if got := (FirstStart{Bytes: bytes}).Notice(); !strings.Contains(got, want) || !strings.Contains(got, "Don't restart it") {
			t.Errorf("%d bytes: %q lacks %q", bytes, got, want)
		}
	}
}

// upgrade says what the release's first start does before it installs it, and
// upgrade --check says it too; a release that changes nothing says nothing.
func TestUpgradeWarnsOfASlowFirstStart(t *testing.T) {
	inner := releaseServer(t)
	formats := `{"sqlite":{"schema":1,"records":13}}`
	mux := http.NewServeMux()
	mux.Handle("/", inner.Config.Handler)
	mux.HandleFunc("GET /repos/"+upgrade.Repo+"/releases/latest", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"tag_name": "v2.0.0", "assets": [{"name": "` + upgrade.FormatsAsset + `"}]}`))
	})
	mux.HandleFunc("GET /"+upgrade.Repo+"/releases/download/v2.0.0/"+upgrade.FormatsAsset, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(formats)) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	root := t.TempDir()
	u := &upgrade.Updater{Executable: filepath.Join(root, "open-conduit"), API: srv.URL, Download: srv.URL, GOOS: "linux", GOARCH: "amd64", HTTP: srv.Client(), Verify: testVerify}
	ops := &StateOps{FirstStart: func(_ context.Context, _ string, f upgrade.Formats) *FirstStart {
		if f["sqlite"].Records <= 12 {
			return nil
		}
		return &FirstStart{RecordFormat: 12, ToRecordFormat: f["sqlite"].Records, Bytes: 2_600_000_000}
	}}
	run := func(args ...string) string {
		var out, errOut bytes.Buffer
		if code := RunOperator("1.8.0", "abc", append([]string{"upgrade"}, args...), Env{Getenv: func(k string) string { return map[string]string{"HOME": root}[k] }, Cwd: root, Updater: u, State: ops}, &out, &errOut); code != 0 {
			t.Fatalf("upgrade %v: %d %s", args, code, errOut.String())
		}
		return out.String()
	}
	const notice = "takes and verifies a backup of the state (about 2.6 GB)"
	if out := run("--check"); !strings.Contains(out, notice) {
		t.Fatalf("check: %q", out)
	}
	var res upgradeResult
	if out := run("--check", "--json"); json.Unmarshal([]byte(out), &res) != nil || res.FirstStart == nil || res.FirstStart.ToRecordFormat != 13 {
		t.Fatalf("check --json: %q", out)
	}
	for _, args := range [][]string{nil, {"--version", "2.0.0"}} {
		if out := run(args...); !strings.Contains(out, notice) || strings.Index(out, notice) > strings.Index(out, "installed open-conduit") {
			t.Fatalf("upgrade %v: %q", args, out)
		}
	}
	for _, same := range []string{`{"sqlite":{"schema":1,"records":12}}`, "not json"} {
		formats = same
		if out := run("--check"); strings.Contains(out, "backup") || !strings.Contains(out, "2.0.0 is out") {
			t.Fatalf("formats %q: %q", same, out)
		}
	}
}
