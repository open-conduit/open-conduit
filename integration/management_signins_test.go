package integration_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

var signedInAt = time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)

// harnessSignIns are the harness's signIns, found at each call so that a test
// may set them once the server is up.
type harnessSignIns struct{ h *managementHarness }

func (s harnessSignIns) Start(ctx context.Context, kind string, in extension.SignInStart, refs map[string]string) (extension.SignInPage, error) {
	if s.h.signIns == nil {
		return extension.SignInPage{}, storage.ErrNotFound
	}
	return s.h.signIns.Start(ctx, kind, in, refs)
}

func (s harnessSignIns) Complete(ctx context.Context, r extension.SignInReturn) (extension.SignIn, error) {
	if s.h.signIns == nil {
		return extension.SignIn{}, storage.ErrNotFound
	}
	return s.h.signIns.Complete(ctx, r)
}

func (s harnessSignIns) List(ctx context.Context) ([]extension.SignIn, error) {
	if s.h.signIns == nil {
		return nil, nil
	}
	return s.h.signIns.List(ctx)
}

func (s harnessSignIns) Forget(ctx context.Context, name string) error {
	if s.h.signIns == nil {
		return storage.ErrNotFound
	}
	return s.h.signIns.Forget(ctx, name)
}

// recordedSignIns answer every call with err, or as a service that has let
// somebody in.
type recordedSignIns struct {
	err       error
	started   extension.SignInStart
	refs      map[string]string
	forgotten []string
	// forgetting, when set, runs while one is being forgotten.
	forgetting func()
}

func (s *recordedSignIns) signIn(name string) extension.SignIn {
	return extension.SignIn{Name: name, Kind: "fixture.account", Service: "https://x.example", State: extension.SignInReady, At: signedInAt, By: s.started.Caller}
}

func (s *recordedSignIns) Start(_ context.Context, kind string, in extension.SignInStart, refs map[string]string) (extension.SignInPage, error) {
	if kind != "fixture.account" {
		return extension.SignInPage{}, storage.ErrNotFound
	}
	s.started, s.refs = in, refs
	return extension.SignInPage{URL: "https://x.example/authorize?state=s", State: "s", Expires: signedInAt.Add(10 * time.Minute)}, s.err
}

func (s *recordedSignIns) Complete(_ context.Context, r extension.SignInReturn) (extension.SignIn, error) {
	return s.signIn(r.Name), s.err
}

func (s *recordedSignIns) List(context.Context) ([]extension.SignIn, error) {
	return []extension.SignIn{s.signIn("fixture-one")}, s.err
}

func (s *recordedSignIns) Forget(_ context.Context, name string) error {
	s.forgotten = append(s.forgotten, name)
	if s.forgetting != nil {
		s.forgetting()
	}
	return s.err
}

// Only an admin signs an extension in. The request is checked before the
// extension sees it, its own refusals keep their codes, and one the config
// reads can't be forgotten.
func TestManagementSignIns(t *testing.T) {
	ctx := context.Background()
	h := newManagementHarness(t)
	admin := h.operatorClient()
	in := &recordedSignIns{}
	h.signIns = in
	good := client.SignInRequest{Kind: "fixture.account", Args: map[string]string{"url": "https://x.example"}, Secrets: map[string]string{"client": "stored:crm-client"}, RedirectURI: "https://app.example/back"}
	refused := func(what string, err error, status int, code string) {
		t.Helper()
		var api *client.Error
		if !errors.As(err, &api) || api.Status != status || api.Code != code {
			t.Errorf("%s: %v, want %d %s", what, err, status, code)
		}
	}

	page, err := admin.StartSignIn(ctx, "fixture-one", good)
	if err != nil || page.URL == "" || page.State != "s" || page.ExpiresAt.IsZero() {
		t.Fatalf("started: %+v %v", page, err)
	}
	if in.started.Name != "fixture-one" || in.started.Redirect != good.RedirectURI || in.refs["client"] != "stored:crm-client" || in.started.Secrets != nil {
		t.Fatalf("the extension was asked for %+v with %v", in.started, in.refs)
	}
	done, err := admin.CompleteSignIn(ctx, "fixture-one", "code=c&state=s")
	if err != nil || done.State != "signed_in" || done.Reference != "stored:fixture-one" || done.SignedInBy == "" || !done.SignedInAt.Equal(signedInAt) {
		t.Fatalf("completed: %+v %v", done, err)
	}

	bad := good
	bad.RedirectURI = "http://app.example/back"
	_, err = admin.StartSignIn(ctx, "fixture-one", bad)
	refused("a plain http address", err, 422, "invalid_redirect")
	bad = good
	bad.Secrets = map[string]string{"client": "pasted-secret"}
	_, err = admin.StartSignIn(ctx, "fixture-one", bad)
	refused("a value for a reference", err, 422, "not_a_reference")
	if strings.Contains(err.Error(), "pasted-secret") {
		t.Errorf("the refusal repeats the value: %v", err)
	}
	_, err = admin.StartSignIn(ctx, "Bad Name", good)
	refused("a bad name", err, 422, "invalid_secret_name")

	for _, c := range []struct {
		err    error
		status int
		code   string
	}{
		{extension.ErrSecretTaken, 409, "secret_exists"},
		{storage.ErrNotFound, 404, "not_found"},
		{&extension.OperationError{Code: "invalid_input", Message: "no url"}, 422, "invalid_input"},
		{&extension.OperationError{Code: "sign_in_declined", Message: "no"}, 502, "sign_in_declined"},
		{context.DeadlineExceeded, 503, "unavailable"},
	} {
		in.err = c.err
		_, err = admin.StartSignIn(ctx, "fixture-one", good)
		refused("starting", err, c.status, c.code)
	}
	in.err = nil

	// What the config reads stays.
	h.applyText(strings.Replace(managementConfig, `"other": "env:SECRET_FIXTURE_TOKEN"`, `"other": "stored:fixture-one"`, 1))
	list, err := admin.SignIns(ctx)
	if err != nil || len(list.SignIns) != 1 || len(list.SignIns[0].UsedBy) != 1 || list.SignIns[0].UsedBy[0].ID != "ops" {
		t.Fatalf("listed: %+v %v", list, err)
	}
	refused("forgetting one in use", admin.ForgetSignIn(ctx, "fixture-one"), 409, "secret_in_use")
	if len(in.forgotten) != 0 {
		t.Fatal("the extension forgot one in use")
	}
	h.applyText(managementConfig)
	// A service slow to revoke one doesn't keep anybody from the config.
	in.forgetting = func() {
		h.applyText(strings.Replace(managementConfig, `"name": "Operations"`, `"name": "Operators"`, 1))
	}
	if err := admin.ForgetSignIn(ctx, "fixture-one"); err != nil || len(in.forgotten) != 1 {
		t.Fatalf("forgotten: %v %v", in.forgotten, err)
	}

	path := filepath.Join(h.state, "olly.token")
	h.mustCLI(nil, "auth", "add", "olly", "--role", "operate", "--out", path)
	f, err := client.ReadTokenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	operator, err := client.New(h.endpoint, f.Token)
	if err != nil {
		t.Fatal(err)
	}
	_, err = operator.StartSignIn(ctx, "fixture-one", good)
	refused("operate starting", err, 403, "forbidden_role")
	_, err = operator.CompleteSignIn(ctx, "fixture-one", "code=c&state=s")
	refused("operate completing", err, 403, "forbidden_role")
	_, err = operator.SignIns(ctx)
	refused("operate listing", err, 403, "forbidden_role")
	refused("operate forgetting", operator.ForgetSignIn(ctx, "fixture-one"), 403, "forbidden_role")
}

// A secret an extension keeps is its own: a name somebody stored is refused
// it, no other extension reads or replaces it, and an operator may see and
// remove it but not write it.
func TestExtensionKeepsItsOwnSecrets(t *testing.T) {
	ctx := context.Background()
	h := newManagementHarness(t)
	admin := h.operatorClient()
	mine, theirs := h.keeper.For("mine"), h.keeper.For("theirs")

	for name, store := range map[string]string{"in-keyring": "keyring", "in-file": "file"} {
		if _, err := admin.SetSecret(ctx, name, "an operator's", store); err != nil {
			t.Fatal(err)
		}
		if err := mine.KeepSecret(ctx, name, "v"); !errors.Is(err, extension.ErrSecretTaken) {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := mine.KeptSecret(ctx, name); !errors.Is(err, storage.ErrNotFound) {
			t.Errorf("read an operator's secret %s: %v", name, err)
		}
		if err := mine.DropSecret(ctx, name); err != nil {
			t.Error(err)
		}
	}
	// One the keyring holds that the API never stored is taken too.
	if err := h.keyring.Set(ctx, "open-conduit", "by-hand", "v"); err != nil {
		t.Fatal(err)
	}
	if err := mine.KeepSecret(ctx, "by-hand", "v"); !errors.Is(err, extension.ErrSecretTaken) {
		t.Errorf("a name stored by hand: %v", err)
	}

	for _, v := range []string{"one", "two"} {
		if err := mine.KeepSecret(ctx, "crm", v); err != nil {
			t.Fatal(err)
		}
		if got, err := mine.KeptSecret(ctx, "crm"); err != nil || got != v {
			t.Fatalf("kept %q %v, want %q", got, err, v)
		}
	}
	if err := theirs.KeepSecret(ctx, "crm", "v"); !errors.Is(err, extension.ErrSecretTaken) {
		t.Errorf("another extension replaced it: %v", err)
	}
	if _, err := theirs.KeptSecret(ctx, "crm"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("another extension read it: %v", err)
	}
	if err := theirs.DropSecret(ctx, "crm"); err != nil {
		t.Error(err)
	}
	var api *client.Error
	if _, err := admin.SetSecret(ctx, "crm", "v", ""); !errors.As(err, &api) || api.Status != 409 || api.Code != "secret_kept" {
		t.Errorf("an operator replaced it: %v", err)
	}
	if got, err := mine.KeptSecret(ctx, "crm"); err != nil || got != "two" {
		t.Fatalf("after them: %q %v", got, err)
	}
	list, err := admin.Secrets(ctx)
	if err != nil {
		t.Fatal(err)
	}
	keptBy := map[string]string{}
	for _, s := range list {
		keptBy[s.Name] = s.KeptBy
	}
	if keptBy["crm"] != "mine" || keptBy["in-file"] != "" {
		t.Errorf("kept by %v", keptBy)
	}

	// Once the keyring won't take a value it goes to the file, and the one
	// before it leaves the keyring as soon as that can be written.
	refuse := func(yes bool) {
		h.keyring.mu.Lock()
		defer h.keyring.mu.Unlock()
		h.keyring.refuse = yes
	}
	for _, step := range []struct {
		value         string
		refuses, left bool
	}{{"three", true, true}, {"four", false, false}} {
		refuse(step.refuses)
		if err := mine.KeepSecret(ctx, "crm", step.value); err != nil {
			t.Fatal(err)
		}
		if got, err := mine.KeptSecret(ctx, "crm"); err != nil || got != step.value {
			t.Fatalf("kept %q %v, want %q", got, err, step.value)
		}
		if _, err := h.keyring.Get("open-conduit", "crm"); (err == nil) != step.left {
			t.Fatalf("after %q, the keyring still has one: %v", step.value, err == nil)
		}
	}

	// Dropped, the name is anybody's again; removed by an operator too.
	if err := mine.DropSecret(ctx, "crm"); err != nil {
		t.Fatal(err)
	}
	if err := theirs.KeepSecret(ctx, "crm", "v"); err != nil {
		t.Fatal(err)
	}
	if err := admin.DeleteSecret(ctx, "crm"); err != nil {
		t.Fatal(err)
	}
	if kept, err := h.keeper.Kept(ctx); err != nil || len(kept) != 0 {
		t.Fatalf("still kept: %v %v", kept, err)
	}

	// A value that couldn't be stored leaves no claim on its name.
	h.keyring.mu.Lock()
	h.keyring.refuse = true
	h.keyring.mu.Unlock()
	file := filepath.Join(h.state, "config", "secrets.json")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(file, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := mine.KeepSecret(ctx, "lost", "v"); err == nil {
		t.Fatal("kept in a store that can't be written")
	}
	if kept, err := h.keeper.Kept(ctx); err != nil || len(kept) != 0 {
		t.Fatalf("a claim on a secret never stored: %v %v", kept, err)
	}
}
