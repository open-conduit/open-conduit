package aws

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/extensions/aws/awstest"
	"github.com/open-conduit/open-conduit/protocol/artifactstore"
	"github.com/open-conduit/open-conduit/storage"
)

const providerEnv = "OPEN_CONDUIT_TEST_AWS_ARTIFACT_PROVIDER"

// TestMain lets this test binary be the provider process, run as
// `open-conduit extension-run aws artifact-provider` runs it: Main with the
// subcommand, its identity from the environment.
func TestMain(m *testing.M) {
	// No test reaches the real instance metadata service, here or in
	// the provider processes it starts.
	os.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	if os.Getenv(providerEnv) != "" {
		os.Exit(Main([]string{ArtifactProvider}))
	}
	os.Exit(m.Run())
}

var bucketRuns atomic.Int64

// artifactFake is a fake S3 that the fixture key pair can call, and a
// location for a fresh store in it each call.
func artifactFake(t *testing.T) (*awstest.Server, func() string) {
	t.Helper()
	fake := awstest.New(FixtureRegion)
	t.Cleanup(fake.Close)
	fake.AddKey(FixtureKeyID, FixtureSecret, FixtureAccount, "arn:aws:iam::"+FixtureAccount+":user/open-conduit")
	return fake, func() string {
		return fmt.Sprintf("s3://artifacts/oc/run%d?region=%s&endpoint=%s", bucketRuns.Add(1), FixtureRegion, url.QueryEscape(fake.URL))
	}
}

// nestedLocation is a prefix inside location's.
func nestedLocation(location string) string {
	u, err := url.Parse(location)
	if err != nil {
		panic(err)
	}
	u.Path += "/inner"
	return u.String()
}

func fixtureKeys(context.Context) (Keys, error) {
	return Keys{AccessKeyID: FixtureKeyID, SecretAccessKey: FixtureSecret}, nil
}

// testBackend copies in parts of 3 bytes above maxCopy, so a multipart
// copy of the suite's small contents has several parts in flight.
func testBackend(part, maxCopy int64) *artifactBackend {
	return &artifactBackend{o: Options{Now: time.Now, Backoff: func(int) time.Duration { return 0 }, Log: os.Stderr}, keys: fixtureKeys, part: part, maxCopy: maxCopy, copyPart: 3}
}

// testInstallation is the installation the tests claim stores for.
const testInstallation = "0123456789abcdef0123456789abcdef"

// swept claims an open store, which starts its background sweep, and
// waits for the sweep.
func swept(t *testing.T, s storage.ArtifactStore) {
	t.Helper()
	if err := s.(storage.OwnedLocation).Claim(context.Background(), storage.Ownership{Installation: testInstallation}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.(*s3Artifacts).swept:
	case <-time.After(10 * time.Second):
		t.Fatal("the sweep never finished")
	}
}

// corrupt flips a byte of ref's object in the fake, keeping its length.
func corrupt(fake *awstest.Server) func(*testing.T, string, storage.ArtifactRef) {
	return func(t *testing.T, location string, ref storage.ArtifactRef) {
		c, err := ParseArtifactLocation(location)
		if err != nil {
			t.Fatal(err)
		}
		keys := fake.Keys(c.Bucket + "/" + c.root() + "objects/" + ref.ID + "/")
		if len(keys) != 1 {
			t.Fatalf("objects for %s: %v", ref.ID, keys)
		}
		b, _ := fake.Object(keys[0])
		if len(b) == 0 {
			t.Fatalf("%s is empty", keys[0])
		}
		b[0] ^= 0xff
		fake.PutObject(keys[0], b)
	}
}

// The store meets the artifact contract whether content goes up in one PUT,
// in parts copied into place with one CopyObject, or in parts copied in
// parts (part sizes shrunk so the suite's small contents take each path).
func TestS3ArtifactConformance(t *testing.T) {
	for _, tc := range []struct {
		name          string
		part, maxCopy int64
	}{
		{"single_put", s3PartSize, s3MaxCopy},
		{"multipart", 4, s3MaxCopy},
		{"multipart_copy", 4, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, location := artifactFake(t)
			conformance.RunArtifacts(t, conformance.ArtifactHarness{
				Backend:  testBackend(tc.part, tc.maxCopy),
				Location: func(*testing.T, string) string { return location() },
				Corrupt:  corrupt(fake),
				Nested:   nestedLocation,
			})
		})
	}
}

// The same store as a provider process the host starts: this test binary
// running Main with the artifact-provider subcommand, signing with the key
// pair in its environment.
func TestS3ArtifactProviderConformance(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	fake, location := artifactFake(t)
	t.Setenv(providerEnv, "1")
	t.Setenv("AWS_ACCESS_KEY_ID", FixtureKeyID)
	t.Setenv("AWS_SECRET_ACCESS_KEY", FixtureSecret)
	backend := artifactstore.Command(exe)
	conformance.RunArtifacts(t, conformance.ArtifactHarness{
		Backend:  backend,
		Location: func(*testing.T, string) string { return location() },
		Corrupt:  corrupt(fake),
		Nested:   nestedLocation,
	})
	s, err := backend.Open(context.Background(), location())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if shared, stated := s.(storage.ArtifactReach).SharesLocation(); !shared || !stated {
		t.Fatalf("a bucket store said shared=%v stated=%v", shared, stated)
	}
	// The negative control: without an identity the provider can't open
	// the bucket.
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	t.Setenv("PATH", "")
	if s, err := backend.Open(context.Background(), location()); err == nil {
		s.Close()
		t.Fatal("opened a bucket with no identity")
	}
}

func TestParseArtifactLocation(t *testing.T) {
	c, err := ParseArtifactLocation("s3://my-bucket/oc/prod/?region=auto&endpoint=https%3A%2F%2Facct.r2.cloudflarestorage.com")
	if err != nil || c != (S3Config{Bucket: "my-bucket", Region: "auto", Prefix: "oc/prod", Endpoint: "https://acct.r2.cloudflarestorage.com"}) {
		t.Fatalf("got %+v, %v", c, err)
	}
	if c, err := ParseArtifactLocation("s3://my-bucket?region=eu-west-2"); err != nil || c.Prefix != "" {
		t.Fatalf("no prefix: %+v, %v", c, err)
	}
	for _, bad := range []string{
		"",
		"/abs/path",
		"s3:///prefix?region=eu-west-2",
		"https://my-bucket/p?region=eu-west-2",
		"s3://my-bucket/p",
		"s3://my-bucket/p?region=eu-west-2&profile=x",
		"s3://my-bucket/p?region=eu-west-2&region=eu-west-1",
		"s3://my-bucket/../p?region=eu-west-2",
		"s3://key:secret@my-bucket/p?region=eu-west-2",
		"s3://my.bucket/p?region=eu-west-2",
		"s3://my-bucket/p?region=eu-west-2&endpoint=ftp%3A%2F%2Fhost",
	} {
		if _, err := ParseArtifactLocation(bad); !errors.Is(err, storage.ErrInvalid) {
			t.Errorf("%q: got %v, want ErrInvalid", bad, err)
		}
	}
}

// What a writer that died left in the bucket is cleared up by a later open
// once it is old enough, and what is younger may be another process's
// writer, so it stays. Both listings are read page by page, so what is
// stale behind a page of young entries is reached too.
func TestS3ArtifactOpenClearsUpDeadWriters(t *testing.T) {
	ctx := context.Background()
	fake, location := artifactFake(t)
	fake.S3PageSize = 1
	b := testBackend(4, s3MaxCopy)
	loc := location()
	c, _ := ParseArtifactLocation(loc)
	pending := c.Bucket + "/" + c.root() + "pending/"
	dead := func(name string) {
		s, err := b.Open(ctx, loc)
		if err != nil {
			t.Fatal(err)
		}
		w, err := s.Create(ctx, "text/plain")
		if err != nil {
			t.Fatal(err)
		}
		// Two parts up, and the process gone without a Close.
		if _, err = io.WriteString(w, "eight by"); err != nil {
			t.Fatal(err)
		}
		fake.PutObject(pending+name, []byte("a completed upload never copied"))
		swept(t, s)
	}
	// The stale ones list after the young one.
	dead("zz1")
	dead("zz2")
	if fake.OpenUploads() != 2 {
		t.Fatalf("%d uploads open", fake.OpenUploads())
	}
	fake.Age(s3Stale + time.Hour)
	dead("aa")
	s, err := b.Open(ctx, loc)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	swept(t, s)
	if n := fake.OpenUploads(); n != 1 {
		t.Fatalf("after the sweep %d uploads are open, want the young one alone", n)
	}
	if keys := fake.Keys(pending); len(keys) != 1 || keys[0] != pending+"aa" {
		t.Fatalf("pending objects after the sweep: %v", keys)
	}
}

// An identity may be kept from listing uploads on purpose, so that refusal
// is logged as what it means and any other as the fault it is. Either way
// the store opens and stale pending objects are cleared up.
func TestS3ArtifactSweepWithoutUploadListing(t *testing.T) {
	for _, c := range []struct{ code, log string }{
		{"AccessDenied", "aws artifact store: not allowed to list unfinished uploads (s3:ListBucketMultipartUploads), so clearing them up is left to the bucket's lifecycle rules\n"},
		{"RequestTimeTooSkewed", "aws artifact store: listing unfinished uploads: s3 refused the call: RequestTimeTooSkewed (403)\n"},
	} {
		t.Run(c.code, func(t *testing.T) {
			fake, location := artifactFake(t)
			fake.RefuseUploadListing = c.code
			loc := location()
			at, _ := ParseArtifactLocation(loc)
			pending := at.Bucket + "/" + at.root() + "pending/"
			fake.PutObject(pending+"zz1", []byte("a dead writer's"))
			fake.Age(s3Stale + time.Hour)
			b := testBackend(s3PartSize, s3MaxCopy)
			var log strings.Builder
			b.o.Log = &log
			s, err := b.Open(context.Background(), loc)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			swept(t, s)
			if log.String() != c.log {
				t.Errorf("logged %q, want %q", log.String(), c.log)
			}
			if keys := fake.Keys(pending); len(keys) != 0 {
				t.Errorf("pending objects after the sweep: %v", keys)
			}
		})
	}
}

// Content larger than a part is uploaded as it is written, and nothing but
// the published object is left once it commits; an aborted one leaves
// nothing at all.
func TestS3ArtifactLargeWriteLeavesOnlyTheObject(t *testing.T) {
	ctx := context.Background()
	fake, location := artifactFake(t)
	loc := location()
	c, _ := ParseArtifactLocation(loc)
	s, err := testBackend(4, 8).Open(ctx, loc)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	content := strings.Repeat("0123456789", 5)
	w, _ := s.Create(ctx, "application/x-ndjson; charset=utf-8")
	if _, err := io.WriteString(w, content); err != nil {
		t.Fatal(err)
	}
	if fake.OpenUploads() != 1 {
		t.Fatalf("parts weren't sent as written: %d uploads", fake.OpenUploads())
	}
	ref, err := w.Commit(ctx)
	if err != nil {
		t.Fatal(err)
	}
	keys := fake.Keys(c.Bucket + "/")
	if len(keys) != 1 || !strings.HasPrefix(keys[0], c.Bucket+"/oc/") || !strings.Contains(keys[0], "/objects/"+ref.ID+"/"+ref.SHA256+"/m") || fake.OpenUploads() != 0 {
		t.Fatalf("after commit the bucket holds %v and %d uploads", keys, fake.OpenUploads())
	}
	r, err := s.Open(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	if err != nil || string(got) != content {
		t.Fatalf("read %q, %v", got, err)
	}
	w, _ = s.Create(ctx, "text/plain")
	_, _ = io.WriteString(w, content)
	_ = w.Close()
	if keys := fake.Keys(c.Bucket + "/"); len(keys) != 1 || fake.OpenUploads() != 0 {
		t.Fatalf("an aborted write left %v and %d uploads", keys, fake.OpenUploads())
	}
}

// A page of the bucket's listing holds fewer keys than the store was asked
// for, so List reads on, and objects in the prefix that this store didn't
// write are passed over.
func TestS3ArtifactListReadsPastShortPagesAndStrangers(t *testing.T) {
	ctx := context.Background()
	fake, location := artifactFake(t)
	fake.S3PageSize = 2
	loc := location()
	c, _ := ParseArtifactLocation(loc)
	s, err := testBackend(s3PartSize, s3MaxCopy).Open(ctx, loc)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	want := map[string]bool{}
	for i := 0; i < 5; i++ {
		w, _ := s.Create(ctx, "text/plain")
		_, _ = fmt.Fprintf(w, "content %d", i)
		ref, err := w.Commit(ctx)
		if err != nil {
			t.Fatal(err)
		}
		want[ref.ID] = true
	}
	fake.PutObject(c.Bucket+"/"+c.root()+"objects/not-ours.txt", []byte("x"))
	got, err := s.List(ctx, "", 1000)
	if err != nil || len(got) != 5 {
		t.Fatalf("listed %d, %v", len(got), err)
	}
	for i, a := range got {
		if !want[a.Ref.ID] || (i > 0 && got[i-1].Ref.ID >= a.Ref.ID) || a.PublishedAt.IsZero() {
			t.Fatalf("listing %d: %+v", i, a)
		}
	}
	rest, err := s.List(ctx, got[1].Ref.ID, 2)
	if err != nil || len(rest) != 2 || rest[0].Ref.ID != got[2].Ref.ID || rest[1].Ref.ID != got[3].Ref.ID {
		t.Fatalf("after %s: %+v, %v", got[1].Ref.ID, rest, err)
	}
}

// Two installations given one prefix: the second's open changes nothing in
// the bucket (no sweep of the first's stale uploads or pending objects),
// its claim is refused naming the owner, and so is a claim on a prefix
// inside the first's. A standby of the first claims as before.
func TestS3ArtifactAnotherInstallationTouchesNothing(t *testing.T) {
	ctx := context.Background()
	fake, location := artifactFake(t)
	b := testBackend(4, s3MaxCopy)
	loc := location()
	c, _ := ParseArtifactLocation(loc)
	first, err := b.Open(ctx, loc)
	if err != nil {
		t.Fatal(err)
	}
	swept(t, first)
	ref, err := func() (storage.ArtifactRef, error) {
		w, err := first.Create(ctx, "text/plain")
		if err != nil {
			return storage.ArtifactRef{}, err
		}
		if _, err = io.WriteString(w, "the first's"); err != nil {
			return storage.ArtifactRef{}, err
		}
		return w.Commit(ctx)
	}()
	if err != nil {
		t.Fatal(err)
	}
	w, err := first.Create(ctx, "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.WriteString(w, "eight by"); err != nil {
		t.Fatal(err)
	}
	pending := c.Bucket + "/" + c.root() + "pending/"
	fake.PutObject(pending+"left", []byte("a completed upload never copied"))
	fake.Age(s3Stale + time.Hour)
	before := len(fake.Keys(c.Bucket + "/" + c.root()))
	for _, at := range []string{loc, nestedLocation(loc)} {
		second, err := b.Open(ctx, at)
		if err != nil {
			t.Fatal(err)
		}
		err = second.(storage.OwnedLocation).Claim(ctx, storage.Ownership{Installation: "fedcba9876543210fedcba9876543210"})
		if !errors.Is(err, storage.ErrOwnedElsewhere) || !strings.Contains(err.Error(), testInstallation) || !strings.Contains(err.Error(), "s3://artifacts/"+c.Prefix) {
			t.Fatalf("another installation's claim at %s: %v", at, err)
		}
		if err := second.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if n := fake.OpenUploads(); n != 1 {
		t.Fatalf("%d uploads open after another installation opened the prefix, want the first's one", n)
	}
	if n := len(fake.Keys(c.Bucket + "/" + c.root())); n != before {
		t.Fatalf("%d objects under the prefix after another installation opened it, want %d", n, before)
	}
	_ = w.Close()
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	standby, err := b.Open(ctx, loc)
	if err != nil {
		t.Fatal(err)
	}
	defer standby.Close()
	swept(t, standby)
	r, err := standby.Open(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	if keys := fake.Keys(pending); len(keys) != 0 {
		t.Fatalf("the owner's sweep left %v", keys)
	}
}

// The first claim of a store that already holds content (an upgrade) looks
// below the prefix for another store's marker without reading objects/,
// so its cost doesn't grow with the artifacts held and it fits one
// provider call however large the store is. It still finds a marker in any
// other directory, under pending/ included.
func TestS3ArtifactFirstClaimSkipsTheObjects(t *testing.T) {
	ctx := context.Background()
	fake, location := artifactFake(t)
	fake.S3PageSize = 2
	b := testBackend(s3PartSize, s3MaxCopy)
	loc := location()
	c, _ := ParseArtifactLocation(loc)
	s, err := b.Open(ctx, loc)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		w, err := s.Create(ctx, "text/plain")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.WriteString(w, "held"); err != nil {
			t.Fatal(err)
		}
		if _, err = w.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// The claim starts the store's sweep, which lists pending/ from a
	// goroutine of its own, so the listings are read once it has finished:
	// neither reads objects/, and only the claim reads the prefix itself.
	before := len(fake.S3Listings())
	swept(t, s)
	listed := fake.S3Listings()[before:]
	for _, p := range listed {
		if strings.HasPrefix(p, c.root()+"objects/") {
			t.Fatalf("the first claim listed %s: %v", p, listed)
		}
	}
	if !slices.Contains(listed, c.root()) {
		t.Fatalf("the first claim looked below the prefix not at all: %v", listed)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// Another installation's store under pending/ of a prefix not yet
	// claimed: the outer claim finds it.
	loc = location()
	c, _ = ParseArtifactLocation(loc)
	fake.PutObject(c.Bucket+"/"+c.root()+"pending/inner/"+s3OwnerKey, []byte(`{"installation":"fedcba9876543210fedcba9876543210"}`))
	s, err = b.Open(ctx, loc)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.(storage.OwnedLocation).Claim(ctx, storage.Ownership{Installation: testInstallation}); !errors.Is(err, storage.ErrOwnedElsewhere) || !strings.Contains(err.Error(), "pending/inner") {
		t.Fatalf("a store nested under pending/: %v", err)
	}
}

// The sweep clears up only this store's own pending/ID keys, never what
// lies deeper under pending/, however old.
func TestS3ArtifactSweepLeavesWhatIsDeeper(t *testing.T) {
	ctx := context.Background()
	fake, location := artifactFake(t)
	loc := location()
	c, _ := ParseArtifactLocation(loc)
	pending := c.Bucket + "/" + c.root() + "pending/"
	fake.PutObject(pending+"zz1", []byte("a dead writer's"))
	fake.PutObject(pending+"deeper/objects/x", []byte("not this store's"))
	fake.Age(s3Stale + time.Hour)
	s, err := testBackend(s3PartSize, s3MaxCopy).Open(ctx, loc)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	swept(t, s)
	if keys := fake.Keys(pending); len(keys) != 1 || keys[0] != pending+"deeper/objects/x" {
		t.Fatalf("pending keys after the sweep: %v", keys)
	}
}
