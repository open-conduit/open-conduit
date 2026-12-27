package extensiontest

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"
)

// What extensiontest builds (open-conduit, os and the packages under test)
// it keeps in a cache directory rather than a new temporary directory per
// test binary, which nothing could remove afterwards: this package can't
// own its importers' TestMain. A later run reuses an entry, and the next
// run that looks removes an entry no run has used for cacheTTL, and every
// binaries entry beyond the keptBins most recently used (#445).

// CacheEnv names a directory to keep the cache in instead of
// <user cache directory>/open-conduit/extensiontest.
const CacheEnv = "OPEN_CONDUIT_EXTENSIONTEST_CACHE"

// cacheTTL is how long an unused entry is kept.
const cacheTTL = 24 * time.Hour

// keptBins is how many binaries entries (bin-, up to 100 MB each) are kept
// whatever their age: each change to the source makes a new one. One used
// within inUse is kept too, since a test binary may still be running it.
const (
	keptBins = 4
	inUse    = time.Hour
)

// cacheRoot is the cache directory.
func cacheRoot() (string, error) {
	if dir := os.Getenv(CacheEnv); dir != "" {
		return dir, nil
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("extensiontest: no cache directory for what it builds (set %s): %w", CacheEnv, err)
	}
	return filepath.Join(base, "open-conduit", "extensiontest"), nil
}

// openCache makes the cache directory and removes its stale entries.
func openCache() (string, error) {
	root, err := cacheRoot()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", fmt.Errorf("extensiontest: cache: %w", err)
	}
	pruneCache(root, time.Now())
	return root, nil
}

// pruneCache removes every entry (and every half-built one, and a killed
// build's lock file) under root last used before now less cacheTTL, and
// every bin- entry but the keptBins most recently used, unless it was used
// within inUse.
func pruneCache(root string, now time.Time) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	type bin struct {
		name string
		used time.Time
	}
	var bins []bin
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue
		}
		if !e.IsDir() {
			// The lock file of a build that was killed.
			if strings.HasPrefix(e.Name(), lockPrefix) && now.Sub(info.ModTime()) > cacheTTL {
				_ = os.Remove(filepath.Join(root, e.Name()))
			}
			continue
		}
		if now.Sub(info.ModTime()) > cacheTTL {
			_ = os.RemoveAll(filepath.Join(root, e.Name()))
		} else if strings.HasPrefix(e.Name(), "bin-") {
			bins = append(bins, bin{e.Name(), info.ModTime()})
		}
	}
	sort.Slice(bins, func(i, j int) bool { return bins[i].used.After(bins[j].used) })
	for i, b := range bins {
		if i >= keptBins && now.Sub(b.used) > inUse {
			_ = os.RemoveAll(filepath.Join(root, b.name))
		}
	}
}

// cacheEntry is root/key, made by fill on a miss. fill writes into a new
// directory, which becomes the entry whole by a rename, so a concurrent
// test binary sees no entry or a complete one. A hit marks the entry used.
//
// A miss takes the entry's lock before it fills. Test binaries that miss
// the same entry at once (several packages' tests, or one package's run
// from a pool of processes) would otherwise each build it, and the entry
// that takes longest is the race-built daemon every one of them needs
// first. With the lock one builds and the rest wait and reuse it.
func cacheEntry(root, key string, fill func(dir string) error) (string, error) {
	entry := filepath.Join(root, key)
	if usedEntry(entry) {
		return entry, nil
	}
	// Without a lock (a filesystem that has none) it builds as before:
	// settleEntry keeps the first of two builds.
	if unlock, err := lockEntry(root, key); err == nil {
		defer unlock()
		if usedEntry(entry) {
			return entry, nil
		}
	}
	tmp, err := os.MkdirTemp(root, ".building-")
	if err != nil {
		return "", fmt.Errorf("extensiontest: cache: %w", err)
	}
	if err := fill(tmp); err != nil {
		_ = os.RemoveAll(tmp)
		return "", err
	}
	return settleEntry(tmp, entry)
}

// usedEntry reports whether entry is there, and marks it used.
func usedEntry(entry string) bool {
	if _, err := os.Stat(entry); err != nil {
		return false
	}
	now := time.Now()
	_ = os.Chtimes(entry, now, now)
	return true
}

// lockPrefix starts the name of an entry's lock file in the cache root.
const lockPrefix = ".lock-"

// lockWait, when a test sets it, is called before lockEntry waits for a
// lock that is held.
var lockWait func()

// lockEntry takes the lock of the entry key, waiting while another test
// binary (or another test in this one) holds it. The lock is an flock on
// a file in root, which the kernel releases if its holder dies. unlock
// removes the file while it still holds the lock, so the cache keeps no
// file for each entry; a waiter that was given the removed file's lock
// sees that the name is no longer its file and starts again.
func lockEntry(root, key string) (unlock func(), err error) {
	path := filepath.Join(root, lockPrefix+key)
	for {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
		if err != nil {
			return nil, err
		}
		if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			if lockWait != nil {
				lockWait()
			}
			err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		}
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		held, herr := f.Stat()
		named, nerr := os.Stat(path)
		if herr == nil && nerr == nil && os.SameFile(held, named) {
			return func() {
				_ = os.Remove(path)
				_ = f.Close()
			}, nil
		}
		_ = f.Close()
	}
}

// settleEntry renames the built directory tmp to entry; when entry is
// already there (another test binary got there first, or built the same
// package), it keeps that one and marks it used.
func settleEntry(tmp, entry string) (string, error) {
	if err := os.Rename(tmp, entry); err != nil {
		_ = os.RemoveAll(tmp)
		if _, serr := os.Stat(entry); serr != nil {
			return "", fmt.Errorf("extensiontest: cache: %w", err)
		}
		now := time.Now()
		_ = os.Chtimes(entry, now, now)
	}
	return entry, nil
}

// buildKey identifies what `go build` makes of each package with args, run
// in the current directory: the build ID of the package and of everything
// it is built from, which change with the source and with the flags. The
// package's own ID isn't enough. It covers the compiled output of its
// direct imports, so it misses a change further down that leaves the
// packages between compiling to the same thing.
func buildKey(args []string, pkgs ...string) (string, error) {
	list := append(append([]string{"list", "-deps", "-export", "-f", "{{.ImportPath}} {{.BuildID}}"}, args...), pkgs...)
	out, err := exec.Command("go", list...).Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return "", fmt.Errorf("go list %s: %v\n%s", strings.Join(pkgs, " "), err, exit.Stderr)
		}
		return "", fmt.Errorf("go list %s: %v", strings.Join(pkgs, " "), err)
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s/%s %q\n%s", runtime.GOOS, runtime.GOARCH, args, out)
	return hex.EncodeToString(h.Sum(nil))[:32], nil
}

// treeKey is a digest of every file under dir: its path, mode and content.
func treeKey(dir string) (string, error) {
	h := sha256.New()
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		fmt.Fprintf(h, "%s %o\n", filepath.ToSlash(rel), info.Mode())
		if !info.Mode().IsRegular() {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(h, f)
		return err
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil))[:32], nil
}
