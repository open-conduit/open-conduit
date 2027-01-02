package email

import "github.com/open-conduit/open-conduit/protocol"

// connectionFields describe the email connection's config and secret_refs.
func connectionFields() []protocol.FieldDecl {
	return []protocol.FieldDecl{
		{Name: "username", Help: "what the mailbox signs in as, usually its address"},
		{Name: "imap", Help: `the server mail is read from: {"host": "imap.example.com", "port": 993, "security": "tls", "folder": "INBOX"}, of which only host is required, and "username" when IMAP signs in as something else; security is tls, starttls, or none for a server on this machine`},
		{Name: "smtp", Help: `the server answers are sent through: {"host": "smtp.example.com", "port": 465, "security": "tls"}; port 587 starts with starttls`},
		{Name: "platform", Help: `{"url": "https://…"}: a hosted platform's own mail service, in place of username, imap and smtp`},
		{Name: SecretPassword, Help: "the mailbox's password, or the app password its provider gives out; needed with imap and smtp", Secret: true},
		{Name: SecretSigning, Help: "signs the requests between the daemon and a platform, both ways; needed with platform", Secret: true},
	}
}

// entryFields describe an email entry's config.
func entryFields() []protocol.FieldDecl {
	return []protocol.FieldDecl{
		{Name: "namespace", Help: "stable source identity and correlation-key source", Required: true},
		{Name: "scope", Help: "the containing scope's id, which it is when left out"},
		{Name: "addresses", Help: "every address the entry answers for: the mailbox's own first, then its aliases and any address forwarded to it. Mail to any other address in the mailbox is ignored", Required: true},
		{Name: "admit", Help: `{"authors": ["ana@example.com", "example.com"]}: whose messages start conversations and are heard in them, by address or by domain ("*" is anyone), once DKIM or SPF ties the message to the From address's domain. "lists": true also hears mail through a mailing list or group; "automatic": true, mail a system sent (an invoice, an alert), which is never answered`, Required: true},
		{Name: "authentication_results", Help: "the mail server whose SPF and DKIM verdicts to trust: the first word of the Authentication-Results header it adds, such as mx.google.com. Without it, only a DKIM signature the daemon checks itself counts"},
		{Name: "daily_limit", Help: "how many messages from one sender are heard in a day", Default: "100"},
		{Name: "acknowledge", Help: `{"enabled": true, "text": "…"}: a short answer, once a day, to people who aren't admitted; never to automatic mail`},
		{Name: "reply_all", Help: "whether an answer is copied to everyone on the message it answers; false answers its sender alone", Default: "true"},
		{Name: "failure_replies", Help: `{"enabled": true, "text": "…", "reasons": {"auth": "…"}}: one answer, to its sender alone, for a message whose run failed and isn't retried within a minute, by the failure's reason, else text; or that waits, by usage_limit, secret_unavailable, provider_unavailable (an outage), person_budget (told even without this) or a runner's refusal code. {resets_at} is when that ends, in UTC`},
		{Name: "send", Help: `[{"binding": "agent", "to": ["ana@example.com"]}]: the bindings whose agent may write a new email (email.send), and the addresses each may write to; without it, only answers are sent`},
		{Name: "read", Help: `[{"binding": "sales", "addresses": ["sales@example.com"]}]: the only bindings whose agent may read mail outside its own thread (email.list, email.read, email.file), and to which of the entry's addresses (all of them without addresses). Without it, every binding granted those may read all the entry's mail; [] lets none`},
		{Name: "history_hours", Help: "how long the log of mail is kept, and how far back email.list reads, up to 2160", Default: "336"},
		{Name: "reconcile_seconds", Help: "how often the mailbox is read besides when its server says there is new mail", Default: "60, or 600 while the server says so (IDLE)"},
		{Name: "projection", Help: `{"dry_run": true}: send nothing`},
	}
}

// routeFields describe an email route's config.
func routeFields() []protocol.FieldDecl {
	return []protocol.FieldDecl{
		{Name: "addresses", Help: "the addresses whose conversations the route takes, each one of an entry of the scope (every address of theirs without it); a conversation stays on the route it began on"},
	}
}
