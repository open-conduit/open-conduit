package email

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/extensions/email/emailtest"
)

func (r *rig) putSpam(raw []byte, at time.Time) {
	r.t.Helper()
	if err := r.mail.PutSpam(support, raw, at); err != nil {
		r.t.Fatal(err)
	}
}

// A message the provider took for spam is one doctor warns of, by the rules of
// who is heard, and nobody else's is. It is left as it was, unread, and is no
// agent's to see until a person says it isn't spam.
func TestDoctorSaysWhatIsInTheSpamFolder(t *testing.T) {
	t.Parallel()
	for _, marks := range []string{"", "plain"} {
		t.Run("marks "+marks, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, emailtest.Options{Spam: marks}, nil)
			_, items := r.check()
			contains(t, "doctor", items, "0 messages heard in the last 7 days (doctor --check-secrets also looks in the mailbox's spam folder)")

			signed := func(m []byte) []byte { return r.mail.Signed(m, "customer.example") }
			now := r.now()
			for _, m := range [][]byte{
				r.mail.Signed(raw("stranger", "From: x@evil.example"), "evil.example"),
				signed(raw("elsewhere", "To: alex@acme.example")),
				signed(raw("blind", "To: alex@acme.example", "Delivered-To: "+support)),
				signed(raw("robot", "Auto-Submitted: auto-generated")),
				signed(raw("newsletter", "List-Unsubscribe: <https://customer.example/stop>")),
				raw("own", "From: "+support),
				[]byte("no header at all"),
			} {
				r.putSpam(m, now)
			}
			r.putSpam(signed(raw("old")), now.Add(-lately-time.Hour))
			c, items := r.deepCheck()
			if c.Status != inproc.CheckOK || c.Code != "verified" {
				t.Fatalf("with nothing it would hear: %+v", c)
			}
			contains(t, "doctor", items, "signed in to 127.0.0.1", `the spam folder "`+emailtest.SpamFolder+`" has no message from the last 7 days that the entry would hear`)

			at := now.Add(-time.Hour)
			r.putSpam(signed(raw("lost", "From: "+bob)), at)
			r.putSpam(signed(raw("before", "From: "+ana)), now.Add(-lately+time.Hour))
			c, items = r.deepCheck()
			if c.Status != inproc.CheckWarn || c.Code != "mail_in_spam" {
				t.Fatalf("with two messages it would hear: %+v", c)
			}
			contains(t, "doctor", items, "has 2 messages from the last 7 days that the entry would hear", "it is from "+bob+", at "+stamp(at.Truncate(time.Second)), "to the inbox, by marking it as not spam")

			r.receive()
			if got := r.accepted(); len(got) != 0 {
				t.Fatalf("%d messages were taken in from the spam folder", len(got))
			}
			if messages, unread, err := r.mail.Spam(support); err != nil || messages != 10 || unread != 10 {
				t.Fatalf("the spam folder has %d messages, %d unread (%v), want all 10 as they were", messages, unread, err)
			}

			if err := r.mail.NotSpam(support); err != nil {
				t.Fatal(err)
			}
			r.receive()
			if _, p := r.from(bob); !p.Heard || p.Subject != "lost" {
				t.Fatalf("once it isn't spam: %+v", p)
			}
			if c, _ := r.deepCheck(); c.Status != inproc.CheckOK {
				t.Fatalf("once nothing is there, doctor still says %+v", c)
			}
			if _, items := r.check(); strings.Contains(items, "--check-secrets") {
				t.Errorf("doctor points to the spam folder though mail is heard:\n%s", items)
			}
		})
	}
}

// Doctor says so when it can't tell what is in the spam folder, and doesn't
// take the mailbox for broken.
func TestDoctorCannotTellWhatIsSpam(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ spam, status, code, say string }{
		{"unmarked", inproc.CheckOK, "verified", "its server doesn't say which folder is for spam"},
		{"missing", inproc.CheckInfo, "spam_unchecked", `its spam folder couldn't be looked in: the folder "` + emailtest.SpamFolder + `" couldn't be opened`},
	} {
		t.Run(c.spam, func(t *testing.T) {
			t.Parallel()
			got, items := newRig(t, emailtest.Options{Spam: c.spam}, nil).deepCheck()
			if got.Status != c.status || got.Code != c.code {
				t.Errorf("%+v", got)
			}
			contains(t, "doctor", items, "signed in to 127.0.0.1", c.say)
		})
	}
}

// An entry that hears anyone is told what is in the spam folder without a
// warning, since most of it is spam, and a folder full of it is only looked at
// in part.
func TestSpamOfAnEntryThatHearsAnyone(t *testing.T) {
	t.Parallel()
	r := newRig(t, emailtest.Options{}, map[string]any{"admit": map[string]any{"authors": []string{"*", "customer.example"}}})
	for i := range maxSpam + 1 {
		r.putSpam(raw(fmt.Sprint("s", i), "From: x@evil.example"), r.now())
	}
	c, items := r.deepCheck()
	if c.Status != inproc.CheckInfo || c.Code != "mail_in_spam" {
		t.Fatalf("strangers' mail alone: %+v", c)
	}
	contains(t, "doctor", items, "has 500 messages among its latest 500 that the entry would hear")
	r.putSpam(raw("ana's"), r.now())
	if c, _ := r.deepCheck(); c.Status != inproc.CheckWarn {
		t.Fatalf("with mail from somebody admit.authors names: %+v", c)
	}
}

// A server that never says what folders there are doesn't hold doctor up past
// the time it has to look.
func TestASpamFolderThatNeverAnswers(t *testing.T) {
	t.Parallel()
	r := newRig(t, emailtest.Options{Spam: "stuck"}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	e := r.x.list()[0]
	var code string
	note := e.mail().(*mailbox).spamNote(ctx, e.settings(), r.now(), func(_, c string) { code = c })
	if code != "spam_unchecked" || !strings.Contains(note, "took too long to answer") {
		t.Fatalf("%s: %s", code, note)
	}
}
