package cli

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// TestRestoreInPlaceCommands: backup restore --in-place restores into the
// daemon's own state directory and takes no --to; serve --restore restores
// in place, once, before serving, and doesn't serve when the restore fails
// or the restored directory's check does; service install refuses
// --restore, which would run on every start.
func TestRestoreInPlaceCommands(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, "state")
	type call struct {
		bundle, stateDir string
		once             bool
	}
	var calls []call
	var artifacts, startConfig, archive, archiveLocation string
	var artifactArgs []string
	var served int
	var result BackupInfo
	var failure error
	run := func(args ...string) (string, int) {
		var out, errOut bytes.Buffer
		e := Env{Getenv: func(k string) string {
			if k == "OPEN_CONDUIT_DATA_DIR" {
				return state
			}
			return ""
		}, Cwd: root, Serve: func(ServeRequest) int { served++; return 0 },
			State: &StateOps{RestoreInPlace: func(_ context.Context, bundle, stateDir string, o RestoreOptions) (BackupInfo, error) {
				calls = append(calls, call{bundle, stateDir, o.Once})
				artifacts, startConfig, artifactArgs = o.ArtifactBackend, o.StartConfig, o.ArtifactArgs
				archive, archiveLocation = o.ArchiveBackend, o.ArchiveLocation
				return result, failure
			}},
			Service: &ServiceHost{GOOS: "linux", Executable: "/opt/oc/open-conduit"}}
		code := RunOperator("test", "abc", args, e, &out, &errOut)
		return errOut.String(), code
	}
	ok := BackupInfo{InPlace: &InPlaceReport{Check: &StateReport{OK: true}}}

	result = ok
	if msg, code := run("backup", "restore", "b", "--in-place"); code != 0 || len(calls) != 1 || calls[0] != (call{filepath.Join(root, "b"), state, false}) {
		t.Fatalf("--in-place: %d %q %+v", code, msg, calls)
	}
	if msg, code := run("backup", "restore", "b", "--in-place", "--to", "x"); code == 0 || !strings.Contains(msg, "not both") {
		t.Fatalf("--in-place --to: %d %q", code, msg)
	}
	result = BackupInfo{InPlace: &InPlaceReport{Check: &StateReport{OK: false}}}
	if _, code := run("backup", "restore", "b", "--in-place"); code != 1 {
		t.Fatalf("a failed check exits %d", code)
	}

	calls = nil
	result = ok
	if msg, code := run("serve", "--restore", "b", "--restore-artifacts", "files", "--restore-start-config", "new.json"); code != 0 || served != 1 || len(calls) != 1 || !calls[0].once || artifacts != "files" || startConfig != filepath.Join(root, "new.json") {
		t.Fatalf("serve --restore: %d %q served %d %+v", code, msg, served, calls)
	}
	// A provider's args reach the restore in order, one flag per arg.
	calls, served = nil, 0
	for _, args := range [][]string{
		{"serve", "--restore", "b", "--restore-artifacts", "s3", "--restore-artifacts-location", "s3://b?region=r", "--restore-artifacts-command", "/bin/oc", "--restore-artifacts-arg", "extension-run", "--restore-artifacts-arg", "aws", "--restore-artifacts-arg", "artifact-provider"},
		{"backup", "restore", "b", "--in-place", "--artifacts", "s3", "--artifacts-location", "s3://b?region=r", "--artifacts-command", "/bin/oc", "--artifacts-arg", "extension-run", "--artifacts-arg", "aws", "--artifacts-arg", "artifact-provider"},
	} {
		artifactArgs = nil
		if msg, code := run(args...); code != 0 || strings.Join(artifactArgs, " ") != "extension-run aws artifact-provider" {
			t.Fatalf("%v: %d %q, args %q", args[:2], code, msg, artifactArgs)
		}
	}
	// The event archive a restore imports into reaches it from either command.
	for _, args := range [][]string{
		{"serve", "--restore", "b", "--restore-archive", "postgres", "--restore-archive-location", "host=db dbname=c search_path=oc_archive"},
		{"backup", "restore", "b", "--in-place", "--archive", "postgres", "--archive-location", "host=db dbname=c search_path=oc_archive"},
	} {
		archive, archiveLocation = "", ""
		if msg, code := run(args...); code != 0 || archive != "postgres" || archiveLocation != "host=db dbname=c search_path=oc_archive" {
			t.Fatalf("%v: %d %q, archive %q at %q", args[:2], code, msg, archive, archiveLocation)
		}
	}
	served = 1
	if msg, code := run("serve", "--restore-artifacts-arg", "x"); code == 0 || !strings.Contains(msg, "go with --restore") {
		t.Fatalf("--restore-artifacts-arg alone: %d %q", code, msg)
	}
	failure = errors.New("bad bundle")
	if _, code := run("serve", "--restore", "b"); code != 1 || served != 1 {
		t.Fatalf("a failed restore served: %d, served %d", code, served)
	}
	failure, result = nil, BackupInfo{InPlace: &InPlaceReport{Check: &StateReport{OK: false}}}
	if _, code := run("serve", "--restore", "b"); code != 1 || served != 1 {
		t.Fatalf("a failed check served: %d, served %d", code, served)
	}
	// The negative control: serve without --restore restores nothing.
	calls = nil
	if _, code := run("serve"); code != 0 || served != 2 || len(calls) != 0 {
		t.Fatalf("plain serve: %d, served %d, %+v", code, served, calls)
	}

	if msg, code := run("serve", "--restore-artifacts", "files"); code == 0 || !strings.Contains(msg, "go with --restore") || served != 2 {
		t.Fatalf("--restore-artifacts alone: %d %q", code, msg)
	}
	if msg, code := run("serve", "--restore-start-config", "new.json"); code == 0 || !strings.Contains(msg, "goes with --restore") || served != 2 {
		t.Fatalf("--restore-start-config alone: %d %q", code, msg)
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"serve", "--restore", "b", "--restore-replica", "r"}, "alternatives"},
		{[]string{"serve", "--restore-artifacts-from", "a"}, "go with --restore-replica"},
		{[]string{"serve", "--restore-archive-from", "a"}, "go with --restore-replica"},
		{[]string{"serve", "--restore-replica", "r", "--restore-database-location", "l"}, "doesn't apply"},
		{[]string{"serve", "--restore-archive", "postgres"}, "go with --restore BUNDLE"},
		{[]string{"serve", "--restore-replica", "r", "--restore-archive-location", "l"}, "go with --restore BUNDLE"},
		{[]string{"backup", "restore-replica", "r", "--to", "d", "--archive", "postgres"}, "--archive-from DIR"},
		{[]string{"service", "install", "--restore-replica", "r"}, "takes no --restore"},
		{[]string{"backup", "restore-replica", "r"}, "--to DIR"},
		{[]string{"backup", "restore-replica", "r", "--to", "d", "--in-place"}, "--to DIR"},
	} {
		if msg, code := run(c.args...); code == 0 || !strings.Contains(msg, c.want) {
			t.Errorf("%v: %d %q, want it refused with %q", c.args, code, msg, c.want)
		}
	}
	if msg, code := run("service", "install", "--restore", "b"); code == 0 || !strings.Contains(msg, "takes no --restore") {
		t.Fatalf("service install --restore: %d %q", code, msg)
	}
}

// TestRestoreGetsThePolicyHoweverItWasSupplied: serve --policy and
// OPEN_CONDUIT_POLICY give a restore the same policy, and the flag wins.
func TestRestoreGetsThePolicyHoweverItWasSupplied(t *testing.T) {
	root := t.TempDir()
	for _, c := range []struct {
		name, env string
		args      []string
		want      string
	}{
		{"flag", "", []string{"serve", "--policy", "flag.json", "--restore", "b"}, "flag.json"},
		{"variable", "env.json", []string{"serve", "--restore", "b"}, "env.json"},
		{"flag over variable", "env.json", []string{"serve", "--policy", "flag.json", "--restore", "b"}, "flag.json"},
		{"backup restore", "env.json", []string{"backup", "restore", "b", "--in-place"}, "env.json"},
		{"none", "", []string{"serve", "--restore", "b"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			var got string
			var out, errOut bytes.Buffer
			e := Env{Getenv: func(k string) string {
				switch k {
				case "OPEN_CONDUIT_DATA_DIR":
					return filepath.Join(root, "state")
				case "OPEN_CONDUIT_POLICY":
					return c.env
				}
				return ""
			}, Cwd: root, Serve: func(ServeRequest) int { return 0 },
				State: &StateOps{RestoreInPlace: func(_ context.Context, _, _ string, o RestoreOptions) (BackupInfo, error) {
					got = o.PolicyPath
					return BackupInfo{InPlace: &InPlaceReport{Check: &StateReport{OK: true}}}, nil
				}}}
			if code := RunOperator("test", "abc", c.args, e, &out, &errOut); code != 0 {
				t.Fatalf("exit %d: %s", code, errOut.String())
			}
			want := c.want
			if want != "" {
				want = filepath.Join(root, want)
			}
			if got != want {
				t.Fatalf("policy path %q, want %q", got, want)
			}
		})
	}
}
