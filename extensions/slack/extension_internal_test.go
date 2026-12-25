package slack

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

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
// Work that exists here (two entries sharing a channel) records nothing.
func TestForeignRecordsOnlyWorkUnknownHere(t *testing.T) {
	tx := &claimTx{kv: map[string][]byte{}, works: map[domain.ID]bool{"work/other-entry": true}}
	x := New()
	x.h = inproc.Host{Store: claimStore{tx}}
	s := Settings{Namespace: "slack/T1"}
	got, err := x.foreign(s)(context.Background(), "C1", map[string][]string{
		"1700000000.000001": {"work/other-entry"},
		"1700000000.000002": {"work/gone"},
		"1700000000.000003": {"work/other-entry", "work/gone"},
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(got)
	if strings.Join(got, ",") != "1700000000.000002,1700000000.000003" {
		t.Fatalf("recorded %v", got)
	}
	if x.book.Foreign(s.Namespace, "C1", "1700000000.000001") || !x.book.Foreign(s.Namespace, "C1", "1700000000.000002") {
		t.Fatal("the book disagrees with the records")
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
