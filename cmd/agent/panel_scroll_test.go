package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// The log's last rows stay in sight when the approval panel opens under it,
// however tall the panel and however much is typed in the input: the panel
// takes what the rest of the footer leaves, less a few rows of log, and the
// frame never outgrows the screen. Reported: a tall panel covered the end of
// the previous command's output, which could only be seen by scrolling.
func TestATallApprovalPanelScrollsTheLogUp(t *testing.T) {
	for _, tc := range []struct {
		cmdLines, typed int
		lastLog         string // the log's last row once the panel is up
	}{
		{15, 0, "log row 79"}, // fits the panel: held out of the log
		{15, 8, "step14"},     // ...but not the room the input leaves: in the log as well
		{25, 0, "step24"},     // taller than the panel: in the log as well
		{25, 8, "step24"},
	} {
		name := fmt.Sprintf("%d-line command, %d lines typed", tc.cmdLines, tc.typed)
		m := newTestTUI(t)
		m.state = stRunning
		for i := 0; i < 80; i++ {
			m.push(fmt.Sprintf("  log row %d", i))
		}
		var typed []string
		for i := 0; i < tc.typed; i++ {
			typed = append(typed, fmt.Sprintf("typed line %d", i))
		}
		m.input.SetValue(strings.Join(typed, "\n"))
		m.syncInputHeight()
		m.View()
		var cmd []string
		for i := 0; i < tc.cmdLines; i++ {
			cmd = append(cmd, fmt.Sprintf("Write-Host step%d", i))
		}
		m.Update(eventMsg{kind: "tool_call", fields: map[string]any{"tool": "run", "action": "shell", "params": map[string]any{"command": strings.Join(cmd, "\n")}}})
		m.Update(approvalMsg{kind: "run", detail: strings.Join(cmd, "\n"), reply: make(chan bool, 1)})
		for range 2 { // and on the frame after
			view := m.View()
			screen := ansi.Strip(view)
			if h := lipgloss.Height(view); h > m.height {
				t.Fatalf("%s: the frame is %d rows on a %d-row screen:\n%s", name, h, m.height, screen)
			}
			logPart, _, _ := strings.Cut(screen, "╌╌╌")
			if rows := strings.Split(strings.TrimRight(logPart, "\n "), "\n"); !strings.Contains(rows[len(rows)-1], tc.lastLog) {
				t.Fatalf("%s: the log above the panel ends with %q, want %q:\n%s", name, rows[len(rows)-1], tc.lastLog, screen)
			}
			if !strings.Contains(screen, "⚠ approve run shell") || !strings.Contains(screen, "step0") {
				t.Fatalf("%s: the panel lost its head or the command's start:\n%s", name, screen)
			}
		}
	}
}
