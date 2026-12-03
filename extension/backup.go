package extension

import (
	"context"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
)

// BackupDestinationConfigSchema labels the config the host hands a backup
// destination: the operator's settings.backup.destinations[].config, an
// object passed on as written. Its shape is the providing package's own,
// which it checks through validate (kind backup_destination).
const BackupDestinationConfigSchema = "core.config.backup_destination.v1"

// BackupManifest is the file whose presence makes a stored bundle complete.
// The host puts it last, so a bundle cut short by a failure is never listed.
const BackupManifest = "manifest.json"

// BackupTarget is one configured destination.
type BackupTarget struct {
	// Name is the operator's name for the destination.
	Name string
	// Config is its config (schema BackupDestinationConfigSchema).
	Config domain.Payload
}

// BackupFile is one file of a bundle: its slash-separated path inside the
// bundle and its size in bytes.
type BackupFile struct {
	Path string
	Size int64
}

// BackupDestination stores backup bundles somewhere other than the host's
// disk. The bytes are opaque to it. The host authenticates what it fetches
// against the operator's trust keys, so a destination is never trusted for
// a bundle's integrity or origin. Retention, versioning, object lock and
// server-side encryption are the destination owner's policy.
type BackupDestination interface {
	// Put stores one file, reading r to its end. A file must become visible
	// only once all of it is stored.
	//
	// A stored file is never meant to change: the host doesn't put a path
	// the destination already holds at the file's size, except to retry a
	// put whose outcome it never learned. So a destination may be
	// write-once. Putting a path it already holds then either succeeds,
	// when what it holds is the same file, or fails and leaves what it
	// holds; one that can't compare contents may take a file of the same
	// size as the same file. A destination that does replace a path
	// replaces it whole. Either way a path never holds a mix of two puts,
	// and a put that succeeds leaves a file of its size there.
	Put(ctx context.Context, t BackupTarget, bundle string, f BackupFile, r io.Reader) error
	// List names the complete bundles: those holding BackupManifest.
	List(ctx context.Context, t BackupTarget) ([]string, error)
	// Files lists a bundle's stored files. A bundle the destination doesn't
	// hold has none: that is an empty list, not an error, because the host
	// asks before uploading.
	Files(ctx context.Context, t BackupTarget, bundle string) ([]BackupFile, error)
	// Read returns up to length bytes of a file from offset, and whether
	// they reach its end.
	Read(ctx context.Context, t BackupTarget, bundle, path string, offset int64, length int) ([]byte, bool, error)
}

// BackupStored is a name a target holds files under (a bundle, whole or cut
// short, or a part bundles share) and when the newest of them was stored.
type BackupStored struct {
	Name     string
	Modified time.Time
}

// BackupPruner is the optional delete side of a BackupDestination, for a
// type declared with prune (protocol.BackupDestinationDecl.Prune). With it
// the host prunes a destination to the bundles an operator keeps: it alone
// knows which shared parts a bundle names, so which may go is its call, not
// the destination's.
type BackupPruner interface {
	// Stored names everything the target holds a file under, complete or
	// not, each once, with the time the newest of its files was stored.
	Stored(ctx context.Context, t BackupTarget) ([]BackupStored, error)
	// Delete removes one file. Deleting a file the target doesn't hold is
	// not an error, so a prune cut short can run again.
	Delete(ctx context.Context, t BackupTarget, bundle, path string) error
}

var (
	backupBundleName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	backupPathPart   = regexp.MustCompile(`^[A-Za-z0-9._-]{1,255}$`)
)

// ValidBackupBundle says whether name can name a stored bundle.
func ValidBackupBundle(name string) bool { return backupBundleName.MatchString(name) }

// ValidBackupPath says whether p is a safe relative path inside a bundle:
// slash-separated plain names, none of them "." or "..". What a destination
// reports is untrusted, and the host writes fetched files under these paths.
func ValidBackupPath(p string) bool {
	if p == "" || len(p) > 1024 {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		if part == "." || part == ".." || !backupPathPart.MatchString(part) {
			return false
		}
	}
	return true
}
