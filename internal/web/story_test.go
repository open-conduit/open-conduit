package web

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

// TestSendMessage: what a person writes goes to the Work as an operator's
// message, and nothing blank or too long does.
func TestSendMessage(t *testing.T) {
	f, s := example(t)
	h := s.Handler(addr)
	post := func(text string) string {
		return do(h, "POST", "/work/message", url.Values{"csrf": {s.csrf}, "work": {"w-wait"}, "text": {text}, "back": {"/work?id=w-wait"}}, s).Body.String()
	}
	post(" Any news? ")
	const want = `event:operator.message shop/w-wait {"text":"Any news?"}`
	if len(f.controls) != 1 || f.controls[0] != want {
		t.Fatalf("sent %q", f.controls)
	}
	post("  ")
	post(strings.Repeat("x", 20_000))
	if len(f.controls) != 1 {
		t.Fatalf("a refused message was sent: %d", len(f.controls))
	}
}

// TestMessageBoxIsOfferedWhereItIsRead: the box shows only where writing
// reaches the Work, and says when.
func TestMessageBoxIsOfferedWhereItIsRead(t *testing.T) {
	_, s := example(t)
	h := s.Handler(addr)
	for id, want := range map[string]string{
		"w-wait": "starts a run", "w-idle": "starts a run", "w-run": "when this run ends", "w-queue": "when its next run starts", "w-fail": "starts a run",
		"w-ask": "", "w-held": "", "w-done": "",
	} {
		m := viewAt(t, h, s, "/work?id="+id).Work.Message
		if (m == nil) != (want == "") || m != nil && !strings.Contains(m.Note, want) {
			t.Errorf("%s: %+v, want %q", id, m, want)
		}
	}
}

func TestCameOf(t *testing.T) {
	said := storyItem{Kind: "said", Speaker: "work", At: 15, Text: "replied", Body: "answer"}
	worded := stretch{A: 10, B: 20, Summary: "Triaged.", Result: "result", worded: true, lead: "Triaged."}
	value := stretch{A: 10, B: 20, Summary: "Triaged.", Result: "{}", lead: "Triaged."}
	failed := stretch{A: 10, B: 20, Tone: "fail", Summary: "Gave up.", Result: "result", worded: true}
	for name, c := range map[string]struct {
		story []storyItem
		runs  []stretch
		want  cameView
	}{
		"nothing yet":            {nil, []stretch{{A: 10}}, cameView{}},
		"answered in its run":    {[]storyItem{said}, []stretch{{A: 10, B: 20, Summary: "Answered."}}, cameView{At: 15, Text: "replied", Body: "answer"}},
		"a later run":            {[]storyItem{said}, []stretch{{A: 10, B: 20}, {A: 30, B: 40, Summary: "Merged."}}, cameView{At: 15, Text: "replied", Body: "answer", Since: "Merged."}},
		"a later failure":        {[]storyItem{said}, []stretch{{A: 10, B: 20}, {A: 30, B: 40, Tone: "fail", Summary: "No key."}}, cameView{At: 15, Text: "replied", Body: "answer", Since: "No key.", Failed: true}},
		"refused a runner":       {nil, []stretch{{A: 10, B: 20, Refused: true, Summary: "No runner."}, {A: 30}}, cameView{}},
		"refused after a run":    {nil, []stretch{{A: 10, B: 20, Summary: "Merged."}, {A: 30, B: 40, Refused: true, Summary: "No runner."}}, cameView{At: 20, Body: string(prose("Merged."))}},
		"refused after failing":  {nil, []stretch{{A: 10, B: 20, Tone: "fail", Summary: "No key."}, {A: 30, B: 40, Refused: true, Summary: "No runner."}}, cameView{Since: "No key.", Failed: true}},
		"a result":               {nil, []stretch{worded}, cameView{At: 20, Summary: "Triaged.", Body: "result"}},
		"a result, then a run":   {nil, []stretch{worded, {A: 30, B: 40, Summary: "Merged."}}, cameView{At: 20, Summary: "Triaged.", Body: "result", Since: "Merged."}},
		"a result, and running":  {nil, []stretch{worded, {A: 30}}, cameView{At: 20, Summary: "Triaged.", Body: "result"}},
		"a result after a reply": {[]storyItem{said}, []stretch{worded}, cameView{At: 20, Summary: "Triaged.", Body: "result"}},
		"a reply after a result": {[]storyItem{{Kind: "said", Speaker: "work", At: 35, Text: "replied", Body: "answer"}}, []stretch{worded, {A: 30, B: 40}}, cameView{At: 35, Text: "replied", Body: "answer"}},
		"a value":                {nil, []stretch{value}, cameView{At: 20, Summary: "Triaged.", Body: "{}"}},
		"a value after a reply":  {[]storyItem{said}, []stretch{value}, cameView{At: 15, Text: "replied", Body: "answer"}},
		"failed with a result":   {nil, []stretch{failed}, cameView{At: 20, Body: "result", Since: "Gave up.", Failed: true}},
		"an old failure is past": {nil, []stretch{{A: 10, B: 20, Tone: "fail", Summary: "No key."}, {A: 30, B: 40}}, cameView{}},
	} {
		got := cameOf(c.story, c.runs)
		if got.At != c.want.At || got.Text != c.want.Text || got.Summary != c.want.Summary || got.Body != c.want.Body || got.Since != c.want.Since || got.Failed != c.want.Failed {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func TestStoryWithoutDescriptions(t *testing.T) {
	// A daemon or extension that describes nothing: today's labels, for the
	// Events that started something.
	w := newWork(client.Work{ID: "w", State: "ready"}, nil, nil, testNow)
	w.Events = []client.Event{{ID: "e1", Type: "acme.order.placed", OccurredAt: testNow.Format(time.RFC3339)}, {ID: "e2", Type: "acme.order.seen"}}
	w.Turns = []turnInfo{{Run: client.Run{Trigger: &client.Trigger{ID: "e1"}}, Number: 1}}
	m := rowMaker{sources: func() map[string]string { return nil }}
	if got := m.story(w, nil); len(got) != 1 || got[0].Text != "Order placed" || got[0].Kind != "note" {
		t.Fatalf("%+v", got)
	}
}

// TestFollowed: a run refused a runner says when it was tried again, and a
// failure before it what the next run to start came to.
func TestFollowed(t *testing.T) {
	const s = int64(1000)
	fail, refused := stretch{A: 0, B: 10 * s, Tone: "fail"}, stretch{A: 40 * s, B: 41 * s, Refused: true, until: "a runner is free"}
	unanswered := refused
	unanswered.until = "the service answers"
	for name, c := range map[string]struct {
		runs []stretch
		want []string
	}{
		"refused, then run":         {[]stretch{refused, {A: 71 * s, B: 80 * s}}, []string{"It was tried again 30 seconds later.", ""}},
		"refused, and waiting":      {[]stretch{refused}, []string{""}},
		"failed, refused, then run": {[]stretch{fail, refused, {A: 55 * s, B: 80 * s}}, []string{"It was tried again 45 seconds later, and that run finished.", "It was tried again 14 seconds later.", ""}},
		"failed, and waiting":       {[]stretch{fail, refused}, []string{"It is to be tried again when a runner is free.", ""}},
		"failed, then an outage":    {[]stretch{fail, unanswered}, []string{"It is to be tried again when the service answers.", ""}},
	} {
		followed(c.runs)
		for i, r := range c.runs {
			if r.Followed != c.want[i] {
				t.Errorf("%s: run %d: %q, want %q", name, i+1, r.Followed, c.want[i])
			}
		}
	}
}
