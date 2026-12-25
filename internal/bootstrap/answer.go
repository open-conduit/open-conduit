package bootstrap

import (
	"net/http"
	"time"
)

// webhookAnswerTimeout is how long a sender has to take the answer to its
// webhook request.
const webhookAnswerTimeout = time.Minute

// answerWriter gives a request's answer webhookAnswerTimeout from when it
// starts. http.Server's WriteTimeout runs from when the request's header was
// read, so any fixed one would cut off the answer of a webhook that waited
// long enough for its turn or for the database, neither of which has a limit
// (extproc.Remote.Webhook), and the sender of a delivery that was accepted
// would hear that it failed.
type answerWriter struct {
	http.ResponseWriter
	started bool
}

func (w *answerWriter) start() {
	if w.started {
		return
	}
	w.started = true
	// A writer with no connection (a test's) has no deadline to set.
	_ = http.NewResponseController(w.ResponseWriter).SetWriteDeadline(time.Now().Add(webhookAnswerTimeout))
}

func (w *answerWriter) WriteHeader(status int) {
	w.start()
	w.ResponseWriter.WriteHeader(status)
}

func (w *answerWriter) Write(b []byte) (int, error) {
	w.start()
	return w.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the connection.
func (w *answerWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
