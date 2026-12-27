package chatcompletions

import (
	"testing"
)

// TestTailIsCutBetweenCharacters (#1180): a live or stored conversation's
// tail never starts partway through a character, and its Size is the whole's.
func TestTailIsCutBetweenCharacters(t *testing.T) {
	for tail, want := range map[int64]string{0: "aé€z", 3: "z", 4: "€z", 7: "aé€z"} {
		if out := tailed("transcript", TranscriptMediaType, []byte("aé€z"), tail); string(out.Content) != want || out.Size != 7 {
			t.Errorf("tail %d: %q of %d, want %q", tail, out.Content, out.Size, want)
		}
	}
}
