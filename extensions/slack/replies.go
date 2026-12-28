package slack

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// Answers by reply (issue #743). An entry that can't receive a button press
// (receiver none: Settings.Presses) posts its prompts without buttons. Each
// names its choices and asks for a reply in the thread. A person's reply
// there that says one of them, and nothing else, answers the prompt's
// action through Host.Act as that person, slack:<user>, exactly as a press
// would. When the reply could answer more than one prompt open in the
// thread, it answers none, and its author is told what to say to answer
// each: a prompt's choice with the prompt's code (replyCode), which its
// message shows too. The action's provider still decides whether they may.
// They are
// told the outcome in a message only they see. The reply is still the
// thread's message, delivered to the Work as any other.
//
// Replies are read from the scope's accepted Events, not from Slack, behind
// one cursor in the projector's namespace, so a pass costs no Slack call
// until a reply matches. Each answer is keyed reply/<user>/<ts>, so a pass
// retried after a crash answers once.

// promptReplies is the action a prompt without buttons is answered through,
// and its choices.
type promptReplies struct {
	Provider string `json:"provider"`
	Action   string `json:"action"`
	// Name is what the prompt asks, in one line.
	Name    string         `json:"name,omitempty"`
	Choices []promptChoice `json:"choices"`
}

// promptChoice is one of a prompt's choices: the input it answers with and
// the label the prompt shows.
type promptChoice struct {
	Input string `json:"input"`
	Label string `json:"label"`
}

// repliesCursor keys the sequence of the last scope Event the reply pass
// read.
const repliesCursor = "replies/cursor"

type sequenceCursor struct {
	After uint64 `json:"after"`
}

// replyPages bounds how many pages of Events one pass reads.
const replyPages = 4

// replyWords is text as a reply is matched against a choice: the app's
// mention and surrounding punctuation and space dropped, case folded.
func replyWords(text, botUser string) string {
	if botUser != "" {
		text = strings.ReplaceAll(text, "<@"+botUser+">", "")
	}
	return strings.ToLower(strings.Trim(text, " \t\r\n.!*_`\"'"))
}

// replyCode is the short code that tells a prompt, by its intent ID, from
// the others in its thread.
func replyCode(id string) string { return digest(id)[:4] }

// choose is the choice text names, by its label or its input, alone or
// followed by code (coded); false when it names none, or more than one.
func (r *promptReplies) choose(text, botUser, code string) (c promptChoice, coded, ok bool) {
	said := strings.Join(strings.Fields(replyWords(text, botUser)), " ")
	if said == "" {
		return promptChoice{}, false, false
	}
	n := 0
	for _, x := range r.Choices {
		label, input := replyWords(x.Label, ""), replyWords(x.Input, "")
		if with := said == label+" "+code || said == input+" "+code; with || said == label || said == input {
			c, coded = x, with
			n++
		}
	}
	return c, coded && n == 1, n == 1
}

// openPrompt is a prompt a reply may answer, or one settled since the reply
// was written.
type openPrompt struct {
	key string
	rec intentRecord
}

func (o *openPrompt) settled() bool { return o.rec.settled() }

// target is the action an answer to a prompt goes to.
type target struct {
	work             domain.ID
	provider, action string
}

// match is a prompt a reply names a choice of.
type match struct {
	prompt *openPrompt
	choice promptChoice
}

// matches are the prompts a message could answer: those its thread had open
// when it was written and one of whose choices it says, or only the one
// whose code it gives. A prompt settled since counts, as the message may
// have meant it. Of the prompts for one action of one Work only the latest
// does, since the action answers whatever that Work asks now.
func matches(prompts []openPrompt, pl MessagePayload, botUser string) []match {
	latest := map[target]*openPrompt{}
	for i := range prompts {
		o := &prompts[i]
		if o.rec.Channel != pl.Channel || o.rec.Thread != pl.Thread || o.rec.TS != "" && !tsAfter(pl.TS, o.rec.TS) ||
			o.settled() && tsAfter(pl.TS, slackTS(o.rec.SettledAt)) {
			continue
		}
		t := target{o.rec.Work, o.rec.Replies.Provider, o.rec.Replies.Action}
		if was := latest[t]; was == nil || o.rec.CreatedAt.After(was.rec.CreatedAt) {
			latest[t] = o
		}
	}
	var bare, coded []match
	for i := range prompts {
		o := &prompts[i]
		if latest[target{o.rec.Work, o.rec.Replies.Provider, o.rec.Replies.Action}] != o {
			continue
		}
		c, code, ok := o.rec.Replies.choose(pl.Text, botUser, replyCode(o.rec.ID))
		switch {
		case ok && code:
			coded = append(coded, match{o, c})
		case ok:
			bare = append(bare, match{o, c})
		}
	}
	if len(coded) > 0 {
		return coded
	}
	return bare
}

// slackTS is t as a Slack timestamp.
func slackTS(t time.Time) string {
	return fmt.Sprintf("%d.%06d", t.Unix(), t.Nanosecond()/1000)
}

// askWhich tells a reply's author that it could answer more than one
// prompt, so it answered none, and what to say to answer each still open.
func (p *Projector) askWhich(ctx context.Context, pl MessagePayload, found []match) error {
	lines := []string{"That could answer more than one request in this thread, so it answered none. Reply with the one you mean:"}
	for _, m := range found {
		if m.prompt.settled() {
			continue
		}
		r, code := m.prompt.rec.Replies, replyCode(m.prompt.rec.ID)
		says := make([]string, len(r.Choices))
		for i, c := range r.Choices {
			says[i] = "*" + escape(clipRunes(c.Label, 75)) + " " + code + "*"
		}
		lines = append(lines, "• "+orAll(says)+": "+escape(cmp.Or(r.Name, r.Action)))
	}
	if p.Settings().Projection.DryRun {
		return nil
	}
	return p.o.Client.PostEphemeral(ctx, Ephemeral{Channel: pl.Channel, User: pl.User, ThreadTS: pl.Thread, Text: clipRunes(strings.Join(lines, "\n"), maxSection)})
}

// tsAfter reports whether Slack timestamp a is later than b.
func tsAfter(a, b string) bool {
	as, af, _ := strings.Cut(a, ".")
	bs, bf, _ := strings.Cut(b, ".")
	ai, _ := strconv.ParseInt(as, 10, 64)
	bi, _ := strconv.ParseInt(bs, 10, 64)
	if ai != bi {
		return ai > bi
	}
	for len(af) < len(bf) {
		af += "0"
	}
	for len(bf) < len(af) {
		bf += "0"
	}
	return af > bf
}

// answerReplies takes the replies that answer prompts without buttons, at
// most limit of them. It reads only while such a prompt is open, and moves
// the cursor to the scope's latest sequence while none is; the cursor stays
// before a reply the host could not act on, so the next pass tries it
// again.
func (p *Projector) answerReplies(ctx context.Context, limit int) (int, []string, error) {
	if p.Settings().Presses() || p.o.Act == nil || limit <= 0 {
		return 0, nil, nil
	}
	var prompts []openPrompt
	var passed []string
	var cur sequenceCursor
	err := p.transact(ctx, func(tx storage.Tx) error {
		prompts, passed, cur = nil, nil, sequenceCursor{}
		waiting := false
		if _, err := p.get(tx, repliesCursor, &cur); err != nil {
			return err
		}
		rows, err := p.intents().List(tx)
		if err != nil {
			return err
		}
		rows = slices.DeleteFunc(rows, func(r storage.UnfinishedRecord[intentRecord]) bool { return !r.Record.awaitsReply() })
		// A settled prompt matters only beside one still open in its thread,
		// which a reply written before then may have meant instead. A prompt
		// posted later can't share a reply with it.
		type thread struct{ channel, ts string }
		asks := map[thread]bool{}
		for _, row := range rows {
			if !row.Record.settled() {
				asks[thread{row.Record.Channel, row.Record.Thread}] = true
			}
		}
		for _, row := range rows {
			o := openPrompt{row.Key, row.Record}
			switch {
			case !asks[thread{o.rec.Channel, o.rec.Thread}]:
				passed = append(passed, o.key)
			case p.Settings().Reaches(o.rec.Channel):
				prompts = append(prompts, o)
				waiting = waiting || !o.settled()
			}
		}
		if waiting {
			return nil
		}
		prompts = nil
		// With no prompt open, no reply read so far can answer one: a
		// prompt is answered only by a reply after it. The cursor moves to
		// the head, so a prompt that opens later reads only what comes
		// after it, however long the scope's history.
		head, err := tx.LatestSequence()
		if err != nil || head <= cur.After {
			return err
		}
		return p.put(tx, repliesCursor, sequenceCursor{After: head})
	})
	if err == nil {
		err = storage.EditJSONKeys(ctx, p.o.Store, p.o.Now, p.ns, passed, func(_ string, r *intentRecord) bool {
			r.Passed = true
			return true
		})
	}
	if err != nil || len(prompts) == 0 {
		return 0, nil, err
	}
	n := 0
	var codes []string
	save := func() error {
		return p.transact(ctx, func(tx storage.Tx) error { return p.put(tx, repliesCursor, cur) })
	}
	for page := 0; page < replyPages && n < limit; page++ {
		var events []domain.AcceptedEvent
		if err := p.transact(ctx, func(tx storage.Tx) error {
			var err error
			events, err = tx.ScopeEvents([]domain.ID{domain.ID(p.Settings().Scope)}, cur.After, 500)
			return err
		}); err != nil {
			return n, codes, err
		}
		for _, a := range events {
			if n >= limit {
				return n, codes, save()
			}
			e := a.Event
			var pl MessagePayload
			if e.Type != TypeMessageHuman || e.Source != p.Settings().Namespace || e.Data.Schema != SchemaMessage ||
				json.Unmarshal(e.Data.Data, &pl) != nil || pl.Edited != "" || pl.Deleted || pl.Thread == "" || !slackIDPattern.MatchString(pl.User) || !tsPattern.MatchString(pl.TS) {
				cur.After = a.Sequence
				continue
			}
			found := matches(prompts, pl, p.Settings().BotUser)
			if len(found) == 0 || !slices.ContainsFunc(found, func(m match) bool { return !m.prompt.settled() }) {
				cur.After = a.Sequence
				continue
			}
			n++
			var taken bool
			var err error
			if len(found) > 1 {
				taken, err = true, p.askWhich(ctx, pl, found)
			} else {
				o := found[0].prompt
				v := buttonValue{Work: o.rec.Work, Provider: o.rec.Replies.Provider, Action: o.rec.Replies.Action, Input: found[0].choice.Input}
				taken, err = p.answer(ctx, v, pl.User, pl.Channel, pl.Thread, "reply/"+pl.User+"/"+pl.TS, "")
				if taken {
					o.rec.Answered, o.rec.SettledAt = true, p.o.Now().UTC()
					if e := p.markAnswered(ctx, o.key, o.rec.SettledAt); e != nil {
						return n, codes, e
					}
				}
			}
			if err != nil {
				var rate *RateLimitError
				if errors.As(err, &rate) || errors.Is(err, ErrCredential) || !taken {
					// Not taken, or Slack is refusing for now: the reply is
					// read again next pass.
					return n, append(codes, "prompt_reply:"+ErrorCode(err)), save()
				}
				codes = append(codes, "prompt_reply:"+ErrorCode(err))
			}
			cur.After = a.Sequence
		}
		if len(events) < 500 {
			break
		}
	}
	return n, codes, save()
}

// markAnswered records that a reply answered the prompt at key, and when.
func (p *Projector) markAnswered(ctx context.Context, key string, at time.Time) error {
	return p.transact(ctx, func(tx storage.Tx) error {
		var rec intentRecord
		if found, err := p.get(tx, key, &rec); err != nil || !found {
			return err
		}
		rec.Answered, rec.SettledAt = true, at
		return p.put(tx, key, rec)
	})
}
