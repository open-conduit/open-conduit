package cli

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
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
				if o.StartConfig != "" {
					o.Ending(MovedWork{Ends: []client.EndedWork{{WorkID: "work/1", ScopeID: "old", Source: "pagerduty"}}})
				}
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
	} else if !strings.Contains(msg, "Starting on this config ends 1 unfinished Work") || !strings.Contains(msg, "work/1 in scope old (from pagerduty)") {
		t.Fatalf("serve --restore doesn't say what its start config ends: %q", msg)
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

// TestRestorePasswordSources: backup restore and serve --restore name where
// the restore takes the database's and the archive's passwords from (a
// command with its args in order, or a file made absolute), and refuse them
// on a command that restores no named location.
func TestRestorePasswordSources(t *testing.T) {
	root := t.TempDir()
	var got RestoreOptions
	var restored int
	run := func(args ...string) (string, int) {
		var out, errOut bytes.Buffer
		record := func(_ context.Context, _, _ string, o RestoreOptions) (BackupInfo, error) {
			got, restored = o, restored+1
			return BackupInfo{InPlace: &InPlaceReport{Check: &StateReport{OK: true}}}, nil
		}
		e := Env{Getenv: func(k string) string {
			if k == "OPEN_CONDUIT_DATA_DIR" {
				return filepath.Join(root, "state")
			}
			return ""
		}, Cwd: root, Serve: func(ServeRequest) int { return 0 },
			State: &StateOps{RestoreInPlace: record, Restore: record}}
		code := RunOperator("test", "abc", args, e, &out, &errOut)
		return errOut.String(), code
	}
	for _, args := range [][]string{
		{"backup", "restore", "b", "--to", "d", "--database-location", "host=db dbname=c search_path=oc", "--database-password-command", "/usr/bin/aws", "--database-password-arg", "rds", "--database-password-arg", "generate-db-auth-token", "--archive", "postgres", "--archive-location", "host=db dbname=c search_path=oc_archive", "--archive-password-file", "pw"},
		{"backup", "restore", "b", "--in-place", "--database-location", "host=db dbname=c search_path=oc", "--database-password-command", "/usr/bin/aws", "--database-password-arg", "rds", "--database-password-arg", "generate-db-auth-token", "--archive", "postgres", "--archive-location", "host=db dbname=c search_path=oc_archive", "--archive-password-file", "pw"},
		{"serve", "--restore", "b", "--restore-database-location", "host=db dbname=c search_path=oc", "--restore-database-password-command", "/usr/bin/aws", "--restore-database-password-arg", "rds", "--restore-database-password-arg", "generate-db-auth-token", "--restore-archive", "postgres", "--restore-archive-location", "host=db dbname=c search_path=oc_archive", "--restore-archive-password-file", "pw"},
	} {
		got = RestoreOptions{}
		msg, code := run(args...)
		if code != 0 {
			t.Fatalf("%v: %d %q", args[:2], code, msg)
		}
		if p := got.DatabasePassword; p == nil || p.Command != "/usr/bin/aws" || strings.Join(p.Args, " ") != "rds generate-db-auth-token" || p.File != "" {
			t.Fatalf("%v: database password %+v", args[:2], p)
		}
		if p := got.ArchivePassword; p == nil || p.File != filepath.Join(root, "pw") || p.Command != "" || len(p.Args) != 0 {
			t.Fatalf("%v: archive password %+v", args[:2], p)
		}
	}
	// The negative control: without the flags a restore names no source.
	got = RestoreOptions{}
	if msg, code := run("backup", "restore", "b", "--to", "d", "--database-location", "host=db dbname=c search_path=oc"); code != 0 || got.DatabasePassword != nil || got.ArchivePassword != nil {
		t.Fatalf("no password flags: %d %q %+v", code, msg, got)
	}
	restored = 0
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"serve", "--restore-database-password-file", "pw"}, "go with --restore BUNDLE"},
		{[]string{"serve", "--restore-replica", "r", "--restore-archive-password-command", "/bin/pw"}, "go with --restore BUNDLE"},
		{[]string{"backup", "restore-replica", "r", "--to", "d", "--database-password-file", "pw"}, "go with backup restore BUNDLE"},
		{[]string{"backup", "verify", "b", "--archive-password-file", "pw"}, "go with backup restore BUNDLE"},
	} {
		if msg, code := run(c.args...); code == 0 || !strings.Contains(msg, c.want) {
			t.Errorf("%v: %d %q, want it refused with %q", c.args, code, msg, c.want)
		}
	}
	if restored != 0 {
		t.Fatalf("a refused command restored %d times", restored)
	}
}

// TestRestoreDatabaseBackend: backup restore names the backend the database
// is restored into, with --to or --in-place, and the other backup commands
// refuse the flag.
func TestRestoreDatabaseBackend(t *testing.T) {
	root := t.TempDir()
	var got RestoreOptions
	var restored int
	run := func(args ...string) (string, int) {
		var out, errOut bytes.Buffer
		record := func(_ context.Context, _, _ string, o RestoreOptions) (BackupInfo, error) {
			got, restored = o, restored+1
			return BackupInfo{InPlace: &InPlaceReport{Check: &StateReport{OK: true}}}, nil
		}
		e := Env{Getenv: func(k string) string {
			if k == "OPEN_CONDUIT_DATA_DIR" {
				return filepath.Join(root, "state")
			}
			return ""
		}, Cwd: root, Serve: func(ServeRequest) int { return 0 },
			State: &StateOps{RestoreInPlace: record, Restore: record, Verify: func(_ context.Context, _ string, o RestoreOptions) (BackupInfo, error) {
				restored++
				return BackupInfo{}, nil
			}}}
		code := RunOperator("test", "abc", args, e, &out, &errOut)
		return errOut.String(), code
	}
	for _, args := range [][]string{
		{"backup", "restore", "b", "--to", "d", "--database-backend", "postgres", "--database-location", "host=db dbname=c search_path=oc"},
		{"backup", "restore", "b", "--in-place", "--database-backend", "postgres", "--database-location", "host=db dbname=c search_path=oc"},
	} {
		got = RestoreOptions{}
		if msg, code := run(args...); code != 0 || got.DatabaseBackend != "postgres" {
			t.Fatalf("%v: %d %q %+v", args, code, msg, got)
		}
	}
	// The negative control: without the flag the restore names none.
	got = RestoreOptions{}
	if msg, code := run("backup", "restore", "b", "--to", "d"); code != 0 || got.DatabaseBackend != "" {
		t.Fatalf("no backend flag: %d %q %+v", code, msg, got)
	}
	restored = 0
	for _, args := range [][]string{
		{"backup", "verify", "b", "--database-backend", "postgres"},
		{"backup", "restore-replica", "r", "--to", "d", "--database-backend", "postgres"},
	} {
		if msg, code := run(args...); code == 0 || !strings.Contains(msg, "--database-backend goes with backup restore BUNDLE") {
			t.Errorf("%v: %d %q, want it refused", args, code, msg)
		}
	}
	if restored != 0 {
		t.Fatalf("a refused command ran %d times", restored)
	}
}
