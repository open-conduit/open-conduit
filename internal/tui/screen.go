package tui

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/open-conduit/open-conduit/internal/cli/runview"
)

// screen is content as a full-screen view. Content taller than the terminal
// loses lines from its top, so the keys, prompts and errors at the bottom
// always show; Bubble Tea alone would cut those instead.
func screen(content string, height int) tea.View {
	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	if height > 0 && len(lines) > height {
		lines = lines[len(lines)-height:]
	}
	v := tea.NewView(strings.Join(lines, "\n"))
	v.AltScreen = true
	return v
}

// keyName is a key as the views match it: what it types, or else its name.
// The name leaves shift out, because only some terminals report it: on the
// others shift+enter is already enter.
func keyName(k tea.KeyPressMsg) string {
	if k.Text != "" {
		return k.Text
	}
	k.Mod &^= tea.ModShift
	return k.Keystroke()
}

var lineBreaks = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ")

// pasted is pasted text as a one-line prompt takes it.
func pasted(p tea.PasteMsg) string { return runview.Printable(lineBreaks.Replace(p.Content)) }
