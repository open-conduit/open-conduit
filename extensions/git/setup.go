package git

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// reserved toolbelt variables are never supplied by a provider layer.
func reserved(name string) bool { return strings.HasPrefix(strings.ToUpper(name), "OS_") }

// within reports whether path is dir or below it, after resolving symlinks of
// both, so a tracked symlink cannot redirect a copy outside the workspace.
func within(dir, path string) bool {
	d, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false
	}
	p, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	return p == d || strings.HasPrefix(p, d+string(filepath.Separator))
}

// copyFiles copies the configured checkout files into a workspace on every
// acquisition, so a reused workspace picks up keys added since. A destination
// that is a symlink, or whose parent leaves the workspace, is skipped.
func copyFiles(log io.Writer, checkout, path string, names []string) {
	for _, name := range names {
		from, to := filepath.Join(checkout, name), filepath.Join(path, name)
		data, err := os.ReadFile(from)
		if err != nil {
			continue // Absent in the checkout: nothing to copy.
		}
		info, err := os.Stat(from)
		if err != nil {
			continue
		}
		if fi, err := os.Lstat(to); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			logf(log, "not copying %s: the workspace has a symlink there", name)
			continue
		}
		if err = os.MkdirAll(filepath.Dir(to), 0o755); err != nil || !within(path, filepath.Dir(to)) {
			logf(log, "not copying %s: its directory is outside the workspace", name)
			continue
		}
		if fi, err := os.Lstat(to); err == nil && !fi.Mode().IsRegular() {
			// A pipe there would hold the read and the write for good.
			logf(log, "not copying %s: the workspace has something other than a file there", name)
			continue
		}
		if old, err := extension.ReadWorkspaceFile(path, filepath.ToSlash(name), int64(len(data))); err == nil && bytes.Equal(old, data) {
			continue
		}
		if err = os.WriteFile(to, data, info.Mode().Perm()); err == nil {
			_ = os.Chmod(to, info.Mode().Perm())
			logf(log, "copied %s", name)
		}
	}
}

// readDotEnv parses KEY=value lines, ignoring comments, blanks, malformed
// lines, invalid names and reserved toolbelt variables. One pair of matching
// surrounding quotes is removed and an `export ` prefix is accepted.
func readDotEnv(file string) map[string]string {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	out := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if !envName.MatchString(k) || reserved(k) || strings.ContainsRune(v, 0) {
			continue
		}
		if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
			v = v[1 : len(v)-1]
		}
		out[k] = v
	}
	return out
}

// environment is the provider layer (B05): the opted-in checkout .env, then the
// signing policy, which a .env cannot undo.
func environment(checkout string, dotenv, sign bool) map[string]string {
	env := map[string]string{}
	if dotenv {
		for k, v := range readDotEnv(filepath.Join(checkout, ".env")) {
			env[k] = v
		}
	}
	if !sign {
		for k := range env {
			if strings.HasPrefix(k, "GIT_CONFIG_") {
				delete(env, k)
			}
		}
		env["GIT_CONFIG_COUNT"] = "2"
		env["GIT_CONFIG_KEY_0"], env["GIT_CONFIG_VALUE_0"] = "commit.gpgsign", "false"
		env["GIT_CONFIG_KEY_1"], env["GIT_CONFIG_VALUE_1"] = "tag.gpgsign", "false"
	}
	return env
}

const setupStamp = "open-conduit-setup"

// runSetup runs the setup command when what it depends on changed since it
// last succeeded in this workspace. With watched files configured and none of
// them present (a pnpm install in a repo without pnpm-lock.yaml) it is skipped.
// It reports whether the command ran.
func (p *Provider) runSetup(ctx context.Context, r extension.ResourceRequest, cfg Config, path string, env map[string]string) (bool, error) {
	log := r.Log
	if cfg.Setup == "" {
		return false, nil
	}
	h := sha256.New()
	h.Write([]byte(cfg.Setup))
	found := false
	for _, name := range cfg.SetupWhen {
		f, err := extension.OpenWorkspaceFile(path, filepath.ToSlash(name))
		if err != nil {
			// A link that leaves the workspace isn't followed: where it
			// points stands in for what it holds.
			if link, lerr := os.Readlink(filepath.Join(path, name)); lerr == nil {
				h.Write([]byte("\x00" + name + "\x00link\x00" + link))
				found = true
			}
			continue
		}
		h.Write([]byte{0})
		h.Write([]byte(name))
		h.Write([]byte{0})
		_, err = io.Copy(h, f)
		f.Close()
		if err != nil {
			return false, fmt.Errorf("read %s: %w", name, err)
		}
		found = true
	}
	if len(cfg.SetupWhen) > 0 && !found {
		logf(log, "skipping setup: none of %s is in the workspace", strings.Join(cfg.SetupWhen, ", "))
		return false, nil
	}
	sum := hex.EncodeToString(h.Sum(nil))
	dir, err := p.gitDir(ctx, path)
	if err != nil {
		return false, fmt.Errorf("couldn't find the setup stamp: %w", err)
	}
	stamp := filepath.Join(dir, setupStamp)
	if old, err := os.ReadFile(stamp); err == nil && strings.TrimSpace(string(old)) == sum {
		return false, nil
	}
	// Until it is done again, no earlier success holds: setup that is cut off
	// or fails leaves the workspace part way, whatever its inputs then go back
	// to.
	if err := os.Remove(stamp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("couldn't clear the setup stamp: %w", err)
	}
	logf(log, "running setup")
	step(r, "running setup")
	ctx, cancel := context.WithTimeout(ctx, time.Duration(cfg.SetupTimeoutSeconds)*time.Second)
	defer cancel()
	cmd := exec.Command("/bin/sh", "-c", cfg.Setup)
	cmd.Dir = path
	cmd.Env = p.setupEnv(ctx, env)
	if log == nil {
		log = io.Discard
	}
	cmd.Stdout, cmd.Stderr = log, log
	if err := runGroup(ctx, cmd); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return true, fmt.Errorf("setup timed out after %ds", cfg.SetupTimeoutSeconds)
		}
		return true, fmt.Errorf("setup command failed: %s", firstLine(err.Error()))
	}
	return true, os.WriteFile(stamp, []byte(sum+"\n"), 0o644)
}

// setupCutOff is the error of an acquisition that ended while its setup ran, as
// when the daemon stops. Setup didn't fail, so the lease isn't setup_failed: the
// workspace stays, and the next acquisition runs setup again from the start.
func setupCutOff(ctx context.Context) error {
	return fmt.Errorf("setup was cut off: %w", ctx.Err())
}

// setupEnv is the provider's environment and the acquisition's HostEnv
// without toolbelt variables, plus the provider layer. Setup is trusted
// operator configuration.
func (p *Provider) setupEnv(ctx context.Context, layer map[string]string) []string {
	vars := map[string]string{}
	for _, kv := range p.environ(ctx) {
		if name, value, ok := strings.Cut(kv, "="); ok && !reserved(name) {
			vars[name] = value
		}
	}
	for k, v := range layer {
		vars[k] = v
	}
	out := make([]string, 0, len(vars))
	for k, v := range vars {
		out = append(out, k+"="+v)
	}
	return out
}

// step says what an acquisition is doing now, when the host asked to know.
func step(r extension.ResourceRequest, doing string) {
	if r.Step != nil {
		r.Step(doing)
	}
}

func logf(w io.Writer, format string, args ...any) {
	if w != nil {
		fmt.Fprintf(w, "open-conduit: workspace: "+format+"\n", args...)
	}
}
