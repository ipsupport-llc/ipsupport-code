package main

import (
	"context"
	"slices"
	"testing"

	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"
)

func runningTUI(t *testing.T) (*tuiModel, *bool) {
	t.Helper()
	cancelled := false
	m := &tuiModel{app: wiredApp(t), state: stRunning, width: 80, input: textarea.New(), ctx: context.Background()}
	m.bridge = newBridge()
	m.input.Focus()
	m.cancel = func() { cancelled = true }
	return m, &cancelled
}

// Messages typed one after another while a task ran go as one task; a
// command between them still runs on its own.
func TestQueuedMessagesGoAsOneTask(t *testing.T) {
	m := &tuiModel{app: wiredApp(t), state: stIdle, width: 80, input: textarea.New(), ctx: context.Background(), bridge: newBridge()}
	m.queued = []string{"first", "second", "/help", "third"}
	m.drainQueue()
	if want := []string{"/help", "third"}; !slices.Equal(m.queued, want) {
		t.Fatalf("queue after the first task = %q, want %q — the first two should have gone as one", m.queued, want)
	}
	if m.state != stRunning {
		t.Fatalf("state = %v, want a running task", m.state)
	}
}

// ctrl+x ctrl+s stops the task and puts what was typed — queued and in the
// input — first in line, as one message; queued commands keep their place.
func TestCtrlXCtrlSSendsNow(t *testing.T) {
	m, cancelled := runningTUI(t)
	m.queued = []string{"one", "/status", "two"}
	m.input.SetValue("three")
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlX})
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlS})
	if !*cancelled || !m.taskCancelled {
		t.Fatal("the running task wasn't cancelled")
	}
	if want := []string{"one\n\ntwo\n\nthree", "/status"}; !slices.Equal(m.queued, want) {
		t.Fatalf("queue = %q, want %q", m.queued, want)
	}
	if m.input.Value() != "" {
		t.Fatalf("input not cleared: %q", m.input.Value())
	}
}

// ctrl+x ctrl+x sends what was typed into the running task instead.
func TestCtrlXCtrlXSteers(t *testing.T) {
	m, cancelled := runningTUI(t)
	m.queued = []string{"one", "/status"}
	m.input.SetValue("two")
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlX})
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlX})
	if *cancelled {
		t.Fatal("steering cancelled the task")
	}
	if want := []string{"one\n\ntwo"}; !slices.Equal(m.steer, want) {
		t.Fatalf("steer = %q, want %q", m.steer, want)
	}
	if want := []string{"/status"}; !slices.Equal(m.queued, want) {
		t.Fatalf("queue = %q, want %q", m.queued, want)
	}
}

// Any other key after ctrl+x is an ordinary key.
func TestCtrlXThenOtherKeyTypes(t *testing.T) {
	m, cancelled := runningTUI(t)
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlX})
	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("a")})
	if m.input.Value() != "a" || *cancelled || m.chordX {
		t.Fatalf("input = %q, cancelled = %v, chord still armed = %v", m.input.Value(), *cancelled, m.chordX)
	}
}

func idleTUI(t *testing.T) *tuiModel {
	t.Helper()
	m := &tuiModel{app: wiredApp(t), state: stIdle, width: 80, input: textarea.New(), ctx: context.Background(), bridge: newBridge()}
	m.input.Focus()
	return m
}

// Home and End move in the input; with nothing typed they still scroll the log.
func TestHomeEndMoveInTheInput(t *testing.T) {
	for _, running := range []bool{false, true} {
		m := idleTUI(t)
		if running {
			m.state = stRunning
			m.cancel = func() {}
		}
		m.input.SetValue("hello world")
		m.handleKey(tea.KeyMsg{Type: tea.KeyHome})
		m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(">")})
		if got := m.input.Value(); got != ">hello world" {
			t.Errorf("running=%v: after Home and a key, input = %q", running, got)
		}
		m.handleKey(tea.KeyMsg{Type: tea.KeyEnd})
		m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("<")})
		if got := m.input.Value(); got != ">hello world<" {
			t.Errorf("running=%v: after End and a key, input = %q", running, got)
		}
	}
	m := idleTUI(t)
	if m.inputTakes("home") || m.inputTakes("end") {
		t.Error("Home/End with an empty input should scroll the log")
	}
}

// ↑ and ↓ move between the lines of a multi-line input; past its first or
// last line they do what they did before.
func TestArrowsMoveBetweenInputLines(t *testing.T) {
	m := idleTUI(t)
	m.input.SetValue("one\ntwo\nthree") // the cursor ends on the last line
	if m.inputTakes("down") {
		t.Error("↓ on the last line should be the log's")
	}
	if !m.inputTakes("up") {
		t.Fatal("↑ on the last line of three should move in the input")
	}
	m.handleKey(tea.KeyMsg{Type: tea.KeyUp})
	m.handleKey(tea.KeyMsg{Type: tea.KeyUp})
	if m.input.Line() != 0 {
		t.Fatalf("after ↑↑ the cursor is on line %d, want 0", m.input.Line())
	}
	if m.inputTakes("up") {
		t.Error("↑ on the first line should recall history again")
	}
	m.input.SetValue("one line")
	if m.inputTakes("up") || m.inputTakes("down") {
		t.Error("a one-line input should leave ↑/↓ to history and the log")
	}
}

// A backslash at the end and Enter make a new line instead of sending.
func TestBackslashEnterIsANewline(t *testing.T) {
	m := idleTUI(t)
	m.input.SetValue(`first line\`)
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	if got := m.input.Value(); got != "first line\n" {
		t.Fatalf("input = %q, want the backslash turned into a newline", got)
	}
	if m.state != stIdle {
		t.Fatalf("Enter after a backslash sent the message (state %v)", m.state)
	}
}
