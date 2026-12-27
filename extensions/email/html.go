package email

import (
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// unseen are the elements whose text a mail client doesn't show.
var unseen = map[atom.Atom]bool{atom.Script: true, atom.Style: true, atom.Head: true, atom.Title: true, atom.Template: true, atom.Noscript: true}

// blocks are the elements that begin and end on lines of their own.
var blocks = map[atom.Atom]bool{atom.P: true, atom.Div: true, atom.Table: true, atom.Tr: true, atom.Ul: true, atom.Ol: true, atom.Li: true,
	atom.H1: true, atom.H2: true, atom.H3: true, atom.H4: true, atom.H5: true, atom.H6: true, atom.Pre: true, atom.Blockquote: true,
	atom.Section: true, atom.Article: true, atom.Header: true, atom.Footer: true, atom.Hr: true}

// htmlText is the text of an HTML message, for one that came with no plain
// text: its words, with lines where a client breaks them, links beside what
// they say, and earlier messages marked as quoted.
func htmlText(src string) string {
	var out []string
	var line strings.Builder
	hidden, quote, pre := 0, 0, 0
	var link string
	var said strings.Builder // of the link being read
	flush := func(blank bool) {
		text := line.String()
		if pre == 0 {
			text = strings.Join(strings.Fields(text), " ")
		}
		line.Reset()
		if text == "" && !blank {
			return
		}
		if text == "" && (len(out) == 0 || strings.Trim(out[len(out)-1], "> ") == "") {
			return
		}
		out = append(out, strings.TrimRight(strings.Repeat("> ", quote)+text, " "))
	}
	z := html.NewTokenizer(strings.NewReader(src))
	for {
		kind := z.Next()
		if kind == html.ErrorToken {
			break
		}
		t := z.Token()
		switch kind {
		case html.TextToken:
			if hidden > 0 {
				continue
			}
			if pre > 0 {
				lines := strings.Split(t.Data, "\n")
				for i, l := range lines {
					line.WriteString(l)
					if i < len(lines)-1 {
						flush(true)
					}
				}
				continue
			}
			line.WriteString(t.Data)
			said.WriteString(t.Data)
		case html.StartTagToken, html.SelfClosingTagToken:
			switch {
			case unseen[t.DataAtom]:
				if kind == html.StartTagToken {
					hidden++
				}
			case t.DataAtom == atom.Br:
				flush(true)
			case t.DataAtom == atom.A:
				link = ""
				said.Reset()
				for _, a := range t.Attr {
					if a.Key == "href" && (strings.HasPrefix(a.Val, "https://") || strings.HasPrefix(a.Val, "http://")) {
						link = a.Val
					}
				}
			case t.DataAtom == atom.Td || t.DataAtom == atom.Th:
				line.WriteString(" ")
			case blocks[t.DataAtom]:
				flush(false)
				if t.DataAtom == atom.Blockquote {
					quote++
				}
				if t.DataAtom == atom.Pre {
					pre++
				}
				if t.DataAtom == atom.Li {
					line.WriteString("- ")
				}
			}
		case html.EndTagToken:
			switch {
			case unseen[t.DataAtom]:
				hidden = max(0, hidden-1)
			case t.DataAtom == atom.A:
				if words := strings.Join(strings.Fields(said.String()), " "); link != "" && words != "" && !strings.Contains(link, words) {
					line.WriteString(" (" + link + ")")
				}
				link = ""
			case blocks[t.DataAtom]:
				flush(t.DataAtom == atom.P)
				if t.DataAtom == atom.P {
					flush(true)
				}
				if t.DataAtom == atom.Blockquote {
					quote = max(0, quote-1)
				}
				if t.DataAtom == atom.Pre {
					pre = max(0, pre-1)
				}
			}
		}
	}
	flush(false)
	return strings.TrimSpace(strings.Join(out, "\n"))
}
