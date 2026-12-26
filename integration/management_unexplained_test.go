package integration_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/storage"
)

// brokenStore is a store whose every transaction fails with *err once it is
// set, as a database's do when its disk does.
type brokenStore struct {
	storage.Store
	err *error
}

func (b brokenStore) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	if *b.err != nil {
		return *b.err
	}
	return b.Store.Transact(ctx, g, fn)
}

func (h *managementHarness) takeUnexplained() []management.Unexplained {
	h.unexplainedMu.Lock()
	defer h.unexplainedMu.Unlock()
	out := h.unexplained
	h.unexplained = nil
	return out
}

// TestManagementReportsUnexplainedToolbeltError: a toolbelt call that fails
// with an error the server has no wording for is reported once, under the
// request ID its caller was given and naming the operation and the run, and
// the caller is told nothing of the error. A refusal the operation authored
// is the caller's to read and is not reported (#1709).
func TestManagementReportsUnexplainedToolbeltError(t *testing.T) {
	cfg := strings.ReplaceAll(managementConfig, `"declare_outcome", "create_work", "wait"]`, `"declare_outcome", "create_work", "wait", "tracker.view", "tracker.break"]`)
	h := newManagementHarnessWith(t, cfg, func(r *config.Registry) { r.Operations = append(r.Operations, "tracker.view", "tracker.break") })
	ctx := context.Background()
	broke := errors.New("dial tcp 10.0.0.7:443: connection reset")
	if err := h.belt.Register(extension.Registration{Version: extension.ContractVersion, Name: "tracker", Operations: []extension.Operation{
		{Name: "tracker.view", Handler: func(context.Context, extension.Authority, domain.Payload) (domain.Payload, error) {
			return domain.Payload{}, &extension.OperationError{Code: "not_found", Message: "there is no item 7"}
		}},
		{Name: "tracker.break", Handler: func(context.Context, extension.Authority, domain.Payload) (domain.Payload, error) {
			return domain.Payload{}, broke
		}},
	}}); err != nil {
		t.Fatal(err)
	}
	var root client.Event
	h.mustCLI(&root, "events", "emit", "--scope-id", "ops", "--type", "operator.requested", "--delivery-id", "unexplained")
	attempt, err := h.scheduler.Start(ctx, domain.ID(root.RoutedWorkID))
	if err != nil {
		t.Fatal(err)
	}
	token := <-h.tokens
	<-h.secrets
	exec := h.execClient(token, token)
	h.takeUnexplained()

	var api *client.Error
	if _, err = exec.ToolbeltCall(ctx, client.ToolCall{Operation: "tracker.view"}); !errors.As(err, &api) || api.Status != 422 || api.Code != "not_found" {
		t.Fatalf("the operation's own refusal: %v", err)
	}
	if got := h.takeUnexplained(); len(got) != 0 {
		t.Fatalf("a refusal the caller was told of was reported: %+v", got)
	}
	if _, err = exec.ToolbeltCall(ctx, client.ToolCall{Operation: "tracker.break"}); !errors.As(err, &api) || api.Status != 503 || api.Code != "unavailable" {
		t.Fatalf("an unexpected error: %v", err)
	}
	if strings.Contains(api.Message, "10.0.0.7") {
		t.Fatalf("the caller was told the error: %q", api.Message)
	}
	got := h.takeUnexplained()
	if len(got) != 1 {
		t.Fatalf("reported %d times: %+v", len(got), got)
	}
	x := got[0]
	if api.RequestID == "" || x.RequestID != api.RequestID || x.Route != "POST /v1/toolbelt/call" || x.Operation != "tracker.break" || x.Execution != attempt.Lease.ExecutionID || !errors.Is(x.Err, broke) {
		t.Fatalf("reported %+v for request %q", x, api.RequestID)
	}
}

// TestManagementReportsUnexplainedStoreError: a store that fails is reported
// for an operator's request too, one report a request, and not when what
// failed the request is its caller hanging up.
func TestManagementReportsUnexplainedStoreError(t *testing.T) {
	var failing error
	h := newManagementHarnessServing(t, managementConfig, nil, func(s storage.Store) storage.Store { return brokenStore{s, &failing} })
	f, err := client.ReadTokenFile(h.state + "/private/operator.token")
	if err != nil {
		t.Fatal(err)
	}
	get := func(ctx context.Context) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/v1/scopes", nil).WithContext(ctx)
		r.Header.Set("Authorization", "Bearer "+f.Token)
		w := httptest.NewRecorder()
		h.server.ServeHTTP(w, r)
		return w
	}
	if w := get(context.Background()); w.Code != 200 {
		t.Fatalf("a working store: %d %s", w.Code, w.Body)
	}
	failing = errors.New("disk I/O error")
	w := get(context.Background())
	if w.Code != 503 || strings.Contains(w.Body.String(), "disk") {
		t.Fatalf("a failing store: %d %s", w.Code, w.Body)
	}
	got := h.takeUnexplained()
	if len(got) != 1 || got[0].RequestID != w.Header().Get("X-Request-Id") || got[0].Route != "GET /v1/scopes" || !errors.Is(got[0].Err, failing) {
		t.Fatalf("reported %+v for request %q", got, w.Header().Get("X-Request-Id"))
	}
	gone, hangUp := context.WithCancel(context.Background())
	hangUp()
	failing = context.Canceled
	get(gone)
	if got := h.takeUnexplained(); len(got) != 0 {
		t.Fatalf("a caller that hung up was reported: %+v", got)
	}
	// Cancelled by something else, with the caller still there to be told.
	get(context.Background())
	if got := h.takeUnexplained(); len(got) != 1 {
		t.Fatalf("a cancelled request whose caller is waiting was reported %d times", len(got))
	}
}
