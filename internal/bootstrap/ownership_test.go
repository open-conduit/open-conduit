package bootstrap

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/aws"
	"github.com/open-conduit/open-conduit/extensions/aws/awstest"
	"github.com/open-conduit/open-conduit/internal/artifacts"
	"github.com/open-conduit/open-conduit/internal/localfs"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// The S3 artifact store against the fake the test starts, as an artifact
// backend a storage.json can name; and, for the negative controls, that
// store and the built-in archive with their ownership markers hidden, as
// a store without the check would be.
const (
	testS3          = "test-s3"
	unmarkedS3      = "test-s3-unmarked"
	unmarkedArchive = "test-archive-unmarked"
)

var testS3Backend struct {
	sync.Mutex
	b storage.ArtifactBackend
}

type s3TestBackend struct{ hide bool }

func (b s3TestBackend) Open(ctx context.Context, location string) (storage.ArtifactStore, error) {
	testS3Backend.Lock()
	backend := testS3Backend.b
	testS3Backend.Unlock()
	if backend == nil {
		return nil, storage.ErrInvalid
	}
	s, err := backend.Open(ctx, location)
	if err != nil || !b.hide {
		return s, err
	}
	return unmarkedStore{s}, nil
}

// unmarkedStore is a store that keeps no ownership marker.
type unmarkedStore struct{ storage.ArtifactStore }

type unmarkedArchiveBackend struct{}

func (unmarkedArchiveBackend) Open(ctx context.Context, location string) (storage.EventArchive, error) {
	a, err := sqlite.ArchiveBackend.Open(ctx, location)
	if err != nil {
		return nil, err
	}
	return unstatedArchive{a}, nil
}

func init() {
	storage.RegisterArtifactBackend(testS3, s3TestBackend{})
	storage.RegisterArtifactBackend(unmarkedS3, s3TestBackend{hide: true})
	storage.RegisterEventArchiveBackend(unmarkedArchive, unmarkedArchiveBackend{})
}

// fakeS3 starts the fake for one test and points the test backends at it,
// answering with a prefix in it.
func fakeS3(t *testing.T) (*awstest.Server, string) {
	t.Helper()
	fake := awstest.New(aws.FixtureRegion)
	t.Cleanup(fake.Close)
	fake.AddKey(aws.FixtureKeyID, aws.FixtureSecret, aws.FixtureAccount, "arn:aws:iam::"+aws.FixtureAccount+":user/open-conduit")
	keys := func(context.Context) (aws.Keys, error) {
		return aws.Keys{AccessKeyID: aws.FixtureKeyID, SecretAccessKey: aws.FixtureSecret}, nil
	}
	testS3Backend.Lock()
	testS3Backend.b = aws.ArtifactBackend(aws.Options{Ambient: func(string) func(context.Context) (aws.Keys, error) { return keys }})
	testS3Backend.Unlock()
	t.Cleanup(func() {
		testS3Backend.Lock()
		testS3Backend.b = nil
		testS3Backend.Unlock()
	})
	return fake, fmt.Sprintf("s3://artifacts/oc/shared?region=%s&endpoint=%s", aws.FixtureRegion, url.QueryEscape(fake.URL))
}

// shortRoot is a root short enough for the daemons' sockets.
func shortRoot(t *testing.T) string {
	t.Helper()
	root, err := os.MkdirTemp("", "oc-owner-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	return root
}

// collectSoon makes a daemon collect unreferenced content on its first pass.
func collectSoon(o *Options) { o.ArtifactGrace = time.Hour }

// planted is content in the bucket that the first installation's records
// reference and the second's don't, aged past the grace, so the second
// would collect it as an orphan.
func planted(t *testing.T, fake *awstest.Server) string {
	t.Helper()
	content := []byte("the first installation's")
	sum := sha256.Sum256(content)
	id := strings.Repeat("ab", 32)
	key := "artifacts/oc/shared/objects/" + id + "/" + hex.EncodeToString(sum[:]) + "/m" + base64.RawURLEncoding.EncodeToString([]byte("text/plain"))
	fake.PutObject(key, content)
	fake.Age(48 * time.Hour)
	return key
}

// secondOnOneArtifactStore runs two daemons with different state, one
// after the other, given the same S3 prefix by a copied storage.json, the
// artifact backend named. The second must refuse to start, leaving the
// first's content where it is.
func secondOnOneArtifactStore(t *testing.T, backend string) error {
	fake, location := fakeS3(t)
	root := shortRoot(t)
	choice := `{"backend":"sqlite","artifacts":{"backend":"` + backend + `","location":"` + location + `"}}`
	first := serveChoice(t, root, "a", choice, nil, collectSoon)
	await(t, first, first.ready, "the first installation serving")
	first.cancel()
	if err := <-first.done; err != nil {
		t.Fatalf("the first installation's stop: %v\n%s", err, first.log.text())
	}
	key := planted(t, fake)
	second := serveChoice(t, root, "b", choice, nil, collectSoon)
	select {
	case err := <-second.done:
		if _, kept := fake.Object(key); !kept {
			return fmt.Errorf("the second installation deleted the first's content")
		}
		if !errors.Is(err, storage.ErrOwnedElsewhere) || !strings.Contains(err.Error(), "s3://artifacts/oc/shared") {
			return fmt.Errorf("the second installation stopped with %v, want ErrOwnedElsewhere naming the prefix", err)
		}
		return nil
	case <-second.ready:
	case <-time.After(time.Minute):
		t.Fatalf("the second daemon neither started nor refused\n%s", second.log.text())
	}
	defer func() { second.cancel(); <-second.done }()
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if _, kept := fake.Object(key); !kept {
			return fmt.Errorf("the second installation started on the first's store and deleted its content")
		}
	}
	return fmt.Errorf("the second installation started on the first's store")
}

// Two daemons with different state given one S3 prefix (#954): the second
// refuses to open it, and nothing of the first's is deleted. The negative
// control is a store without the check, on which the second starts and
// collects the first's content as orphans.
func TestSecondInstallationRefusesTheFirstsArtifactStore(t *testing.T) {
	if err := secondOnOneArtifactStore(t, testS3); err != nil {
		t.Fatal(err)
	}
	t.Run("negative_control", func(t *testing.T) {
		if err := secondOnOneArtifactStore(t, unmarkedS3); err == nil || !strings.Contains(err.Error(), "deleted its content") {
			t.Fatalf("a store without the check: %v, want the case to fail with the content deleted", err)
		}
	})
}

// secondOnOneArchive is secondOnOneArtifactStore for one event archive.
func secondOnOneArchive(t *testing.T, backend string) error {
	root := shortRoot(t)
	archive := filepath.Join(root, "archive")
	choice := `{"backend":"sqlite","archive":{"backend":"` + backend + `","location":"` + archive + `"}}`
	first := serveChoice(t, root, "a", choice, nil)
	await(t, first, first.ready, "the first installation serving")
	first.cancel()
	if err := <-first.done; err != nil {
		t.Fatalf("the first installation's stop: %v\n%s", err, first.log.text())
	}
	second := serveChoice(t, root, "b", choice, nil)
	select {
	case err := <-second.done:
		if !errors.Is(err, storage.ErrOwnedElsewhere) || !strings.Contains(err.Error(), archive) {
			return fmt.Errorf("the second installation stopped with %v, want ErrOwnedElsewhere naming the archive", err)
		}
		return nil
	case <-second.ready:
		second.cancel()
		<-second.done
		return fmt.Errorf("the second installation started on the first's archive")
	case <-time.After(time.Minute):
		t.Fatalf("the second daemon neither started nor refused\n%s", second.log.text())
	}
	return nil
}

// The same for two daemons given one event archive, where their Events
// would interleave.
func TestSecondInstallationRefusesTheFirstsArchive(t *testing.T) {
	if err := secondOnOneArchive(t, sqlite.Name); err != nil {
		t.Fatal(err)
	}
	t.Run("negative_control", func(t *testing.T) {
		if err := secondOnOneArchive(t, unmarkedArchive); err == nil || !strings.Contains(err.Error(), "started on the first's archive") {
			t.Fatalf("an archive without the check: %v, want the case to fail", err)
		}
	})
}

// A standby of the same installation, sharing its state, its S3 prefix and
// its archive, takes over and opens both: the same installation is the
// same owner.
func TestStandbyOpensItsInstallationsStorage(t *testing.T) {
	_, location := fakeS3(t)
	root := shortRoot(t)
	choice := `{"backend":"` + sharedTestBackend + `","location":"` + filepath.Join(root, "shared.db") + `","artifacts":{"backend":"` + testS3 + `","location":"` + location + `"},"archive":{"backend":"sqlite","location":"` + filepath.Join(root, "archive") + `"}}`
	first := serveChoice(t, root, "a", choice, nil)
	await(t, first, first.ready, "the first daemon serving")
	second := serveChoice(t, root, "b", choice, nil)
	await(t, second, second.log.seen, "the second daemon waiting as a standby")
	first.cancel()
	if err := <-first.done; err != nil {
		t.Fatalf("the first daemon's stop: %v\n%s", err, first.log.text())
	}
	await(t, second, second.ready, "the standby taking over")
}

// Doctor's account: both locations claimed by the installation; one another
// installation has taken over since (a forced restore) is a failure naming
// it; one whose backend keeps no marker is a warning; before the state has
// an ID there is nothing to check.
func TestOwnershipCheck(t *testing.T) {
	ctx := context.Background()
	const mine, theirs = "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	files, err := artifacts.Backend.Open(ctx, filepath.Join(t.TempDir(), "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()
	events, err := sqlite.ArchiveBackend.Open(ctx, filepath.Join(t.TempDir(), "archive"))
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()
	unmarked, err := claimStorage(ctx, storage.Ownership{Installation: mine}, ownedStorage{"artifact store", files}, ownedStorage{"event archive", events}, ownedStorage{"other store", unmarkedStore{}})
	if err != nil || len(unmarked) != 1 || unmarked[0] != "other store" {
		t.Fatalf("claim: %v, unmarked %v", err, unmarked)
	}
	if c := ownershipCheck(ctx, mine, ownedStorage{"artifact store", files}, ownedStorage{"event archive", events}); c.Status != runtime.CheckOK || c.Detail != "the artifact store and event archive are claimed by installation "+mine {
		t.Fatalf("claimed: %+v", c)
	}
	if c := ownershipCheck(ctx, mine, ownedStorage{"artifact store", files}, ownedStorage{"other store", unmarkedStore{}}); c.Status != runtime.CheckWarn || c.Code != "unmarked" {
		t.Fatalf("unmarked: %+v", c)
	}
	if c := ownershipCheck(ctx, ""); c.Status != runtime.CheckInfo || c.Code != "unclaimed" {
		t.Fatalf("no ID: %+v", c)
	}
	if err := events.(storage.OwnedLocation).Claim(ctx, storage.Ownership{Installation: theirs, TakeOver: true}); err != nil {
		t.Fatal(err)
	}
	if c := ownershipCheck(ctx, mine, ownedStorage{"artifact store", files}, ownedStorage{"event archive", events}); c.Status != runtime.CheckFail || c.Code != "owned_elsewhere" || len(c.Items) != 1 || !strings.Contains(c.Items[0], theirs) {
		t.Fatalf("taken over: %+v", c)
	}
	if _, err := claimStorage(ctx, storage.Ownership{Installation: mine}, ownedStorage{"event archive", events}); !errors.Is(err, storage.ErrOwnedElsewhere) || !strings.Contains(err.Error(), "--take-over-storage") {
		t.Fatalf("claiming a taken-over archive: %v", err)
	}
}

// A stopped daemon refused its storage: state check and the offline doctor
// say which location another installation claimed.
func TestStoppedDaemonReportsAClaimedLocation(t *testing.T) {
	ctx := context.Background()
	const mine, theirs = "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sqlite.Open(ctx, filepath.Join(dir, "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transact(ctx, storage.Guard{Now: time.Now()}, func(tx storage.Tx) error {
		return putContainerHosts(tx, extension.ContainerHosts{Host: mine})
	}); err != nil {
		t.Fatal(err)
	}
	db.Close()
	kept := filepath.Join(t.TempDir(), "kept")
	writeChoice(t, dir, `{"backend": "sqlite", "artifacts": {"backend": "files", "location": "`+kept+`"}}`)
	if c, ok := OwnershipCheck(ctx, dir); !ok || c.Status != runtime.CheckOK || !strings.Contains(c.Detail, mine) {
		t.Fatalf("an unclaimed store: %+v, %v", c, ok)
	}
	if err := localfs.WriteOwner(kept, theirs, time.Now()); err != nil {
		t.Fatal(err)
	}
	c, ok := OwnershipCheck(ctx, dir)
	if !ok || c.Status != runtime.CheckFail || c.Code != "owned_elsewhere" || len(c.Items) != 1 || !strings.Contains(c.Items[0], theirs) || !strings.Contains(c.Items[0], kept) {
		t.Fatalf("doctor on a claimed store: %+v, %v", c, ok)
	}
	r, err := CheckState(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range r.Checks {
		if c.Name == ownershipName {
			if c.Status != "fail" || !strings.Contains(c.Message, theirs) || r.OK {
				t.Fatalf("state check: %+v (ok %v)", c, r.OK)
			}
			return
		}
	}
	t.Fatalf("no ownership check: %+v", r.Checks)
}
