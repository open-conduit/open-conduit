package slack

import (
	"context"
	"strings"
)

// Doctor severities, in increasing order. The host maps them onto its own
// check statuses.
const (
	DoctorOK   = "ok"
	DoctorWarn = "warn"
	DoctorFail = "fail"
)

// AuthReport is one entry's credential check: a severity, a stable code and
// a safe line naming identities and scopes, never a reference or a token.
type AuthReport struct {
	Severity, Code, Item string
}

// CheckAuth is the extension-owned connection test (doctor --check-secrets):
// auth.test with the bot token must belong to the entry's team and bot user,
// and the token's granted scopes are compared with the manifest. Missing
// history or chat:write scopes fail (reconcile or replies cannot work), as
// does a missing chat:write.customize when the entry sets identities, or a
// missing files:write when it turns uploads on;
// any other missing manifest scope warns, naming what it costs. An entry
// that turns direct messages on fails without DirectScopes, since DMs could
// then be neither read nor recovered.
func CheckAuth(ctx context.Context, c *Client, s Settings) AuthReport {
	id, err := c.AuthTest(ctx)
	switch {
	case err != nil:
		return AuthReport{DoctorFail, ErrorCode(err), ErrorCode(err)}
	case id.Team != s.Team:
		return AuthReport{DoctorFail, "team_mismatch", "the token belongs to another workspace"}
	}
	r := AuthReport{DoctorOK, "verified", "authenticated as " + id.User}
	raise := func(sev, code string) {
		if rankSeverity(sev) > rankSeverity(r.Severity) {
			r.Severity, r.Code = sev, code
		}
	}
	if s.BotUser != "" && s.BotUser != id.User {
		raise(DoctorWarn, "bot_user_mismatch")
		r.Item += " (bot_user_id is " + s.BotUser + ")"
	}
	if id.Scopes == nil {
		r.Item += "; granted scopes not reported"
		if len(s.Identities) > 0 {
			raise(DoctorFail, "identity_scope_missing")
			r.Item += "; identities need " + CustomizeScope + ", which the token cannot be shown to have, so those bindings' messages are refused"
		}
		return r
	}
	if len(s.Identities) > 0 && !id.Grants(CustomizeScope) {
		// Checked before the general comparison: without the scope every
		// message of a binding with its own identity is refused.
		raise(DoctorFail, "identity_scope_missing")
		r.Item += "; identities need " + CustomizeScope + ", which the token lacks, so those bindings' messages are refused"
	}
	missing := MissingScopes(id.Scopes)
	var direct, recovery []string
	if s.DirectMessages {
		direct = MissingDirectScopes(id.Scopes)
	} else if s.RequestMessages {
		// A request message is posted with chat:write alone; reading the
		// DM is only how a post whose answer was lost is found again.
		recovery = MissingDirectScopes(id.Scopes)
	}
	if len(missing) == 0 && len(direct) == 0 && len(recovery) == 0 {
		return r
	}
	missing = append(append(missing, direct...), recovery...)
	have := map[string]bool{}
	for _, g := range id.Scopes {
		have[g] = true
	}
	essential := !have["chat:write"] || !have["channels:history"] && !have["groups:history"] || len(direct) > 0 || len(s.Identities) > 0 && !have[CustomizeScope] || s.Uploads && !have[FilesScope]
	if essential {
		raise(DoctorFail, "scopes_missing")
	} else {
		raise(DoctorWarn, "scopes_missing")
	}
	r.Item += "; missing scopes " + strings.Join(missing, ", ")
	for _, m := range missing {
		switch {
		case m == MarkerScope:
			r.Item += " (reply markers are found by the text fallback only)"
		case m == FilesScope && s.Uploads:
			r.Item += " (uploads is on, but every slack.upload is refused)"
		case m == FilesScope:
			r.Item += " (slack.upload is refused, should the entry turn uploads on)"
		case m == FilesReadScope:
			r.Item += " (slack.file is refused, so an agent sees only the names of the files people attach)"
		}
	}
	if len(direct) > 0 {
		r.Item += " (direct_messages is on, so direct messages are neither read nor recovered)"
	}
	if len(recovery) > 0 {
		r.Item += " (request_messages is on, so a request message whose post went unanswered is sent again rather than found)"
	}
	r.Item += ": reinstall the app from the manifest (open-conduit init slack prints its create-app URL)"
	if len(direct) > 0 {
		r.Item += ", or turn direct_messages off to do without " + strings.Join(direct, " and ")
	}
	return r
}

func rankSeverity(s string) int {
	switch s {
	case DoctorFail:
		return 2
	case DoctorWarn:
		return 1
	}
	return 0
}
