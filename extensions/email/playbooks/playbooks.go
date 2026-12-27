// Package playbooks holds the instructions an agent follows under Open Conduit
// to work an email thread in turns. Everything that touches the mail goes
// through the email.* toolbelt operations. The host adds them to the Claude
// Code plugin it prepares; a turn starts with /open-conduit:<playbook>.
package playbooks

import _ "embed"

// Thread is the playbook an email binding starts its turns on.
const Thread = "email-thread"

//go:embed email-thread.md
var thread string

// All returns every playbook by name.
func All() map[string]string { return map[string]string{Thread: thread} }
