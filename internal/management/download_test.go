package management

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// deadlineRecorder is a response writer that notes, at each write, the
// deadline set for it.
type deadlineRecorder struct {
	*httptest.ResponseRecorder
	pending time.Time
	writes  []time.Time
}

func (d *deadlineRecorder) SetWriteDeadline(t time.Time) error { d.pending = t; return nil }
func (d *deadlineRecorder) Write(p []byte) (int, error) {
	d.writes = append(d.writes, d.pending)
	d.pending = time.Time{}
	return d.ResponseRecorder.Write(p)
}

// Every write of a download over the network listener gets its write
// timeout afresh, and the owner-only socket, which has none, gains none.
func TestDownloadExtendsTheWriteDeadline(t *testing.T) {
	body := strings.Repeat("x", 200<<10)
	for name, tc := range map[string]struct {
		server *http.Server
		extend bool
	}{
		"network": {NetworkServer(nil), true},
		"socket":  {&http.Server{}, false},
	} {
		t.Run(name, func(t *testing.T) {
			w := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
			r := httptest.NewRequest("GET", "/", nil)
			r = r.WithContext(context.WithValue(r.Context(), http.ServerContextKey, tc.server))
			began := time.Now()
			// Only the reader's Read is offered, as an artifact store's may be.
			n, err := io.CopyN(extendingWriter(&call{r: r, w: w}), struct{ io.Reader }{strings.NewReader(body)}, int64(len(body)))
			if err != nil || n != int64(len(body)) || w.Body.String() != body {
				t.Fatalf("copied %d: %v", n, err)
			}
			if tc.extend && len(w.writes) < 2 {
				t.Fatalf("%d writes, want the copy in pieces", len(w.writes))
			}
			for i, at := range w.writes {
				if tc.extend && at.Before(began.Add(tc.server.WriteTimeout)) || !tc.extend && !at.IsZero() {
					t.Fatalf("write %d has deadline %v", i, at)
				}
			}
		})
	}
}
