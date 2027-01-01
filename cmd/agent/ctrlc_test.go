package main

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

func quits(cmd tea.Cmd) bool {
	if cmd == nil {
		return false
	}
	_, ok := cmd().(tea.QuitMsg)
	return ok
}

// ctrl+c quits on an empty input; with text typed it keeps the text and says
// ctrl+u clears it. ctrl+c quit with a half-written message still in the box.
func TestCtrlCQuitsOnlyOnAnEmptyInput(t *testing.T) {
	for _, state := range []uiState{stIdle, stRunning} {
		m := wrapTUI(t, 80)
		m.state = state
		typeText(m, "half a thought")
		before := len(m.history)
		for range 3 { // pressed again, still one hint
			if _, cmd := m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlC}); quits(cmd) {
				t.Fatalf("state %d: ctrl+c with text typed quit", state)
			}
		}
		if v := m.input.Value(); v != "half a thought" {
			t.Errorf("state %d: the input is %q after ctrl+c, want the text kept", state, v)
		}
		if added := m.history[before:]; len(added) != 1 || !strings.Contains(ansi.Strip(added[0]), "ctrl+u clears") {
			t.Errorf("state %d: three ctrl+c wrote %q, want one hint naming ctrl+u", state, added)
		}
		m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlU})
		if _, cmd := m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlC}); !quits(cmd) {
			t.Errorf("state %d: ctrl+c after ctrl+u emptied the input did not quit", state)
		}
	}
	m := wrapTUI(t, 80)
	if _, cmd := m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlC}); !quits(cmd) {
		t.Error("ctrl+c on an empty input did not quit")
	}
}

// Where the input does not have the keys — a focused approval, a panel —
// ctrl+c quits as before, whatever sits in the input.
func TestCtrlCQuitsWhereTheInputIsNotFocused(t *testing.T) {
	for _, state := range []uiState{stApprove, stConfig, stPick, stHistSearch} {
		m := wrapTUI(t, 80)
		m.input.SetValue("kept for later")
		m.state = state
		if _, cmd := m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlC}); !quits(cmd) {
			t.Errorf("state %d: ctrl+c did not quit", state)
		}
	}
}
