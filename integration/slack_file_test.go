package integration_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	sl "github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/internal/artifacts"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// slFileTools are slack.file and slack.thread for one attempt granted
// operations, with the host's artifact store (nil: none).
type slFileTools struct {
	t     *testing.T
	ops   map[string]extension.Operation
	auth  extension.Authority
	files storage.Artifacts
}

func newSlFileTools(t *testing.T, e *slEnv, root string, files storage.Artifacts, operations ...string) *slFileTools {
	t.Helper()
	tools, err := sl.NewTools(sl.ToolsOptions{Store: e.store, Now: e.clock.Now, Artifacts: files, Sources: func() []sl.Source {
		return []sl.Source{{Settings: e.settings, Client: e.client, Projector: e.projector}}
	}})
	if err != nil {
		t.Fatal(err)
	}
	w, ok := e.workFor(root)
	if !ok {
		t.Fatalf("no Work on thread %s", root)
	}
	f := &slFileTools{t: t, ops: map[string]extension.Operation{}, files: files,
		auth: extension.Authority{ScopeID: slScope, WorkID: w.ID, ExecutionID: e.startAttempt(w.ID), Operations: operations}}
	for _, op := range tools.Registration().Operations {
		f.ops[op.Name] = op
	}
	return f
}

// save is slack.file's file: its content, its media type, and where the client
// is to put it.
func (f *slFileTools) save(id string) (content []byte, mediaType string, err error) {
	f.t.Helper()
	in, _ := json.Marshal(map[string]string{"file_id": id, "save_to": "/tmp/shot"})
	out, err := f.ops[sl.OpFile].Handler(context.Background(), f.auth, domain.Payload{Schema: "json", Data: in})
	if err != nil {
		return nil, "", err
	}
	var file struct {
		ContentType string `json:"content_type"`
		Size        int64  `json:"size"`
		SaveTo      string `json:"save_to"`
		Base64      string `json:"base64"`
	}
	if out.Schema != extension.FileSchema || json.Unmarshal(out.Data, &file) != nil || file.SaveTo != "/tmp/shot" {
		f.t.Fatalf("not a file to save: %s %.200s", out.Schema, out.Data)
	}
	if held, ok, err := extension.OutputFile(out); err != nil {
		f.t.Fatal(err)
	} else if ok {
		r, err := f.files.Open(context.Background(), held.Ref())
		if err != nil {
			f.t.Fatal(err)
		}
		defer r.Close()
		if content, err = io.ReadAll(r); err != nil {
			f.t.Fatal(err)
		}
	} else if content, err = base64.StdEncoding.DecodeString(file.Base64); err != nil {
		f.t.Fatal(err)
	}
	if int64(len(content)) != file.Size {
		f.t.Fatalf("%d bytes, said to be %d", len(content), file.Size)
	}
	return content, file.ContentType, nil
}

// refused is the code slack.file refuses a file with.
func (f *slFileTools) refused(id string) string {
	f.t.Helper()
	_, _, err := f.save(id)
	var op *extension.OperationError
	if !errors.As(err, &op) {
		f.t.Fatalf("%s wasn't refused: %v", id, err)
	}
	return op.Code
}

// shown are the thread's files as slack.thread shows them, by ID.
func (f *slFileTools) shown() map[string]sl.FileView {
	f.t.Helper()
	out, err := f.ops[sl.OpThread].Handler(context.Background(), f.auth, domain.Payload{Schema: "json", Data: json.RawMessage(`{}`)})
	if err != nil {
		f.t.Fatal(err)
	}
	var thread struct {
		Messages []sl.MessageView `json:"messages"`
	}
	if err := json.Unmarshal(out.Data, &thread); err != nil {
		f.t.Fatal(err)
	}
	files := map[string]sl.FileView{}
	for _, m := range thread.Messages {
		for _, v := range m.Files {
			files[v.ID] = v
		}
	}
	return files
}

func slArtifacts(t *testing.T) storage.Artifacts {
	t.Helper()
	files, err := artifacts.Open(filepath.Join(t.TempDir(), "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func slWithout(scope string) []string {
	return slices.DeleteFunc(slices.Clone(sl.BotScopes), func(s string) bool { return s == scope })
}

// TestSlackFileReadsOnlyItsOwnThreadsFiles: an agent saves the image a person
// attached in its thread, whether the host holds files or not. A file of
// another thread in the same channel, which the app can read just as well, is
// refused and never asked for; the agent of that thread reads it.
func TestSlackFileReadsOnlyItsOwnThreadsFiles(t *testing.T) {
	e := newSlackEnv(t, "", sl.IngressOptions{})
	mine, theirs := e.fake.Post(slChannel, slAlice, "This diagram is wrong"), e.fake.Post(slChannel, slBob, "Our payroll")
	reply := e.fake.Reply(slChannel, mine, slAlice, "Here")
	image, payroll := []byte(slPNG+"diagram"), []byte("name,salary\n")
	shot := e.fake.Attach(slChannel, reply, "Image from iOS.png", "image/png", image)
	secret := e.fake.Attach(slChannel, theirs, "payroll.csv", "text/csv", payroll)
	e.sync()
	e.reconcile()
	e.route()

	a := newSlFileTools(t, e, mine, slArtifacts(t), sl.OpThread, sl.OpFile)
	if v := a.shown(); len(v) != 1 || v[shot].Unreadable != "" || v[shot].Type != "image/png" || v[shot].Size != int64(len(image)) ||
		v[shot].Read != `call slack.file {"thread_ts": "`+mine+`", "file_id": "`+shot+`", "save_to": …}` {
		t.Fatalf("slack.thread: %+v", v)
	}
	if got, typ, err := a.save(shot); err != nil || !bytes.Equal(got, image) || typ != "image/png" {
		t.Fatalf("the thread's image: %q %s %v", got, typ, err)
	}
	if code := a.refused(secret); code != "file_not_in_thread" || e.fake.Downloads(secret) != 0 {
		t.Fatalf("another thread's file: %s, served %d times", code, e.fake.Downloads(secret))
	}
	// Naming the other thread doesn't help: the Work doesn't hold it.
	in, _ := json.Marshal(map[string]string{"file_id": secret, "thread_ts": theirs})
	var op *extension.OperationError
	if _, err := a.ops[sl.OpFile].Handler(context.Background(), a.auth, domain.Payload{Data: in}); !errors.As(err, &op) || op.Code != "thread_not_held" || e.fake.Downloads(secret) != 0 {
		t.Fatalf("a file named with its thread: %v", err)
	}
	b := newSlFileTools(t, e, theirs, nil, sl.OpThread, sl.OpFile)
	if got, typ, err := b.save(secret); err != nil || !bytes.Equal(got, payroll) || typ != "text/csv" {
		t.Fatalf("its own thread's file: %q %s %v", got, typ, err)
	}
}

// TestSlackThreadSaysWhyAFileCannotBeRead: slack.thread marks a file nothing
// can read with the reason, slack.file refuses it for the same one, and Slack
// is never asked for it.
func TestSlackThreadSaysWhyAFileCannotBeRead(t *testing.T) {
	e := newSlackEnv(t, "", sl.IngressOptions{})
	root := e.fake.Post(slChannel, slAlice, "All of these")
	fine := e.fake.Attach(slChannel, root, "shot.png", "image/png", []byte(slPNG))
	link := e.fake.URL + "/files-pri/" + fine
	for _, f := range []sl.SharedFile{
		{File: sl.File{ID: "FGONE"}, Mode: "tombstone"},
		{File: sl.File{ID: "FHIDDEN"}, Mode: "hidden_by_limit"},
		{File: sl.File{ID: "FDRIVE", Name: "Plan"}, Mode: "external", IsExternal: true, URLPrivate: "https://docs.example.com/plan"},
		{File: sl.File{ID: "FHUGE", Name: "video.mov"}, Mode: "hosted", Size: sl.MaxDownload + 1, URLPrivate: link},
		{File: sl.File{ID: "FNOLINK", Name: "List"}, Mode: "list"},
		{File: sl.File{ID: "FAWAY", Name: "x.png"}, Mode: "hosted", URLPrivate: "https://files.slack.com.example.com/x.png"},
	} {
		e.fake.AttachFile(slChannel, root, f)
	}
	e.sync()
	e.reconcile()
	e.route()
	a := newSlFileTools(t, e, root, slArtifacts(t), sl.OpThread, sl.OpFile)
	shown := a.shown()
	for id, want := range map[string][2]string{
		"FGONE":   {"file_deleted", "deleted"},
		"FHIDDEN": {"file_hidden", "older than the workspace's plan shows"},
		"FDRIVE":  {"file_not_in_slack", "outside Slack, at https://docs.example.com/plan"},
		"FHUGE":   {"too_large", "up to 100 MiB"},
		"FNOLINK": {"file_not_served", "no download for this kind of file"},
		"FAWAY":   {"file_not_served", "no download"},
	} {
		if v := shown[id]; v.Read != "" || !strings.Contains(v.Unreadable, want[1]) {
			t.Errorf("%s: %+v, want %q", id, v, want[1])
		}
		if code := a.refused(id); code != want[0] {
			t.Errorf("%s: refused as %s, want %s", id, code, want[0])
		}
	}
	if v := shown[fine]; v.Read == "" || v.Unreadable != "" {
		t.Errorf("a file beside them: %+v", v)
	}
	if n := e.fake.Downloads(fine); n != 0 {
		t.Errorf("Slack served %d downloads for files that can't be read", n)
	}

	// An attempt that isn't granted slack.file is told so, not to call it.
	a.auth.Operations = []string{sl.OpThread}
	if v := a.shown()[fine]; v.Read != "" || !strings.Contains(v.Unreadable, "aren't granted slack.file") {
		t.Errorf("not granted: %+v", v)
	}
}

// TestSlackMessageWithAFileArrivesOnce: a message with a file that Slack pushed
// isn't handed to its conversation again by the scan that reads it, whether it
// began the conversation or is a reply in it. Nor is it when the channel is
// shared with another workspace, where Slack pushes only the file's ID.
func TestSlackMessageWithAFileArrivesOnce(t *testing.T) {
	t.Run("in the workspace's own channel", func(t *testing.T) { slMessageWithAFileArrivesOnce(t, false) })
	t.Run("in a shared channel", func(t *testing.T) { slMessageWithAFileArrivesOnce(t, true) })
}

func slMessageWithAFileArrivesOnce(t *testing.T, shared bool) {
	e := newSlackEnv(t, "", sl.IngressOptions{})
	if shared {
		e.fake.Connect(slChannel)
	}
	root := e.fake.Post(slChannel, slAlice, "What does this say?")
	e.fake.Attach(slChannel, root, "shot.png", "image/png", []byte(slPNG))
	e.sync()
	if code := e.deliver(e.fake.MessageEvent(slChannel, root)); code != http.StatusOK {
		t.Fatalf("the message: %d", code)
	}
	reply := e.fake.Reply(slChannel, root, slAlice, "And this?")
	e.fake.Attach(slChannel, reply, "report.pdf", "application/pdf", []byte("%PDF-1.7"))
	e.sync()
	if code := e.deliver(e.fake.MessageEvent(slChannel, reply)); code != http.StatusOK {
		t.Fatalf("the reply: %d", code)
	}
	e.route()
	e.reconcile()
	e.route()
	w, ok := e.workFor(root)
	if !ok {
		t.Fatal("no conversation")
	}
	if got, want := e.queued(w.ID), []string{sl.TypeMessageHuman + ":" + root, sl.TypeMessageHuman + ":" + reply}; !slices.Equal(got, want) {
		t.Fatalf("the conversation is given %v, want %v", got, want)
	}
	if got := e.events(sl.TypeMessageHuman); len(got) != 2 {
		t.Fatalf("%d Events for two messages", len(got))
	}
}

// TestSlackDeletedFileIsSaidToBeGone: once a file is deleted, slack.thread and
// slack.file say Slack no longer has it. The message, which Slack then sends
// again unmarked, doesn't reach its conversation twice, by push or by scan, and
// its history keeps both versions. One whose file was deleted before anyone here
// saw it still starts a conversation.
func TestSlackDeletedFileIsSaidToBeGone(t *testing.T) {
	e := newSlackEnv(t, "", sl.IngressOptions{})
	root := e.fake.Post(slChannel, slAlice, "What does this say?")
	pdf := e.fake.Attach(slChannel, root, "report.pdf", "application/pdf", []byte("%PDF-1.7"))
	unseen := e.fake.Post(slChannel, slBob, "And this?")
	early := e.fake.Attach(slChannel, unseen, "draft.pdf", "application/pdf", []byte("%PDF-1.7"))
	e.fake.DeleteFile(slChannel, unseen, early)
	e.sync()
	if code := e.deliver(e.fake.MessageEvent(slChannel, root)); code != http.StatusOK {
		t.Fatalf("the message: %d", code)
	}
	e.route()
	w, ok := e.workFor(root)
	if !ok {
		t.Fatal("no conversation")
	}

	e.fake.DeleteFile(slChannel, root, pdf)
	e.sync()
	if code := e.deliver(e.fake.ChangedEvent(slChannel, root)); code != http.StatusOK {
		t.Fatalf("the message without its file: %d", code)
	}
	e.route()
	e.reconcile()
	e.route()
	if q := e.queued(w.ID); len(q) != 1 {
		t.Fatalf("the conversation is given %v, want the message once", q)
	}
	var versions []bool
	for _, a := range e.events(sl.TypeMessageHuman) {
		if a.RoutedWorkID == w.ID {
			versions = append(versions, a.Event.Revises)
		}
	}
	if !slices.Equal(versions, []bool{false, true}) {
		t.Fatalf("the Work's history has versions that revise %v, want the message and its change", versions)
	}
	other, ok := e.workFor(unseen)
	if !ok || len(e.queued(other.ID)) != 1 {
		t.Fatal("a message first seen without its file started no conversation")
	}

	a := newSlFileTools(t, e, root, slArtifacts(t), sl.OpThread, sl.OpFile)
	if v := a.shown()[pdf]; v.Read != "" || !strings.Contains(v.Unreadable, "Slack no longer has it") || !strings.Contains(v.Unreadable, "may have been deleted") {
		t.Errorf("slack.thread: %+v", v)
	}
	if code := a.refused(pdf); code != "file_not_found" || e.fake.Downloads(pdf) != 0 {
		t.Errorf("slack.file: %s, served %d times", code, e.fake.Downloads(pdf))
	}
}

// TestSlackFileNeedsTheScope: without files:read every file is marked with the
// reason and refused before Slack is asked for it, and the scope works as soon
// as it is added. A token Slack reports nothing of, or is wrong about, is
// refused by the download itself.
func TestSlackFileNeedsTheScope(t *testing.T) {
	e := newSlackEnv(t, "", sl.IngressOptions{})
	e.fake.SetScopes(slWithout(sl.FilesReadScope))
	root := e.fake.Post(slChannel, slAlice, "Look")
	shot := e.fake.Attach(slChannel, root, "shot.png", "image/png", []byte(slPNG))
	e.sync()
	e.reconcile()
	e.route()
	a := newSlFileTools(t, e, root, slArtifacts(t), sl.OpThread, sl.OpFile)
	if v := a.shown()[shot]; v.Read != "" || !strings.Contains(v.Unreadable, "lacks the files:read scope") {
		t.Fatalf("without the scope: %+v", v)
	}
	if code := a.refused(shot); code != "files_scope_missing" {
		t.Fatalf("without the scope: %s", code)
	}
	e.fake.SetScopes(nil)
	if got, _, err := a.save(shot); err != nil || string(got) != slPNG {
		t.Fatalf("once it is added: %q %v", got, err)
	}
	if v := a.shown()[shot]; v.Read == "" {
		t.Fatalf("once it is added: %+v", v)
	}
	// Taken away since Slack last said: the download is sent to sign in.
	e.fake.SetScopes(slWithout(sl.FilesReadScope))
	if code := a.refused(shot); code != "file_refused" {
		t.Fatalf("taken away: %s", code)
	}
	// slack.thread offers the file too, before the answer that the scope was
	// missing would have been read again for its age.
	e.clock.Add(11 * time.Minute)
	if v := a.shown()[shot]; v.Read != "" {
		t.Fatalf("without it again: %+v", v)
	}
	e.fake.SetScopes(nil)
	e.clock.Add(time.Minute)
	if v := a.shown()[shot]; v.Read == "" || v.Unreadable != "" {
		t.Fatalf("added again: %+v", v)
	}
}

// TestSlackFileIsBoundedByWhatArrives: a file larger than Slack said is
// refused, not handed back cut short, and a rate limit is passed on.
func TestSlackFileIsBoundedByWhatArrives(t *testing.T) {
	e := newSlackEnv(t, "", sl.IngressOptions{})
	root := e.fake.Post(slChannel, slAlice, "Look")
	big := e.fake.Attach(slChannel, root, "big.bin", "application/octet-stream", make([]byte, protocol.MaxOperationFileBytes+1))
	e.fake.AttachFile(slChannel, root, sl.SharedFile{File: sl.File{ID: "FSMALL", Name: "small.bin"}, Mode: "hosted", Size: 3, URLPrivate: strings.TrimSuffix(e.fake.URL, "/api") + "/files-pri/" + big})
	e.sync()
	e.reconcile()
	e.route()
	// A host that holds no files takes them inline, so up to less.
	a := newSlFileTools(t, e, root, nil, sl.OpThread, sl.OpFile)
	for _, id := range []string{big, "FSMALL"} {
		if code := a.refused(id); code != "too_large" {
			t.Fatalf("%s: %s", id, code)
		}
	}
	if n := e.fake.Downloads(big); n != 1 {
		t.Fatalf("served %d times, want only for the one said to be small", n)
	}
	e.fake.RateLimit("files-pri", 30, 1)
	for range 2 { // the second is refused here, without asking
		if code := a.refused("FSMALL"); code != "slack_rate_limited" {
			t.Fatalf("rate limited: %s", code)
		}
	}
}
