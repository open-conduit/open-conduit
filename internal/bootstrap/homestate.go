package bootstrap

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// A Work's container home is on this host's disk. What the executor says
// its session needs (extension.SessionKeeper) is saved to the artifact
// store as each segment ends, and put back in a home that doesn't have it:
// one on a host that never ran the Work, or whose disk was replaced, or
// that another host has run the Work since. Only the named paths are saved.
// A home can hold credentials and caches, and those stay on the host.

const (
	homeStateMediaType = "application/vnd.open-conduit.home+tar+gzip"
	// maxHomeState bounds what is saved of a home, before compression.
	maxHomeState = 256 << 20
	// homeSavedSuffix is the file beside a home naming the save it was
	// last in step with; homeRestoringSuffix is where a save is unpacked
	// before it replaces what the home has. Neither is ever mounted.
	homeSavedSuffix     = ".saved"
	homeRestoringSuffix = ".restoring"
)

var errHomeTooLarge = fmt.Errorf("the session is over %d MiB", maxHomeState>>20)

// homesTravel reports whether saving a home is of any use: not when the
// artifact store is on this host too, and would be lost with the home.
func (d *daemon) homesTravel() bool {
	if d.artifacts == nil {
		return false
	}
	if r, ok := d.artifacts.(storage.ArtifactReach); ok {
		shared, stated := r.SharesLocation()
		return shared || !stated
	}
	return true
}

// forgetFinished drops what the store keeps of the home and the resource
// of each Work that is finished or gone. Both the container and the
// resource reconcile do it, since a host may have only one of them.
func (d *daemon) forgetFinished(ctx context.Context) error {
	return d.coord.Transact(ctx, storage.Guard{Now: d.now()}, runtime.ForgetFinishedInTx)
}

// sessionPaths are what the executor keeps its session in, under a home.
func (d *daemon) sessionPaths(executor string) []string {
	if k, ok := d.executorMap()[executor].(extension.SessionKeeper); ok {
		return k.SessionPaths()
	}
	return nil
}

// keptHome is the Work's container home on this host, with the saved
// session put back when the home isn't in step with it.
func (d *daemon) keptHome(ctx context.Context, work domain.ID, executor string) (string, error) {
	home, err := d.workHome(work)
	if err != nil || d.artifacts == nil {
		return home, err
	}
	var saved runtime.HomeState
	var ok bool
	if err = storage.View(ctx, d.coord, d.now(), func(tx storage.Tx) (err error) {
		saved, ok, err = runtime.HomeStateInTx(tx, work)
		return err
	}); err != nil || !ok {
		return home, err
	}
	if mark, err := os.ReadFile(home + homeSavedSuffix); err == nil && string(mark) == saved.Ref.ID {
		return home, nil
	}
	err = restoreHome(ctx, d.artifacts, saved.Ref, home, d.sessionPaths(executor))
	switch {
	case errors.Is(err, storage.ErrNotFound), errors.Is(err, storage.ErrCorrupt), errors.Is(err, storage.ErrInvalid):
		// It will never be readable (a restored bundle doesn't carry it):
		// the agent starts from its handoff note.
		d.log.Warn("the Work's saved session can't be read; its next turn starts without it", "work", string(work), "error", err)
		return home, nil
	case err != nil:
		// Trying again may work, and going on would lose the session.
		return "", fmt.Errorf("restoring the saved session: %w", err)
	}
	d.log.Info("restored the Work's session to this host", "work", string(work), "saved_by", string(saved.ExecutionID), "bytes", saved.Ref.Size)
	return home, atomicWrite(home+homeSavedSuffix, []byte(saved.Ref.ID))
}

// homeSaved notes which save the home is in step with, or that the session
// is on this host alone.
func (d *daemon) homeSaved(state runtime.AttemptState, home string, ref *domain.ArtifactRef, err error) {
	if err != nil {
		d.log.Warn("the Work's session couldn't be saved; on another host its next turn would start from its handoff note", "work", string(state.WorkID), "execution", string(state.ExecutionID), "error", err)
	}
	if ref == nil {
		err = ignoreMissing(os.Remove(home + homeSavedSuffix))
	} else {
		err = atomicWrite(home+homeSavedSuffix, []byte(ref.ID))
	}
	if err != nil {
		d.log.Warn("couldn't note the saved session beside its home", "work", string(state.WorkID), "error", err)
	}
}

// saveHome writes the regular files under paths in home to the store,
// each through scrub, and returns nil when there are none. It follows no
// link: the agent wrote the home, and could point one anywhere.
func saveHome(ctx context.Context, store storage.Artifacts, home string, paths []string, scrub func([]byte) []byte) (*domain.ArtifactRef, error) {
	w, err := store.Create(ctx, homeStateMediaType)
	if err != nil {
		return nil, err
	}
	defer w.Close()
	zip := gzip.NewWriter(w)
	out := tar.NewWriter(zip)
	files, total := 0, int64(0)
	for _, p := range paths {
		root, err := realPath(home, p)
		if err != nil {
			return nil, err
		}
		if root == "" {
			continue
		}
		if err = filepath.WalkDir(root, func(name string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if err = ctx.Err(); err != nil {
				return err
			}
			if !d.Type().IsRegular() {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			if total += info.Size(); total > maxHomeState {
				return errHomeTooLarge
			}
			content, err := os.ReadFile(name)
			if err != nil {
				return err
			}
			content = scrub(content)
			rel, err := filepath.Rel(home, name)
			if err != nil {
				return err
			}
			files++
			if err = out.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: filepath.ToSlash(rel), Mode: 0o600, Size: int64(len(content)), ModTime: info.ModTime()}); err != nil {
				return err
			}
			_, err = out.Write(content)
			return err
		}); err != nil {
			return nil, err
		}
	}
	if files == 0 {
		return nil, nil
	}
	if err = errors.Join(out.Close(), zip.Close()); err != nil {
		return nil, err
	}
	ref, err := w.Commit(ctx)
	if err != nil {
		return nil, err
	}
	return &ref, nil
}

// realPath is p beneath home when nothing on the way to it, or it, is a
// link, and "" when it isn't there or one is.
func realPath(home, p string) (string, error) {
	at := home
	parts := strings.Split(p, "/")
	for i, part := range parts {
		at = filepath.Join(at, part)
		info, err := os.Lstat(at)
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		if !info.IsDir() && (i < len(parts)-1 || !info.Mode().IsRegular()) {
			return "", nil
		}
	}
	return at, nil
}

// restoreHome puts a save back: it unpacks the whole of it beside home,
// which proves the content, and then replaces each of paths in home with
// what the save has of it. Done partway it is done again, since the home
// isn't marked in step until it is finished.
func restoreHome(ctx context.Context, store storage.Artifacts, ref domain.ArtifactRef, home string, paths []string) error {
	staged := home + homeRestoringSuffix
	if err := os.RemoveAll(staged); err != nil {
		return err
	}
	if err := os.Mkdir(staged, 0o700); err != nil {
		return err
	}
	defer os.RemoveAll(staged)
	r, err := store.Open(ctx, ref)
	if err != nil {
		return err
	}
	defer r.Close()
	if err = unpackHome(r, staged, paths); err != nil {
		return err
	}
	for _, p := range paths {
		from, err := realPath(staged, p)
		if err != nil {
			return err
		}
		to := filepath.Join(home, filepath.FromSlash(p))
		// The parents are the agent's to have changed: a link there would
		// lead out of the home.
		at := home
		for _, part := range strings.Split(path.Dir(p), "/") {
			at = filepath.Join(at, part)
			if info, err := os.Lstat(at); err == nil && !info.IsDir() {
				if err = os.Remove(at); err != nil {
					return err
				}
			}
			if err = os.Mkdir(at, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
				return err
			}
		}
		if err = os.RemoveAll(to); err != nil {
			return err
		}
		if from == "" {
			continue
		}
		if err = os.Rename(from, to); err != nil {
			return err
		}
	}
	return nil
}

// unpackHome unpacks a save into dir, a new directory of the host's own,
// and reads the content to its end, where the store verifies it. It takes
// only what a save holds: regular files beneath paths.
func unpackHome(r io.Reader, dir string, paths []string) error {
	bad := func(err error) error { return fmt.Errorf("%w: %v", storage.ErrCorrupt, err) }
	source := &readFailure{r: r}
	// A failure to read the store is its own; any other is the content's.
	fail := func(err error) error {
		if source.err != nil {
			return source.err
		}
		return bad(err)
	}
	zip, err := gzip.NewReader(source)
	if err != nil {
		return fail(err)
	}
	in := tar.NewReader(io.LimitReader(zip, 2*maxHomeState))
	for {
		h, err := in.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fail(err)
		}
		if h.Typeflag != tar.TypeReg || !extension.ValidSessionPath(h.Name) || !beneathAny(h.Name, paths) {
			// Another version of the executor kept something else.
			continue
		}
		name := filepath.Join(dir, filepath.FromSlash(h.Name))
		if err = os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			return err
		}
		f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		into := &writeFailure{w: f}
		_, err = io.Copy(into, in)
		if closeErr := f.Close(); into.err == nil {
			into.err = closeErr
		}
		if into.err != nil {
			return into.err
		}
		if err != nil {
			return fail(err)
		}
		if err = os.Chtimes(name, h.ModTime, h.ModTime); err != nil {
			return err
		}
	}
	if _, err = io.Copy(io.Discard, zip); err != nil {
		return fail(err)
	}
	_, err = io.Copy(io.Discard, source)
	return err
}

func beneathAny(name string, paths []string) bool {
	for _, p := range paths {
		if name == p || strings.HasPrefix(name, p+"/") {
			return true
		}
	}
	return false
}

// readFailure keeps the error, other than the end, its reader gave.
type readFailure struct {
	r   io.Reader
	err error
}

func (r *readFailure) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		r.err = err
	}
	return n, err
}

// writeFailure keeps the error its writer gave.
type writeFailure struct {
	w   io.Writer
	err error
}

func (w *writeFailure) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	if err != nil {
		w.err = err
	}
	return n, err
}
