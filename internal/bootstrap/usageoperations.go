package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/storage"
)

const (
	// usageTools is the name the host registers its operations on usage under,
	// which no package may take (takenNames).
	usageTools = "usage"
	// usageReportSchema and usageWorkSchema are the outputs of
	// extension.ReadUsageReport and extension.ReadWorkUsage.
	usageReportSchema = "core.usage.report.v1"
	usageWorkSchema   = "core.usage.work.v1"
	// usageDefaultTop is how much Work, and how many runs, a report lists when
	// the call doesn't say.
	usageDefaultTop = 10
)

type usageReportInput struct {
	From  string `json:"from,omitempty" doc:"the first day, YYYY-MM-DD in UTC; default 29 days before to"`
	To    string `json:"to,omitempty" doc:"the last day, YYYY-MM-DD in UTC; default today"`
	Scope string `json:"scope,omitempty" doc:"only this scope, by its ID: your own or one you may read; default all of them"`
	Top   int    `json:"top,omitempty" doc:"how much of the dearest Work, and how many of the dearest runs, to list, 1 to 15; default 10"`
	ByDay bool   `json:"by_day,omitempty" doc:"also give each day's use, by scope, binding and model"`
}

type usageWorkInput struct {
	Work string `json:"work" doc:"the Work's ID, as usage.report gives it (work_id)"`
	Run  string `json:"run,omitempty" doc:"only this run of it, by its ID (run_id)"`
	From string `json:"from,omitempty" doc:"the first day, YYYY-MM-DD in UTC; default 29 days before to"`
	To   string `json:"to,omitempty" doc:"the last day, YYYY-MM-DD in UTC; default today"`
}

// UsageOperations are the host's operations on what turns used, to be read and
// never called.
func UsageOperations() []extension.Operation { return (*daemon)(nil).usageOperations(nil) }

// usageOperations are the host's operations on what turns used (#1934). The host
// serves them because the records are its own, whichever executor they came
// from. They answer for the caller's scope and those it may read, and with
// figures and references alone: a run's transcript stays where it is.
func (d *daemon) usageOperations(c *components) []extension.Operation {
	reader := func(scopes []domain.ID) management.UsageReader {
		covers := map[domain.ID]bool{}
		for _, id := range scopes {
			covers[id] = true
		}
		return management.UsageReader{Scheduler: c.scheduler, Sees: func(id domain.ID) bool { return covers[id] },
			Read: func(ctx context.Context, fn func(storage.Tx) error) error {
				return storage.View(ctx, d.coord, d.now(), fn)
			}}
	}
	invalid := func(err error) error {
		return &extension.OperationError{Code: "invalid_input", Message: err.Error()}
	}
	return []extension.Operation{{
		Name:     extension.ReadUsageReport,
		Summary:  "See what your project's agents used over some days: tokens and cost by model and binding, and the Work and runs that cost the most.",
		Input:    extension.InputSchema[usageReportInput](),
		Wants:    "see what agents' turns cost",
		Guidance: usageGuidance,
		Handler: func(ctx context.Context, a extension.Authority, in domain.Payload) (domain.Payload, error) {
			q := usageReportInput{}
			if err := strictInput(in, &q); err != nil {
				return domain.Payload{}, invalid(err)
			}
			if q.Top == 0 {
				q.Top = usageDefaultTop
			}
			if q.Top < 1 || q.Top > management.MaxUsageAnswerTop {
				return domain.Payload{}, invalid(errors.New("top is a number from 1 to 15"))
			}
			from, to, err := management.UsagePeriod(q.From, q.To, d.now())
			if err != nil {
				return domain.Payload{}, invalid(err)
			}
			scopes := d.readable(a.ScopeID)
			if q.Scope != "" {
				if d.mayRead(a.ScopeID, domain.ID(q.Scope)) != nil {
					return domain.Payload{}, &extension.OperationError{Code: "scope_not_granted", Message: "you may not read that scope: only your own and those in its authorization.read_scopes"}
				}
				scopes = []domain.ID{domain.ID(q.Scope)}
			}
			names := make([]string, len(scopes))
			for i, id := range scopes {
				names[i] = string(id)
			}
			out, err := reader(scopes).Answer(ctx, names, from, to, q.Top, q.ByDay)
			return answered(usageReportSchema, out, err)
		},
	}, {
		Name:    extension.ReadWorkUsage,
		Summary: "See what one piece of Work used, run by run and turn by turn: tokens, cost, model, what woke each turn and how each run ended.",
		Input:   extension.InputSchema[usageWorkInput](),
		Wants:   "see what each turn of a Work cost",
		Handler: func(ctx context.Context, a extension.Authority, in domain.Payload) (domain.Payload, error) {
			q := usageWorkInput{}
			if err := strictInput(in, &q); err != nil {
				return domain.Payload{}, invalid(err)
			}
			if q.Work == "" {
				return domain.Payload{}, invalid(errors.New("work is the ID of the Work to read, as usage.report gives it"))
			}
			from, to, err := management.UsagePeriod(q.From, q.To, d.now())
			if err != nil {
				return domain.Payload{}, invalid(err)
			}
			out, err := reader(d.readable(a.ScopeID)).AnswerWork(ctx, domain.ID(q.Work), domain.ID(q.Run), from, to)
			if errors.Is(err, management.ErrNoUsageWork) {
				return domain.Payload{}, &extension.OperationError{Code: "no_such_work", Message: "no Work with that ID is in your scope or one you may read"}
			}
			return answered(usageWorkSchema, out, err)
		},
	}}
}

// readable are the scopes an agent in reader may read: its own, and those its
// authorization.read_scopes lists.
func (d *daemon) readable(reader domain.ID) []domain.ID {
	s, _ := d.configs.Current()
	if s == nil {
		return nil
	}
	out := []domain.ID{}
	for _, id := range s.Order {
		if s.AuthorizeRead(reader, id) == nil {
			out = append(out, id)
		}
	}
	return out
}

// strictInput decodes an operation's input, refusing a field it doesn't have.
func strictInput(in domain.Payload, out any) error {
	data := bytes.TrimSpace(in.Data)
	if len(data) == 0 || string(data) == "null" {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return errors.New("the input is malformed or has a field this operation doesn't take; see the guide for its schema")
	}
	return nil
}

func answered(schema string, out any, err error) (domain.Payload, error) {
	if err != nil {
		return domain.Payload{}, err
	}
	data, err := json.Marshal(out)
	return domain.Payload{Schema: schema, Data: data}, err
}

const usageGuidance = "## See what agents' turns cost (`usage.report`, `usage.work`)\n\n" +
	"`usage.report` adds up what turns used between two days, for your scope and those you may read: by model, by binding, and the Work and runs that cost the most. " +
	"`usage.work` opens one of them: each run, and what each of its turns used. Both give figures and IDs, never what an agent wrote.\n\n" +
	"In `amounts`, `usd` is the agent's own figure for the cost and `tokens` is input plus output. `input_tokens` counts everything the turn sent to the model, over all its requests, and `cached_tokens` is the part of that read from a cache, which costs much less. " +
	"Where `cached_tokens` is the larger, the turns ran before Open Conduit counted one in the other: go by their `usd`. " +
	"`attribution.billing` says how a turn was paid for. `metered` is charged by use. Nobody is charged for a turn on a `plan`: its `usd` is what it would have cost at API prices, so never add the two together. A turn with no `billing` could be either, and one with no `usd` gave no cost, which isn't a cost of nothing. " +
	"`attribution.price` says whose prices the cost is worked out from. A `claude-code` turn without it on a model that isn't named as Anthropic names its own, such as `maker/model`, had its cost guessed, and the guess can be many times too high: go by its tokens and leave its `usd` out.\n\n" +
	"`behind` means that older turns are still being counted, so the figures will grow."
