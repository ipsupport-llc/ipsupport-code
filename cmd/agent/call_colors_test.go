package main

import (
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
)

// A shell or web call's words ("run shell", "web fetch") take the color of
// how it went; its output does not. The newest call and its output are
// bright, earlier ones dim. Reported: the whole output was green or red.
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

	m.Update(call("run", "shell", map[string]any{"command": "git status"}))
	if !strings.Contains(log(), cToolCall.Render("  ⚙ run shell")) {
		t.Errorf("a call still running should be in the tool color:\n%q", log())
	}
	m.Update(result("run", "nothing to commit", false))
	for _, want := range []string{cOk.Render("  ⚙ run shell"), cBright.Render("    git status"), cBright.Render("nothing to commit")} {
		if !strings.Contains(log(), want) {
			t.Errorf("after exit 0, want %q in:\n%q", want, log())
		}
	}
	if strings.Contains(log(), cOk.Render("nothing to commit")) {
		t.Error("the output is green: only the call's words should be")
	}

	m.Update(call("run", "shell", map[string]any{"command": "go test ./..."}))
	m.Update(result("run", "FAIL", true))
	for _, want := range []string{
		cDim.Render("    git status"), cDim.Render("nothing to commit"), // the older call dims
		cOk.Render("  ⚙ run shell"), // and keeps how it went
		cErr.Render("  ⚙ run shell"), cBright.Render("    go test ./..."), cBright.Render("FAIL"),
	} {
		if !strings.Contains(log(), want) {
			t.Errorf("want %q in:\n%q", want, log())
		}
	}

	m.Update(call("web", "fetch", map[string]any{"url": "https://go.dev"}))
	m.Update(result("web", "<html>", false))
	if !strings.Contains(log(), cOk.Render("  ⚙ web fetch")) || !strings.Contains(log(), cDim.Render("    go test ./...")) {
		t.Errorf("web fetch: want green words and the shell call before it dimmed:\n%q", log())
	}
}
