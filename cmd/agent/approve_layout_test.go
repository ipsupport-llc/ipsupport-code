package main

import (
	"bufio"
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/ipsupport-llc/ipsupport-code/internal/config"
	"github.com/ipsupport-llc/ipsupport-code/internal/knowledge"
)

// Reported on Windows (0.80.0): the Yes/No prompt was drawn over the command
// being approved, cutting it or its tail. The status row was ~160 columns at
// any width, so it wrapped and the frame came out taller than the screen; the
// sub-agent rows weren't counted either. The frame must fit the screen, no row
// may be wider than the terminal, and the log must hold the whole command.
func TestApprovalFitsTheScreenAndShowsTheWholeCommand(t *testing.T) {
	const cmd = `Get-ChildItem 'C:\Users\someone\Downloads\vendor_ota_2026-10-27\mcu_an\firmware\images\release\signed' -Recurse -File | Select-Object FullName,Length | Sort-Object Length -Descending`
	for _, tc := range []struct {
		w, h int
		subs int
	}{{80, 24, 0}, {120, 30, 0}, {80, 24, 3}, {50, 20, 1}} {
		cfg := config.Default()
		cfg.Workspace = t.TempDir()
		kb, _ := knowledge.Open("")
		a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
		if err := a.wire(); err != nil {
			t.Fatal(err)
		}
		m := &tuiModel{app: a, ctx: context.Background(), bridge: newBridge(), state: stIdle, input: textarea.New(), spin: spinner.New()}
		model, _ := m.Update(tea.WindowSizeMsg{Width: tc.w, Height: tc.h})
		m = model.(*tuiModel)
		m.state = stRunning
		for i := 0; i < tc.subs; i++ {
			m.subs = append(m.subs, &liveSub{id: "s", label: "reviewer · " + strings.Repeat("d", 60), activity: "running a fairly long shell step", steps: 3})
		}
		m.Update(approvalMsg(approvalReq{kind: "run", detail: cmd + "\n  in: sub", risk: "0.91 file_enum", reply: make(chan bool, 1)}))
		m.handleKey(tea.KeyMsg{Type: tea.KeyUp}) // focus the prompt: the Yes/No row

		rows := strings.Split(m.View(), "\n")
		if len(rows) > tc.h-1 {
			t.Errorf("%dx%d subs=%d: frame is %d rows, want at most %d", tc.w, tc.h, tc.subs, len(rows), tc.h-1)
		}
		var plain []string
		for i, r := range rows {
			if w := ansi.StringWidth(r); w > tc.w {
				t.Errorf("%dx%d subs=%d: row %d is %d columns wide: %q", tc.w, tc.h, tc.subs, i, w, ansi.Strip(r))
			}
			plain = append(plain, ansi.Strip(r))
		}
		screen := strings.Join(plain, "\n")
		if !strings.Contains(screen, "Yes") || !strings.Contains(screen, "No") || !strings.Contains(screen, "no in ") {
			t.Errorf("%dx%d subs=%d: the selector lost Yes/No or its countdown:\n%s", tc.w, tc.h, tc.subs, screen)
		}

		// The command, rejoined from the panel's hard-wrapped rows on screen,
		// is exactly what runs.
		var body strings.Builder
		in := false
		for _, s := range plain {
			switch {
			case strings.Contains(s, "⚠ approve run shell"):
				in = true
			case in && strings.HasPrefix(s, "      in: "):
				in = false
			case in:
				body.WriteString(strings.TrimPrefix(s, "    "))
			}
		}
		if body.String() != cmd {
			t.Errorf("%dx%d: the panel shows\n%q\nwant\n%q", tc.w, tc.h, body.String(), cmd)
		}
	}
}

// While the Yes/No prompt has the keys, text already typed in the input is
// greyed out (one dim style, no cursor), and live again after esc.
func TestApprovalGreysOutTypedInput(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	m := &tuiModel{app: a, ctx: context.Background(), bridge: newBridge(), state: stIdle, input: textarea.New(), spin: spinner.New()}
	model, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m = model.(*tuiModel)
	m.input.Focus()
	m.input.SetValue("half-typed follow-up")
	m.state = stRunning
	m.View() // sizes the input to its content, as every frame does
	live := m.input.View()

	m.Update(approvalMsg(approvalReq{kind: "run", detail: "make deploy", reply: make(chan bool, 1)}))
	want := cDim.Render(ansi.Strip(live))
	if m.state != stRunning || (want != live && strings.Contains(m.View(), want)) {
		t.Fatalf("an arriving approval took focus or greyed the input (state %v)", m.state)
	}
	m.handleKey(tea.KeyMsg{Type: tea.KeyUp})
	if m.state != stApprove {
		t.Fatalf("state after ↑ = %v, want stApprove", m.state)
	}
	if !strings.Contains(m.View(), want) {
		t.Errorf("typed input not greyed out once ↑ focused the prompt")
	}
	m.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
	if strings.Contains(m.View(), want) && want != live {
		t.Errorf("input still greyed out after esc")
	}
	if m.input.Value() != "half-typed follow-up" {
		t.Errorf("typed text changed: %q", m.input.Value())
	}
}

// While it waits, a shell call is in the footer panel only: pinned under the
// log, above the Yes/No row, however far the log has scrolled — and ↓ leaves
// it there, nothing decided. Answered, it goes into the log once, "run shell"
// green or red. Reported: the command showed in the log, the panel and the
// answer line, three times.
func TestApprovalLivesInAPanelPinnedUnderTheLog(t *testing.T) {
	const cmd = "Get-ChildItem -Force | Format-Table Name, Length; terraform version; terraform validate"
	call := uiEvent{kind: "tool_call", fields: map[string]any{
		"tool": "run", "action": "shell", "params": map[string]any{"command": cmd, "cwd": "infra"}, "risk": "possible sandbox escape (0.50)",
	}}
	req := approvalReq{kind: "run", detail: cmd + "\n  in: infra", risk: "possible sandbox escape (0.50)", reply: make(chan bool, 1)}
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	m := &tuiModel{app: a, ctx: context.Background(), bridge: newBridge(), state: stIdle, input: textarea.New(), spin: spinner.New(), accent: lipgloss.Color("212")}
	model, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	m = model.(*tuiModel)
	m.state = stRunning

	m.Update(eventMsg(call))
	for i := 0; i < 60; i++ { // the run call scrolls far off the top
		m.push("  ⚙ file read notes.md")
	}
	m.Update(approvalMsg(req))
	if n := countIn(m.history, "terraform validate"); n != 0 {
		t.Errorf("the waiting call is still in the log (%d rows):\n%s", n, ansi.Strip(strings.Join(m.history, "\n")))
	}
	if n := countIn(m.history, "file read notes.md"); n != 60 {
		t.Errorf("taking the call out lost other rows: %d of 60 left", n)
	}

	screen := ansi.Strip(m.View())
	for _, want := range []string{"⚠ approve run shell", "possible sandbox escape", "terraform validate", "in: infra", "APPROVAL NEEDED"} {
		if !strings.Contains(screen, want) {
			t.Errorf("screen lost %q:\n%s", want, screen)
		}
	}
	if strings.Contains(screen, "⚙ run shell") {
		t.Errorf("test setup: the run call should have scrolled off:\n%s", screen)
	}

	m.handleKey(tea.KeyMsg{Type: tea.KeyUp})
	if m.state != stApprove {
		t.Fatalf("state after ↑ = %v, want stApprove", m.state)
	}
	if p := ansi.Strip(m.approvePrompt()); strings.Contains(p, "terraform") {
		t.Errorf("the Yes/No row repeats the command: %q", p)
	}
	m.handleKey(tea.KeyMsg{Type: tea.KeyDown})
	if m.state != stRunning || m.pending == nil || len(req.reply) != 0 {
		t.Errorf("↓: state = %v, pending = %v; want back to typing, nothing decided", m.state, m.pending != nil)
	}
	if !strings.Contains(ansi.Strip(m.View()), "⚠ approve run shell") {
		t.Error("↓ took the panel away — the approval still waits")
	}

	m.handleKey(tea.KeyMsg{Type: tea.KeyUp})
	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	log := ansi.Strip(strings.Join(m.history, "\n"))
	if n := countIn(m.history, "terraform validate"); n != 1 {
		t.Errorf("answered, the command is in the log %d times, want once:\n%s", n, log)
	}
	if !strings.HasSuffix(log, "terraform validate") || strings.Contains(log, "→ allowed") {
		t.Errorf("want the call itself last in the log, no answer line:\n%s", log)
	}
	if !strings.Contains(log, "⚙ run shell") {
		t.Errorf("the answered call lost its header:\n%s", log)
	}
	if strings.Contains(ansi.Strip(m.View()), "⚠ approve run shell") {
		t.Error("the panel outlived its answer")
	}
}

// Approvals and events come on separate channels, so a call can reach the UI
// after its approval, or even after its answer. Either way it is logged once.
func TestARunCallArrivingAroundItsApprovalIsLoggedOnce(t *testing.T) {
	call := func(c string) eventMsg {
		return eventMsg{kind: "tool_call", fields: map[string]any{"tool": "run", "action": "shell", "params": map[string]any{"command": c}}}
	}
	ask := func(c string) approvalMsg {
		return approvalMsg{kind: "run", detail: c, reply: make(chan bool, 1)}
	}
	m := newTestTUI(t)
	m.state = stRunning

	// After its approval: held until answered.
	m.Update(ask("go build ./..."))
	m.Update(call("go build ./..."))
	if n := countIn(m.history, "go build"); n != 0 {
		t.Errorf("the call went to the log before its answer (%d rows)", n)
	}
	m.handleKey(tea.KeyMsg{Type: tea.KeyUp})
	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	if n := countIn(m.history, "go build"); n != 1 {
		t.Errorf("denied, the call is in the log %d times, want once", n)
	}

	// After its answer: logged with the answer, the late event dropped.
	m.Update(ask("go vet ./..."))
	m.handleKey(tea.KeyMsg{Type: tea.KeyUp})
	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	m.Update(call("go vet ./..."))
	if n := countIn(m.history, "go vet"); n != 1 {
		t.Errorf("the call is in the log %d times, want once", n)
	}

	// A call that needs no approval is logged as it comes.
	m.Update(call("git status"))
	if n := countIn(m.history, "git status"); n != 1 {
		t.Errorf("an unasked call is in the log %d times, want once", n)
	}
}

func newTestTUI(t *testing.T) *tuiModel {
	t.Helper()
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	m := &tuiModel{app: a, ctx: context.Background(), bridge: newBridge(), state: stIdle, input: textarea.New(), spin: spinner.New(), accent: lipgloss.Color("212")}
	model, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	return model.(*tuiModel)
}

func countIn(rows []string, sub string) int {
	n := 0
	for _, r := range rows {
		if strings.Contains(ansi.Strip(r), sub) {
			n++
		}
	}
	return n
}

// The command reaches the screen as text: an escape sequence in it is spelled
// out, not acted on, so it cannot repaint itself into another command.
func TestApprovalLinesShowControls(t *testing.T) {
	m := &tuiModel{width: 80}
	_, lines := m.approvalLines(approvalReq{kind: "run", detail: "echo ok\x1b[2K\rrm -rf /"})
	got := strings.Join(lines, "\n")
	if strings.Contains(got, "\x1b[2K") || strings.Contains(got, "\r") {
		t.Errorf("raw control characters reached the screen: %q", got)
	}
	if !strings.Contains(got, `\x1b`) {
		t.Errorf("escape not spelled out: %q", got)
	}
}

// A request too tall for the panel is cut there with "the whole request is in
// the log above" — so the log must have all of it. A run call's own entry
// stops at maxRunCallLines; a script longer than that showed its tail nowhere.
func TestATallRunApprovalIsWholeInTheLog(t *testing.T) {
	m := newTestTUI(t) // 120×30: the panel holds 18 lines
	m.state = stRunning
	var lines []string
	for i := 1; i <= maxRunCallLines+20; i++ {
		lines = append(lines, fmt.Sprintf("echo step-%03d", i))
	}
	script := strings.Join(lines, "\n")
	m.Update(eventMsg{kind: "tool_call", fields: map[string]any{"tool": "run", "action": "shell", "params": map[string]any{"command": script}}})
	m.Update(approvalMsg{kind: "run", detail: script, reply: make(chan bool, 1)})
	last := fmt.Sprintf("step-%03d", maxRunCallLines+20)
	if countIn(m.history, last) == 0 {
		t.Errorf("the last line %q of a tall request is not in the log", last)
	}
	if !strings.Contains(ansi.Strip(m.View()), "the whole request is in the log above") {
		t.Error("the panel did not cut the request; make it taller than the panel")
	}
}

// Calls that change nothing run side by side, so a result can come in after
// the next call: two web fetches in one turn, the first answering last. Each
// result goes with its own call, paired by id — not with the newest call.
func TestParallelResultsGoWithTheirOwnCalls(t *testing.T) {
	m := newTestTUI(t)
	m.state = stRunning
	fetch := func(id, url string) eventMsg {
		return eventMsg{kind: "tool_call", fields: map[string]any{"call_id": id, "tool": "web", "action": "fetch", "params": map[string]any{"url": url}}}
	}
	result := func(id, content string, isErr bool) eventMsg {
		return eventMsg{kind: "observation", fields: map[string]any{"call_id": id, "tool": "web", "action": "fetch", "is_error": isErr, "content": content}}
	}
	m.Update(fetch("c1", "https://a.example"))
	m.Update(fetch("c2", "https://b.example"))
	m.Update(result("c1", "page A", false))
	m.Update(result("c2", "not found", true))
	if len(m.runCalls) != 2 || m.runCalls[0].obs == nil || m.runCalls[1].obs == nil {
		t.Fatal("a result was not paired with a call")
	}
	if got, _ := m.runCalls[0].obs.fields["content"].(string); got != "page A" {
		t.Errorf("a.example got %q, want its own page", got)
	}
	if got, _ := m.runCalls[1].obs.fields["content"].(string); got != "not found" {
		t.Errorf("b.example got %q, want its own result", got)
	}
	if countIn(m.history, "↳") != 1 {
		t.Error("the late result of the first call is not labelled with its call")
	}
}
