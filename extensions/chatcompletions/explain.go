package chatcompletions

import (
	"strings"

	"github.com/open-conduit/open-conduit/extensions/modelprovider"
)

// explain is a failed attempt's reason in plain words: the outcome's
// summary, and its remedy, what the operator can do about it. The reason
// stays the stable code in the result's data; these are for people, so a
// view shows them as given and never has to know this executor's codes.
func explain(reason, detail string) (summary, remedy string) {
	if summary, remedy = modelprovider.Explain(reason, "Set the key again (the secret the binding's api_key_secret names)"); summary != "" {
		return summary, remedy
	}
	d := strings.ToLower(detail)
	switch reason {
	case reasonConfig:
		if strings.Contains(d, "api_key_secret did not resolve") {
			return "No API key resolved for the model provider",
				"Set the secret the binding's api_key_secret names, then run the turn again."
		}
		return "The binding's configuration is not valid",
			"Correct the binding's config as the detail says and apply it, then run the turn again."
	case failNotFound:
		return "The model provider doesn't know the model or the endpoint",
			"Check the binding's model and base_url, then run the turn again."
	case failProvider:
		return "The model provider was unavailable",
			"Nothing to do unless it persists: the turn is tried again. If it keeps failing, check the provider's status and the binding's base_url."
	case failTimeout:
		return "The model provider didn't reply in time",
			"Nothing to do unless it persists: the turn is tried again. If it keeps failing, raise the binding's timeout_seconds."
	case failContext:
		return "The conversation is too long for the model",
			"Nothing to do: the next turn starts a fresh conversation from the session's last note. A model with a larger context window avoids it."
	case failRequest:
		return "The model provider refused the request",
			"The detail has the provider's reason. Check the binding's model and request settings, then run the turn again."
	case failMalformed:
		return "The model provider's reply couldn't be read",
			"Check that the binding's base_url serves the Chat Completions API. The turn is tried again."
	case reasonMaxRounds:
		return "The turn didn't end within its request limit",
			"Raise the binding's max_rounds or give the session a smaller task, then run the turn again."
	case reasonNoOutcome:
		return "The model stopped without ending its turn",
			"Run the turn again. If it keeps happening, the model may not follow tool calls well; try another model."
	case reasonToolbelt:
		return "The session's tools couldn't be opened",
			"Nothing to do unless it persists: the turn is tried again. If it keeps failing, check the daemon's log."
	case reasonState:
		return "The session's conversation couldn't be read or saved",
			"Check the daemon's log and its store, then run the turn again. If the conversation itself can't be read, clear it (open-conduit work continuity ID --clear) and the next turn starts afresh."
	case reasonInterrupted:
		return "The turn was interrupted",
			"The conversation is kept. Run the turn again, or send a message, to carry on."
	case reasonStopped:
		return "The turn was stopped, perhaps by the daemon stopping or the workspace sleeping",
			"The conversation is kept, and the turn carries on when it runs again."
	}
	return "The turn failed", ""
}
