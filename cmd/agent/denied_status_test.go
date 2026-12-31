package main

import (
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
