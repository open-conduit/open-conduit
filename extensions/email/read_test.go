package email

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/extensions/email/emailtest"
	"github.com/open-conduit/open-conduit/protocol"
)

// An entry's read list keeps each binding to the mail of the addresses it
// gives, in every operation that reads mail, and each Work's own thread stays
// readable whatever it says. Without the list nothing is kept back.
func TestReadListKeepsABindingToSomeAddresses(t *testing.T) {
	t.Parallel()
	const sales = "sales@acme.example"
	all := []string{"bill", "talk", "tosales"}
	for name, c := range map[string]struct {
		read any
		// lists is what a job on each binding may read.
		lists map[string][]string
	}{
		"no list":     {nil, map[string][]string{"sales": all, "agent": all}},
		"some":        {[]any{map[string]any{"binding": "sales", "addresses": []string{"Sales@acme.example"}}}, map[string][]string{"sales": {"tosales"}, "agent": nil}},
		"all of them": {[]any{map[string]any{"binding": "sales"}}, map[string][]string{"sales": all, "agent": nil}},
		"nobody":      {[]any{}, map[string][]string{"sales": nil, "agent": nil}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			set := map[string]any{"addresses": []string{support, sales}}
			if c.read != nil {
				set["read"] = c.read
			}
			r := newRig(t, emailtest.Options{}, set)
			r.send(ana, emailtest.Message{To: []string{support}, Subject: "talk", MessageID: "m@customer.example", Plain: "Hi"})
			for _, m := range [][]byte{withFile("bill", "x@vendor.example", "bill.pdf", "%PDF"), raw("tosales", "From: y@service.example", "To: "+sales)} {
				if err := r.mail.Put(support, m, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			r.receive()
			first, talk := r.from(ana)
			_, bill := r.from("x@vendor.example")
			_, offer := r.from("y@service.example")
			for binding, want := range c.lists {
				a := r.job(binding)
				if got := listedBy(r, a); !slices.Equal(got, want) {
					t.Errorf("%s lists %v, want %v", binding, got, want)
				}
				for subject, message := range map[string]string{"talk": talk.Message, "bill": bill.Message, "tosales": offer.Message} {
					file := fileInput{Message: message, FileID: fileText}
					if slices.Contains(want, subject) {
						r.must(a, OpRead, "", readInput{Message: message})
						r.must(a, OpFile, "", file)
						continue
					}
					contains(t, "the refusal", r.refused(a, OpRead, readInput{Message: message}, "address_not_allowed"), "binding "+binding, "read config")
					r.refused(a, OpFile, file, "address_not_allowed")
				}
				if slices.Contains(want, "bill") {
					r.must(a, OpList, "", listInput{Address: support})
				} else {
					r.refused(a, OpList, listInput{Address: support}, "address_not_allowed")
					contains(t, "the list", fmt.Sprint(r.must(a, OpList, "", listInput{})), "binding "+binding, "read config")
				}
			}
			// The conversation in support's mail reads its own thread.
			w, a := r.work(first)
			r.store.mu.Lock()
			x := r.store.execs[a.ExecutionID]
			x.ExecutorBinding = "agent"
			r.store.execs[a.ExecutionID] = x
			r.store.mu.Unlock()
			r.must(a, OpThread, "", threadInput{})
			r.must(a, OpRead, "", readInput{Message: talk.Message})
			r.must(a, OpFile, "", fileInput{Message: talk.Message, FileID: fileText})
			want := []string{"talk"}
			if c.read == nil {
				want = all
			}
			if got := listedBy(r, a); !slices.Equal(got, want) {
				t.Errorf("work %s lists %v, want %v", w.ID, got, want)
			}
		})
	}
}

func listedBy(r *rig, a extension.Authority) (subjects []string) {
	r.t.Helper()
	for _, m := range r.must(a, OpList, "", listInput{})["messages"].([]any) {
		subjects = append(subjects, fmt.Sprint(m.(map[string]any)["subject"]))
	}
	slices.Sort(subjects)
	return subjects
}

func TestReadListConfig(t *testing.T) {
	t.Parallel()
	for read, ok := range map[string]bool{
		`[]`:                     true,
		`[{"binding": "sales"}]`: true,
		`[{"binding": "sales", "addresses": ["A@x.example"]}]`: true,
		`[{"binding": "sales", "addresses": []}]`:              false,
		`[{"binding": "sales", "addresses": ["b@x.example"]}]`: false,
		`[{"binding": "sales"}, {"binding": "sales"}]`:         false,
		`[{"addresses": ["a@x.example"]}]`:                     false,
		`[{"binding": "sales", "to": ["a@x.example"]}]`:        false,
	} {
		err := ValidateExtension(json.RawMessage(`{"namespace": "email/x", "scope": "desk", "addresses": ["a@x.example"], "admit": {"authors": ["*"]}, "read": `+read+`}`), nil)
		if (err == nil) != ok {
			t.Errorf("read %s: %v, want ok %v", read, err, ok)
		}
	}
}

// The entry type tells config check every binding an entry names, so that one
// its scope doesn't have is refused.
func TestAnEntryNamesItsBindings(t *testing.T) {
	t.Parallel()
	types := New().Types()
	i := slices.IndexFunc(types, func(c inproc.ConfigType) bool { return c.Kind == protocol.ValidateExtension })
	for extra, want := range map[string][]string{
		"": nil,
		`, "send": [{"binding": "report", "to": ["b@x.example"]}], "read": [{"binding": "sales"}, {"binding": "report"}]`: {"report", "sales"},
		`, "send": "nonsense"`: nil,
	} {
		raw := json.RawMessage(`{"namespace": "email/x", "scope": "desk", "addresses": ["a@x.example"], "admit": {"authors": ["*"]}` + extra + `}`)
		if got := types[i].Bindings(raw); !slices.Equal(got, want) {
			t.Errorf("%s names %v, want %v", extra, got, want)
		}
	}
}
