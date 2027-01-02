// Package client is the public local management API client and wire types.
// It dials only the configured endpoint (a Unix socket or an https URL),
// ignores proxy environment variables and never follows redirects, so the
// bearer token goes nowhere else.
package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/observability"
)

type Payload struct {
	Schema string          `json:"schema,omitempty"`
	Data   json.RawMessage `json:"data,omitempty"`
}
type Key struct {
	Source     string `json:"source"`
	ExternalID string `json:"external_id"`
}
type Work struct {
	ID              string   `json:"id"`
	Kind            string   `json:"kind"`
	ScopeID         string   `json:"scope_id"`
	State           string   `json:"state"`
	CorrelationKeys []Key    `json:"correlation_keys"`
	Context         *Payload `json:"context,omitempty"`
	ParentID        string   `json:"parent_id,omitempty"`
	// Display is what the Work is, as its source said; nil when the source
	// said nothing, and a view shows its own label.
	Display *Display `json:"display,omitempty"`
	// Erased says who had the Work's words erased, and when; nil when nobody
	// has. Display and Context are then gone. Erasure is how far that has got,
	// on GET /work/{id} only.
	Erased    *Erased  `json:"erased,omitempty"`
	Erasure   *Erasure `json:"erasure,omitempty"`
	Revision  string   `json:"revision"`
	CreatedAt string   `json:"created_at"`
	UpdatedAt string   `json:"updated_at"`
	// Hold, Inputs and Annotations are present on GET /work/{id} only.
	Hold *Hold `json:"hold,omitempty"`
	// Inputs counts the input for the Work that no run has read, whether
	// queued for its next turn or accepted and about to be; nil when the
	// daemon did not say. Ready Work with none is idle, waiting for
	// its next event rather than for a slot.
	Inputs      *int         `json:"inputs,omitempty"`
	Annotations []Annotation `json:"annotations,omitempty"`
	// Actions and Panels are present on a list asked for them
	// (WorksWithActions).
	Actions []Action `json:"actions,omitempty"`
	Panels  []Panel  `json:"panels,omitempty"`
	// Runs are the Work's latest runs (up to 200), oldest first, on a list
	// asked for them (WorksWithRuns).
	Runs []Run `json:"runs,omitempty"`
}

// Erased says who had a record's words erased, and when. The record stays, with
// its times and how it ended.
type Erased struct {
	// By is the operator, as kind:id ("operator:alice").
	By string `json:"by"`
	At string `json:"at"`
}

// String is "Erased by alice on 2026-12-27", in place of what was erased.
func (e *Erased) String() string {
	on := e.At
	if at, err := time.Parse(time.RFC3339Nano, e.At); err == nil {
		on = at.UTC().Format(time.DateOnly)
	}
	return "Erased by " + strings.TrimPrefix(e.By, "operator:") + " on " + on
}

// The states of an Erasure.
const (
	ErasureGoing = "erasing"
	ErasureDone  = "erased"
)

// Erasure is how far erasing a Work has got: ErasureGoing until everything the
// daemon held for it has gone, then ErasureDone.
type Erasure struct {
	State  string `json:"state"`
	By     string `json:"by"`
	At     string `json:"at"`
	DoneAt string `json:"done_at,omitempty"`
	// Waiting is what the last try was held up by, as codes. The daemon tries
	// again by itself.
	Waiting []string `json:"waiting,omitempty"`
}

// ErasedWork is what EraseWork answers.
type ErasedWork struct {
	WorkID string `json:"work_id"`
	Erasure
	// NotAsked are the running extension packages that don't say they erase
	// what they keep of a Work in records of their own.
	NotAsked []string `json:"not_asked,omitempty"`
}

// HoldUsageLimit is the Kind of a hold on Work whose account is at its usage
// limit.
const HoldUsageLimit = "usage_limit"

// HoldOutage is the Kind of a hold on Work that a service it can't run without,
// such as its model provider or its Git host, didn't answer.
const HoldOutage = "outage"

// HoldSecret is the Kind of a hold on Work whose binding needs a secret that
// isn't stored yet. It ends by itself once it is, however long that takes.
const HoldSecret = "secret"

// HoldCapacity is the Kind of a hold on Work whose launch was refused for want
// of room, a container provider's or the executor's own. It ends by itself.
const HoldCapacity = "capacity"

// HoldAdmission is the Kind of a hold on Work beyond its scope's admission
// limit, which ends by itself as a place opens.
const HoldAdmission = "admission"

// Hold is what keeps Work from starting: an operator's hold, or one Open
// Conduit placed.
type Hold struct {
	EventID string `json:"event_id"`
	Reason  string `json:"reason,omitempty"`
	At      string `json:"at"`
	// Kind is what placed a hold no person did (HoldUsageLimit, HoldOutage,
	// HoldSecret, HoldCapacity, HoldAdmission, "budget", "gate").
	Kind string `json:"kind,omitempty"`
	// Until is when Work held at a usage limit or for capacity is next tried by
	// itself, or when one of the Work held for an outage is, which is past while
	// one is trying. ResetsAt is the reset a limit's provider gave, if any, Account
	// what the Work signs in with, and CarryOn the bindings on another account
	// that Work at a limit could be moved to and run on now.
	Until    string   `json:"until,omitempty"`
	ResetsAt string   `json:"resets_at,omitempty"`
	Account  string   `json:"account,omitempty"`
	CarryOn  []string `json:"carry_on,omitempty"`
	// Capacity is whose capacity Work held for it waits for, "container" or
	// "executor", Detail what that said of why, and EndsAt when it said the
	// cause ends, which may be long after Until. Each is empty when not known.
	Capacity string `json:"capacity,omitempty"`
	Detail   string `json:"detail,omitempty"`
	EndsAt   string `json:"ends_at,omitempty"`
}

// Annotation is extension-contributed, display-only Work context.
type Annotation struct {
	Source string `json:"source"`
	Name   string `json:"name"`
	Value  string `json:"value"`
}
type Event struct {
	ID             string   `json:"id"`
	Type           string   `json:"type"`
	Source         string   `json:"source"`
	DeliveryID     string   `json:"delivery_id"`
	OccurredAt     string   `json:"occurred_at"`
	ReceivedAt     string   `json:"received_at"`
	CorrelationKey *Key     `json:"correlation_key,omitempty"`
	CausationID    string   `json:"causation_id,omitempty"`
	WorkID         string   `json:"work_id,omitempty"`
	ExecutionID    string   `json:"execution_id,omitempty"`
	Data           *Payload `json:"data,omitempty"`
	ScopeID        string   `json:"scope_id,omitempty"`
	Sequence       string   `json:"sequence"`
	Routed         bool     `json:"routed"`
	RoutedWorkID   string   `json:"routed_work_id,omitempty"`
	Disposition    string   `json:"disposition,omitempty"`
	// Actor is who caused the Event, as kind:id ("operator:alice"), when
	// the host knows.
	Actor string `json:"actor,omitempty"`
	// Via is the client the Actor acted through ("operator:acme-ui"),
	// when a client credential acted for the Actor.
	Via string `json:"via,omitempty"`
	// Erased says who had what the Event carried erased, and when.
	Erased *Erased `json:"erased,omitempty"`
	// Route is present on a list asked for it (EventsWithRoutes).
	Route *EventRoute `json:"route,omitempty"`
	// Description is present on a list asked for it (EventsDescribed), for
	// an Event its extension, or the host, says something of.
	Description *EventDescription `json:"description,omitempty"`
}

// EventDescription is what an Event says to a person reading its Work's
// history. Speaker is whose doing it was: person, work (the Work itself),
// other (another participant), or empty for nobody in particular. Summary
// follows who did it ("replied in the thread"), or stands alone without a
// Speaker. Text is what they wrote, as untrusted Markdown.
type EventDescription struct {
	Speaker string        `json:"speaker,omitempty"`
	Author  string        `json:"author,omitempty"`
	Summary string        `json:"summary"`
	Text    string        `json:"text,omitempty"`
	Links   []DisplayLink `json:"links,omitempty"`
}
type Outcome struct {
	Kind    string   `json:"kind"`
	Summary string   `json:"summary,omitempty"`
	Data    *Payload `json:"data,omitempty"`
}
type Artifact struct {
	ID          string `json:"id"`
	Size        int64  `json:"size"`
	MediaType   string `json:"media_type,omitempty"`
	WorkID      string `json:"work_id,omitempty"`
	ExecutionID string `json:"execution_id,omitempty"`
	// Segment is the number (from 1) of the run's segment whose turn
	// published the artifact, in a listing; 0 when the run no longer keeps
	// that segment.
	Segment int `json:"segment,omitempty"`
}
type Lease struct {
	Owner     string `json:"owner,omitempty"`
	Epoch     string `json:"epoch"`
	ExpiresAt string `json:"expires_at,omitempty"`
}
type Execution struct {
	ID              string     `json:"id"`
	WorkID          string     `json:"work_id"`
	ScopeID         string     `json:"scope_id,omitempty"`
	ExecutorBinding string     `json:"executor_binding"`
	Attempt         uint32     `json:"attempt"`
	State           string     `json:"state"`
	TriggerID       string     `json:"trigger_id"`
	Lease           Lease      `json:"lease"`
	Outcome         *Outcome   `json:"outcome,omitempty"`
	Artifacts       []Artifact `json:"artifacts"`
	TraceID         string     `json:"trace_id,omitempty"`
	StartedAt       string     `json:"started_at,omitempty"`
	FinishedAt      string     `json:"finished_at,omitempty"`
	Erased          *Erased    `json:"erased,omitempty"`
	Revision        string     `json:"revision"`
	CreatedAt       string     `json:"created_at"`
	UpdatedAt       string     `json:"updated_at"`
}

// Display is a source's short description of a Work.
type Display struct {
	Title     string        `json:"title,omitempty"`
	Ref       string        `json:"ref,omitempty"`
	Requester string        `json:"requester,omitempty"`
	Links     []DisplayLink `json:"links,omitempty"`
}
type DisplayLink struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}
type Match struct {
	Keys  []Key    `json:"keys"`
	Types []string `json:"types"`
}
type Wait struct {
	ID             string `json:"id"`
	WorkID         string `json:"work_id"`
	ExecutionID    string `json:"execution_id"`
	State          string `json:"state"`
	Match          Match  `json:"match"`
	TimeoutTimerID string `json:"timeout_timer_id,omitempty"`
	AfterSequence  string `json:"after_sequence"`
	WakeEventID    string `json:"wake_event_id,omitempty"`
	// Description is what the Wait is for, in its owner's words, or its due
	// time when only a timer was set; DueAt is when its timeout fires.
	Description string `json:"description,omitempty"`
	// Progress is its owner's latest note on how the wait is going ("3 of
	// 7 checks finished"), kept as it was once the Wait is woken or
	// cancelled.
	Progress  string  `json:"progress,omitempty"`
	DueAt     string  `json:"due_at,omitempty"`
	Erased    *Erased `json:"erased,omitempty"`
	Revision  string  `json:"revision"`
	CreatedAt string  `json:"created_at,omitempty"`
	UpdatedAt string  `json:"updated_at,omitempty"`
}
type Requires struct {
	Interrupt bool   `json:"interrupt"`
	Inject    bool   `json:"inject"`
	Resume    bool   `json:"resume"`
	Workspace bool   `json:"workspace"`
	Toolbelt  string `json:"toolbelt,omitempty"`
}
type Binding struct {
	Name     string   `json:"name"`
	Executor string   `json:"executor"`
	Requires Requires `json:"requires"`
}
type Route struct {
	Name         string `json:"name"`
	Handler      string `json:"handler"`
	Binding      string `json:"binding"`
	ActivePolicy string `json:"active_policy"`
}
type Scope struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	ParentID   string            `json:"parent_id,omitempty"`
	Enabled    bool              `json:"enabled"`
	Bindings   []Binding         `json:"bindings"`
	Routes     []Route           `json:"routes"`
	Config     json.RawMessage   `json:"config,omitempty"`
	SecretRefs map[string]string `json:"secret_refs"`
	Revision   string            `json:"revision"`
	CreatedAt  string            `json:"created_at"`
	UpdatedAt  string            `json:"updated_at"`
}
type Health struct {
	State            string            `json:"state"`
	Version          string            `json:"version"`
	InstanceID       string            `json:"instance_id"`
	ConfigGeneration string            `json:"config_generation"`
	Components       map[string]string `json:"components"`
}

// Capacity is GET /v1/capacity: each capacity pool's slots.
type Capacity struct {
	Pools []CapacityPool `json:"pools"`
}

// CapacityPool is one pool ("agents" for agent turns, "jobs" for jobs): the
// limit from settings (zero: unbounded), the attempts holding a slot and the
// ready Work waiting for one.
type CapacityPool struct {
	Name    string `json:"name"`
	Setting string `json:"setting,omitempty"`
	Limit   int    `json:"limit"`
	InUse   int    `json:"in_use"`
	Waiting int    `json:"waiting"`
}

// PlanUsage is GET /v1/plan-usage: how much of the plan is used on each
// account the caller's bindings sign in with, as the last turn on it was told.
// An account whose provider gives no figures isn't listed.
type PlanUsage struct {
	Accounts []PlanAccount `json:"accounts"`
}

// PlanAccount is one account's latest reading: the name a person knows it by
// (a secret's, or "Claude login") and the bindings on it.
type PlanAccount struct {
	Account  string        `json:"account"`
	Agent    string        `json:"agent"`
	Executor string        `json:"executor"`
	Bindings []PlanBinding `json:"bindings"`
	ReadAt   string        `json:"read_at"`
	Windows  []PlanWindow  `json:"windows"`
}

// PlanBinding is a binding by the scope it is in and its name.
type PlanBinding struct {
	ScopeID string `json:"scope_id"`
	Name    string `json:"name"`
}

// PlanWindow is one of a plan's limits: how much is used, when the count
// starts again and how long it runs for, each left out when the provider
// didn't say. Class is the only use it counts, such as a family of models.
type PlanWindow struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Class         string   `json:"class,omitempty"`
	UsedPercent   *float64 `json:"used_percent,omitempty"`
	ResetsAt      string   `json:"resets_at,omitempty"`
	LengthSeconds int64    `json:"length_seconds,omitempty"`
}

// UsageReport is GET /v1/usage: what the turns that ended from one UTC day to
// another used. Behind says that older turns are still being counted.
type UsageReport struct {
	From   string     `json:"from"`
	To     string     `json:"to"`
	Behind bool       `json:"behind,omitempty"`
	Days   []UsageDay `json:"days"`
	// Budgets are the limits on use as they stand now, whatever From and To
	// are. A daemon from before they were given leaves them out.
	Budgets []UsageBudget `json:"budgets,omitempty"`
	// Work and Runs are the ones that cost the most in that time, the dearest
	// first, when asked for (UsageTop).
	Work []UsageWork `json:"work,omitempty"`
	Runs []UsageRun  `json:"runs,omitempty"`
}

// UsageBudget is a limit on use (settings.budgets) and how much of it is used.
// Counts are the most used first, with CountsLeftOut more. Withheld says that
// its count takes in scopes the caller may not read, so it isn't given.
type UsageBudget struct {
	Unit    string `json:"unit"`
	Per     string `json:"per"`
	Period  string `json:"period,omitempty"`
	ScopeID string `json:"scope_id,omitempty"`
	// Person is the one person whose budget it is (settings.budgets' person).
	Person string `json:"person,omitempty"`
	// Binding is the one binding whose turns it counts, and IncludeChildren says
	// that it counts the scopes below ScopeID too.
	Binding         string             `json:"binding,omitempty"`
	IncludeChildren bool               `json:"include_children,omitempty"`
	Max             float64            `json:"max"`
	WarnAt          float64            `json:"warn_at,omitempty"`
	ResetsAt        string             `json:"resets_at,omitempty"`
	Counts          []UsageBudgetCount `json:"counts"`
	CountsLeftOut   int                `json:"counts_left_out,omitempty"`
	Withheld        bool               `json:"withheld,omitempty"`
}

// UsageBudgetCount is one of a budget's counts: a Work's, a scope's, a person's
// or, with none of them, that of every scope. Person is who asked for the Work,
// as kind:id, and Name what the source they asked through calls them. Uncounted
// is how many turns reported tokens and no amount in the budget's unit, such as a
// cost, so that Used has nothing of them.
type UsageBudgetCount struct {
	ScopeID string   `json:"scope_id,omitempty"`
	WorkID  string   `json:"work_id,omitempty"`
	Person  string   `json:"person,omitempty"`
	Name    string   `json:"name,omitempty"`
	Display *Display `json:"display,omitempty"`
	Used    float64  `json:"used"`

	Uncounted int `json:"uncounted,omitempty"`
}

// UsageWork is what one Work used over some days, in all its runs. Runs is how
// many of them used something in that time, and Title and Ref what it is called.
type UsageWork struct {
	WorkID  string     `json:"work_id"`
	ScopeID string     `json:"scope_id"`
	Kind    string     `json:"kind,omitempty"`
	State   string     `json:"state,omitempty"`
	Title   string     `json:"title,omitempty"`
	Ref     string     `json:"ref,omitempty"`
	Erased  *Erased    `json:"erased,omitempty"`
	Runs    int        `json:"runs"`
	Uses    []UsageUse `json:"uses"`
}

// UsageRun is what one run used over some days, in all its turns. Kind, Title,
// Ref and Erased are its Work's.
type UsageRun struct {
	RunID   string     `json:"run_id"`
	WorkID  string     `json:"work_id"`
	ScopeID string     `json:"scope_id"`
	Attempt uint32     `json:"attempt,omitempty"`
	State   string     `json:"state,omitempty"`
	Kind    string     `json:"kind,omitempty"`
	Title   string     `json:"title,omitempty"`
	Ref     string     `json:"ref,omitempty"`
	Erased  *Erased    `json:"erased,omitempty"`
	Uses    []UsageUse `json:"uses"`
}

// UsageUse is what some turns of one binding used, for one attribution.
type UsageUse struct {
	Binding     string             `json:"binding,omitempty"`
	Executor    string             `json:"executor,omitempty"`
	Attribution map[string]string  `json:"attribution,omitempty"`
	Turns       int                `json:"turns"`
	Amounts     map[string]float64 `json:"amounts"`
}

// UsageDay is one day's use by one binding, for one attribution: the executor's
// own description of what did the work, such as its model and how it is billed.
type UsageDay struct {
	Day         string             `json:"day"`
	ScopeID     string             `json:"scope_id"`
	Binding     string             `json:"binding,omitempty"`
	Executor    string             `json:"executor,omitempty"`
	Attribution map[string]string  `json:"attribution,omitempty"`
	Turns       int                `json:"turns"`
	Amounts     map[string]float64 `json:"amounts"`
}

// Quiescence is GET /v1/quiescence: whether the daemon has anything in
// flight and, if not, when it next has something to do (Until; absent when
// nothing is due).
type Quiescence struct {
	Quiescent bool       `json:"quiescent"`
	Until     *time.Time `json:"until,omitempty"`
	Next      string     `json:"next,omitempty"`
	Reasons   []struct {
		Code  string `json:"code"`
		Count int    `json:"count"`
	} `json:"reasons"`
	Obligations []struct {
		Duty   string    `json:"duty"`
		Due    time.Time `json:"due"`
		Latest time.Time `json:"latest"`
	} `json:"obligations"`
	ProcessBound []struct {
		Duty string `json:"duty"`
		Why  string `json:"why"`
	} `json:"process_bound"`
	PackageTasks []struct {
		Task         string     `json:"task"`
		EverySeconds int64      `json:"every_seconds"`
		Sleeping     bool       `json:"sleeping,omitempty"`
		NextDue      *time.Time `json:"next_due,omitempty"`
	} `json:"package_tasks"`
	Startup *struct {
		At          time.Time `json:"at"`
		ListeningMS int64     `json:"listening_ms"`
		FirstPassMS int64     `json:"first_pass_ms"`
	} `json:"startup,omitempty"`
	LastStop *QuiescenceStopRecord `json:"last_stop,omitempty"`
}

// QuiescenceStopRecord is what a daemon that stopped while quiescent
// recorded: when, which instance, and when it next has to be started (Until;
// absent when nothing is due) and why.
type QuiescenceStopRecord struct {
	StoppedAt   time.Time  `json:"stopped_at"`
	Instance    string     `json:"instance"`
	Until       *time.Time `json:"until,omitempty"`
	Next        string     `json:"next,omitempty"`
	Obligations []struct {
		Duty   string    `json:"duty"`
		Due    time.Time `json:"due"`
		Latest time.Time `json:"latest"`
	} `json:"obligations"`
	PackageTasks []struct {
		Task         string `json:"task"`
		EverySeconds int64  `json:"every_seconds"`
	} `json:"package_tasks"`
}

// QuiescenceStop is POST /v1/quiescence/stop's answer: Stopped with the
// Record stored, or the daemon stays up and Quiescence's reasons say why.
type QuiescenceStop struct {
	Stopped    bool                  `json:"stopped"`
	Quiescence Quiescence            `json:"quiescence"`
	Record     *QuiescenceStopRecord `json:"record,omitempty"`
}

type Page[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor"`
	// Total is how many items match the query across every page, where
	// the list says (GET /work).
	Total *int `json:"total,omitempty"`
}

// WorkFacets are the values a view of Work can filter on among the Work
// matching a query (state, scope_id, kind), and how many Work match.
type WorkFacets struct {
	Total     int      `json:"total"`
	ScopeIDs  []string `json:"scope_ids"`
	Sources   []string `json:"sources"`
	Executors []string `json:"executors"`
}
type ControlResult struct {
	EventID     string `json:"event_id"`
	WorkID      string `json:"work_id,omitempty"`
	ExecutionID string `json:"execution_id,omitempty"`
	// RoutedEventID is the Event an Event skip or reroute routes: the Event
	// itself, or the copy a reroute accepted.
	RoutedEventID string `json:"routed_event_id,omitempty"`
	// AheadOf is how much started Work waiting for a slot a release of new
	// Work past finish_first puts it ahead of.
	AheadOf int `json:"ahead_of,omitempty"`
}
type Detail struct {
	Path    string `json:"path"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Error is a safe server error envelope.
type Error struct {
	Status    int      `json:"-"`
	Code      string   `json:"code"`
	Message   string   `json:"message"`
	RequestID string   `json:"request_id"`
	Details   []Detail `json:"details,omitempty"`
}

// CodeStarting is the Code of every answer from a daemon that holds its state
// but doesn't serve yet; Message says what it is doing and for how long.
const CodeStarting = "starting"

// Starting is what a daemon that is still starting said it is doing, when err
// is its answer.
func Starting(err error) (string, bool) {
	var e *Error
	if errors.As(err, &e) && e.Code == CodeStarting {
		return e.Message, true
	}
	return "", false
}

func (e *Error) Error() string {
	s := fmt.Sprintf("%d %s: %s", e.Status, e.Code, e.Message)
	for _, d := range e.Details {
		s += fmt.Sprintf("\n  %s: %s: %s", d.Path, d.Code, d.Message)
	}
	return s
}

// ErrNotModified reports a 304 for a conditional read.
var ErrNotModified = errors.New("not modified")

// ErrUnreachable wraps a failure to reach the management endpoint at all
// (no socket, nothing listening), as opposed to an error the daemon returned.
// A request that reached the daemon and then ran out of time, or whose
// connection broke mid-exchange, is not unreachable: see transportError.
var ErrUnreachable = errors.New("management endpoint unreachable")

// ErrInterrupted wraps a request whose connection broke before the whole
// answer arrived, as when the daemon stops while serving it: the request may
// or may not have been carried out.
var ErrInterrupted = errors.New("connection broke before the answer")

// transportError classifies a request that got no answer from the daemon.
// When the caller's context ended, the error wraps its context.DeadlineExceeded
// or context.Canceled, so a slow operation is never reported as an endpoint
// that cannot be reached. A failed dial wraps ErrUnreachable, and a connection
// that closed after it was made wraps ErrInterrupted. Anything else (a
// certificate that doesn't verify, say) is returned as it is.
func transportError(ctx context.Context, err error) error {
	if cause := ctx.Err(); cause != nil {
		if errors.Is(err, cause) {
			return err
		}
		return fmt.Errorf("%w: %w", cause, err)
	}
	var op *net.OpError
	onConn := errors.As(err, &op)
	if onConn && op.Op == "dial" {
		return fmt.Errorf("%w: %w", ErrUnreachable, err)
	}
	// How a closed connection shows depends on the system and on how far the
	// request had got: a reset, a broken pipe, a socket no longer connected, or
	// net/http having closed its own end after one of those. So any failure to
	// read or write the connection counts, not a list of them. A connection
	// closed before it was read from is an error net/http doesn't export.
	if onConn && (op.Op == "read" || op.Op == "write") ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		strings.Contains(err.Error(), "server closed idle connection") {
		return fmt.Errorf("%w: %w", ErrInterrupted, err)
	}
	return err
}

// continueTimeout is how long a request that holds its body back for the
// host's word (GitExchange) waits before it is sent all the same.
const continueTimeout = 30 * time.Second

type Client struct {
	http  *http.Client
	token string
	// base is the API's root URL, ending "/v1/": http://localhost/v1/
	// over a Unix socket, or the https endpoint's.
	base string
}

// errEndpoint is what an endpoint that does not parse is told.
var errEndpoint = errors.New("endpoint must be unix:///absolute/path or https://host[:port][/path]")

// ParseEndpoint accepts only unix:///absolute/path, returning the socket's
// path. An https:// endpoint is refused here: see ParseNetworkEndpoint.
func ParseEndpoint(endpoint string) (string, error) {
	path, ok := strings.CutPrefix(endpoint, "unix://")
	if !ok || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return "", fmt.Errorf("endpoint must be unix:///absolute/path")
	}
	return path, nil
}

// ParseNetworkEndpoint accepts https://host[:port][/path], the daemon's
// management listener (or a load balancer in front of it), returning it
// as a URL without a trailing slash. Plain http is refused: a bearer is
// never sent in the clear.
func ParseNetworkEndpoint(endpoint string) (*url.URL, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return nil, errEndpoint
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	return u, nil
}

// Options are how a client reaches an https endpoint. They are refused
// for a Unix socket, which needs none.
type Options struct {
	// CAFile is a PEM bundle of the certificate authorities the endpoint's
	// certificate must chain to. Set, it replaces the system's roots, so the
	// client trusts only that CA (pinning); unset, the system's roots apply.
	CAFile string
	// ClientCertFile and ClientKeyFile are a PEM client certificate and
	// key, presented to a listener that requires mutual TLS.
	ClientCertFile, ClientKeyFile string
}

// New builds a client for one endpoint and bearer token.
func New(endpoint, token string) (*Client, error) {
	return NewWithOptions(endpoint, token, Options{})
}

// NewWithOptions builds a client for one endpoint (unix:///absolute/path
// or https://host[:port][/path]) and bearer token, reaching an https
// endpoint as o says.
func NewWithOptions(endpoint, token string, o Options) (*Client, error) {
	if token == "" {
		return nil, fmt.Errorf("missing bearer token")
	}
	redirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if !strings.HasPrefix(endpoint, "https://") {
		socket, err := ParseEndpoint(endpoint)
		if err != nil {
			return nil, errEndpoint
		}
		if o != (Options{}) {
			return nil, errors.New("CA and client certificate options apply only to an https:// endpoint")
		}
		transport := &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socket)
			},
			MaxIdleConns: 4, IdleConnTimeout: 30 * time.Second,
			ExpectContinueTimeout: continueTimeout,
		}
		return &Client{http: &http.Client{Transport: transport, CheckRedirect: redirect}, token: token, base: "http://localhost/v1/"}, nil
	}
	u, err := ParseNetworkEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	cfg, err := o.tlsConfig()
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{
		Proxy:           nil,
		TLSClientConfig: cfg, ForceAttemptHTTP2: true,
		TLSHandshakeTimeout: 10 * time.Second,
		MaxIdleConns:        4, IdleConnTimeout: 30 * time.Second,
		ExpectContinueTimeout: continueTimeout,
	}
	return &Client{http: &http.Client{Transport: transport, CheckRedirect: redirect}, token: token, base: u.String() + "/v1/"}, nil
}

func (o Options) tlsConfig() (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if o.CAFile != "" {
		b, err := os.ReadFile(o.CAFile)
		if err != nil {
			return nil, fmt.Errorf("CA file unreadable: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(b) {
			return nil, errors.New("CA file holds no PEM certificate")
		}
		cfg.RootCAs = pool
	}
	if (o.ClientCertFile == "") != (o.ClientKeyFile == "") {
		return nil, errors.New("give both a client certificate and its key")
	}
	if o.ClientCertFile != "" {
		pair, err := tls.LoadX509KeyPair(o.ClientCertFile, o.ClientKeyFile)
		if err != nil {
			return nil, fmt.Errorf("client certificate and key unusable: %w", err)
		}
		cfg.Certificates = []tls.Certificate{pair}
	}
	return cfg, nil
}

// DiscoverEndpoint applies --endpoint → OPEN_CONDUIT_ENDPOINT → socket
// discovery (--socket → OPEN_CONDUIT_SOCKET → <state>/management.sock).
func DiscoverEndpoint(flag, socket, stateDir string, env func(string) string) string {
	if flag != "" {
		return flag
	}
	if e := env("OPEN_CONDUIT_ENDPOINT"); e != "" {
		return e
	}
	if socket == "" {
		socket = env("OPEN_CONDUIT_SOCKET")
	}
	if socket == "" {
		socket = filepath.Join(stateDir, "management.sock")
	}
	return "unix://" + socket
}

// TokenFile is the private operator credential shape.
type TokenFile struct {
	TokenID string `json:"token_id"`
	Token   string `json:"token"`
}

// ReadTokenFile refuses group/world-readable or non-regular credential files.
// The file is the JSON the daemon writes ({"token_id", "token"}), or a
// bearer credential on its own: one a trusted identity provider issued
// (an ID token, say), which has no token ID and is written as it came.
func ReadTokenFile(path string) (TokenFile, error) {
	var f TokenFile
	info, err := os.Lstat(path)
	if err != nil {
		return f, fmt.Errorf("operator token file unavailable")
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return f, fmt.Errorf("operator token file must be a private 0600 regular file")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return f, fmt.Errorf("operator token file unreadable")
	}
	if f, ok := parseToken(b); ok {
		return f, nil
	}
	return TokenFile{}, fmt.Errorf("operator token file is malformed")
}

// ParseToken reads an operator credential handed over as a value rather
// than a file (an environment variable a CI system sets, say): the token
// file's JSON or a bearer credential on its own, as ReadTokenFile takes.
// Its error never carries the value.
func ParseToken(value string) (TokenFile, error) {
	if f, ok := parseToken([]byte(value)); ok {
		return f, nil
	}
	return TokenFile{}, fmt.Errorf("operator token is malformed")
}

func parseToken(b []byte) (f TokenFile, ok bool) {
	raw := bytes.TrimSpace(b)
	if len(raw) == 0 {
		return TokenFile{}, false
	}
	if raw[0] != '{' {
		if bytes.ContainsAny(raw, " \t\r\n") {
			return TokenFile{}, false
		}
		return TokenFile{Token: string(raw)}, true
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&f); err != nil || f.Token == "" || f.TokenID == "" {
		return TokenFile{}, false
	}
	return f, true
}

// SubjectHeader and SubjectTokenHeader name the subject a request acts
// for: kind:id, or the subject's own operator credential.
const (
	SubjectHeader      = "Open-Conduit-Subject"
	SubjectTokenHeader = "Open-Conduit-Subject-Token"
)

type subjectKey struct{}

type actingFor struct{ name, token string }

// WithSubject returns ctx under which every request this client makes acts
// for subject, kind:id ("acme-ui:alice", "operator:alice"), rather than
// as the client's own credential. The daemon refuses it unless the
// credential may act for that kind (auth add --act-for), records the
// subject as the actor and the credential as what it came through, and
// authorises the request as both. A subject of the credential's own kind
// may only invoke actions.
func WithSubject(ctx context.Context, subject string) context.Context {
	return context.WithValue(ctx, subjectKey{}, actingFor{name: subject})
}

// WithSubjectToken is WithSubject for a subject named by its own operator
// credential (an identity provider's token, say): the subject is whoever
// the daemon verifies it as. The credential needs --act-for operator.
func WithSubjectToken(ctx context.Context, token string) context.Context {
	return context.WithValue(ctx, subjectKey{}, actingFor{token: token})
}

// SubjectFrom is the subject WithSubject or WithSubjectToken put on ctx:
// its name or its credential, both empty when ctx acts as the client.
func SubjectFrom(ctx context.Context) (name, token string) {
	s, _ := ctx.Value(subjectKey{}).(actingFor)
	return s.name, s.token
}

type traceParentKey struct{}

// WithTraceParent returns ctx under which every request this client makes
// carries traceparent, a W3C traceparent (such as the one a request the
// caller is serving came with), so an Event the daemon accepts for it
// keeps it and the run it starts links to that trace. An invalid one is
// left out.
func WithTraceParent(ctx context.Context, traceparent string) context.Context {
	if tp, ok := observability.ParseTraceParent(traceparent); ok {
		return context.WithValue(ctx, traceParentKey{}, tp)
	}
	return ctx
}

// authorize sets req's bearer credential, the subject its context acts
// for, if any, and the traceparent it carries (WithTraceParent).
func authorize(req *http.Request, token string) {
	req.Header.Set("Authorization", "Bearer "+token)
	if tp, ok := req.Context().Value(traceParentKey{}).(string); ok {
		req.Header.Set("traceparent", tp)
	}
	if s, ok := req.Context().Value(subjectKey{}).(actingFor); ok {
		if s.name != "" {
			req.Header.Set(SubjectHeader, s.name)
		}
		if s.token != "" {
			req.Header.Set(SubjectTokenHeader, s.token)
		}
	}
}

// Do performs one request and decodes the data envelope into out.
func (c *Client) Do(ctx context.Context, method, path string, query url.Values, body any, idempotencyKey string, out any) error {
	return c.do(ctx, method, path, query, body, idempotencyKey, nil, out)
}
func (c *Client) do(ctx context.Context, method, path string, query url.Values, body any, key string, header http.Header, out any) error {
	u := c.base + strings.TrimPrefix(path, "/")
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, reader)
	if err != nil {
		return err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	authorize(req, c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return transportError(ctx, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified {
		return ErrNotModified
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return transportError(ctx, err)
	}
	if resp.StatusCode >= 400 {
		return responseError(resp.StatusCode, data)
	}
	if out == nil {
		return nil
	}
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err = json.Unmarshal(data, &env); err != nil {
		return err
	}
	return json.Unmarshal(env.Data, out)
}

// responseError is the error of a response with status and body data.
func responseError(status int, data []byte) error {
	var env struct {
		Error Error `json:"error"`
	}
	if json.Unmarshal(data, &env) != nil || env.Error.Code == "" {
		return &Error{Status: status, Code: "http_error", Message: http.StatusText(status)}
	}
	env.Error.Status = status
	return &env.Error
}

func (c *Client) Health(ctx context.Context) (h Health, err error) {
	err = c.Do(ctx, "GET", "health", nil, nil, "", &h)
	return
}
func (c *Client) Capacity(ctx context.Context) (out Capacity, err error) {
	err = c.Do(ctx, "GET", "capacity", nil, nil, "", &out)
	return
}
func (c *Client) PlanUsage(ctx context.Context) (out PlanUsage, err error) {
	err = c.Do(ctx, "GET", "plan-usage", nil, nil, "", &out)
	return
}

// Usage is what was used from one UTC day to another, YYYY-MM-DD.
func (c *Client) Usage(ctx context.Context, from, to string) (out UsageReport, err error) {
	err = c.Do(ctx, "GET", "usage", url.Values{"from": {from}, "to": {to}}, nil, "", &out)
	return
}

// UsageTop is Usage with the Work and the runs that cost the most in that time,
// up to n of each (at most 100).
func (c *Client) UsageTop(ctx context.Context, from, to string, n int) (out UsageReport, err error) {
	err = c.Do(ctx, "GET", "usage", url.Values{"from": {from}, "to": {to}, "top": {strconv.Itoa(n)}}, nil, "", &out)
	return
}

// UsagePerson is the budgets one person has (kind:id, such as "github:octocat"),
// each with what they have used, and no days.
func (c *Client) UsagePerson(ctx context.Context, person string) (out UsageReport, err error) {
	err = c.Do(ctx, "GET", "usage", url.Values{"person": {person}}, nil, "", &out)
	return
}
func (c *Client) Quiescence(ctx context.Context) (out Quiescence, err error) {
	err = c.Do(ctx, "GET", "quiescence", nil, nil, "", &out)
	return
}

// StopIfQuiescent is POST /v1/quiescence/stop: the daemon stops only if it
// is quiescent, and records when it next has to be started.
func (c *Client) StopIfQuiescent(ctx context.Context) (out QuiescenceStop, err error) {
	err = c.Do(ctx, "POST", "quiescence/stop", nil, struct{}{}, "", &out)
	return
}

// Backup is a backup bundle and how far it has got. State is "taking",
// "shipping", "landed" (every configured destination holds it), "published"
// (made, with no destination configured), "failed" (not made: Problem),
// "ship_failed" (a destination didn't take it; tried again at RetryAt) or
// "superseded" (SupersededBy is shipped in its place).
type Backup struct {
	Bundle       string              `json:"bundle"`
	State        string              `json:"state"`
	Destinations []BackupDestination `json:"destinations"`
	Problem      string              `json:"problem,omitempty"`
	RetryAt      *time.Time          `json:"retry_at,omitempty"`
	SupersededBy string              `json:"superseded_by,omitempty"`
}

// BackupDestination is whether a destination holds a bundle.
type BackupDestination struct {
	Name    string `json:"name"`
	Landed  bool   `json:"landed"`
	Problem string `json:"problem,omitempty"`
}

// RequestBackup is POST /v1/backups: the daemon takes a bundle now and ships
// it, or this joins the one under way. Ask Backup how it goes.
func (c *Client) RequestBackup(ctx context.Context) (out Backup, err error) {
	err = c.Do(ctx, "POST", "backups", nil, struct{}{}, "", &out)
	return
}

// Backup is GET /v1/backups/{bundle}.
func (c *Client) Backup(ctx context.Context, bundle string) (out Backup, err error) {
	err = c.Do(ctx, "GET", "backups/"+url.PathEscape(bundle), nil, nil, "", &out)
	return
}

// DrainReason is one kind of state a drain is waiting on or carrying.
type DrainReason struct {
	Code  string `json:"code"`
	Count int    `json:"count"`
}

// DrainScope is one scope's attempts and Waits during a drain.
type DrainScope struct {
	ID          string   `json:"id"`
	InFlight    int      `json:"in_flight"`
	Parked      int      `json:"parked"`
	ActiveWaits int      `json:"active_waits"`
	Blocking    []string `json:"blocking_work,omitempty"`
}

// DrainStatus is /v1/drain: whether the daemon is draining and whether its
// state can be moved yet.
type DrainStatus struct {
	Draining bool          `json:"draining"`
	Since    *time.Time    `json:"since,omitempty"`
	Reason   string        `json:"reason,omitempty"`
	Safe     bool          `json:"safe_to_move"`
	Blocking []DrainReason `json:"blocking"`
	Carried  []DrainReason `json:"carried"`
	Scopes   []DrainScope  `json:"scopes"`
}

// DrainStatus reads the drain.
func (c *Client) DrainStatus(ctx context.Context) (out DrainStatus, err error) {
	err = c.Do(ctx, "GET", "drain", nil, nil, "", &out)
	return
}

// BeginDrain stops new attempts. Beginning one already in force keeps it.
func (c *Client) BeginDrain(ctx context.Context, reason string) (out DrainStatus, err error) {
	body := struct {
		Reason string `json:"reason,omitempty"`
	}{reason}
	err = c.Do(ctx, "POST", "drain", nil, body, "", &out)
	return
}

// EndDrain lets the daemon start attempts again.
func (c *Client) EndDrain(ctx context.Context) (out DrainStatus, err error) {
	err = c.Do(ctx, "DELETE", "drain", nil, nil, "", &out)
	return
}

// Portability is GET /v1/portability: everything tied to this machine.
type Portability struct {
	Portable bool        `json:"portable"`
	Drain    DrainStatus `json:"drain"`
	Secrets  []struct {
		Path   string `json:"path"`
		Scheme string `json:"scheme"`
	} `json:"secrets"`
	Paths []struct {
		Path  string `json:"path"`
		Value string `json:"value"`
	} `json:"paths"`
	Workspaces []struct {
		Provider string `json:"provider"`
		Ref      string `json:"ref"`
		Mode     string `json:"mode,omitempty"`
		Path     string `json:"path,omitempty"`
		Site     string `json:"site,omitempty"`
		Kept     string `json:"kept"`
	} `json:"workspaces"`
	Packages []struct {
		Name    string `json:"name"`
		Version string `json:"version,omitempty"`
	} `json:"packages"`
	Directories []struct {
		Name string `json:"name"`
		Why  string `json:"why"`
	} `json:"directories"`
	Unchecked []string `json:"unchecked,omitempty"`
}

// Portability reads what is tied to this machine.
func (c *Client) Portability(ctx context.Context) (out Portability, err error) {
	err = c.Do(ctx, "GET", "portability", nil, nil, "", &out)
	return
}

func get[T any](c *Client, ctx context.Context, path string) (out T, err error) {
	err = c.Do(ctx, "GET", path, nil, nil, "", &out)
	return
}
func list[T any](c *Client, ctx context.Context, path string, q url.Values) (out Page[T], err error) {
	err = c.Do(ctx, "GET", path, q, nil, "", &out)
	return
}
func esc(id string) string { return url.PathEscape(id) }

func (c *Client) Scopes(ctx context.Context, q url.Values) (Page[Scope], error) {
	return list[Scope](c, ctx, "scopes", q)
}
func (c *Client) Scope(ctx context.Context, id string) (Scope, error) {
	return get[Scope](c, ctx, "scopes/"+esc(id))
}
func (c *Client) Works(ctx context.Context, q url.Values) (Page[Work], error) {
	return list[Work](c, ctx, "work", q)
}
func (c *Client) Work(ctx context.Context, id string) (Work, error) {
	return get[Work](c, ctx, "work/"+esc(id))
}

// WorkRuntime reads one Work as Work does, with its hold and queued input
// but only the runtime's own annotations (a capacity wait), so it never
// waits on an extension. A daemon older than annotations=runtime refuses
// it with 400 invalid_filter.
func (c *Client) WorkRuntime(ctx context.Context, id string) (out Work, err error) {
	err = c.Do(ctx, "GET", "work/"+esc(id), url.Values{"annotations": {"runtime"}}, nil, "", &out)
	return
}

// WorkFlow is what a piece of Work set off and what set it off: boxes, in the
// order they began, and the links between them, which never make a loop.
type WorkFlow struct {
	WorkID string     `json:"work_id"`
	Boxes  []FlowBox  `json:"boxes"`
	Links  []FlowLink `json:"links"`
	// LeftOut is how many things, at least, the flow leads to that aren't in
	// it.
	LeftOut int `json:"left_out,omitempty"`
}

// FlowBox is a stage of a Work, or an item one opened with the Work on it. A
// Hidden box is one the caller may not read, and says only how it stands.
type FlowBox struct {
	ID        string        `json:"id"`
	Here      bool          `json:"here,omitempty"` // it is of the Work asked about
	Hidden    bool          `json:"hidden,omitempty"`
	Erased    bool          `json:"erased,omitempty"`
	Stage     int           `json:"stage"`
	ScopeID   string        `json:"scope_id,omitempty"`
	ScopeName string        `json:"scope_name,omitempty"`
	Ref       string        `json:"ref,omitempty"`
	Title     string        `json:"title,omitempty"`
	Links     []DisplayLink `json:"links,omitempty"`
	WorkIDs   []string      `json:"work_ids,omitempty"`
	AskedBy   string        `json:"asked_by,omitempty"`
	// ForPerson is an item that no Work is on and that one waited for.
	ForPerson bool         `json:"for_person,omitempty"`
	After     []FlowReason `json:"after,omitempty"` // what woke the Work into this stage
	// State is finished, running, waiting, needs_person, queued, held, idle,
	// failed, cancelled, open or opened.
	State     string   `json:"state"`
	Detail    string   `json:"detail,omitempty"`
	Words     []string `json:"words,omitempty"` // what happened to the item: "approved", "merged"
	StartedAt string   `json:"started_at,omitempty"`
	EndedAt   string   `json:"ended_at,omitempty"`
}

// FlowReason is one thing that woke a Work: a person, an item it waited for or
// child Work.
type FlowReason struct {
	Kind string `json:"kind"` // person, item or child
	Text string `json:"text,omitempty"`
}

// FlowLink leads from one box to another. Kind is opened, asked, woke or
// carried_on, and For is what a woke link's Wait was for.
type FlowLink struct {
	From string `json:"from"`
	To   string `json:"to"`
	Kind string `json:"kind"`
	For  string `json:"for,omitempty"`
}

// WorkFlow reads the flow a Work is part of. A daemon from before it answers
// 404 not_found.
func (c *Client) WorkFlow(ctx context.Context, id string) (WorkFlow, error) {
	return get[WorkFlow](c, ctx, "work/"+esc(id)+"/flow")
}
func (c *Client) Events(ctx context.Context, q url.Values) (Page[Event], error) {
	return list[Event](c, ctx, "events", q)
}

// WorksWithActions lists Work as Works does, each with the actions and
// panels available on it now, as Actions and Panels return them. A page
// holds at most 50.
func (c *Client) WorksWithActions(ctx context.Context, q url.Values) (Page[Work], error) {
	return list[Work](c, ctx, "work", withParam(q, "actions,panels"))
}

// EventsWithRoutes lists Events as Events does, each with its routing
// explanation (Event.Route) as EventRoute returns it. Give work_id in q for
// one Work's Events.
func (c *Client) EventsWithRoutes(ctx context.Context, q url.Values) (Page[Event], error) {
	return list[Event](c, ctx, "events", withParam(q, "route"))
}

// EventsDescribed lists Events as EventsWithRoutes does, each also with what
// it says to a person (Event.Description).
func (c *Client) EventsDescribed(ctx context.Context, q url.Values) (Page[Event], error) {
	return list[Event](c, ctx, "events", withParam(q, "route,description"))
}

// WorksWithRuns lists Work as Works does, each with its runs, and with
// the actions and panels on it as WorksWithActions does when actions is
// true. A page holds at most 50. q takes Works' filters and source,
// executor, updated_after, q (words) and sort (created, -created, updated,
// -updated).
func (c *Client) WorksWithRuns(ctx context.Context, q url.Values, actions bool) (Page[Work], error) {
	with := "runs"
	if actions {
		with = "actions,panels,runs"
	}
	return list[Work](c, ctx, "work", withParam(q, with))
}

// WorkFacets reads what Work matching q (state, scope_id, kind) can be
// filtered on.
func (c *Client) WorkFacets(ctx context.Context, q url.Values) (out WorkFacets, err error) {
	err = c.Do(ctx, "GET", "work/facets", q, nil, "", &out)
	return
}

func withParam(q url.Values, v string) url.Values {
	out := url.Values{}
	for k, vs := range q {
		out[k] = vs
	}
	out.Set("with", v)
	return out
}
func (c *Client) Event(ctx context.Context, id string) (Event, error) {
	return get[Event](c, ctx, "events/"+esc(id))
}

// EventWithRoute is Event with its routing explanation (Route) attached,
// in one request.
func (c *Client) EventWithRoute(ctx context.Context, id string) (e Event, err error) {
	err = c.Do(ctx, "GET", "events/"+esc(id), url.Values{"with": {"route"}}, nil, "", &e)
	return
}

// EventRoute explains how an accepted Event was routed: its disposition and
// the durable route decision.
func (c *Client) EventRoute(ctx context.Context, id string) (EventRoute, error) {
	return get[EventRoute](c, ctx, "events/"+esc(id)+"/route")
}

// EventRoute is an Event's routing explanation.
type EventRoute struct {
	EventID      string `json:"event_id"`
	Type         string `json:"type"`
	ScopeID      string `json:"scope_id,omitempty"`
	Routed       bool   `json:"routed"`
	Disposition  string `json:"disposition,omitempty"`
	RoutedWorkID string `json:"routed_work_id,omitempty"`
	Route        string `json:"route,omitempty"`
	Binding      string `json:"binding,omitempty"`
	Generation   string `json:"generation,omitempty"`
	Policy       string `json:"policy,omitempty"`
	Reason       string `json:"reason,omitempty"`
	// HandlerReason is why the route that took the Event did, or why it kept
	// it from being the Work's input (policy "attach"), in its handler's words.
	HandlerReason string `json:"handler_reason,omitempty"`
	// DisplayRefused is why the route's Work display was dropped.
	DisplayRefused string `json:"display_refused,omitempty"`
	// Error is why routing gave up on the Event (disposition "failed"),
	// or why its routes last failed while they are still to answer;
	// Attempts is how many times they have.
	Error    string `json:"error,omitempty"`
	Attempts int    `json:"attempts,omitempty"`
	// Refusals is, for an Event no route took, each route that declined it
	// and the reason its handler gave.
	Refusals []RouteRefusal `json:"refusals,omitempty"`
}

// RouteRefusal is one route declining an Event and why.
type RouteRefusal struct {
	Route  string `json:"route"`
	Reason string `json:"reason,omitempty"`
}

// TraceEvent is a hypothetical Event for a route trace.
type TraceEvent struct {
	Type           string   `json:"type"`
	Source         string   `json:"source,omitempty"`
	CorrelationKey *Key     `json:"correlation_key,omitempty"`
	WorkID         string   `json:"work_id,omitempty"`
	Data           *Payload `json:"data,omitempty"`
}

// RouteTrace explains how a hypothetical Event would route in a scope now:
// each route in order with its verdict (match, skip, not_reached, bypassed) and the
// handler's reason, then the effect.
type RouteTrace struct {
	ScopeID    string        `json:"scope_id"`
	Generation string        `json:"generation"`
	Work       *Work         `json:"work,omitempty"`
	Routes     []RouteStep   `json:"routes"`
	Effect     RouteEffect   `json:"effect"`
	Also       []RouteEffect `json:"also,omitempty"`
}

type RouteStep struct {
	Route   string `json:"route"`
	Handler string `json:"handler"`
	Binding string `json:"binding,omitempty"`
	Verdict string `json:"verdict"`
	Reason  string `json:"reason,omitempty"`
}

// RouteEffect.Kind is start, queue, inject, interrupt, wake, drop or unmatched.
type RouteEffect struct {
	Kind    string `json:"kind"`
	WorkID  string `json:"work_id,omitempty"`
	Binding string `json:"binding,omitempty"`
	Detail  string `json:"detail"`
}

// RouteSample is a named sample Event a scope's route handler offers.
type RouteSample struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Route   string `json:"route"`
	Handler string `json:"handler"`
	TraceEvent
}

// TraceRoute dry-runs routing for e in scope; it accepts and records nothing.
func (c *Client) TraceRoute(ctx context.Context, scope string, e TraceEvent) (out RouteTrace, err error) {
	err = c.Do(ctx, "POST", "scopes/"+esc(scope)+"/route/trace", nil, e, "", &out)
	return
}

// RouteSamples lists the sample Events the scope's route handlers offer.
func (c *Client) RouteSamples(ctx context.Context, scope string) ([]RouteSample, error) {
	out, err := get[struct {
		Items []RouteSample `json:"items"`
	}](c, ctx, "scopes/"+esc(scope)+"/route/samples")
	return out.Items, err
}

func (c *Client) Executions(ctx context.Context, q url.Values) (Page[Execution], error) {
	return list[Execution](c, ctx, "executions", q)
}
func (c *Client) Execution(ctx context.Context, id string) (Execution, error) {
	return get[Execution](c, ctx, "executions/"+esc(id))
}
func (c *Client) Waits(ctx context.Context, q url.Values) (Page[Wait], error) {
	return list[Wait](c, ctx, "waits", q)
}
func (c *Client) Wait(ctx context.Context, id string) (Wait, error) {
	return get[Wait](c, ctx, "waits/"+esc(id))
}
func (c *Client) Artifacts(ctx context.Context, q url.Values) (Page[Artifact], error) {
	return list[Artifact](c, ctx, "artifacts", q)
}

// ArtifactContent streams one artifact, optionally with a Range header value.
func (c *Client) ArtifactContent(ctx context.Context, id, byteRange string, w io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, "GET", c.base+"artifacts/"+esc(id)+"/content", nil)
	if err != nil {
		return err
	}
	authorize(req, c.token)
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return transportError(ctx, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		var env struct {
			Error Error `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&env)
		env.Error.Status = resp.StatusCode
		return &env.Error
	}
	_, err = io.Copy(w, resp.Body)
	return err
}

// EventChain walks causation links from id to its root (inclusive), newest
// first, each Event with its routing explanation.
func (c *Client) EventChain(ctx context.Context, id string) ([]Event, error) {
	var chain []Event
	for id != "" && len(chain) < 1024 {
		e, err := c.EventWithRoute(ctx, id)
		if err != nil {
			return chain, err
		}
		chain = append(chain, e)
		id = e.CausationID
	}
	return chain, nil
}

type EventRequest struct {
	ScopeID        string   `json:"scope_id"`
	Type           string   `json:"type"`
	DeliveryID     string   `json:"delivery_id"`
	Data           *Payload `json:"data,omitempty"`
	CorrelationKey *Key     `json:"correlation_key,omitempty"`
	WorkID         string   `json:"work_id,omitempty"`
	CausationID    string   `json:"causation_id,omitempty"`
}

func (c *Client) SubmitEvent(ctx context.Context, r EventRequest, key string) (e Event, err error) {
	err = c.Do(ctx, "POST", "events", nil, r, key, &e)
	return
}

type WorkRequest struct {
	ScopeID         string   `json:"scope_id"`
	Kind            string   `json:"kind"`
	Context         *Payload `json:"context,omitempty"`
	CorrelationKeys []Key    `json:"correlation_keys,omitempty"`
	ParentID        string   `json:"parent_id,omitempty"`
	Binding         string   `json:"binding"`
}
type WorkCreated struct {
	Work    Work   `json:"work"`
	EventID string `json:"event_id"`
}

func (c *Client) CreateWork(ctx context.Context, r WorkRequest, key string) (out WorkCreated, err error) {
	err = c.Do(ctx, "POST", "work", nil, r, key, &out)
	return
}

type controlRequest struct {
	ExpectedRevision string `json:"expected_revision"`
	Reason           string `json:"reason"`
}

func (c *Client) CancelWork(ctx context.Context, id, revision, reason, key string) (out ControlResult, err error) {
	err = c.Do(ctx, "POST", "work/"+esc(id)+"/cancel", nil, controlRequest{revision, reason}, key, &out)
	return
}
func (c *Client) RetryWork(ctx context.Context, id, revision, reason, key string) (out ControlResult, err error) {
	err = c.Do(ctx, "POST", "work/"+esc(id)+"/retry", nil, controlRequest{revision, reason}, key, &out)
	return
}
func (c *Client) CancelExecution(ctx context.Context, id, revision, reason, key string) (out ControlResult, err error) {
	err = c.Do(ctx, "POST", "executions/"+esc(id)+"/cancel", nil, controlRequest{revision, reason}, key, &out)
	return
}

// SkipEvent routes an Event routing is stuck on as skipped, so the Work it
// holds takes its later input.
func (c *Client) SkipEvent(ctx context.Context, id, reason, key string) (out ControlResult, err error) {
	err = c.Do(ctx, "POST", "events/"+esc(id)+"/skip", nil, struct {
		Reason string `json:"reason"`
	}{reason}, key, &out)
	return
}

// RerouteEvent routes an Event again: one still unrouted is tried at once,
// one routing gave up on or that was skipped is accepted again as a copy.
func (c *Client) RerouteEvent(ctx context.Context, id, reason, key string) (out ControlResult, err error) {
	err = c.Do(ctx, "POST", "events/"+esc(id)+"/reroute", nil, struct {
		Reason string `json:"reason"`
	}{reason}, key, &out)
	return
}

// RebindWork moves ready Work's queued input to another binding of its scope.
func (c *Client) RebindWork(ctx context.Context, id, revision, binding, reason, key string) (out ControlResult, err error) {
	body := struct {
		ExpectedRevision string `json:"expected_revision"`
		Binding          string `json:"binding"`
		Reason           string `json:"reason"`
	}{revision, binding, reason}
	err = c.Do(ctx, "POST", "work/"+esc(id)+"/rebind", nil, body, key, &out)
	return
}

// HoldWork stops attempts starting or resuming for Work until released.
func (c *Client) HoldWork(ctx context.Context, id, revision, reason, key string) (out ControlResult, err error) {
	err = c.Do(ctx, "POST", "work/"+esc(id)+"/hold", nil, controlRequest{revision, reason}, key, &out)
	return
}

// InterruptWork stops running Work's current attempt without ending the
// Work: the attempt is fenced, the Work's queued input is kept, and the next
// attempt starts with it. It is refused (interrupt_unsupported) when the
// running attempt's executor does not support interrupt.
func (c *Client) InterruptWork(ctx context.Context, id, revision, reason, key string) (out ControlResult, err error) {
	err = c.Do(ctx, "POST", "work/"+esc(id)+"/interrupt", nil, controlRequest{revision, reason}, key, &out)
	return
}

// ReleaseWork removes an operator hold.
func (c *Client) ReleaseWork(ctx context.Context, id, revision, reason, key string) (out ControlResult, err error) {
	err = c.Do(ctx, "POST", "work/"+esc(id)+"/release", nil, controlRequest{revision, reason}, key, &out)
	return
}

// Action is an action an extension offers on a scope or Work now.
// Provider and ID address it; Prompt, when set, asks for one line of input,
// and Choices, when set, are the inputs it accepts.
type Action struct {
	Provider string   `json:"provider"`
	ID       string   `json:"id"`
	Label    string   `json:"label"`
	Prompt   string   `json:"prompt,omitempty"`
	Choices  []string `json:"choices,omitempty"`
	// Pattern, when set, is a regular expression (RE2) the whole of any
	// input the action takes matches.
	Pattern string `json:"pattern,omitempty"`
	// Awaited: the Work waits for a person to take this action, rather
	// than offering one they may take at any time.
	Awaited bool `json:"awaited,omitempty"`
	// Secret: the action asks for a secret stored under this name. Store
	// the value with SetSecret and invoke the action with the name as its
	// input; the daemon refuses any other input.
	Secret string `json:"secret,omitempty"`
	// Opening, when set, asks for an opening message the action also takes
	// (InvokeActionOpening).
	Opening string `json:"opening,omitempty"`
}

// ActionTarget names what actions apply to: a scope, or Work.
type ActionTarget struct{ ScopeID, WorkID string }

func (t ActionTarget) path() string { return t.base() + "/actions" }

func (t ActionTarget) base() string {
	if t.WorkID != "" {
		return "work/" + esc(t.WorkID)
	}
	return "scopes/" + esc(t.ScopeID)
}

// ActionResult is an invoked action's accepted Event and the provider's
// message.
type ActionResult struct {
	Event   Event  `json:"event"`
	Message string `json:"message,omitempty"`
}

// Actions lists the actions available on a target now.
func (c *Client) Actions(ctx context.Context, t ActionTarget) ([]Action, error) {
	var out struct {
		Actions []Action `json:"actions"`
	}
	err := c.Do(ctx, "GET", t.path(), nil, nil, "", &out)
	return out.Actions, err
}

// InvokeAction invokes one action as the local operator. A refusal is an
// *Error carrying the provider's code and message.
func (c *Client) InvokeAction(ctx context.Context, t ActionTarget, provider, id, input, key string) (out ActionResult, err error) {
	return c.InvokeActionOpening(ctx, t, provider, id, input, "", key)
}

// InvokeActionOpening is InvokeAction with an opening message, for an action
// that takes one (Action.Opening); the daemon refuses one to any other.
func (c *Client) InvokeActionOpening(ctx context.Context, t ActionTarget, provider, id, input, opening, key string) (out ActionResult, err error) {
	body := map[string]string{"input": input}
	if opening != "" {
		body["opening"] = opening
	}
	err = c.Do(ctx, "POST", t.path()+"/"+esc(provider)+"/"+esc(id), nil, body, key, &out)
	return
}

// Panel is a panel an extension shows on a scope or Work: a constrained
// document of sections that a view renders as it is. A section's Actions
// are the provider's actions listed on the target now, invoked with
// InvokeAction like any other.
type Panel struct {
	Provider string         `json:"provider"`
	ID       string         `json:"id"`
	Title    string         `json:"title"`
	Sections []PanelSection `json:"sections"`
}

type PanelSection struct {
	Title    string         `json:"title,omitempty"`
	Text     string         `json:"text,omitempty"`
	Fields   []PanelField   `json:"fields,omitempty"`
	Table    *PanelTable    `json:"table,omitempty"`
	Messages []PanelMessage `json:"messages,omitempty"`
	Links    []PanelLink    `json:"links,omitempty"`
	Actions  []Action       `json:"actions,omitempty"`
}

// PanelMessage is one line of a conversation a panel shows. From is
// operator, participant or its old name agent (whose text is Markdown), or
// note. Author names the person who wrote it or did what the note says, when
// the extension says who, and Own is set when that is whoever asked.
type PanelMessage struct {
	From    string    `json:"from"`
	Author  string    `json:"author,omitempty"`
	Own     bool      `json:"own,omitempty"`
	Label   string    `json:"label,omitempty"`
	Text    string    `json:"text"`
	At      time.Time `json:"at,omitzero"`
	Choices []string  `json:"choices,omitempty"`
	Chosen  string    `json:"chosen,omitempty"`
}

// Who is the line a view draws over the message: its label, and the person
// it is from, who reads "You". A message that names nobody says only which
// side it is from, since whoever reads it may not be who wrote it.
func (m PanelMessage) Who() string {
	person := m.Author
	if m.Own {
		person = "You"
	}
	label := m.Label
	if label == "" {
		switch {
		case m.From == "note":
			label = "Note"
		case person != "":
			return person
		case m.From == "operator":
			return "The operator"
		default:
			return "Agent"
		}
	}
	if person == "" {
		return label
	}
	return label + " · " + person
}

type PanelField struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type PanelTable struct {
	Columns []string   `json:"columns"`
	Rows    [][]string `json:"rows"`
}

type PanelLink struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

// Panels lists the panels extensions show on a target now.
func (c *Client) Panels(ctx context.Context, t ActionTarget) ([]Panel, error) {
	var out struct {
		Panels []Panel `json:"panels"`
	}
	err := c.Do(ctx, "GET", t.base()+"/panels", nil, nil, "", &out)
	return out.Panels, err
}

// Address is where an outside service sends what one configured entry takes:
// what a person pastes into that service. Source is the entry
// ("<extension>/<scope>/<entry>") and Name tells the addresses of an entry
// with several apart. URL is empty while the daemon knows no public address
// for its webhook listener; Path is what the listener serves. A Secret
// address is listed without either (RevealAddress). Senders are who is
// connected: nil when the extension can't tell, and empty when nobody is.
type Address struct {
	Extension string          `json:"extension"`
	Source    string          `json:"source"`
	ScopeID   string          `json:"scope_id"`
	Name      string          `json:"name,omitempty"`
	URL       string          `json:"url,omitempty"`
	Path      string          `json:"path,omitempty"`
	Secret    bool            `json:"secret"`
	Senders   []AddressSender `json:"senders,omitempty"`
}

// AddressSender is one sender connected to an address, by the service's own
// ID for it, and since when (zero when the extension doesn't know).
type AddressSender struct {
	ID    string    `json:"id"`
	Since time.Time `json:"since,omitzero"`
}

// Addresses is a page of addresses. Unavailable names the extensions that
// report addresses and couldn't be asked just now.
type Addresses struct {
	Page[Address]
	Unavailable []string `json:"unavailable"`
}

// Addresses lists the configured entries' addresses, in one scope with
// scope_id. A daemon older than them answers 404 not_found.
func (c *Client) Addresses(ctx context.Context, q url.Values) (out Addresses, err error) {
	err = c.Do(ctx, "GET", "addresses", q, nil, "", &out)
	return
}

// RevealAddress is one address whole, a secret one too. It needs admin, and
// the daemon records in its audit ledger that it was shown.
func (c *Client) RevealAddress(ctx context.Context, source, name string) (out Address, err error) {
	err = c.Do(ctx, "POST", "addresses/"+esc(source)+"/reveal", nil, struct {
		Name string `json:"name,omitempty"`
	}{name}, "", &out)
	return
}

// Choice is one thing a field of an entry's config can name in the outside
// service: Value is what the field takes (the service's ID), Name what people
// call it there ("" when it has no name), and Private whether the service
// shows it only to some of its people.
type Choice struct {
	Value   string `json:"value"`
	Name    string `json:"name"`
	Private bool   `json:"private"`
}

// Choices is what a field can name, as the service has it now. Truncated says
// the service has more than Items holds.
type Choices struct {
	Items     []Choice `json:"items"`
	Truncated bool     `json:"truncated"`
}

// Choices asks what a field of one of a scope's extension entries can name,
// such as the channels of a slack entry. An empty list says there is nothing:
// when the service refuses or can't be reached, the error's code is the
// extension's own.
func (c *Client) Choices(ctx context.Context, scope, extension, entry, field string) (out Choices, err error) {
	err = c.Do(ctx, "GET", "scopes/"+esc(scope)+"/extensions/"+esc(extension)+"/"+esc(entry)+"/choices/"+esc(field), nil, nil, "", &out)
	return
}

// ProbeRequest is one run of a probe: its arguments, the secrets it is given,
// a name to a reference such as stored:crm_token (never a value), and the
// scope a connection argument is used in.
type ProbeRequest struct {
	Args    map[string]string `json:"args,omitempty"`
	Secrets map[string]string `json:"secrets,omitempty"`
	ScopeID string            `json:"scope_id,omitempty"`
}

// ProbeResult is what a probe found, in a shape of its own, and the command
// it stands for.
type ProbeResult struct {
	Command string          `json:"command,omitempty"`
	Output  json.RawMessage `json:"output"`
}

// RunProbe runs one of the read-only probes the daemon and its extensions
// offer, by full name (mcp.server). A probe that fails is an error with the
// probe's own code. It needs admin.
func (c *Client) RunProbe(ctx context.Context, name string, r ProbeRequest) (out ProbeResult, err error) {
	err = c.Do(ctx, "POST", "probes/"+esc(name), nil, r, "", &out)
	return
}

// SignInRequest starts a sign-in: its kind in full (mcp.server), the kind's
// arguments, the secrets those name, each a reference and never a value, and
// where the service sends the browser back to.
type SignInRequest struct {
	Kind        string            `json:"kind"`
	Args        map[string]string `json:"args,omitempty"`
	Secrets     map[string]string `json:"secrets,omitempty"`
	RedirectURI string            `json:"redirect_uri"`
}

// SignInPage is where the person signs in. The browser comes back to the
// redirect address with State in its query's state, and only whoever started
// the sign-in may complete it.
type SignInPage struct {
	Name      string    `json:"name"`
	URL       string    `json:"url"`
	State     string    `json:"state"`
	ExpiresAt time.Time `json:"expires_at"`
}

// SignIn is a sign-in an extension keeps, under the stored secret Name. State
// is pending, signed_in or ended, when somebody has to sign in again and
// Reason says why.
type SignIn struct {
	Name       string      `json:"name"`
	Kind       string      `json:"kind"`
	Service    string      `json:"service"`
	State      string      `json:"state"`
	Reason     string      `json:"reason,omitempty"`
	SignedInAt *time.Time  `json:"signed_in_at,omitempty"`
	SignedInBy string      `json:"signed_in_by,omitempty"`
	Reference  string      `json:"reference"`
	UsedBy     []SecretUse `json:"used_by"`
}

type SignIns struct {
	SignIns []SignIn `json:"sign_ins"`
}

// StartSignIn begins a person's sign-in to an outside service for an extension
// to act with, kept as the stored secret name. One of that name is signed in
// to again. Every sign-in call needs admin.
func (c *Client) StartSignIn(ctx context.Context, name string, r SignInRequest) (out SignInPage, err error) {
	err = c.Do(ctx, "POST", "sign-ins/"+esc(name), nil, r, "", &out)
	return
}

// CompleteSignIn passes on the query string the browser came back with.
func (c *Client) CompleteSignIn(ctx context.Context, name, query string) (out SignIn, err error) {
	err = c.Do(ctx, "POST", "sign-ins/"+esc(name)+"/complete", nil, struct {
		Query string `json:"query"`
	}{query}, "", &out)
	return
}

// SignIns lists the sign-ins the extensions keep.
func (c *Client) SignIns(ctx context.Context) (out SignIns, err error) {
	err = c.Do(ctx, "GET", "sign-ins", nil, nil, "", &out)
	return
}

// ForgetSignIn revokes a sign-in where its service allows that, and removes
// it. It is refused while the active config reads it.
func (c *Client) ForgetSignIn(ctx context.Context, name string) error {
	return c.Do(ctx, "DELETE", "sign-ins/"+esc(name), nil, nil, "", nil)
}

// AttachSpec is the local command that attaches to a Work's session.
type AttachSpec struct {
	WorkID   string   `json:"work_id"`
	Executor string   `json:"executor"`
	Argv     []string `json:"argv"`
	Dir      string   `json:"dir,omitempty"`
}

// AttachWork returns the attach command for held Work.
func (c *Client) AttachWork(ctx context.Context, id, key string) (out AttachSpec, err error) {
	err = c.Do(ctx, "POST", "work/"+esc(id)+"/attach", nil, struct{}{}, key, &out)
	return
}

// Continuity is what a Work's executor keeps for it between attempts, such
// as its conversation: each output at most the tail asked for.
type Continuity struct {
	WorkID   string       `json:"work_id"`
	Executor string       `json:"executor"`
	Outputs  []LiveOutput `json:"outputs"`
}

// WorkContinuity returns what the executor of the Work's latest attempt
// keeps for it, each output at most its last tail bytes (the server's
// default when tail is not positive). It answers 409 no_continuity when
// nothing is kept, and 422 continuity_unsupported when the executor doesn't
// show it.
func (c *Client) WorkContinuity(ctx context.Context, id string, tail int64) (out Continuity, err error) {
	q := url.Values{}
	if tail > 0 {
		q.Set("tail", strconv.FormatInt(tail, 10))
	}
	err = c.Do(ctx, "GET", "work/"+esc(id)+"/continuity", q, nil, "", &out)
	return
}

// ClearContinuity discards it, so the Work's next attempt starts as its
// first did. It is refused while an attempt is pending or running.
func (c *Client) ClearContinuity(ctx context.Context, id, revision, reason, key string) (out ControlResult, err error) {
	err = c.Do(ctx, "POST", "work/"+esc(id)+"/clear-continuity", nil, controlRequest{revision, reason}, key, &out)
	return
}

// EraseWork erases every word and file the daemon holds for ended Work, and
// keeps its records: IDs, times, states and usage. It can't be undone. With
// shared it erases the Events that other Work holds too; without it, Work with
// any is refused (409 events_shared) and nothing changes. The answer may say it
// is still going, and the daemon finishes it by itself. Erasing twice is no
// error.
func (c *Client) EraseWork(ctx context.Context, id string, shared bool) (out ErasedWork, err error) {
	err = c.Do(ctx, "POST", "work/"+esc(id)+"/erase", nil, struct {
		Shared bool `json:"shared"`
	}{shared}, "", &out)
	return
}

// ContainerAttachment is an attach container the daemon made: its
// reference, and the argv and environment that start it attached.
type ContainerAttachment struct {
	Ref  string   `json:"ref"`
	Argv []string `json:"argv"`
	Env  []string `json:"env,omitempty"`
}

// ContainerAttach makes an attach container for held Work whose session
// ran in a container.
func (c *Client) ContainerAttach(ctx context.Context, id, key string) (out ContainerAttachment, err error) {
	err = c.Do(ctx, "POST", "work/"+esc(id)+"/container-attach", nil, struct{}{}, key, &out)
	return
}

// ContainerDetach removes one of the Work's attach containers.
func (c *Client) ContainerDetach(ctx context.Context, id, ref, key string) error {
	return c.Do(ctx, "POST", "work/"+esc(id)+"/container-detach", nil, struct {
		Ref string `json:"ref"`
	}{ref}, key, nil)
}

// ReconcileResult names the ingress sources made due.
type ReconcileResult struct {
	EventID string   `json:"event_id"`
	ScopeID string   `json:"scope_id"`
	Sources []string `json:"sources"`
}

// ReconcileScope requests an immediate reconcile of a scope's sources.
func (c *Client) ReconcileScope(ctx context.Context, id, revision, key string) (out ReconcileResult, err error) {
	body := struct {
		ExpectedRevision string `json:"expected_revision"`
	}{revision}
	err = c.Do(ctx, "POST", "scopes/"+esc(id)+"/reconcile", nil, body, key, &out)
	return
}

type WakeRequest struct {
	ExpectedRevision string   `json:"expected_revision"`
	Type             string   `json:"type"`
	DeliveryID       string   `json:"delivery_id"`
	Data             *Payload `json:"data,omitempty"`
	CorrelationKey   *Key     `json:"correlation_key"`
}
type WakeResult struct {
	Event   Event `json:"event"`
	Matched bool  `json:"matched"`
}

func (c *Client) Wake(ctx context.Context, id string, r WakeRequest, key string) (out WakeResult, err error) {
	err = c.Do(ctx, "POST", "work/"+esc(id)+"/wake", nil, r, key, &out)
	return
}

type ConfigValidation struct {
	Valid         bool            `json:"valid"`
	CandidateHash string          `json:"candidate_hash"`
	Config        json.RawMessage `json:"config"`
	// EndsWork is the unfinished Work applying the config ends, because it
	// moves the entry each came from to another scope.
	EndsWork []EndedWork `json:"ends_work,omitempty"`
	// UnheardWork is the unfinished Work that goes on but no longer hears
	// about something it follows, because the same move takes its news to
	// another scope. Each is told.
	UnheardWork []UnheardWork `json:"unheard_work,omitempty"`
}

// EndedWork is one Work an apply would end, and the source it came from.
type EndedWork struct {
	WorkID  string `json:"work_id"`
	ScopeID string `json:"scope_id"`
	Source  string `json:"source"`
}

// UnheardWork is one Work that an apply leaves without news it follows, and the
// source that gave it.
type UnheardWork struct {
	WorkID  string `json:"work_id"`
	ScopeID string `json:"scope_id"`
	Source  string `json:"source"`
}
type ConfigApplied struct {
	Generation string `json:"generation"`
	Hash       string `json:"hash"`
}

// Config is the active generation's wiring: each scope's extensions,
// routes and bindings, and the connections they use.
type Config struct {
	Generation  string             `json:"generation"`
	Hash        string             `json:"hash"`
	Connections []ConfigConnection `json:"connections"`
	Scopes      []ConfigScope      `json:"scopes"`
}
type ConfigConnection struct {
	ID   string `json:"id"`
	Type string `json:"type"`
}
type ConfigScope struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	ParentID string `json:"parent_id,omitempty"`
	Enabled  bool   `json:"enabled"`
	// Source is the included folder the scope comes from, or "" for the
	// config file's own scopes.
	Source string `json:"source,omitempty"`
	// Authorization is the scope's effective ceiling.
	Authorization ConfigAuthorization `json:"authorization"`
	Extensions    []ConfigExtension   `json:"extensions"`
	Routes        []ConfigRoute       `json:"routes"`
	Bindings      []ConfigBinding     `json:"bindings"`
}

// ConfigRoute is a route with, when its handler says, which events it takes.
type ConfigRoute struct {
	Route
	Detail string `json:"detail,omitempty"`
}

// ConfigExtension is an extension a scope runs; Ingress ones bring events in.
type ConfigExtension struct {
	Name       string        `json:"name"`
	Type       string        `json:"type"`
	Connection string        `json:"connection,omitempty"`
	Ingress    bool          `json:"ingress"`
	Entries    []ConfigEntry `json:"entries,omitempty"`
	// Settings is the entry's config through its type's allowlist.
	Settings []ConfigSetting `json:"settings"`
}

// ConfigSetting is one config field. A field its type declares safe to show
// carries its effective Value (a string, bool, number or list of strings,
// defaults included); any other field present is listed by name with Set
// alone, its value never shown.
type ConfigSetting struct {
	Name  string `json:"name"`
	Value any    `json:"value,omitempty"`
	Set   bool   `json:"set,omitempty"`
}

// ConfigAuthorization is a scope's authorization ceiling: the connections,
// toolbelt operations and other scopes its bindings may be granted.
type ConfigAuthorization struct {
	Connections []string `json:"connections"`
	Operations  []string `json:"operations"`
	ReadScopes  []string `json:"read_scopes"`
	FileScopes  []string `json:"file_scopes,omitempty"`
}

// ConfigEntry is one thing an extension entry sets up, such as a scheduled
// job and when it runs.
type ConfigEntry struct {
	Name   string `json:"name"`
	Detail string `json:"detail,omitempty"`
}

// ConfigBinding names an executor and the connection and resource it uses,
// the capabilities it requires and the operations it is granted, with its
// executor config (Settings) and resource config (ResourceSettings) through
// their types' allowlists.
type ConfigBinding struct {
	Name             string          `json:"name"`
	Executor         string          `json:"executor"`
	Connection       string          `json:"connection,omitempty"`
	Requires         Requires        `json:"requires"`
	Operations       []string        `json:"operations"`
	Settings         []ConfigSetting `json:"settings"`
	Resource         string          `json:"resource,omitempty"`
	ResourceSettings []ConfigSetting `json:"resource_settings,omitempty"`
	// Grants are what the binding offers a Work beyond its operations,
	// which the Work opts into when it is created.
	Grants []ConfigGrant `json:"grants,omitempty"`
}

// ConfigGrant is one grant a binding offers.
type ConfigGrant struct {
	Name       string   `json:"name"`
	Label      string   `json:"label,omitempty"`
	Operations []string `json:"operations"`
}

func (c *Client) Config(ctx context.Context) (Config, error) {
	return get[Config](c, ctx, "config")
}

// ConfigExport is the active generation as config file text, with secret
// references as reference text.
type ConfigExport struct {
	Generation string `json:"generation"`
	Hash       string `json:"hash"`
	// Path is the config file the daemon saves applied generations to.
	Path       string `json:"path"`
	ConfigText string `json:"config_text"`
}

// ExportConfig reads the active generation as config file text. It needs
// the admin role.
func (c *Client) ExportConfig(ctx context.Context) (ConfigExport, error) {
	return get[ConfigExport](c, ctx, "config/export")
}
func (c *Client) ValidateConfig(ctx context.Context, config json.RawMessage) (out ConfigValidation, err error) {
	err = c.Do(ctx, "POST", "config/validate", nil, map[string]json.RawMessage{"config": config}, "", &out)
	return
}
func (c *Client) ApplyConfig(ctx context.Context, config json.RawMessage, hash, generation, key string) (out ConfigApplied, err error) {
	err = c.Do(ctx, "POST", "config/apply", nil, map[string]any{"config": config, "candidate_hash": hash, "expected_generation": generation}, key, &out)
	return
}

// ApplyConfigText applies config file text as given: the daemon validates
// it parsed and saves it byte for byte, keeping its layout and key order.
func (c *Client) ApplyConfigText(ctx context.Context, text []byte, hash, generation, key string) (out ConfigApplied, err error) {
	err = c.Do(ctx, "POST", "config/apply", nil, map[string]any{"config_text": string(text), "candidate_hash": hash, "expected_generation": generation}, key, &out)
	return
}

// Include is a submitted include's fragment: the scope the config file
// attaches it under, its text as ApplyFragmentText takes it back, and its
// hash, which an apply names as the fragment it replaces.
type Include struct {
	Name         string `json:"name"`
	Parent       string `json:"parent"`
	Generation   string `json:"generation"`
	Hash         string `json:"hash"`
	FragmentText string `json:"fragment_text"`
}

// FragmentApplied is the generation a fragment apply published and the
// include's new fragment hash.
type FragmentApplied struct {
	Generation string `json:"generation"`
	Hash       string `json:"hash"`
}

// Include reads the submitted include name. It needs view covering the
// include's parent.
func (c *Client) Include(ctx context.Context, name string) (Include, error) {
	return get[Include](c, ctx, "config/includes/"+esc(name))
}

// FragmentValidation is a fragment that validated.
type FragmentValidation struct {
	Valid bool `json:"valid"`
	// EndsWork is the unfinished Work applying the fragment ends, because it
	// moves the entry each came from to another scope: only the Work in
	// scopes the caller may read.
	EndsWork []EndedWork `json:"ends_work,omitempty"`
	// UnheardWork is the unfinished Work that goes on but no longer hears
	// about something it follows, because the same move takes its news to
	// another scope. Each is told.
	UnheardWork []UnheardWork `json:"unheard_work,omitempty"`
}

// ValidateFragmentText checks fragment text as applying it to the submitted
// include name would, and changes nothing. It needs configure covering the
// include's parent. A daemon older than it answers 404 not_found.
func (c *Client) ValidateFragmentText(ctx context.Context, name string, text []byte) (out FragmentValidation, err error) {
	err = c.Do(ctx, "POST", "config/includes/"+esc(name)+"/validate", nil, map[string]any{"fragment_text": string(text)}, "", &out)
	return
}

// ApplyFragmentText applies fragment text to the submitted include name,
// over expected, the hash of the fragment it replaces. It needs configure
// covering the include's parent.
func (c *Client) ApplyFragmentText(ctx context.Context, name string, text []byte, expected, key string) (out FragmentApplied, err error) {
	err = c.Do(ctx, "POST", "config/includes/"+esc(name)+"/apply", nil, map[string]any{"fragment_text": string(text), "expected_hash": expected}, key, &out)
	return
}

// ConfigCandidate is what a Work proposes for the operator (a setup
// session's change set): its changes for review and, once those approved
// make a config to apply, its text with its base generation and hash.
type ConfigCandidate struct {
	// ConfigText and CandidateHash are there only for a caller with the
	// admin role, who is the one who can apply them; empty for any other.
	ConfigText     string            `json:"config_text"`
	BaseGeneration string            `json:"base_generation"`
	CandidateHash  string            `json:"candidate_hash"`
	Changes        []CandidateChange `json:"changes"`
	// Ready says the approved changes make a config an admin can apply,
	// whoever asks. A daemon too old to send it leaves it false, and sends
	// everyone the hash.
	Ready bool `json:"ready"`
	// EndsWork is the unfinished Work applying the config ends, for a caller
	// who may apply it.
	EndsWork []EndedWork `json:"ends_work,omitempty"`
	// UnheardWork is the unfinished Work that goes on but no longer hears
	// about something it follows, because the same move takes its news to
	// another scope. Each is told.
	UnheardWork []UnheardWork `json:"unheard_work,omitempty"`
	// ApproveAll and Validate are the IDs of the owning extension's
	// actions on the Work that approve every open change and validate the
	// approved ones, when offered.
	ApproveAll string `json:"approve_all"`
	Validate   string `json:"validate"`
}

// CandidateChange is one proposed change, decided as a whole: Title says
// what it does and Why why, and Edits are all of its edits. Op, Pointer,
// Before and After repeat the edit of a change of one, and are empty for a
// change of several; a daemon too old to send Edits sends only those.
// Approve and Reject are the IDs of the actions that decide it.
type CandidateChange struct {
	ID       string          `json:"id"`
	Op       string          `json:"op"`
	Pointer  string          `json:"pointer"`
	State    string          `json:"state"`
	Title    string          `json:"title"`
	Why      string          `json:"why"`
	Before   json.RawMessage `json:"before"`
	After    json.RawMessage `json:"after"`
	Edits    []CandidateEdit `json:"edits"`
	Problems []string        `json:"problems"`
	Approve  string          `json:"approve"`
	Reject   string          `json:"reject"`
}

// CandidateEdit is one edit of a change: Before and After are redacted JSON
// values, absent when there is none.
type CandidateEdit struct {
	Op      string          `json:"op"`
	Pointer string          `json:"pointer"`
	Before  json.RawMessage `json:"before"`
	After   json.RawMessage `json:"after"`
}

// AllEdits are the change's edits, from any daemon.
func (c CandidateChange) AllEdits() []CandidateEdit {
	if len(c.Edits) > 0 {
		return c.Edits
	}
	return []CandidateEdit{{Op: c.Op, Pointer: c.Pointer, Before: c.Before, After: c.After}}
}

// WorkConfigCandidate reads what a Work proposes.
func (c *Client) WorkConfigCandidate(ctx context.Context, work string) (out ConfigCandidate, err error) {
	err = c.Do(ctx, "GET", "work/"+esc(work)+"/config-candidate", nil, nil, "", &out)
	return
}

// ExtensionPage is a page an extension contributes to the web view: a
// session of WorkKind started by Start on a scope with an Entry, its message
// box sending the first of Compose offered, and the grants of Route's
// binding to turn on at the start. ProposesConfig says those sessions can
// propose configuration for an operator to review and apply; a daemon too old
// to say leaves it false.
type ExtensionPage struct {
	Extension      string   `json:"extension"`
	ID             string   `json:"id"`
	Title          string   `json:"title"`
	Summary        string   `json:"summary"`
	Entry          string   `json:"entry"`
	WorkKind       string   `json:"work_kind"`
	Start          string   `json:"start"`
	Compose        []string `json:"compose"`
	Route          string   `json:"route"`
	ProposesConfig bool     `json:"proposes_config"`
}

// Pages lists the pages extensions contribute.
func (c *Client) Pages(ctx context.Context) ([]ExtensionPage, error) {
	var out struct {
		Pages []ExtensionPage `json:"pages"`
	}
	err := c.Do(ctx, "GET", "pages", nil, nil, "", &out)
	return out.Pages, err
}

// ExtensionTitle is an installed extension package: its name, display
// name and version, and whether the daemon is running it (it runs the
// packages its configuration uses).
type ExtensionTitle struct {
	Name    string `json:"name"`
	Title   string `json:"title"`
	Version string `json:"version,omitempty"`
	Running bool   `json:"running"`
}

// Extensions lists the installed extension packages.
func (c *Client) Extensions(ctx context.Context) ([]ExtensionTitle, error) {
	var out struct {
		Extensions []ExtensionTitle `json:"extensions"`
	}
	err := c.Do(ctx, "GET", "extensions", nil, nil, "", &out)
	return out.Extensions, err
}

// Rotate returns the one-time replacement credential.
func (c *Client) Rotate(ctx context.Context, expectedTokenID string) (out TokenFile, err error) {
	err = c.Do(ctx, "POST", "auth/rotate", nil, map[string]string{"expected_token_id": expectedTokenID}, "", &out)
	return
}

// Operator is one operator credential: whose it is, and whether it is
// still active. It never carries the token.
type Operator struct {
	Name string `json:"name"`
	// Role is the operator's daemon-wide role, empty when it holds only
	// Grants.
	Role string `json:"role"`
	// Grants are its roles at scopes, each covering the scope's subtree.
	Grants []Grant `json:"grants,omitempty"`
	// ActFor is the kind of subject the credential may act for, empty for
	// none.
	ActFor    string `json:"act_for,omitempty"`
	TokenID   string `json:"token_id"`
	CreatedAt string `json:"created_at"`
	RevokedAt string `json:"revoked_at,omitempty"`
	// ExpiresAt is when an expiring credential stops authenticating;
	// empty never expires.
	ExpiresAt string `json:"expires_at,omitempty"`
	// ForHost says the credential is the daemon's own or its host's, not
	// one given to a person.
	ForHost bool `json:"for_host,omitempty"`
}

// Operators lists every operator credential, active or revoked.
func (c *Client) Operators(ctx context.Context) ([]Operator, error) {
	var out struct {
		Operators []Operator `json:"operators"`
	}
	err := c.Do(ctx, "GET", "auth/operators", nil, nil, "", &out)
	return out.Operators, err
}

// AddOperator issues a credential for the named operator with role
// (admin, operate or view), returned once. It never expires; see
// AddExpiringOperator.
func (c *Client) AddOperator(ctx context.Context, name, role string) (TokenFile, error) {
	out, err := c.AddExpiringOperator(ctx, name, role, "")
	return out.TokenFile, err
}

// IssuedOperator is a credential AddExpiringOperator issued: the token,
// returned once, and when it expires (empty when it never does).
type IssuedOperator struct {
	TokenFile
	ExpiresAt string `json:"expires_at,omitempty"`
}

// Grant is a role (view or operate) at a scope: it covers that scope and
// every scope beneath it. Admin is only ever daemon-wide.
type Grant struct {
	Scope string `json:"scope"`
	Role  string `json:"role"`
}

// OperatorRequest is a credential to issue: a name, a daemon-wide Role,
// Grants at scopes, or both (Role may be empty when Grants are given),
// and a TTL (a Go duration such as "8h"; empty never expires).
type OperatorRequest struct {
	Name   string  `json:"name"`
	Role   string  `json:"role,omitempty"`
	Grants []Grant `json:"grants,omitempty"`
	TTL    string  `json:"ttl,omitempty"`
	// ActFor lets the credential act for subjects of this one kind
	// (WithSubject); "operator" trusts it to assert operator identities.
	ActFor string `json:"act_for,omitempty"`
	// ForHost marks a credential the daemon's host makes for its own use,
	// which lists tell apart from people's. It changes nothing it may do.
	ForHost bool `json:"for_host,omitempty"`
}

// IssueOperator issues the credential req describes, returned once.
func (c *Client) IssueOperator(ctx context.Context, req OperatorRequest) (out IssuedOperator, err error) {
	err = c.Do(ctx, "POST", "auth/operators", nil, req, "", &out)
	return
}

// AddExpiringOperator issues a credential for the named operator with role
// that stops authenticating ttl (a Go duration such as "8h") after the
// daemon issues it, returned once. An empty ttl never expires. A name may
// hold any number of expiring credentials at once, beside at most one that
// never expires.
func (c *Client) AddExpiringOperator(ctx context.Context, name, role, ttl string) (out IssuedOperator, err error) {
	return c.IssueOperator(ctx, OperatorRequest{Name: name, Role: role, TTL: ttl})
}

// Issuer is a trusted identity provider issuer: the credential verifier
// type that checks its credentials, that verifier's config, and the table
// mapping its groups to roles (admin, operate or view). Its credentials
// are recorded as operator:<id>:<subject>.
type Issuer struct {
	ID     string            `json:"id"`
	Type   string            `json:"type"`
	Config json.RawMessage   `json:"config"`
	Groups map[string]string `json:"groups"`
	// Grants give a group's members a role (view or operate) at a scope's
	// subtree, beside the daemon-wide role Groups gives.
	Grants    []GroupGrant `json:"grants,omitempty"`
	CreatedAt string       `json:"created_at,omitempty"`
	UpdatedAt string       `json:"updated_at,omitempty"`
}

// Issuers lists the trusted issuers.
func (c *Client) Issuers(ctx context.Context) ([]Issuer, error) {
	var out struct {
		Issuers []Issuer `json:"issuers"`
	}
	err := c.Do(ctx, "GET", "auth/issuers", nil, nil, "", &out)
	return out.Issuers, err
}

// SetIssuer trusts an issuer, or replaces its type, config and group
// table (admin).
func (c *Client) SetIssuer(ctx context.Context, id, typ string, config json.RawMessage, groups map[string]string) (out Issuer, err error) {
	return c.PutIssuer(ctx, Issuer{ID: id, Type: typ, Config: config, Groups: groups})
}

// GroupGrant is one row of an issuer's scoped group table: members of
// Group hold Role (view or operate) at Scope's subtree.
type GroupGrant struct {
	Group string `json:"group"`
	Scope string `json:"scope"`
	Role  string `json:"role"`
}

// PutIssuer trusts the issuer in, or replaces its type, config, group
// table and grants (admin).
func (c *Client) PutIssuer(ctx context.Context, in Issuer) (out Issuer, err error) {
	body := map[string]any{"type": in.Type, "config": in.Config, "groups": in.Groups}
	if len(in.Grants) > 0 {
		body["grants"] = in.Grants
	}
	err = c.Do(ctx, "PUT", "auth/issuers/"+esc(in.ID), nil, body, "", &out)
	return
}

// DeleteIssuer stops trusting an issuer (admin).
func (c *Client) DeleteIssuer(ctx context.Context, id string) error {
	return c.Do(ctx, "DELETE", "auth/issuers/"+esc(id), nil, nil, "", nil)
}

// Secret is one name in the daemon's secret store: where it is stored, the
// reference a config reads it with, whether it resolves now (else its
// failure code) and the pointers in the active config that read it. It
// never carries the value.
type Secret struct {
	Name         string   `json:"name"`
	Store        string   `json:"store"`
	Reference    string   `json:"reference"`
	Resolves     bool     `json:"resolves"`
	Failure      string   `json:"failure,omitempty"`
	ReferencedBy []string `json:"referenced_by"`
	// UsedBy is what each of ReferencedBy belongs to; an older daemon
	// leaves it out.
	UsedBy []SecretUse `json:"used_by,omitempty"`
	// Removable says DELETE /secrets/{name} removes it: a name the store
	// holds, not a reference the config makes to a value it never stored.
	Removable bool `json:"removable"`
	// KeptBy is the extension that keeps it itself, as part of a sign-in.
	KeptBy string `json:"kept_by,omitempty"`
}

// SecretUse is one reference to a secret in the active config: the
// connection or scope (Kind, ID and Name) whose secret_refs reads it as
// Secret. Kind is empty for a reference that is neither's.
type SecretUse struct {
	Pointer string `json:"pointer"`
	Kind    string `json:"kind,omitempty"`
	ID      string `json:"id,omitempty"`
	Name    string `json:"name,omitempty"`
	Secret  string `json:"secret,omitempty"`
}

// SecretListing is GET /secrets: the names, and the store a write that
// names none goes to (settings.secret_store's scheme, "" for the keyring
// with the file as fallback).
type SecretListing struct {
	Secrets      []Secret `json:"secrets"`
	DefaultStore string   `json:"default_store"`
}

// StoredSecret is where PUT /secrets/{name} stored a value.
type StoredSecret struct {
	Name      string `json:"name"`
	Store     string `json:"store"`
	Reference string `json:"reference"`
	FellBack  bool   `json:"fell_back"`
}

// AuditPage is one page of the audit ledger: its records in sequence order,
// and the sequence to ask after for the next page (the last record's, or
// the after asked with when there are none yet).
type AuditPage struct {
	Records   []domain.AuditRecord
	NextAfter uint64
}

// Audit reads the audit ledger (admin) exclusively after the sequence
// after, at most limit records (0 for the most a page holds, 1000). An
// exporter streams it by asking again after NextAfter, holding the last
// sequence and hash it has, and checks each page continues the chain with
// domain.VerifyAuditChain before it ships it, so a gap or a rewritten record
// is caught where it is read.
func (c *Client) Audit(ctx context.Context, after uint64, limit int) (AuditPage, error) {
	q := url.Values{"after": {strconv.FormatUint(after, 10)}}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	var out struct {
		Records []struct {
			Sequence string            `json:"sequence"`
			At       string            `json:"at"`
			Actor    string            `json:"actor"`
			Via      string            `json:"via"`
			Action   string            `json:"action"`
			Target   string            `json:"target"`
			Outcome  string            `json:"outcome"`
			EventID  string            `json:"event_id"`
			Detail   map[string]string `json:"detail"`
			Prev     string            `json:"prev"`
			Hash     string            `json:"hash"`
		} `json:"records"`
		NextAfter string `json:"next_after"`
	}
	if err := c.Do(ctx, "GET", "audit", q, nil, "", &out); err != nil {
		return AuditPage{}, err
	}
	page := AuditPage{Records: make([]domain.AuditRecord, 0, len(out.Records))}
	var err error
	if page.NextAfter, err = strconv.ParseUint(out.NextAfter, 10, 64); err != nil {
		return AuditPage{}, fmt.Errorf("audit: next_after %q: %w", out.NextAfter, err)
	}
	for _, r := range out.Records {
		seq, err := strconv.ParseUint(r.Sequence, 10, 64)
		if err != nil {
			return AuditPage{}, fmt.Errorf("audit: sequence %q: %w", r.Sequence, err)
		}
		at, err := time.Parse(time.RFC3339Nano, r.At)
		if err != nil {
			return AuditPage{}, fmt.Errorf("audit: record %d time %q: %w", seq, r.At, err)
		}
		page.Records = append(page.Records, domain.AuditRecord{Sequence: seq, At: at, Actor: r.Actor, Via: r.Via, Action: r.Action, Target: r.Target, Outcome: r.Outcome, EventID: domain.ID(r.EventID), Detail: r.Detail, Prev: r.Prev, Hash: r.Hash})
	}
	return page, nil
}

// Secrets lists the names in the daemon's secret store (admin).
func (c *Client) Secrets(ctx context.Context) ([]Secret, error) {
	out, err := c.SecretListing(ctx)
	return out.Secrets, err
}

// SecretListing lists the daemon's secrets with its default store (admin).
func (c *Client) SecretListing(ctx context.Context) (SecretListing, error) {
	var out SecretListing
	err := c.Do(ctx, "GET", "secrets", nil, nil, "", &out)
	return out, err
}

// SetSecret stores or replaces a value in the daemon's secret store (admin):
// store is "keyring", "file", a writable provider scheme, or "" for the
// daemon's default (settings.secret_store, else the keyring with the file
// as fallback).
func (c *Client) SetSecret(ctx context.Context, name, value, store string) (out StoredSecret, err error) {
	body := map[string]string{"value": value}
	if store != "" {
		body["store"] = store
	}
	err = c.Do(ctx, "PUT", "secrets/"+esc(name), nil, body, "", &out)
	return
}

// DeleteSecret removes a name from the daemon's secret store (admin),
// refused (409 secret_in_use) while the active config reads it.
func (c *Client) DeleteSecret(ctx context.Context, name string) error {
	return c.Do(ctx, "DELETE", "secrets/"+esc(name), nil, nil, "", nil)
}

// RefreshSecret tells the daemon that name was changed in the keyring or the
// secrets file other than through it (admin), so that it reads the value
// afresh instead of answering with one it holds.
func (c *Client) RefreshSecret(ctx context.Context, name string) error {
	return c.Do(ctx, "POST", "secrets/"+esc(name)+"/refresh", nil, struct{}{}, "", nil)
}

type Revocation struct {
	TokenID   string `json:"token_id"`
	RevokedAt string `json:"revoked_at"`
}

func (c *Client) Revoke(ctx context.Context, tokenID, reason, key string) (out Revocation, err error) {
	err = c.Do(ctx, "POST", "auth/revoke", nil, map[string]string{"token_id": tokenID, "reason": reason}, key, &out)
	return
}

// ToolCall is the execution toolbelt request; input is operation-specific JSON.
type ToolCall struct {
	Operation   string          `json:"operation"`
	Input       json.RawMessage `json:"input,omitempty"`
	RequestID   string          `json:"request_id,omitempty"`
	ScopeID     string          `json:"scope_id,omitempty"`
	WorkID      string          `json:"work_id,omitempty"`
	ExecutionID string          `json:"execution_id,omitempty"`
	// Retry says an earlier try of this same call, made without a request
	// ID, broke off unanswered (ErrInterrupted), so it may have been carried
	// out. The host makes the call only where that can't do it twice, and
	// otherwise refuses it as extension.CodeCallInterrupted.
	Retry bool `json:"retry,omitempty"`
}
type ToolResult struct {
	Event   *Event   `json:"event,omitempty"`
	Work    *Work    `json:"work,omitempty"`
	Wait    *Wait    `json:"wait,omitempty"`
	Context *Payload `json:"context,omitempty"`
	Output  *Payload `json:"output,omitempty"`
}

func (c *Client) ToolbeltCall(ctx context.Context, call ToolCall) (out ToolResult, err error) {
	err = c.Do(ctx, "POST", "toolbelt/call", nil, call, "", &out)
	return
}

// ToolbeltFile is a file the host holds for the execution: one it sent
// (PutToolbeltFile), named in a call's input as `file`, or one an operation
// handed back in an open-conduit.toolbelt.file.v1 output.
type ToolbeltFile struct {
	ID        string `json:"id"`
	Size      int64  `json:"size"`
	MediaType string `json:"media_type,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
	Name      string `json:"name,omitempty"`
}

// PutToolbeltFile sends content to the host as a file the execution holds
// (POST /v1/toolbelt/files), streamed rather than read whole, and answers
// the File to name in a call's input. size is the content's length, or -1
// when it isn't known.
func (c *Client) PutToolbeltFile(ctx context.Context, name, mediaType string, content io.Reader, size int64) (out ToolbeltFile, err error) {
	u := c.base + "toolbelt/files?" + url.Values{"name": {name}}.Encode()
	req, err := http.NewRequestWithContext(ctx, "POST", u, content)
	if err != nil {
		return out, err
	}
	if size >= 0 {
		req.ContentLength = size
	}
	authorize(req, c.token)
	if mediaType == "" {
		mediaType = "application/octet-stream"
	}
	req.Header.Set("Content-Type", mediaType)
	resp, err := c.http.Do(req)
	if err != nil {
		return out, transportError(ctx, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return out, transportError(ctx, err)
	}
	if resp.StatusCode >= 400 {
		return out, responseError(resp.StatusCode, data)
	}
	var env struct {
		Data struct {
			File ToolbeltFile `json:"file"`
		} `json:"data"`
	}
	if err = json.Unmarshal(data, &env); err != nil {
		return out, err
	}
	return env.Data.File, nil
}

// OpenToolbeltFile streams a file the execution holds (GET
// /v1/toolbelt/files/{id}). A transfer cut short, or content that fails the
// host's digest check, ends in an error rather than io.EOF.
func (c *Client) OpenToolbeltFile(ctx context.Context, id string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", c.base+"toolbelt/files/"+esc(id), nil)
	if err != nil {
		return nil, err
	}
	authorize(req, c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, transportError(ctx, err)
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return nil, transportError(ctx, err)
		}
		return nil, responseError(resp.StatusCode, data)
	}
	return resp.Body, nil
}

// ToolbeltGuidance is the agent guidance of the operations the execution's
// token is granted, one Markdown piece per operation that has some.
func (c *Client) ToolbeltGuidance(ctx context.Context) ([]string, error) {
	g, err := c.ToolbeltGuide(ctx)
	return g.Guidance, err
}

// ToolbeltGuide is what the execution's token is granted, told to an
// agent: the operations' guidance, each operation's summary and input, and
// the name of every operation it may call.
type ToolbeltGuide struct {
	Guidance []string `json:"guidance"`
	// Operations are the granted operations that declare a summary, an
	// input or what they answer, in grant order (an older daemon sends none).
	Operations []OperationDoc `json:"operations"`
	// Granted names every operation the token is granted, builtins
	// (read_context, emit, wait, …) included and described or not, in grant
	// order. Nil from an older daemon, which sends none.
	Granted []string `json:"granted"`
}

// OperationDoc is one granted operation's one-line summary, the JSON Schema
// of its input's data, and the Event types a call of it answers
// (extension.Operation.Answers; an older daemon sends none).
type OperationDoc struct {
	Name    string          `json:"name"`
	Summary string          `json:"summary,omitempty"`
	Input   json.RawMessage `json:"input,omitempty"`
	Answers []string        `json:"answers,omitempty"`
}

// ToolbeltGuide is the agent guidance, summaries and inputs of the
// operations the execution's token is granted.
func (c *Client) ToolbeltGuide(ctx context.Context) (ToolbeltGuide, error) {
	var out ToolbeltGuide
	err := c.Do(ctx, "GET", "toolbelt/guidance", nil, nil, "", &out)
	return out, err
}

// ToolbeltServing names the operations the execution's token is granted
// that serve capability (extension.Operation.Serves), in grant order.
func (c *Client) ToolbeltServing(ctx context.Context, capability string) ([]string, error) {
	var out struct {
		Operations []string `json:"operations"`
	}
	err := c.Do(ctx, "GET", "toolbelt/serving", url.Values{"capability": {capability}}, nil, "", &out)
	return out.Operations, err
}

// GitSession is one git command's way to a repository through the
// toolbelt's git transport: the host signs its requests in, and the
// credential stays with the host.
type GitSession struct {
	Session   string `json:"session"`
	ExpiresAt string `json:"expires_at"`
}

// GitSessionOpen opens a session for git's command on a repository, by its
// https URL or an SSH address extension.ParseGitSSHAddress reads. The host asks
// the operations serving git.credential for it (and any gate on them); an Error
// with code git_no_credential says none gives one, and why, and
// git_sign_in_held that a gate holds the sign-in.
func (c *Client) GitSessionOpen(ctx context.Context, repository string) (GitSession, error) {
	var out GitSession
	err := c.Do(ctx, "POST", "toolbelt/git", nil, map[string]string{"url": repository}, "", &out)
	return out, err
}

// GitSessionEnd ends a session once git's command is done with it.
func (c *Client) GitSessionEnd(ctx context.Context, session string) error {
	return c.Do(ctx, "DELETE", "toolbelt/git/"+esc(session), nil, nil, "", nil)
}

// GitAdvertise is the repository's advertisement for service
// (git-upload-pack or git-receive-pack), as its info/refs serves it;
// protocol is the Git-Protocol header to send ("" for none).
func (c *Client) GitAdvertise(ctx context.Context, session, service, protocol string) (io.ReadCloser, error) {
	return c.gitStream(ctx, http.MethodGet, session, service, protocol, nil)
}

// GitExchange sends one of git's requests for service and streams back the
// repository's answer. The body is held back until the host asks for it, so a
// host that refuses the request has read none of it and it can be sent again.
func (c *Client) GitExchange(ctx context.Context, session, service, protocol string, body io.Reader) (io.ReadCloser, error) {
	return c.gitStream(ctx, http.MethodPost, session, service, protocol, body)
}

func (c *Client) gitStream(ctx context.Context, method, session, service, protocol string, body io.Reader) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+"toolbelt/git/"+esc(session)+"/"+esc(service), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if protocol != "" {
		req.Header.Set("Git-Protocol", protocol)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/x-"+service+"-request")
		req.Header.Set("Expect", "100-continue")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, transportError(ctx, err)
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		var env struct {
			Error Error `json:"error"`
		}
		if json.Unmarshal(data, &env) != nil || env.Error.Code == "" {
			return nil, &Error{Status: resp.StatusCode, Code: "http_error", Message: http.StatusText(resp.StatusCode)}
		}
		env.Error.Status = resp.StatusCode
		return nil, &env.Error
	}
	return resp.Body, nil
}

// ---- unified run history and doctor ----

type Trigger struct {
	ID          string `json:"id"`
	Type        string `json:"type"`
	Source      string `json:"source"`
	OccurredAt  string `json:"occurred_at,omitempty"`
	CausationID string `json:"causation_id,omitempty"`
}
type Usage struct {
	InputTokens  *uint64  `json:"input_tokens,omitempty"`
	OutputTokens *uint64  `json:"output_tokens,omitempty"`
	CachedTokens *uint64  `json:"cached_tokens,omitempty"`
	Cost         *float64 `json:"cost,omitempty"`
	Currency     string   `json:"currency,omitempty"`
	// Units are the amounts in named units the executor reported.
	Units map[string]float64 `json:"units,omitempty"`
	// Attribution is the executor's own description of what did the work, such
	// as its model and how it is billed.
	Attribution map[string]string `json:"attribution,omitempty"`
}
type RetryStatus struct {
	FailureCount  int    `json:"failure_count"`
	EligibleAt    string `json:"eligible_at,omitempty"`
	Blocked       bool   `json:"blocked"`
	Exhausted     bool   `json:"exhausted"`
	BlockedReason string `json:"blocked_reason,omitempty"`
}
type Retention struct {
	State           string `json:"state"`
	ExpiredAt       string `json:"expired_at,omitempty"`
	ContentReleased bool   `json:"content_released"`
}

// RunLoss is work a run left in a workspace that has since gone with its
// machine: which workspace, the site it was at, why it mattered
// (uncommitted, unpushed, unreadable, or unchecked when the machine went
// before anything could look) and one line saying so.
type RunLoss struct {
	At      string `json:"at"`
	Ref     string `json:"ref"`
	Site    string `json:"site"`
	Reason  string `json:"reason"`
	Summary string `json:"summary,omitempty"`
}

// Run is one attempt in the unified history, identical for every executor.
type Run struct {
	Execution
	WorkKind         string   `json:"work_kind"`
	WorkState        string   `json:"work_state"`
	Trigger          *Trigger `json:"trigger,omitempty"`
	CurrentTrigger   *Trigger `json:"current_trigger,omitempty"`
	Executor         string   `json:"executor,omitempty"`
	ConfigGeneration string   `json:"config_generation,omitempty"`
	LaunchState      string   `json:"launch_state,omitempty"`
	ResourceExcluded bool     `json:"resource_excluded"`
	Deadline         string   `json:"deadline,omitempty"`
	// RemainingTimeoutSeconds is no longer reported and is always zero:
	// each turn gets its binding's full timeout rather than what an
	// earlier turn left (#564).
	//
	// Deprecated: a parked run has no remaining timeout to report.
	RemainingTimeoutSeconds int64 `json:"remaining_timeout_seconds,omitempty"`
	DurationMS              int64 `json:"duration_ms,omitempty"`
	// Segments are the run's active stretches, oldest first; the run keeps
	// the last 50 and SegmentsDropped counts the older ones.
	Segments        []RunSegment `json:"segments,omitempty"`
	SegmentsDropped int          `json:"segments_dropped,omitempty"`
	// Attaches are the containers operators attached to the run's session
	// in (open-conduit container attach), each pinned as a segment's is.
	Attaches []RunAttach `json:"attaches,omitempty"`
	// Losses are work that went with the run's workspace, because the
	// machine it was on was removed before the work was kept elsewhere.
	Losses []RunLoss `json:"losses,omitempty"`
	// ActiveMS is the time the run held its lease: its ended segments, dropped ones included. It leaves out
	// the segment running now; Active adds it. Runs started before segments
	// existed report neither.
	ActiveMS    int64         `json:"active_ms,omitempty"`
	Usage       *Usage        `json:"usage,omitempty"`
	Workspace   *RunWorkspace `json:"workspace,omitempty"`
	Inputs      int           `json:"inputs"`
	WaitID      string        `json:"wait_id,omitempty"`
	WakeEventID string        `json:"wake_event_id,omitempty"`
	// InterruptEventID is the Event whose interrupt ended the run: an
	// operator's core.manual.interrupt, input a route with policy
	// interrupt delivered, or the deadline of a turn that reached its time
	// limit.
	InterruptEventID string `json:"interrupt_event_id,omitempty"`
	// Interrupt is that Event's envelope. A core.execution.timeout one
	// means the turn ended at its time limit and the Work carried on
	// (TurnTimeLimit).
	Interrupt *Trigger     `json:"interrupt,omitempty"`
	Retry     *RetryStatus `json:"retry,omitempty"`
	Retention Retention    `json:"retention"`
	// DroppedArtifacts are artifact IDs the run's results named that were
	// not attached because their content had been released.
	DroppedArtifacts []string `json:"dropped_artifacts,omitempty"`
}

// TurnTimeLimit says the run's turn ended at its time limit: its executor
// could be interrupted and resumed, so the deadline ended the turn rather
// than failing the run, and the Work carried on with a new attempt.
func (r Run) TurnTimeLimit() bool {
	return r.Interrupt != nil && r.Interrupt.Type == domain.TypeExecutionTimeout
}

// NoCapacity says the run never started, because a container provider or its
// executor had no room for it. Its State is cancelled, but nobody cancelled
// it and nothing failed: its input went back on the queue and the Work was
// held, to be tried again with a new attempt.
func (r Run) NoCapacity() bool { return r.LaunchState == "no_capacity" }

// NoSecret says the run never started, because a secret its binding needs wasn't
// stored yet. As with NoCapacity, its State is cancelled, but nothing failed and
// the Work is held until the secret is stored, to start with a new attempt.
func (r Run) NoSecret() bool { return r.LaunchState == "no_secret" }

// NotStarted says the run's State is cancelled though nobody cancelled it: it
// never started, and the Work is tried again by itself (NoCapacity, NoSecret).
func (r Run) NotStarted() bool { return r.NoCapacity() || r.NoSecret() }

// UsageLimited says the run's turn stopped because the account it signs in with
// is at its usage limit. Its State is failed, but nothing went wrong: no retry
// was spent, its input went back on the queue and the Work was held until the
// limit lifts, to carry on in the same session with a new attempt.
func (r Run) UsageLimited() bool { return r.LaunchState == "usage_limit" }

// Unanswered says the run stopped because a service it couldn't do without,
// such as its model provider or its Git host, didn't answer. Its State is
// failed, but no retry was spent: its input went back on the queue and the Work
// was held until the service answers, to carry on with a new attempt.
func (r Run) Unanswered() bool { return r.LaunchState == "outage" }

// CarriesOn says the run's State is failed though the Work goes on by itself
// with no retry spent (UsageLimited, Unanswered).
func (r Run) CarriesOn() bool { return r.UsageLimited() || r.Unanswered() }

// OutputError is what the run's latest turn wrote that its artifacts leave
// out, and why; "" when nothing is missing.
func (r Run) OutputError() string {
	if n := len(r.Segments); n > 0 {
		return r.Segments[n-1].OutputError
	}
	return ""
}

// Active is the run's active time as of now: ActiveMS plus the segment
// running now, if any.
func (r Run) Active(now time.Time) time.Duration {
	active := time.Duration(r.ActiveMS) * time.Millisecond
	if n := len(r.Segments); n > 0 && r.Segments[n-1].EndedAt == "" {
		if start, err := time.Parse(time.RFC3339Nano, r.Segments[n-1].StartedAt); err == nil && now.After(start) {
			active += now.Sub(start)
		}
	}
	return active
}

// RunSegment is one stretch of a run holding its lease, each with its own
// time limit: the first start, a resume after a wake (WakeEventID
// names the wake on either) or a new owner's recovery (Recovered, with no
// gap before it), ended by a park (Parked), a recovery or the run's finish.
// The segment running now has no EndedAt.
type RunSegment struct {
	StartedAt   string `json:"started_at"`
	EndedAt     string `json:"ended_at,omitempty"`
	WakeEventID string `json:"wake_event_id,omitempty"`
	Parked      bool   `json:"parked,omitempty"`
	Recovered   bool   `json:"recovered,omitempty"`
	// Sandbox is the sandbox plan the segment ran under, when its binding
	// declared one (B09).
	Sandbox *RunSandbox `json:"sandbox,omitempty"`
	// Container is the container the segment ran in, when its binding
	// declared one.
	Container *RunContainer `json:"container,omitempty"`
	// Relaunched says a new owner recovered the run while its launch had
	// started nothing, and launched it afresh (Recovered is set too).
	Relaunched bool `json:"relaunched,omitempty"`
	// Launch is the segment's launch, phase by phase, in the order the
	// phases began.
	Launch []LaunchPhase `json:"launch,omitempty"`
	// Artifacts are the ones the segment's turn published (its transcript,
	// activity, ...); a run's own Artifacts are its last turn's.
	Artifacts []Artifact `json:"artifacts,omitempty"`
	// OutputError says what the turn wrote that Artifacts leaves out, and
	// why (the artifact store stayed down).
	OutputError string `json:"output_error,omitempty"`
	// ArtifactsPending says the segment has ended but its artifacts may
	// still come: the run ended while the turn ran (an interrupt, a
	// cancel, a deadline) and its process is not yet confirmed stopped.
	// An ended segment without it has all the artifacts it ever will.
	ArtifactsPending bool `json:"artifacts_pending,omitempty"`
}

// LaunchPhase is one step of a segment's launch: "toolbelt", "secrets",
// "environment", "sandbox" or "container" (binding it), "executor" (the
// executor's own launch), and the steps the executor's launch runs inside
// it: "workspace", "sandbox plan", "sandbox pin", "container plan",
// "container create" (which pulls the image when it isn't there) and
// "container pin", or, for a recovered segment whose container outlived
// its wrapper, "container reattach". A phase still
// running has no EndedAt and a DurationMS of 0; Outcome is "ok", "failed"
// or "cancelled" once it ends. With Step, it is a part of the phase Name
// that whatever ran it reported in its own words ("cloning the
// repository").
type LaunchPhase struct {
	Name       string `json:"name"`
	Step       string `json:"step,omitempty"`
	StartedAt  string `json:"started_at"`
	EndedAt    string `json:"ended_at,omitempty"`
	DurationMS int64  `json:"duration_ms"`
	Outcome    string `json:"outcome,omitempty"`
}

// Took is how long the phase took, or for one still running, how long it
// has taken by now.
func (p LaunchPhase) Took(now time.Time) time.Duration {
	if p.EndedAt != "" {
		return time.Duration(p.DurationMS) * time.Millisecond
	}
	start, err := time.Parse(time.RFC3339Nano, p.StartedAt)
	if err != nil || !now.After(start) {
		return 0
	}
	return now.Sub(start)
}

// RunContainer pins a segment's container: the plan's digest and summary,
// the image digest, the container daemon's ID and the container's ID.
type RunContainer struct {
	Digest  string `json:"digest"`
	Summary string `json:"summary,omitempty"`
	Image   string `json:"image"`
	Daemon  string `json:"daemon"`
	ID      string `json:"id"`
	// CPUs and Memory are the limits planned for the container, absent
	// when its binding set none.
	CPUs   float64 `json:"cpus,omitempty"`
	Memory string  `json:"memory,omitempty"`
}

// RunAttach is an operator's attach container and when it was pinned.
type RunAttach struct {
	At string `json:"at"`
	RunContainer
}

// RunSandbox pins a segment's sandbox: the plan's digest and its summary.
type RunSandbox struct {
	Digest  string `json:"digest"`
	Summary string `json:"summary,omitempty"`
}

// RunWorkspace is the resource a run's executor reported it ran in.
type RunWorkspace struct {
	Kind    string `json:"kind,omitempty"`
	Ref     string `json:"ref"`
	Dir     string `json:"dir,omitempty"`
	Summary string `json:"summary,omitempty"`
}

// Check is one doctor check. Data is what an extension's check found for a
// program to read, under a schema of the extension's own.
type Check struct {
	Name   string   `json:"name"`
	Status string   `json:"status"`
	Code   string   `json:"code"`
	Detail string   `json:"detail,omitempty"`
	Items  []string `json:"items,omitempty"`
	Data   *Payload `json:"data,omitempty"`
}

type Doctor struct {
	State  string  `json:"state"`
	Checks []Check `json:"checks"`
}

// Runs lists the unified history. Filters: scope_id, work_id, state,
// executor_binding, executor, work_kind, outcome, limit, cursor; sort is
// created (oldest first, the default) or -created (newest first, so
// work_id=W&sort=-created&limit=1 is W's latest run).
func (c *Client) Runs(ctx context.Context, q url.Values) (Page[Run], error) {
	return list[Run](c, ctx, "runs", q)
}
func (c *Client) Run(ctx context.Context, id string) (Run, error) {
	return get[Run](c, ctx, "runs/"+esc(id))
}

// LiveOutput is one output of a running run, as far as it has got.
type LiveOutput struct {
	Name      string `json:"name"`
	MediaType string `json:"media_type,omitempty"`
	Size      int64  `json:"size"`
	Content   string `json:"content"`
}

// LiveRun is what a running run has written so far.
type LiveRun struct {
	RunID   string       `json:"run_id"`
	Outputs []LiveOutput `json:"outputs"`
}

// RunLive returns a running run's output so far, each output at most its
// last tail bytes (the server's default when tail is not positive). A run
// that is not running answers 409 not_live; its output is in its artifacts.
func (c *Client) RunLive(ctx context.Context, id string, tail int64) (out LiveRun, err error) {
	q := url.Values{}
	if tail > 0 {
		q.Set("tail", strconv.FormatInt(tail, 10))
	}
	err = c.Do(ctx, "GET", "runs/"+esc(id)+"/live", q, nil, "", &out)
	return
}

// IsNotLive reports a RunLive answer that the run is not running.
func IsNotLive(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == "not_live"
}

// ReleaseInstalled is the release POST /releases/install put in place.
type ReleaseInstalled struct {
	Version string `json:"version"`
}

// InstallRelease asks the daemon to install version, which must be the
// latest release, in place of its binaries. It needs the admin role, is
// refused over the network (local_only), answers updates_off when the
// daemon doesn't install releases, stale_release when a newer one is out
// and not_newer when the daemon already runs it or a later one. It restarts
// nothing.
func (c *Client) InstallRelease(ctx context.Context, version, key string) (out ReleaseInstalled, err error) {
	err = c.Do(ctx, "POST", "releases/install", nil, map[string]any{"version": version}, key, &out)
	return
}

// Doctor runs health checks; checkSecrets explicitly resolves references.
func (c *Client) Doctor(ctx context.Context, checkSecrets bool) (out Doctor, err error) {
	q := url.Values{}
	if checkSecrets {
		q.Set("check_secrets", "true")
	}
	err = c.Do(ctx, "GET", "doctor", q, nil, "", &out)
	return
}
