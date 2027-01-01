package main

import (
	"fmt"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

// A shell call that was not allowed shows its command once, then one status
// line in place of its result, like an exit code: "denied", or
// "auto-denied · no answer in …". The tool's "was not run: <command> …"
// result, which goes to the model, is not printed. Reported: a prompt that
// ran out showed the command a second time, in full.
func TestADeniedCallShowsAStatusNotItsCommandAgain(t *testing.T) {
	const cmd = "Get-Content cfg.json -Raw | ConvertFrom-Json | ConvertTo-Json -Depth 6"
	for _, tc := range []struct {
		name   string
		answer func(m *tuiModel)
		status string
		result string
	}{
		{"ran out", func(m *tuiModel) { m.expireApproval() }, "auto-denied · no answer in " + approvalWait(),
			"run " + cmd + " was not run: nobody answered the approval prompt in time"},
		{"said no", func(m *tuiModel) {
			m.handleKey(tea.KeyMsg{Type: tea.KeyUp})
			m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
		}, "denied", "command denied by user: " + cmd},
	} {
		m := newTestTUI(t)
		m.state = stRunning
		params := map[string]any{"command": cmd}
		m.Update(eventMsg{kind: "tool_call", fields: map[string]any{"tool": "run", "action": "shell", "params": params, "call_seq": 7}})
		m.Update(approvalMsg{kind: "run", detail: cmd, reply: make(chan bool, 1), expire: make(chan struct{})})
		tc.answer(m)
		m.Update(eventMsg{kind: "observation", fields: map[string]any{"tool": "run", "action": "shell", "is_error": true, "content": tc.result, "call_seq": 7}})

		log := ansi.Strip(strings.Join(m.history, "\n"))
		if n := countIn(m.history, "ConvertFrom-Json"); n != 1 {
			t.Errorf("%s: the command is in the log %d times, want once:\n%s", tc.name, n, log)
		}
		if !strings.HasSuffix(log, "✖ "+tc.status) {
			t.Errorf("%s: want the log to end with %q:\n%s", tc.name, "✖ "+tc.status, log)
		}
		if strings.Contains(log, "was not run") || strings.Contains(log, "denied by user") {
			t.Errorf("%s: the tool's result text was printed:\n%s", tc.name, log)
		}
	}
}

// A sub-agent asking for a command the foreground is already running had its
// denial taken for the foreground call. When that call's result comes in and
// it ran, the result shows, not "denied".
func TestARunResultUnderADeniedRowShows(t *testing.T) {
	m := newTestTUI(t)
	m.state = stRunning
	m.Update(eventMsg{kind: "tool_call", fields: map[string]any{"call_seq": int64(5), "tool": "run", "action": "shell", "params": map[string]any{"command": "make test"}}})
	m.Update(approvalMsg{kind: "run", detail: "make test", reply: make(chan bool, 1)}) // the sub-agent's
	m.handleKey(tea.KeyMsg{Type: tea.KeyUp})
	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	m.Update(eventMsg{kind: "observation", fields: map[string]any{"call_seq": int64(5), "tool": "run", "action": "shell", "is_error": false, "content": "exit 0\nall tests passed"}})
	if countIn(m.history, "all tests passed") == 0 {
		t.Errorf("the foreground call's result was hidden under a denial:\n%s", strings.Join(m.history, "\n"))
	}

	// And when the foreground command failed: an error, but not a refusal.
	m.Update(eventMsg{kind: "tool_call", fields: map[string]any{"call_seq": int64(6), "tool": "run", "action": "shell", "params": map[string]any{"command": "make lint"}}})
	m.Update(approvalMsg{kind: "run", detail: "make lint", reply: make(chan bool, 1)})
	m.handleKey(tea.KeyMsg{Type: tea.KeyUp})
	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	m.Update(eventMsg{kind: "observation", fields: map[string]any{"call_seq": int64(6), "tool": "run", "action": "shell", "is_error": true, "content": "exit 2\nlint found 3 problems"}})
	if countIn(m.history, "lint found 3 problems") == 0 {
		t.Errorf("the foreground call's failure was hidden under a denial:\n%s", strings.Join(m.history, "\n"))
	}
}

// On a tall terminal a command can fit the panel and still be longer than a
// run call's log entry, which stops at maxRunCallLines: it goes to the log
// whole on arrival, or once answered its tail is readable nowhere.
func TestALongCommandOnATallScreenIsWholeInTheLog(t *testing.T) {
	m := newTestTUI(t)
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 90})
	m.state = stRunning
	var lines []string
	for i := 1; i <= maxRunCallLines+5; i++ {
		lines = append(lines, fmt.Sprintf("echo row-%02d", i))
	}
	m.Update(approvalMsg{kind: "run", detail: strings.Join(lines, "\n"), reply: make(chan bool, 1)})
	m.handleKey(tea.KeyMsg{Type: tea.KeyUp})
	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	if last := fmt.Sprintf("row-%02d", maxRunCallLines+5); countIn(m.history, last) == 0 {
		t.Errorf("the last line %q of a denied long command is not in the log", last)
	}
}
