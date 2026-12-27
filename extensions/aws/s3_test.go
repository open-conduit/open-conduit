package aws

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/aws/awstest"
	"github.com/open-conduit/open-conduit/protocol"
)

func s3Harness(t *testing.T) (*s3Store, extension.BackupTarget, *awstest.Server) {
	t.Helper()
	at := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	fake := awstest.New(FixtureRegion)
	fake.Now = func() time.Time { return at }
	t.Cleanup(fake.Close)
	fake.AddKey(FixtureKeyID, FixtureSecret, FixtureAccount, "arn:aws:iam::"+FixtureAccount+":user/open-conduit")
	store := &s3Store{o: Options{Now: fake.Now, Backoff: func(int) time.Duration { return 0 }}, keys: func(context.Context) (Keys, error) {
		return Keys{AccessKeyID: FixtureKeyID, SecretAccessKey: FixtureSecret}, nil
	}}
	raw, _ := json.Marshal(S3Config{Bucket: "backups", Region: FixtureRegion, Prefix: "oc/prod", Endpoint: fake.URL})
	return store, extension.BackupTarget{Name: "offsite", Config: domain.Payload{Schema: extension.BackupDestinationConfigSchema, Data: raw}}, fake
}

func readAll(t *testing.T, s *s3Store, target extension.BackupTarget, bundle, path string) []byte {
	t.Helper()
	var out []byte
	for {
		chunk, eof, err := s.Read(context.Background(), target, bundle, path, int64(len(out)), 256<<10)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, chunk...)
		if eof {
			return out
		}
		if len(chunk) == 0 {
			t.Fatal("no progress before the end")
		}
	}
}

func TestS3PutListReadRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, target, fake := s3Harness(t)
	large := make([]byte, 2*s3PartSize+1234)
	if _, err := rand.Read(large); err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{"conduit.db": large, "artifacts/ab/cd": []byte("artifact"), "artifacts/empty": {}, extension.BackupManifest: []byte("{}")}
	// A bundle without its manifest is incomplete, so it isn't listed.
	if err := s.Put(ctx, target, "partial", extension.BackupFile{Path: "conduit.db", Size: 3}, strings.NewReader("abc")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"conduit.db", "artifacts/ab/cd", "artifacts/empty", extension.BackupManifest} {
		if err := s.Put(ctx, target, "conduit-1", extension.BackupFile{Path: p, Size: int64(len(files[p]))}, bytes.NewReader(files[p])); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
	}
	if fake.OpenUploads() != 0 {
		t.Fatalf("%d multipart uploads left open", fake.OpenUploads())
	}
	fake.S3PageSize = 2 // every listing has to follow its continuation
	names, err := s.List(ctx, target)
	if err != nil || len(names) != 1 || names[0] != "conduit-1" {
		t.Fatalf("list = %v, %v", names, err)
	}
	stored, err := s.Files(ctx, target, "conduit-1")
	if err != nil || len(stored) != len(files) {
		t.Fatalf("files = %+v, %v", stored, err)
	}
	for _, f := range stored {
		if int64(len(files[f.Path])) != f.Size {
			t.Errorf("%s: size %d", f.Path, f.Size)
		}
		if got := readAll(t, s, target, "conduit-1", f.Path); !bytes.Equal(got, files[f.Path]) {
			t.Errorf("%s: read %d bytes, want %d", f.Path, len(got), len(files[f.Path]))
		}
	}
}

// A multipart upload that fails is aborted, so nothing of it shows.
func TestS3FailedMultipartLeavesNothing(t *testing.T) {
	ctx := context.Background()
	s, target, fake := s3Harness(t)
	fake.FailS3 = func(key string) bool { return strings.HasSuffix(key, "conduit.db") }
	large := make([]byte, s3PartSize+1)
	if err := s.Put(ctx, target, "b", extension.BackupFile{Path: "conduit.db", Size: int64(len(large))}, bytes.NewReader(large)); err == nil {
		t.Fatal("the upload succeeded")
	}
	if fake.OpenUploads() != 0 {
		t.Fatal("the failed upload was not aborted")
	}
	if _, ok := fake.Object("backups/oc/prod/b/conduit.db"); ok {
		t.Fatal("a failed upload is visible")
	}
}

func TestS3RefusesUnsafeNames(t *testing.T) {
	ctx := context.Background()
	s, target, _ := s3Harness(t)
	for _, c := range [][2]string{{"..", "conduit.db"}, {"b", "../other"}, {"b", "/abs"}, {"b/c", "x"}} {
		if err := s.Put(ctx, target, c[0], extension.BackupFile{Path: c[1]}, strings.NewReader("")); err == nil {
			t.Errorf("%v was accepted", c)
		}
	}
}

func TestS3Config(t *testing.T) {
	for body, ok := range map[string]bool{
		`{"bucket":"my-backups","region":"eu-west-2"}`:                        true,
		`{"bucket":"my-backups","region":"eu-west-2","prefix":"oc/prod/"}`:    true,
		`{"bucket":"my.backups","region":"eu-west-2"}`:                        false,
		`{"bucket":"my.backups","region":"r","endpoint":"http://minio:9000"}`: true,
		`{"bucket":"my-backups"}`:                                             false,
		`{"bucket":"my-backups","region":"r","prefix":"../x"}`:                false,
		`{"bucket":"my-backups","region":"r","endpoint":"http://u:p@host"}`:   false,
		`{"bucket":"my-backups","region":"r","secret":"x"}`:                   false,
	} {
		if _, err := ParseS3Config([]byte(body)); (err == nil) != ok {
			t.Errorf("%s: err = %v", body, err)
		}
	}
}

// A destination's refusal names the field within its config object, whose own
// pointer the host puts before the path, so the path must not name the object
// again.
func TestS3ConfigRefusalIsAtTheField(t *testing.T) {
	err := Build(Options{}).Validate(context.Background(), protocol.ValidateParams{Kind: protocol.ValidateBackupDestination, Type: S3Destination, Config: json.RawMessage(`{"bucket":"my-backups"}`)})
	if ds := extension.ConfigDiagnostics(err); len(ds) != 1 || ds[0].Path != "/region" || ds[0].Code != "invalid_region" {
		t.Fatalf("%+v (%v)", ds, err)
	}
}

// The S3 destination passes the shared backup destination cases against
// the fake, each target a prefix of its own in one bucket.
func TestS3BackupConformance(t *testing.T) {
	conformance.RunBackup(t, func(t testing.TB) conformance.BackupHarness {
		s, target, fake := s3Harness(t.(*testing.T))
		n := 0
		return conformance.BackupHarness{Destination: s, Target: func(testing.TB) extension.BackupTarget {
			n++
			raw, _ := json.Marshal(S3Config{Bucket: "backups", Region: FixtureRegion, Prefix: fmt.Sprintf("oc/target-%d", n), Endpoint: fake.URL})
			return extension.BackupTarget{Name: target.Name, Config: domain.Payload{Schema: extension.BackupDestinationConfigSchema, Data: raw}}
		}}
	})
}

// Every put is a conditional write, so a bucket that requires one
// (s3:if-none-match) takes bundles, a retried put of a file already there
// succeeds, and a different file never replaces what is stored.
func TestS3PutsAreWriteOnce(t *testing.T) {
	ctx := context.Background()
	s, target, fake := s3Harness(t)
	fake.RequireConditionalWrites = true
	large := make([]byte, s3PartSize+1)
	if _, err := rand.Read(large); err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{"conduit.db": large, "artifacts/ab": []byte("artifact")}
	for range 2 {
		for p, body := range files {
			if err := s.Put(ctx, target, "b", extension.BackupFile{Path: p, Size: int64(len(body))}, bytes.NewReader(body)); err != nil {
				t.Fatalf("%s: %v", p, err)
			}
		}
	}
	for p, other := range map[string][]byte{"conduit.db": large[:s3PartSize+1-7], "artifacts/ab": []byte("changed!!")} {
		if err := s.Put(ctx, target, "b", extension.BackupFile{Path: p, Size: int64(len(other))}, bytes.NewReader(other)); err == nil {
			t.Errorf("%s: a different file replaced the stored one", p)
		}
		if got, _ := fake.Object("backups/oc/prod/b/" + p); !bytes.Equal(got, files[p]) {
			t.Errorf("%s: the stored object changed", p)
		}
	}
	if fake.OpenUploads() != 0 {
		t.Fatalf("%d multipart uploads left open", fake.OpenUploads())
	}
}
