package slack

import "github.com/open-conduit/open-conduit/protocol"

// connectionFields describe the slack connection's config and secret_refs
// for the operator's catalogue (manifest fields).
func connectionFields() []protocol.FieldDecl {
	return []protocol.FieldDecl{
		{Name: "api_url", Default: "https://slack.com/api"},
		{Name: SecretBotToken, Help: "xoxb-…", Required: true, Secret: true},
		{Name: SecretAppToken, Help: "xapp-… for Socket Mode", Secret: true},
		{Name: SecretSigning, Help: "verifies the connection's Events API and interactivity Request URLs (POST /slack/<connection>, POST /slack/<connection>/interactivity) for its receiver http entries", Secret: true},
	}
}

// entryFields describe a slack entry's config.
func entryFields() []protocol.FieldDecl {
	return []protocol.FieldDecl{
		{Name: "namespace", Help: "stable source identity and correlation-key source", Required: true},
		{Name: "scope", Help: "the containing scope's id, which it is when left out"},
		{Name: "team", Help: "the ID of the workspace the app is installed in (T…)", Required: true},
		{Name: "channels", Help: "1-100 channel IDs to observe; none needs direct_messages"},
		{Name: "admit", Help: `{"authors": ["member", "external"]}: whose messages start conversations and are heard in them. member is anyone of the workspace the entry is installed in, and is required; external is someone of another workspace, in a shared channel or a direct message; "*" is everyone`, Default: "member"},
		{Name: "direct_messages", Help: `{"users": ["U…"]} or {"anyone": true}: a direct message with the app starts Work, from those people only; anyone is anyone of the workspace the entry is installed in`},
		{Name: "start", Help: "what starts a conversation in a channel: all is any person's top-level message, mention only a message that mentions the app, which needs bot_user_id. A route can set its own for its channels; neither applies to direct messages", Default: "all", Options: []string{"all", "mention"}},
		{Name: "bot_user_id", Help: "the app's bot user (U…), which a mention is of; needed for start mention, and to open a thread again once its conversation has ended"},
		{Name: "start_window_hours", Help: "how old a message may be when it is first received and still start a conversation, up to history_hours", Default: "24"},
		{Name: "claim_from", Help: "registration (threads begun since this daemon first registered the channel), all, or an RFC 3339 time", Default: "registration"},
		{Name: "earlier_daemon_stopped_at", Help: "when an earlier daemon that ran the app stopped for good with its state lost, as an RFC 3339 time: a message written after it may claim a thread that daemon replied in, as claim_from allows. Never set it while that daemon may still run, or both answer"},
		{Name: "history_hours", Help: "how far back a reconcile reads, up to 2160", Default: "336"},
		{Name: "refresh_minutes", Help: "how long an unchanged thread isn't read again, and so how late a reconcile may see an edited reply, 1-1440", Default: "60"},
		{Name: "reconcile_seconds", Help: "this entry's reconcile interval, up to history_hours (default settings.reconcile_seconds); longer means a lost delivery stays lost longer"},
		{Name: "history_page_size", Help: "messages per history or replies call, 1-200; 15 for a commercially distributed non-Marketplace app", Default: "200"},
		{Name: "receiver", Default: "socket", Options: []string{"socket", "http", "none"}, Help: "how messages and button presses arrive: Socket Mode, the HTTP Request URLs, or neither (reconcile only, and no buttons: a prompt is answered by a reply in its thread)"},
		{Name: "signing_secret", Help: "names a selected scope secret that verifies the entry's own routes (POST /slack/<scope>/<entry> and its /interactivity); without it, receiver http takes the connection's"},
		{Name: "projection", Help: `{"disabled", "dry_run", "format": "markdown" (default, text read as standard markdown) or "mrkdwn" (Slack's own syntax)}`},
		{Name: "post", Help: `[{"binding": "nightly", "channels": ["C…"], "follow_up": {"grants": ["…"]}}]: the bindings whose agent may post a new message (slack.post), and the entry's channels each may post in; with follow_up, a reply to the post once its Work has finished starts new Work on that binding, with only the grants named`},
		{Name: "progress", Help: `{"enabled": true, "after_seconds": 60, "stop": ["slack:U…"], "titles": {"done": "…"}}: a reaction on each person's message that follows its run, and one live progress message in the thread for a run that hands off work, waits on something or goes on for after_seconds (default 60; 0 for every run at once), with a Stop button for those listed; titles sets your own words by state`},
		{Name: "identities", Help: "a binding's own name and icon: [{binding, username, icon_emoji or icon_url}]"},
		{Name: "request_messages", Help: `{"enabled": true}: a direct message to each Slack person a request names as a responder, with its buttons, changed to the result once it settles`},
		{Name: "uploads", Help: "turns slack.upload on: {max_bytes (default and at most 1 GiB, what Slack takes), media_types: [\"image/png\", \"image/*\" or \"*/*\"]}, checked before anything is sent"},
		{Name: "feedback", Help: `{"enabled": true, "bindings": ["…"]}: thumbs up and down below replies, of the bindings listed or of every binding`},
		{Name: "failure_replies", Help: `{"enabled": true, "text": "…", "reasons": {"auth": "…"}}: one reply in the thread for a person's message whose run failed and isn't retried within a minute, by the failure's reason, else text; or waits, by usage_limit, secret_unavailable, provider_unavailable (an outage), person_budget (told even without this) or a runner's refusal code. {resets_at} is when that ends, in the reader's time zone`},
		{Name: "child_requests", Help: "true shows the requests of a conversation's child Work (an approval, a question) in its thread, with buttons when a Slack person may answer", Default: "false"},
	}
}

// routeFields describe a slack route's config.
func routeFields() []protocol.FieldDecl {
	return []protocol.FieldDecl{
		{Name: "channels", Help: "the channel IDs the route takes, each one an entry of the scope watches; without channels or direct_messages it takes everything its entries do"},
		{Name: "direct_messages", Help: "true takes direct messages with the app, besides any channels listed", Default: "false"},
		{Name: "start", Help: "all or mention: what starts a conversation in the channels the route takes, in place of the entry's start. The first route that takes a channel decides, so a later one never starts what it refused", Options: []string{"all", "mention"}},
		{Name: "users", Help: "the only Slack user IDs (U… or W…) whose messages start a conversation on the route, where anyone the entry admits does without it; anyone else's goes on to the next route. It lets in nobody the entry doesn't, and anyone the entry admits is heard in a conversation that is open"},
	}
}
