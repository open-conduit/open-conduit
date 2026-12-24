package extension

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

// Delivery addresses (issue #1307). An extension that takes webhooks says
// where an outside service should send for each of its entries, and who is
// sending there already, so a person setting the service up is shown the
// address by any client without the client knowing the extension.
//
// The extension knows the path; the host knows the public address in front
// of its webhook listener, and puts the two together. An address whose path
// is enough to send to (it carries a token) is a secret: the extension marks
// it and leaves the path out, and the host asks for that one path
// (AddressRevealer) only for an admin who asked to see it, and records that
// it did.

// Delivery address limits.
const (
	MaxAddressName = 200
	MaxAddressPath = 2048
	// MaxAddressSenders is the most senders one address names. An extension
	// that knows more names the latest.
	MaxAddressSenders = 200
	MaxSenderID       = 2048
)

// DeliveryAddress is one place an outside service sends what an entry
// takes.
type DeliveryAddress struct {
	// Source is the entry: the name of an ingress source the extension's
	// latest configure registered.
	Source string
	// Name tells the addresses of an entry that has several apart (one for
	// each of its hooks, say). It is "" for an entry's only address.
	Name string
	// Path is where on the host's webhook listener the service sends: a
	// path the extension serves, with a query if it needs one. It is ""
	// when Secret.
	Path string
	// Secret says that whoever knows the address can send to it.
	Secret bool
	// Senders are who is connected, where the extension can tell: nil when
	// it can't, and empty when it can and nobody is yet.
	Senders []AddressSender
}

// AddressSender is one sender connected to an address: a topic subscribed
// to it, say. ID is the service's own identifier for it, which must not be
// secret, and Since when it connected (zero when the extension doesn't
// know).
type AddressSender struct {
	ID    string
	Since time.Time
}

// AddressProvider is implemented by an extension that takes webhooks and
// says where they are sent.
type AddressProvider interface {
	// DeliveryAddresses are the addresses of every entry of the latest
	// configure that takes deliveries. It resolves no secret and is asked
	// whenever a client lists them, so it is quick.
	DeliveryAddresses(ctx context.Context) ([]DeliveryAddress, error)
}

// AddressRevealer is implemented by an AddressProvider that marks any of its
// addresses Secret.
type AddressRevealer interface {
	// RevealAddress is the path of an address marked Secret. It resolves
	// the secrets of that entry and no other. Its error reaches the admin
	// who asked when it is an OperationError, which must not carry the path.
	RevealAddress(ctx context.Context, source, name string) (string, error)
}

// Validate checks an address as the host lists it. It never quotes the
// path, which an extension may have put a secret in by mistake.
func (a DeliveryAddress) Validate() error {
	if a.Source == "" {
		return fmt.Errorf("delivery address: %w: no source", ErrInvalid)
	}
	if len(a.Name) > MaxAddressName || !plainLine(a.Name) {
		return fmt.Errorf("delivery address of %s: %w: name must be one line of at most %d bytes", a.Source, ErrInvalid, MaxAddressName)
	}
	if a.Secret && a.Path != "" {
		return fmt.Errorf("delivery address of %s: %w: a secret address is listed without its path", a.Source, ErrInvalid)
	}
	if !a.Secret {
		if _, err := AddressPath(a.Path); err != nil {
			return fmt.Errorf("delivery address of %s: %w", a.Source, err)
		}
	}
	if len(a.Senders) > MaxAddressSenders {
		return fmt.Errorf("delivery address of %s: %w: over %d senders", a.Source, ErrInvalid, MaxAddressSenders)
	}
	for _, s := range a.Senders {
		if s.ID == "" || len(s.ID) > MaxSenderID || !plainLine(s.ID) {
			return fmt.Errorf("delivery address of %s: %w: a sender's ID must be one line of at most %d bytes", a.Source, ErrInvalid, MaxSenderID)
		}
	}
	return nil
}

// AddressPath checks an address's path and returns it without its query, as
// the webhook listener matches it. Its error never quotes the path.
func AddressPath(path string) (string, error) {
	invalid := fmt.Errorf("%w: the path must be an absolute URL path of at most %d bytes, as it is sent", ErrInvalid, MaxAddressPath)
	if len(path) > MaxAddressPath || !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") || strings.ContainsAny(path, "#\\ ") || !plainLine(path) {
		return "", invalid
	}
	u, err := url.ParseRequestURI(path)
	if err != nil {
		return "", invalid
	}
	for _, part := range strings.Split(u.Path, "/") {
		if part == "." || part == ".." {
			return "", invalid
		}
	}
	return u.Path, nil
}

// plainLine reports whether s is valid text with no control characters.
func plainLine(s string) bool {
	return utf8.ValidString(s) && strings.IndexFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f }) < 0
}
