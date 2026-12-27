package main

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"github.com/ipsupport-llc/ipsupport-code/internal/llm"
)

// contextPart is one share of the context /context shows.
type contextPart struct {
	name   string
	tokens int
	note   string
	color  lipgloss.Color
}

// contextReport is what /context shows: the window, the server's count of the
// last request, and what goes into it.
type contextReport struct {
	model     string
	window    int // 0 when unknown
	last      int // the server's count of the last main request; 0 before one
	parts     []contextPart
	compactAt int // where auto-compact folds the session; 0 when it never does
}

const (
	ctxSystemColor = lipgloss.Color("14")
	ctxToolsColor  = lipgloss.Color("13")
	ctxMemoryColor = lipgloss.Color("12")
	ctxTaskColor   = lipgloss.Color("11")
)

// estimateTokens is the ~4-bytes-a-token guess used across the codebase.
func estimateTokens(n int) int { return (n + 3) / 4 }

// messagesTokens guesses what msgs cost in a request: their text and the
// arguments of their tool calls, which are sent back on every request.
func messagesTokens(msgs []llm.Message) int {
	n := 0
	for _, m := range msgs {
		n += len(m.Content)
		for _, tc := range m.ToolCalls {
			n += len(tc.Arguments)
		}
	}
	return estimateTokens(n)
}

// buildContextReport splits the context into the parts every request carries
// (system prompt, tool definitions, the memory of earlier tasks — estimates)
// and the rest of the last request, which is the running or last task's own
// work: its tool calls and their results.
func buildContextReport(model string, window, last int, system string, tools []map[string]any, hist []llm.Message, compactAt int) contextReport {
	var toolsJSON []byte
	if len(tools) > 0 {
		toolsJSON, _ = json.Marshal(tools)
	}
	parts := []contextPart{
		{name: "system prompt", tokens: estimateTokens(len(system)), color: ctxSystemColor},
		{name: "tools", tokens: estimateTokens(len(toolsJSON)), note: fmt.Sprintf("%d definitions", len(tools)), color: ctxToolsColor},
		{name: "memory", tokens: messagesTokens(hist), note: fmt.Sprintf("%d messages from earlier tasks", len(hist)), color: ctxMemoryColor},
	}
	fixed := 0
	for _, p := range parts {
		fixed += p.tokens
	}
	if rest := last - fixed; last > 0 && rest > 0 {
		parts = append(parts, contextPart{name: "task's work", tokens: rest, note: "the rest of the last request: tool calls and results", color: ctxTaskColor})
	}
	return contextReport{model: model, window: window, last: last, parts: parts, compactAt: compactAt}
}

// contextReport gathers /context's numbers from the live session.
func (a *app) contextReport() contextReport {
	act := a.activeLLM()
	window := act.ContextWindow
	if window <= 0 && a.client != nil {
		window = a.client.FoundWindow()
	}
	compactAt := 0
	if a.cfg.Memory != "raw" && window > 0 {
		compactAt = int(float64(window) * compactThreshold(a.cfg.CompactThreshold))
		compactAt = min(compactAt, window-minCompactHeadroom)
	}
	return buildContextReport(act.Model, window, a.ag.PromptTokens(), a.ag.System(), a.ag.ToolSchemas(), a.ag.History(), max(compactAt, 0))
}

// pct is n as a share of the window, for display.
func (r contextReport) pct(n int) string {
	if r.window <= 0 {
		return ""
	}
	p := float64(n) * 100 / float64(r.window)
	if p > 0 && p < 0.1 {
		return "<0.1%"
	}
	return fmt.Sprintf("%.1f%%", p)
}

// grid is the window as ten rows of ten cells, a percent each: the parts in
// their colors, then free room, the part past the auto-compact point marked.
// nil when the window is unknown.
func (r contextReport) grid(paint func(lipgloss.Color, string) string) []string {
	if r.window <= 0 {
		return nil
	}
	const cells = 100
	var row []string
	var out []string
	used := 0
	// One cell per percent, rounded on the running total so the parts add up;
	// a part under one percent still gets a cell, so it can be seen at all.
	cum := 0
	for _, p := range r.parts {
		cum += p.tokens
		end := (cum*cells + r.window/2) / r.window
		if end <= used && p.tokens > 0 {
			end = used + 1
		}
		for ; used < min(end, cells); used++ {
			row = append(row, paint(p.color, "■"))
		}
	}
	compactCell := cells
	if r.compactAt > 0 {
		compactCell = r.compactAt * cells / r.window
	}
	for ; used < cells; used++ {
		if used >= compactCell {
			row = append(row, paint(lipgloss.Color("9"), "×"))
		} else {
			row = append(row, paint(lipgloss.Color("8"), "□"))
		}
	}
	for i := 0; i < cells; i += 10 {
		out = append(out, strings.Join(row[i:i+10], " "))
	}
	return out
}

// lines renders the report; paint colors a piece of text (identity for the
// plain REPL).
func (r contextReport) lines(paint func(lipgloss.Color, string) string) []string {
	dim := func(s string) string { return paint(lipgloss.Color("8"), s) }
	head := "context · " + r.model
	if r.window > 0 {
		head += " · window " + humanK(r.window)
	}
	out := []string{head}
	switch {
	case r.last > 0 && r.window > 0:
		out = append(out, fmt.Sprintf("last request  %s (%s) — the server's count", humanK(r.last), r.pct(r.last)))
	case r.last > 0:
		out = append(out, fmt.Sprintf("last request  %s — the server's count", humanK(r.last)))
	default:
		out = append(out, "last request  none yet")
	}
	if r.window <= 0 {
		out = append(out, dim("the window is unknown — set it in /config (context window) for a share and auto-compact"))
	}
	g := r.grid(paint)
	var legend []string
	for _, p := range r.parts {
		l := paint(p.color, "■") + " " + fmt.Sprintf("%-13s %7s", p.name, humanK(p.tokens))
		if s := r.pct(p.tokens); s != "" {
			l += fmt.Sprintf("  %6s", s)
		}
		if p.note != "" {
			l += dim("  " + p.note)
		}
		legend = append(legend, l)
	}
	if r.window > 0 {
		free := r.window - max(r.last, 0)
		if r.last == 0 {
			free = r.window
			for _, p := range r.parts {
				free -= p.tokens
			}
		}
		legend = append(legend, paint(lipgloss.Color("8"), "□")+" "+fmt.Sprintf("%-13s %7s  %6s", "free", humanK(max(free, 0)), r.pct(max(free, 0))))
		if r.compactAt > 0 {
			legend = append(legend, paint(lipgloss.Color("9"), "×")+" "+fmt.Sprintf("%-13s %7s", "auto-compact", "at "+humanK(r.compactAt))+dim("  the session is folded into a summary between tasks past this"))
		}
	}
	legend = append(legend, dim("parts are estimates (~4 characters a token); thinking isn't sent back, so it takes no room"))
	// The grid on the left, the legend beside it, as far as both go.
	for i := 0; i < max(len(g), len(legend)); i++ {
		var l string
		if i < len(g) {
			l = g[i] + "   "
		} else if len(g) > 0 {
			l = strings.Repeat(" ", 19+3)
		}
		if i < len(legend) {
			l += legend[i]
		}
		out = append(out, l)
	}
	return out
}

// plain is the report without colors, for the REPL.
func (r contextReport) plain() []string {
	return r.lines(func(_ lipgloss.Color, s string) string { return s })
}
