package bootstrap

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/internal/cli"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// A password source must name one source by an absolute path.
func TestPasswordChoiceRefusesWhatNamesNoOneSource(t *testing.T) {
	for name, p := range map[string]passwordChoice{
		"both":             {Command: "/bin/echo", File: "/run/pw"},
		"neither":          {},
		"args with a file": {File: "/run/pw", Args: []string{"x"}},
		"relative command": {Command: "aws"},
		"relative file":    {File: "pw"},
	} {
		if err := p.check(); !errors.Is(err, storage.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := (passwordChoice{Command: "/bin/echo", Args: []string{"x"}}).check(); err != nil {
		t.Errorf("a command with args: %v", err)
	}
}

// A file is read each time it is asked, so a rotation in place is seen by the
// next ask, less one trailing newline.
func TestPasswordFileIsReadEachTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pw")
	ask := passwordChoice{File: path}.credential()
	ctx := context.Background()
	if _, err := ask(ctx); err == nil {
		t.Fatal("a missing file gave a password")
	}
	for _, c := range []struct{ content, want string }{{"first\n", "first"}, {"second\r\n", "second"}, {"third", "third"}} {
		if err := os.WriteFile(path, []byte(c.content), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := ask(ctx); err != nil || got != c.want {
			t.Fatalf("after writing %q: %q, %v", c.content, got, err)
		}
	}
	if err := os.WriteFile(path, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ask(ctx); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("an empty file: %v", err)
	}
	if err := os.WriteFile(path, make([]byte, maxPassword+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ask(ctx); err == nil {
		t.Fatal("an oversized file gave a password")
	}
}

// A command runs each time it is asked, with the process's environment, and
// its standard output is the password. A failing one's error shows neither
// what it printed nor what it wrote to standard error.
func TestPasswordCommandRunsEachTime(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "mint")
	counter := filepath.Join(dir, "n")
	body := "#!/bin/sh\necho x >> " + counter + "\nprintf 'token-%s-%s\\n' \"$MINT_PREFIX\" \"$(wc -l < " + counter + " | tr -d ' ')\"\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MINT_PREFIX", "env")
	ask := passwordChoice{Command: script}.credential()
	ctx := context.Background()
	for _, want := range []string{"token-env-1", "token-env-2"} {
		if got, err := ask(ctx); err != nil || got != want {
			t.Fatalf("got %q, %v; want %q", got, err, want)
		}
	}

	failing := filepath.Join(dir, "fail")
	if err := os.WriteFile(failing, []byte("#!/bin/sh\necho half-a-secret\necho stderr-secret >&2\nexit 3\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := passwordChoice{Command: failing}.credential()(ctx)
	if err == nil || !strings.Contains(err.Error(), "status 3") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("a failing command: %v", err)
	}

	slow := filepath.Join(dir, "slow")
	if err := os.WriteFile(slow, []byte("#!/bin/sh\nexec sleep 5\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	defer func(d time.Duration) { passwordTimeout = d }(passwordTimeout)
	passwordTimeout = 50 * time.Millisecond
	if _, err := (passwordChoice{Command: slow}).credential()(ctx); err == nil || !strings.Contains(err.Error(), "didn't finish") {
		t.Fatalf("a command past its time: %v", err)
	}
}

// storage.json's password binds the backend to it, and a backend that takes
// no password refuses one rather than ignoring it.
func TestStorageChoicePasswordNeedsABackendThatTakesOne(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, storageFile), []byte(`{"backend":"sqlite","password":{"file":"/run/pw"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinationOf(dir); !errors.Is(err, storage.ErrInvalid) || !strings.Contains(err.Error(), "takes no password") {
		t.Fatalf("sqlite with a password: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, storageFile), []byte(`{"backend":"postgres","location":"host=db dbname=c search_path=oc","password":{"file":"pw"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinationOf(dir); !errors.Is(err, storage.ErrInvalid) {
		t.Fatalf("a relative password file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, storageFile), []byte(`{"backend":"postgres","location":"host=db dbname=c search_path=oc","password":{"file":"/run/pw"},"archive":{"backend":"sqlite","password":{"file":"/run/pw"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := coordinationOf(dir)
	if err != nil {
		t.Fatalf("postgres with a password file: %v", err)
	}
	if _, ok := c.backend.(storage.SharedBackend); !ok {
		t.Fatal("the bound backend isn't shared any more")
	}
	if _, err := archiveOf(dir); !errors.Is(err, storage.ErrInvalid) {
		t.Fatalf("the sqlite archive with a password: %v", err)
	}
}

// A restore's password sources are checked before anything is restored,
// bound to the backends the restore connects with, and recorded in the
// restored storage.json, which then opens with them. None is recorded
// without one being named.
func TestRestoreBindsAndRecordsItsPasswordSources(t *testing.T) {
	const db, arc = "host=db dbname=c search_path=oc", "host=db dbname=c search_path=oc_archive"
	file := &cli.PasswordSource{File: "/run/secrets/pg"}
	command := &cli.PasswordSource{Command: "/usr/local/bin/aws", Args: []string{"rds", "generate-db-auth-token"}}
	for _, c := range []struct {
		o    cli.RestoreOptions
		want string
	}{
		{cli.RestoreOptions{DatabasePassword: file}, "--database-location"},
		{cli.RestoreOptions{ArchivePassword: file}, "--archive-location"},
		{cli.RestoreOptions{DatabaseLocation: db, DatabasePassword: &cli.PasswordSource{File: "pg"}}, "not an absolute path"},
		{cli.RestoreOptions{DatabaseLocation: db, DatabasePassword: &cli.PasswordSource{File: "/a", Command: "/b"}}, "database password"},
		{cli.RestoreOptions{ArchiveBackend: "postgres", ArchiveLocation: arc, ArchivePassword: &cli.PasswordSource{Args: []string{"x"}}}, "event archive password"},
		{cli.RestoreOptions{ArchiveBackend: sqlite.Name, ArchiveLocation: "/var/archive", ArchivePassword: file}, "takes no password"},
	} {
		if _, _, err := restoreTarget(c.o); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want it refused with %q", c.o, err, c.want)
		}
	}

	o := cli.RestoreOptions{DatabaseLocation: db, DatabasePassword: command, ArchiveBackend: "postgres", ArchiveLocation: arc, ArchivePassword: file}
	target, choice, err := restoreTarget(o)
	if err != nil {
		t.Fatal(err)
	}
	if target.EventArchive == nil || target.EventArchiveLocation != arc {
		t.Fatalf("the archive target: %+v", target)
	}
	// The bundle's backend is bound, so one that takes no password refuses.
	if b, err := restoreBackendsFor(o)("postgres"); err != nil || b == nil {
		t.Fatalf("the bound postgres backend: %v", err)
	}
	if _, err := restoreBackendsFor(o)(sqlite.Name); !errors.Is(err, storage.ErrInvalid) || !strings.Contains(err.Error(), "takes no password") {
		t.Fatalf("a sqlite bundle restored with a password source: %v", err)
	}
	if _, err := restoreBackendsFor(cli.RestoreOptions{})(sqlite.Name); err != nil {
		t.Fatalf("a restore that names no source: %v", err)
	}

	dir := t.TempDir()
	if err := restoreRecord(o, choice)(dir, "postgres"); err != nil {
		t.Fatal(err)
	}
	recorded, err := readChoice(dir)
	if err != nil {
		t.Fatal(err)
	}
	if p := recorded.Password; p == nil || p.Command != command.Command || strings.Join(p.Args, " ") != "rds generate-db-auth-token" || p.File != "" {
		t.Fatalf("the recorded database password: %+v", p)
	}
	if a := recorded.Archive; a == nil || a.Password == nil || a.Password.File != file.File || a.Password.Command != "" {
		t.Fatalf("the recorded archive: %+v", a)
	}
	if _, err := coordinationOf(dir); err != nil {
		t.Fatalf("the restored directory's database: %v", err)
	}
	if _, err := archiveOf(dir); err != nil {
		t.Fatalf("the restored directory's archive: %v", err)
	}
	// The negative control: a restore that names no source records none.
	plain := t.TempDir()
	if err := restoreRecord(cli.RestoreOptions{DatabaseLocation: db, ArchiveBackend: "postgres", ArchiveLocation: arc}, nil)(plain, "postgres"); err != nil {
		t.Fatal(err)
	}
	if recorded, err := readChoice(plain); err != nil || recorded.Password != nil || recorded.Archive == nil || recorded.Archive.Password != nil {
		t.Fatalf("a restore with no source recorded %+v, %v", recorded, err)
	}
}
