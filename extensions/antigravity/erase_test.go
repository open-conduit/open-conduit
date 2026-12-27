package antigravity_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
)

// Erasing ended Work removes the conversations the CLI kept, in
// each home it ran with, though what a turn resumes from went when the Work
// ended. Another Work's session stays.
func TestEraseWork(t *testing.T) {
	f := newFixture(t)
	records := &conformance.Records{Works: map[domain.ID]domain.Work{}}
	f.store = records
	homes := []string{filepath.Join(f.fake, "home-a"), filepath.Join(f.fake, "home-b")}
	e := f.executor()
	for i, home := range homes {
		run(t, e, request("work-n", "exec-n-"+string(rune('1'+i)), f.config(nil, map[string]string{"HOME": home})))
	}
	sessions := func() (out []string) {
		for _, home := range homes {
			files, err := filepath.Glob(filepath.Join(home, ".gemini", "antigravity-cli", "conversations", "*.db*"))
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, files...)
		}
		return out
	}
	mine := sessions()
	if len(mine) == 0 {
		t.Fatal("the turns kept no conversation")
	}
	theirs := filepath.Join(filepath.Dir(mine[0]), "another-conversation.db")
	if err := os.WriteFile(theirs, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	records.Works["work-n"] = domain.Work{ID: "work-n", ScopeID: "scope", State: domain.WorkCompleted}
	if err := e.Maintain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(sessions()) != len(mine)+1 {
		t.Fatal("the housekeeping removed a session, so this shows nothing")
	}
	for range 2 {
		if err := e.EraseWork(context.Background(), "work-n"); err != nil {
			t.Fatal(err)
		}
	}
	if left := sessions(); len(left) != 1 || left[0] != theirs {
		t.Fatalf("sessions left: %s", strings.Join(left, " "))
	}
	if dirs, _ := os.ReadDir(filepath.Join(f.state, "work")); len(dirs) != 0 {
		t.Fatalf("the Work's directory is still there: %v", dirs)
	}
}
