package main

import (
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// colorsOn makes lipgloss draw colors for the test. Tests have no TTY, so it
// draws none unless told to; 2 is termenv.ANSI (not imported here: it's only
// an indirect dependency).
func colorsOn(t *testing.T) {
	t.Helper()
	prev := lipgloss.ColorProfile()
	t.Cleanup(func() { lipgloss.SetColorProfile(prev) })
	lipgloss.SetColorProfile(2)
	if cOk.Render("x") == cErr.Render("x") || cBright.Render("x") == cDim.Render("x") {
		t.Fatal("test setup: colors don't render, so this test would prove nothing")
	}
}

// A call's words ("run shell", "web fetch") are in the color of its approval:
// the tool color when nobody was asked. How a shell or web call went ends its
// first line, in its own color (": exit 0", ": ok"); the output is not
// colored and has no "exit N" line of its own. The newest call and its output
// are normal text, earlier ones dim. Reported: the whole output was green or
// red, then too bright in white; then "run shell" took the color of its exit
// code while a file call got its approval on a line of its own.
func TestCallWordsTakeTheApprovalColorAndTheStatusEndsTheLine(t *testing.T) {
	colorsOn(t)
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
	colon := cDim.Render(": ")

	m.Update(call("run", "shell", map[string]any{"command": "git status"}))
	has(cToolCall.Render("  ⚙ run shell")) // nobody was asked
	m.Update(result("run", "exit 0\nnothing to commit", false))
	has(cToolCall.Render("  ⚙ run shell") + colon + cOk.Render("exit 0"))
	normal("    git status")
	normal("nothing to commit")
	if strings.Contains(log(), cOk.Render("nothing to commit")) {
		t.Error("the output is green: only the status should be")
	}
	if strings.Count(ansi.Strip(log()), "exit 0") != 1 {
		t.Errorf("want the exit code once, on the call's line:\n%s", ansi.Strip(log()))
	}

	m.Update(call("run", "shell", map[string]any{"command": "go test ./..."}))
	m.Update(result("run", "exit 1\nFAIL", true))
	has(cDim.Render("    git status")) // the older call dims
	has(cDim.Render("nothing to commit"))
	has(colon + cOk.Render("exit 0")) // and keeps how it went
	has(cToolCall.Render("  ⚙ run shell") + colon + cErr.Render("exit 1"))
	normal("    go test ./...")
	normal("FAIL")

	m.Update(call("web", "fetch", map[string]any{"url": "https://go.dev"}))
	m.Update(result("web", "<html>", false))
	has(cToolCall.Render("  ⚙ web fetch") + cBright.Render(` {"url":"https://go.dev"}`) + colon + cOk.Render("ok"))
	has(cDim.Render("    go test ./..."))
	normal("<html>")

	m.Update(call("web", "fetch", map[string]any{"url": "https://nope.invalid"}))
	m.Update(result("web", "http 404", true))
	has(colon + cErr.Render("failed"))

	// A file query's values are output too: not green.
	m.Update(call("file", "query", map[string]any{"path": "a.json", "select": ".name"}))
	m.Update(result("file", `"ipco"`, false))
	has(cToolCall.Render("  ⚙ file query"))
	normal(`"ipco"`)
	if strings.Contains(log(), cOk.Render(`"ipco"`)) {
		t.Error("the query's result is green: output is not colored")
	}
}

// An approved call of any tool turns its own words green where they are,
// and a refused one red with one status line under it: no "→ allowed" line
// of its own, as a shell call has none.
func TestAnApprovalColorsTheCallsWords(t *testing.T) {
	colorsOn(t)
	m := newTestTUI(t)
	m.state = stRunning
	log := func() string { return strings.Join(m.history, "\n") }
	edit := eventMsg{kind: "tool_call", fields: map[string]any{"tool": "file", "action": "edit", "params": map[string]any{"path": "a.txt"}}}

	m.Update(edit)
	m.logAnswer(approvalReq{kind: "edit", detail: "a.txt"}, true, "")
	if !strings.Contains(log(), cOk.Render("  ⚙ file edit")) {
		t.Errorf("want the approved edit's words green:\n%q", log())
	}
	if strings.Contains(ansi.Strip(log()), "allowed") {
		t.Errorf("want no line of its own for the approval:\n%s", ansi.Strip(log()))
	}

	m.Update(eventMsg{kind: "tool_call", fields: map[string]any{"tool": "file", "action": "write", "params": map[string]any{"path": "b.txt"}}})
	m.logAnswer(approvalReq{kind: "write", detail: "b.txt"}, false, "")
	if !strings.Contains(log(), cErr.Render("  ⚙ file write")) || !strings.Contains(log(), cErr.Render("denied")) {
		t.Errorf("want the refused write red, with its status line:\n%q", log())
	}
	m.Update(eventMsg{kind: "observation", fields: map[string]any{"tool": "file", "content": "write b.txt denied by user", "is_error": true}})
	if strings.Contains(log(), "denied by user") {
		t.Errorf("the tool's refusal repeats the status line:\n%s", ansi.Strip(log()))
	}
}

// An answer that comes before its call is drawn as a line of its own, and
// goes when the call comes in: the call's words take its color instead.
// One whose call never comes (a sub-agent's) keeps its line.
func TestAnAnswerBeforeItsCallMovesOntoTheCall(t *testing.T) {
	colorsOn(t)
	m := newTestTUI(t)
	m.state = stRunning
	log := func() string { return ansi.Strip(strings.Join(m.history, "\n")) }

	m.logAnswer(approvalReq{kind: "edit", detail: "a.txt"}, true, "won't ask about edits again this session")
	if !strings.Contains(log(), "→ allowed") {
		t.Fatalf("want a line for the answer while its call is not in:\n%s", log())
	}
	m.Update(eventMsg{kind: "tool_call", fields: map[string]any{"tool": "file", "action": "edit", "params": map[string]any{"path": "a.txt"}}})
	if strings.Contains(log(), "→ allowed") {
		t.Errorf("the answer's own line is still there with its call in:\n%s", log())
	}
	if !strings.Contains(strings.Join(m.history, "\n"), cOk.Render("  ⚙ file edit")) || !strings.Contains(log(), "won't ask about edits again") {
		t.Errorf("want the call green with the note under it:\n%s", log())
	}

	m.logAnswer(approvalReq{kind: "mcp", detail: "sub-agent's call"}, true, "")
	m.Update(eventMsg{kind: "tool_call", fields: map[string]any{"tool": "file", "action": "read", "params": map[string]any{"path": "c.txt"}}})
	if !strings.Contains(log(), "→ allowed") {
		t.Errorf("an answer with no call of its own lost its line:\n%s", log())
	}
}
