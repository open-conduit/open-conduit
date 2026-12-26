package tui

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/creack/pty"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/internal/cli"
)

// The view draws on a terminal that answers no query, in that terminal's own
// colours: red is its palette's red, light or dark, so nothing has to ask
// which it is.
func TestRunDrawsInTheTerminalsOwnColours(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("NO_COLOR", "")
	host, tty, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	defer tty.Close()
	if err := pty.Setsize(tty, &pty.Winsize{Cols: 120, Rows: 30}); err != nil {
		t.Fatal(err)
	}
	drawn := make(chan string, 64)
	go func() {
		defer close(drawn)
		b := make([]byte, 4096)
		for {
			n, err := host.Read(b)
			if n > 0 {
				drawn <- string(b[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	ended := make(chan error, 1)
	go func() { ended <- Run(&fakeSource{fail: errors.New("management unavailable")}, tty, tty) }()

	deadline := time.After(30 * time.Second)
	var out strings.Builder
	quit := false
	for {
		select {
		case s := <-drawn:
			out.WriteString(s)
			if !quit && strings.Contains(out.String(), "error: management unavailable") {
				quit = true
				if _, err := io.WriteString(host, "q"); err != nil {
					t.Fatal(err)
				}
			}
		case err := <-ended:
			if err != nil {
				t.Fatal(err)
			}
			if got := out.String(); !strings.Contains(got, "\x1b[31merror: ") || strings.Contains(got, "\x1b]11;?") {
				t.Fatalf("drew %q", got)
			}
			return
		case <-deadline:
			t.Fatalf("not drawn and quit in time: %q", out.String())
		}
	}
}

// A view taller than the terminal keeps its bottom, where the keys and any
// prompt are.
func TestTallViewKeepsItsPrompt(t *testing.T) {
	src := &fakeSource{}
	for i := range 40 {
		src.runs = append(src.runs, run(fmt.Sprintf("r%d", i), "completed", "job", uint32(i+1), fmt.Sprint(i)))
	}
	var m tea.Model = New(src, time.Hour)
	m, _ = m.Update(tea.WindowSizeMsg{Width: 200, Height: 12})
	m = exec(t, m, m.(Model).fetch())
	m, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = drain(t, m, cmd)
	model := m.(Model)
	model.confirm = &pending{prompt: "cancel execution r1?"}
	view := model.View()
	lines := strings.Split(view.Content, "\n")
	if !view.AltScreen || len(lines) != 12 || !strings.Contains(lines[11], "cancel execution r1? y/n") || !strings.Contains(lines[10], "esc back") {
		t.Fatalf("%d lines:\n%s", len(lines), view.Content)
	}
}

func TestKeyName(t *testing.T) {
	for want, k := range map[string]tea.KeyPressMsg{
		"R":         {Code: 'r', ShiftedCode: 'R', Text: "R", Mod: tea.ModShift},
		" ":         {Code: tea.KeySpace, Text: " "},
		"enter":     {Code: tea.KeyEnter, Mod: tea.ModShift},
		"backspace": {Code: tea.KeyBackspace, Mod: tea.ModShift},
		"ctrl+c":    {Code: 'c', Mod: tea.ModCtrl},
		"pgdown":    {Code: tea.KeyPgDown},
	} {
		if got := keyName(k); got != want {
			t.Errorf("%+v is %q, want %q", tea.Key(k), got, want)
		}
	}
	if got := keyName(tea.KeyPressMsg{Code: tea.KeyKpEnter}); got != "enter" {
		t.Errorf("the keypad's enter is %q", got)
	}
}

func TestPromptsTakeSpacesAndPastes(t *testing.T) {
	ctl := &controlSource{fakeSource: fakeSource{runs: []client.Run{run("r1", "running", "job", 1, "1")}}, work: client.Work{ID: "w-job", State: "running"}}
	var m tea.Model = New(ctl, time.Hour)
	m = exec(t, m, m.(Model).fetch())
	m, cmd := press(m, "H")
	m = settle(t, m, cmd)
	m, _ = press(m, "a b ")
	m, _ = m.Update(tea.PasteMsg{Content: "c\r\nd"})
	if v := m.View().Content; !strings.Contains(v, "reason (optional): a b c d▏") {
		t.Fatalf("hold prompt:\n%s", v)
	}

	doc, err := cli.ParseConfigDoc([]byte(editDoc))
	if err != nil {
		t.Fatal(err)
	}
	m = NewEditor(cli.EditRequest{Path: "c.json", Doc: doc})
	m = moveTo(t, m, "/version")
	m = editKeys(m, "enter", "backspace", "[", " ")
	m, _ = m.Update(tea.PasteMsg{Content: "1,\n2]"})
	if got := m.(EditModel).input; got != "[ 1, 2]" {
		t.Fatalf("editor value %q", got)
	}
}
