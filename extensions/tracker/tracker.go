// Package tracker is the shared kit of the first-party issue-tracker
// extensions (06-01): Linear and Jira. Each tracker supplies a small Service
// (its API client and webhook format); the kit supplies everything that is
// the same for every tracker and runs on public contracts only:
//
//   - an ingress pair (push and reconcile) normalizing issues and comments into
//     canonical observations, with reopen generations;
//   - a deterministic route handler holding the opt-in/skip claim policy, an
//     optional attribute match for multi-scope routing, and input selection;
//   - a projector converging claim/status labels and workflow transitions from
//     durable Work state, and publishing marked comments exactly once;
//   - the agent-facing tool operations (context, issue view/comment/list/create).
//
// Labels and workflow statuses are projections: the runtime never reads them
// as state. Tracker-specific markers (Linear's visible mark line, Jira's comment
// entity property) and transitions stay behind the Service boundary.
package tracker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"
)

// Issue is one tracker issue as the Service reads it.
type Issue struct {
	// Key is the tracker's issue key ("ENG-12", "PROJ-7"), and ID the
	// service's own, when it has one besides.
	Key, ID string
	Title   string
	Body    string
	URL     string
	Author  string
	// AuthorID is the author's account, and AuthorKind what they are to the
	// team, in the service's own words (AuthorKinds.Outside): "" for the
	// team's own people, and when the service doesn't say.
	AuthorID, AuthorKind string
	// PersonID is AuthorID when a person is the author: "" for an application,
	// an automation and the account the connection says is its agents'.
	PersonID string
	Labels   []string
	Open     bool
	// Waiting marks an open issue outside the states the entry claims from
	// (Linear's backlog/triage): observed, so closes and comments still reach
	// an owner, but never claimed on its own.
	Waiting bool
	// LeftOut is the entry's setting that doesn't select the issue
	// (Service.LeftOut), set on a pushed one that no live Work has.
	LeftOut string
	// Status is the workflow state's name ("In Progress").
	Status    string
	CreatedAt time.Time
	UpdatedAt time.Time
	// Attrs are the properties routes can match on (team, project, priority,
	// assignee, components, custom fields), lowercased names.
	Attrs map[string][]string
}

// Agent marks a comment written by an execution or the projector. Work and
// Intent come from Open Conduit's mark; both are empty for a comment known
// to be an agent's only by its author (a connection's agent account).
type Agent struct {
	Work   string `json:"work,omitempty"`
	Intent string `json:"intent,omitempty"`
}

// Comment is one comment on an issue.
type Comment struct {
	ID     string
	Body   string
	URL    string
	Author string
	// AuthorID and AuthorKind are as on Issue.
	AuthorID, AuthorKind string
	Bot                  bool
	// Agent is set when the comment carries an agent mark (or was written by
	// the connection's configured agent account).
	Agent     *Agent
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Mark is what the Service writes into a comment so it is recognized as an
// agent's (and, with Intent, so an ambiguous post can be found again).
type Mark struct {
	Work, Intent string
}

// Posted is a published comment.
type Posted struct {
	ID, URL string
}

// NewIssue is an issue to open.
type NewIssue struct {
	Title, Body string
	Labels      []string
}

// IssuePage is one page of a listing in a stable order.
type IssuePage struct {
	Issues []Issue
	// Next continues the listing; "" means the listing is complete.
	Next string
}

// Hook is a verified webhook delivery: what it is about, so Push can read
// the current state back exactly as reconcile would.
type Hook struct {
	// ID is the delivery's stable identity (the service's delivery header,
	// else a digest of the body).
	ID string `json:"id"`
	// Event names the delivery ("Issue:update", "comment_created").
	Event string `json:"event"`
	// Issues are issue keys whose state the delivery reports.
	Issues []string `json:"issues,omitempty"`
	// Comments are comments the delivery reports.
	Comments []CommentRef `json:"comments,omitempty"`
}

// CommentRef names a comment; Issue may be empty when the delivery does not
// say (Linear's comment deliveries carry only the comment's id).
type CommentRef struct {
	Issue string `json:"issue,omitempty"`
	ID    string `json:"id"`
}

// History is what identifies an issue over time.
type History struct {
	// Reopens is every time the issue left a closed status, oldest first.
	Reopens []Reopen
	// PreviousKeys are the keys the issue had before it was moved to
	// another team or project. The service still finds it by each of them.
	PreviousKeys []string
}

// Reopen is one time an issue left a closed status, and the status it went to.
type Reopen struct {
	At     time.Time
	Status string
}

// Service is one tracker account bound to one entry's issues. It performs
// no coordination: identity, generations, projections and intents belong to
// the kit. Implementations must never put credentials into errors.
type Service interface {
	// Verify proves the credential works and says who it is ("signed in as …").
	Verify(ctx context.Context) (string, error)
	// Account is the ID (Issue.AuthorID) of the account the connection signs
	// in as, "" when the service won't say.
	Account(ctx context.Context) (string, error)
	// ListIssues returns one page of the entry's issues in a stable order
	// (creation order): every open issue and every issue closed or updated
	// since closedSince.
	ListIssues(ctx context.Context, closedSince time.Time, cursor string) (IssuePage, error)
	// Issue reads one issue, by its key or one it had before it moved; the
	// answer has its current key. ErrNotFound when it is gone.
	Issue(ctx context.Context, key string) (Issue, error)
	// LeftOut names the entry's own setting that keeps the open issue i out
	// of ListIssues (Jira's jql), "" when it is listed. A pushed issue is read
	// by its key alone, so this is what holds its claim to the same rule.
	LeftOut(ctx context.Context, i Issue) (string, error)
	// Comments lists every comment on an issue, oldest first.
	Comments(ctx context.Context, key string) ([]Comment, error)
	// ReadComment reads one comment and the key of the issue it is on.
	ReadComment(ctx context.Context, ref CommentRef) (string, Comment, error)
	// History reads the whole of what an issue's history says about its
	// identity. An unfinished read is an error, never a short success.
	History(ctx context.Context, key string) (History, error)
	// EditLabels adds and removes labels in one go.
	EditLabels(ctx context.Context, key string, add, remove []string) error
	// Transition moves the issue to the named workflow status (a status or
	// transition name configured by the operator). Already there is a no-op,
	// or ErrThere when only the service could tell.
	// Just before it makes the move it calls record with the status the issue
	// will then have, and an error from record stops it.
	Transition(ctx context.Context, key, status string, record func(status string) error) error
	// PostComment posts a comment carrying the mark.
	PostComment(ctx context.Context, key, body string, m Mark) (Posted, error)
	// CreateIssue opens an issue with its labels already on.
	CreateIssue(ctx context.Context, n NewIssue) (Issue, error)
	// Owns reports whether an issue key belongs to the entry.
	Owns(key string) bool
	// IssueURL is the issue's page.
	IssueURL(key string) string
	// RefFor is its Kind's.
	RefFor(key string) string
	// SignatureHeader is the header the service signs a webhook request in.
	// A request without it is refused before the entry's secret is looked
	// up.
	SignatureHeader() string
	// ParseHook authenticates a raw webhook request and says what it is
	// about. ErrSignature for a bad or missing signature.
	ParseHook(h http.Header, body []byte, secret string, now time.Time) (Hook, error)
	// EnsureWebhook points the service's hook at url, creating it if need
	// be, and returns its id.
	EnsureWebhook(ctx context.Context, url, secret, existing string) (string, error)
}

// Errors the kit and Services share.
var (
	// ErrCredential means a credential could not be resolved or was refused.
	ErrCredential = errors.New("tracker credential unavailable")
	// ErrCredentialRefused is the ErrCredential of a credential the service
	// turned down.
	ErrCredentialRefused = fmt.Errorf("%w: the service refused it", ErrCredential)
	// ErrUnreachable means no answer came from the service.
	ErrUnreachable = errors.New("tracker service unreachable")
	// ErrNotFound means the item is gone (or the connection cannot see it).
	ErrNotFound = errors.New("tracker item not found")
	// ErrNoStatus means an issue can't be moved to the status asked for: its
	// workflow has none of that name, or no way there from where it is.
	ErrNoStatus = errors.New("tracker has no way to move the issue to that status")
	// ErrThere means a move wasn't made because the issue is already where it
	// leads, which the name asked for doesn't show (a transition's name).
	ErrThere = errors.New("tracker issue is already where that move leads")
	// ErrSignature means a webhook delivery failed verification; its body is
	// never parsed or retained.
	ErrSignature = errors.New("tracker delivery signature rejected")
	// ErrIntentConflict means a stable intent ID was reused for different content.
	ErrIntentConflict = errors.New("tracker intent reused with different content")
)

// StatusError is a service answer with an unexpected HTTP status. It never
// carries the response body, only what the service says is wrong.
type StatusError struct {
	Status int
	// Message is the service's own account of the refusal (Reason), "" when
	// it gave none.
	Message string
}

func (e *StatusError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("tracker service answered %d", e.Status)
	}
	return fmt.Sprintf("tracker service answered %d: %s", e.Status, e.Message)
}

// AnswerError is an answer that came but can't be used. Reason says why in the
// kit's or Service's own fixed words, never the answer's.
type AnswerError struct{ Reason string }

func (e *AnswerError) Error() string { return "tracker service answer unusable: " + e.Reason }

// RefusedError is a service's definite refusal of a request that no HTTP
// status tells (a GraphQL error on a 200 answer).
type RefusedError struct {
	Message string
	// Access means the service refused the connection (a permission, a plan's
	// limit), not what was sent, so the same request may succeed later.
	Access bool
}

func (e *RefusedError) Error() string { return "tracker service refused: " + e.Message }

// UnsentError is a failure before a write was sent (a lookup it needs), so
// the write was not made.
type UnsentError struct{ Err error }

func (e *UnsentError) Error() string { return e.Err.Error() }
func (e *UnsentError) Unwrap() error { return e.Err }

// Refused reports a write the service definitely turned down: it was not
// made.
func Refused(err error) bool {
	var refused *RefusedError
	var s *StatusError
	switch {
	case errors.As(err, &refused), errors.Is(err, ErrNotFound), errors.Is(err, ErrNoStatus):
		return true
	case errors.As(err, &s):
		return s.Status >= 400 && s.Status < 500 && s.Status != http.StatusRequestTimeout && s.Status != http.StatusTooManyRequests
	}
	return false
}

// RefusedContent reports a refusal of what was written, which the same write
// would always meet. Any other refusal is of the connection (no permission, or
// an item it can't see), which someone can put right.
func RefusedContent(err error) bool {
	var refused *RefusedError
	if errors.As(err, &refused) {
		return !refused.Access
	}
	var s *StatusError
	return errors.As(err, &s) && !RefusedAccess(s.Status)
}

// RefusedAccess reports whether a refusal's HTTP status is about the
// connection rather than what was sent.
func RefusedAccess(status int) bool {
	switch status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return false
	}
	return true
}

// Unsent reports a write that was not made for a reason that passes (a rate
// limit, a credential, a lookup that failed first), so it may be made later
// without looking for it. Any failure that is neither Refused nor Unsent is
// ambiguous: the answer was lost and the write may have been made.
func Unsent(err error) bool {
	var limit *RateLimitError
	var unsent *UnsentError
	return errors.As(err, &limit) || errors.Is(err, ErrCredential) || errors.As(err, &unsent) || IsStatus(err, http.StatusTooManyRequests)
}

// maxReason bounds what of a service's refusal is passed on, in characters.
const maxReason = 300

// Reason joins the parts of a service's own error message into one short
// printable line.
func Reason(parts ...string) string {
	var out []string
	for _, p := range parts {
		p = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) {
				return ' '
			}
			if !unicode.IsPrint(r) {
				return -1
			}
			return r
		}, p)), " ")
		if p != "" {
			out = append(out, p)
		}
	}
	line := []rune(strings.Join(out, "; "))
	if len(line) > maxReason {
		line = append(line[:maxReason-1], '…')
	}
	return string(line)
}

// RefusalReason is what the service said about a refusal, as ": <reason>"
// to end a sentence with, or "" when it said nothing.
func RefusalReason(err error) string {
	var refused *RefusedError
	var s *StatusError
	msg := ""
	if errors.As(err, &refused) {
		msg = refused.Message
	} else if errors.As(err, &s) {
		msg = s.Message
	}
	if msg == "" {
		return ""
	}
	return ": " + msg
}

// IsStatus reports whether err is a StatusError with that status.
func IsStatus(err error, status int) bool {
	var s *StatusError
	return errors.As(err, &s) && s.Status == status
}

// RateLimitError means the service asked us to wait until Until.
type RateLimitError struct{ Until time.Time }

func (e *RateLimitError) Error() string {
	return "tracker rate limited until " + e.Until.UTC().Format(time.RFC3339)
}

// SecretFunc resolves a named connection secret lazily.
type SecretFunc func(ctx context.Context, name string) (string, error)

func digest(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		fmt.Fprintf(h, "%d:%s|", len(p), p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Digest is the kit's stable digest (exported for Services' delivery IDs).
func Digest(parts ...string) string { return digest(parts...) }

// ErrorCode maps a failure onto a safe diagnostic code.
func ErrorCode(err error) string {
	var s *StatusError
	var limit *RateLimitError
	var refused *RefusedError
	var answer *AnswerError
	switch {
	case err == nil:
		return ""
	case errors.As(err, &limit):
		return "rate_limited"
	case errors.Is(err, ErrCredential):
		return "credential"
	case errors.Is(err, ErrNotFound):
		return "not_found"
	case errors.Is(err, ErrNoStatus):
		return "no_status"
	case errors.As(err, &s):
		return fmt.Sprintf("http_%d", s.Status)
	case errors.As(err, &refused):
		return "refused"
	case errors.Is(err, ErrUnreachable):
		return "unreachable"
	case errors.As(err, &answer):
		return "bad_answer"
	case errors.Is(err, ErrIntentConflict):
		return "intent_conflict"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "timeout"
	}
	return unknownFailure
}

// unknownFailure is ErrorCode's code for an error it doesn't know.
const unknownFailure = "failed"
