package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/open-conduit/open-conduit/client"
)

// raise sends this process sig and waits for the command to hear it.
func raise(t *testing.T, ctx context.Context, sig syscall.Signal) {
	t.Helper()
	if signal.Ignored(sig) {
		t.Skipf("run with %s ignored, which a command leaves so", sig)
	}
	if err := syscall.Kill(os.Getpid(), sig); err != nil {
		t.Fatal(err)
	}
	<-ctx.Done()
}

// An offline command a signal stops says so by its exit code, which is never
// the 1 a bad bundle gives.
func TestAStoppedOfflineCommandExitsAsOne(t *testing.T) {
	bad := errors.New("backup: database digest mismatch")
	for _, c := range []struct {
		name   string
		verify func(context.Context) error
		code   int
		says   string
	}{
		{"SIGTERM", func(ctx context.Context) error { raise(t, ctx, syscall.SIGTERM); return ctx.Err() }, 143, "stopped by SIGTERM before it finished\n"},
		{"SIGINT", func(ctx context.Context) error { raise(t, ctx, syscall.SIGINT); return context.Cause(ctx) }, 130, "stopped by SIGINT before it finished\n"},
		{"SIGHUP", func(ctx context.Context) error {
			raise(t, ctx, syscall.SIGHUP)
			return fmt.Errorf("swapping: %w", ctx.Err())
		}, 129, "stopped by SIGHUP before it finished: swapping: context canceled\n"},
		{"a bad bundle", func(context.Context) error { return bad }, 1, bad.Error()},
		{"finished all the same", func(ctx context.Context) error { raise(t, ctx, syscall.SIGTERM); return nil }, 0, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			code := RunOperator("test", "none", []string{"backup", "verify", "bundle"}, Env{Getenv: func(string) string { return "" }, Cwd: t.TempDir(),
				State: &StateOps{Verify: func(ctx context.Context, _ string, _ RestoreOptions) (BackupInfo, error) {
					return BackupInfo{}, c.verify(ctx)
				}}}, &out, &errOut)
			if code != c.code || !strings.Contains(errOut.String(), c.says) || c.code != 0 && out.Len() != 0 {
				t.Fatalf("exit %d, want %d: %q", code, c.code, errOut.String())
			}
		})
	}
}

// A signal during serve --restore is for the daemon it would start, even when
// the restore finished.
func TestASignalDuringServeRestoreStopsTheStart(t *testing.T) {
	for name, finish := range map[string]func(context.Context) error{
		"cut short": func(ctx context.Context) error { return ctx.Err() },
		"finished":  func(context.Context) error { return nil },
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			var errOut bytes.Buffer
			served := false
			code := RunOperator("test", "none", []string{"serve", "--restore", "bundle"}, Env{
				Getenv: func(k string) string { return map[string]string{"HOME": root}[k] }, Cwd: root,
				Serve: func(ServeRequest) int { served = true; return 0 },
				State: &StateOps{RestoreInPlace: func(ctx context.Context, _, _ string, _ RestoreOptions) (BackupInfo, error) {
					raise(t, ctx, syscall.SIGTERM)
					return BackupInfo{}, finish(ctx)
				}}}, &bytes.Buffer{}, &errOut)
			if code != 143 || served {
				t.Fatalf("exit %d, served %v: %q", code, served, errOut.String())
			}
		})
	}
}

// A command looks for what a killed one left before it writes, in the places
// it is about to write, and says in one line what that freed.
func TestOfflineCommandsClearLeftovers(t *testing.T) {
	cwd := t.TempDir()
	at := func(p string) string { return filepath.Join(cwd, p) }
	for _, c := range []struct {
		args   []string
		beside []string
	}{
		{[]string{"backup", "verify", "b"}, nil},
		{[]string{"backup", "create", "out/b"}, []string{at("out")}},
		{[]string{"backup", "fetch", "offsite", "b", "in/b"}, []string{at("in")}},
		{[]string{"backup", "restore", "b", "--to", "new/state"}, []string{at("new")}},
		{[]string{"backup", "restore-replica", "db", "--to", "new/state"}, []string{at("new")}},
		{[]string{"state", "check"}, nil},
	} {
		t.Run(strings.Join(c.args[:2], " "), func(t *testing.T) {
			var ran []string
			info := func() (BackupInfo, error) { ran = append(ran, "ran"); return BackupInfo{}, nil }
			var errOut bytes.Buffer
			code := RunOperator("test", "none", c.args, Env{Getenv: func(string) string { return "" }, Cwd: cwd, State: &StateOps{
				ClearLeftovers: func(beside ...string) ([]Leftover, error) {
					ran = append(ran, "cleared")
					if !slices.Equal(beside, c.beside) {
						t.Errorf("cleared beside %v, want %v", beside, c.beside)
					}
					return []Leftover{{Path: "/tmp/oc-verify-1", Bytes: 4e9}, {Path: "/tmp/oc-verify-2", Bytes: 35e8}}, errors.New("one\ntwo")
				},
				Verify:  func(context.Context, string, RestoreOptions) (BackupInfo, error) { return info() },
				Backup:  func(context.Context, string, string, string, BackupOptions) (BackupInfo, error) { return info() },
				Restore: func(context.Context, string, string, RestoreOptions) (BackupInfo, error) { return info() },
				FetchBundle: func(context.Context, string, string, string, RestoreOptions) (BackupInfo, error) {
					return info()
				},
				RestoreReplica: func(context.Context, string, string, ReplicaOptions) (ReplicaInfo, error) {
					_, err := info()
					return ReplicaInfo{}, err
				},
				Check: func(context.Context, string) (StateReport, error) {
					_, err := info()
					return StateReport{OK: true}, err
				},
			}}, &bytes.Buffer{}, &errOut)
			if code != 0 || !slices.Equal(ran, []string{"cleared", "ran"}) {
				t.Fatalf("exit %d, ran %v: %s", code, ran, errOut.String())
			}
			want := "open-conduit: removed what a stopped command left, freeing 7.5 GB: /tmp/oc-verify-1, /tmp/oc-verify-2\n" +
				"open-conduit: could not remove what a stopped command left: one; two\n"
			if errOut.String() != want {
				t.Fatalf("said %q, want %q", errOut.String(), want)
			}
		})
	}
}

func TestDoctorNamesLeftovers(t *testing.T) {
	root := t.TempDir()
	var left []Leftover
	run := func() string {
		var out, errOut bytes.Buffer
		RunOperator("test", "none", []string{"doctor"}, Env{Getenv: func(k string) string { return map[string]string{"HOME": root}[k] }, Cwd: root,
			OfflineChecks: func(context.Context, string, []byte) []client.Check { return nil },
			State:         &StateOps{Leftovers: func() ([]Leftover, error) { return left, nil }}}, &out, &errOut)
		return out.String()
	}
	if out := run(); strings.Contains(out, "leftover_copies") {
		t.Fatalf("doctor with nothing left: %s", out)
	}
	left = []Leftover{{Path: "/tmp/oc-verify-1", Bytes: 4e9}, {Path: "/tmp/oc-verify-2", Bytes: 35e8, Unmarked: true}}
	out := run()
	for _, want := range []string{"WARN", "leftover_copies", "hold 7.5 GB in /tmp", "/tmp/oc-verify-1 (4.0 GB): the next backup verify removes it", "/tmp/oc-verify-2 (3.5 GB): an older version made it"} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor lacks %q:\n%s", want, out)
		}
	}
}
