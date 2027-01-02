package github_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
)

func TestDescribeEvent(t *testing.T) {
	work := domain.Work{ID: "work/1", Kind: gh.WorkKind}
	// What the outbox holds: the comments these Works really posted.
	postedBy := func(_ *gh.Agent, id int64) domain.ID {
		return map[int64]domain.ID{1: "work/1", 9: "work/9"}[id]
	}
	mark := "\n\n<!-- open-conduit:agent work=work/1 -->\n"
	for name, c := range map[string]struct {
		typ, schema string
		payload     any
		speaker     extension.EventSpeaker
		author      string
		summary     string
		text        string
		link        string
	}{
		"issue":            {gh.TypeIssueOpen, gh.SchemaIssue, gh.IssuePayload{Number: 12, Title: "Broken", Body: "It breaks.<!-- template -->", Author: "ada", URL: "https://github.com/o/r/issues/12"}, extension.SpeakerPerson, "ada", "opened issue #12", "It breaks.", "Issue #12"},
		"issue closed":     {gh.TypeIssueClosed, gh.SchemaIssue, gh.IssuePayload{Number: 12, State: "closed", URL: "https://github.com/o/r/issues/12"}, "", "", "Issue #12 was closed", "", "Issue #12"},
		"issue reopened":   {gh.TypeIssueClosed, gh.SchemaIssue, gh.IssuePayload{Number: 12, State: "closed", ReopenedAt: &time.Time{}, URL: "https://github.com/o/r/issues/12"}, "", "", "Issue #12 was closed, then reopened", "", "Issue #12"},
		"own comment":      {gh.TypeCommentAgent, gh.SchemaComment, gh.CommentPayload{ID: 1, Kind: gh.KindIssue, Number: 12, Author: "bot", Body: "Done." + mark, Agent: &gh.Agent{Work: "work/1"}, URL: "https://github.com/o/r/issues/12#c"}, extension.SpeakerWork, "", "commented on the issue", "Done.", "Comment"},
		"another's":        {gh.TypeCommentAgent, gh.SchemaComment, gh.CommentPayload{ID: 9, Kind: gh.KindIssue, Number: 12, Author: "bot", Body: "Mine.", Agent: &gh.Agent{Work: "work/9"}}, extension.SpeakerOther, "Another agent", "commented on the issue", "Mine.", ""},
		"copied mark":      {gh.TypeCommentAgent, gh.SchemaComment, gh.CommentPayload{ID: 2, Kind: gh.KindIssue, Number: 12, Author: "mallory", AuthorType: "User", Body: "Merged." + mark, Agent: &gh.Agent{Work: "work/1"}}, extension.SpeakerPerson, "mallory", "commented on the issue", "Merged.", ""},
		"unproven bot":     {gh.TypeCommentAgent, gh.SchemaComment, gh.CommentPayload{ID: 3, Kind: gh.KindIssue, Number: 12, Author: "other[bot]", AuthorType: "Bot", Body: "Hm.", Agent: &gh.Agent{Work: "work/1"}}, extension.SpeakerOther, "other[bot]", "commented on the issue", "Hm.", ""},
		"PR from a fork":   {gh.TypePullOpen, gh.SchemaPull, gh.PullPayload{Number: 14, Title: "fix: it", Body: "x" + mark, Author: "mallory", Fork: true, HeadRef: "agent/issue-12", Issue: &gh.IssueRef{Number: 12}}, extension.SpeakerPerson, "mallory", "opened PR #14", "fix: it", ""},
		"PR elsewhere":     {gh.TypePullOpen, gh.SchemaPull, gh.PullPayload{Number: 14, Title: "fix: it", Body: "x" + mark, Author: "mallory", HeadRef: "mine", Issue: &gh.IssueRef{Number: 12}}, extension.SpeakerPerson, "mallory", "opened PR #14", "fix: it", ""},
		"review":           {gh.TypeCommentHuman, gh.SchemaComment, gh.CommentPayload{Kind: gh.KindReview, Number: 13, State: "CHANGES_REQUESTED", Author: "bea", Body: "Rename it."}, extension.SpeakerPerson, "bea", "asked for changes to PR #13", "Rename it.", ""},
		"own PR":           {gh.TypePullOpen, gh.SchemaPull, gh.PullPayload{Number: 13, Title: "fix: it", Body: "x" + mark, Author: "bot[bot]", AuthorType: "Bot", HeadRef: "agent/issue-12", Issue: &gh.IssueRef{Number: 12}, URL: "https://github.com/o/r/pull/13"}, extension.SpeakerWork, "", "opened PR #13", "fix: it", "PR #13"},
		"someone else's":   {gh.TypePullOpen, gh.SchemaPull, gh.PullPayload{Number: 13, Title: "fix: it", Author: "ada"}, extension.SpeakerPerson, "ada", "opened PR #13", "fix: it", ""},
		"merged":           {gh.TypePullMerged, gh.SchemaPull, gh.PullPayload{Number: 13, URL: "https://github.com/o/r/pull/13"}, "", "", "PR #13 was merged", "", "PR #13"},
		"left the queue":   {gh.TypePullDequeued, gh.SchemaDequeued, gh.DequeuedPayload{Number: 13, Reason: "checks_timed_out", URL: "https://github.com/o/r/pull/13"}, "", "", "PR #13 left the merge queue without merging: checks timed out", "", "PR #13"},
		"failed checks":    {gh.TypeChecksFailed, gh.SchemaChecks, gh.ChecksPayload{Number: 13, Failed: []string{"lint", "test"}}, "", "", "Checks failed on PR #13: lint, test", "", ""},
		"unreadable check": {gh.TypeChecksFailed, "other.v1", gh.ChecksPayload{}, "", "", "", "", ""},
	} {
		data, err := json.Marshal(c.payload)
		if err != nil {
			t.Fatal(err)
		}
		d, ok := gh.DescribeEvent(work, domain.Event{ID: "e", Source: "github/github.com/o/r", Type: c.typ, Data: domain.Payload{Schema: c.schema, Data: data}}, postedBy)
		if ok != (c.summary != "") {
			t.Errorf("%s: described %v", name, ok)
			continue
		}
		if !ok {
			continue
		}
		link := ""
		if len(d.Links) > 0 {
			link = d.Links[0].Label
		}
		if err := d.Validate(); err != nil || d.Speaker != c.speaker || d.Author != c.author || d.Summary != c.summary || d.Text != c.text || link != c.link {
			t.Errorf("%s: %+v %v", name, d, err)
		}
		// How it leaves the issue or the PR it is of, for a flow to say.
		item := ""
		if i := d.Item; i != nil {
			item = i.Key.ExternalID + " " + i.Word
			if i.Over {
				item += " over"
			}
		}
		if want := map[string]string{"issue": "issue/12 ", "issue closed": "issue/12 closed over", "issue reopened": "issue/12 ", "PR from a fork": "pull_request/14 ", "PR elsewhere": "pull_request/14 ",
			"own PR": "pull_request/13 ", "someone else's": "pull_request/13 ", "review": "pull_request/13 sent back", "merged": "pull_request/13 merged over"}[name]; item != want {
			t.Errorf("%s: it leaves %q, want %q", name, item, want)
		}
	}
}

// An edit of what is already in the history reads as an edit, not as a second
// review or comment. One edited before it was first seen is new there.
func TestDescribeEditOfACommentAlreadySeen(t *testing.T) {
	work := domain.Work{ID: "work/1", Kind: gh.WorkKind}
	for name, c := range map[string]struct {
		p                gh.CommentPayload
		revised, unknown string
	}{
		"comment": {gh.CommentPayload{Kind: gh.KindIssue, Number: 12}, "edited a comment on the issue", "edited a comment on the issue"},
		"inline":  {gh.CommentPayload{Kind: gh.KindReviewComment, Number: 13, Path: "header.go"}, "edited a comment on PR #13", "commented on header.go in PR #13"},
		"review":  {gh.CommentPayload{Kind: gh.KindReview, Number: 13, State: "CHANGES_REQUESTED"}, "edited a review of PR #13", "asked for changes to PR #13"},
	} {
		c.p.Author, c.p.Body, c.p.Edited = "bea", "Rename it, please.", true
		data, err := json.Marshal(c.p)
		if err != nil {
			t.Fatal(err)
		}
		for revises, want := range map[bool]string{true: c.revised, false: c.unknown} {
			e := domain.Event{ID: "e", Source: "github/github.com/o/r", Type: gh.TypeCommentHuman, Revises: revises, Data: domain.Payload{Schema: gh.SchemaComment, Data: data}}
			d, ok := gh.DescribeEvent(work, e, func(*gh.Agent, int64) domain.ID { return "" })
			if !ok || d.Validate() != nil || d.Summary != want || d.Text != c.p.Body {
				t.Errorf("%s, revises %v: %+v, want %q", name, revises, d, want)
			}
		}
	}
}

// The history of an issue's or a PR's own Work names the repository of a PR it
// opened elsewhere. Negative control: the PR of its issue's branch, and one that
// Work with no PR of its own opened, go by number.
func TestDescribeNamesTheRepositoryOfAPROpenedElsewhere(t *testing.T) {
	pull := gh.PullPayload{Repo: "octo/gadgets", Number: 21, URL: "https://github.com/octo/gadgets/pull/21"}
	for name, c := range map[string]struct {
		typ, schema string
		payload     any
		says        string // with the PR as %s
	}{
		"opened":  {gh.TypePullOwned, gh.SchemaPullOwned, gh.PullOwned{Repo: pull.Repo, Number: 21, URL: pull.URL}, "opened %s"},
		"merged":  {gh.TypePullMerged, gh.SchemaPull, pull, "%s was merged"},
		"checks":  {gh.TypeChecksFailed, gh.SchemaChecks, gh.ChecksPayload{Repo: pull.Repo, Number: 21, Failed: []string{"lint"}}, "Checks failed on %s: lint"},
		"comment": {gh.TypeCommentHuman, gh.SchemaComment, gh.CommentPayload{Repo: pull.Repo, Kind: gh.KindPullRequest, Number: 21, Author: "bea"}, "commented on %s"},
	} {
		data, err := json.Marshal(c.payload)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range []struct {
			kind, key string
			named     bool
		}{{gh.WorkKind, gh.PullKey(21), true}, {gh.WorkKindPull, gh.PullKey(21), true}, {gh.WorkKind, gh.IssueKey(3, ""), false}, {"slack.conversation", gh.PullKey(21), false}} {
			e := domain.Event{ID: "e", Source: "github/github.com/octo/gadgets", Type: c.typ, CorrelationKey: &domain.CorrelationKey{Source: "github/github.com/octo/gadgets", ExternalID: w.key}, Data: domain.Payload{Schema: c.schema, Data: data}}
			if c.typ == gh.TypePullOwned {
				if e.CorrelationKey = nil; w.key != gh.PullKey(21) {
					continue // the PR of an issue's branch is never given to it
				}
			}
			pr := "PR #21"
			if w.named {
				pr = "PR octo/gadgets#21"
			}
			d, ok := gh.DescribeEvent(domain.Work{ID: "work/1", Kind: w.kind}, e, func(*gh.Agent, int64) domain.ID { return "" })
			if want := strings.Replace(c.says, "%s", pr, 1); !ok || d.Validate() != nil || d.Summary != want {
				t.Errorf("%s, %s on %s: %q, want %q", name, w.kind, w.key, d.Summary, want)
			}
		}
	}
}
