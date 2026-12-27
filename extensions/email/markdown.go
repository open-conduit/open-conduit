package email

import (
	"bytes"
	"html"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	east "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/renderer"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// Agents write Markdown, and people read email. render makes both parts of a
// message from it: HTML, and plain text that reads as if it had been written
// so.

var markdown = goldmark.New(goldmark.WithExtensions(extension.GFM),
	goldmark.WithRendererOptions(renderer.WithNodeRenderers(util.Prioritized(shownHTML{}, 100))))

// shownHTML shows HTML in an agent's Markdown as it was written, where the
// default leaves it out: `Vec<u8>` in a sentence is text, and nothing an agent
// writes should become a page's markup.
type shownHTML struct{}

func (shownHTML) RegisterFuncs(r renderer.NodeRendererFuncRegisterer) {
	r.Register(ast.KindRawHTML, func(w util.BufWriter, source []byte, n ast.Node, entering bool) (ast.WalkStatus, error) {
		if entering {
			_, _ = w.WriteString(html.EscapeString(rawHTML(n, source)))
		}
		return ast.WalkSkipChildren, nil
	})
	r.Register(ast.KindHTMLBlock, func(w util.BufWriter, source []byte, n ast.Node, entering bool) (ast.WalkStatus, error) {
		if entering {
			_, _ = w.WriteString("<p>" + strings.ReplaceAll(html.EscapeString(strings.TrimSpace(rawHTML(n, source))), "\n", "<br>\n") + "</p>\n")
		}
		return ast.WalkSkipChildren, nil
	})
}

// rawHTML is the source of a node of HTML.
func rawHTML(n ast.Node, source []byte) string {
	switch n := n.(type) {
	case *ast.RawHTML:
		var b strings.Builder
		for i := range n.Segments.Len() {
			s := n.Segments.At(i)
			b.Write(s.Value(source))
		}
		return b.String()
	case *ast.HTMLBlock:
		out := lines(n, source)
		if n.HasClosure() {
			out += string(n.ClosureLine.Value(source))
		}
		return out
	}
	return ""
}

// lines are the source lines of a block.
func lines(n ast.Node, source []byte) string {
	var b strings.Builder
	for i := range n.Lines().Len() {
		s := n.Lines().At(i)
		b.Write(s.Value(source))
	}
	return b.String()
}

// Mail clients style nothing by themselves, and most drop style sheets, so
// what needs a look carries its own. The text of a message is escaped, so
// these tags are only ever the renderer's.
var looks = strings.NewReplacer(
	"<table>", `<table border="1" cellpadding="6" cellspacing="0" style="border-collapse:collapse">`,
	"<pre>", `<pre style="background:#f5f5f5;padding:8px;white-space:pre-wrap">`)

// render is Markdown as plain text and as an HTML fragment.
func render(source string) (plain, rich string) {
	src := []byte(strings.TrimSpace(lineBreaks.Replace(source)))
	doc := markdown.Parser().Parse(text.NewReader(src))
	var b bytes.Buffer
	if err := markdown.Renderer().Render(&b, src, doc); err != nil {
		// Never seen of a document it parsed; the words matter most.
		return string(src), "<p>" + strings.ReplaceAll(html.EscapeString(string(src)), "\n", "<br>\n") + "</p>"
	}
	p := plainText{src: src}
	return p.blocks(doc, "\n\n"), strings.TrimSpace(looks.Replace(b.String()))
}

// plainText writes a parsed document as plain text.
type plainText struct{ src []byte }

// blocks are n's child blocks as text, with sep between them.
func (p plainText) blocks(n ast.Node, sep string) string {
	var out []string
	for c := n.FirstChild(); c != nil; c = c.NextSibling() {
		if s := p.block(c); s != "" {
			out = append(out, s)
		}
	}
	return strings.Join(out, sep)
}

func (p plainText) block(n ast.Node) string {
	switch n := n.(type) {
	case *ast.ThematicBreak:
		return "----"
	case *ast.CodeBlock, *ast.FencedCodeBlock:
		return indent(strings.TrimRight(lines(n, p.src), "\n"), "    ", "    ")
	case *ast.HTMLBlock:
		return strings.TrimSpace(rawHTML(n, p.src))
	case *ast.Blockquote:
		return indent(p.blocks(n, "\n\n"), "> ", "> ")
	case *ast.List:
		sep, mark, number := "\n", "- ", n.Start
		if !n.IsTight {
			sep = "\n\n"
		}
		var items []string
		for c := n.FirstChild(); c != nil; c = c.NextSibling() {
			if n.IsOrdered() {
				mark = strconv.Itoa(number) + ". "
				number++
			}
			items = append(items, indent(p.blocks(c, sep), mark, strings.Repeat(" ", len(mark))))
		}
		return strings.Join(items, sep)
	case *east.Table:
		return p.table(n)
	}
	return strings.TrimSpace(p.inline(n))
}

// indent puts first before the first line of s, and rest before the others.
func indent(s, first, rest string) string {
	ls := strings.Split(s, "\n")
	for i, l := range ls {
		prefix := rest
		if i == 0 {
			prefix = first
		}
		ls[i] = strings.TrimRight(prefix+l, " ")
	}
	return strings.Join(ls, "\n")
}

// inline is the text of what is inside a paragraph or a heading.
func (p plainText) inline(n ast.Node) string {
	var b strings.Builder
	for c := n.FirstChild(); c != nil; c = c.NextSibling() {
		switch c := c.(type) {
		case *ast.Text:
			value := c.Segment.Value(p.src)
			if !c.IsRaw() {
				value = util.UnescapePunctuations(util.ResolveEntityNames(util.ResolveNumericReferences(value)))
			}
			b.Write(value)
			if c.HardLineBreak() {
				b.WriteByte('\n')
			} else if c.SoftLineBreak() {
				b.WriteByte(' ')
			}
		case *ast.String:
			b.Write(c.Value)
		case *ast.AutoLink:
			b.Write(c.Label(p.src))
		case *ast.RawHTML:
			b.WriteString(rawHTML(c, p.src))
		case *ast.Link:
			b.WriteString(linked(p.inline(c), string(c.Destination)))
		case *ast.Image:
			b.WriteString(linked(p.inline(c), string(c.Destination)))
		case *east.TaskCheckBox:
			if c.IsChecked {
				b.WriteString("[x] ")
			} else {
				b.WriteString("[ ] ")
			}
		default:
			b.WriteString(p.inline(c))
		}
	}
	return b.String()
}

// linked is a link as text: what it says, and where it goes when that isn't
// what it says.
func linked(words, to string) string {
	if to == "" || words == to || "mailto:"+words == to {
		return words
	}
	if words == "" {
		return to
	}
	return words + " (" + to + ")"
}

// maxTableWidth is the widest a table is laid out in columns, about what a
// reading pane shows. A wider one is written row by row.
const maxTableWidth = 76

func (p plainText) table(t *east.Table) string {
	var rows [][]string
	var widths []int
	for r := t.FirstChild(); r != nil; r = r.NextSibling() {
		var row []string
		for c := r.FirstChild(); c != nil; c = c.NextSibling() {
			cell := strings.Join(strings.Fields(p.inline(c)), " ")
			if len(row) >= len(widths) {
				widths = append(widths, 0)
			}
			widths[len(row)] = max(widths[len(row)], utf8.RuneCountInString(cell))
			row = append(row, cell)
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		return ""
	}
	total := 0
	for _, w := range widths {
		total += w + 2
	}
	var out []string
	if total > maxTableWidth && len(rows) > 1 {
		for _, row := range rows[1:] {
			var fields []string
			for i, cell := range row {
				if head := rows[0]; i < len(head) && head[i] != "" {
					cell = head[i] + ": " + cell
				}
				fields = append(fields, cell)
			}
			out = append(out, indent(strings.Join(fields, "\n"), "- ", "  "))
		}
		return strings.Join(out, "\n")
	}
	for i, row := range rows {
		var line strings.Builder
		for j, cell := range row {
			line.WriteString(cell + strings.Repeat(" ", widths[j]-utf8.RuneCountInString(cell)+2))
		}
		out = append(out, strings.TrimRight(line.String(), " "))
		if i == 0 {
			var rule []string
			for _, w := range widths {
				rule = append(rule, strings.Repeat("-", max(w, 1)))
			}
			out = append(out, strings.Join(rule, "  "))
		}
	}
	return strings.Join(out, "\n")
}
