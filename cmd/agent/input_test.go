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
