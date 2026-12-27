package webhook

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"hash"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// Signature is a hook's check of the sender's own signature, on top of
// the URL token: senders such as GitHub, Slack, Stripe or Jira sign each
// body with a secret of their own. A delivery that doesn't verify is
// refused with 401 before it is accepted.
type Signature struct {
	// Secret names the entry secret the sender signs with (one of the
	// entry's secret_names).
	Secret string `json:"secret"`
	// Header is the header the signature is in ("X-Hub-Signature-256").
	// Its value is split on commas and spaces, and each item that starts
	// with Prefix is a signature; one of them must verify, so a sender
	// that sends several (Stripe while it rolls its secret) is taken.
	Header string `json:"header"`
	// Algorithm is hmac-sha256 (the default), hmac-sha1 or hmac-sha512.
	Algorithm string `json:"algorithm,omitempty"`
	// Encoding is how the MAC is written: hex (the default) or base64.
	Encoding string `json:"encoding,omitempty"`
	// Prefix is what comes before each signature ("sha256=", "v0=",
	// "v1="), stripped before it is compared.
	Prefix string `json:"prefix,omitempty"`
	// Signed is what the sender signs, from {body}, {timestamp},
	// {header:<name>} and literal text ("v0:{timestamp}:{body}"). It is
	// {body} by default and must hold {body} once.
	Signed string `json:"signed,omitempty"`
	// Timestamp is where the signed time of sending is read, for a sender
	// that signs one: header:<name>, body:<JSON pointer>, or
	// signature:<prefix> for an item of the signature header ("t=" for
	// Stripe). It is Unix seconds, or milliseconds when it is over 10^11.
	// A delivery whose time is further than ToleranceSeconds from now is
	// refused, so a captured delivery can't be replayed later.
	Timestamp string `json:"timestamp,omitempty"`
	// ToleranceSeconds is how far the timestamp may be from now: 300 by
	// default, at most a day.
	ToleranceSeconds int `json:"tolerance_seconds,omitempty"`
}

// DefaultTolerance is a signed timestamp's tolerance when the hook sets
// none.
const DefaultTolerance = 300

// MaxTolerance bounds a signed timestamp's tolerance.
const MaxTolerance = 86400

// verifier is a parsed Signature.
type verifier struct {
	sig       Signature
	hash      func() hash.Hash
	parts     []part
	timestamp *Key
	inSig     string // the signature item prefix the timestamp is read from
	tolerance time.Duration
}

// part is one piece of the signed template: literal text, the body, the
// timestamp or a header.
type part struct {
	kind  byte // 'l' literal, 'b' body, 't' timestamp, 'h' header
	value string
}

// errSignature is a delivery whose signature doesn't verify; its text is
// what the sender sees with the 401.
type errSignature string

func (e errSignature) Error() string { return string(e) }

// parse reads the hook's check, with what is wrong with it: an error at a field
// of the signature, whose message never quotes a value. The verifier is
// usable only when nothing is.
func (s Signature) parse() (*verifier, *extension.ConfigError) {
	v, ce := &verifier{sig: s}, &extension.ConfigError{}
	if s.Secret == "" {
		ce.Add("/secret", "missing_secret", "a signature needs the secret the sender signs with, one of the entry's secret_names")
	}
	if !headerPattern.MatchString(s.Header) {
		ce.Add("/header", "invalid_header", "header must be the name of the header the signature is in, such as X-Hub-Signature-256")
	}
	v.sig.Header = http.CanonicalHeaderKey(s.Header)
	switch s.Algorithm {
	case "", "hmac-sha256":
		v.hash = sha256.New
	case "hmac-sha1":
		v.hash = sha1.New
	case "hmac-sha512":
		v.hash = sha512.New
	default:
		ce.Add("/algorithm", "unknown_algorithm", "algorithm must be hmac-sha256, hmac-sha1 or hmac-sha512")
	}
	switch s.Encoding {
	case "", "hex", "base64":
	default:
		ce.Add("/encoding", "unknown_encoding", "encoding must be hex or base64")
	}
	if strings.ContainsAny(s.Prefix, ", \t") || len(s.Prefix) > 32 {
		ce.Add("/prefix", "invalid_prefix", "prefix must be at most 32 bytes, without commas or spaces")
	}
	stamped, wrong := v.parseSigned(s.Signed)
	if wrong != "" {
		ce.Add("/signed", "invalid_signed", wrong)
	}
	if s.Timestamp == "" {
		if stamped {
			ce.Add("/timestamp", "missing_timestamp", "signed holds {timestamp}, so the signature needs timestamp, where that is read")
		}
		if s.ToleranceSeconds != 0 {
			ce.Add("/tolerance_seconds", "tolerance_without_timestamp", "tolerance_seconds needs timestamp")
		}
		return v, ce
	}
	covered := stamped || wrong != ""
	if p, ok := strings.CutPrefix(s.Timestamp, "signature:"); ok {
		if p == "" || strings.ContainsAny(p, ", \t") || p == s.Prefix {
			ce.Add("/timestamp", "invalid_timestamp", "timestamp must name a signature item's prefix other than the signature's own after signature:")
			covered = true
		}
		v.inSig = p
	} else if k, err := ParseKey(s.Timestamp); err != nil {
		ce.Add("/timestamp", "invalid_timestamp", "timestamp must be header:<name>, body:<JSON pointer> or signature:<prefix>")
		covered = true
	} else {
		v.timestamp = &k
		covered = covered || k.Pointer != ""
	}
	// A timestamp the signature doesn't cover proves nothing: a replay
	// could set it to now.
	if !covered {
		ce.Add("/timestamp", "unsigned_timestamp", "the timestamp isn't signed: put {timestamp} in signed")
	}
	switch tol := s.ToleranceSeconds; {
	case tol == 0:
		v.tolerance = DefaultTolerance * time.Second
	case tol < 0 || tol > MaxTolerance:
		ce.Add("/tolerance_seconds", "out_of_range", fmt.Sprintf("tolerance_seconds must be 1 to %d", MaxTolerance))
	default:
		v.tolerance = time.Duration(tol) * time.Second
	}
	return v, ce
}

// parseSigned reads the template of what the sender signs into v.parts: whether
// it holds the timestamp, and what is wrong with it, "" when nothing.
func (v *verifier) parseSigned(signed string) (stamped bool, wrong string) {
	if signed == "" {
		signed = "{body}"
	}
	if len(signed) > 256 {
		return false, "signed must be at most 256 bytes"
	}
	bodies := 0
	for rest := signed; rest != ""; {
		i := strings.IndexAny(rest, "{}")
		if i < 0 {
			v.parts = append(v.parts, part{'l', rest})
			break
		}
		if rest[i] == '}' {
			return stamped, "signed has a } without its {"
		}
		if i > 0 {
			v.parts = append(v.parts, part{'l', rest[:i]})
		}
		j := strings.IndexByte(rest[i:], '}')
		if j < 0 {
			return stamped, "signed has a { without its }"
		}
		name := rest[i+1 : i+j]
		rest = rest[i+j+1:]
		switch {
		case name == "body":
			bodies++
			v.parts = append(v.parts, part{'b', ""})
		case name == "timestamp":
			stamped = true
			v.parts = append(v.parts, part{'t', ""})
		case strings.HasPrefix(name, "header:") && headerPattern.MatchString(name[len("header:"):]):
			v.parts = append(v.parts, part{'h', http.CanonicalHeaderKey(name[len("header:"):])})
		default:
			return stamped, "signed takes only {body}, {timestamp} and {header:<name>} in braces"
		}
	}
	if bodies != 1 {
		return stamped, "signed must hold {body} once"
	}
	return stamped, ""
}

// signatures reads the signatures a request carries, and the timestamp among
// them when the hook reads it there. It fails when there is no signature.
func (v *verifier) signatures(h http.Header) (sigs []string, stamp string, err error) {
	for _, item := range strings.FieldsFunc(strings.Join(h.Values(v.sig.Header), ","), func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }) {
		if v.inSig != "" && strings.HasPrefix(item, v.inSig) {
			stamp = item[len(v.inSig):]
			continue
		}
		if s, ok := strings.CutPrefix(item, v.sig.Prefix); ok && s != "" {
			sigs = append(sigs, s)
		}
	}
	if len(sigs) == 0 {
		return nil, "", errSignature("no signature in " + v.sig.Header)
	}
	return sigs, stamp, nil
}

// verify checks a delivery's signature and, when the hook reads one, its
// signed timestamp against now.
func (v *verifier) verify(h http.Header, body []byte, secret string, now time.Time) error {
	sigs, stamp, err := v.signatures(h)
	if err != nil {
		return err
	}
	if v.sig.Timestamp != "" {
		if v.timestamp != nil {
			stamp, _ = v.timestamp.Value(h, body)
		}
		n, err := strconv.ParseInt(stamp, 10, 64)
		if err != nil || n <= 0 {
			return errSignature("no signed timestamp in " + v.sig.Timestamp)
		}
		at := time.Unix(n, 0)
		if n > 1e11 {
			at = time.UnixMilli(n)
		}
		if d := now.Sub(at); d > v.tolerance || d < -v.tolerance {
			return errSignature("signed timestamp is outside the hook's tolerance")
		}
	}
	mac := hmac.New(v.hash, []byte(secret))
	for _, p := range v.parts {
		switch p.kind {
		case 'l':
			mac.Write([]byte(p.value))
		case 'b':
			mac.Write(body)
		case 't':
			mac.Write([]byte(stamp))
		case 'h':
			mac.Write([]byte(h.Get(p.value)))
		}
	}
	want := mac.Sum(nil)
	for _, s := range sigs {
		var got []byte
		var err error
		if v.sig.Encoding == "base64" {
			got, err = base64.StdEncoding.DecodeString(s)
		} else {
			got, err = hex.DecodeString(s)
		}
		if err == nil && hmac.Equal(got, want) {
			return nil
		}
	}
	return errSignature("signature in " + v.sig.Header + " does not verify")
}
