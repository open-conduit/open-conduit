package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/storage"
)

// passwordChoice is storage.json's password for a backend that connects to
// a server (storage.CredentialBackend), from a source that can change, so a
// short-lived credential works: an IAM authentication token, a password a
// secrets engine rotates. It names where the password comes from, never the
// password, and the source is asked each time a connection opens:
//
//	"password": {"command": "/usr/local/bin/aws", "args": ["rds", "generate-db-auth-token", ...]}
//	"password": {"file": "/run/secrets/postgres-password"}
//
// A command is run with the process's own environment (as an artifact
// provider command is, so a cloud CLI finds its instance or workload
// identity) and its standard output, less one trailing newline, is the
// password. A file is read the same way, so a sidecar or a mounted secret
// can rotate it in place. Storage opens before the config is read and
// before packages start, so a config secret reference, which may need
// either, can't be one: a command that asks the secrets manager is.
type passwordChoice struct {
	// Command is the absolute path of an executable that prints the
	// password.
	Command string `json:"command,omitempty"`
	// Args are the arguments Command is run with.
	Args []string `json:"args,omitempty"`
	// File is the absolute path of a file that holds the password.
	File string `json:"file,omitempty"`
}

// passwordTimeout bounds one run of a password command, as a config cmd:
// reference is bounded.
var passwordTimeout = 10 * time.Second

// maxPassword bounds the password a source gives.
const maxPassword = 64 << 10

// check refuses a password choice that names no one source, or one given
// by a relative path, which would depend on the process's directory.
func (p passwordChoice) check() error {
	switch {
	case p.Command != "" && p.File != "":
		return fmt.Errorf("password names both a command and a file: give one: %w", storage.ErrInvalid)
	case p.Command == "" && p.File == "":
		return fmt.Errorf("password names no source: give a command or a file: %w", storage.ErrInvalid)
	case p.File != "" && len(p.Args) > 0:
		return fmt.Errorf("password has args but no command: %w", storage.ErrInvalid)
	case p.Command != "" && !filepath.IsAbs(p.Command):
		return fmt.Errorf("password command %q is not an absolute path: %w", p.Command, storage.ErrInvalid)
	case p.File != "" && !filepath.IsAbs(p.File):
		return fmt.Errorf("password file %q is not an absolute path: %w", p.File, storage.ErrInvalid)
	}
	return nil
}

// credential is the source as the backend asks it. Its errors name the
// source and what went wrong with it, never anything it printed or holds.
func (p passwordChoice) credential() storage.Credential {
	if p.File != "" {
		return func(context.Context) (string, error) { return readPassword(p.File) }
	}
	return func(ctx context.Context) (string, error) { return runPassword(ctx, p.Command, p.Args) }
}

func readPassword(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("the password file can't be read: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxPassword+1))
	if err != nil {
		return "", fmt.Errorf("the password file %s can't be read", path)
	}
	return password(data, "the password file "+path)
}

func runPassword(ctx context.Context, command string, args []string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, passwordTimeout)
	defer cancel()
	out := &limitedBuffer{limit: maxPassword + 1}
	cmd := exec.CommandContext(ctx, command, args...)
	// Its standard error is discarded, not shown: a failing command may
	// print what it was given or half a token.
	cmd.Stdout, cmd.Stderr = out, io.Discard
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "", fmt.Errorf("the password command %s didn't finish within %s", command, passwordTimeout)
	case ctx.Err() != nil:
		return "", ctx.Err()
	case errors.As(err, &exit):
		return "", fmt.Errorf("the password command %s exited with status %d", command, exit.ExitCode())
	case err != nil:
		return "", fmt.Errorf("the password command %s can't be run: %w", command, errors.Unwrap(err))
	}
	return password(out.Bytes(), "the password command "+command)
}

// password is a source's output as a password: less one trailing newline,
// and neither empty nor larger than maxPassword.
func password(data []byte, source string) (string, error) {
	if len(data) > maxPassword {
		return "", fmt.Errorf("%s gave more than %d bytes", source, maxPassword)
	}
	s, ok := strings.CutSuffix(string(data), "\r\n")
	if !ok {
		s = strings.TrimSuffix(s, "\n")
	}
	if s == "" {
		return "", fmt.Errorf("%s gave an empty password", source)
	}
	return s, nil
}

// limitedBuffer keeps at most limit bytes of what is written to it.
type limitedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.Len(); room < len(p) {
		if room > 0 {
			b.Buffer.Write(p[:room])
		}
		return len(p), nil
	}
	return b.Buffer.Write(p)
}

// withPassword binds backend to choice's password source, refusing a
// backend that takes no password.
func withPassword(name string, backend storage.Backend, choice *passwordChoice) (storage.Backend, error) {
	if choice == nil {
		return backend, nil
	}
	if err := choice.check(); err != nil {
		return nil, err
	}
	b, ok := backend.(storage.CredentialBackend)
	if !ok {
		return nil, fmt.Errorf("backend %q takes no password: %w", name, storage.ErrInvalid)
	}
	return b.WithCredential(choice.credential()), nil
}

// archiveWithPassword is withPassword for an event archive backend.
func archiveWithPassword(name string, backend storage.EventArchiveBackend, choice *passwordChoice) (storage.EventArchiveBackend, error) {
	if choice == nil {
		return backend, nil
	}
	if err := choice.check(); err != nil {
		return nil, err
	}
	b, ok := backend.(storage.CredentialEventArchiveBackend)
	if !ok {
		return nil, fmt.Errorf("event archive backend %q takes no password: %w", name, storage.ErrInvalid)
	}
	return b.WithCredential(choice.credential()), nil
}
