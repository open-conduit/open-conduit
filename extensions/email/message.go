package email

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/emersion/go-message"
	_ "github.com/emersion/go-message/charset" // the character sets mail comes in
	"github.com/emersion/go-message/mail"

	"github.com/open-conduit/open-conduit/extension"
)

const (
	// MaxMessage bounds a raw message read whole. A bigger one is recorded
	// from its headers alone and isn't heard.
	MaxMessage = 50 << 20
	// maxText bounds a message's text in its Event, as Slack's does. The rest
	// is read with email.file (fileText).
	maxText = 40000
	// maxPartText bounds the text decoded from a message at all.
	maxPartText = 4 << 20
	// maxParts and maxDepth bound the MIME parts of a message that are looked
	// at, so a message made to be expensive isn't.
	maxParts = 500
	maxDepth = 20
	// maxFiles is how many attachments an Event lists.
	maxFiles = 50
	// maxPeople is how many of a message's recipients an Event lists.
	maxPeople = 100
)

// File is an attachment, as its message's Event names it.
type File struct {
	// ID is the attachment's place in its message, from "1".
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
	Type string `json:"type,omitempty"`
	Size int64  `json:"size,omitempty"`
}

// fileText is the ID email.file takes for a message's whole text, when its
// Event has only the beginning.
const fileText = "text"

// parsed is a raw message, read.
type parsed struct {
	header mail.Header
	// malformed says why the message can't be trusted to say what it seems
	// to, "" when it can.
	malformed string
	messageID string
	// inReplyTo and references are the messages it says it answers, as the
	// headers list them.
	inReplyTo, references []string
	from                  Person
	to, cc                []Person
	subject               string
	text                  string
	files                 []File
}

// once are the header fields a message has at most one of (RFC 5322 section
// 3.6, RFC 2045 section 3). A DKIM signature covers the last of several, and
// readers show the first, so a second one added on top of a signed message
// would pass for what the sender signed.
var once = []string{"From", "Sender", "Reply-To", "To", "Cc", "Subject", "Date", "Message-Id", "In-Reply-To", "References",
	"Mime-Version", "Content-Type", "Content-Transfer-Encoding"}

var messageIDPattern = regexp.MustCompile(`<([^<>\s]{1,900})>`)

// messageIDs are the message IDs a header field lists, without their angle
// brackets. Enough mail has IDs the grammar doesn't allow that they are taken
// for whatever is between the brackets.
func messageIDs(v string) []string {
	var out []string
	for _, m := range messageIDPattern.FindAllStringSubmatch(v, 200) {
		if !slices.Contains(out, m[1]) {
			out = append(out, m[1])
		}
	}
	return out
}

// readHeader is a raw message's header, for telling whose it is before any
// more of it is read.
func readHeader(raw []byte) (mail.Header, error) {
	e, err := message.Read(bytes.NewReader(raw))
	if e == nil {
		return mail.Header{}, err
	}
	return mail.Header{Header: e.Header}, nil
}

// parse reads a raw message. It fails on nothing: a message that can't be read
// is malformed.
func parse(raw []byte) parsed {
	e, err := message.Read(bytes.NewReader(raw))
	if e == nil {
		return parsed{malformed: "its headers can't be read (" + clean(err.Error(), 100) + ")"}
	}
	p := parseHeader(mail.Header{Header: e.Header})
	w := &walker{}
	text, _ := w.walk(e, 0)
	p.text, p.files = strings.TrimSpace(text), w.files
	return p
}

// parseHeader is parse of a message's header alone.
func parseHeader(h mail.Header) parsed {
	p := parsed{header: h}
	for _, k := range once {
		if n := h.FieldsByKey(k).Len(); n > 1 {
			p.malformed = fmt.Sprintf("it has %d %s headers, and a message has one", n, k)
		}
	}
	p.subject, _ = h.Subject()
	p.subject = clean(p.subject, 500)
	if ids := messageIDs(h.Get("Message-Id")); len(ids) > 0 {
		p.messageID = ids[0]
	}
	p.inReplyTo, p.references = messageIDs(h.Get("In-Reply-To")), messageIDs(h.Get("References"))
	p.to, p.cc = people(h, "To"), people(h, "Cc")
	from, err := h.AddressList("From")
	switch {
	case p.malformed != "":
	case err != nil || len(from) == 0:
		p.malformed = "its From header has no address that can be read"
	case len(from) > 1:
		p.malformed = "its From header names several people"
	}
	if len(from) > 0 {
		p.from = Person{Address: canonicalAddress(from[0].Address), Name: clean(from[0].Name, 100)}
		if p.from.Address == "" && p.malformed == "" {
			p.malformed = "its From address can't be answered"
		}
	}
	return p
}

// people are the addresses of a header field that can be read.
func people(h mail.Header, key string) []Person {
	list, err := h.AddressList(key)
	if err != nil {
		return nil
	}
	var out []Person
	for _, a := range list {
		p := Person{Address: canonicalAddress(a.Address), Name: clean(a.Name, 100)}
		if p.Address != "" && len(out) < maxPeople {
			out = append(out, p)
		}
	}
	return out
}

// clean is somebody else's words on one line, at most n bytes.
func clean(s string, n int) string {
	return extension.Clip(strings.Join(strings.FieldsFunc(strings.ToValidUTF8(s, "\uFFFD"), func(r rune) bool {
		return r <= 0x20 || r == 0x7f || r >= 0x80 && r <= 0x9f || r == '\u2028' || r == '\u2029'
	}), " "), n)
}

// mentions are the addresses of people that own accepts, in order.
func mentions(own func(string) bool, lists ...[]Person) []string {
	var out []string
	for _, l := range lists {
		for _, p := range l {
			if own(p.Address) && !slices.Contains(out, p.Address) {
				out = append(out, p.Address)
			}
		}
	}
	return out
}

// deliveredFields are the fields a receiving server names the address it
// delivered a message for in, for one that isn't in To or Cc.
var deliveredFields = []string{"Delivered-To", "X-Original-To", "Envelope-To", "X-Delivered-To", "X-Envelope-To", "X-Rcpt-To"}

// writtenTo is the entry's address a message is for: named says that it is in
// To or Cc, and otherwise a server only delivered it there. It is "" for mail
// that isn't for the entry at all, which the entry leaves alone.
func (p parsed) writtenTo(own func(string) bool) (address string, named bool) {
	if in := mentions(own, p.to, p.cc); len(in) > 0 {
		return in[0], true
	}
	for _, k := range deliveredFields {
		for f := p.header.FieldsByKey(k); f.Next(); {
			if a := canonicalAddress(strings.Trim(strings.TrimSpace(f.Value()), "<>")); own(a) {
				return a, false
			}
		}
	}
	return "", false
}

// sentAt is when the sender says the message was written, zero when it can't
// be read.
func (p parsed) sentAt() time.Time {
	t, err := p.header.Date()
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

// walker reads a message's text and lists its attachments.
type walker struct {
	parts int
	files []File
	// want is the attachment to hand to take, "" for none.
	want string
	take func(File, io.Reader) error
	err  error
}

// walk is the text a reader shows for e, and whether it came from HTML, in
// place of nothing better.
func (w *walker) walk(e *message.Entity, depth int) (text string, fromHTML bool) {
	if w.parts++; w.parts > maxParts || depth > maxDepth || w.err != nil {
		return "", false
	}
	mediaType, params, err := e.Header.ContentType()
	if err != nil || mediaType == "" {
		mediaType = "text/plain"
	}
	mediaType = strings.ToLower(mediaType)
	if r := e.MultipartReader(); r != nil {
		return w.multipart(r, mediaType, depth)
	}
	disposition, dparams, _ := e.Header.ContentDisposition()
	name := dparams["filename"]
	if name == "" {
		name = params["name"]
	}
	if (mediaType == "text/plain" || mediaType == "text/html") && !strings.EqualFold(disposition, "attachment") && name == "" {
		b, _ := io.ReadAll(io.LimitReader(e.Body, maxPartText))
		text = strings.ReplaceAll(strings.ToValidUTF8(string(b), "\uFFFD"), "\r\n", "\n")
		if mediaType == "text/html" {
			return htmlText(text), true
		}
		return text, false
	}
	f := File{ID: strconv.Itoa(len(w.files) + 1), Name: fileName(name, mediaType), Type: mediaType}
	if w.want == f.ID {
		w.err = w.take(f, e.Body)
		if w.err == nil {
			w.err = errTaken
		}
		return "", false
	}
	f.Size, _ = io.Copy(io.Discard, e.Body)
	w.files = append(w.files, f)
	return "", false
}

// errTaken ends a walk that found the attachment it was for.
var errTaken = errors.New("taken")

func (w *walker) multipart(r message.MultipartReader, mediaType string, depth int) (string, bool) {
	var texts []string
	var best string
	bestHTML, allHTML := true, true
	for w.parts <= maxParts && w.err == nil {
		part, err := r.NextPart()
		if part == nil {
			_ = err // the end, or as much of a broken message as there is
			break
		}
		text, isHTML := w.walk(part, depth+1)
		if strings.TrimSpace(text) == "" {
			continue
		}
		// Of a part's alternatives the plain text is what the sender wrote;
		// the HTML is the same with its looks.
		if best == "" || bestHTML && !isHTML {
			best, bestHTML = text, isHTML
		}
		texts, allHTML = append(texts, strings.TrimSpace(text)), allHTML && isHTML
	}
	if mediaType == "multipart/alternative" {
		return best, bestHTML
	}
	return strings.Join(texts, "\n\n"), allHTML
}

// fileName is a name safe to show and to save an attachment under: the base
// name, on one line. One without a name is called after its type.
func fileName(name, mediaType string) string {
	if d, err := new(mime.WordDecoder).DecodeHeader(name); err == nil {
		name = d
	}
	name = path.Base(strings.ReplaceAll(clean(name, 255), "\\", "/"))
	if name != "." && name != "/" && name != ".." && name != "" {
		return name
	}
	if mediaType == "message/rfc822" {
		return "message.eml"
	}
	if ext, err := mime.ExtensionsByType(mediaType); err == nil && len(ext) > 0 {
		return "attachment" + ext[0]
	}
	return "attachment"
}

// errNoFile is a message without the attachment asked for.
var errNoFile = errors.New("no such attachment")

// openFile hands take an attachment of a raw message, decoded, or with
// fileText the whole of its text.
func openFile(raw []byte, id string, take func(File, io.Reader) error) error {
	if id == fileText {
		p := parse(raw)
		return take(File{ID: fileText, Name: "message.txt", Type: "text/plain", Size: int64(len(p.text))}, strings.NewReader(p.text))
	}
	e, _ := message.Read(bytes.NewReader(raw))
	if e == nil || id == "" {
		return errNoFile
	}
	w := &walker{want: id, take: take}
	w.walk(e, 0)
	switch {
	case errors.Is(w.err, errTaken):
		return nil
	case w.err != nil:
		return w.err
	}
	return errNoFile
}

// clip is text cut to n bytes at a character, and whether any was lost.
func clip(text string, n int) (string, bool) {
	if len(text) <= n {
		return text, false
	}
	for n > 0 && !utf8.RuneStart(text[n]) {
		n--
	}
	return text[:n], true
}

// replyPrefix is what mail clients put before the subject of an answer, in the
// languages most of them do: "Re:", "AW:", "SV:", "Antw:", "RE[2]:" and so on.
var replyPrefix = regexp.MustCompile(`(?i)^\s*(re|aw|sv|vs|antw|odp|ynt|res|rif|r|bls|rv)\s*(\[\d+\]|\(\d+\))?\s*[:：]\s*`)

// forwardPrefix is what they put before one that is passed on, which is a new
// message to whoever gets it.
var forwardPrefix = regexp.MustCompile(`(?i)^\s*(fwd?|wg|tr|vl|enc|i)\s*[:：]\s*`)

// baseSubject is a subject without the prefixes answers gather, for telling
// that two messages are of one thread, and whether it had an answer's.
func baseSubject(s string) (base string, reply bool) {
	for {
		if m := replyPrefix.FindString(s); m != "" {
			s, reply = s[len(m):], true
			continue
		}
		return strings.ToLower(strings.Join(strings.Fields(s), " ")), reply && !forwardPrefix.MatchString(s)
	}
}

// answerSubject is the subject of an answer to a message with subject s.
func answerSubject(s string) string {
	if s == "" {
		return "Re: (no subject)"
	}
	if replyPrefix.MatchString(s) {
		return s
	}
	return "Re: " + s
}
