package integration_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	sl "github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/internal/artifacts"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// slUploadCall is the slack tools' operations bound to one attempt.
func slUploadCall(t *testing.T, e *slEnv, w domain.Work, attempt domain.ID) func(op, request, input string) (map[string]any, error) {
	t.Helper()
	return slUploadCallWith(t, e, w, attempt, nil)
}

// slUploadCallWith is slUploadCall with the host's artifact store, which a
// file by reference is read from.
func slUploadCallWith(t *testing.T, e *slEnv, w domain.Work, attempt domain.ID, files storage.Artifacts) func(op, request, input string) (map[string]any, error) {
	t.Helper()
	tools, err := sl.NewTools(sl.ToolsOptions{Store: e.store, Now: e.clock.Now, Artifacts: files, Sources: func() []sl.Source {
		return []sl.Source{{Settings: e.settings, Client: e.client, Projector: e.projector}}
	}})
	if err != nil {
		t.Fatal(err)
	}
	ops := map[string]extension.Operation{}
	for _, op := range tools.Registration().Operations {
		ops[op.Name] = op
	}
	auth := extension.Authority{ScopeID: slScope, WorkID: w.ID, ExecutionID: attempt}
	return func(op, request, input string) (map[string]any, error) {
		ctx := extension.WithCallRequestID(context.Background(), request)
		out, err := ops[op].Handler(ctx, auth, domain.Payload{Schema: "json", Data: json.RawMessage(input)})
		if err != nil {
			return nil, err
		}
		var m map[string]any
		_ = json.Unmarshal(out.Data, &m)
		return m, nil
	}
}

func slFile(content string) string {
	data, _ := json.Marshal(map[string]string{"name": "shot.png", "title": "The login page", "content_base64": base64.StdEncoding.EncodeToString([]byte(content))})
	return string(data)
}

const slPNG = "\x89PNG\r\n\x1a\n0000IHDR"

// TestSlackUploadIsOnceAndWithinTheEntrysLimits drives slack.upload: a
// retried call shares the file once, a share whose answer was lost is found
// again by the file's ID (and never shared twice), a file outside the
// entry's limits is refused before Slack is called, and a refusal is not
// retried.
func TestSlackUploadIsOnceAndWithinTheEntrysLimits(t *testing.T) {
	e := newSlackEnv(t, `,"uploads":{"max_bytes":64,"media_types":["image/png"]}`, sl.IngressOptions{})
	root := e.fake.Post(slChannel, slAlice, "The login page looks broken")
	e.sync()
	e.reconcile()
	e.route()
	w, _ := e.workFor(root)
	call := slUploadCall(t, e, w, e.startAttempt(w.ID))

	first, err := call(sl.OpUpload, "u1", slFile(slPNG+"a"))
	if err != nil || first["state"] != sl.IntentPosted || first["file"] == "" {
		t.Fatalf("upload: %v %v", first, err)
	}
	if got, ok := e.fake.FileContent(first["file"].(string)); !ok || string(got) != slPNG+"a" {
		t.Fatalf("content sent: %q", got)
	}
	again, err := call(sl.OpUpload, "u1", slFile(slPNG+"a"))
	if err != nil || again["file"] != first["file"] || len(e.fake.Uploads(slChannel, root)) != 1 || e.fake.Calls("files.getUploadURLExternal") != 1 {
		t.Fatalf("a retried call uploaded again: %v %v", again, err)
	}
	var op *extension.OperationError
	if _, err := call(sl.OpUpload, "u1", slFile(slPNG+"b")); !errors.As(err, &op) || op.Code != "intent_conflict" {
		t.Fatalf("a reused request ID with another file: %v", err)
	}

	// The share is made but its answer is lost: the call says pending, and
	// once the search delay has passed the projector finds the file.
	e.fake.FailNextComplete("lost")
	lost, err := call(sl.OpUpload, "u2", slFile(slPNG+"c"))
	if err != nil || lost["state"] != "pending" {
		t.Fatalf("lost answer: %v %v", lost, err)
	}
	if res := e.converge(); res.Recovered+res.Posted != 0 || len(e.fake.Uploads(slChannel, root)) != 2 {
		t.Fatalf("shared again before the search delay: %+v", res)
	}
	// Reusing the request ID for another file while the first share is
	// unconfirmed is refused, not answered as the first one's pending.
	if out, err := call(sl.OpUpload, "u2", slFile(slPNG+"e")); !errors.As(err, &op) || op.Code != "intent_conflict" {
		t.Fatalf("a reused request ID while attempted: %v %v", out, err)
	}
	e.clock.Add(31 * time.Second)
	if res := e.converge(); res.Recovered != 1 || len(e.fake.Uploads(slChannel, root)) != 2 {
		t.Fatalf("lost share recovery: %+v", res)
	}
	if again, err := call(sl.OpUpload, "u2", slFile(slPNG+"c")); err != nil || again["state"] != sl.IntentPosted {
		t.Fatalf("after recovery: %v %v", again, err)
	}
	e.clock.Add(time.Hour)
	if res := e.converge(); res.Posted+res.Recovered != 0 || len(e.fake.Uploads(slChannel, root)) != 2 || e.fake.Calls("files.getUploadURLExternal") != 2 {
		t.Fatalf("file shared twice: %+v", res)
	}

	// A refusal to share is final.
	e.fake.FailNextComplete("refuse:is_archived")
	if _, err := call(sl.OpUpload, "u3", slFile(slPNG+"d")); !errors.As(err, &op) || op.Code != "slack_refused" {
		t.Fatalf("refusal: %v", err)
	}
	if res := e.converge(); res.Posted+res.Recovered != 0 || len(e.fake.Uploads(slChannel, root)) != 2 {
		t.Fatalf("a refused upload was retried: %+v", res)
	}

	// The host's limits, before Slack is called.
	reserved := e.fake.Calls("files.getUploadURLExternal")
	for input, code := range map[string]string{
		slFile(slPNG + string(make([]byte, 64))): "too_large",
		slFile("plain text, not an image"):       "media_type_not_allowed",
		`{"name":"shot.png"}`:                    "missing_field",
		`{"file_path":"shot.png"}`:               "invalid_input",
	} {
		if _, err := call(sl.OpUpload, "", input); !errors.As(err, &op) || op.Code != code {
			t.Fatalf("%s: %v, want %s", input, err, code)
		}
	}
	if e.fake.Calls("files.getUploadURLExternal") != reserved {
		t.Fatal("a refused file reached Slack")
	}
	files := 0
	for _, m := range e.fake.Thread(slChannel, root) {
		files += len(m.Files)
	}
	if files != 2 {
		t.Fatalf("files in the thread: %d", files)
	}
}

// TestSlackUploadNeedsTheEntrysUploadsAndTheScope: an entry without uploads
// refuses every file, and a token without files:write is told so.
func TestSlackUploadNeedsTheEntrysUploadsAndTheScope(t *testing.T) {
	off := newSlackEnv(t, "", sl.IngressOptions{})
	root := off.fake.Post(slChannel, slAlice, "Here's what I see")
	off.sync()
	off.reconcile()
	off.route()
	w, _ := off.workFor(root)
	var op *extension.OperationError
	if _, err := slUploadCall(t, off, w, off.startAttempt(w.ID))(sl.OpUpload, "u", slFile(slPNG)); !errors.As(err, &op) || op.Code != "uploads_off" {
		t.Fatalf("uploads off: %v", err)
	}

	on := newSlackEnv(t, `,"uploads":{"media_types":["*/*"]}`, sl.IngressOptions{})
	on.fake.SetScopes(slices.DeleteFunc(slices.Clone(sl.BotScopes), func(s string) bool { return s == sl.FilesScope }))
	root = on.fake.Post(slChannel, slAlice, "Here's what I see")
	on.sync()
	on.reconcile()
	on.route()
	w, _ = on.workFor(root)
	if _, err := slUploadCall(t, on, w, on.startAttempt(w.ID))(sl.OpUpload, "u", slFile(slPNG)); !errors.As(err, &op) || op.Code != "upload_scope_missing" {
		t.Fatalf("scope missing: %v", err)
	}
}

// TestSlackUploadTakesAFileByReference: a file over what one protocol
// message carries inline reaches the extension by reference and is
// streamed to Slack, within the entry's limits; a retried call with the
// same file shares it once, and another file under the same request ID is
// refused (#1047).
func TestSlackUploadTakesAFileByReference(t *testing.T) {
	e := newSlackEnv(t, `,"uploads":{"media_types":["image/png"]}`, sl.IngressOptions{})
	root := e.fake.Post(slChannel, slAlice, "The load run's screenshot")
	e.sync()
	e.reconcile()
	e.route()
	w, _ := e.workFor(root)
	files, err := artifacts.Open(filepath.Join(t.TempDir(), "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	held := func(content []byte) string {
		wr, err := files.Create(context.Background(), "image/png")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = wr.Write(content); err != nil {
			t.Fatal(err)
		}
		ref, err := wr.Commit(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(map[string]any{"name": "shot.png", "file": extension.FileOf(ref, "shot.png")})
		return string(data)
	}
	attempt := e.startAttempt(w.ID)
	call := slUploadCallWith(t, e, w, attempt, files)
	big := append([]byte(slPNG), bytes.Repeat([]byte("0"), protocol.MaxOperationFileBytes+(2<<20))...)
	input := held(big)
	first, err := call(sl.OpUpload, "u1", input)
	if err != nil || first["state"] != sl.IntentPosted {
		t.Fatalf("upload: %v %v", first, err)
	}
	if got, ok := e.fake.FileContent(first["file"].(string)); !ok || !bytes.Equal(got, big) {
		t.Fatalf("content sent: %d bytes of %d", len(got), len(big))
	}
	if again, err := call(sl.OpUpload, "u1", input); err != nil || again["file"] != first["file"] || e.fake.Calls("files.getUploadURLExternal") != 1 {
		t.Fatalf("a retried call uploaded again: %v %v", again, err)
	}
	var op *extension.OperationError
	if _, err := call(sl.OpUpload, "u1", held([]byte(slPNG+"other"))); !errors.As(err, &op) || op.Code != "intent_conflict" {
		t.Fatalf("a reused request ID with another file: %v", err)
	}
	if _, err := slUploadCall(t, e, w, attempt)(sl.OpUpload, "u2", input); !errors.As(err, &op) || op.Code != "unsupported" {
		t.Fatalf("a file by reference without the host's store: %v", err)
	}
}

// A share Slack answers with a fault of its own is unconfirmed, not refused:
// the same file is shared once the search delay shows it isn't in the thread.
func TestSlackUploadSurvivesABriefFault(t *testing.T) {
	for _, code := range slackFaults {
		t.Run(code, func(t *testing.T) {
			e := newSlackEnv(t, `,"uploads":{"max_bytes":64,"media_types":["image/png"]}`, sl.IngressOptions{})
			root := e.fake.Post(slChannel, slAlice, "The login page looks broken")
			e.sync()
			e.reconcile()
			e.route()
			w, _ := e.workFor(root)
			call := slUploadCall(t, e, w, e.startAttempt(w.ID))
			// Nothing is reserved: the call may simply be made again.
			e.fake.FailNextReserve(code)
			var op *extension.OperationError
			if out, err := call(sl.OpUpload, "u1", slFile(slPNG+"a")); !errors.As(err, &op) || op.Code != "slack_unavailable" {
				t.Fatalf("reserving: %v %v", out, err)
			}
			e.fake.FailNextComplete("refuse:" + code)
			if out, err := call(sl.OpUpload, "u1", slFile(slPNG+"a")); err != nil || out["state"] != "pending" {
				t.Fatalf("sharing: %v %v", out, err)
			}
			e.clock.Add(31 * time.Second)
			if res := e.converge(); res.Posted != 1 || len(e.fake.Uploads(slChannel, root)) != 1 {
				t.Fatalf("after the search delay: %+v", res)
			}
		})
	}
}
