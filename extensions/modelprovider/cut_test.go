package modelprovider

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// TestActivityIsCutBetweenCharacters (#1180): clipped text and a live tail
// never hold part of a character, and a tail's Size is still the whole's.
func TestActivityIsCutBetweenCharacters(t *testing.T) {
	line := `{"type":"assistant","message":{"content":[{"type":"text","text":"` + strings.Repeat("x", activityText-1) + `éé"}]}}`
	if got := RenderActivity(line); !utf8.ValidString(got) || !strings.Contains(got, "x …") {
		t.Errorf("activity ends %q", got[len(got)-12:])
	}
	if out := Tailed("activity", ActivityMediaType, []byte("aé€z"), 3); string(out.Content) != "z" || out.Size != 7 {
		t.Errorf("tailed activity %q of %d, want the last whole characters", out.Content, out.Size)
	}
	path := filepath.Join(t.TempDir(), "out.jsonl")
	if err := os.WriteFile(path, []byte("aé€z"), 0o600); err != nil {
		t.Fatal(err)
	}
	for tail, want := range map[int64]string{3: "z", 4: "€z", 0: "aé€z"} {
		if out, err := TailedFile("transcript", "text/plain", path, tail); err != nil || string(out.Content) != want || out.Size != 7 {
			t.Errorf("tailed file %q of %d, %v", out.Content, out.Size, err)
		}
	}
	if out, err := TailedFile("stderr", "text/plain", path+"-none", 3); err != nil || out.Size != 0 || len(out.Content) != 0 {
		t.Errorf("a missing file: %+v, %v", out, err)
	}
}
