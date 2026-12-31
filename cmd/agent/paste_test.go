package main

import (
	"testing"
	"time"

	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"
)

// Tests drive keys microseconds apart, which to pasteBurst looks like a
// paste: every Enter would become a newline. Off for the package's tests
// (an init, not TestMain: main_windows_test.go has that); the paste test
// below turns it back on.
func init() { pasteGap = 0 }

// Reported: on Windows Terminal a multi-line paste was sent at its first line
// break (no bracketed paste there: it arrives as keystrokes, line breaks as
// Enter), and the model acted on half a message. An Enter right behind the
// previous key is part of the paste — a newline; one typed after a pause
// still sends.
func TestPastedLineBreaksAreNewlinesNotSend(t *testing.T) {
	defer func(d time.Duration) { pasteGap = d }(pasteGap)
	pasteGap = time.Hour // every key counts as "right behind" the previous one

	m := &tuiModel{app: &app{}, bridge: newBridge(), state: stIdle, input: textarea.New()}
	m.input.Focus()
	for _, r := range "line one" {
		m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	for _, r := range "line two" {
		m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	if got := m.input.Value(); got != "line one\nline two" {
		t.Fatalf("input = %q, want the paste kept whole on two lines", got)
	}
	if m.state != stIdle {
		t.Fatalf("state = %v: the paste's line break sent it", m.state)
	}

	// After a pause, Enter is Enter again.
	pasteGap = 0
	if !m.pasteBurst(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}}) && m.pasteBurst(tea.KeyMsg{Type: tea.KeyEnter}) {
		t.Error("an Enter after a pause was taken for a pasted line break")
	}
	// Not inside the approval prompt or panels: their Enter keeps its meaning.
	pasteGap = time.Hour
	m.state = stApprove
	m.lastKeyAt = time.Now()
	if m.pasteBurst(tea.KeyMsg{Type: tea.KeyEnter}) {
		t.Error("Enter on the focused approval prompt was turned into a newline")
	}
}
