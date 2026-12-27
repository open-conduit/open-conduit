package email

import (
	"bytes"
	"context"
	"errors"
	"net"
	"strings"
	"time"

	"github.com/emersion/go-message/mail"
	"github.com/emersion/go-msgauth/dkim"
)

// What ties a message to the domain its From names. Anyone can write any From,
// so the address in it says nothing until one of two checks passes for that
// domain, or one of the same organisation (aligned):
//
//   - DKIM: a signature over the message, From included, by the domain.
//   - SPF: the message came from a server the domain lists, for the domain in
//     the envelope's MAIL FROM. Only the server that received the message can
//     check that, since it alone saw where it came from.
//
// This is DMARC's test (RFC 7489) without the policy a domain publishes: a
// message neither ties to its domain isn't heard, whatever the domain asks to
// be done with it. The verdicts come from three places, and are judged here
// the same way whichever they come from: the daemon's own DKIM check, the
// Authentication-Results header of the one server an entry trusts, and what a
// platform sends with a message.

// Verdict is one check of a message: its result, in the words of RFC 8601
// ("pass", "fail", "none", "temperror" …), and the domain it is for.
type Verdict struct {
	Result string `json:"result"`
	Domain string `json:"domain"`
}

func (v Verdict) passed() bool { return strings.EqualFold(v.Result, "pass") }

// Verdicts are the checks of a message.
type Verdicts struct {
	// SPF is for the domain of the envelope's MAIL FROM.
	SPF *Verdict `json:"spf,omitempty"`
	// DKIM has one for each signature, for the domain that signed (d=).
	DKIM []Verdict `json:"dkim,omitempty"`
}

// Ways a message is tied to its sender's domain (MessagePayload.TiedBy).
const (
	TiedByDKIM = "dkim"
	TiedBySPF  = "spf"
)

// ties is how the verdicts tie a message to domain, "" when they don't.
func (v Verdicts) ties(domain string) string {
	for _, d := range v.DKIM {
		if d.passed() && aligned(asciiDomain(d.Domain), domain) {
			return TiedByDKIM
		}
	}
	if v.SPF != nil && v.SPF.passed() && aligned(asciiDomain(v.SPF.Domain), domain) {
		return TiedBySPF
	}
	return ""
}

// missing says why nothing ties a message to domain, for an operator.
func (v Verdicts) missing(domain string) string {
	var other, failed []string
	for _, d := range v.DKIM {
		signer := asciiDomain(d.Domain)
		switch {
		case signer == "":
		case !aligned(signer, domain):
			other = append(other, signer)
		case !d.passed():
			failed = append(failed, signer)
		}
	}
	say := "nothing in it was signed by " + domain
	switch {
	case len(failed) > 0:
		say = "the DKIM signature of " + failed[0] + " didn't verify"
	case len(other) > 0:
		say = "it was signed by " + other[0] + ", not by " + domain
	}
	switch {
	case v.SPF == nil:
	case !v.SPF.passed():
		say += ", and SPF didn't pass"
	default:
		say += ", and SPF passed for " + clean(v.SPF.Domain, 253) + ", not for " + domain
	}
	return say
}

// join is v with other's checks added.
func (v Verdicts) join(other Verdicts) Verdicts {
	v.DKIM = append(append([]Verdict{}, v.DKIM...), other.DKIM...)
	if v.SPF == nil {
		v.SPF = other.SPF
	}
	return v
}

// lookupTXT reads a domain's TXT records.
type lookupTXT func(ctx context.Context, name string) ([]string, error)

// errCheckLater is a DKIM check that couldn't be made now, such as when DNS
// doesn't answer. It says nothing about the message, so the message waits for
// it rather than being judged without it.
var errCheckLater = errors.New("the sender couldn't be checked: DNS didn't answer")

const (
	// maxSignatures is how many of a message's DKIM signatures are checked.
	maxSignatures = 8
	dnsTimeout    = 10 * time.Second
)

// checkDKIM checks a raw message's signatures against the keys in DNS. It is
// errCheckLater when a signature that would tie the message to domain couldn't
// be checked and none did.
//
// The library refuses what makes a signature mean less than it seems to: one
// that covers only part of the body (l=), that leaves From out, that has
// expired, or that is made with SHA-1 or a key under 1024 bits.
func checkDKIM(ctx context.Context, raw []byte, domain string, lookup lookupTXT) (Verdicts, error) {
	var out Verdicts
	checks, err := dkim.VerifyWithOptions(bytes.NewReader(raw), &dkim.VerifyOptions{MaxVerifications: maxSignatures, LookupTXT: func(name string) ([]string, error) {
		ctx, cancel := context.WithTimeout(ctx, dnsTimeout)
		defer cancel()
		txts, err := lookup(ctx, name)
		if err == nil && len(txts) == 1 && inTesting(txts[0]) {
			// RFC 6376 section 3.6.1: a signature by a domain that is
			// testing DKIM counts for no more than none.
			return nil, nil
		}
		var dns *net.DNSError
		if err != nil && !errors.As(err, &dns) {
			return nil, &net.DNSError{Err: err.Error(), Name: name, IsTemporary: true}
		}
		return txts, err
	}})
	if err != nil && !errors.Is(err, dkim.ErrTooManySignatures) {
		return out, nil // not a message a signature can be checked on
	}
	later := false
	for _, c := range checks {
		v := Verdict{Result: "pass", Domain: c.Domain}
		if c.Err != nil {
			v.Result = "fail"
			if dkim.IsTempFail(c.Err) {
				v.Result = "temperror"
				later = later || aligned(asciiDomain(c.Domain), domain)
			}
		}
		out.DKIM = append(out.DKIM, v)
	}
	if later && out.ties(domain) == "" {
		return out, errCheckLater
	}
	return out, nil
}

// inTesting reports whether a DKIM key record says its domain is testing (t=y).
func inTesting(record string) bool {
	for _, tag := range strings.Split(record, ";") {
		if k, v, ok := strings.Cut(tag, "="); ok && strings.TrimSpace(k) == "t" {
			for _, flag := range strings.Split(v, ":") {
				if strings.TrimSpace(flag) == "y" {
					return true
				}
			}
		}
	}
	return false
}

// trustedVerdicts are the checks server says it made of a message, from the
// Authentication-Results header it added. A server adds its headers on top of
// those a message came with, and must remove any that claim to be its own (RFC
// 8601 section 5), so only the first of them is read, and only when it is the
// server's: anything below it may be the sender's own words.
func trustedVerdicts(h mail.Header, server string) Verdicts {
	f := h.FieldsByKey("Authentication-Results")
	if server == "" || !f.Next() {
		return Verdicts{}
	}
	name, v, ok := readResults(f.Value())
	if !ok || !strings.EqualFold(name, server) {
		return Verdicts{}
	}
	return v
}

// readResults reads an Authentication-Results value (RFC 8601 section 2.2):
// the server that made it, and its SPF and DKIM results. A server may quote
// the sender in it, in a comment or in the MAIL FROM it names, so those are
// read as the grammar has them, and a value that isn't well formed says
// nothing.
func readResults(value string) (server string, v Verdicts, ok bool) {
	segments, ok := scanResults(value)
	if !ok || len(segments[0]) == 0 || len(segments[0]) > 2 || len(segments[0]) == 2 && segments[0][1] != "1" {
		return "", v, false
	}
	server = segments[0][0]
	for _, words := range segments[1:] {
		if len(words) == 0 {
			continue
		}
		method, result, found := strings.Cut(words[0], "=")
		if !found {
			continue // "none"
		}
		method, _, _ = strings.Cut(strings.ToLower(method), "/")
		props := map[string]string{}
		for _, w := range words[1:] {
			k, val, found := strings.Cut(w, "=")
			if !found {
				continue
			}
			k = strings.ToLower(k)
			if _, twice := props[k]; twice {
				return "", Verdicts{}, false
			}
			props[k] = val
		}
		switch method {
		case "dkim":
			d := props["header.d"]
			if d == "" {
				// Some servers name only the identity, which is in the
				// signing domain or below it.
				d = props["header.i"]
				d = d[strings.LastIndexByte(d, '@')+1:]
			}
			v.DKIM = append(v.DKIM, Verdict{Result: strings.ToLower(result), Domain: d})
		case "spf":
			from := props["smtp.mailfrom"]
			v.SPF = &Verdict{Result: strings.ToLower(result), Domain: from[strings.LastIndexByte(from, '@')+1:]}
		}
	}
	return server, v, true
}

// scanResults splits an Authentication-Results value into its parts between
// semicolons, and each into words, without the comments. A quoted string is
// part of the word it is in, whatever is in it. ok is false when a comment or
// a quoted string has no end.
func scanResults(value string) (segments [][]string, ok bool) {
	var words []string
	var word strings.Builder
	open := false // a word has begun
	flush := func() {
		if open {
			words = append(words, word.String())
		}
		word.Reset()
		open = false
	}
	for i := 0; i < len(value); i++ {
		switch c := value[i]; c {
		case ' ', '\t', '\r', '\n':
			flush()
		case ';':
			flush()
			segments, words = append(segments, words), nil
		case '(':
			flush()
			depth := 1
			for i++; i < len(value) && depth > 0; i++ {
				switch value[i] {
				case '\\':
					i++
				case '(':
					depth++
				case ')':
					depth--
				}
			}
			if depth > 0 {
				return nil, false
			}
			i--
		case '"':
			open = true
			for i++; i < len(value) && value[i] != '"'; i++ {
				if value[i] == '\\' {
					i++
				}
				if i < len(value) {
					word.WriteByte(value[i])
				}
			}
			if i >= len(value) {
				return nil, false
			}
		default:
			open = true
			word.WriteByte(c)
		}
	}
	flush()
	return append(segments, words), true
}
