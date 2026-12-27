package main

import (
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"

	"github.com/ipsupport-llc/ipsupport-code/internal/llm"
)

func TestContextReportParts(t *testing.T) {
	system := strings.Repeat("s", 4000)                                                                                 // ~1000 tokens
	tools := []map[string]any{{"name": strings.Repeat("t", 3990)}}                                                      // ~1000 with the JSON around it
	hist := []llm.Message{llm.User(strings.Repeat("u", 2000)), {Role: "assistant", Content: strings.Repeat("a", 2000)}} // ~1000
	r := buildContextReport("m", 100000, 30000, system, tools, hist, 75000)
	if len(r.parts) != 4 {
		t.Fatalf("parts = %+v, want system, tools, memory and the task's work", r.parts)
	}
	for i, want := range []int{1000, 1003, 1000} {
		if got := r.parts[i].tokens; got < want-10 || got > want+10 {
			t.Errorf("%s = %d tokens, want about %d", r.parts[i].name, got, want)
		}
	}
	fixed := r.parts[0].tokens + r.parts[1].tokens + r.parts[2].tokens
	if got := r.parts[3].tokens; got != 30000-fixed {
		t.Errorf("task's work = %d, want the rest of the last request, %d", got, 30000-fixed)
	}
	out := strings.Join(r.plain(), "\n")
	t.Log("\n" + out)
	for _, want := range []string{"window 100.0k", "last request  30.0k (30.0%)", "free", "auto-compact", "at 75.0k"} {
		if !strings.Contains(out, want) {
			t.Errorf("report lacks %q", want)
		}
	}
	g := r.grid(func(_ lipgloss.Color, s string) string { return s })
	if len(g) != 10 {
		t.Fatalf("grid has %d rows, want 10", len(g))
	}
	all := strings.Join(g, " ")
	if n := strings.Count(all, "■"); n != 30 {
		t.Errorf("grid has %d used cells, want 30 (30%% of the window)", n)
	}
	if n := strings.Count(all, "×"); n != 25 {
		t.Errorf("grid marks %d cells past auto-compact, want 25", n)
	}
	// 30.6% of the window rounds to 31 cells.
	g = buildContextReport("m", 100000, 30600, system, tools, hist, 75000).grid(func(_ lipgloss.Color, s string) string { return s })
	if n := strings.Count(strings.Join(g, " "), "■"); n != 31 {
		t.Errorf("grid has %d used cells for 30.6%%, want 31", n)
	}
}

// An unknown window: no share, no grid, and a word on how to set it.
func TestContextReportUnknownWindow(t *testing.T) {
	r := buildContextReport("m", 0, 5000, "sys", nil, nil, 0)
	out := strings.Join(r.plain(), "\n")
	t.Log("\n" + out)
	if strings.Contains(out, "%") || strings.Contains(out, "■ ■") {
		t.Errorf("a share or a grid with no window:\n%s", out)
	}
	if !strings.Contains(out, "the window is unknown") {
		t.Errorf("no word about the unknown window:\n%s", out)
	}
}

// Before any request there is no task's work, and free room is the window
// less what every request will carry.
func TestContextReportBeforeARequest(t *testing.T) {
	r := buildContextReport("m", 10000, 0, strings.Repeat("s", 4000), nil, nil, 7500)
	for _, p := range r.parts {
		if p.name == "task's work" {
			t.Fatal("task's work shown before any request")
		}
	}
	out := strings.Join(r.plain(), "\n")
	if !strings.Contains(out, "last request  none yet") {
		t.Errorf("report:\n%s", out)
	}
}
