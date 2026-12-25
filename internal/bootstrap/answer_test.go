package bootstrap

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/internal/config"
)

// The listener has a write timeout, and an answer has all of it however long
// its handler took: one that starts after the timeout has passed still
// arrives. Without that, the control's, it is cut off.
func TestAnAnswerOutlivesTheListenersWriteTimeout(t *testing.T) {
	d := tunnelDaemon()
	stop, err := d.startWebhooks(context.Background(), config.Webhooks{Addr: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if got := d.hooks.server.WriteTimeout; got != webhookAnswerTimeout {
		t.Fatalf("the listener's write timeout is %s", got)
	}
	get := func(h http.Handler) (int, error) {
		srv := httptest.NewUnstartedServer(h)
		// Passed by the time any handler answers.
		srv.Config.WriteTimeout = time.Nanosecond
		srv.Config.ErrorLog = slog.NewLogLogger(slog.NewTextHandler(io.Discard, nil), slog.LevelError)
		srv.Start()
		defer srv.Close()
		res, err := srv.Client().Get(srv.URL + "/nowhere")
		if err != nil {
			return 0, err
		}
		return res.StatusCode, res.Body.Close()
	}
	if code, err := get(d.webhookHandler()); err != nil || code != http.StatusNotFound {
		t.Fatalf("the listener's answer: %d, %v", code, err)
	}
	if code, err := get(http.HandlerFunc(http.NotFound)); err == nil {
		t.Fatalf("the control was answered %d", code)
	}
}

// deadlineWriter records the write deadlines set on it.
type deadlineWriter struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
}

func (w *deadlineWriter) SetWriteDeadline(at time.Time) error {
	w.deadlines = append(w.deadlines, at)
	return nil
}

// An answer's time starts once, when the answer does.
func TestAnAnswersTimeStartsWithIt(t *testing.T) {
	conn := &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
	w := &answerWriter{ResponseWriter: conn}
	if len(conn.deadlines) != 0 {
		t.Fatal("a deadline before any answer")
	}
	from := time.Now()
	w.WriteHeader(http.StatusAccepted)
	_, _ = w.Write([]byte("ok"))
	_, _ = w.Write([]byte("ok"))
	if len(conn.deadlines) != 1 || conn.deadlines[0].Before(from.Add(webhookAnswerTimeout)) || conn.Code != http.StatusAccepted {
		t.Fatalf("deadlines %v, status %d", conn.deadlines, conn.Code)
	}
}
