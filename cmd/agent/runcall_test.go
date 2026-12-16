package main

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

// Reported: a long run command was cut at 80 characters of JSON, backslashes
// doubled, and nothing showed the rest. The whole command shows now, as typed,
// wrapped to the terminal.
func TestRunCallShowsWholeCommand(t *testing.T) {
	cmd := `Get-ChildItem 'C:\Users\x\dev\fbee\vendor_ota_2026-10-27\mcu_an\firmware\images\release\signed' -Recurse -File | Select-Object FullName,Length | Format-Table -AutoSize`
	m := &tuiModel{width: 60}
	lines := m.renderEvent(uiEvent{kind: "tool_call", fields: map[string]any{
		"tool": "run", "action": "shell",
		"params": map[string]any{"command": cmd, "timeout": float64(120)},
		"risk":   "deletes files",
	}})
	if len(lines) < 3 {
		t.Fatalf("want a header and a wrapped command, got %d lines: %q", len(lines), lines)
	}
	head := ansi.Strip(lines[0])
	for _, want := range []string{"⚙ run shell", `"timeout":120`, "⚠ deletes files"} {
		if !strings.Contains(head, want) {
			t.Errorf("header %q lacks %q", head, want)
		}
	}
	if strings.Contains(head, "Get-ChildItem") {
		t.Errorf("command repeated in the header: %q", head)
	}
	var joined strings.Builder
	for _, l := range lines[1:] {
		plain := ansi.Strip(l)
		if w := ansi.StringWidth(plain); w > m.width {
			t.Errorf("line wider than the terminal (%d > %d): %q", w, m.width, plain)
		}
		joined.WriteString(strings.TrimPrefix(plain, "    "))
	}
	if got := joined.String(); got != cmd {
		t.Errorf("command not shown whole and as typed:\n got %q\nwant %q", got, cmd)
	}
}

// A huge command (a heredoc-sized script) is capped and says how much is left.
func TestRunCallCapsHugeCommands(t *testing.T) {
	cmd := strings.Repeat("Write-Output line\n", maxRunCallLines+15)
	m := &tuiModel{width: 100}
	lines := m.renderEvent(uiEvent{kind: "tool_call", fields: map[string]any{
		"tool": "run", "action": "shell", "params": map[string]any{"command": cmd},
	}})
	if len(lines) != maxRunCallLines+2 {
		t.Fatalf("got %d lines, want header + %d + a more-lines note", len(lines), maxRunCallLines)
	}
	if last := ansi.Strip(lines[len(lines)-1]); !strings.Contains(last, "15 more lines") {
		t.Errorf("last line = %q, want it to count what's hidden", last)
	}
}
