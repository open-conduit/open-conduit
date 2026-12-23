package github

import "testing"

// A PR body gets `Closes #N` (or `Refs #N` when the PR shouldn't close the
// issue) unless it already names the issue with a keyword of its own.
func TestLinkBody(t *testing.T) {
	own := Settings{Repo: "acme/web", TrackerRepo: "acme/web"}
	shared := Settings{Repo: "acme/web", TrackerRepo: "acme/tracker", SharedTracker: true}
	for name, c := range map[string]struct {
		s          Settings
		body, want string
		keep       bool
	}{
		"plain":                 {own, "Steadies the header.", "Closes #7\n\nSteadies the header.", false},
		"refs":                  {own, "Step one.\n\nRefs #7", "Step one.\n\nRefs #7", false},
		"closes":                {own, "Fixes #7 at last.", "Fixes #7 at last.", false},
		"own repo by name":      {own, "Refs acme/web#7", "Refs acme/web#7", false},
		"another issue":         {own, "Refs #8", "Closes #7\n\nRefs #8", false},
		"another repo":          {own, "Refs other/web#7", "Closes #7\n\nRefs other/web#7", false},
		"a mention, no keyword": {own, "Like #7.", "Closes #7\n\nLike #7.", false},
		"shared tracker":        {shared, "Refs acme/tracker#7", "Refs acme/tracker#7", false},
		"shared, bare number":   {shared, "Refs #7", "Closes acme/tracker#7\n\nRefs #7", false},
		"keep open":             {own, "Step one.", "Refs #7\n\nStep one.", true},
		"keep open, shared":     {shared, "Step one.", "Refs acme/tracker#7\n\nStep one.", true},
		"keep open, named":      {own, "Fixes #7 at last.", "Fixes #7 at last.", true},
	} {
		if got := linkBody(c.s, 7, c.body, !c.keep); got != c.want {
			t.Errorf("%s: %q", name, got)
		}
	}
}

// An edited body keeps the PR closing its issue, or not, as it did before,
// unless closes_issue says otherwise.
func TestEditLink(t *testing.T) {
	own := Settings{Repo: "acme/web", TrackerRepo: "acme/web"}
	shared := Settings{Repo: "acme/web", TrackerRepo: "acme/tracker", SharedTracker: true}
	yes, no := true, false
	for name, c := range map[string]struct {
		s               Settings
		was, body, want string
		closes          *bool
	}{
		"kept closing":            {own, "Closes #7\n\nOld.", "New.", "Closes #7\n\nNew.", nil},
		"kept closing over refs":  {own, "Closes #7\n\nOld.", "Refs #7\n\nNew.", "Closes #7\n\nNew.", nil},
		"closing after a refs":    {own, "Refs #7\n\nFixes #7.", "New.", "Closes #7\n\nNew.", nil},
		"kept open":               {own, "Refs #7\n\nOld.", "New.", "Refs #7\n\nNew.", nil},
		"kept open over closes":   {own, "Refs #7\n\nOld.", "Closes #7\n\nNew.", "Refs #7\n\nNew.", nil},
		"unlinked stays unlinked": {own, "Old.", "New.", "New.", nil},
		"off":                     {own, "Closes #7\n\nOld.", "Closes #7\n\nOld.", "Refs #7\n\nOld.", &no},
		"off, CRLF":               {own, "Closes #7\r\n\r\nOld.", "Closes #7\r\n\r\nOld.", "Refs #7\n\nOld.", &no},
		"off, in a sentence":      {own, "Closes #7", "This fixes #7 at last.", "This Refs #7 at last.", &no},
		"off, colon and link":     {own, "Closes #7", "Closes: #7\n\nFixes https://github.com/acme/web/issues/7\n\nNew.", "Refs #7\n\nNew.", &no},
		"off, others untouched":   {own, "Closes #7", "Closes #8, closes #70, closes other/web#7", "Refs #7\n\nCloses #8, closes #70, closes other/web#7", &no},
		"off, shared":             {shared, "Closes acme/tracker#7", "Closes acme/tracker#7\n\nCloses #7", "Refs acme/tracker#7\n\nCloses #7", &no},
		"on":                      {own, "Refs #7\n\nOld.", "Refs #7\n\nOld.", "Closes #7\n\nOld.", &yes},
		"on, already":             {own, "Fixes #7.", "Fixes #7.", "Fixes #7.", &yes},
		"on, unlinked":            {own, "Old.", "Old.", "Closes #7\n\nOld.", &yes},
	} {
		got := editLink(c.s, 7, c.was, c.body, c.closes)
		if got != c.want {
			t.Errorf("%s: %q", name, got)
		}
		if again := editLink(c.s, 7, got, got, c.closes); again != got {
			t.Errorf("%s, applied again: %q", name, again)
		}
	}
}
