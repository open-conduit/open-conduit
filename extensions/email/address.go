package email

import (
	"regexp"
	"strings"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

// Person is somebody a message is from or to. Address is canonical
// (canonicalAddress), and Name is whatever the sender called them.
type Person struct {
	Address string `json:"address"`
	Name    string `json:"name,omitempty"`
}

// String is the person as a mail client writes them.
func (p Person) String() string {
	if p.Name == "" {
		return p.Address
	}
	return p.Name + " <" + p.Address + ">"
}

var (
	// localPattern is an unquoted local part (RFC 5322 dot-atom), in ASCII:
	// one that needs quotes or UTF-8 is an address many servers can't be sent
	// mail for, so nobody is heard, or answered, at one.
	localPattern  = regexp.MustCompile("^[a-z0-9!#$%&'*+/=?^_`{|}~-]+(\\.[a-z0-9!#$%&'*+/=?^_`{|}~-]+)*$")
	domainPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)
)

// canonicalAddress is an address in lower case with its domain in ASCII, ""
// for anything that isn't a plain address. Local parts are compared without
// regard to case, as every provider in practice delivers them.
func canonicalAddress(v string) string {
	v = strings.TrimSpace(v)
	at := strings.LastIndexByte(v, '@')
	if at <= 0 || len(v) > 254 {
		return ""
	}
	local, domain := strings.ToLower(v[:at]), asciiDomain(v[at+1:])
	if domain == "" || len(local) > 64 || !localPattern.MatchString(local) {
		return ""
	}
	return local + "@" + domain
}

// asciiDomain is a domain in lower case ASCII without a final dot, "" for
// anything that isn't one.
func asciiDomain(v string) string {
	v = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(v), "."))
	if a, err := idna.Lookup.ToASCII(v); err == nil {
		v = a
	}
	if len(v) > 253 || !domainPattern.MatchString(v) {
		return ""
	}
	return v
}

// domainOf is an address's domain.
func domainOf(address string) string {
	return address[strings.LastIndexByte(address, '@')+1:]
}

// aligned reports whether two domains belong to one organisation: they are
// the same, or have the same registrable domain (one label below a public
// suffix), which is DMARC's relaxed alignment (RFC 7489 section 3.1).
func aligned(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	x, err := publicsuffix.EffectiveTLDPlusOne(a)
	if err != nil {
		return false // a is itself a public suffix, which nobody shares
	}
	y, err := publicsuffix.EffectiveTLDPlusOne(b)
	return err == nil && x == y
}
