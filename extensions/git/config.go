package git

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/open-conduit/open-conduit/extension"
)

// Type is the registered resource provider name.
const Type = "git"

const (
	// WorkspaceSchema identifies Resource.Data describing an acquisition.
	WorkspaceSchema = "open-conduit.git.workspace.v1"
	// ParamsSchema identifies optional executor request params.
	ParamsSchema = "open-conduit.git.request.v1"

	// ModeClone is the Git provider's own mode: like work, a branch workspace
	// private to one Work and reused by its attempts, but a separate clone of
	// the checkout that shares no writable state with it, so a sandbox can be
	// given the whole of it.
	ModeClone = "clone"

	defaultRemote         = "origin"
	defaultBranchTemplate = "agent/work-{work}"
	defaultRetainSeconds  = 24 * 60 * 60
	defaultSetupSeconds   = 30 * 60
	maxSeconds            = 365 * 24 * 60 * 60
	// defaultDiskFull and defaultDiskReserve are the default full
	// percentage and the most the check keeps free (worktree.MaxReserve).
	defaultDiskFull    = 90.0
	defaultDiskReserve = 10 << 30
)

// Config is the strictly checked binding `resource.config` object.
type Config struct {
	// Checkout is the scope's main checkout. A relative path resolves against
	// the provider's base directory (the config file's directory).
	Checkout string `json:"checkout,omitempty"`
	// Repository, in place of Checkout, is the URL of the repository to
	// clone where the run executes: the site its binding's container
	// provider places the launch at (extension.ResourceAcquisition.Site).
	// Nothing of it is on the host. Its mode is clone, and copy and dotenv,
	// which read the checkout, can't be used.
	Repository string `json:"repository,omitempty"`
	// CloneFilter makes a Repository's clone a partial one: a git object
	// filter (git clone --filter) naming what to leave out until a command
	// needs it. Empty, the default, clones everything. It isn't the default
	// because what is left out is fetched later, by git in the run, so a
	// run that can't sign in to the remote itself would see git fail, as
	// would an operator's attach, which has no toolbelt.
	// tree:0 is for runs that never read a path's history, which would
	// fetch the trees of almost every commit.
	CloneFilter string `json:"clone_filter,omitempty"`
	// Mode is the default when an executor requests none: shared (default),
	// work, fresh or clone.
	Mode string `json:"mode,omitempty"`
	// Remote is fetched from and tracked; empty is origin.
	Remote string `json:"remote,omitempty"`
	// BaseBranch is where new branches and fresh checkouts start; empty asks
	// the remote's HEAD and falls back to main.
	BaseBranch string `json:"base_branch,omitempty"`
	// BranchTemplate names a work-mode branch; {work} and {scope} are replaced
	// by the sanitized Work and Scope IDs.
	BranchTemplate string `json:"branch_template,omitempty"`
	// Sign keeps commit/tag signing as the checkout configures it. Off (the
	// default), the environment layer disables signing so commits never wait
	// on a signer.
	Sign bool `json:"sign,omitempty"`
	// Copy lists checkout-relative files (such as .env) copied into work,
	// fresh and clone workspaces on every acquisition.
	Copy []string `json:"copy,omitempty"`
	// Setup runs (sh -c) in a work, fresh or clone workspace when the command or any
	// SetupWhen file changed since it last succeeded there. With SetupWhen set
	// and none of its files present, it does not run.
	Setup     string   `json:"setup,omitempty"`
	SetupWhen []string `json:"setup_when,omitempty"`
	// SetupTimeoutSeconds bounds setup (default 1800).
	SetupTimeoutSeconds int64 `json:"setup_timeout_seconds,omitempty"`
	// DotEnv opts into the checkout's .env as the provider environment layer.
	DotEnv bool `json:"dotenv,omitempty"`
	// RetainFailedSeconds keeps a failed fresh run's (or failed Work's)
	// workspace for inspection before removal (default 86400); 0 keeps none.
	RetainFailedSeconds int64 `json:"retain_failed_seconds,omitempty"`
	// DiskFullPercent is the share of a disk in use above which it is running
	// out. A new work or fresh workspace is refused
	// when its checkout would leave less free than the rest of the disk keeps,
	// counting at most DiskReserveBytes. Default 90; 100 turns the check off.
	DiskFullPercent float64 `json:"disk_full_percent,omitempty"`
	// DiskReserveBytes caps what the check keeps free, so a large disk is not
	// held at its percentage's share (default 10 GiB).
	DiskReserveBytes uint64 `json:"disk_reserve_bytes,omitempty"`
}

// ErrConfig is returned for a config the provider rejects. Messages never echo
// configured values.
var ErrConfig = errors.New("invalid git resource config")

// refuse is ce as the provider's refusal of a resource config, nil when it holds
// nothing: ErrConfig, with the diagnostics that say which field is wrong and
// why. They are all of it that a person is shown.
func refuse(ce *extension.ConfigError) error { return ce.RefusedAs(ErrConfig) }

var (
	remoteName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
	refPart    = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,200}$`)
	unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
	// cloneFilter is the git object filters that leave out whole kinds of
	// object git can fetch again by itself. git's others (sparse:oid,
	// combine, tree:1 and deeper) aren't for a clone to be worked in.
	cloneFilter = regexp.MustCompile(`^(blob:none|blob:limit=[0-9]{1,12}[kmg]?|tree:0)$`)
)

// ParseConfig strictly decodes, validates and defaults a resource config. Its
// refusal is ErrConfig and an *extension.ConfigError naming every field that is
// wrong.
func ParseConfig(data []byte) (Config, error) {
	// Set before decoding, so a 0 below is one the config gives.
	c := Config{SetupTimeoutSeconds: defaultSetupSeconds, RetainFailedSeconds: defaultRetainSeconds, DiskFullPercent: defaultDiskFull}
	if err := extension.DecodeConfig(data, &c); err != nil {
		return Config{}, fmt.Errorf("%w: %w", ErrConfig, err)
	}
	ce := &extension.ConfigError{}
	switch c.Mode {
	case "", extension.ResourceShared, extension.ResourceWork, extension.ResourceFresh, ModeClone:
	default:
		ce.Add("/mode", "unknown_mode", "mode must be shared, work, fresh or clone")
	}
	switch {
	case c.Checkout != "" && c.Repository != "":
		ce.Add("/repository", "checkout_conflict", "name a checkout or a repository, not both")
	case c.Repository != "":
		if !validRepository(c.Repository) {
			ce.Add("/repository", "invalid_repository", "repository must be a URL or scp-style address, without credentials")
		}
		switch c.Mode {
		case "":
			c.Mode = ModeClone
		case extension.ResourceShared, extension.ResourceWork, extension.ResourceFresh:
			ce.Add("/mode", "repository_mode", "a repository is cloned where the run executes, so its mode is clone")
		}
		if len(c.Copy) > 0 {
			ce.Add("/copy", "needs_checkout", "copy reads the checkout, and a repository config has none")
		}
		if c.DotEnv {
			ce.Add("/dotenv", "needs_checkout", "dotenv reads the checkout, and a repository config has none")
		}
	case c.Checkout == "":
		ce.Add("", "checkout_required", "checkout or repository is required")
	}
	if strings.ContainsRune(c.Checkout, 0) {
		ce.Add("/checkout", "invalid_string", "strings must not contain NUL")
	}
	if c.CloneFilter != "" {
		if c.Repository == "" {
			ce.Add("/clone_filter", "needs_repository", "clone_filter is for a repository's clone; a checkout is cloned from the disk")
		} else if !cloneFilter.MatchString(c.CloneFilter) {
			ce.Add("/clone_filter", "invalid_clone_filter", "clone_filter must be blob:none, blob:limit=<size> or tree:0")
		}
	}
	if c.Mode == "" {
		c.Mode = extension.ResourceShared
	}
	if c.Remote == "" {
		c.Remote = defaultRemote
	} else if !remoteName.MatchString(c.Remote) || strings.Contains(c.Remote, "..") {
		ce.Add("/remote", "invalid_remote", "remote must be a plain remote name")
	}
	if c.BaseBranch != "" && !validRef(c.BaseBranch) {
		ce.Add("/base_branch", "invalid_branch", "base_branch must be a valid branch name")
	}
	if c.BranchTemplate == "" {
		c.BranchTemplate = defaultBranchTemplate
	} else if !validRef(strings.NewReplacer("{work}", "w", "{scope}", "s").Replace(c.BranchTemplate)) {
		ce.Add("/branch_template", "invalid_branch", "branch_template must be a valid branch name using only {work} and {scope}")
	}
	for _, f := range []struct {
		name  string
		files []string
	}{{"copy", c.Copy}, {"setup_when", c.SetupWhen}} {
		for i, file := range f.files {
			if !relativeFile(file) {
				ce.Add(extension.ConfigPointer(f.name, i), "invalid_path", f.name+" entries must be clean relative paths inside the checkout")
			}
		}
	}
	if strings.ContainsRune(c.Setup, 0) {
		ce.Add("/setup", "invalid_string", "strings must not contain NUL")
	}
	if c.SetupTimeoutSeconds <= 0 || c.SetupTimeoutSeconds > maxSeconds {
		ce.Add("/setup_timeout_seconds", "out_of_range", "setup_timeout_seconds must be between 0 and 31536000, and not 0; leave it out for the default of 1800")
	}
	if c.RetainFailedSeconds < 0 || c.RetainFailedSeconds > maxSeconds {
		ce.Add("/retain_failed_seconds", "out_of_range", "retain_failed_seconds must be between 0 and 31536000")
	}
	if c.DiskFullPercent <= 0 || c.DiskFullPercent > 100 {
		ce.Add("/disk_full_percent", "out_of_range", "disk_full_percent must be between 0 and 100, and not 0; leave it out for the default of 90, or set 100 to turn the check off")
	}
	if err := refuse(ce); err != nil {
		return Config{}, err
	}
	if c.DiskReserveBytes == 0 {
		c.DiskReserveBytes = defaultDiskReserve
	}
	return c, nil
}

// ValidateConfig lets configuration loading reject a binding's resource config
// before any execution is scheduled.
func ValidateConfig(raw json.RawMessage) error {
	_, err := ParseConfig(raw)
	return err
}

// ErrSandboxMode refuses a sandboxed binding whose git workspace would write
// through to the operator's checkout.
var ErrSandboxMode = errors.New("a sandboxed binding can't use a git workspace in work, fresh or shared mode: " +
	"a worktree commits through the main checkout's .git (its config, hooks and branches) and shared mode is the main checkout itself; " +
	"use mode clone, a separate clone that shares nothing writable with the checkout")

// ErrSandboxSetup refuses setup for a sandboxed binding: setup runs on the
// host, outside the sandbox, in a workspace the agent wrote.
var ErrSandboxSetup = errors.New("a sandboxed binding can't run a git workspace's setup: " +
	"setup runs outside the sandbox, in files the agent wrote in an earlier attempt (its hooks, its package scripts); " +
	"remove setup and run it as the agent's first step instead, inside the sandbox")

// ValidateSandbox checks a git resource config for a binding that runs its
// executor in a sandbox (B09). mode is what the executor requests, empty for
// the config's own default. Only clone is allowed: a work or fresh worktree
// commits through the main checkout's .git, and shared is the checkout, so
// the sandbox would have to be able to write it. It reports the config's own
// error first.
func ValidateSandbox(raw json.RawMessage, mode string) error {
	c, err := ParseConfig(raw)
	if err != nil {
		return err
	}
	if mode == "" {
		mode = c.Mode
	}
	if mode != ModeClone {
		return ErrSandboxMode
	}
	// Setup at the site runs where the agent runs, inside its boundary.
	if c.Setup != "" && c.Repository == "" {
		return ErrSandboxSetup
	}
	return nil
}

// NeedsSite reports whether a resource config can only be made at the
// site its binding's launch is placed at: it names a repository, not a
// checkout.
func NeedsSite(raw json.RawMessage) bool {
	c, err := ParseConfig(raw)
	return err == nil && c.Repository != ""
}

// validRepository accepts a URL or an scp-style address git can clone,
// with no credentials in an http(s) URL (an ssh user is not one) and
// nothing git would take as an option.
func validRepository(s string) bool {
	if s == "" || len(s) > 2048 || strings.HasPrefix(s, "-") || strings.ContainsAny(s, "\x00\n\r\t ") {
		return false
	}
	if scheme, rest, ok := strings.Cut(s, "://"); ok {
		switch scheme {
		case "https", "http":
			return rest != "" && !credentialURL.MatchString(s)
		case "ssh", "git", "file":
			user, _, hasUser := strings.Cut(strings.SplitN(rest, "/", 2)[0], "@")
			return rest != "" && !(hasUser && strings.Contains(user, ":"))
		}
		return false
	}
	// user@host:path
	host, path, ok := strings.Cut(s, ":")
	return ok && host != "" && path != "" && !strings.Contains(host, "/")
}

// ModeDefault is the mode a git resource config names as its default when
// the executor requests none, "" when it names none (shared applies then) or
// doesn't parse.
func ModeDefault(raw json.RawMessage) string {
	var named struct {
		Mode string `json:"mode"`
	}
	c, err := ParseConfig(raw)
	if err != nil || json.Unmarshal(raw, &named) != nil {
		return ""
	}
	if named.Mode == "" && c.Repository != "" {
		return ModeClone
	}
	return named.Mode
}

// params are the optional executor request params (ParamsSchema).
type params struct {
	// Branch requests a work-mode branch instead of the template.
	Branch string `json:"branch,omitempty"`
}

func parseParams(data []byte) (params, error) {
	var p params
	if len(bytes.TrimSpace(data)) == 0 || string(bytes.TrimSpace(data)) == "null" {
		return p, nil
	}
	if err := strictDecode(data, &p); err != nil {
		return params{}, fmt.Errorf("%w: malformed git request params", extension.ErrInvalid)
	}
	if p.Branch != "" && !validRef(p.Branch) {
		return params{}, fmt.Errorf("%w: requested branch is not a valid branch name", extension.ErrInvalid)
	}
	return p, nil
}

func strictDecode(data []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("trailing data")
	}
	return nil
}

// validRef is a conservative subset of git-check-ref-format for branch names.
func validRef(s string) bool {
	return refPart.MatchString(s) && !(strings.HasPrefix(s, "-") || strings.HasPrefix(s, "/") || strings.HasSuffix(s, "/") ||
		strings.HasSuffix(s, ".") || strings.HasSuffix(s, ".lock") || strings.Contains(s, "..") || strings.Contains(s, "//") || strings.Contains(s, "/.") || strings.HasPrefix(s, "."))
}

func relativeFile(name string) bool {
	if name == "" || strings.ContainsRune(name, 0) || filepath.IsAbs(name) || filepath.Clean(name) != name {
		return false
	}
	first := strings.Split(filepath.ToSlash(name), "/")[0]
	return name != "." && first != ".." && first != ".git"
}

// sanitize maps an opaque ID onto a branch-safe path component.
func sanitize(id string) string {
	s := strings.Trim(unsafeName.ReplaceAllString(id, "-"), "-.")
	for strings.Contains(s, "..") {
		s = strings.ReplaceAll(s, "..", ".")
	}
	if len(s) > 80 {
		s = s[:80]
	}
	s = strings.TrimSuffix(strings.Trim(s, "-."), ".lock")
	if s == "" {
		s = "x"
	}
	return s
}

// Settings lists the resource config fields safe to show an operator, with
// defaults applied. The setup command and copied files are never listed.
func Settings(raw json.RawMessage) []extension.Setting {
	c, err := ParseConfig(raw)
	if err != nil {
		return nil
	}
	return []extension.Setting{
		{Name: "checkout", Value: c.Checkout},
		{Name: "repository", Value: c.Repository},
		{Name: "clone_filter", Value: c.CloneFilter},
		{Name: "mode", Value: c.Mode},
		{Name: "remote", Value: c.Remote},
		{Name: "base_branch", Value: c.BaseBranch},
		{Name: "branch_template", Value: c.BranchTemplate},
		{Name: "sign", Value: c.Sign},
	}
}
