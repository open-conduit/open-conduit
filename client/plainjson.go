package client

import "strings"

// htmlEscapes undoes the escapes that are only for HTML. A pair of
// backslashes matches first and stays, so `\\u003c`, which is a backslash and
// then the text u003c, is never read as an escaped <.
var htmlEscapes = strings.NewReplacer(`\\`, `\\`, `\u003c`, "<", `\u003C`, "<", `\u003e`, ">", `\u003E`, ">", `\u0026`, "&")

// PlainJSON is b, a JSON text, with <, > and & written as themselves rather
// than as \u003c, \u003e and \u0026. encoding/json writes them so for a page
// of HTML, as the host does in its answers, and a Payload's Data keeps what
// it was sent; an agent or a person reads code and Markdown more easily
// without, and in a sixth of the space. Show either of them a ToolResult
// through it.
//
// It is the same JSON value: nothing is decoded, so numbers keep their
// digits, objects their order and every other escape its form.
func PlainJSON(b []byte) []byte {
	return []byte(htmlEscapes.Replace(string(b)))
}
