package sdk_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/jsonrpc"
	"github.com/open-conduit/open-conduit/protocol/sdk"
	"github.com/open-conduit/open-conduit/storage"
)

// TestWorkByTheStartOfAKey: the host sends only the Work owning a key that
// begins with the prefix asked for. One that predates the field sends more,
// however it pages, and the same Work is picked out of what it sends, past a
// full page that holds none of it. That one is the control for what is sent.
func TestWorkByTheStartOfAKey(t *testing.T) {
	at := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	var works []domain.Work
	for i := range 2500 {
		id := fmt.Sprintf("other/%d", i)
		if i == 1200 || i == 2400 {
			id = fmt.Sprintf("channel/C1/%d", i)
		}
		works = append(works, domain.Work{ID: domain.ID(fmt.Sprintf("w%04d", i)), Kind: "acme.job", ScopeID: "s1", State: domain.WorkReady, CreatedAt: at.Add(time.Duration(i) * time.Second),
			CorrelationKeys: []domain.CorrelationKey{{Source: "acme", ExternalID: id}}})
	}
	type input struct {
		Limit int `json:"limit"`
	}
	type output struct {
		IDs []string `json:"ids"`
	}
	ext := sdk.New("acme", sdk.Version("1.0.0")).Operation("acme.read", sdk.Handler(func(ctx context.Context, _ extension.Authority, in input) (output, error) {
		out := output{IDs: []string{}}
		return out, sdk.NewStore(sdk.HostFrom(ctx)).Transact(ctx, storage.Guard{}, func(tx storage.Tx) error {
			got, err := tx.QueryWorks(storage.WorkQuery{KeyPrefix: domain.CorrelationKey{Source: "acme", ExternalID: "channel/C1/"}, Limit: in.Limit})
			out.IDs = out.IDs[:0]
			for _, w := range got {
				out.IDs = append(out.IDs, string(w.ID))
			}
			return err
		})
	}))
	sent := 0
	selects := func(q storage.WorkQuery) ([]domain.Work, error) {
		page, _ := storage.SelectWorks(works, q)
		return page, nil
	}
	bare := func(q storage.WorkQuery) ([]protocol.Work, error) {
		page, err := selects(q)
		out := []protocol.Work{}
		for _, w := range page {
			out = append(out, protocol.FromWork(w))
		}
		sent += len(out)
		return out, err
	}
	paged := func(p protocol.StateParams) (any, error) {
		page, err := p.WorksPage(selects)
		sent += len(page.Works)
		return page, err
	}
	for _, h := range []struct {
		name  string
		older bool
		works func(protocol.StateParams) (any, error)
	}{
		{"a host with the field", false, paged},
		{"one from before it", true, func(p protocol.StateParams) (any, error) { p.KeyPrefix = nil; return paged(p) }},
		{"one from before pages", true, func(p protocol.StateParams) (any, error) {
			q, _, err := p.Query()
			if err != nil {
				return nil, err
			}
			q.KeyPrefix = domain.CorrelationKey{}
			return bare(q)
		}},
		{"one from before queries", true, func(protocol.StateParams) (any, error) { return bare(storage.WorkQuery{}) }},
	} {
		sr, hw := io.Pipe()
		hr, sw := io.Pipe()
		sdk.NewServer(ext, sr, sw)
		host := jsonrpc.NewConn(hr, hw, func(_ context.Context, method string, raw json.RawMessage) (any, error) {
			if method != "state.works" {
				return struct{}{}, nil
			}
			var p protocol.StateParams
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
			return h.works(p)
		}, jsonrpc.Options{})
		ctx := context.Background()
		if err := host.Call(ctx, "initialize", protocol.InitializeParams{ProtocolVersions: []int{1}}, nil); err != nil {
			t.Fatal(err)
		}
		for limit, want := range map[int][]string{0: {"w1200", "w2400"}, 600: {"w1200", "w2400"}, 1: {"w1200"}} {
			sent = 0
			var out protocol.OperationResult
			if err := host.Call(ctx, "operation.call", protocol.OperationParams{Operation: "acme.read", Input: protocol.Payload{Data: json.RawMessage(fmt.Sprintf(`{"limit":%d}`, limit))}}, &out); err != nil {
				t.Fatalf("%s: %v", h.name, err)
			}
			var got output
			if err := json.Unmarshal(out.Output.Data, &got); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got.IDs, want) {
				t.Errorf("%s, at most %d: read %v, want %v", h.name, limit, got.IDs, want)
			}
			if h.older != (sent > len(want)) {
				t.Errorf("%s, at most %d: sent %d Work for %d", h.name, limit, sent, len(want))
			}
		}
		_ = host.Close()
	}
}
