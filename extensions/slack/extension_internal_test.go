package slack

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
)

// A Socket Mode receiver is not started by configure but by the sockets
// task, which runs once the host has registered the entry's source; and a
// delivery the host refuses (an unregistered source) fails the entry's
// doctor check instead of leaving it ok.
func TestSocketsStartAfterRegistrationAndRefusalsShow(t *testing.T) {
	refused := errors.New("no such source")
	x := New()
	x.h = inproc.Host{Deliver: func(context.Context, string, extension.Delivery) error { return refused }}
	client, err := NewClient(ConnectionConfig{APIURL: "http://127.0.0.1:1"}, func(context.Context, string) (string, error) { return "", ErrCredential }, ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	settings := Settings{Namespace: "slack/T1", Receiver: ReceiverSocket}
	projector, err := NewProjector(ProjectorOptions{Store: claimStore{&claimTx{}}, Client: client, Settings: settings})
	if err != nil {
		t.Fatal(err)
	}
	s := &source{name: "slack/eng/e", settings: live(settings), client: client, projector: projector, socket: NewSocket(client, SocketOptions{})}
	x.sources[s.settings.get().Namespace] = s
	if s.stop != nil {
		t.Fatal("a receiver started before the sockets task")
	}
	if err := x.push(s)(context.Background(), extension.Delivery{}); !errors.Is(err, refused) {
		t.Fatalf("push: %v", err)
	}
	if c := x.check(context.Background(), protocol.CheckConfig{}); c.Status != inproc.CheckFail || c.Code != "deliver_failed" || !strings.Contains(strings.Join(c.Items, " "), "deliveries refused") {
		t.Fatalf("check after a refused delivery: %+v", c)
	}
	x.h.Deliver = func(context.Context, string, extension.Delivery) error { return nil }
	_ = x.push(s)(context.Background(), extension.Delivery{})
	if c := x.check(context.Background(), protocol.CheckConfig{}); c.Code == "deliver_failed" {
		t.Fatalf("a refusal outlived a delivery that succeeded: %+v", c)
	}
	x.Stop()
	if err := x.startSockets(context.Background()); err != nil || s.stop != nil {
		t.Fatalf("a receiver started after Stop: %v", err)
	}
}

// claimTx is the slice of a storage.Tx the claim records use.
type claimTx struct {
	storage.Tx
	kv    map[string][]byte
	works map[domain.ID]bool
}

func (t *claimTx) Get(ns, key string) ([]byte, error) {
	if v, ok := t.kv[ns+"|"+key]; ok {
		return v, nil
	}
	return nil, storage.ErrNotFound
}
func (t *claimTx) Put(ns, key string, v []byte) error           { t.kv[ns+"|"+key] = v; return nil }
func (t *claimTx) Delete(ns, key string) error                  { delete(t.kv, ns+"|"+key); return nil }
func (t *claimTx) List(string, string) ([]storage.Entry, error) { return nil, nil }
func (t *claimTx) Work(id domain.ID) (domain.Work, error) {
	if t.works[id] {
		return domain.Work{ID: id}, nil
	}
	return domain.Work{}, storage.ErrNotFound
}

type claimStore struct{ tx *claimTx }

func (s claimStore) Transact(_ context.Context, _ storage.Guard, fn func(storage.Tx) error) error {
	return fn(s.tx)
}

// A thread is recorded as an earlier daemon's only when a marker in it
// names Work this daemon has no record of: a reply of another entry's
// Work that exists here (two entries sharing a channel) records nothing. The
// record says when the latest such reply was posted, and those the entry's
// earlier_daemon_stopped_at covers aren't among the threads refused.
func TestForeignRecordsOnlyWorkUnknownHere(t *testing.T) {
	tx := &claimTx{kv: map[string][]byte{}, works: map[domain.ID]bool{"work/other-entry": true}}
	x := New()
	x.h = inproc.Host{Store: claimStore{tx}}
	s := Settings{Namespace: "slack/T1"}
	entry := live(s)
	at := time.Unix(1700000000, 0).UTC()
	find := func(marked map[string]Marks) string {
		t.Helper()
		got, err := x.foreign(entry)(context.Background(), "C1", marked)
		if err != nil {
			t.Fatal(err)
		}
		kept := slices.DeleteFunc(slices.Collect(maps.Keys(got)), func(t string) bool { return !entry.get().keeps(got[t]) })
		slices.Sort(kept)
		return strings.Join(kept, ",")
	}
	marked := map[string]Marks{
		"1700000000.000001": {"work/other-entry": {Last: at.Add(time.Hour)}},
		"1700000000.000002": {"work/gone": {Last: at.Add(time.Minute)}, "work/gone-too": {Last: at.Add(time.Second)}},
		"1700000000.000003": {"work/other-entry": {Last: at.Add(time.Hour)}, "work/gone": {Last: at.Add(2 * time.Minute)}},
	}
	if got := find(marked); got != "1700000000.000002,1700000000.000003" {
		t.Fatalf("refused %v", got)
	}
	if _, ok := x.book.Foreign(s.Namespace, "C1", "1700000000.000001"); ok {
		t.Fatal("the book disagrees with the records")
	}
	for thread, want := range map[string]time.Time{"1700000000.000002": at.Add(time.Minute), "1700000000.000003": at.Add(2 * time.Minute)} {
		if last, ok := x.book.Foreign(s.Namespace, "C1", thread); !ok || !last.Last.Equal(want) {
			t.Fatalf("thread %s: latest reply %v %v, want unknown Work's at %v", thread, last, ok, want)
		}
	}
	s.EarlierStopped = at.Add(90 * time.Second)
	entry.set(s)
	if got := find(marked); got != "1700000000.000003" {
		t.Fatalf("refused %v once the earlier daemon is said to have stopped", got)
	}
	// Another reply since shows that a daemon still runs.
	if got := find(map[string]Marks{"1700000000.000002": {"work/gone": {Last: at.Add(time.Hour)}}}); got != "1700000000.000002" {
		t.Fatalf("refused %v after another reply", got)
	}
	var rec claimRecord
	if raw, err := tx.Get(ClaimNamespace, foreignKey(s.Namespace, "C1", "1700000000.000002")); err != nil || json.Unmarshal(raw, &rec) != nil || !rec.Last.Equal(at.Add(time.Hour)) {
		t.Fatalf("recorded %+v (%v), want the later reply", rec, err)
	}
	if _, err := tx.Get(ClaimNamespace, foreignKey(s.Namespace, "C1", "1700000000.000001")); err == nil {
		t.Fatal("another entry's thread was recorded durably")
	}
}

// A receiver http entry says both Request URLs its app needs, the
// connection's when the connection names the signing secret, and each is
// one the extension serves. A Socket Mode entry has none.
func TestAddresses(t *testing.T) {
	x := New()
	for _, s := range []*source{
		{name: "slack/eng/a", connection: "app", shared: true, settings: live(Settings{Namespace: "slack/A", Receiver: ReceiverHTTP})},
		{name: "slack/eng/b", connection: "own", settings: live(Settings{Namespace: "slack/B", Receiver: ReceiverHTTP, SigningSecret: "sign"})},
		{name: "slack/eng/c", connection: "app", shared: true, settings: live(Settings{Namespace: "slack/C", Receiver: ReceiverSocket})},
		{name: "slack/eng/d", connection: "own", settings: live(Settings{Namespace: "slack/D", Receiver: ReceiverHTTP})},
	} {
		x.sources[s.settings.get().Namespace] = s
	}
	as, err := x.DeliveryAddresses(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, a := range as {
		if err := a.Validate(); err != nil || a.Secret || x.Webhook(strings.TrimPrefix(a.Path, "/slack/")) == nil {
			t.Errorf("%+v: %v, or not served", a, err)
		}
		got = append(got, a.Source+"["+a.Name+"]="+a.Path)
	}
	want := "slack/eng/a[events]=/slack/app slack/eng/a[interactivity]=/slack/app/interactivity slack/eng/b[events]=/slack/eng/b slack/eng/b[interactivity]=/slack/eng/b/interactivity"
	if strings.Join(got, " ") != want {
		t.Fatalf("addresses\n%s\nwant\n%s", strings.Join(got, " "), want)
	}
}

// A large file takes a while to send. When its channel is taken off the
// entry's list meanwhile, it is never shared there.
func TestAFileIsNotSharedInAChannelTakenAwayWhileItIsSent(t *testing.T) {
	var called []string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = append(called, strings.Trim(r.URL.Path, "/"))
		_, _ = io.WriteString(w, `{"ok":true,"upload_url":"`+srv.URL+`/sent","file_id":"F1"}`)
	}))
	defer srv.Close()
	client, err := NewClient(ConnectionConfig{APIURL: srv.URL}, func(context.Context, string) (string, error) { return "xoxb-test", nil }, ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	settings := Settings{Namespace: "slack/T1", Channels: []string{"C1", "C2"}}
	p, err := NewProjector(ProjectorOptions{Store: claimStore{&claimTx{kv: map[string][]byte{}}}, Client: client, Settings: settings})
	if err != nil {
		t.Fatal(err)
	}
	in := ContentUpload(UploadIntent{ID: "call/1", Work: "w", Channel: "C1", Thread: "1700000000.000001", Name: "a.png", Title: "a"}, []byte("png"))
	open := in.Open
	in.Open = func(ctx context.Context) (io.ReadCloser, error) {
		settings.Channels = []string{"C2"}
		p.settings.set(settings)
		return open(ctx)
	}
	state, err := p.Upload(context.Background(), in)
	if err != nil || state != IntentFailed || strings.Join(called, " ") != "files.getUploadURLExternal sent" {
		t.Fatalf("upload %s %v, calls %v", state, err, called)
	}
	if st, err := p.LookupUpload(context.Background(), in.ID); err != nil || st.Code != CodeUnwatched {
		t.Fatalf("the record says %+v %v", st, err)
	}
}

// A reading of a thread that stops short of the latest reply recorded can't say
// whose that one was, so a record of another app's replies stands until one
// reaches it.
func TestARecordOfAnotherAppStandsUntilItsLatestReplyIsRead(t *testing.T) {
	at := time.Unix(1700000000, 0).UTC()
	was := ForeignReplies{Replies: Replies{Last: at}}
	if got := was.merge(ForeignReplies{Replies: Replies{Last: at.Add(-time.Second)}, App: "UBOT"}); !got.equal(was) {
		t.Errorf("a reading that stops short gave %+v", got)
	}
	whole := ForeignReplies{Replies: Replies{Last: at, Own: at}, App: "UBOT"}
	if got := was.merge(whole); !got.equal(whole) {
		t.Errorf("a whole reading gave %+v", got)
	}
	later := ForeignReplies{Replies: Replies{Last: at.Add(time.Second)}, App: "UBOT"}
	if got := whole.merge(later); !got.Last.Equal(later.Last) || !got.Own.Equal(at) {
		t.Errorf("another app's later reply gave %+v, want the app's own kept", got)
	}
}

// While Slack can't say which bot the app is, a reply under a name of its own
// counts as the app's, or two daemons could answer. One that names its bot user
// doesn't need asking.
func TestAReplyThatMayBeTheAppsCountsAsItsOwn(t *testing.T) {
	client, err := NewClient(ConnectionConfig{APIURL: "http://127.0.0.1:1"}, func(context.Context, string) (string, error) { return "", ErrCredential }, ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		m    Message
		want bool
	}{
		{Message{BotID: "BANY"}, true},
		{Message{User: "UBOT", BotID: "BANY"}, true},
		{Message{User: "UOTHER", BotID: "BANY"}, false},
	} {
		if got := client.mayHavePosted(context.Background(), "UBOT", tc.m); got != tc.want {
			t.Errorf("%+v: %v, want %v", tc.m, got, tc.want)
		}
	}
}
