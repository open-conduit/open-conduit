package extension_test

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
)

// Only a delivery that is invalid, and so would be refused again, is
// answered 422. One entry that may yet accept it keeps the sender trying,
// whichever entry failed first.
func TestWebhookRefusal(t *testing.T) {
	invalid, down := fmt.Errorf("%w: too deep", extension.ErrInvalid), errors.New("down")
	for _, tc := range []struct {
		failures []error
		want     int
	}{
		{[]error{invalid}, http.StatusUnprocessableEntity},
		{[]error{down}, http.StatusServiceUnavailable},
		{[]error{invalid, down}, http.StatusServiceUnavailable},
		{[]error{down, invalid}, http.StatusServiceUnavailable},
		{[]error{invalid, invalid}, http.StatusUnprocessableEntity},
	} {
		var failed error
		for _, err := range tc.failures {
			failed = extension.WorstRefusal(failed, err)
		}
		if got := extension.WebhookRefusal(failed); got != tc.want {
			t.Errorf("%v: %d, want %d", tc.failures, got, tc.want)
		}
	}
	if extension.WorstRefusal(nil, nil) != nil {
		t.Error("no failure is a refusal")
	}
}
