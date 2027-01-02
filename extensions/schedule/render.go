package schedule

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// renderFiles caps the changed files a rendered trigger lists, and
// renderBody the bytes of a webhook body it shows.
const (
	renderFiles = 20
	renderBody  = 2000
)

// RenderEvent renders a job trigger for an agent job's turn: which job, what
// started the run and, for a code-host delivery, the branch, commit and
// conclusion it names, so the agent need not read them from its context. The
// job's prompt, when it has one, comes before what the sender wrote, and each is
// named, so an agent can tell its instructions from the outside text.
func RenderEvent(e domain.Event, prompt string) (string, bool) {
	p, ok := Payload(e)
	if !ok || p.Job == "" {
		return "", false
	}
	head := fmt.Sprintf("### A run of the %s job", p.Job)
	if p.Trigger != "" {
		head += ": " + p.Trigger
	}
	lines := []string{head}
	add := func(label, v string) {
		if v = strings.TrimSpace(v); v != "" {
			lines = append(lines, label+": "+v)
		}
	}
	event := p.Event
	if event != "" && p.Action != "" {
		event += "." + p.Action
	}
	add("Event", event)
	if branch, ok := strings.CutPrefix(p.Ref, "refs/heads/"); ok {
		add("Branch", branch)
	} else {
		add("Ref", p.Ref)
	}
	add("Commit", p.SHA)
	add("Conclusion", p.Conclusion)
	if len(p.Files) > 0 {
		files := p.Files
		more := ""
		if len(files) > renderFiles {
			files, more = files[:renderFiles], fmt.Sprintf(" and %d more", len(p.Files)-renderFiles)
		}
		add("Files", strings.Join(files, ", ")+more)
	}
	out := strings.Join(lines, "\n") + instructions(prompt)
	body := p.Text
	if body == "" && len(p.Body) > 0 {
		body = string(p.Body)
	}
	if body = strings.TrimSpace(body); body != "" {
		if len(body) > renderBody {
			n := renderBody
			for n > 0 && !utf8.RuneStart(body[n]) {
				n--
			}
			body = body[:n] + "…"
		}
		if prompt != "" {
			body = "What was sent to the job's webhook:\n\n" + body
		}
		out += "\n\n" + body
	}
	return out, true
}

func instructions(prompt string) string {
	if prompt == "" {
		return ""
	}
	return "\n\nWhat to do in this run:\n\n" + prompt
}

// renderManual renders an operator's Event that runs a job with a prompt. What
// the operator sent with it follows in the host's general words.
func renderManual(e domain.Event, job, prompt string) string {
	out := "### A run of the " + job + " job: by hand" + instructions(prompt)
	switch strings.TrimSpace(string(e.Data.Data)) {
	case "", "null", "{}":
		return out
	}
	return out + "\n\n" + extension.RenderEvent(context.Background(), nil, e)
}

// Render words a job's trigger Event for an agent's turn (inproc.Renderer),
// with the job's prompt as the configuration has it now.
func (x *Extension) Render(_ context.Context, e domain.Event) (string, bool) {
	var prompt string
	if e.CorrelationKey != nil && (e.Source == e.CorrelationKey.Source || e.Source == ManualSource) {
		prompt = x.prompt(*e.CorrelationKey)
	}
	if e.Source == ManualSource && prompt != "" {
		job, _ := ParseJobKey(e.CorrelationKey.ExternalID)
		return renderManual(e, job, prompt), true
	}
	return RenderEvent(e, prompt)
}
