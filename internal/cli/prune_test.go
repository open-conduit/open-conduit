package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
)

// backup prune names a destination and takes --keep (1 or more),
// --keep-within and the trust flags; the keep flags go with prune alone.
func TestBackupPruneCommand(t *testing.T) {
	var got []PruneOptions
	var names []string
	run := func(args ...string) (string, string, int) {
		var out, errOut bytes.Buffer
		e := Env{Getenv: func(string) string { return "" }, Cwd: t.TempDir(), State: &StateOps{PruneDestination: func(_ context.Context, name string, o PruneOptions) (DestinationPrune, error) {
			names, got = append(names, name), append(got, o)
			return DestinationPrune{Destination: name, Kept: []string{"conduit-2"}, Removed: []string{"conduit-1"}, Parts: 3}, nil
		}}}
		code := RunOperator("test", "abc", args, e, &out, &errOut)
		return out.String(), errOut.String(), code
	}
	out, msg, code := run("backup", "prune", "offsite", "--keep", "7", "--keep-within", "72h", "--trust-key", "ed25519:abc", "--accept-unsigned")
	if code != 0 || len(got) != 1 || names[0] != "offsite" || got[0].Keep != 7 || got[0].KeepWithin != 72*time.Hour || len(got[0].TrustKeys) != 1 || !got[0].AcceptUnsigned {
		t.Fatalf("code %d, %q, calls %v %+v", code, msg, names, got)
	}
	if !strings.Contains(out, `"parts_removed": 3`) || !strings.Contains(out, `"removed": [`) {
		t.Fatalf("output %s", out)
	}
	for _, args := range [][]string{
		{"backup", "prune", "offsite"},
		{"backup", "prune", "offsite", "--keep", "0"},
		{"backup", "prune", "offsite", "--keep", "1", "--keep-within", "-1h"},
		{"backup", "list", "offsite", "--keep", "2"},
	} {
		if _, _, code := run(args...); code == 0 {
			t.Errorf("%v ran", args)
		}
	}
	if len(got) != 1 {
		t.Fatalf("a refused command reached the destination: %+v", got)
	}
}
