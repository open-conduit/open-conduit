package cli

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// gitDirectLab is a daemon that has no credential for any repository, and a
// program standing in for ssh that logs its arguments.
func gitDirectLab(t *testing.T) (env map[string]string, dir, ssh string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "ocgd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ln, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"error":{"code":"git_no_credential","message":"ask an operator for it"}}`)
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	ssh = filepath.Join(dir, "fake-ssh")
	script := "#!/bin/sh\nfor a in \"$@\"; do echo \"$a\"; done > '" + dir + "/argv'\n[ -e '" + dir + "/refuse' ] && { echo 'Permission denied (publickey).' >&2; exit 255; }\necho the repository\n"
	if err := os.WriteFile(ssh, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"GIT_SSH_COMMAND", "GIT_SSH"} {
		t.Setenv(k, "")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	return map[string]string{"OS_ENDPOINT": "unix://" + filepath.Join(dir, "s"), "OS_TOKEN": "token"}, dir, ssh
}

// TestGitRemoteOverSSH: an SSH address the host has no credential for is
// connected to with the command git would run, whichever of git's settings
// names it, asking for the path git would. The command ends when ssh does,
// though git still holds its side open, and only a failure prints why there
// was no credential.
func TestGitRemoteOverSSH(t *testing.T) {
	for _, c := range []struct {
		name, address, path string
		set                 func(env map[string]string, ssh string)
		argv                string
		refuse              bool
	}{
		{"GIT_SSH_COMMAND", "git@github.com:octo/shared-tools.git", "octo/shared-tools.git", func(env map[string]string, ssh string) {
			env["GIT_SSH_COMMAND"], env["GIT_SSH"] = ssh+" -i key", "/nonexistent"
		}, "-i\nkey\n", false},
		{"core.sshCommand", "git@github.com:octo/shared-tools.git", "octo/shared-tools.git", func(env map[string]string, ssh string) {
			t.Setenv("GIT_CONFIG_COUNT", "1")
			t.Setenv("GIT_CONFIG_KEY_0", "core.sshCommand")
			t.Setenv("GIT_CONFIG_VALUE_0", ssh+" -v")
			env["GIT_SSH"] = "/nonexistent"
		}, "-v\n", false},
		{"GIT_SSH", "ssh://git@github.com/octo/shared-tools.git", "/octo/shared-tools.git", func(env map[string]string, ssh string) {
			t.Setenv("GIT_CONFIG_COUNT", "0")
			env["GIT_SSH"] = ssh
		}, "", false},
		{"refused", "git@github.com:octo/it's.git", `octo/it'\''s.git`, func(env map[string]string, ssh string) { env["GIT_SSH_COMMAND"] = ssh }, "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			env, dir, ssh := gitDirectLab(t)
			c.set(env, ssh)
			if c.refuse {
				if err := os.WriteFile(filepath.Join(dir, "refuse"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			stdin, git := io.Pipe()
			defer git.Close()
			go io.WriteString(git, "capabilities\nconnect git-upload-pack\n")
			var out, errOut bytes.Buffer
			code := RunToolbelt("t", "c", []string{"git-remote", "origin", c.address}, Env{Getenv: func(k string) string { return env[k] }}, stdin, &out, &errOut)
			argv, _ := os.ReadFile(filepath.Join(dir, "argv"))
			if want := c.argv + "git@github.com\ngit-upload-pack '" + c.path + "'\n"; string(argv) != want {
				t.Errorf("ssh was run with %q, want %q", argv, want)
			}
			if c.refuse {
				if code != 255 || !strings.HasSuffix(errOut.String(), "Permission denied (publickey).\nos: ask an operator for it\n") {
					t.Errorf("exit %d: %s", code, errOut.String())
				}
				return
			}
			if code != 0 || out.String() != "connect\n\n\nthe repository\n" || errOut.Len() != 0 {
				t.Errorf("exit %d, git read %q: %s", code, out.String(), errOut.String())
			}
		})
	}
}
