package ssh

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// A binding's remote is its one placement: Place gives the remote its
// config names, whatever the Work preferred, and SiteRun runs a command
// there over the same pinned connection a run uses.

const (
	// siteTimeout bounds a site command that names no timeout.
	siteTimeout = 30 * time.Minute
	// siteOutput bounds each of a site command's outputs.
	siteOutput = 16 << 20
	// sitePath is a site command's PATH unless its environment sets one.
	sitePath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
)

// Scripts for site commands, run as `sh -c <script> open-conduit <args>`.
const (
	// scriptSitePrepare <token> <socket>: the execution's toolbelt token,
	// from stdin, owner-only at its path, and the directory its socket is
	// forwarded into.
	scriptSitePrepare = `umask 077
mkdir -p "$R${1%/*}" "$R${2%/*}" || exit 3
cat > "$R$1.tmp" && mv -f "$R$1.tmp" "$R$1"`
	// scriptSiteRun <dir> <env and argv>...: the command in dir ("" for the
	// home), with an empty environment but HOME, a PATH and its own.
	scriptSiteRun = `dir=$1; shift
if [ -n "$dir" ]; then cd "$R$dir" || exit 125; fi
exec env -i HOME="$HOME" PATH=` + sitePath + ` "$@"`
)

// Place places a launch on the binding's remote, the only machine it
// names. A remote that can't be reached with its pinned key can't be
// placed on.
func (p *Provider) Place(ctx context.Context, _ extension.ResourceOwner, policy extension.ContainerPolicy, _ string) (extension.Placement, error) {
	_, s, err := ParseConfig(policy.Config.Data)
	if err != nil {
		return extension.Placement{}, fmt.Errorf("%w: %v", extension.ErrSandboxUnavailable, err)
	}
	remote, err := p.remote(s.Endpoint())
	if err != nil {
		// A placement must name one pin for its site commands to use.
		return extension.Placement{}, fmt.Errorf("%w: %v", extension.ErrSandboxUnavailable, err)
	}
	if h := p.Health(ctx, s, "", true); h.Status == "fail" {
		return extension.Placement{}, fmt.Errorf("%w: remote %s: %s", extension.ErrSandboxUnavailable, s.Endpoint(), h.Detail)
	}
	at := extension.Placement{ID: s.Endpoint(), Daemon: s.Daemon(), Summary: "ssh " + s.Endpoint()}
	if remote.StoreUser == s.StoreUser {
		if kept, err := p.storeOf(ctx, s); err == nil {
			at.Store = kept.id()
		}
	}
	return at, nil
}

// SiteRun runs a command on a remote a binding uses. With a toolbelt, the
// execution's token is put at its path there first and its socket is
// forwarded to the same path, as for a run. The command's environment is
// its own, with HOME and a PATH unless it sets one.
func (p *Provider) SiteRun(ctx context.Context, placement string, cmd extension.SiteCommand) (extension.SiteResult, error) {
	s, err := p.remote(placement)
	if err != nil {
		return extension.SiteResult{}, err
	}
	if err := checkCommand(&cmd); err != nil {
		return extension.SiteResult{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, commandTimeout(cmd))
	defer cancel()
	var forward []string
	if cmd.Toolbelt != "" {
		token, err := toolbeltToken(cmd)
		if err != nil {
			return extension.SiteResult{}, err
		}
		if _, err := p.ssh(ctx, s, bytes.NewReader(token), scriptSitePrepare, cmd.TokenFile, cmd.Toolbelt); err != nil {
			return extension.SiteResult{}, fmt.Errorf("%w: %v", extension.ErrSiteUnavailable, err)
		}
		forward = forwardSocket(p.o.Root+cmd.Toolbelt, cmd.Toolbelt)
	}
	return p.run(ctx, s, forward, cmd.Stdin, scriptSiteRun, append(append([]string{cmd.Dir}, cmd.Env...), cmd.Argv...)...)
}

// checkCommand refuses a command that can't be passed to a remote as it is.
func checkCommand(cmd *extension.SiteCommand) error {
	if cmd == nil {
		return nil
	}
	if len(cmd.Argv) == 0 || strings.Contains(cmd.Argv[0], "=") {
		return errors.New("site command: an argv is needed, and its first word can't hold =")
	}
	if cmd.Dir != "" && !filepath.IsAbs(cmd.Dir) {
		return errors.New("site command: its directory must be absolute")
	}
	for _, kv := range cmd.Env {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || !envKey.MatchString(k) || strings.ContainsRune(kv, 0) {
			return errors.New("site command: an environment entry can't be passed to a remote")
		}
	}
	return nil
}

// remote is the settings of the remote a placement names, among those the
// config's bindings use. Bindings that pin it to different host keys
// leave the placement without one pin, so it is unavailable, as splitRef
// refuses a run reference.
func (p *Provider) remote(placement string) (Settings, error) {
	var found *Settings
	kept := map[string]bool{}
	for _, s := range p.o.Remotes() {
		if s.Endpoint() != placement {
			continue
		}
		if found != nil && found.HostKey != s.HostKey {
			return Settings{}, fmt.Errorf("%w: bindings pin %s to different host keys", extension.ErrSiteUnavailable, placement)
		}
		if s.StoreUser != "" {
			kept[s.StoreUser] = true
		}
		s := s
		found = &s
	}
	if found == nil {
		return Settings{}, fmt.Errorf("%w: no binding runs on %s", extension.ErrSiteUnavailable, placement)
	}
	// Which of two store accounts a placement means can't be told, so it
	// has none.
	found.StoreUser = ""
	if len(kept) == 1 {
		for user := range kept {
			found.StoreUser = user
		}
	}
	return *found, nil
}

// bounded keeps the first max bytes written to it.
type bounded struct {
	bytes.Buffer
	max  int
	over bool
}

func (b *bounded) Write(p []byte) (int, error) {
	if room := b.max - b.Len(); room < len(p) {
		b.over = true
		if room > 0 {
			b.Buffer.Write(p[:room])
		}
		return len(p), nil
	}
	return b.Buffer.Write(p)
}

var _ io.Writer = (*bounded)(nil)
