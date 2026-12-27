package sdk

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode"
)

// EraseLine takes the words out of a log line that names one of ids: a Work
// that is being erased, its attempts and its Events. A line of JSON keeps its
// IDs, codes, times and amounts; one that isn't JSON goes whole, and EraseLine
// then returns nil. Any other line comes back as it was.
func EraseLine(line []byte, ids []string) []byte {
	named := false
	for _, id := range ids {
		if named = id != "" && bytes.Contains(line, []byte(id)); named {
			break
		}
	}
	if !named {
		return line
	}
	body := bytes.TrimRight(line, "\r\n")
	if !json.Valid(body) || !bytes.HasPrefix(bytes.TrimSpace(body), []byte("{")) {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	var out bytes.Buffer
	if eraseValue(d, "", &out) != nil {
		return nil
	}
	return append(out.Bytes(), line[len(body):]...)
}

// spokenAttributes are the fields whose text is what someone said, whatever it
// looks like.
var spokenAttributes = map[string]bool{
	"outcome.summary": true, "route.error": true, "summary": true, "title": true, "text": true,
	"body": true, "requester": true, "question": true, "answer": true, "error": true,
}

// actorAttributes name who caused something. An operator's name stays.
var actorAttributes = map[string]bool{"event.actor": true, "event.via": true, "actor": true, "via": true}

// spoken says whether a field's text may be someone's words: prose, a link, or
// a person outside.
func spoken(key, value string) bool {
	switch {
	case spokenAttributes[key]:
		return true
	case actorAttributes[key]:
		return !strings.HasPrefix(value, "operator:")
	}
	return strings.ContainsFunc(value, unicode.IsSpace) || strings.Contains(value, "://")
}

// eraseValue copies the next JSON value of d to out in its own order, with an
// empty string for text that is spoken.
func eraseValue(d *json.Decoder, key string, out *bytes.Buffer) error {
	tok, err := d.Token()
	if err != nil {
		return err
	}
	open, compound := tok.(json.Delim)
	if !compound {
		if s, ok := tok.(string); ok && spoken(key, s) {
			tok = ""
		}
		b, err := json.Marshal(tok)
		out.Write(b)
		return err
	}
	out.WriteRune(rune(open))
	for i := 0; d.More(); i++ {
		if i > 0 {
			out.WriteByte(',')
		}
		if open == '{' {
			name, err := d.Token()
			if err != nil {
				return err
			}
			key, _ = name.(string)
			b, err := json.Marshal(key)
			if err != nil {
				return err
			}
			out.Write(b)
			out.WriteByte(':')
		}
		if err = eraseValue(d, key, out); err != nil {
			return err
		}
	}
	end, err := d.Token()
	if err != nil {
		return err
	}
	out.WriteRune(rune(end.(json.Delim)))
	return nil
}
