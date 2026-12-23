package claudecode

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
	if got := string(tailBytes([]byte("aé€z"), 3)); got != "z" {
		t.Errorf("tailed activity %q, want the last whole characters", got)
	}
	path := filepath.Join(t.TempDir(), "out.jsonl")
	if err := os.WriteFile(path, []byte("aé€z"), 0o600); err != nil {
		t.Fatal(err)
	}
	if size, got, err := readTail(path, 3); err != nil || string(got) != "z" || size != 7 {
		t.Errorf("tailed file %q of %d, %v", got, size, err)
	}
	if size, got, err := readTail(path, 4); err != nil || string(got) != "€z" || size != 7 {
		t.Errorf("tailed file %q of %d, %v", got, size, err)
	}
}
