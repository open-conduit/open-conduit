package github

import (
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
)

// The GitHub toolsets: what an agent binding is granted for each role it
// plays, by name ("@github.author"), so a release that gives a role a new
// operation gives it to every install granting the toolset. Add an
// operation with the next Since; never remove one.
const (
	// ToolsetAuthor works an issue: reads it, comments, opens and edits
	// its PRs, answers their reviews and waits on them.
	ToolsetAuthor = Type + ".author"
	// ToolsetPulls opens PRs for Work that is tracked somewhere else (a
	// Linear or Jira issue) and sees them through: the author's PR
	// operations, and nothing on GitHub's issues.
	ToolsetPulls = Type + ".pulls"
	// ToolsetReviewer reviews PRs: reads them, their changes and their checks, comments,
	// replies in and resolves threads, and submits reviews.
	ToolsetReviewer = Type + ".reviewer"
	// ToolsetWorkspace is what a binding with a git workspace needs: git
	// asks for its push credential through the helper.
	ToolsetWorkspace = Type + ".workspace"
	// ToolsetHold is the github-hold binding's: it reads and settles holds.
	ToolsetHold = Type + ".holds"
)

func since(v int, names ...string) []extension.ToolsetOperation {
	out := make([]extension.ToolsetOperation, len(names))
	for i, n := range names {
		out[i] = extension.ToolsetOperation{Name: n, Since: v}
	}
	return out
}

// repositoryOperations read a repository without a checkout, as
// github.file.view does.
var repositoryOperations = []string{OpFileList, OpFileSearch, OpCommitList, OpCommitView, OpCommitCompare, OpBranchList}

// Toolsets are the GitHub extension's published toolsets. The author
// toolset's versions follow the operations' releases: github.pr.review
// joined in 2, github.pr.resolve in 3, github.pr.edit in 4 and
// github.checks.log in 5, github.issue.release in 6, and github.pr.diff and
// github.file.view in 7, and the other reads of a repository without a
// checkout in 8, github.checks.rerun in 9, and github.comment.edit in 10. In
// the pulls toolset, github.checks.rerun joined in 2 and github.comment.edit
// in 3. In the reviewer's, github.checks.log joined in 2, github.pr.diff and
// github.file.view in 3, those reads in 4, and github.comment.edit in 5.
// github.issue.close is in none: an operator grants it by name to the
// bindings that may close their issue.
func Toolsets() []extension.Toolset {
	author := since(1, extension.ReadContext, extension.Wait, extension.DeclareOutcome,
		"github.context", "github.issue.view", "github.issue.comment", "github.issue.list", "github.issue.create",
		"github.pr.list", "github.pr.view", "github.pr.create", "github.pr.comment", "github.pr.reply", "github.checks",
		"github.attachment.upload", "github.attachment.get", "github.wait")
	author = append(author, since(2, "github.pr.review")...)
	author = append(author, since(3, "github.pr.resolve")...)
	author = append(author, since(4, "github.pr.edit")...)
	author = append(author, since(5, OpChecksLog)...)
	author = append(author, since(6, OpIssueRelease)...)
	author = append(author, since(7, OpPRDiff, OpFileView)...)
	author = append(author, since(8, repositoryOperations...)...)
	author = append(author, since(9, OpChecksRerun)...)
	author = append(author, since(10, OpCommentEdit)...)
	pulls := since(1, extension.ReadContext, extension.Wait, extension.DeclareOutcome,
		OpContext, OpPRList, OpPRView, OpPRDiff, OpPRCreate, OpPREdit, OpPRComment, OpPRReply, OpPRResolve, OpChecks, OpChecksLog)
	pulls = append(pulls, since(2, OpChecksRerun)...)
	pulls = append(pulls, since(3, OpCommentEdit)...)
	reviewer := since(1, extension.ReadContext, extension.Wait, extension.DeclareOutcome,
		"github.context", "github.issue.view", "github.pr.list", "github.pr.view", "github.pr.comment", "github.pr.reply",
		"github.pr.resolve", "github.pr.review", "github.checks", "github.attachment.upload", "github.attachment.get", "github.wait")
	reviewer = append(reviewer, since(2, OpChecksLog)...)
	reviewer = append(reviewer, since(3, OpPRDiff, OpFileView)...)
	reviewer = append(reviewer, since(4, repositoryOperations...)...)
	reviewer = append(reviewer, since(5, OpCommentEdit)...)
	return []extension.Toolset{
		{Name: ToolsetAuthor, Summary: "Work a GitHub issue: read it, comment, open and edit its PRs, answer their reviews and wait on them.", Operations: author},
		{Name: ToolsetPulls, Summary: "Open PRs for Work tracked outside GitHub: open and edit them, answer their reviews, read their checks and run failed ones again.", Operations: pulls},
		{Name: ToolsetReviewer, Summary: "Review GitHub PRs: read them, their changes and their checks, comment, reply in and resolve threads, and submit reviews.",
			Operations: reviewer},
		{Name: ToolsetWorkspace, Summary: "Push from a git workspace: git signs in through Open Conduit with a short-lived token it never sees.", Operations: since(1, OpGitCredential)},
		{Name: ToolsetHold, Summary: "Run held issues: read and settle holds.", Operations: since(1, extension.Emit, "github.hold.status", "github.hold")},
	}
}

// Toolsets are the extension's published toolsets (inproc.Toolsetter).
func (*Extension) Toolsets() []extension.Toolset { return Toolsets() }

var _ inproc.Toolsetter = (*Extension)(nil)
