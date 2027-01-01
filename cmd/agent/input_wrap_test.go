package main

import (
	"runtime"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

// wrapTUI is a TUI with the input box as the real one is set up, at w columns.
func wrapTUI(t *testing.T, w int) *tuiModel {
	t.Helper()
	m := newTestTUI(t)
	m.input = newInput()
	model, _ := m.Update(tea.WindowSizeMsg{Width: w, Height: 30})
	return model.(*tuiModel)
}

func typeText(m *tuiModel, s string) {
	for _, r := range s {
		m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		m.View() // the box is sized as the frame is drawn, after the key
	}
}

// Typing into a second and third row keeps the first in sight. Reported: at
// the second row the first scrolled out of the box for good, ↑ did nothing,
// and only ← back into that row brought it back.
func TestTypingIntoANewRowKeepsTheFirstInSight(t *testing.T) {
	m := wrapTUI(t, 60)
	text := strings.Repeat("the quick brown fox jumps over a lazy dog ", 4)
	for i, r := range text {
		typeText(m, string(r))
		if head := "❯ " + text[:min(i+1, len("the quick"))]; !strings.Contains(ansi.Strip(m.View()), head) {
			t.Fatalf("after %d characters (%d rows) the input's first row is out of sight", i+1, m.inputLines)
		}
	}
	if m.inputLines < 3 {
		t.Fatalf("the text took %d rows — the test never wrapped", m.inputLines)
	}
}

// inputRows counts rows as the textarea wraps them: words move down whole,
// and a row filled to the last column gets one more for the cursor.
// LineInfo().Height is the textarea's own wrap of the cursor's line.
func TestInputRowsMatchTheTextarea(t *testing.T) {
	m := wrapTUI(t, 60)
	w := m.input.Width()
	var cases []string
	for n := w - 3; n <= 2*w+3; n++ {
		cases = append(cases, strings.Repeat("x", n))                              // one long word
		cases = append(cases, strings.Repeat("ab ", n/3)+strings.Repeat("y", n%3)) // short words
		cases = append(cases, strings.Repeat("word ", n/5))                        // ends in a space
	}
	cases = append(cases, strings.Repeat("中文", w/2), strings.Repeat("中文 ", w/3), "", " ",
		strings.Repeat("supercalifragilistic ", 7))
	for _, s := range cases {
		m.input.SetValue(s) // the cursor ends on the line, at its end
		if got, want := inputRows(s, w), m.input.LineInfo().Height; got != want {
			t.Errorf("%d columns, %q: counted %d rows, the textarea wraps it into %d", w, s, got, want)
		}
	}
	if got := inputRows("one\n"+strings.Repeat("x", w)+"\nthree", w); got != 4 {
		t.Errorf("three lines, the middle one filling the row: %d rows, want 4", got)
	}
}

// ↑ and ↓ walk the rows of one long wrapped line before they go back to the
// log and history. Reported: ↑ in a wrapped line did nothing.
func TestArrowsWalkTheRowsOfAWrappedLine(t *testing.T) {
	m := wrapTUI(t, 60)
	typeText(m, strings.Repeat("lorem ipsum dolor ", 7)) // three rows, the cursor on the last
	if rows := m.input.LineInfo().Height; rows < 3 {
		t.Fatalf("%d rows — the test needs three", rows)
	}
	if m.inputTakes("down") {
		t.Error("↓ on the last row should be the log's")
	}
	for i := 0; m.inputTakes("up"); i++ {
		if i > 5 {
			t.Fatal("↑ never reached the first row")
		}
		m.handleKey(tea.KeyMsg{Type: tea.KeyUp})
	}
	if r := m.input.LineInfo().RowOffset; r != 0 {
		t.Fatalf("↑ stopped on row %d, want the first", r)
	}
	if !m.inputTakes("down") {
		t.Error("↓ on the first of three rows should move in the input")
	}
}

// The word keys follow the system's text fields: option+←/→ on macOS,
// ctrl+←/→ on Windows and Linux, alt+b/f everywhere. Reported: ctrl+←/→ did
// nothing on Windows.
func TestWordKeysFollowTheSystem(t *testing.T) {
	for goos, want := range map[string][2]string{
		"darwin": {"alt+left alt+b", "alt+right alt+f"}, "windows": {"ctrl+left alt+b", "ctrl+right alt+f"},
		"linux": {"ctrl+left alt+b", "ctrl+right alt+f"}, "freebsd": {"ctrl+left alt+b", "ctrl+right alt+f"},
	} {
		back, fwd := wordKeys(goos)
		if got := [2]string{strings.Join(back, " "), strings.Join(fwd, " ")}; got != want {
			t.Errorf("%s: word keys %q, want %q", goos, got, want)
		}
	}
}

// On this system's keys, the input moves by word. Run on Windows or Linux:
// ctrl+←/→ (the macOS keys are checked through wordKeys above).
func TestCtrlArrowsJumpByWord(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("macOS moves by word with option+←/→")
	}
	col := func(m *tuiModel) int { li := m.input.LineInfo(); return li.StartColumn + li.ColumnOffset }
	m := wrapTUI(t, 60)
	m.input.SetValue("alpha beta gamma") // the cursor at the end
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlLeft})
	if c := col(m); c != len("alpha beta ") {
		t.Fatalf("ctrl+← from the end: column %d, want %d (the start of gamma)", c, len("alpha beta "))
	}
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlLeft})
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlRight})
	if c := col(m); c != len("alpha beta") {
		t.Errorf("ctrl+←, ctrl+← then ctrl+→: column %d, want %d (the end of beta)", c, len("alpha beta"))
	}
	// alt+b, the readline key, works here too.
	m.input.SetValue("alpha beta gamma")
	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'b'}, Alt: true})
	if c := col(m); c != len("alpha beta ") {
		t.Errorf("alt+b from the end: column %d, want %d", c, len("alpha beta "))
	}
	// alt+← is the macOS key, not this system's: it leaves the cursor alone.
	m.input.SetValue("alpha beta gamma")
	m.handleKey(tea.KeyMsg{Type: tea.KeyLeft, Alt: true})
	if c := col(m); c == len("alpha beta ") {
		t.Errorf("alt+← jumped a word on %s, where it is not the system's word key", runtime.GOOS)
	}
}
