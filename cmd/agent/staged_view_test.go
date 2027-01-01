package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/ipsupport-llc/ipsupport-code/internal/config"
)

// A /config change made during a task stays in sight above the input until
// the task ends and it applies. Reported: it was said once, in the log, at
// the moment it was made, and on a long task that line scrolled away.
func TestStagedConfigChangesArePinnedAboveTheInput(t *testing.T) {
	defer func(d time.Duration) { approvalTimeout = d }(approvalTimeout) // applying approval_wait sets it
	setHome(t, t.TempDir())                                              // applying writes the config: not the developer's
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := newTestTUI(t) // wired, so the whole screen can be drawn
	m.state = stConfig
	m.cancel = func() {} // a task is running
	cursorOn(m, "approval_wait")
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	cursorOn(m, "timeout")
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	if len(m.cfgPending) != 2 {
		t.Fatalf("staged %d change(s), want 2: %+v", len(m.cfgPending), m.cfgPending)
	}
	m.handleKey(tea.KeyMsg{Type: tea.KeyEsc}) // back to the log
	for i := 0; i < 80; i++ {
		m.push("  ⚙ file read notes.md") // the task goes on; the "staged —" lines scroll away
	}
	screen := ansi.Strip(m.View())
	pinned := ""
	for _, l := range strings.Split(screen, "\n") {
		if strings.Contains(l, "⏳ when the task ends:") {
			pinned = l
		}
	}
	if pinned == "" || !strings.Contains(pinned, "approval wait →") || !strings.Contains(pinned, "run timeout →") {
		t.Fatalf("the staged changes aren't pinned on screen (row %q):\n%s", pinned, screen)
	}

	m.cancel = nil
	m.applyPendingConfig()
	if strings.Contains(ansi.Strip(m.View()), "⏳ when the task ends") {
		t.Error("the pinned row outlived the changes it lists")
	}
}

// A row staged several steps away is applied, when the task ends, by
// pressing it that many times; the log gets one line for it, from where it
// was to where it is. Reported: cancelling a task wrote a line a press.
func TestAStagedRowAppliesInOneLine(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := newTestTUI(t)
	m.state = stConfig
	m.cancel = func() {}
	cursorOn(m, "timeout")
	for range 3 {
		m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	}
	want, _ := m.staged("timeout")
	label, from, _ := m.configRowView("timeout")
	before := len(m.history)
	m.cancel = nil
	m.applyPendingConfig()
	added := m.history[before:]
	if len(added) != 2 { // the row's line, then "saved 1 staged /config change(s)"
		t.Fatalf("applying wrote %d lines, want 2: %q", len(added), added)
	}
	_, to, _ := m.configRowView("timeout")
	if got := ansi.Strip(added[0]); got != "  "+label+": "+from+" → "+to {
		t.Errorf("row line = %q, want %q", got, "  "+label+": "+from+" → "+to)
	}
	if v := strconv.Itoa(m.app.cfg.Run.TimeoutSeconds); v != want.value {
		t.Errorf("run timeout = %s after the task, want the staged %s", v, want.value)
	}
}

// The frame color applies at once, also during a task: it only recolors the
// frame (reported: it waited for the task to end, like the settings the task
// reads). Changing it several times in a row leaves one log line, from where
// it started to where it is: "frame color: ▮ x → ▮ y" (reported: every press
// wrote its own line).
func TestTheColorAppliesAtOnceInOneLine(t *testing.T) {
	for _, busy := range []bool{false, true} {
		m := panelModel(t)
		m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
		if busy {
			m.cancel = func() {}
		}
		m.accent = lipgloss.Color(colorCycle[m.accentIdx]) // as a started TUI has it
		start := colorLabel(m.accent)
		cursorOn(m, "color")
		before := len(m.history)
		for range 3 {
			m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
		}
		if m.accent == lipgloss.Color(colorCycle[0]) || len(m.cfgPending) != 0 {
			t.Errorf("busy=%v: color %q, %d staged; want it changed now, nothing staged", busy, m.accent, len(m.cfgPending))
		}
		added := m.history[before:]
		if len(added) != 1 {
			t.Fatalf("busy=%v: three presses wrote %d lines, want 1: %q", busy, len(added), added)
		}
		line := ansi.Strip(added[0])
		if !strings.Contains(line, start+" →") {
			t.Errorf("busy=%v: %q doesn't start from %q", busy, line, start)
		}
		m.push("  something else happened")
		m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
		if n := len(m.history) - before; n != 3 {
			t.Errorf("busy=%v: a press after other output should add its own line; %d lines", busy, n)
		}
	}
}

// Applied in one line, a row keeps the note a press gave: that the project's
// own config sets it, so it lasts until the next start.
func TestAStagedRowKeepsItsProjectNote(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := newTestTUI(t)
	if err := os.MkdirAll(filepath.Join(m.app.workspace, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.app.workspace, ".agent", "config.json"), []byte(`{"goal_max_steps": 50}`), 0o644); err != nil {
		t.Fatal(err)
	}
	m.cfgWSKeys = config.WorkspaceKeys(m.app.workspace) // as opening /config reads them
	m.state = stConfig
	m.cancel = func() {}
	cursorOn(m, "max_steps")
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	before := len(m.history)
	m.cancel = nil
	m.applyPendingConfig()
	if countIn(m.history[before:], "this project's .agent/config.json sets") == 0 {
		t.Errorf("the project note was folded away: %q", m.history[before:])
	}
}

// The pinned row shows where the row will land: applying presses until it
// reads the staged value, from wherever it is then. Counting the presses from
// now showed another value once the row had moved meanwhile.
func TestAStagedRowShowsWhereItLands(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := newTestTUI(t)
	m.state = stConfig
	m.cancel = func() {}
	cursorOn(m, "timeout")
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	e, _ := m.staged("timeout")
	n, _ := strconv.Atoi(e.value)
	m.app.cfg.Run.TimeoutSeconds = n // the row moved there meanwhile
	if got, _ := m.stagedRowView("timeout", ""); got != runTimeoutLabel(n) {
		t.Errorf("pinned value = %q, want %q, where applying lands", got, runTimeoutLabel(n))
	}
}

// A color from a checkout's config reaches the log as text, not as terminal
// controls that could redraw what is on screen.
func TestAColorLabelShowsControlsAsText(t *testing.T) {
	if got := colorLabel(lipgloss.Color("\x1b[2J\x1b[H")); strings.ContainsRune(got, 0x1b) {
		t.Errorf("colorLabel = %q, carries an escape", got)
	}
}
