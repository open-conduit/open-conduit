package slack

import (
	"context"
	"errors"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
)

// fieldChannels is the entry field whose choices the extension lists: the
// channels the entry's bot is in.
const fieldChannels = "channels"

// choicesTimeout bounds one listing. It is under the host's own bound, so
// that whoever asked hears it was Slack that didn't answer.
const choicesTimeout = 15 * time.Second

var _ extension.ChoiceProvider = (*Extension)(nil)

// Choices are the public and private channels an entry's bot is in, asked of
// Slack each time, so a channel it joined a moment ago is there and a renamed
// one has its new name, whether or not the entry's channels name it.
func (x *Extension) Choices(ctx context.Context, q extension.ChoiceQuery) (extension.ChoiceList, error) {
	if q.Type != Type || q.Field != fieldChannels {
		return extension.ChoiceList{}, extension.ErrUnsupported
	}
	name := entryName(protocol.ConfigEntry{ScopeID: string(q.Scope), Name: q.Entry})
	var s *source
	for _, o := range x.list() {
		if o.name == name {
			s = o
		}
	}
	if s == nil {
		return extension.ChoiceList{}, &extension.OperationError{Code: "slack_not_registered", Message: "the Slack extension hasn't set this entry up; open-conduit doctor's slack check says why"}
	}
	cx, cancel := context.WithTimeout(ctx, choicesTimeout)
	defer cancel()
	channels, truncated, err := s.client.Channels(cx)
	if err != nil {
		if ctx.Err() != nil {
			return extension.ChoiceList{}, ctx.Err() // nobody is waiting for it
		}
		refusal := unlisted(err)
		if x.h.Log != nil {
			x.h.Log.Warn("slack channels not listed", "name", name, "code", refusal.Code)
		}
		return extension.ChoiceList{}, refusal
	}
	out := extension.ChoiceList{Truncated: truncated}
	for _, c := range channels {
		out.Items = append(out.Items, extension.Choice{Value: c.ID, Name: extension.Clip(c.Name, extension.MaxChoiceName), Private: c.IsPrivate})
	}
	return out, nil
}

// unlisted says why the channels couldn't be listed, from Slack's error name
// or the kind of failure alone: never an error's own text.
func unlisted(err error) *extension.OperationError {
	var api *APIError
	var status *StatusError
	var limit *RateLimitError
	switch {
	case errors.As(err, &limit):
		return &extension.OperationError{Code: ErrorCode(err), Message: "Slack is limiting how often it lists the bot's channels; try again after " + limit.Until.UTC().Format(time.RFC3339)}
	case errors.Is(err, ErrCredential):
		return &extension.OperationError{Code: ErrorCode(err), Message: "the connection's bot token can't be read, or Slack refused it"}
	case errors.As(err, &api):
		return &extension.OperationError{Code: ErrorCode(err), Message: "Slack refused to list the bot's channels: " + api.Code}
	case errors.As(err, &status):
		return &extension.OperationError{Code: ErrorCode(err), Message: "Slack answered without a list of the bot's channels (" + ErrorCode(err) + ")"}
	}
	return &extension.OperationError{Code: "slack_unreachable", Message: "Slack couldn't be reached, or didn't answer in time"}
}
