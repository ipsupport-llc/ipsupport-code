package main

import "github.com/charmbracelet/lipgloss"

// Palette mostly uses ANSI 16-color codes so it adapts to the user's terminal
// theme; the diff styles (below, and the raw-ANSI rows in tui.go) use fixed
// 256-color codes so added/removed backgrounds render consistently.
var (
	cYou      = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("14"))
	cBot      = lipgloss.NewStyle().Foreground(lipgloss.Color("15"))
	cToolCall = lipgloss.NewStyle().Foreground(lipgloss.Color("11"))
	cOk       = lipgloss.NewStyle().Foreground(lipgloss.Color("10"))
	cErr      = lipgloss.NewStyle().Foreground(lipgloss.Color("9"))
	cLesson   = lipgloss.NewStyle().Foreground(lipgloss.Color("13"))
	// cGoal marks the standing-goal badge in the status line: goal mode changes
	// when a run is allowed to stop, so it has to be visible while it is on.
	cGoal = lipgloss.NewStyle().Foreground(lipgloss.Color("13"))
	cDim  = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	// cBright is the newest shell/web call and its output; earlier ones are
	// cDim, so the one that just ran stands out. No color of its own: the
	// terminal theme's normal text, which white (15) outshone.
	cBright = lipgloss.NewStyle()

	// diffCtx styles unchanged context lines in a diff. Added/removed rows are
	// built with raw ANSI in tui.go so a full-row background can coexist with
	// chroma syntax colors (added) or stay plain white (removed).
	diffCtx = lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
)

// Named colors for /color, plus a cycle order when no name is given.
var (
	colorNames = map[string]string{
		"red": "9", "green": "10", "yellow": "11", "blue": "12",
		"magenta": "13", "cyan": "14", "white": "15", "orange": "208", "pink": "213",
	}
	colorCycle = []string{"13", "14", "10", "11", "9", "12", "213", "208"}
)
