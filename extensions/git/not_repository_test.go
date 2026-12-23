package git

import "testing"

// Git exits 128 for every fatal error, so its wording decides, whichever
// version of git is installed where the tests run.
func TestNotRepositoryReadsEveryGitsWording(t *testing.T) {
	for msg, want := range map[string]bool{
		"fatal: not a git repository (or any of the parent directories): .git":  true,
		"fatal: not a git repository: /repo/.git/worktrees/w":                   true, // a lost worktree record before git 2.56
		"fatal: gitfile does not point to a valid repository: /state/w/.git":    true, // and since
		"fatal: invalid gitfile format: /state/w/.git":                          true,
		"fatal: no path in gitfile: /state/w/.git":                              true,
		"fatal: this operation must be run in a work tree":                      true,
		"fatal: cannot change to '/state/w': No such file or directory":         true,
		"fatal: cannot change to '/state/w': Permission denied":                 false,
		"fatal: unable to access '/state/w/.git/config': Too many open files":   false,
		"fatal: detected dubious ownership in repository at '/state/w'":         false,
		"fatal: Out of memory, malloc failed (tried to allocate 1048576 bytes)": false,
	} {
		if got := notRepository(&gitError{msg: "git rev-parse: " + msg, code: 128}); got != want {
			t.Errorf("%q: %v, want %v", msg, got, want)
		}
		if notRepository(&gitError{msg: "git rev-parse: " + msg, code: -1}) {
			t.Errorf("%q: a git that didn't finish gave an answer", msg)
		}
	}
}
