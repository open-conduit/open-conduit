package modelprovider

import (
	"regexp"
	"slices"

	"github.com/open-conduit/open-conduit/domain"
)

// laterWork is what the issue extensions put after an item's own key for the
// Work a reopening or a later claim by hand starts on it
// (issue/ENG-1/generation/reopen-1767, issue/ENG-1/claim/2).
var laterWork = regexp.MustCompile(`(?:/generation/[^/]+)?(?:/claim/[0-9]+)?$`)

// ByItem is w with its subject (domain.SubjectKey) keyed by the item alone,
// for a branch template's {key}. All Work on an item so shares one branch,
// where the next finds what the last one left. Git couldn't give each its own
// from such keys either: with a branch agent/issue/ENG-1 there can be no
// agent/issue/ENG-1/claim/2.
func ByItem(w domain.Work) domain.Work {
	w.CorrelationKeys = slices.Clone(w.CorrelationKeys)
	for i, k := range w.CorrelationKeys {
		if k.Source != domain.LineageSource {
			w.CorrelationKeys[i].ExternalID = laterWork.ReplaceAllString(k.ExternalID, "")
			break
		}
	}
	return w
}
