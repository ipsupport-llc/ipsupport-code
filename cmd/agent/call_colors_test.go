package main

import (
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
)

// A shell or web call's words ("run shell", "web fetch") take the color of
// how it went, and so does a shell result's "exit N" line; the output does
// not. The newest call and its output are normal text, earlier ones dim.
// Reported: the whole output was green or red, and then too bright in white.
func TestCallWordsTakeTheResultColorAndOlderCallsDim(t *testing.T) {
	// Tests have no TTY, so lipgloss draws no color unless told to. 2 is
	// termenv.ANSI (not imported here: it's only an indirect dependency).
	defer lipgloss.SetColorProfile(lipgloss.ColorProfile())
	lipgloss.SetColorProfile(2)
	if cOk.Render("x") == cErr.Render("x") || cBright.Render("x") == cDim.Render("x") {
		t.Fatal("test setup: colors don't render, so this test would prove nothing")
	}

	m := newTestTUI(t)
	m.state = stRunning
	call := func(tool, action string, params map[string]any) eventMsg {
		return eventMsg{kind: "tool_call", fields: map[string]any{"tool": tool, "action": action, "params": params}}
	}
	result := func(tool, content string, isErr bool) eventMsg {
		return eventMsg{kind: "observation", fields: map[string]any{"tool": tool, "content": content, "is_error": isErr}}
	}
	log := func() string { return strings.Join(m.history, "\n") }
	has := func(want string) {
		t.Helper()
		if !strings.Contains(log(), want) {
			t.Errorf("want %q in:\n%q", want, log())
		}
	}
	// Normal text has no color of its own, so "bright" is: there, and not dim.
	normal := func(s string) {
		t.Helper()
		if !strings.Contains(log(), s) || strings.Contains(log(), cDim.Render(s)) {
			t.Errorf("want %q in normal text, not dim:\n%q", s, log())
		}
	}

	m.Update(call("run", "shell", map[string]any{"command": "git status"}))
	has(cToolCall.Render("  ⚙ run shell")) // still running
	m.Update(result("run", "exit 0\nnothing to commit", false))
	has(cOk.Render("  ⚙ run shell"))
	has(cOk.Render("exit 0"))
	normal("    git status")
	normal("nothing to commit")
	if strings.Contains(log(), cOk.Render("nothing to commit")) {
		t.Error("the output is green: only the call's words and its exit line should be")
	}

	m.Update(call("run", "shell", map[string]any{"command": "go test ./..."}))
	m.Update(result("run", "exit 1\nFAIL", true))
	has(cDim.Render("    git status")) // the older call dims
	has(cDim.Render("nothing to commit"))
	has(cOk.Render("  ⚙ run shell")) // and keeps how it went
	has(cOk.Render("exit 0"))
	has(cErr.Render("  ⚙ run shell"))
	has(cErr.Render("exit 1"))
	normal("    go test ./...")
	normal("FAIL")

	m.Update(call("web", "fetch", map[string]any{"url": "https://go.dev"}))
	m.Update(result("web", "<html>", false))
	has(cOk.Render("  ⚙ web fetch"))
	has(cDim.Render("    go test ./..."))
	normal("<html>")
}
