package extension

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"strings"
)

// A site's store is storage its container provider keeps out of every run's
// reach, for what a resource provider fetched for one run and can use again
// for another: a repository's objects, say. A directory at the site can't be
// that. Commands at a site run within a launch's boundary, so a run could
// change what the next one is given there, and a machine made for one run
// takes its disk with it.
//
// The container provider owns the storage: where it is, how long it is kept
// and how big it grows. The resource provider owns what is in it, and must
// prove, with the run's own sign-in, that the run may have it before giving
// it any. Neither learns the other's business, as with a Site.
//
// A store only ever saves time. Whatever happens to it, a resource provider
// makes the resource without it.

// StoreCommand is one use of a site's store. From runs in the store: in the
// directory kept for Key, which is empty the first time and otherwise as the
// last command left it, or empty again when the provider has cleared it. To,
// when set, runs at the site with what From writes to its standard output as
// its standard input. That is the only way anything leaves the store, and
// nothing gets into it from the site. The two are the ends of a pipe: they may
// run at once, so what is given needn't be kept anywhere on the way, and a To
// that stops reading can make From fail.
type StoreCommand struct {
	// Key names what is kept. The host makes it the resource provider's
	// and the scope's own (PlacedSite.StoreRun), so neither another scope
	// nor another resource provider ever reaches it by the same name.
	Key string
	// From is the command in the store. Its Dir is always the key's
	// directory, so it names none. It has the run's toolbelt and environment
	// layer, as a command at the site does, so what it fetches is fetched as
	// the run would. Its HOME is an empty directory of its own, and it has
	// no input.
	From SiteCommand
	// To is an ordinary command at the site, but for its input and having no
	// toolbelt and no run environment.
	To *SiteCommand
}

// StoreResult is what each command of a StoreCommand did. With a To, From's
// Stdout is empty, since To was given it. To is nil when it had none, or when
// From failed before it ran. A From that failed may have given To only part
// of its output, so what To made is good only when both exited with 0.
type StoreResult struct {
	From SiteResult
	To   *SiteResult
}

// ContainerStorer is an optional ContainerPlacer capability: a provider that
// keeps a store for its placements, and names the one each reaches
// (Placement.Store).
//
// It must hold these, whatever runs at its placements:
//
//   - no run, and no command at a site, reads or changes what a store
//     holds, or a command running in one;
//   - nothing a run wrote reaches a command in a store: not its HOME, its
//     PATH or its working directory;
//   - what a key's directory holds is all there or all gone. The provider
//     may clear one no command is using, to make room or because nothing
//     has used it for a while, and never clears part of one;
//   - it reaches the toolbelt as a command at the site does, at the same
//     paths or, where those are the run's, at others, which it then puts in
//     the command's OS_ENDPOINT and OS_TOKEN_FILE.
//
// A provider that can't hold them for a placement leaves its Store empty.
// One that can't run a command there answers ErrSiteUnavailable.
type ContainerStorer interface {
	ContainerPlacer
	StoreRun(ctx context.Context, placement string, cmd StoreCommand) (StoreResult, error)
}

// ContainerStoring is optional beside ContainerStorer, as ContainerCollecting
// is beside ContainerCollector: Storing false means the provider keeps no
// store.
type ContainerStoring interface {
	Storing() bool
}

// Stores reports whether p keeps stores for its placements.
func Stores(p ContainerPlacer) bool {
	if _, ok := p.(ContainerStorer); !ok {
		return false
	}
	if s, ok := p.(ContainerStoring); ok {
		return s.Storing()
	}
	return true
}

// SiteStorer is a Site that may have a store. Store names it, "" for none:
// two sites that name the same one reach the same storage.
type SiteStorer interface {
	Site
	Store() string
	StoreRun(ctx context.Context, cmd StoreCommand) (StoreResult, error)
}

// StoreAt is the site with its store, false when it has none.
func StoreAt(s Site) (SiteStorer, bool) {
	st, ok := s.(SiteStorer)
	return st, ok && st.Store() != ""
}

// Store is the store the placement reaches. Without the host's word on whose
// it is (StoreFor and StoreSpace) there is none.
func (s PlacedSite) Store() string {
	if s.StoreFor == "" || s.StoreSpace == "" || !Stores(s.Placer) || s.At.Store == "" {
		return ""
	}
	return SiteID(s.Provider, s.At.Store)
}

// StoreRun runs a command in the store under the key's own name there.
func (s PlacedSite) StoreRun(ctx context.Context, cmd StoreCommand) (StoreResult, error) {
	if s.Store() == "" {
		return StoreResult{}, fmt.Errorf("%w: it has no store", ErrSiteUnavailable)
	}
	if cmd.Key == "" || len(cmd.From.Argv) == 0 || cmd.From.Dir != "" || len(cmd.From.Stdin) > 0 || cmd.To != nil && len(cmd.To.Argv) == 0 {
		return StoreResult{}, errors.New("store command: a key, and an argv for each command, are needed, and the one in the store has no directory and no input of its own")
	}
	cmd.Key = StoreKey(s.StoreSpace, s.StoreFor, cmd.Key)
	// The layer is the run's, and so may be where it points these.
	in := s
	in.Env = maps.Clone(s.Env)
	for _, name := range []string{"HOME", "PATH", "XDG_CONFIG_HOME"} {
		delete(in.Env, name)
	}
	cmd.From = in.command(cmd.From)
	if cmd.To != nil {
		to := *cmd.To
		to.Toolbelt, to.TokenFile, to.Stdin = "", "", nil
		cmd.To = &to
	}
	return s.Placer.(ContainerStorer).StoreRun(ctx, s.At.ID, cmd)
}

// StoreKey is the name a container provider keeps a key under: 64 hex
// digits, which only the same space, resource provider and key give.
func StoreKey(space, provider, key string) string {
	h := sha256.New()
	for _, part := range []string{space, provider, key} {
		// Each part's length first, so no two sets of parts read the same.
		fmt.Fprintf(h, "%d:%s", len(part), part)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ValidStoreKey reports whether key is one StoreKey gives, for a provider
// that names a directory by it.
func ValidStoreKey(key string) bool {
	return len(key) == sha256.Size*2 && strings.Trim(key, "0123456789abcdef") == ""
}
