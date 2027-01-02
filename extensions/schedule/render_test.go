package schedule_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension/inproc"
	sc "github.com/open-conduit/open-conduit/extensions/schedule"
	"github.com/open-conduit/open-conduit/protocol"
)

// An agent job's turn reads what started it: a failed check suite names the
// branch, commit and conclusion.
func TestRenderEventNamesTheDelivery(t *testing.T) {
	job := sc.Job{Name: "red-main", On: &sc.Trigger{Events: []string{"check_suite.completed"}, Branches: []string{"main"}, Conclusions: []string{"failure"}}}
	d := sc.Delivery{EventID: "e1", ID: "d1", Event: "check_suite", Action: "completed", Ref: "refs/heads/main", SHA: "abc1234def", Conclusion: "failure"}
	text, ok := sc.RenderEvent(sc.EventTrigger("schedule/eng", job, d, domain.Event{ID: "e1"}), "")
	if !ok {
		t.Fatal("a job trigger was not rendered")
	}
	for _, want := range []string{"### A run of the red-main job: check_suite.completed abc1234 failure", "Event: check_suite.completed", "Branch: main", "Commit: abc1234def", "Conclusion: failure"} {
		if !strings.Contains(text, want) {
			t.Errorf("rendered trigger lacks %q:\n%s", want, text)
		}
	}
	// A webhook body is shown, and other schemas are left to other renderers.
	data, _ := json.Marshal(sc.TriggerPayload{Job: "poke", Kind: sc.KindWebhook, Trigger: "webhook", Text: strings.Repeat("é", 1500)})
	text, ok = sc.RenderEvent(domain.Event{Type: sc.TypeWebhook, Data: domain.Payload{Schema: sc.SchemaTrigger, Data: data}}, "")
	if !ok || !strings.HasSuffix(text, "…") || !strings.Contains(text, "### A run of the poke job: webhook") || !utf8.ValidString(text) {
		t.Fatalf("webhook trigger: %q", text[:80])
	}
	if _, ok := sc.RenderEvent(domain.Event{Type: "github.issue.open", Data: domain.Payload{Schema: "github.issue.v1", Data: []byte(`{}`)}}, ""); ok {
		t.Fatal("rendered another extension's Event")
	}
}

// The host renders a job's trigger through the extension's own Renderer, as
// it would any in-process extension's, and leaves other Events to the next.
func TestExtensionRendersItsTriggers(t *testing.T) {
	var r inproc.Renderer = sc.New()
	job := sc.Job{Name: "red-main", On: &sc.Trigger{Events: []string{"check_suite.completed"}}}
	d := sc.Delivery{EventID: "e1", ID: "d1", Event: "check_suite", Action: "completed", SHA: "abc1234def", Conclusion: "failure"}
	if text, ok := r.Render(context.Background(), sc.EventTrigger("schedule/eng", job, d, domain.Event{ID: "e1"})); !ok || !strings.Contains(text, "failure") {
		t.Fatalf("trigger rendered %v: %q", ok, text)
	}
	if _, ok := r.Render(context.Background(), domain.Event{ID: "e2", Type: "github.delivery"}); ok {
		t.Fatal("rendered an Event that is not a job trigger")
	}
}

// A job's prompt is shown with every kind of trigger, as the configuration has
// it when the run is told of it, and apart from what a sender wrote.
func TestRenderShowsTheJobsPrompt(t *testing.T) {
	x := sc.New()
	configure := func(prompt string) {
		raw, _ := json.Marshal(map[string]any{"namespace": "schedule/ops", "scope": "ops", "webhook_secret": "hook", "jobs": []map[string]any{
			{"name": "report", "cron": "0 7 * * *", "prompt": prompt, "on": map[string]any{"webhook": true, "events": []string{"push"}}}, {"name": "other"}}})
		x.Configure(context.Background(), protocol.ConfigureParams{Generation: "g", Entries: []protocol.ConfigEntry{{ScopeID: "ops", Type: sc.Type, Name: "jobs", Config: raw, Secrets: []string{"hook"}}}})
	}
	trigger := func(typ, source, job, schema, data string) domain.Event {
		return domain.Event{ID: "e", Type: typ, Source: source, CorrelationKey: &domain.CorrelationKey{Source: "schedule/ops", ExternalID: sc.JobKey(job)}, Data: domain.Payload{Schema: schema, Data: []byte(data)}}
	}
	configure("Write the weekly report.")
	const told = "What to do in this run:\n\nWrite the weekly report."
	for kind, e := range map[string]domain.Event{
		"timer":   trigger(sc.TypeSlot, "schedule/ops", "report", sc.SchemaTrigger, `{"job":"report","kind":"timer","trigger":"cron 2026-10-21 07:00 UTC"}`),
		"event":   trigger(sc.TypeEvent, "schedule/ops", "report", sc.SchemaTrigger, `{"job":"report","kind":"event","trigger":"push abc1234","sha":"abc1234def"}`),
		"webhook": trigger(sc.TypeWebhook, "schedule/ops", "report", sc.SchemaTrigger, `{"job":"report","kind":"webhook","trigger":"webhook","text":"from outside"}`),
		"manual":  trigger("schedule.run", sc.ManualSource, "report", "", `{"note":"just the totals"}`),
	} {
		text, ok := x.Render(context.Background(), e)
		if !ok || !strings.HasPrefix(text, "### A run of the report job: ") || !strings.Contains(text, told) {
			t.Errorf("%s: %v\n%s", kind, ok, text)
		}
		switch kind {
		case "webhook":
			if !strings.HasSuffix(text, told+"\n\nWhat was sent to the job's webhook:\n\nfrom outside") {
				t.Errorf("the body isn't told apart from the prompt:\n%s", text)
			}
		case "manual":
			if !strings.Contains(text, "just the totals") {
				t.Errorf("what the operator sent is missing:\n%s", text)
			}
		}
	}
	configure("Write it in French.")
	if text, _ := x.Render(context.Background(), trigger(sc.TypeSlot, "schedule/ops", "report", sc.SchemaTrigger, `{"job":"report"}`)); !strings.Contains(text, "in French") || strings.Contains(text, "weekly") {
		t.Errorf("after an edit: %s", text)
	}
	// A job without one reads as before, and a run that ended isn't a trigger.
	if text, ok := x.Render(context.Background(), trigger(sc.TypeSlot, "schedule/ops", "other", sc.SchemaTrigger, `{"job":"other"}`)); !ok || text != "### A run of the other job" {
		t.Errorf("no prompt: %v %q", ok, text)
	}
	if _, ok := x.Render(context.Background(), trigger("schedule.run", sc.ManualSource, "other", "", `{}`)); ok {
		t.Error("rendered a manual run of a job without a prompt")
	}
	if text, ok := x.Render(context.Background(), trigger(sc.TypeRunCompleted, "schedule/ops", "report", sc.SchemaRun, `{"job":"report"}`)); ok {
		t.Errorf("told who waits on the job to do it: %s", text)
	}
}
