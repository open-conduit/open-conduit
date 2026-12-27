package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/extproc"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk"
	"github.com/open-conduit/open-conduit/storage"
)

// pagesPackageCommand is the command of a package this test binary serves
// (TestMain), as it does envPackageCommand. testdata/pages is the same
// package over the TypeScript SDK.
const pagesPackageCommand = "pagespkg-extension"

// pagesInput asks pagespkg.read for the rows of a state read: "paged" as a
// caller that knows the marker gets them, "unpaged" as one that predates it
// does, and "sdk" through the SDK's own methods.
type pagesInput struct {
	Method string `json:"method"`
	As     string `json:"as"`
	Work   string `json:"work"`
	Limit  int    `json:"limit"`
}

type pagesOutput struct {
	Pages []rowPage `json:"pages"`
	// Refused is the code of the error that ended the read.
	Refused string `json:"refused,omitempty"`
}

// rowPage is one answer: its rows, and its size as it was sent (0 through
// the SDK, which joins them).
type rowPage struct {
	IDs   []string `json:"ids"`
	Bytes int      `json:"bytes"`
}

func (o pagesOutput) ids() []string {
	out := []string{}
	for _, p := range o.Pages {
		out = append(out, p.IDs...)
	}
	return out
}

func pagesPackage() *sdk.Extension {
	return sdk.New("pagespkg", sdk.Version("1.0.0")).Operation("pagespkg.read", sdk.Handler(func(ctx context.Context, _ extension.Authority, in pagesInput) (pagesOutput, error) {
		h := sdk.HostFrom(ctx)
		if in.As == "sdk" {
			ids, err := sdkRows(ctx, h, in)
			return pagesOutput{Pages: []rowPage{{IDs: ids}}}, err
		}
		pages, err := followedRows(ctx, h, in)
		if code := protocol.ErrorCode(err); err != nil && code != protocol.CodeInternal {
			return pagesOutput{Refused: code}, nil
		}
		return pagesOutput{Pages: pages}, err
	}))
}

func pagesPackageMain() int {
	if err := sdk.Serve(pagesPackage()); err != nil {
		return 1
	}
	return 0
}

// sdkRows reads through the Host's methods. sdk.Store reads Events its own
// way, which must agree; its other reads are the Host's.
func sdkRows(ctx context.Context, h *sdk.Host, in pagesInput) ([]string, error) {
	ids := []string{}
	if in.Method == "state.works" {
		works, err := h.QueryWorks(ctx, storage.WorkQuery{Limit: in.Limit}, nil)
		for _, w := range works {
			ids = append(ids, string(w.ID))
		}
		return ids, err
	}
	var events []domain.AcceptedEvent
	var err error
	if in.Method == "state.work_events" {
		events, err = h.WorkEvents(ctx, domain.ID(in.Work), 0, in.Limit)
	} else {
		events, err = h.Events(ctx, 0, in.Limit)
	}
	for _, a := range events {
		ids = append(ids, string(a.Event.ID))
	}
	if err != nil || in.Method != "state.events" {
		return ids, err
	}
	return ids, sdk.NewStore(h).Transact(ctx, storage.Guard{}, func(tx storage.Tx) error {
		stored, err := tx.TypeEvents("pagespkg.row", nil, 0, in.Limit)
		if err == nil && !slices.EqualFunc(stored, ids, func(a domain.AcceptedEvent, id string) bool { return string(a.Event.ID) == id }) {
			err = fmt.Errorf("the Host reads %v and the Store %d others", ids, len(stored))
		}
		return err
	})
}

// followedRows pages through a state read by hand: from where next says, or,
// as a caller that predates it does, until a page comes back short.
func followedRows(ctx context.Context, h *sdk.Host, in pagesInput) ([]rowPage, error) {
	p := protocol.StateParams{Limit: in.Limit, Paged: in.As == "paged"}
	if in.Method == "state.work_events" {
		p.ID = in.Work
	}
	full := in.Limit
	if full == 0 {
		full = protocol.MaxEventsPage
	}
	pages := []rowPage{}
	for {
		var raw json.RawMessage
		if err := h.Call(ctx, in.Method, p, &raw); err != nil {
			return nil, err
		}
		page := rowPage{IDs: []string{}, Bytes: len(raw)}
		more := false
		if in.Method == "state.works" {
			var got struct {
				Works []protocol.Work
				Next  *protocol.WorkCursor
			}
			into := any(&got)
			if !p.Paged {
				into = &got.Works
			}
			if err := json.Unmarshal(raw, into); err != nil {
				return nil, err
			}
			for _, w := range got.Works {
				page.IDs = append(page.IDs, w.ID)
				if !p.Paged {
					got.Next = &protocol.WorkCursor{At: w.CreatedAt, ID: w.ID}
				}
			}
			p.Cursor, more = got.Next, got.Next != nil
		} else {
			var got struct {
				Events []protocol.AcceptedEvent
				Next   uint64
			}
			into := any(&got)
			if !p.Paged {
				into = &got.Events
			}
			if err := json.Unmarshal(raw, into); err != nil {
				return nil, err
			}
			for _, a := range got.Events {
				page.IDs = append(page.IDs, a.Event.ID)
				if !p.Paged {
					got.Next = a.Sequence
				}
			}
			p.After, more = got.Next, got.Next != 0
		}
		pages = append(pages, page)
		if !p.Paged {
			more = len(page.IDs) == full
		}
		if !more {
			return pages, nil
		}
	}
}

// pagedRow is the size of statePages' rows that takes the pages to their
// limits.
const pagedRow = 1 << 20

// statePages checks the three paged state reads as the package at command,
// a real process, gets them from a host over SQLite (#1710), with most rows
// row bytes large. Of pagedRow they are 18 MiB, more than a message holds
// (16 MiB): the last but one is larger than a page is let grow (8 MiB), and
// the first eight, with their other fields, are just too large for one page.
// Smaller ones all fit the first.
func statePages(t *testing.T, m protocol.Manifest, command string, row int) {
	const rows, large = 10, 8
	pages, sized := 1, row == pagedRow
	if sized {
		pages = 4
	}
	e := newExtEnv(t)
	ctx, now := context.Background(), e.clock.Now()
	data := func(i int) domain.Payload {
		size := row
		if i == large {
			size = 9 * row
		}
		return domain.Payload{Schema: "pagespkg.row.v1", Data: json.RawMessage(`"` + strings.Repeat("x", size) + `"`)}
	}
	ids := map[string][]string{}
	if err := e.store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		// Another scope's, which no page may hold.
		if err := tx.PutWork(domain.Work{ID: "foreign", ScopeID: "other-scope", Kind: "other.kind", State: domain.WorkReady, CreatedAt: now, UpdatedAt: now}, 0); err != nil {
			return err
		}
		for i := range rows {
			at := now.Add(time.Duration(i) * time.Second)
			w := domain.Work{ID: domain.ID(fmt.Sprintf("w%02d", i)), ScopeID: extensionScope, Kind: "other.kind", State: domain.WorkReady, Context: data(i), CreatedAt: at, UpdatedAt: at}
			if err := tx.PutWork(w, 0); err != nil {
				return err
			}
			ids["state.works"] = append(ids["state.works"], string(w.ID))
		}
		for i := range rows {
			id := fmt.Sprintf("e%02d", i)
			for scope, id := range map[domain.ID]string{extensionScope: id, "other-scope": "foreign-" + id} {
				ev := domain.Event{ID: domain.ID(id), Type: "pagespkg.row", Source: "test", DeliveryID: id, OccurredAt: now, ReceivedAt: now}
				if scope == extensionScope {
					ev.WorkID, ev.Data = "w00", data(i)
				}
				if _, _, err := runtime.AcceptInTx(tx, scope, ev); err != nil {
					return err
				}
			}
			ids["state.events"] = append(ids["state.events"], id)
		}
		ids["state.work_events"] = ids["state.events"]
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	o := e.options(m.Name)
	o.Configure = func() protocol.ConfigureParams { return protocol.ConfigureParams{} }
	r := e.load(e.install(m, command), e.deps(), o)
	read := func(t *testing.T, in pagesInput) (out pagesOutput) {
		t.Helper()
		in.Work = "w00"
		out, err := readPages(ctx, r, in)
		if err != nil {
			t.Fatalf("%+v: %v", in, err)
		}
		return out
	}
	for method, want := range ids {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			// Pages bounded by their size, with a marker on all but the last.
			paged := read(t, pagesInput{Method: method, As: "paged"})
			if got := paged.ids(); paged.Refused != "" || !slices.Equal(got, want) || len(paged.Pages) != pages {
				t.Errorf("following next read %v in %d pages, refused %q; want %v in %d", got, len(paged.Pages), paged.Refused, want, pages)
			}
			for i, p := range paged.Pages {
				if alone := slices.Equal(p.IDs, want[large:large+1]); sized && (slices.Contains(p.IDs, want[large]) != alone || p.Bytes > protocol.MaxStatePageBytes+1024 && !alone) {
					t.Errorf("page %d of %v is %d bytes; want at most about %d, and the largest row alone", i, p.IDs, p.Bytes, protocol.MaxStatePageBytes)
				}
			}
			// The SDK follows the marker, up to the limit it is given.
			if got := read(t, pagesInput{Method: method, As: "sdk"}); !slices.Equal(got.ids(), want) {
				t.Errorf("the SDK read %v, want %v", got.ids(), want)
			}
			if got := read(t, pagesInput{Method: method, As: "sdk", Limit: 8}); !slices.Equal(got.ids(), want[:8]) {
				t.Errorf("the SDK read %v, want the first 8 of %v", got.ids(), want)
			}

			// An extension that doesn't know the marker would take a short
			// page for the end: it gets every row, or is refused.
			if got := read(t, pagesInput{Method: method, As: "unpaged", Limit: 4}); got.Refused != "" || !slices.Equal(got.ids(), want) {
				t.Errorf("without pages, four at a time: %v, refused %q; want %v", got.ids(), got.Refused, want)
			}
			all, refused := want, ""
			if sized {
				all, refused = nil, protocol.CodeInvalid
			}
			if got := read(t, pagesInput{Method: method, As: "unpaged"}); got.Refused != refused || !slices.Equal(got.ids(), all) {
				t.Errorf("without pages, all at once: %v, refused %q; want %v, refused %q", got.ids(), got.Refused, all, refused)
			}
		})
	}
}

// readPages calls the package's operation, as the toolbelt does.
func readPages(ctx context.Context, r *extproc.Remote, in pagesInput) (out pagesOutput, err error) {
	raw, err := json.Marshal(in)
	if err != nil {
		return out, err
	}
	a := extension.Authority{ScopeID: extensionScope, WorkID: "w00", ExecutionID: "pages-e1", ExpiresAt: time.Now().Add(time.Hour)}
	got, err := r.Registration().Operations[0].Handler(ctx, a, domain.Payload{Schema: "pagespkg.read.request.v1", Data: raw})
	if err != nil {
		return out, err
	}
	return out, json.Unmarshal(got.Data, &out)
}

// Under the race detector the rows are small: it follows every read this makes,
// but every byte of 250 MiB of JSON took it a minute (#1821). make
// ts-pages-check runs this without it, at the size that needs pages.
func TestStatePagesAreBoundedByTheirSize(t *testing.T) {
	row := pagedRow
	if raceEnabled {
		row = pagedRow / 64
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	m := pagesPackage().Manifest
	m.Command = []string{pagesPackageCommand}
	statePages(t, m, self, row)
}

// The same through the TypeScript SDK, which needs Node.
func TestStatePagesAreBoundedByTheirSizeTS(t *testing.T) {
	if os.Getenv("OPEN_CONDUIT_TS_PAGES_TESTS") == "" {
		t.Skip("run with make ts-pages-check")
	}
	script, err := filepath.Abs("testdata/pages/pages.mjs")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := exec.Command(script, "package-manifest").Output()
	if err != nil {
		t.Fatal(err)
	}
	m, err := protocol.ParseManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	statePages(t, m, script, pagedRow)
}
