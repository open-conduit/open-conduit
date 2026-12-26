package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/storage"
)

// Refused messages (issues #1401 and #1403). A tool call whose message Slack
// refuses is told so, and its agent can correct it. Every other message is
// sent by a pass, with nobody to tell: a refusal settles it, and what a pass
// reports is gone from doctor by the next one. So the refusal is kept on the
// message's own record, where doctor finds it for a day (refusals), and
// accepted as a TypeRefused Event for the Work's history (tellRefused).

// slackRefusal is Slack refusing a message, or a change to one, with nobody to
// tell.
type slackRefusal struct {
	// Message is what the message was (Refused.Message), "" for the progress
	// message of a record an earlier version kept.
	Message string `json:"message,omitempty"`
	// Method is the call refused, and Code and Detail what Slack said.
	Method string    `json:"method"`
	Code   string    `json:"code"`
	Detail string    `json:"detail,omitempty"`
	At     time.Time `json:"at"`
	// Digest is of the blocks of a refused change to a progress message,
	// which are not sent again.
	Digest string `json:"digest,omitempty"`
}

// refusalOf is Slack's answer a to message, as it is kept.
func (p *Projector) refusalOf(message string, a *APIError) slackRefusal {
	return slackRefusal{Message: message, Method: a.Method, Code: a.Code, Detail: a.Detail, At: p.o.Now().UTC()}
}

// refusedAs is what the message of an intent is to a person, from its ID.
func refusedAs(intent string) string {
	kind, _, _ := strings.Cut(intent, "/")
	switch kind {
	case "progress":
		return RefusedProgress
	case "failure":
		return RefusedFailure
	case "prompt":
		return RefusedPrompt
	case "post":
		return RefusedPost
	}
	return RefusedReply // an outcome's, or a slack.reply finished by a pass
}

// tellRefused accepts r on work as TypeRefused, in the transaction that
// records it. id names the message, and channel and thread where it was for.
// The Event derives from cause, or else from what started execution, or the
// Work's latest attempt when there is none. A chain over its causal bounds is
// recorded by the host and doesn't undo the record.
func (p *Projector) tellRefused(tx storage.Tx, r slackRefusal, id string, work, execution, cause domain.ID, channel, thread string) error {
	if p.o.Accept == nil {
		return nil
	}
	if cause == "" {
		var from domain.Execution
		var err error
		if execution == "" {
			from, err = latestAttempt(tx, work)
		} else if from, err = tx.Execution(execution); errors.Is(err, storage.ErrNotFound) {
			err = nil
		}
		if err != nil {
			return err
		}
		if from.WorkID == work {
			cause = from.TriggerID
		}
	}
	scope := domain.ID(p.Settings().Scope)
	if cause != "" {
		// An attempt may have started on another scope's Event, which the
		// host takes for no parent here. Refused, the whole transaction would
		// be lost and the message sent again, so the Event is a root.
		a, err := tx.Event(cause)
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		if a.ScopeID != scope {
			cause = ""
		}
	}
	data, err := json.Marshal(Refused{Namespace: p.Settings().Namespace, Team: p.Settings().Team, Channel: channel, Thread: thread,
		Message: r.Message, Method: r.Method, Code: r.Code, Detail: r.Detail})
	if err != nil {
		return err
	}
	err = p.o.Accept(tx, scope, cause, domain.Event{Type: TypeRefused, Source: p.Settings().Namespace,
		DeliveryID: "refused/" + digest(p.Settings().Namespace, id, r.Method, r.Code, r.At.Format(time.RFC3339Nano))[:32],
		WorkID:     work, OccurredAt: r.At, ReceivedAt: p.o.Now().UTC(), Data: domain.Payload{Schema: SchemaRefused, Data: data}})
	if errors.Is(err, inproc.ErrCausalLimit) {
		return nil
	}
	return err
}

// recordRefusal runs fn, which records r and tells it (tellRefused), and logs
// it once that has committed. Over the protocol the host answers for a causal
// bound only at commit, when the rest of the transaction is kept.
func (p *Projector) recordRefusal(ctx context.Context, r slackRefusal, work domain.ID, fn func(storage.Tx) error) error {
	if err := p.transact(ctx, fn); err != nil && !errors.Is(err, inproc.ErrCausalLimit) {
		return err
	}
	if p.o.Log != nil {
		p.o.Log.Warn("slack refused a message", "namespace", p.Settings().Namespace, "message", r.Message, "work", work, "method", r.Method, "code", r.Code, "detail", r.Detail)
	}
	return nil
}

// refusalWindow is how long doctor reports a refused message.
const refusalWindow = 24 * time.Hour

// refusedCount is how many messages Slack refused within refusalWindow.
type refusedCount struct {
	n int
	// last is the latest refusal, and work the Work it was for.
	last slackRefusal
	work domain.ID
}

func (c *refusedCount) add(r slackRefusal, work domain.ID) {
	if c.n++; c.n == 1 || r.At.After(c.last.At) {
		c.last, c.work = r, work
	}
}

// refusedMessages are what doctor reports: the runs whose progress message,
// or a change to it, was refused, and every other message.
type refusedMessages struct{ progress, others refusedCount }

// progressNote and othersNote say what was refused in a doctor item.
func (r refusedMessages) progressNote() string {
	return fmt.Sprintf("Slack refused the progress message of %s in the last day, last %s", counted(r.progress.n, "run"), r.progress.said())
}

func (r refusedMessages) othersNote() string {
	return fmt.Sprintf("Slack refused %s in the last day, last the %s %s", counted(r.others.n, "message"), refusedWords(r.others.last.Message), r.others.said())
}

func (c refusedCount) said() string {
	return fmt.Sprintf("at %s for Work %s: %s answered %s", c.last.At.UTC().Format(time.RFC3339), c.work, c.last.Method, saidOf(c.last.Code, c.last.Detail))
}

func counted(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

// refusals reads what doctor reports from the messages' own records, so it
// stands after the pass that met a refusal, the run's end and a restart.
func (p *Projector) refusals(ctx context.Context) (refusedMessages, error) {
	var out refusedMessages
	err := storage.View(ctx, p.o.Store, p.o.Now(), func(tx storage.Tx) error {
		out = refusedMessages{}
		for _, kind := range []string{"intent/", "dm/", "upload/", "progress/"} {
			rows, err := tx.List(p.ns, kind)
			if err != nil {
				return err
			}
			for _, row := range rows {
				var rec struct {
					Work    domain.ID     `json:"work"`
					Refused *slackRefusal `json:"refused"`
				}
				if json.Unmarshal(row.Value, &rec) != nil || rec.Refused == nil || p.o.Now().Sub(rec.Refused.At) > refusalWindow {
					continue
				}
				if m := rec.Refused.Message; m == "" || m == RefusedProgress {
					out.progress.add(*rec.Refused, rec.Work)
				} else {
					out.others.add(*rec.Refused, rec.Work)
				}
			}
		}
		return nil
	})
	return out, err
}
