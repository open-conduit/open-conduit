package extension

import (
	"errors"
	"strings"
	"testing"
)

func TestDeliveryAddressValidate(t *testing.T) {
	ok := func(what string, a DeliveryAddress) {
		t.Helper()
		if err := a.Validate(); err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
	refused := func(what string, a DeliveryAddress) {
		t.Helper()
		err := a.Validate()
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", what, err)
		}
		// An extension may have put a secret in the path by mistake.
		if err != nil && strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s: the refusal quotes the path: %v", what, err)
		}
	}
	ok("plain", DeliveryAddress{Source: "desk/a", Path: "/desk/a"})
	ok("with a query", DeliveryAddress{Source: "desk/a", Path: "/desk/a?team=1"})
	ok("secret", DeliveryAddress{Source: "desk/a", Name: "tickets", Secret: true, Senders: []AddressSender{{ID: "arn:x"}}})
	refused("no source", DeliveryAddress{Path: "/desk/a"})
	refused("no path", DeliveryAddress{Source: "desk/a"})
	refused("secret with its path", DeliveryAddress{Source: "desk/a", Secret: true, Path: "/desk/a/s3cret"})
	refused("a name of two lines", DeliveryAddress{Source: "desk/a", Name: "a\nb", Path: "/desk/a"})
	refused("a sender with no ID", DeliveryAddress{Source: "desk/a", Path: "/desk/a", Senders: []AddressSender{{}}})
	refused("too many senders", DeliveryAddress{Source: "desk/a", Path: "/desk/a", Senders: make([]AddressSender, MaxAddressSenders+1)})
	for _, path := range []string{"desk/s3cret", "//s3cret/desk", "https://s3cret/desk", "/desk/../s3cret", "/desk/%2E%2e/s3cret", "/desk/s3cret#x", "/desk/s3cret x", "/desk/s3cret\n", "/desk/%zz/s3cret", "/s3cret" + strings.Repeat("x", MaxAddressPath)} {
		refused(path, DeliveryAddress{Source: "desk/a", Path: path})
	}
}
