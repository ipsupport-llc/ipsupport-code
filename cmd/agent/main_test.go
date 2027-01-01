package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/ipsupport-llc/ipsupport-code/internal/agent"
	"github.com/ipsupport-llc/ipsupport-code/internal/config"
	"github.com/ipsupport-llc/ipsupport-code/internal/filelock"
	"github.com/ipsupport-llc/ipsupport-code/internal/knowledge"
	"github.com/ipsupport-llc/ipsupport-code/internal/llm"
	"github.com/ipsupport-llc/ipsupport-code/internal/mcp"
	"github.com/ipsupport-llc/ipsupport-code/internal/policy"
	kbreflect "github.com/ipsupport-llc/ipsupport-code/internal/reflect"
	"github.com/ipsupport-llc/ipsupport-code/internal/risk"
	"github.com/ipsupport-llc/ipsupport-code/internal/sandbox"
	"github.com/ipsupport-llc/ipsupport-code/internal/skill"
	"github.com/ipsupport-llc/ipsupport-code/internal/textutil"
	"github.com/ipsupport-llc/ipsupport-code/internal/tool"
	"github.com/ipsupport-llc/ipsupport-code/internal/usage"
)

func TestSplitCommand(t *testing.T) {
	cmd, rest := splitCommand("/loop 3 do the thing")
	if cmd != "/loop" || rest != "3 do the thing" {
		t.Errorf("splitCommand = %q,%q", cmd, rest)
	}
	// Empty/whitespace must not panic (regression: /usage and /ai key crashed).
	for _, in := range []string{"", "   ", "\t"} {
		if c, r := splitCommand(in); c != "" || r != "" {
			t.Errorf("splitCommand(%q) = %q,%q, want empty", in, c, r)
		}
	}
	// usageManage("") must show the report, not crash.
	a := &app{cfg: config.Default()}
	if _, handled := a.usageManage(""); handled {
		t.Error("usageManage(\"\") should not be handled as a subcommand (no panic, shows report)")
	}
}

func TestFreshnessNoticeSkippedWhenUpdateCheckOff(t *testing.T) {
	// With the check disabled, freshnessNotice must return "" before any network
	// call — independent of Offline. (An enabled dev build also returns "", so we
	// assert the disabled path via the guard, not the network.)
	a := &app{cfg: config.Config{UpdateCheck: false}}
	if got := a.freshnessNotice(context.Background()); got != "" {
		t.Errorf("freshnessNotice with update_check off = %q, want empty", got)
	}
}

// A background job that finishes MID-task reaches the model on its next step via
// the beforeTurn hook (not only at the next task boundary), lands in durable
// history, and isn't re-delivered by the task-boundary path.
func TestBeforeTurnDeliversFinishedJob(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}

	a.jobs = append(a.jobs, &job{id: 1, profile: "codex", task: "fix the repo", done: true, ok: true, result: "codex report: patched"})
	a.addBtw("also check the tests") // a steer goes through its own hook, not this one

	before := a.ag.SessionLen()
	msgs := a.beforeTurn(a.ag)()
	if len(msgs) != 1 || !strings.Contains(msgs[0].Content, "codex report: patched") {
		t.Fatalf("beforeTurn = %v, want only the job note", msgs)
	}
	if a.btwPending() != 1 {
		t.Fatal("beforeTurn took the steer — it would reach the model unannounced")
	}

	// History is the agent's to write once the run ends (see Run): written here,
	// mid-task, the note landed ahead of the task it arrived during.
	if a.ag.SessionLen() != before {
		t.Fatalf("beforeTurn wrote the job note into history mid-task")
	}

	// The task-boundary path must not re-deliver an already-delivered job.
	a.injectJobResults()
	if a.ag.SessionLen() != before {
		t.Error("injectJobResults re-delivered a job already drained by beforeTurn")
	}
	if got := a.drainJobResults(a.ag); got != nil {
		t.Errorf("drainJobResults re-delivered: %v", got)
	}
}

// A job result handed to a run that is then force-detached never reaches
// history: the wedged run never ends, so it never keeps the note. The fresh
// agent has to get it, or the report is lost for good.
func TestForceDetachRequeuesJobResultsTheRunTook(t *testing.T) {
	a := wiredApp(t)
	a.jobs = append(a.jobs, &job{id: 1, profile: "codex", task: "fix the repo", done: true, ok: true, result: "codex report: patched"})
	old := a.ag
	if got := a.drainJobResults(old); len(got) != 1 {
		t.Fatalf("drain = %v, want the job note", got)
	}
	m := &tuiModel{app: a, ctx: context.Background(), bridge: newBridge(), input: textarea.New(), spin: spinner.New(), state: stRunning}
	m.cancel = func() {}
	m.forceDetach()
	// The wedged run reaching its next drain after the detach takes nothing:
	// the requeued result belongs to the fresh agent.
	if got := a.drainJobResults(old); got != nil {
		t.Fatalf("the detached run took %v after the requeue", got)
	}
	a.injectJobResults() // the fresh agent's next task
	if h := a.ag.History(); len(h) == 0 || !strings.Contains(h[len(h)-1].Content, "codex report: patched") {
		t.Errorf("after force-detach the job report never reached the fresh agent: %v", h)
	}
}

func TestLineTap(t *testing.T) {
	var got []string
	tap := &lineTap{onLine: func(s string) { got = append(got, s) }}
	// A partial line spanning two writes joins; blank lines are skipped; each
	// complete line is trimmed.
	tap.Write([]byte("hello\nwor"))
	tap.Write([]byte("ld\n\n  spaced  \n"))
	tap.Write([]byte("no newline yet")) // buffered, not emitted
	want := []string{"hello", "world", "spaced"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("lineTap emitted %v, want %v", got, want)
	}
}

func TestJobsShowsLiveProgress(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	a.jobs = append(a.jobs, &job{id: 1, profile: "codex", task: "fix the repo", started: time.Now()})

	a.setJobProgress(1, "applying patch to foo.go")
	list := strings.Join(a.jobsCommand(""), "\n")
	if !strings.Contains(list, "↳ applying patch to foo.go") || !strings.Contains(list, "running") {
		t.Fatalf("/jobs missing live progress line:\n%s", list)
	}
}

// The give-up paths (stuck-stop, step-exhaustion) emit "judge" with done=false
// and a missing gap when the judge found real work still outstanding — before
// this, the "judge" case only ever rendered a confirmed done=true, so a give-up
// run's verdict was invisible on screen.
func TestJudgeRenderShowsNotDoneWithMissingGap(t *testing.T) {
	m := &tuiModel{width: 60}
	lines := m.renderEvent(uiEvent{kind: "judge", fields: map[string]any{
		"done": false, "missing": "needs step two"}})
	joined := stripAnsi(strings.Join(lines, " "))
	if !strings.Contains(joined, "needs step two") {
		t.Errorf("missing gap not rendered:\n%v", lines)
	}
}

// Reported live: from the TUI, the isolated judge call looked identical to
// the main model still "thinking" — nothing distinguished them on screen.
// It also says how the run got there — done, stopped, or given up — since
// those read the same in one dim grey line.
func TestJudgingRenderShowsALiveIndicator(t *testing.T) {
	m := &tuiModel{width: 60}
	for why, want := range map[string]string{
		"done":            "says it's done (called done)",
		"stopped":         "stopped without calling done",
		"stuck_stop":      "got stuck",
		"step_exhaustion": "out of steps",
		"turn_failed":     "reply failed",
		"":                "judge checking the goal",
	} {
		joined := stripAnsi(strings.Join(m.renderEvent(uiEvent{kind: "judging", fields: map[string]any{"why": why}}), " "))
		if !strings.Contains(joined, want) || !strings.Contains(joined, "⚖ judge checking") {
			t.Errorf("why %q: rendered %q, want %q", why, joined, want)
		}
	}
}

// While the judge is asked, the status line says so instead of "thinking…".
func TestStatusLineSaysTheJudgeIsChecking(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	m := &tuiModel{app: a, ctx: context.Background(), bridge: newBridge(),
		state: stIdle, input: textarea.New(), spin: spinner.New()}
	model, _ := m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})
	m = model.(*tuiModel)
	m.state, m.taskStart = stRunning, time.Now()
	if s := stripAnsi(m.View()); !strings.Contains(s, "· thinking… (") {
		t.Fatalf("status before the judge:\n%s", s)
	}
	m.Update(eventMsg(uiEvent{kind: "judging", fields: map[string]any{"why": "done"}}))
	if s := stripAnsi(m.View()); !strings.Contains(s, "· ⚖ judge checking the goal… (") {
		t.Errorf("status while judging does not say so:\n%s", s)
	}
	// A transport retry or a sub-agent's own step is not the verdict.
	m.Update(eventMsg(uiEvent{kind: "retry", fields: map[string]any{"attempt": 1, "wait_ms": 0}}))
	m.Update(eventMsg(uiEvent{kind: "tool_call", fields: map[string]any{"agent": "sub1", "tool": "file"}}))
	m.retry = nil
	if s := stripAnsi(m.View()); !strings.Contains(s, "· ⚖ judge checking the goal… (") {
		t.Errorf("a retry or a sub-agent's step cleared the judging status:\n%s", s)
	}
	for _, after := range []uiEvent{
		{kind: "judge", fields: map[string]any{"done": true}},
		{kind: "continue", fields: map[string]any{"return": 1, "of": 3}},
		{kind: "final", fields: map[string]any{"text": "ok"}},
	} {
		m.Update(eventMsg(uiEvent{kind: "judging", fields: map[string]any{"why": "done"}}))
		m.Update(eventMsg(after))
		if s := stripAnsi(m.View()); strings.Contains(s, "· ⚖ judge checking the goal… (") {
			t.Errorf("status after %q still says judging:\n%s", after.kind, s)
		}
	}
}

// A push shows the judge's whole gap and what the model was told — not a
// 60-character clip of the gap and nothing else.
func TestAPushShowsTheGapAndWhatTheModelWasTold(t *testing.T) {
	m := &tuiModel{width: 100}
	gap := "the /health endpoint has no test, and README still documents the old /status route at the end"
	sent := "keep going now\n\nStill missing: " + gap + "\n\nGOAL: ship it"
	joined := stripAnsi(strings.Join(m.renderEvent(uiEvent{kind: "continue", fields: map[string]any{
		"return": 1, "of": 3, "missing": gap, "told": sent}}), " "))
	joined = strings.Join(strings.Fields(joined), " ")
	if strings.Contains(joined, "ship it") {
		t.Errorf("the re-fed goal was repeated on screen: %q", joined)
	}
	for _, want := range []string{"pushing on (1/3)", gap, "told the model: keep going now (then what's missing and the goal again)"} {
		if !strings.Contains(joined, want) {
			t.Errorf("continue rendered %q, missing %q", joined, want)
		}
	}
	nudge := stripAnsi(strings.Join(m.renderEvent(uiEvent{kind: "nudge", fields: map[string]any{"idle": true, "told": "do the next step"}}), " "))
	if !strings.Contains(nudge, "did nothing this turn") || !strings.Contains(nudge, "told the model: do the next step") {
		t.Errorf("idle nudge rendered %q", nudge)
	}
	// Each wrapped line fits the screen, narrow ones included (the header is
	// one line, as every event's is, and the log wraps it).
	for _, w := range []int{24, 30, 60, 100} {
		m := &tuiModel{width: w}
		for _, l := range m.renderEvent(uiEvent{kind: "continue", fields: map[string]any{"return": 1, "of": 3, "missing": gap, "told": sent}})[1:] {
			if lw := lipgloss.Width(l); lw > w {
				t.Errorf("width %d: line is %d wide: %q", w, lw, stripAnsi(l))
			}
		}
	}
}

func TestSubagentRenderShowsFullTask(t *testing.T) {
	m := &tuiModel{width: 60}
	task := "Fix ALL issues identified in the code review of the notecli repository and then open a pull request"
	lines := m.renderEvent(uiEvent{kind: "subagent", fields: map[string]any{
		"profile": "codex", "model": "codex", "dir": "/x/notecli", "task": task}})
	if len(lines) < 2 {
		t.Fatalf("expected the head line + wrapped task, got %v", lines)
	}
	norm := strings.Join(strings.Fields(stripAnsi(strings.Join(lines, " "))), " ")
	if !strings.Contains(norm, task) { // the whole task survives, wrapped not clipped
		t.Errorf("full task not shown:\n%s", norm)
	}
}

func TestBackgroundJobStreamsProgress(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.Agents = map[string]config.AgentProfile{
		"streamer": {Kind: "external", Command: "sh", Args: []string{"-c", "echo working on it; sleep 0.1"}, Timeout: 30},
	}
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	if _, err := a.spawnAgentBackground(context.Background(), "streamer", "do stuff", ""); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200 && a.jobsPending() > 0; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	a.jobMu.Lock()
	last := a.jobs[0].lastLine
	a.jobMu.Unlock()
	if !strings.Contains(last, "working on it") { // the tapped line reached the job
		t.Errorf("job lastLine = %q, want the streamed output", last)
	}
}

// A wedged task (a request that ignored cancellation, e.g. after the laptop
// slept) must not hold the UI hostage: a second esc force-detaches — the UI goes
// idle immediately on a FRESH agent, the epoch is bumped, and the abandoned run's
// late taskDoneMsg is ignored (no state shared with the new agent).
func TestForceDetachFreesTheUI(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	m := &tuiModel{app: a, state: stRunning, taskCancelled: true, cancel: func() {}, input: textarea.New()}
	m.epoch = a.taskEpoch.Add(1) // pretend a task is running at this epoch
	oldAgent, oldEpoch := a.ag, m.epoch

	m.forceDetach()

	if m.state != stIdle || m.cancel != nil {
		t.Fatalf("after force-detach: state=%v cancel==nil=%v (want idle, nil)", m.state, m.cancel == nil)
	}
	if a.ag == oldAgent {
		t.Error("agent was not swapped for a fresh one")
	}
	if m.epoch == oldEpoch || a.taskEpoch.Load() == oldEpoch {
		t.Error("epoch was not bumped to orphan the wedged run")
	}
	// The abandoned goroutine finally lands with its stale epoch — must be ignored.
	m.Update(taskDoneMsg{epoch: oldEpoch})
	if m.state != stIdle {
		t.Error("a stale (orphaned) taskDoneMsg disturbed the idle UI")
	}
}

// A slow /compact left running in the background (the user started a new task,
// or force-detached, while it was still folding the session) must not clobber
// whatever newer state the UI has moved on to when it finally lands late — its
// epoch is stale, mirroring taskDoneMsg's own guard.
func TestStaleCompactDoneMsgIgnored(t *testing.T) {
	m := &tuiModel{state: stRunning, cancel: func() {}, input: textarea.New()}
	m.epoch = 2 // the UI has since moved on to a new run

	m.Update(compactDoneMsg{n: 0, epoch: 1}) // the old compaction's message, stale

	if m.state != stRunning {
		t.Error("a stale compactDoneMsg disturbed the running UI")
	}
	if m.cancel == nil {
		t.Error("a stale compactDoneMsg cleared the current run's cancel func")
	}
}

// A /skills install left running in the background (a new task started, or a
// force-detach happened, while the install goroutine was still hitting the
// network) must not clobber whatever newer state the UI has moved on to when
// it finally lands late — its epoch is stale, mirroring compactDoneMsg's own
// guard.
func TestStaleSkillsMsgIgnored(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	oldAgent := a.ag
	m := &tuiModel{app: a, state: stRunning, cancel: func() {}, input: textarea.New()}
	m.epoch = 2 // a new task has since started at this epoch

	m.Update(skillsMsg{names: []string{"some-skill"}, epoch: 1}) // the old install's message, stale

	if m.state != stRunning {
		t.Error("a stale skillsMsg disturbed the running UI")
	}
	if m.cancel == nil {
		t.Error("a stale skillsMsg cleared the new task's cancel func")
	}
	if a.ag != oldAgent {
		t.Error("a stale skillsMsg triggered a re-wire on top of the newer run")
	}
	if len(m.history) != 0 {
		t.Error("a stale skillsMsg polluted the log")
	}
}

func TestAsideDrainsOnce(t *testing.T) {
	a := &app{}
	if a.addAside("  "); len(a.pendingAside) != 0 {
		t.Error("blank aside should be ignored")
	}
	a.addAside("what's the coverage?")
	a.addAside("which framework?")
	got := a.drainAsides()
	if len(got) != 2 || got[0] != "what's the coverage?" {
		t.Fatalf("drainAsides = %v, want the 2 queued questions", got)
	}
	if a.drainAsides() != nil {
		t.Error("asides should drain once, then be empty")
	}
}

func TestRedirectLogToFile(t *testing.T) {
	setHome(t, t.TempDir())
	prev := slog.Default()
	defer slog.SetDefault(prev)

	ws := t.TempDir()
	closeLog := redirectLogToFile(ws, "")
	if closeLog == nil {
		t.Fatal("redirectLogToFile returned nil (couldn't open the log file)")
	}
	slog.Warn("retry test", "attempt", 1)
	closeLog()

	data, err := os.ReadFile(config.LogPathFor(ws, ""))
	if err != nil {
		t.Fatalf("log file not written: %v", err)
	}
	if !strings.Contains(string(data), "retry test") {
		t.Errorf("warning didn't reach the log file:\n%s", data)
	}
}

func TestAskYN(t *testing.T) {
	ask := func(input string, defYes bool) bool {
		return askYN(bufio.NewReader(strings.NewReader(input)), "q", defYes)
	}
	if !ask("\n", true) {
		t.Error("blank input should keep defYes=true")
	}
	if ask("\n", false) {
		t.Error("blank input should keep defYes=false")
	}
	if !ask("y\n", false) || !ask("Y\n", false) || !ask("yes\n", false) {
		t.Error("y/Y/yes should be true regardless of default")
	}
	if ask("n\n", true) || ask("no\n", true) {
		t.Error("n/no should be false regardless of default")
	}
	// Unreadable input (EOF, e.g. piped/closed stdin) keeps the default rather
	// than erroring — setup must not crash on a non-interactive invocation.
	if !ask("", true) {
		t.Error("EOF should keep defYes=true")
	}
}

// A machine with no local model server: answering "n" routes to picking a
// built-in cloud provider and saves ITS key/model — not a Server URL prompt
// that doesn't apply (the operator's exact complaint: "локальной модели тут
// нет и не будет").
func TestInitCloudProviderPath(t *testing.T) {
	setHome(t, t.TempDir())
	reader := bufio.NewReader(strings.NewReader("grok\nxai-testkey\ngrok-2-latest\n"))
	initCloudProvider(reader, config.Default())

	cfg, err := config.Load(t.TempDir()) // a fresh, unrelated workspace
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Provider != "grok" {
		t.Fatalf("provider = %q, want grok", cfg.Provider)
	}
	l, ok := config.ResolveProvider(cfg, "grok")
	if !ok {
		t.Fatal("grok provider did not resolve")
	}
	if l.APIKey != "xai-testkey" || l.Model != "grok-2-latest" {
		t.Errorf("resolved = %+v, want key/model from setup", l)
	}
	if l.BaseURL != "https://api.x.ai/v1" {
		t.Errorf("resolved BaseURL = %q, want the grok template's — NOT localhost", l.BaseURL)
	}
}

// A name that ISN'T a built-in template is a CUSTOM OpenAI-compatible endpoint
// (a self-hosted gateway, LiteLLM, a proxy…) — setup additionally asks for its
// Base URL, exactly mirroring the runtime rule `/ai add` already applies.
// This is the operator's actual bug: picking the "openai" TEMPLATE silently
// pinned the real api.openai.com with no chance to point it at their own
// gateway; typing any other name now gets asked for a URL instead of guessing.
func TestInitCloudProviderCustomEndpoint(t *testing.T) {
	setHome(t, t.TempDir())
	reader := bufio.NewReader(strings.NewReader("mygateway\nhttps://airllm.example.com/v1\nair_prod_key\ncoding\n"))
	initCloudProvider(reader, config.Default())

	cfg, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Provider != "mygateway" {
		t.Fatalf("provider = %q, want mygateway", cfg.Provider)
	}
	l, ok := config.ResolveProvider(cfg, "mygateway")
	if !ok {
		t.Fatal("mygateway did not resolve")
	}
	if l.BaseURL != "https://airllm.example.com/v1" {
		t.Errorf("BaseURL = %q, want the custom gateway URL — NOT api.openai.com", l.BaseURL)
	}
	if l.APIKey != "air_prod_key" || l.Model != "coding" {
		t.Errorf("resolved = %+v, want the entered key/model", l)
	}
}

// A KNOWN template name (e.g. "openai") is never treated as custom — it must
// keep pointing at the real vendor endpoint, with no Base URL prompt at all.
func TestInitCloudProviderTemplateStaysPinned(t *testing.T) {
	setHome(t, t.TempDir())
	reader := bufio.NewReader(strings.NewReader("openai\nsk-real\ngpt-4o-mini\n"))
	initCloudProvider(reader, config.Default())

	cfg, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	l, ok := config.ResolveProvider(cfg, "openai")
	if !ok || l.BaseURL != "https://api.openai.com/v1" {
		t.Fatalf("openai template BaseURL = %+v, ok=%v — must stay the real endpoint", l, ok)
	}
}

// "local" is reserved for the local-model slot — typing it here (confusion
// about which setup branch to use) must not create a broken "local" provider
// entry; it falls back to the default cloud provider instead.
func TestInitCloudProviderRejectsLocalAsCustomName(t *testing.T) {
	setHome(t, t.TempDir())
	reader := bufio.NewReader(strings.NewReader("local\nsk-x\ngpt-4o-mini\n"))
	initCloudProvider(reader, config.Default())

	cfg, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Provider != "openai" {
		t.Fatalf("provider = %q, want the openai fallback (not a broken 'local' entry)", cfg.Provider)
	}
}

// An already-configured cloud provider (re-running -init) is picked up as the
// default, and any existing key/model prefill — not silently discarded.
func TestInitCloudProviderPrefillsFromExisting(t *testing.T) {
	setHome(t, t.TempDir())
	def := config.Default()
	def.Provider = "openai"
	def.Providers = map[string]config.LLM{"openai": {APIKey: "sk-old", Model: "gpt-4o"}}

	reader := bufio.NewReader(strings.NewReader("\n\n\n")) // accept every default
	initCloudProvider(reader, def)

	cfg, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	l, ok := config.ResolveProvider(cfg, "openai")
	if !ok || l.APIKey != "sk-old" || l.Model != "gpt-4o" {
		t.Errorf("existing key/model not preserved as defaults: %+v, ok=%v", l, ok)
	}
}

// The "have a local model?" gate defaults to Yes for a brand-new install (the
// existing behavior, unchanged) but to No once a cloud provider is already
// configured — so re-running -init doesn't flip someone back to the local
// prompt they don't use.
func TestMaybeInitDefaultsFollowExistingProvider(t *testing.T) {
	setHome(t, t.TempDir())
	// Fresh (no config yet): defaults to the local-model path — answering blank
	// keeps it local and prompts for Server URL/model (unchanged behavior).
	reader := bufio.NewReader(strings.NewReader("\n\n\nqwen-test\n"))
	maybeInit(reader, true)
	cfg, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Provider != "" && cfg.Provider != "local" { // both mean "local" (see isLocal())
		t.Errorf("fresh install defaulted away from local: provider=%q", cfg.Provider)
	}
	if cfg.LLM.Model != "qwen-test" {
		t.Errorf("local model not saved: %+v", cfg.LLM)
	}
}

// Re-running setup and explicitly choosing the local-model path must switch
// the ACTIVE provider back to "local" — not just save the connection while
// leaving a previously configured cloud provider active. Concrete bug: cfg
// was on "openai" (a prior setup run or /ai openai); the operator reruns
// setup and picks local — the connection saves fine, but Provider stayed
// "openai", so the app kept using the OLD cloud provider afterward.
func TestInitLocalModelSwitchesActiveProvider(t *testing.T) {
	setHome(t, t.TempDir())
	// A prior setup run (or /ai openai) already persisted "openai" as the active
	// provider on disk — this is the state the wizard reruns against.
	providers := map[string]config.LLM{"openai": {APIKey: "sk-old", Model: "gpt-4o"}}
	if err := config.SaveProviders("openai", providers); err != nil {
		t.Fatal(err)
	}
	def, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if def.Provider != "openai" {
		t.Fatalf("setup precondition: provider = %q, want openai", def.Provider)
	}

	reader := bufio.NewReader(strings.NewReader("\n\nqwen-test\n")) // accept URL/key defaults, name the model
	initLocalModel(reader, def)

	cfg, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Provider != "local" {
		t.Fatalf("provider = %q, want local", cfg.Provider)
	}
	if cfg.LLM.Model != "qwen-test" {
		t.Errorf("local model not saved: %+v", cfg.LLM)
	}
}

// fakeLocalServer answers /v1/models like a local OpenAI-compatible server;
// down returns the URL of one that is no longer listening.
func fakeLocalServer(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":"qwen-test"}]}`)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/v1"
}

func downLocalServer(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	return srv.URL + "/v1"
}

func withLocalServers(t *testing.T, servers ...struct{ name, url string }) {
	t.Helper()
	saved := localServers
	localServers = servers
	t.Cleanup(func() { localServers = saved })
}

// Setup looks for a running local server itself — LLMTray first, since it is
// ours and doesn't listen on the built-in default (LM Studio's :1234).
func TestDetectLocalServerPrefersListOrder(t *testing.T) {
	tray, studio, down := fakeLocalServer(t), fakeLocalServer(t), downLocalServer(t)
	ctx := context.Background()

	withLocalServers(t, struct{ name, url string }{"LLMTray", tray}, struct{ name, url string }{"LM Studio", studio})
	if name, url, ok := detectLocalServer(ctx); !ok || name != "LLMTray" || url != tray {
		t.Errorf("both up = %q %q %v, want LLMTray first", name, url, ok)
	}

	withLocalServers(t, struct{ name, url string }{"LLMTray", down}, struct{ name, url string }{"LM Studio", studio})
	if name, _, ok := detectLocalServer(ctx); !ok || name != "LM Studio" {
		t.Errorf("only LM Studio up = %q %v, want LM Studio", name, ok)
	}

	withLocalServers(t, struct{ name, url string }{"LLMTray", down})
	if _, _, ok := detectLocalServer(ctx); ok {
		t.Error("nothing up, yet a server was reported")
	}
}

// A fresh install that presses Enter at "Server URL" gets the server that is
// actually running — the case that failed for a Mac user with LLMTray.
func TestInitLocalModelOffersDetectedServer(t *testing.T) {
	setHome(t, t.TempDir())
	tray := fakeLocalServer(t)
	withLocalServers(t, struct{ name, url string }{"LLMTray", tray})

	initLocalModel(bufio.NewReader(strings.NewReader("\n\nqwen-test\n")), config.Default())

	cfg, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LLM.BaseURL != tray {
		t.Errorf("saved base_url = %q, want the detected %q", cfg.LLM.BaseURL, tray)
	}
}

// A URL the user already configured is theirs: re-running setup offers it
// again, even with another server up.
func TestInitLocalModelKeepsConfiguredURL(t *testing.T) {
	setHome(t, t.TempDir())
	withLocalServers(t, struct{ name, url string }{"LLMTray", fakeLocalServer(t)})
	def := config.Default()
	def.LLM.BaseURL = "http://gpu-box:9000/v1"

	initLocalModel(bufio.NewReader(strings.NewReader("\n\nqwen-test\n")), def)

	cfg, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LLM.BaseURL != "http://gpu-box:9000/v1" {
		t.Errorf("saved base_url = %q, want the configured one kept", cfg.LLM.BaseURL)
	}
}

func TestParseLoop(t *testing.T) {
	// interval + task, no count cap
	if iv, max, g, ok := parseLoop("5m build it"); !ok || iv != 5*time.Minute || max != 0 || g != "build it" {
		t.Errorf("parseLoop(5m build it) = %v,%d,%q,%v", iv, max, g, ok)
	}
	// interval + xN count cap
	if iv, max, g, ok := parseLoop("30s x10 tail the log"); !ok || iv != 30*time.Second || max != 10 || g != "tail the log" {
		t.Errorf("parseLoop(30s x10 …) = %v,%d,%q,%v", iv, max, g, ok)
	}
	// a bare number is NOT a valid interval anymore → not ok
	if _, _, _, ok := parseLoop("5 build it"); ok {
		t.Error("parseLoop should reject a bare count without a duration interval")
	}
	// missing task or interval → not ok
	if _, _, _, ok := parseLoop("5m"); ok {
		t.Error("parseLoop with no task should be !ok")
	}
	if _, _, _, ok := parseLoop(""); ok {
		t.Error("parseLoop empty should be !ok")
	}
}

func TestLongestCommonPrefix(t *testing.T) {
	if got := longestCommonPrefix([]string{"/color", "/compact"}); got != "/co" {
		t.Errorf("lcp = %q, want /co", got)
	}
	if got := longestCommonPrefix([]string{"/help"}); got != "/help" {
		t.Errorf("lcp single = %q", got)
	}
}

func TestTabCompletesSingleMatch(t *testing.T) {
	m := &tuiModel{input: textarea.New()}
	m.input.SetValue("/comp")
	m.completeCommand()
	if m.input.Value() != "/compact " {
		t.Errorf("completed to %q, want '/compact '", m.input.Value())
	}
}

func TestTabCompletesArgument(t *testing.T) {
	// /ai completes only providers that are actually configured (key set) + local.
	// Clear provider env keys so the test doesn't pick up the host's, then
	// configure only grok via a preset.
	for _, env := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "XAI_API_KEY", "GROQ_API_KEY", "OPENROUTER_API_KEY", "ZAI_API_KEY"} {
		t.Setenv(env, "")
	}
	m := &tuiModel{input: textarea.New(), app: &app{
		cfg: config.Config{Providers: map[string]config.LLM{"grok": {APIKey: "x"}}},
	}}

	m.input.SetValue("/ai l") // only "local" matches
	m.completeCommand()
	if m.input.Value() != "/ai local" {
		t.Errorf("completed to %q, want '/ai local'", m.input.Value())
	}
	// Only grok is configured, so "/ai g" completes straight to grok — groq is
	// NOT offered (no key), so it isn't ambiguous.
	m.input.SetValue("/ai g")
	m.completeCommand()
	if m.input.Value() != "/ai grok" {
		t.Errorf("completed to %q, want '/ai grok' (only configured provider)", m.input.Value())
	}
}

func TestConfigPanelNav(t *testing.T) {
	m := &tuiModel{app: &app{cfg: config.Default()}}
	m.openConfig()
	if m.state != stConfig || m.cfgCursor != 0 {
		t.Fatalf("openConfig: state=%v cursor=%d", m.state, m.cfgCursor)
	}
	n := len(cfgKeys())
	m.configMove(-1) // wrap to last
	if m.cfgCursor != n-1 {
		t.Errorf("configMove(-1) = %d, want %d (wrap)", m.cfgCursor, n-1)
	}
	m.configMove(1) // wrap back to first
	if m.cfgCursor != 0 {
		t.Errorf("configMove(1) = %d, want 0 (wrap)", m.cfgCursor)
	}
	// row views are non-empty for every selectable key
	for _, k := range cfgKeys() {
		if l, _, h := m.configRowView(k); l == "" || h == "" {
			t.Errorf("configRowView(%q) label/hint empty: %q/%q", k, l, h)
		}
	}
}

// The memory/compact_threshold rows exist so this is reachable without the
// CLI: toggle summary⇄raw, cycle the compact threshold through presets, and
// persist each change (mirrors how offline/timeout already work).
func TestConfigPanelMemoryToggleAndCompactThresholdCycle(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // SaveMemory/SaveCompactThreshold write the global config
	m := &tuiModel{state: stConfig, app: &app{cfg: config.Default(), workspace: t.TempDir()}}
	cursorFor := func(key string) int {
		for i, k := range cfgKeys() {
			if k == key {
				return i
			}
		}
		t.Fatalf("no %q row in the config panel", key)
		return -1
	}

	m.cfgCursor = cursorFor("memory")
	if m.app.cfg.Memory != "" {
		t.Fatalf("default memory = %q, want empty (summary)", m.app.cfg.Memory)
	}
	m.configActivate()
	if m.app.cfg.Memory != "raw" {
		t.Errorf("after toggle, memory = %q, want raw", m.app.cfg.Memory)
	}
	m.configActivate()
	if m.app.cfg.Memory != "full" {
		t.Errorf("after the second toggle, memory = %q, want full", m.app.cfg.Memory)
	}
	m.configActivate()
	if m.app.cfg.Memory != "" {
		t.Errorf("third toggle should go back to summary (empty), got %q", m.app.cfg.Memory)
	}

	m.cfgCursor = cursorFor("compact_threshold")
	if got := compactThreshold(m.app.cfg.CompactThreshold); got != autoCompactRatio {
		t.Fatalf("default compact_threshold resolves to %v, want the built-in default %v", got, autoCompactRatio)
	}
	m.configActivate() // 0.75 (resolved default) → next preset, 0.85
	if m.app.cfg.CompactThreshold != 0.85 {
		t.Errorf("after cycling from the default, compact_threshold = %v, want 0.85", m.app.cfg.CompactThreshold)
	}
}

// The repetition detectors are on by default everywhere but must be
// toggleable per-connection from /config — e.g. off for a trusted, capable
// hosted provider (Claude, OpenAI), on for a local model prone to looping.
func TestConfigPanelLoopDetectionToggle(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // SaveGlobal writes the global config
	m := &tuiModel{state: stConfig, app: &app{cfg: config.Default(), workspace: t.TempDir()}}
	cursorFor := func(key string) int {
		for i, k := range cfgKeys() {
			if k == key {
				return i
			}
		}
		t.Fatalf("no %q row in the config panel", key)
		return -1
	}

	m.cfgCursor = cursorFor("loop_detection")
	if m.app.cfg.LLM.DisableLoopDetection {
		t.Fatal("default DisableLoopDetection = true, want false (on by default)")
	}
	m.configActivate()
	if !m.app.cfg.LLM.DisableLoopDetection {
		t.Error("after toggle, DisableLoopDetection = false, want true")
	}
	m.configActivate()
	if m.app.cfg.LLM.DisableLoopDetection {
		t.Error("second toggle should turn it back on (DisableLoopDetection=false)")
	}
}

// context_window must be settable from /config (not just by hand-editing
// config.json's raw LLM struct) — same gap temperature/top_p/idle_timeout had.
// A manual nonzero override must also mark the window as "already detected" so
// the next task's best-effort auto-detect doesn't silently clobber it; cycling
// back to 0 must un-mark it so auto-detect can run again.
func TestConfigPanelContextWindowCycle(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := &tuiModel{state: stConfig, width: 100, input: textarea.New(), app: &app{cfg: config.Default(), workspace: t.TempDir()}}
	cursorFor := func(key string) int {
		for i, k := range cfgKeys() {
			if k == key {
				return i
			}
		}
		t.Fatalf("no %q row in the config panel", key)
		return -1
	}
	// Any size, typed: the panel offered six presets, none above 128K.
	set := func(v string) {
		m.cfgCursor = cursorFor("context_window")
		m.configActivate()
		if m.cfgEdit == nil {
			t.Fatal("context window did not open its editor")
		}
		m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlU})
		m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(v)})
		m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	}

	set("200000")
	if m.app.cfg.LLM.ContextWindow != 200000 || !m.app.cfg.LLM.ContextWindowManual {
		t.Errorf("context window = %v (manual %v), want 200000 set by hand", m.app.cfg.LLM.ContextWindow, m.app.cfg.LLM.ContextWindowManual)
	}
	if !m.app.windowDetected {
		t.Error("a manual nonzero override must mark the window as already detected — otherwise the next task's auto-detect silently overwrites it")
	}
	set("abc")
	if m.cfgEdit == nil || m.cfgEdit.err == "" {
		t.Fatal("a size that is not a number must say why and stay open")
	}
	m.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
	set("0")
	if m.app.cfg.LLM.ContextWindow != 0 || m.app.windowDetected {
		t.Errorf("0 must clear the override and let auto-detect run again: %v detected=%v", m.app.cfg.LLM.ContextWindow, m.app.windowDetected)
	}

	// named (non-local) provider must persist to cfg.Providers, not cfg.LLM.
	m.app.cfg.Providers = map[string]config.LLM{"mylab": {BaseURL: "https://api.lab.co/v1"}}
	m.app.cfg.Provider = "mylab"
	set("4096")
	if m.app.cfg.Providers["mylab"].ContextWindow != 4096 {
		t.Errorf("named-provider context window = %v, want 4096", m.app.cfg.Providers["mylab"].ContextWindow)
	}
	if m.app.cfg.LLM.ContextWindow != 0 {
		t.Errorf("switching provider must not touch local's context window, still want 0, got %v", m.app.cfg.LLM.ContextWindow)
	}

	loaded, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if loaded.LLM.ContextWindow != 0 {
		t.Errorf("local context window not persisted: %v", loaded.LLM.ContextWindow)
	}
	if loaded.Providers["mylab"].ContextWindow != 4096 {
		t.Errorf("named-provider context window not persisted: %v", loaded.Providers["mylab"].ContextWindow)
	}
}

// setContextWindow must persist the "manually set" bit alongside the value
// itself (not just the in-memory windowDetected bool), and clear it back to
// false when the override is cleared to 0 (auto) — see ContextWindowManual.
func TestSetContextWindowPersistsManualFlag(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws := t.TempDir()
	a := &app{cfg: config.Default(), workspace: ws}

	if err := a.setContextWindow(4096); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load(ws)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.LLM.ContextWindowManual {
		t.Error("context_window_manual not persisted true after a manual nonzero override")
	}

	if err := a.setContextWindow(0); err != nil {
		t.Fatal(err)
	}
	loaded, err = config.Load(ws)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.LLM.ContextWindowManual {
		t.Error("context_window_manual should clear back to false when the override is cleared (0 = auto)")
	}
}

// A manual context_window override must survive a restart: windowDetected
// always starts at its Go zero-value (false) on a fresh process, so without
// seeding it from the persisted ContextWindowManual flag, build()'s startup
// auto-detect would silently overwrite the user's deliberate choice with
// whatever the server reports.
func TestManualContextWindowSurvivesRestart(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"data":[{"id":"fake-model","state":"loaded","loaded_context_length":32768,"max_context_length":131072}]}`)
	}))
	defer srv.Close()

	// Simulate a PREVIOUS run where the user manually set context_window=4096
	// via /config — setContextWindow persists ContextWindowManual alongside it.
	if err := config.SaveGlobal("", config.LLM{
		BaseURL: srv.URL + "/v1", Type: "lmstudio", Model: "fake-model",
		ContextWindow: 4096, ContextWindowManual: true,
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate a restart: a brand-new app, windowDetected back at its Go
	// zero-value before build() seeds it from the persisted flag.
	a, cleanup, err := build(t.TempDir(), "", nil, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	if a.cfg.LLM.ContextWindow != 4096 {
		t.Errorf("context window = %d, want the manual override 4096 preserved (not silently overwritten by auto-detect's 32768)", a.cfg.LLM.ContextWindow)
	}
	if !a.windowDetected {
		t.Error("windowDetected should be seeded true from the persisted manual override on startup, so a later auto-detect pass doesn't clobber it either")
	}
}

// build()'s -override plumbing (backing the CLI's -override/-skip-permissions
// flags) must apply to the in-memory cfg used for the rest of this run, and
// must never touch the config file on disk — a later plain build() with no
// overrides must load exactly what was there before.
func TestBuildAppliesOverridesInMemoryNotToFile(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws := t.TempDir()

	a, cleanup, err := build(ws, "", []string{"run.default=allow", "llm.temperature=0.7"}, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	cleanup()

	if a.cfg.Run.Default != "allow" {
		t.Errorf("run.default = %q, want allow (from -override)", a.cfg.Run.Default)
	}
	if a.cfg.LLM.Temperature != 0.7 {
		t.Errorf("llm.temperature = %v, want 0.7 (from -override)", a.cfg.LLM.Temperature)
	}
	// Reported live: -skip-permissions/-override combined with -C wiped the
	// workspace back to "" (Workspace is json:"-", so ApplyOverride's JSON
	// round trip used to drop it) — breaking the file jail root, run's cwd
	// default, and session file paths for the rest of the process.
	if a.workspace != ws {
		t.Errorf("a.workspace = %q, want %q (an -override must never touch it)", a.workspace, ws)
	}
	if a.cfg.Workspace != ws {
		t.Errorf("a.cfg.Workspace = %q, want %q (an -override must never touch it)", a.cfg.Workspace, ws)
	}

	// A fresh build with NO overrides must see the untouched defaults — proving
	// the overrides above never reached disk.
	plain, cleanup2, err := build(ws, "", nil, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup2()
	if plain.cfg.Run.Default == "allow" {
		t.Error("-override leaked to disk: a fresh build() with no overrides still sees run.default=allow")
	}
	if plain.cfg.LLM.Temperature == 0.7 {
		t.Error("-override leaked to disk: a fresh build() with no overrides still sees the overridden temperature")
	}
}

// An -override without a "key=value" shape (e.g. a bare word, or a missing
// "=") must fail loudly at startup, not silently do nothing.
func TestBuildRejectsMalformedOverride(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	_, _, err := build(t.TempDir(), "", []string{"not-a-key-value-pair"}, false, bufio.NewReader(strings.NewReader("")), "")
	if err == nil {
		t.Error("want an error for a malformed -override, got nil")
	}
}

// max_steps/max_history must be settable from /config as an explicit override
// on top of auto-scaling (0 = auto), and must persist and survive a reload —
// same conventions as the other numeric /config rows, but as top-level
// settings (not per-connection), so no local-vs-named-provider split applies.
func TestConfigPanelMaxStepsAndMaxHistoryCycle(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := &tuiModel{state: stConfig, app: &app{cfg: config.Default(), workspace: t.TempDir()}}
	cursorFor := func(key string) int {
		for i, k := range cfgKeys() {
			if k == key {
				return i
			}
		}
		t.Fatalf("no %q row in the config panel", key)
		return -1
	}

	m.cfgCursor = cursorFor("max_steps")
	if m.app.cfg.GoalMaxSteps != 0 {
		t.Fatalf("default GoalMaxSteps = %v, want 0 (auto-scale)", m.app.cfg.GoalMaxSteps)
	}
	m.configActivate() // 0 → 40
	if m.app.cfg.GoalMaxSteps != 40 {
		t.Errorf("after one cycle, GoalMaxSteps = %v, want 40", m.app.cfg.GoalMaxSteps)
	}

	m.cfgCursor = cursorFor("max_history")
	if m.app.cfg.MaxHistory != 0 {
		t.Fatalf("default MaxHistory = %v, want 0 (auto-scale)", m.app.cfg.MaxHistory)
	}
	m.configActivate() // 0 → 16
	m.configActivate() // 16 → 32
	if m.app.cfg.MaxHistory != 32 {
		t.Errorf("after two cycles, MaxHistory = %v, want 32", m.app.cfg.MaxHistory)
	}

	// The row shows the cap in force: one below a question and its answer is
	// raised, and the row says so instead of showing what can't take effect.
	m.app.cfg.MaxHistory = 1
	_ = m.app.wire()
	if _, v, _ := m.configRowView("max_history"); v != "2 (set 1)" {
		t.Errorf("max_history row = %q, want the cap in force", v)
	}

	loaded, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if loaded.GoalMaxSteps != 40 {
		t.Errorf("GoalMaxSteps not persisted: %v", loaded.GoalMaxSteps)
	}
	if loaded.MaxHistory != 32 {
		t.Errorf("MaxHistory not persisted: %v", loaded.MaxHistory)
	}
}

// The stuck/repeat-turn tolerance must be settable from /config — same
// top-level, no-local-vs-provider-split convention as max_steps/max_history —
// and persist and survive a reload.
func TestConfigPanelMaxStuckTurnsCycle(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := &tuiModel{state: stConfig, app: &app{cfg: config.Default(), workspace: t.TempDir()}}
	cursorFor := func(key string) int {
		for i, k := range cfgKeys() {
			if k == key {
				return i
			}
		}
		t.Fatalf("no %q row in the config panel", key)
		return -1
	}

	m.cfgCursor = cursorFor("max_stuck_turns")
	if m.app.cfg.MaxStuckTurns != 0 {
		t.Fatalf("default MaxStuckTurns = %v, want 0 (internal/agent's own default)", m.app.cfg.MaxStuckTurns)
	}
	for i := 0; i < 3; i++ {
		m.configActivate() // 0 → 3 → 5 → 8
	}
	if m.app.cfg.MaxStuckTurns != 8 {
		t.Errorf("after three cycles, MaxStuckTurns = %v, want 8", m.app.cfg.MaxStuckTurns)
	}

	loaded, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if loaded.MaxStuckTurns != 8 {
		t.Errorf("MaxStuckTurns not persisted: %v", loaded.MaxStuckTurns)
	}
}

func TestResolveModelArg(t *testing.T) {
	ids := []string{"openai/gpt-4o", "openai/gpt-4o-mini", "anthropic/claude-3.5-sonnet", "x-ai/grok-4.3"}
	// exact id → switch
	if set, _ := resolveModelArg(ids, "x-ai/grok-4.3"); set != "x-ai/grok-4.3" {
		t.Errorf("exact: set=%q", set)
	}
	// unique substring → switch
	if set, _ := resolveModelArg(ids, "sonnet"); set != "anthropic/claude-3.5-sonnet" {
		t.Errorf("unique substring: set=%q", set)
	}
	// ambiguous substring → list, no switch
	if set, lines := resolveModelArg(ids, "gpt-4o"); set != "" || len(lines) != 3 {
		t.Errorf("ambiguous: set=%q lines=%v (want no set, header+2 matches)", set, lines)
	}
	// no match → trust the user verbatim
	if set, _ := resolveModelArg(ids, "brand-new-model"); set != "brand-new-model" {
		t.Errorf("no match: set=%q, want verbatim", set)
	}
	// no list (offline) → verbatim
	if set, _ := resolveModelArg(nil, "whatever"); set != "whatever" {
		t.Errorf("no list: set=%q", set)
	}
}

func TestConfigCycles(t *testing.T) {
	if got := nextStr("ask", permCycle); got != "allow" {
		t.Errorf("nextStr(ask) = %q, want allow", got)
	}
	if got := nextStr("deny", permCycle); got != "ask" {
		t.Errorf("nextStr(deny) = %q, want ask (wrap)", got)
	}
	if got := nextInt(60, timeoutCycle); got != 120 {
		t.Errorf("nextInt(60) = %d, want 120", got)
	}
	if got := nextInt(600, timeoutCycle); got != 60 {
		t.Errorf("nextInt(600) = %d, want 60 (wrap)", got)
	}
	if got := nextInt(0, timeoutCycle); got != 60 {
		t.Errorf("nextInt(0=unset) = %d, want 60", got)
	}
}

func TestHighlightByExtension(t *testing.T) {
	// A .py path must drive the Python lexer (so keywords get coloured) rather
	// than relying on content guessing, which misses Python on short snippets.
	out := highlightCode("def foo():\n    return 42", "organizer/main.py")
	if !strings.Contains(out, "\x1b[") {
		t.Errorf("Python (by .py path) should be colourised, got %q", out)
	}
}

func TestRenderDiff(t *testing.T) {
	m := &tuiModel{width: 80, accent: lipgloss.Color("13")}
	diff := "--- a.txt\n+++ a.txt\n@@ -1,3 +1,3 @@\n line1\n-line2\n+LINE2\n line3\n"
	out := strings.Join(m.renderDiff("a.txt", diff), "\n")

	if !strings.Contains(out, "Update(a.txt)") {
		t.Error("missing header Update(a.txt)")
	}
	if !strings.Contains(out, "1 line added, 1 line removed") {
		t.Errorf("summary not as expected in:\n%s", out)
	}
	if !strings.Contains(out, bgGreen) || !strings.Contains(out, bgRed) {
		t.Error("missing green/red row backgrounds")
	}
}

// ctrl+t toggles a live view of the model's reasoning/thinking text while a
// task runs; it must auto-hide once the task ends rather than leaving a stale
// trace behind, and reflect whatever the client is currently streaming.
func TestThinkingPanelTogglesAndAutoHides(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"pondering the go.mod problem\"}}]}\n\n")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"}}]}\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
		fl.Flush()
	}))
	defer srv.Close()

	m := &tuiModel{state: stRunning, width: 80, accent: lipgloss.Color("13"), input: textarea.New(),
		app: &app{cfg: config.Default()}}
	m.app.client = llm.NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "fake"})

	if v := m.thinkingView(); v != nil {
		t.Errorf("thinkingView before toggling on = %v, want nil", v)
	}
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlT})
	if !m.showThinking {
		t.Fatal("ctrl+t should turn the panel on")
	}
	if v := m.thinkingView(); v == nil {
		t.Error("thinkingView after toggling on (running, no stream yet) should show a placeholder, got nil")
	}

	if _, err := m.app.client.Chat(context.Background(), []llm.Message{llm.User("hi")}, nil); err != nil {
		t.Fatal(err)
	}
	out := strings.Join(m.thinkingView(), "\n")
	if !strings.Contains(out, "pondering the go.mod problem") {
		t.Errorf("thinkingView missing the streamed reasoning text: %q", out)
	}

	// Once the task ends, the panel must disappear on its own even though the
	// toggle itself is still on (so it silently reappears for the next task).
	m.state = stIdle
	if v := m.thinkingView(); v != nil {
		t.Errorf("thinkingView after the task ended = %v, want nil (auto-hide)", v)
	}
	if !m.showThinking {
		t.Error("the ctrl+t toggle itself should persist across tasks")
	}

	m.state = stRunning
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlT})
	if m.showThinking {
		t.Error("a second ctrl+t should turn the panel back off")
	}
}

// Reported live: with a model that has no separate reasoning phase at all
// (most local models — gemma in the operator's case), the token counter kept
// climbing but the thinking panel stayed empty, unlike e.g. Open WebUI, which
// shows the answer text itself as it streams. The panel must fall back to
// plain content deltas when there's no reasoning_content/reasoning at all.
func TestThinkingPanelShowsPlainContentWhenNoReasoningPhase(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"building the plan now\"}}]}\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
		fl.Flush()
	}))
	defer srv.Close()

	m := &tuiModel{state: stRunning, width: 80, accent: lipgloss.Color("13"), input: textarea.New(),
		app: &app{cfg: config.Default()}, showThinking: true}
	m.app.client = llm.NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "fake"})

	if _, err := m.app.client.Chat(context.Background(), []llm.Message{llm.User("hi")}, nil); err != nil {
		t.Fatal(err)
	}
	out := strings.Join(m.thinkingView(), "\n")
	if !strings.Contains(out, "building the plan now") {
		t.Errorf("thinkingView with no reasoning phase = %q, want the streamed content text", out)
	}
}

// Reported live: a degenerate model looping on a single character streams one
// logical line with no newlines at all ("0000....") — without a width cap,
// that single line would flood the screen with an uncontrolled terminal wrap
// instead of the intended "peek, not a pager" panel.
func TestThinkingPanelCapsLineWidthForDegenerateOutput(t *testing.T) {
	long := strings.Repeat("0", 5000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		io.WriteString(w, fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", long))
		io.WriteString(w, "data: [DONE]\n\n")
		fl.Flush()
	}))
	defer srv.Close()

	m := &tuiModel{state: stRunning, width: 80, accent: lipgloss.Color("13"), input: textarea.New(),
		app: &app{cfg: config.Default()}, showThinking: true}
	m.app.client = llm.NewOpenAIClient(config.LLM{BaseURL: srv.URL, Model: "fake"})

	// internal/llm's own degenerate-repetition detector aborts a run like this
	// one on its own — expected here (and desirable: the real fix for this
	// class of bug). This test is specifically about the panel's width cap on
	// whatever got buffered before that abort, not about Chat's return value.
	_, _ = m.app.client.Chat(context.Background(), []llm.Message{llm.User("hi")}, nil)
	for _, line := range m.thinkingView() {
		if w := lipgloss.Width(line); w > m.width {
			t.Errorf("thinkingView line width = %d, want capped to the terminal width %d: %q", w, m.width, line)
		}
	}
}

// gofmt indents Go source with tabs. A real terminal expands a tab to its next
// tab stop (up to 8 columns), but lipgloss.Width counts it as a single column
// — so a raw tab left in a diff row that's padded to an exact terminal width
// understates how wide the row actually renders, silently overflowing past
// the intended width. On a real terminal that overflow wraps the row's
// background-filled tail onto a second, visually blank line (reported live:
// every indented added/removed line in a Go diff showed a spurious blank line
// after it, non-indented lines didn't).
func TestDiffRowsExpandTabsBeforeWidthMath(t *testing.T) {
	add := diffAddRow(1, "\tgrid := make([][]EntityType, height)", "world.go", 80)
	if strings.Contains(add, "\t") {
		t.Errorf("diffAddRow leaked a raw tab into the rendered row: %q", add)
	}
	if w := lipgloss.Width(add); w != 80 {
		t.Errorf("diffAddRow width = %d, want exactly 80 (must match what the terminal renders)", w)
	}

	del := diffDelRow(1, "\tgrid := make([][]EntityType, height)", 80)
	if strings.Contains(del, "\t") {
		t.Errorf("diffDelRow leaked a raw tab into the rendered row: %q", del)
	}
	if w := lipgloss.Width(del); w != 80 {
		t.Errorf("diffDelRow width = %d, want exactly 80 (must match what the terminal renders)", w)
	}
}

// A restored session must survive opening the TUI. newTUIModel re-wires the
// stack to install its bridge, which rebuilds the agent; if that rebuild drops
// the loaded history, every launch starts from a clean slate (the reported bug).
func TestSessionSurvivesTUILaunch(t *testing.T) {
	setHome(t, t.TempDir()) // agent state lives outside the workspace
	ws := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = ws
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: ws, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}

	hist := []llm.Message{llm.User("build a thing"), {Role: "assistant", Content: "built it"}}
	data, _ := json.Marshal(hist)
	if err := os.MkdirAll(filepath.Dir(a.statePath("session.json")), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.statePath("session.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	a.loadSession()
	if a.ag.SessionLen() != 2 {
		t.Fatalf("after loadSession SessionLen=%d, want 2", a.ag.SessionLen())
	}

	if _, err := a.newTUIModel(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := a.ag.SessionLen(); got != 2 {
		t.Errorf("session dropped when TUI launched: SessionLen=%d, want 2", got)
	}
}

func TestGoalSetPersistAndLoad(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	a := &app{workspace: ws, cfg: config.Default()}
	a.setGoal("  ship the feature  ")
	if a.goal.Text != "ship the feature" || a.goal.Status != "active" {
		t.Fatalf("setGoal stored %+v", a.goal)
	}

	// A fresh app over the same workspace recovers the standing goal.
	b := &app{workspace: ws, cfg: config.Default()}
	b.loadGoal()
	if b.goal.Text != "ship the feature" || b.goal.Status != "active" {
		t.Fatalf("loadGoal recovered %+v", b.goal)
	}
}

// goalLoopBudget gates purely on whether a standing goal is in force (any
// non-empty Status), NOT on whether this particular run's text matches the
// goal's stored text. That text-match gate was tried and explicitly rejected:
// reported live, a run resubmitting the goal's own exact text (after an
// earlier give-up left it "incomplete") still showed zero judge involvement,
// because only /goal's own command path ever flipped Status back to "active".
// The real requirement: an outstanding goal stays in force — and every
// subsequent run counts toward it, whatever its text — until the judge
// confirms it met or the user explicitly turns it off/clears it.
func TestGoalLoopBudgetIgnoresTextAndGatesOnlyOnStatus(t *testing.T) {
	a := &app{workspace: t.TempDir(), cfg: config.Default()} // GoalMaxReturns=6
	// No goal at all → a plain task gets no judge loop.
	if got := a.goalLoopBudget(); got != 0 {
		t.Errorf("no goal: budget = %d, want 0", got)
	}
	a.goal = goalState{Text: "the goal", Status: "active"}
	if got := a.goalLoopBudget(); got != 6 {
		t.Errorf("active goal: budget = %d, want 6", got)
	}
	// The exact scenario reported live: the goal gave up once and sits
	// "incomplete" — a later run (ANY text) must still be tracked.
	a.goal.Status = "incomplete"
	if got := a.goalLoopBudget(); got != 6 {
		t.Errorf("incomplete goal: budget = %d, want 6 (must still be in force)", got)
	}
	a.goal = goalState{} // done/cleared
	if got := a.goalLoopBudget(); got != 0 {
		t.Errorf("cleared goal: budget = %d, want 0", got)
	}
}

func TestLaunchGoalTextDistinguishesSubcommands(t *testing.T) {
	a := &app{workspace: t.TempDir(), cfg: config.Default()}
	for _, sub := range []string{"", "clear", "ttl 5", "off", "on", "go"} {
		if _, ok := a.launchGoalText(sub); ok {
			t.Errorf("%q wrongly treated as a goal to launch", sub)
		}
	}
	if text, ok := a.launchGoalText("build the thing"); !ok || text != "build the thing" {
		t.Errorf("launchGoalText(goal) = %q,%v", text, ok)
	}
	// /goal go resumes the standing goal's text.
	a.goal = goalState{Text: "standing goal", Status: "incomplete"}
	if text, ok := a.launchGoalText("go"); !ok || text != "standing goal" {
		t.Errorf("/goal go = %q,%v, want the standing goal", text, ok)
	}
}

func TestFinishGoalStatusFromTranscript(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	a := &app{workspace: ws, cfg: config.Default()}

	a.setGoal("do it")
	a.finishGoal(agent.Transcript{GoalMet: true})
	if a.goal.Text != "" || a.goal.Status != "" { // a met goal is cleared, not kept as "done"
		t.Errorf("met goal = %+v, want cleared", a.goal)
	}
	if _, err := os.Stat(a.goalPath()); err == nil {
		t.Error("met goal file should be removed")
	}

	a.setGoal("do it")
	a.finishGoal(agent.Transcript{GoalMet: false})
	if a.goal.Status != "incomplete" || a.goal.Offered {
		t.Errorf("unmet goal = %+v, want incomplete & not offered", a.goal)
	}
}

// Requested: "the whole point of goal mode is a judge checks whether it
// actually finished or gave up" — the agent's stuck-stop/step-exhaustion
// paths can now run that judge and confirm GoalMet even though the run also
// set Stopped=true (see internal/agent's judgeOnGiveUp). finishGoal must
// still mark the goal done in that case, not stuck on the old "Stopped
// always means incomplete" assumption.
func TestFinishGoalMarksDoneEvenWhenStoppedIfJudgeConfirmed(t *testing.T) {
	a := &app{workspace: t.TempDir(), cfg: config.Default()}
	a.setGoal("do it")
	a.finishGoal(agent.Transcript{GoalMet: true, Stopped: true})
	if a.goal.Text != "" || a.goal.Status != "" {
		t.Errorf("goal = %+v, want cleared (judge confirmed met despite Stopped)", a.goal)
	}
}

// Cancelled (the user pressed esc) must stay an unconditional block on
// marking a goal done, even if GoalMet somehow came back true — a human
// interrupting the run is a deliberate stop, not something to second-guess.
func TestFinishGoalNeverMarksDoneWhenCancelled(t *testing.T) {
	a := &app{workspace: t.TempDir(), cfg: config.Default()}
	a.setGoal("do it")
	a.finishGoal(agent.Transcript{GoalMet: true, Cancelled: true})
	if a.goal.Status != "incomplete" {
		t.Errorf("status = %q, want incomplete (Cancelled must override GoalMet)", a.goal.Status)
	}
}

// The judge's own "missing: ..." assessment (from a stuck-stop or
// step-exhaustion give-up) must persist onto the standing goal, so /goal
// status shows something real instead of a bare "incomplete".
func TestFinishGoalPersistsMissingHint(t *testing.T) {
	a := &app{workspace: t.TempDir(), cfg: config.Default()}
	a.setGoal("do it")
	a.finishGoal(agent.Transcript{GoalMet: false, Stopped: true, Missing: "needs step two"})
	if a.goal.Status != "incomplete" || a.goal.Missing != "needs step two" {
		t.Errorf("goal = %+v, want incomplete with Missing=%q", a.goal, "needs step two")
	}
}

// A run that stopped on a question to the user leaves the goal standing, and
// /goal says what it waits on — not a gap in the work.
func TestFinishGoalRecordsAQuestionToTheUser(t *testing.T) {
	a := &app{workspace: t.TempDir(), cfg: config.Default()}
	a.setGoal("ship the report")
	a.finishGoal(agent.Transcript{Missing: "staging or prod", Asked: "staging or prod"})
	if a.goal.Status != "incomplete" || a.goal.Missing != "your answer: staging or prod" || a.goal.Asked != "staging or prod" {
		t.Errorf("goal = %+v, want it standing, waiting on the answer", a.goal)
	}
	// The next run took the answer; whatever it ends on, the question is spent.
	a.finishGoal(agent.Transcript{Missing: "nothing sent yet"})
	if a.goal.Asked != "" || a.goal.Missing != "nothing sent yet" {
		t.Errorf("goal = %+v, want the question cleared after the answering run", a.goal)
	}
}

// The judge's ASK shows as a line saying the goal waits for the user's reply.
func TestJudgeAskRendersAsWaitingForTheUser(t *testing.T) {
	m := &tuiModel{app: &app{cfg: config.Default()}}
	got := stripAnsi(strings.Join(m.renderEvent(uiEvent{kind: "judge", fields: map[string]any{"ask": "staging or prod"}}), " "))
	if !strings.Contains(got, "waiting for your answer") || !strings.Contains(got, "staging or prod") {
		t.Errorf("rendered %q", got)
	}
}

// finishGoal marks a goal "incomplete" with Progressed=true when the run had a
// productive turn (tr.Productive). setGoal, resuming the SAME text (/goal go),
// must preserve that instead of wiping it wholesale — otherwise the next run's
// SetPriorGoalProgress would see false even though real work happened last
// time, and a give-up that stumbles again immediately would never once reach
// a judge. A genuinely NEW goal (different text) must still reset wholesale.
func TestSetGoalPreservesProgressedAndMissingOnResume(t *testing.T) {
	a := &app{workspace: t.TempDir(), cfg: config.Default()}
	a.setGoal("do it")
	a.finishGoal(agent.Transcript{Stopped: true, Missing: "needs step two", Productive: true})
	if !a.goal.Progressed || a.goal.Missing != "needs step two" {
		t.Fatalf("goal = %+v, want Progressed=true and Missing set after the give-up", a.goal)
	}

	a.setGoal("do it") // resume the SAME goal
	if !a.goal.Progressed {
		t.Errorf("goal = %+v, want Progressed to survive a same-text resume", a.goal)
	}
	if a.goal.Status != "active" {
		t.Errorf("status = %q, want active after resuming", a.goal.Status)
	}

	a.setGoal("do something else") // a genuinely different goal
	if a.goal.Progressed || a.goal.Missing != "" {
		t.Errorf("goal = %+v, want a fresh reset for a different goal text", a.goal)
	}
}

// Reported live via a real debug log: a run finalizing with the goal's own
// deliverable ("Created LAB_REPORT.md...") showed zero "goal judge" line and
// returns=0 — the goal was left "incomplete" from an earlier give-up, and only
// /goal's own command handler ever flipped Status back to "active". A task run
// by ANY other means (history recall, retyping, a pasted line, a follow-up
// nudge like "а документация?") bypassed all goal tracking, silently, forever.
// Fixed at the source: goalLoopBudget/finishGoal now gate purely on whether a
// standing goal is in force (Status != "") — not on whether this run's text
// matches it — so an "incomplete" goal stays tracked through ANY subsequent
// run, whatever its text, until the judge confirms it or the user turns it
// off/clears it. This test uses the SAME exact text as the stored goal (the
// narrowest case); the next one below uses a DIFFERENT text (the nudge case).
func TestPlainTaskOnIncompleteGoalStaysTracked(t *testing.T) {
	url := tuiFakeServer(t,
		tuiToolCall("file", `{"action":"write","params":{"path":"x.txt","content":"hi"}}`),
		tuiContent("all done"), // the model's own finalize
		tuiContent("DONE"),     // the judge's separate side call
	)
	a := tuiTestApp(t, url)
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	a.cfg.GoalMaxReturns = 3
	a.goal = goalState{Text: "do the thing", Status: "incomplete"}

	a.runOne(context.Background(), "do the thing")

	if a.goal.Text != "" || a.goal.Status != "" {
		t.Errorf("goal = %+v, want cleared (tracked and the judge confirmed DONE)", a.goal)
	}
}

// The nudge case: a DIFFERENT plain follow-up ("а документация?" in the real
// report) while a goal sits "incomplete" — must still be tracked and judged,
// not silently ignored just because the text doesn't match the stored goal.
func TestDifferentPlainTaskOnIncompleteGoalStillTracked(t *testing.T) {
	url := tuiFakeServer(t,
		tuiToolCall("file", `{"action":"write","params":{"path":"docs.md","content":"hi"}}`),
		tuiContent("added docs"), // the model's own finalize
		tuiContent("DONE"),       // the judge's separate side call
	)
	a := tuiTestApp(t, url)
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	a.cfg.GoalMaxReturns = 3
	a.goal = goalState{Text: "do the thing", Status: "incomplete"}

	a.runOne(context.Background(), "а документация?") // different text on purpose

	if a.goal.Text != "" || a.goal.Status != "" {
		t.Errorf("goal = %+v, want cleared (a different-text nudge must still be tracked and judged)", a.goal)
	}
}

func TestGoalOfferOnce(t *testing.T) {
	a := &app{workspace: t.TempDir(), cfg: config.Default()}

	a.setGoal("ship it")
	if a.goal.Offered {
		t.Fatal("a fresh goal must not be pre-marked offered")
	}
	// Surfacing it once persists the offered flag, so a reload won't re-nag.
	a.markGoalOffered()
	b := &app{workspace: a.workspace, cfg: config.Default()}
	b.loadGoal()
	if !b.goal.Offered {
		t.Errorf("offered flag not persisted: %+v", b.goal)
	}
	// Engaging it again (a run that leaves it unfinished) re-arms one more offer.
	b.finishGoal(agent.Transcript{GoalMet: false})
	if b.goal.Offered {
		t.Error("an unfinished run should re-arm the resume offer")
	}
}

// Regression test for a data race: /status, /usage, and a bare /goal are
// permitted to run WHILE a task is active (see commandWhileBusy), reading
// a.tasks/a.steps/a.toolCalls/a.goal/a.facts with no synchronization while the
// task's own goroutine concurrently writes them via recordRun, finishGoal, and
// addFacts (standing in for reflection's fact writes). Confirmed with
// `go test -race`: reverting the statusMu guard around those fields makes this
// test fail under -race.
func TestStatusUsageGoalDontRaceRunningTask(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.GoalMaxReturns = 0 // one-shot finish: keeps finishGoal's write path deterministic
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	a.ag = agent.New(fakeSummaryLLM{}, tool.NewRegistry(), nil, nil, "", 5) // finalizes in one step, no tools
	m := &tuiModel{app: a}

	const iterations = 300
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < iterations; i++ {
			a.setGoal("keep going") // re-arm so finishGoal's write path runs every iteration
			a.runTaskStreaming(context.Background(), "keep going", a.taskEpoch.Load())
			a.addFacts([]string{fmt.Sprintf("fact %d", i)}) // stands in for reflection's fact writes
		}
	}()
	for {
		select {
		case <-done:
			return
		default:
			m.renderStatus()
			m.renderUsage()
			m.app.goalCommand("")
		}
	}
}

// A provider defined purely in config with NO api_key (a local Ollama/vLLM/etc.)
// must be usable: listed for switching and connectable. Only a custom provider
// missing base_url is rejected — with a clear message.
func TestKeylessCustomProviderIsUsable(t *testing.T) {
	cfg := config.Default()
	cfg.Providers = map[string]config.LLM{
		"ollama": {BaseURL: "http://localhost:11434/v1", Model: "qwen2.5-coder:7b"}, // no api_key
	}
	a := &app{cfg: cfg, workspace: t.TempDir()}

	listed := false
	for _, n := range a.configuredProviderNames() {
		if n == "ollama" {
			listed = true
		}
	}
	if !listed {
		t.Errorf("keyless custom provider not listed: %v", a.configuredProviderNames())
	}
	if l, msg := a.providerConn("ollama"); msg != "" || l.BaseURL == "" {
		t.Errorf("providerConn(ollama) = %+v, %q; want a keyless connection, no error", l, msg)
	}

	cfg.Providers["broken"] = config.LLM{Model: "x"} // custom but no base_url
	if _, msg := a.providerConn("broken"); !strings.Contains(msg, "base_url") {
		t.Errorf("providerConn(broken) msg = %q, want a base_url complaint", msg)
	}
}

// resolveSpawn (the delegate/spawn path) must accept a keyless custom provider
// the same way providerConn (the main-session path) already does — only a
// missing base_url, not a missing api_key, should reject a custom provider.
func TestResolveSpawnAllowsKeylessCustomProvider(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.Providers = map[string]config.LLM{
		"ollama": {BaseURL: "http://localhost:11434/v1", Model: "qwen2.5-coder:7b"}, // no api_key
	}
	cfg.Agents = map[string]config.AgentProfile{"loc": {Provider: "ollama"}}
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}

	plan, external, _, err := a.resolveSpawn("loc", "")
	if err != nil {
		t.Fatalf("resolveSpawn with keyless custom provider = %v, want success", err)
	}
	if external {
		t.Fatal("resolveSpawn returned external=true for a plain LLM profile")
	}
	if plan.llmCfg.BaseURL != "http://localhost:11434/v1" {
		t.Errorf("plan.llmCfg = %+v, want the ollama connection", plan.llmCfg)
	}
}

func TestInputHistoryRecallAndPersist(t *testing.T) {
	ws := t.TempDir()
	m := &tuiModel{input: textarea.New(), app: &app{cfg: config.Default(), workspace: ws}}
	m.recordInput("first")
	m.recordInput("second")
	m.recordInput("second") // a consecutive duplicate is not stored twice
	if len(m.app.promptHist) != 2 {
		t.Fatalf("promptHist = %v, want [first second]", m.app.promptHist)
	}

	m.input.SetValue("draft-in-progress")
	m.histIdx = len(m.app.promptHist) // not browsing
	m.historyPrev()
	if m.input.Value() != "second" {
		t.Errorf("↑ once = %q, want second", m.input.Value())
	}
	m.historyPrev()
	if m.input.Value() != "first" {
		t.Errorf("↑ twice = %q, want first", m.input.Value())
	}
	m.historyPrev() // clamp at the oldest
	if m.input.Value() != "first" {
		t.Errorf("↑ past oldest = %q, want first", m.input.Value())
	}
	m.historyNext()
	if m.input.Value() != "second" {
		t.Errorf("↓ once = %q, want second", m.input.Value())
	}
	m.historyNext() // back past the newest restores the stashed draft
	if m.input.Value() != "draft-in-progress" {
		t.Errorf("↓ past newest = %q, want the stashed draft", m.input.Value())
	}

	// A fresh app over the same workspace recovers the history (survives restart).
	b := &app{cfg: config.Default(), workspace: ws}
	b.loadPromptHist()
	if len(b.promptHist) != 2 || b.promptHist[1] != "second" {
		t.Errorf("persisted history = %v, want [first second]", b.promptHist)
	}
}

// /ai key and /ai add key=<token> both carry a raw credential in plain text —
// they must not be persisted verbatim to the prompt-history file (0644, readable back
// via file.read; not a designated secret store).
func TestRedactSecrets(t *testing.T) {
	cases := []struct{ in, want string }{
		{"/ai key openrouter sk-abc123", "/ai key openrouter ***"},
		{"/ai add myproxy http://host/v1 gpt-4o key=sk-abc123", "/ai add myproxy http://host/v1 gpt-4o key=***"},
		{"/ai add myproxy http://host/v1 key=sk-abc123", "/ai add myproxy http://host/v1 key=***"},
		{"/ai openrouter", "/ai openrouter"},                       // switching providers — nothing to redact
		{"/ai key openrouter", "/ai key openrouter"},               // missing token — nothing to redact
		{"do something with key=abc", "do something with key=abc"}, // not an /ai command at all
	}
	for _, c := range cases {
		if got := redactSecrets(c.in); got != c.want {
			t.Errorf("redactSecrets(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestAddPromptHistRedactsSecrets(t *testing.T) {
	ws := t.TempDir()
	a := &app{cfg: config.Default(), workspace: ws}
	a.addPromptHist("/ai key openrouter sk-real-secret-token")

	if strings.Contains(a.promptHist[0], "sk-real-secret-token") {
		t.Errorf("promptHist = %v, want the token redacted", a.promptHist)
	}
	data, err := os.ReadFile(a.promptHistPath())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "sk-real-secret-token") {
		t.Errorf("persisted history file contains the raw token: %s", data)
	}
}

func TestIsCommandLine(t *testing.T) {
	for _, c := range []struct {
		in   string
		want bool
	}{{"/plan", true}, {"!ls", true}, {"!", true}, {"fix the bug", false}, {"", false}} {
		if got := isCommandLine(c.in); got != c.want {
			t.Errorf("isCommandLine(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

// shift+tab during a task doesn't flip the mode mid-turn — it queues the
// switch, for the agent's next turn or, failing that, the task's end.
func TestDeferredModeSwitchWhileRunning(t *testing.T) {
	m := &tuiModel{state: stRunning, input: textarea.New(), app: &app{cfg: config.Default()}}
	m.app.planMode.Store(false) // start in auto

	m.handleKey(tea.KeyMsg{Type: tea.KeyShiftTab})
	if m.pendingMode == nil || *m.pendingMode != modePlan {
		t.Fatalf("shift+tab while running should queue plan mode, pending=%v", m.pendingMode)
	}
	if m.app.planMode.Load() {
		t.Error("mode must NOT flip live while a task runs")
	}
	m.handleKey(tea.KeyMsg{Type: tea.KeyShiftTab}) // moves the queued target on
	if *m.pendingMode != modeManual {
		t.Errorf("second shift+tab should queue manual, got %v", *m.pendingMode)
	}
	m.handleKey(tea.KeyMsg{Type: tea.KeyShiftTab})
	if *m.pendingMode != modeAuto {
		t.Errorf("third shift+tab should come back to auto, got %v", *m.pendingMode)
	}

	m.app.queueMode(modePlan) // what the task ended without taking
	m.applyPendingMode()
	if !m.app.planMode.Load() {
		t.Error("applyPendingMode should have switched to plan")
	}
	if m.pendingMode != nil {
		t.Error("pending mode should be cleared after applying")
	}
}

// countingApprover records how many times the real prompt was hit.
type countingApprover struct {
	calls int
	reply bool
	last  string // the detail of the last prompt
}

func (c *countingApprover) Approve(_ context.Context, _, detail string) bool {
	c.calls++
	c.last = detail
	return c.reply
}

// An "allow this kind for the session" grant short-circuits the real prompt for the
// whole category, leaves other categories asking, and clears on reset.
func TestSessionAllowGate(t *testing.T) {
	inner := &countingApprover{reply: false}
	a := &app{cfg: config.Default(), approver: inner}

	if a.approveGated(context.Background(), "write", "x") { // not allowed yet → hits inner (denies)
		t.Error("write should be denied by the inner approver before any grant")
	}
	if inner.calls != 1 {
		t.Fatalf("inner calls = %d, want 1", inner.calls)
	}

	a.allowSession("edit") // edit → "file" category
	if !a.approveGated(context.Background(), "write", "y") {
		t.Error("write should be auto-allowed after a file-category session grant")
	}
	if inner.calls != 1 {
		t.Errorf("inner was called again (%d) despite the session grant", inner.calls)
	}
	if a.approveGated(context.Background(), "run", "z"); inner.calls != 2 {
		t.Errorf("a different category (run) must still hit the prompt; calls=%d", inner.calls)
	}

	a.resetSessionAllow()
	a.approveGated(context.Background(), "write", "w")
	if inner.calls != 3 {
		t.Errorf("after reset, write must hit the prompt again; calls=%d", inner.calls)
	}
}

// sleepyApprover simulates a human taking sleepFor to answer an approval prompt.
type sleepyApprover struct{ sleepFor time.Duration }

func (s sleepyApprover) Approve(context.Context, string, string) bool {
	time.Sleep(s.sleepFor)
	return true
}

// Time spent blocked on an approval prompt (a human deciding whether to allow a
// file write or shell command) must NOT be counted as the run's own duration —
// otherwise a slow human makes tok/s (internal/usage) look like the MODEL was
// slow, when it was just waiting. approveGated accumulates the wait into
// a.approvalWaitNS; runDuration subtracts it back out.
func TestRunDurationExcludesApprovalWait(t *testing.T) {
	const wait = 200 * time.Millisecond // far above Windows' ~15ms timer steps
	a := &app{cfg: config.Default(), approver: sleepyApprover{sleepFor: wait}}

	waitSnapshot := a.approvalWaitNS.Load()
	start := time.Now()
	time.Sleep(10 * time.Millisecond) // some real "model" work before the prompt
	if !a.approveGated(context.Background(), "write", "x") {
		t.Fatal("sleepyApprover always approves")
	}
	time.Sleep(10 * time.Millisecond) // more real work after the prompt
	dur := a.runDuration(start, waitSnapshot)
	elapsed := time.Since(start)

	// Against what passed, not a fixed bound: on Windows each 10ms sleep
	// takes a timer step or two, and the work alone came to 43ms.
	if dur >= elapsed-wait*3/4 {
		t.Errorf("runDuration = %v, want well under the ~%v elapsed — the %v approval wait should be subtracted out", dur, elapsed, wait)
	}
	if dur < 5*time.Millisecond {
		t.Errorf("runDuration = %v, subtracted too much — the ~20ms of real work either side should still count", dur)
	}
}

// The plain (non-TUI) REPL's /clear must reset session-allow grants exactly
// like the TUI's /clear does — otherwise an "allow all this session" grant
// from before /clear silently keeps auto-approving after the thread is
// wiped, contradicting /clear's "fresh conversation" semantics.
func TestPlainReplClearResetsSessionAllow(t *testing.T) {
	ws := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = ws
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: ws, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}

	a.allowSession("edit") // grant "a" (allow-all-this-session) for the file category
	a.sessionMu.Lock()
	granted := len(a.sessionAllow)
	a.sessionMu.Unlock()
	if granted == 0 {
		t.Fatal("test setup broken: allowSession did not record a grant")
	}

	if quit := a.command(context.Background(), "/clear"); quit {
		t.Fatal("/clear should not quit the REPL")
	}

	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()
	if len(a.sessionAllow) != 0 {
		t.Errorf("plain /clear left session-allow grants behind: %v, want none", a.sessionAllow)
	}
}

// TestCheckpointGenSurvivesWireRebuild reproduces a stale /rewind checkpoint
// becoming spuriously valid again: /clear bumps Agent.HistoryGen to
// invalidate a checkpoint captured earlier, but wire() — called again mid-
// session by /permissions, /login, /model, and many other commands —
// rebuilds a brand-new Agent whose historyGen counter restarts at 0. Without
// carrying the old generation forward, the immediate SetHistory call always
// lands the new Agent back at exactly gen=1, resurrecting any checkpoint
// that happened to be captured at gen=1 (typically the session's very
// first) regardless of how many discontinuities occurred since.
func TestCheckpointGenSurvivesWireRebuild(t *testing.T) {
	ws := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = ws
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: ws, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}

	cp := a.beginCheckpoint("test")
	a.endCheckpoint(cp)
	if !a.checkpointValid(cp) {
		t.Fatal("test setup broken: checkpoint should be valid right after capture")
	}

	// /clear is a real discontinuity — it must invalidate the checkpoint.
	if quit := a.command(context.Background(), "/clear"); quit {
		t.Fatal("/clear should not quit the REPL")
	}
	if a.checkpointValid(cp) {
		t.Fatal("test setup broken: /clear should have invalidated the checkpoint")
	}

	// A later wire() rebuild (e.g. /permissions, /login, /model) is a
	// continuation, not a discontinuity — it must not resurrect a checkpoint
	// that /clear already invalidated.
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	if a.checkpointValid(cp) {
		t.Fatal("checkpoint invalidated by /clear became valid again after a wire() rebuild")
	}
}

// mcpList/mcpSchema carry no Mutates flag (they look like safe reads), but the
// first call to either one launches the configured server. Launching must be
// gated by approval — separately from mcpCall's own per-invocation approval —
// so a workspace config can't make the model exec an arbitrary command just by
// calling the innocuous-looking "list" or "schema" action.
func TestMCPClientGatesLaunchApproval(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			ID     *int   `json:"id"`
			Method string `json:"method"`
		}
		_ = json.Unmarshal(body, &req)
		if req.ID == nil { // a notification (initialized) → just accept it
			w.WriteHeader(http.StatusAccepted)
			return
		}
		result := `{}`
		if req.Method == "tools/list" {
			result = `{"tools":[]}`
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":%s}`, *req.ID, result)
	}))
	defer srv.Close()

	inner := &countingApprover{reply: false}
	a := &app{cfg: config.Default(), approver: inner}
	a.cfg.McpServers = map[string]mcp.Server{"test": {URL: srv.URL}}

	if _, err := a.mcpClient(context.Background(), a.cfg.McpServers, "test"); err == nil {
		t.Fatal("mcpClient should be denied by the approver before launching the server")
	}
	if inner.calls != 1 {
		t.Fatalf("launching a server must ask for approval, calls=%d", inner.calls)
	}
	if len(a.mcpClients) != 0 {
		t.Error("a denied launch must not be cached as a live connection")
	}

	inner.reply = true
	if _, err := a.mcpClient(context.Background(), a.cfg.McpServers, "test"); err != nil {
		t.Fatalf("mcpClient after approval: %v", err)
	}
	if inner.calls != 2 {
		t.Fatalf("an approved launch should hit the approver exactly once, calls=%d", inner.calls)
	}

	if _, err := a.mcpClient(context.Background(), a.cfg.McpServers, "test"); err != nil {
		t.Fatalf("second call to an already-launched server: %v", err)
	}
	if inner.calls != 2 {
		t.Errorf("an already-launched (cached) server must not re-ask for approval, calls=%d", inner.calls)
	}
}

// fakeMCPServer is a minimal HTTP MCP server that counts the requests it
// receives, so a test can tell whether a given connection actually dialed it.
func fakeMCPServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		body, _ := io.ReadAll(r.Body)
		var req struct {
			ID     *int   `json:"id"`
			Method string `json:"method"`
		}
		_ = json.Unmarshal(body, &req)
		if req.ID == nil { // a notification (initialized) → just accept it
			w.WriteHeader(http.StatusAccepted)
			return
		}
		result := `{}`
		if req.Method == "tools/list" {
			result = `{"tools":[]}`
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":%s}`, *req.ID, result)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// blockingApprover blocks Approve until release is closed, so a test can hold
// an mcpClient launch approval "in flight" for as long as it needs.
type blockingApprover struct {
	release chan struct{}
	calls   atomic.Int32
}

func (b *blockingApprover) Approve(_ context.Context, _, _ string) bool {
	b.calls.Add(1)
	<-b.release
	return true
}

// Regression test for a real UI deadlock: mcpClient used to hold a.mcpMu for
// its ENTIRE body, including the (potentially indefinite) approveGated wait.
// /login and /init call reconfigure -> invalidateStaleMCP synchronously,
// inline, on bubbletea's single event-loop goroutine (Update). If an earlier
// /mcp launch approval was still pending — its goroutine blocked inside
// approveGated while holding mcpMu — invalidateStaleMCP's Lock() would block
// too. Since that call happens inside Update(), Update() would never return,
// and since the pending approval can only be answered by Update() processing
// the next keystroke, the whole TUI would freeze forever with no way to even
// answer the original prompt.
//
// This test stands in for the event loop with a direct invalidateStaleMCP
// call and asserts it completes promptly even while a launch approval is in
// flight. It uses a goroutine + timeout (not a real infinite wait) so it
// fails fast rather than hanging the suite if the deadlock regresses.
func TestMCPClientLockNotHeldDuringApproval(t *testing.T) {
	srv, _ := fakeMCPServer(t)

	approver := &blockingApprover{release: make(chan struct{})}
	a := &app{cfg: config.Default(), approver: approver}
	a.cfg.McpServers = map[string]mcp.Server{"test": {URL: srv.URL}}

	done := make(chan struct{})
	go func() {
		defer close(done)
		a.mcpClient(context.Background(), a.cfg.McpServers, "test")
	}()

	// Wait for the launch approval to actually be in flight (and, on the old,
	// unfixed code, for mcpMu to be held) before simulating the event loop's
	// /login-triggered invalidateStaleMCP call.
	for approver.calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}

	invalidated := make(chan struct{})
	go func() {
		a.invalidateStaleMCP(a.cfg.McpServers)
		close(invalidated)
	}()

	select {
	case <-invalidated:
	case <-time.After(2 * time.Second):
		t.Fatal("invalidateStaleMCP blocked while an MCP launch approval was pending — this is the /login-during-pending-/mcp-approval TUI deadlock: mcpMu must not be held across the approval wait")
	}

	close(approver.release) // let the pending approval finish so mcpClient's goroutine can exit
	<-done
}

// Regression test for the orphan-connection bug traded in by the #229 fix
// above: making mcpClient release mcpMu across the approval wait and dial
// (to fix the TUI deadlock) means a connect attempt that's in flight —
// approved and dialing, but not yet re-cached — is invisible to closeMCP,
// which only ever iterated a.mcpClients. Before this fix, closeMCP returned
// instantly while such a connection kept running in the background, and
// nothing ever waited for or cancelled it: on process exit it would either
// leak as a real orphan (stdio subprocess) or, at best, keep dialing
// pointlessly until its own 20s timeout.
//
// This drives a connect into flight against a server that never answers,
// confirms the server actually received the request (so the connection is
// genuinely established, not just queued), then calls closeMCP and asserts
// it (a) returns promptly by actively cancelling the in-flight attempt
// rather than passively waiting it out, and (b) the blocked mcpClient call
// itself unwinds shortly after, instead of running until its own timeout.
// It also checks that once shutdown has begun, a later launch is refused
// outright rather than started and left with nothing to ever close it.
func TestCloseMCPCancelsInFlightConnectAttempt(t *testing.T) {
	gate := make(chan struct{}) // held open so the slow server never answers on its own
	gotInit := make(chan struct{})
	var once sync.Once
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(gotInit) })
		<-gate
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer slow.Close()
	defer close(gate) // let the handler return before slow.Close() waits on it

	a := &app{cfg: config.Default(), approver: &countingApprover{reply: true}}
	a.cfg.McpServers = map[string]mcp.Server{"slow": {URL: slow.URL}}

	done := make(chan error, 1)
	go func() {
		_, err := a.mcpClient(context.Background(), a.cfg.McpServers, "slow")
		done <- err
	}()

	select {
	case <-gotInit:
	case <-time.After(2 * time.Second):
		t.Fatal("server never received the initialize request — the connect never actually started")
	}

	// The connect is now genuinely in flight, blocked on a response that will
	// never come on its own.
	closeStart := time.Now()
	a.closeMCP()
	if elapsed := time.Since(closeStart); elapsed > 500*time.Millisecond {
		t.Fatalf("closeMCP took %s — it must actively cancel an in-flight connect attempt, not passively wait for it to finish on its own", elapsed)
	}

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("mcpClient should have failed once closeMCP cancelled its in-flight connect attempt")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("mcpClient's in-flight connect attempt was not aborted by closeMCP — the underlying connection leaked past shutdown")
	}
	if len(a.mcpClients) != 0 {
		t.Error("a connect attempt cancelled by shutdown must not be cached")
	}

	// Once shutdown has begun, even a fresh launch against a server that would
	// answer immediately must be refused — otherwise it would start a brand
	// new connection with closeMCP already having run and nothing left to
	// ever close it.
	fast, _ := fakeMCPServer(t)
	a.cfg.McpServers["fast"] = mcp.Server{URL: fast.URL}
	if _, err := a.mcpClient(context.Background(), a.cfg.McpServers, "fast"); err == nil {
		t.Error("mcpClient must refuse to launch new MCP servers once shutdown has begun")
	}
	if len(a.mcpClients) != 0 {
		t.Error("a post-shutdown launch attempt must not be cached")
	}
}

// Regression test for the bug this fix closes: reconfigure() (backing
// /login and /init) replaced a.cfg wholesale but never touched the
// mcpClient cache, so editing an MCP server's URL and reconfiguring left
// calls going to the OLD connection until the process restarted. A changed
// server's cached client must be closed and evicted so the next mcpClient
// call reconnects using the new config; an unchanged server's cached client
// must survive (caching still works for the normal, no-edit case).
func TestReconfigureInvalidatesStaleMCPClient(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // isolate config.Load's global file from ~/.config

	oldSrv, oldHits := fakeMCPServer(t)
	newSrv, newHits := fakeMCPServer(t)

	workspace := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workspace, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeWorkspaceMCP := func(url string) {
		data := fmt.Sprintf(`{"mcp_servers":{"test":{"url":%q}}}`, url)
		if err := os.WriteFile(filepath.Join(workspace, ".agent", "config.json"), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeWorkspaceMCP(oldSrv.URL)

	// tui:true skips reconfigure's synchronous context-window detection (that
	// dial is orthogonal to this test and only ever runs off-thread for a real
	// TUI session — see maybeDetectWindowSync).
	a := &app{cfg: config.Default(), workspace: workspace, approver: &countingApprover{reply: true}, tui: true}
	a.cfg.McpServers = map[string]mcp.Server{"test": {URL: oldSrv.URL}}

	c1, err := a.mcpClient(context.Background(), a.cfg.McpServers, "test")
	if err != nil {
		t.Fatalf("initial mcpClient: %v", err)
	}
	if oldHits.Load() == 0 {
		t.Fatal("expected the old server to have been dialed")
	}

	// Edit the server's URL (as /init rewriting .agent/config.json would) and
	// reconfigure — the next mcpClient call must NOT return the stale client.
	writeWorkspaceMCP(newSrv.URL)
	if err := a.reconfigure(); err != nil {
		t.Fatalf("reconfigure: %v", err)
	}

	c2, err := a.mcpClient(context.Background(), a.cfg.McpServers, "test")
	if err != nil {
		t.Fatalf("mcpClient after reconfigure: %v", err)
	}
	if c2 == c1 {
		t.Fatal("mcpClient returned the stale cached client after the server's url changed")
	}
	if newHits.Load() == 0 {
		t.Error("expected the NEW server to have been dialed after reconfigure")
	}
	hitsAfterReconnect := newHits.Load()

	// Reconfigure again with NO change — the live connection must be reused.
	if err := a.reconfigure(); err != nil {
		t.Fatalf("second reconfigure: %v", err)
	}
	c3, err := a.mcpClient(context.Background(), a.cfg.McpServers, "test")
	if err != nil {
		t.Fatalf("mcpClient after no-op reconfigure: %v", err)
	}
	if c3 != c2 {
		t.Error("an unchanged server's cached client must survive reconfigure")
	}
	if got := newHits.Load(); got != hitsAfterReconnect {
		t.Errorf("unchanged server got %d more requests after a no-op reconfigure — cache was not reused", got-hitsAfterReconnect)
	}
}

// closePanel returns to the running task if one is still live, else to idle —
// finalizing (draining the queue) a task that finished while the panel was open.
func TestClosePanelStates(t *testing.T) {
	// Task still running behind the panel → back to stRunning.
	m := &tuiModel{state: stConfig, input: textarea.New(), app: &app{cfg: config.Default()}}
	m.cancel = func() {}
	if model, _ := m.closePanel(); model.(*tuiModel).state != stRunning {
		t.Errorf("with a live task, closePanel → %v, want stRunning", m.state)
	}

	// Task finished while the panel was open → idle, and the queued command drains.
	m = &tuiModel{state: stConfig, input: textarea.New(), app: wiredApp(t)}
	m.taskDoneAway = true
	m.queued = []string{"/help"}
	if _, _ = m.closePanel(); m.state != stIdle {
		t.Errorf("after task-done-away, closePanel → %v, want stIdle", m.state)
	}
	if len(m.queued) != 0 {
		t.Errorf("queued command should have drained on close, left %v", m.queued)
	}
	if m.taskDoneAway {
		t.Error("taskDoneAway should be cleared after finalizing")
	}
}

// A plan-mode task that finishes opens the accept→execute handshake: enter switches
// to auto and launches execution; esc keeps planning; a cancelled run skips it.
func TestPlanReviewHandshake(t *testing.T) {
	newM := func() *tuiModel {
		m := &tuiModel{state: stRunning, accent: lipgloss.Color("13"), input: textarea.New(),
			bridge: newBridge(), ctx: context.Background(), app: &app{cfg: config.Default()}}
		m.app.windowDetected = true // detectWindowCmd → nil (no probe)
		m.app.client = llm.NewOpenAIClient(config.LLM{})
		m.app.ag = agent.New(m.app.client, tool.NewRegistry(tool.NewCalc()), nil, nil, "", 5)
		m.app.planMode.Store(true)
		m.planTask = true
		return m
	}

	// plan task finishes → plan-review prompt
	m := newM()
	m.Update(taskDoneMsg{})
	if m.state != stPlanReview {
		t.Fatalf("after a plan task, state = %v, want stPlanReview", m.state)
	}
	// enter = accept → switch to auto, a run starts (the cmd's goroutine isn't executed here)
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	if m.app.planMode.Load() || m.state != stRunning {
		t.Errorf("accept → planMode=%v state=%v; want auto + running", m.app.planMode.Load(), m.state)
	}

	// esc = keep planning → idle, plan mode preserved
	m = newM()
	m.Update(taskDoneMsg{})
	m.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
	if m.state != stIdle || !m.app.planMode.Load() {
		t.Errorf("keep planning → state=%v planMode=%v; want stIdle + plan kept", m.state, m.app.planMode.Load())
	}

	// a cancelled plan run must NOT pop the handshake
	m = newM()
	m.taskCancelled = true
	m.Update(taskDoneMsg{})
	if m.state == stPlanReview {
		t.Error("a cancelled plan task should skip plan-review")
	}

	// a plan task that finished behind /config gets the handshake when it closes
	m = newM()
	m.state = stConfig
	m.Update(taskDoneMsg{})
	if m.state != stConfig || !m.taskDoneAway {
		t.Fatalf("finished behind /config → state=%v taskDoneAway=%v; want the panel kept open", m.state, m.taskDoneAway)
	}
	m.closePanel()
	if m.state != stPlanReview {
		t.Errorf("closing /config after a plan task → state %v, want stPlanReview", m.state)
	}
}

// A task that finishes with something queued behind it must still check
// auto-compact before draining the queue — otherwise any task/command left
// queued behind a finishing task perpetually skips the between-task
// compaction check (see the taskDoneMsg handler).
// autoCompactDueApp is a wired app whose last real prompt is well past 75% of a
// small window, so shouldAutoCompact() fires for real.
func autoCompactDueApp(t *testing.T) *app {
	t.Helper()
	// Same canned-usage trick as TestRunOneAutoCompactResetsCheckpoints: a
	// prompt_tokens well past 75% of a small window makes shouldAutoCompact()
	// fire for real, not a hand-rolled stand-in for the gating logic.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}],`+
			`"usage":{"prompt_tokens":9000,"completion_tokens":5}}`)
	}))
	t.Cleanup(srv.Close)

	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.LLM.BaseURL = srv.URL + "/v1"
	cfg.LLM.Type = ""
	cfg.LLM.ContextWindow = 10000
	cfg.ReflectDisabled = true
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	a.windowDetected = true // skip the detect probe — the window is already known here

	// Build session length >= 4 (autoCompactNeeded's floor) before the task under test.
	a.ag.Run(context.Background(), "task 1")
	tr, _ := a.ag.Run(context.Background(), "task 2")
	// shouldAutoCompact reads a.lastRealContext (a snapshot taken right after
	// Run(), before reflection/judge calls can clobber the shared client's own
	// Context() — see runOne/runTaskStreaming), not the client directly, so the
	// warm-up must set it exactly like those callers do.
	a.lastRealContext = tr.PromptTokens
	if !a.shouldAutoCompact() {
		t.Fatal("test setup: expected shouldAutoCompact() to be true after the warm-up runs")
	}
	return a
}

func TestQueuedTaskChecksAutoCompactBeforeDraining(t *testing.T) {
	a := autoCompactDueApp(t)
	m := &tuiModel{app: a, state: stRunning, width: 80, input: textarea.New(), ctx: context.Background()}
	m.epoch = a.taskEpoch.Add(1)
	m.queued = []string{"/help"} // something queued behind this finishing task

	_, cmd := m.Update(taskDoneMsg{epoch: m.epoch})

	if m.state != stRunning {
		t.Fatalf("taskDoneMsg with a queued item and auto-compact due → state=%v, want stRunning (compacting first)", m.state)
	}
	if len(m.queued) != 1 {
		t.Fatalf("queue drained before the pending compaction ran: %v", m.queued)
	}
	if cmd == nil {
		t.Fatal("expected a compact cmd, got nil")
	}
	msg, ok := cmd().(compactDoneMsg)
	if !ok {
		t.Fatalf("cmd() = %T, want compactDoneMsg", msg)
	}
	if msg.err != nil || msg.n == 0 {
		t.Fatalf("compact = (n=%d, err=%v), want a real (non no-op) compact for this test", msg.n, msg.err)
	}

	// Compaction finishing must then drain the queue that was deferred behind it.
	m.Update(msg)
	if len(m.queued) != 0 {
		t.Errorf("queue never drained once compaction finished: %v", m.queued)
	}
	if m.state != stIdle {
		t.Errorf("after draining the queued /help, state = %v, want stIdle", m.state)
	}
	if !strings.Contains(strings.Join(m.history, "\n"), "commands") {
		t.Error("the queued /help should have executed on drain")
	}
}

// A task that finished behind /config compacts first when the panel closes, and
// the queue waits for it — the same as a task that finished in plain view.
func TestATaskFinishedBehindAPanelCompactsThenDrains(t *testing.T) {
	a := autoCompactDueApp(t)
	m := &tuiModel{app: a, state: stConfig, width: 80, input: textarea.New(), ctx: context.Background()}
	m.epoch = a.taskEpoch.Add(1)
	m.queued = []string{"/help"}
	m.Update(taskDoneMsg{epoch: m.epoch})
	if m.state != stConfig || !m.taskDoneAway {
		t.Fatalf("state=%v taskDoneAway=%v — want the panel kept open over the finished task", m.state, m.taskDoneAway)
	}

	_, cmd := m.closePanel()
	if m.state != stRunning || len(m.queued) != 1 || cmd == nil {
		t.Fatalf("closing the panel → state=%v queued=%v cmd=%v — want compaction first, the queue waiting", m.state, m.queued, cmd != nil)
	}
	msg, ok := cmd().(compactDoneMsg)
	if !ok {
		t.Fatalf("cmd() = %T, want compactDoneMsg", msg)
	}
	if msg.err != nil || msg.n == 0 {
		t.Fatalf("compact = (n=%d, err=%v), want a real compaction", msg.n, msg.err)
	}
	m.Update(msg)
	if len(m.queued) != 0 {
		t.Errorf("queue never drained once compaction finished: %v", m.queued)
	}
}

// runLoop emits exactly one taskDoneMsg for the WHOLE loop, so the TUI's only
// compact trigger (the taskDoneMsg handler) never fires between iterations.
// runLoop must therefore check auto-compact itself, inline, after every
// iteration — not just once when the loop finally ends.
func TestRunLoopChecksAutoCompactEachIteration(t *testing.T) {
	var reqs atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reqs.Add(1)
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}],`+
			`"usage":{"prompt_tokens":9000,"completion_tokens":5}}`)
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.LLM.BaseURL = srv.URL + "/v1"
	cfg.LLM.Type = ""
	cfg.LLM.ContextWindow = 10000
	cfg.ReflectDisabled = true
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	a.windowDetected = true

	// Warm up past autoCompactNeeded's sessionLen floor (>= 4), same trick as
	// TestRunOneAutoCompactResetsCheckpoints.
	a.ag.Run(context.Background(), "warmup 1")
	tr, _ := a.ag.Run(context.Background(), "warmup 2")
	// shouldAutoCompact reads a.lastRealContext (a snapshot taken right after
	// Run(), before reflection/judge calls can clobber the shared client's own
	// Context() — see runOne/runTaskStreaming), not the client directly, so the
	// warm-up must set it exactly like those callers do.
	a.lastRealContext = tr.PromptTokens
	if !a.shouldAutoCompact() {
		t.Fatal("test setup: expected shouldAutoCompact() to be true after the warm-up runs")
	}
	warmupReqs := reqs.Load()

	m := &tuiModel{app: a, input: textarea.New(), bridge: newBridge(), ctx: context.Background()}

	const iterations = 3
	cmd := m.runLoop(time.Millisecond, iterations, "loop goal")
	msg := cmd() // run all iterations synchronously, on this goroutine

	if done, ok := msg.(taskDoneMsg); !ok || done.epoch != m.epoch {
		t.Fatalf("runLoop's cmd returned %#v, want taskDoneMsg{epoch: %d}", msg, m.epoch)
	}

	// Each iteration should cost one Run request plus one Compact request
	// (shouldAutoCompact stays true throughout: every Run pushes session
	// length back over the floor, and every response reports the same
	// over-threshold usage). Without a per-iteration check, only `iterations`
	// Run requests would happen and Compact would never run at all.
	got := reqs.Load() - warmupReqs
	want := int64(2 * iterations)
	if got != want {
		t.Errorf("requests made during the loop = %d, want %d (a Run + a Compact per iteration)", got, want)
	}
}

func TestReverseSearch(t *testing.T) {
	app := &app{promptHist: []string{"fix the parser", "add tests", "fix the ci build", "write docs"}}
	m := &tuiModel{input: textarea.New(), app: app}

	m.searchQuery = "fix"
	if got := m.searchFrom(len(app.promptHist) - 1); got != 2 {
		t.Errorf("newest 'fix' = idx %d, want 2", got)
	}
	if got := m.searchFrom(1); got != 0 {
		t.Errorf("older 'fix' from idx 1 = %d, want 0", got)
	}
	m.searchQuery = "zzz"
	if got := m.searchFrom(3); got != -1 {
		t.Errorf("no match = %d, want -1", got)
	}

	// full flow: ctrl+r → type → enter drops the match into the input
	m2 := &tuiModel{state: stIdle, input: textarea.New(), app: app}
	m2.handleKey(tea.KeyMsg{Type: tea.KeyCtrlR})
	if m2.state != stHistSearch {
		t.Fatalf("ctrl+r → %v, want stHistSearch", m2.state)
	}
	for _, r := range "docs" {
		m2.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	if m2.searchIdx != 3 {
		t.Errorf("search 'docs' → idx %d, want 3", m2.searchIdx)
	}
	m2.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	if m2.state != stIdle || m2.input.Value() != "write docs" {
		t.Errorf("enter → state=%v input=%q, want idle + 'write docs'", m2.state, m2.input.Value())
	}
}

func TestGoalResumeOffer(t *testing.T) {
	m := &tuiModel{state: stIdle, input: textarea.New(), accent: lipgloss.Color("13"),
		bridge: newBridge(), ctx: context.Background(), app: &app{cfg: config.Default(), workspace: t.TempDir()}}
	m.app.windowDetected = true
	m.app.client = llm.NewOpenAIClient(config.LLM{})
	m.app.ag = agent.New(m.app.client, tool.NewRegistry(tool.NewCalc()), nil, nil, "", 5)

	m.offerGoalResume() // no goal → nothing offered
	if m.state != stIdle {
		t.Errorf("no goal → %v, want stIdle", m.state)
	}

	m.app.goal = goalState{Text: "ship it", Status: "incomplete"}
	m.offerGoalResume()
	if m.state != stGoalResume {
		t.Fatalf("unfinished goal → %v, want stGoalResume", m.state)
	}

	m.handleKey(tea.KeyMsg{Type: tea.KeyEsc}) // not now
	if m.state != stIdle || m.app.goal.Text != "ship it" {
		t.Errorf("esc → state=%v goal=%q; want idle + goal kept", m.state, m.app.goal.Text)
	}
	// offerGoalResume only ever offers ONCE (esc doesn't re-arm it — that's the
	// whole point of the once-only fix); a real re-offer needs a fresh restart or
	// re-engaging the goal, simulated here by clearing Offered directly.
	if !m.app.goal.Offered {
		t.Error("offering the goal should mark it offered")
	}
	if m.offerGoalResume(); m.state != stIdle {
		t.Error("a second offer of an already-offered goal must be a no-op")
	}
	m.app.goal.Offered = false // simulate testing the Enter path as its own fresh presentation
	m.offerGoalResume()
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter}) // resume
	if m.state != stRunning || m.app.goal.Status != "active" {
		t.Errorf("resume → state=%v status=%q; want running + active", m.state, m.app.goal.Status)
	}
}

// Operator report: starting a NEW session from the startup chooser must not
// carry over the old session's standing goal — goal.json is workspace-scoped
// (no session-name component), so without an explicit clear it silently
// attaches to the fresh, unrelated thread.
func TestChooseNewSessionClearsGoal(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	a.setGoal("finish the old thing")
	if err := a.saveGoal(); err != nil {
		t.Fatal(err)
	}

	m := &tuiModel{app: a, input: textarea.New(), accent: lipgloss.Color("13")}
	m.chooseRows = []sessionMeta{{name: "some-old-session"}}
	m.chooseCursor = len(m.chooseRows) // the "start new" row

	m.chooseActivate()

	if a.goal.Text != "" {
		t.Errorf("goal survived starting a new session: %+v", a.goal)
	}
	if _, err := os.Stat(a.goalPath()); err == nil {
		t.Error("goal.json should be removed when starting a new session")
	}
}

// Session/goal/facts persistence must go through atomicfile (temp+rename), not
// a raw os.WriteFile that truncates the destination before writing the new
// content — a crash or kill between truncation and the new bytes landing would
// silently destroy the previously saved conversation/goal/facts. This can't
// directly simulate a kill mid-write, but it can prove the atomic path was
// actually taken: no ".tmp-*" sibling is ever left behind, and existing
// content round-trips correctly.
func TestSessionGoalFactsPersistViaAtomicWrite(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}

	assertNoTempFiles := func(path string) {
		t.Helper()
		entries, err := os.ReadDir(filepath.Dir(path))
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".tmp-") {
				t.Errorf("stray temp file left behind: %s (atomicfile.Write should always rename it away)", e.Name())
			}
		}
	}

	a.saveSession()
	if _, err := os.Stat(a.sessionPath()); err != nil {
		t.Fatalf("session file missing after saveSession: %v", err)
	}
	assertNoTempFiles(a.sessionPath())

	a.setGoal("do the thing")
	if err := a.saveGoal(); err != nil {
		t.Fatalf("saveGoal: %v", err)
	}
	assertNoTempFiles(a.goalPath())
	data, err := os.ReadFile(a.goalPath())
	if err != nil || !strings.Contains(string(data), "do the thing") {
		t.Errorf("goal.json = %q, %v, want it to contain the saved goal text", data, err)
	}

	a.addFacts([]string{"remember this"})
	assertNoTempFiles(a.factsPath())
	data, err = os.ReadFile(a.factsPath())
	if err != nil || !strings.Contains(string(data), "remember this") {
		t.Errorf("facts.json = %q, %v, want it to contain the saved fact", data, err)
	}
}

// Regression found while fixing the above: reopening an EXISTING session via
// the startup chooser must still respect the once-only offer (it must not
// re-nag every time the workspace's session chooser fires, which happens
// whenever ANY saved session exists).
func TestChooseExistingSessionRespectsOfferedOnce(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	a.goal = goalState{Text: "finish the thing", Status: "incomplete"} // already offered once before

	m := &tuiModel{app: a, input: textarea.New(), accent: lipgloss.Color("13")}
	m.chooseRows = []sessionMeta{{name: slugName(a.cfg.Name)}} // the current (only) session
	m.chooseCursor = 0

	m.chooseActivate()
	if m.state != stGoalResume {
		t.Fatalf("first open of an unoffered goal → %v, want stGoalResume", m.state)
	}
	if !a.goal.Offered {
		t.Fatal("opening the session should have marked the goal offered")
	}
	m.handleKey(tea.KeyMsg{Type: tea.KeyEsc}) // not now

	// Simulate a second restart: same workspace, same saved session, chooser
	// fires again, user reopens the same session.
	m.state = stIdle
	m.chooseActivate()
	if m.state == stGoalResume {
		t.Error("re-opening the session re-offered an already-offered goal — the nag-every-restart bug")
	}
}

// The mid-session /new command (newNamedSession) must also not carry the old
// session's standing goal into the fresh one — same bug, same fix, different
// entry point than the startup chooser.
func TestNewNamedSessionClearsGoal(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	a.setGoal("finish the old thing")
	if err := a.saveGoal(); err != nil {
		t.Fatal(err)
	}

	if err := a.newNamedSession("fresh-thread", false); err != nil {
		t.Fatal(err)
	}

	if a.goal.Text != "" {
		t.Errorf("goal survived /new: %+v", a.goal)
	}
	if _, err := os.Stat(a.goalPath()); err == nil {
		t.Error("goal.json should be removed by /new")
	}
}

func TestAtFileCompletion(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"src/main.go", "src/model.go", "README.md"} {
		os.WriteFile(filepath.Join(dir, filepath.FromSlash(p)), []byte("x"), 0o644)
	}
	c := config.Default()
	c.Workspace = dir
	c.File = config.FilePolicy{Default: "allow", Jail: "."}
	e, err := policy.New(c)
	if err != nil {
		t.Fatal(err)
	}
	a := &app{cfg: c, pol: e}

	if _, matches := a.completePath("README"); len(matches) != 1 || matches[0] != "README.md" {
		t.Errorf("README → %v, want [README.md]", matches)
	}
	if lcp, matches := a.completePath("src/m"); len(matches) != 2 || lcp != "src/m" {
		t.Errorf("src/m → lcp %q matches %v, want src/m + 2", lcp, matches)
	}

	// Tab on "@src/mai" completes to the single file.
	m := &tuiModel{input: textarea.New(), app: a}
	m.input.SetValue("look at @src/mai")
	m.completeAtFile()
	if m.input.Value() != "look at @src/main.go " {
		t.Errorf("completeAtFile → %q, want 'look at @src/main.go '", m.input.Value())
	}
}

func TestZaiProvider(t *testing.T) {
	t.Setenv("ZAI_API_KEY", "zk-test")
	l, ok := config.ResolveProvider(config.Config{}, "zai")
	if !ok || l.BaseURL != "https://api.z.ai/api/paas/v4" || l.Model != "glm-5.2" || l.APIKey != "zk-test" {
		t.Errorf("ResolveProvider(zai) = %+v,%v — want the template + env key", l, ok)
	}
	// GLM thinking is binary: off → disabled, any level → enabled.
	if s, ok := reasoningShape("zai", "off"); !ok || !strings.Contains(string(s), "disabled") {
		t.Errorf("zai off = %s,%v", s, ok)
	}
	if s, ok := reasoningShape("zai", "high"); !ok || !strings.Contains(string(s), "enabled") {
		t.Errorf("zai high = %s,%v", s, ok)
	}
}

// The /config "add provider" row opens an IN-PANEL form (no dump back to the
// prompt): name → URL → model → key, esc steps back, save registers the provider.
func TestConfigAddProviderFlow(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // SaveProviders writes the global config
	m := &tuiModel{state: stConfig, width: 100, input: textarea.New(),
		app: &app{cfg: config.Default(), workspace: t.TempDir()}}
	for i, k := range cfgKeys() { // put the cursor on the add-provider row
		if k == "addprovider" {
			m.cfgCursor = i
		}
	}
	typeIn := func(s string) {
		for _, r := range s {
			m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		}
	}
	enter := func() { m.handleKey(tea.KeyMsg{Type: tea.KeyEnter}) }

	m.configActivate()
	if m.cfgPhase != cfgPhaseName {
		t.Fatalf("activate → phase %d, want name form", m.cfgPhase)
	}
	enter() // empty name is refused
	if m.cfgPhase != cfgPhaseName {
		t.Fatal("empty name must not advance")
	}
	typeIn("ollama")
	enter()
	typeIn("localhost:11434/v1") // no scheme — must be refused
	enter()
	if m.cfgPhase != cfgPhaseURL {
		t.Fatal("URL without a scheme must not advance")
	}
	if m.cfgDraft.err == "" {
		t.Error("a refused URL must say why")
	}
	m.cfgDraft.url = newTextField("http://localhost:11434/v1", false)
	enter()
	enter() // model: optional, skip
	enter() // key: optional (keyless), save
	if m.cfgPhase != cfgPhaseList {
		t.Errorf("after save → phase %d, want back at the list", m.cfgPhase)
	}
	if m.state != stConfig {
		t.Errorf("must stay IN the panel, state=%v", m.state)
	}
	p, ok := m.app.cfg.Providers["ollama"]
	if !ok || p.BaseURL != "http://localhost:11434/v1" || p.APIKey != "" {
		t.Errorf("provider not saved keyless: %+v ok=%v", p, ok)
	}

	// esc from the first field returns to the list, not out of the panel
	m.configActivate()
	m.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
	if m.cfgPhase != cfgPhaseList || m.state != stConfig {
		t.Errorf("esc → phase %d state %v, want list inside the panel", m.cfgPhase, m.state)
	}
}

// Re-opening "add provider" and typing the name of an ALREADY-configured custom
// provider must prefill its current base URL/model — otherwise the same form is
// unusable for editing (the user would have to retype the exact original URL
// from memory, with no way to see what it currently is), and a key already on
// file must survive an edit that leaves the key field blank.
func TestConfigAddProviderFlowPrefillsExistingForEdit(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := &tuiModel{state: stConfig, width: 100, input: textarea.New(),
		app: &app{cfg: config.Default(), workspace: t.TempDir()}}
	m.app.cfg.Providers = map[string]config.LLM{
		"ollama": {BaseURL: "http://localhost:11434/v1", Model: "llama3", APIKey: "sk-existing"},
	}
	for i, k := range cfgKeys() {
		if k == "addprovider" {
			m.cfgCursor = i
		}
	}
	typeIn := func(s string) {
		for _, r := range s {
			m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		}
	}
	enter := func() { m.handleKey(tea.KeyMsg{Type: tea.KeyEnter}) }

	m.configActivate() // opens the form fresh
	typeIn("ollama")
	enter() // name → URL: should prefill from the existing entry
	if m.cfgDraft.url.value() != "http://localhost:11434/v1" || m.cfgDraft.model.value() != "llama3" {
		t.Fatalf("editing an existing provider must prefill url/model, got draft=%+v", m.cfgDraft)
	}
	accent := lipgloss.NewStyle()
	if hdr := m.renderAddProviderForm(accent)[0]; !strings.Contains(hdr, "edit") || !strings.Contains(hdr, "ollama") {
		t.Errorf("header should announce editing the existing provider, got %q", hdr)
	}
	enter()           // keep the prefilled URL unchanged
	typeIn("-vision") // append to the prefilled model instead of retyping it
	enter()
	enter() // leave the key field blank — must NOT clear the existing key

	p, ok := m.app.cfg.Providers["ollama"]
	if !ok || p.BaseURL != "http://localhost:11434/v1" {
		t.Errorf("base URL should be preserved when re-saved unchanged, got %+v", p)
	}
	if p.Model != "llama3-vision" {
		t.Errorf("model should be the edited value, got %q", p.Model)
	}
	if p.APIKey != "sk-existing" {
		t.Errorf("blank key field on edit must keep the existing key, got %q", p.APIKey)
	}
}

// insertedText is the shared helper the hand-rolled single-line fields (config
// panel, agents panel, reverse-search) use instead of the textarea widget. A
// bracketed paste arrives as ONE KeyMsg carrying every pasted rune, wrapped in
// "[...]" by k.String() (so it can't match key bindings) — the old
// `len(k.String()) == 1` gate silently dropped every paste, and even a single
// non-ASCII typed rune (len() counts bytes, not runes).
func TestInsertedText(t *testing.T) {
	// A normal single ASCII keystroke: typing must keep working.
	if s, ok := insertedText(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}}); !ok || s != "a" {
		t.Errorf("typed 'a' = %q, %v", s, ok)
	}
	// A single NON-ASCII keystroke (multi-byte in UTF-8) — the byte-length gate
	// would have silently dropped this too.
	if s, ok := insertedText(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'ы'}}); !ok || s != "ы" {
		t.Errorf("typed 'ы' = %q, %v", s, ok)
	}
	// A multi-character PASTE (the operator's exact bug): the whole burst must
	// come through, not get silently dropped.
	key := "0ff775ae59909cbbb5ba6188fd5f98d8"
	if s, ok := insertedText(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(key), Paste: true}); !ok || s != key {
		t.Errorf("pasted key = %q, %v, want %q", s, ok, key)
	}
	// A non-printable key (e.g. an arrow) must not be treated as text.
	if _, ok := insertedText(tea.KeyMsg{Type: tea.KeyUp}); ok {
		t.Error("KeyUp should not be insertable text")
	}
	// An alt-held rune is a shortcut, not text — preserved from the old gate.
	if _, ok := insertedText(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}, Alt: true}); ok {
		t.Error("alt+x should not be insertable text")
	}
}

// The agents-panel profile-name field is another hand-rolled input that used
// the same byte-length gate — a pasted name must land whole, not vanish.
func TestAgentsNameKeyAcceptsPaste(t *testing.T) {
	m := &tuiModel{}
	m.agentsNameKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("code-reviewer"), Paste: true})
	if m.agDraft.name != "code-reviewer" {
		t.Errorf("pasted profile name = %q, want %q", m.agDraft.name, "code-reviewer")
	}
}

// Regression for the operator's exact report: pasting an API key (or Base URL)
// into the /config add-provider form must land in full, not silently vanish.
func TestConfigAddProviderAcceptsPastedKey(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := &tuiModel{state: stConfig, width: 100, input: textarea.New(),
		app: &app{cfg: config.Default(), workspace: t.TempDir()}}
	for i, k := range cfgKeys() {
		if k == "addprovider" {
			m.cfgCursor = i
		}
	}
	paste := func(s string) {
		m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s), Paste: true})
	}
	enter := func() { m.handleKey(tea.KeyMsg{Type: tea.KeyEnter}) }

	m.configActivate()
	paste("mygateway")
	enter()
	paste("https://airllm.example.com/v1") // pasted Base URL, not typed
	enter()
	enter()                                            // model: optional, skip
	paste("air_prod_0ff775ae59909cbbb5ba6188fd5f98d8") // pasted API key
	enter()

	p, ok := m.app.cfg.Providers["mygateway"]
	if !ok || p.BaseURL != "https://airllm.example.com/v1" {
		t.Fatalf("pasted Base URL lost: %+v ok=%v", p, ok)
	}
	if p.APIKey != "air_prod_0ff775ae59909cbbb5ba6188fd5f98d8" {
		t.Errorf("pasted API key lost: got %q", p.APIKey)
	}
}

// ctxMeter thresholds: empty without data, dim under 50%, warn at ≥50%, red⚠ at
// the auto-compact line (the styles degrade to plain text in tests).
func TestCtxMeterFor(t *testing.T) {
	if got := ctxMeterFor(0, 1000, 0.75); got != "" {
		t.Errorf("no usage → %q, want empty", got)
	}
	if got := ctxMeterFor(500, 0, 0.75); got != "" {
		t.Errorf("no window → %q, want empty", got)
	}
	for _, c := range []struct {
		used int
		want string
	}{{300, "ctx 30%"}, {600, "ctx 60%"}, {800, "ctx 80%⚠"}} {
		if got := ctxMeterFor(c.used, 1000, 0.75); !strings.Contains(got, c.want) {
			t.Errorf("used=%d → %q, want it to contain %q", c.used, got, c.want)
		}
	}
	// memory "raw" passes ratio<=0 — fill still shows, but never turns red.
	if got := ctxMeterFor(950, 1000, 0); strings.Contains(got, "⚠") {
		t.Errorf("ratio<=0 (raw memory) → %q, want no auto-compact warning", got)
	}
}

// tailWriter builds a BoundedTailWriter pre-loaded with s, for tests that call
// externalResult directly (it takes writers, not strings, since they're
// bounded as output streams in).
func tailWriter(max int, s string) *textutil.BoundedTailWriter {
	w := textutil.NewBoundedTailWriter(max)
	w.Write([]byte(s))
	return w
}

// externalResult keeps the parent's context lean: stdout tail always, stderr only
// on failure, diff summary with the /diff pointer.
func TestExternalResult(t *testing.T) {
	ok := externalResult("codex", tailWriter(maxExternalStdout, "did the thing"), tailWriter(maxExternalStderr, "warn noise"), "1 file changed", nil, nil)
	if !strings.Contains(ok, "did the thing") || strings.Contains(ok, "warn noise") {
		t.Errorf("success must include stdout, not stderr:\n%s", ok)
	}
	if !strings.Contains(ok, "1 file changed") || !strings.Contains(ok, "/diff") {
		t.Errorf("diff summary + /diff pointer missing:\n%s", ok)
	}
	bad := externalResult("codex", tailWriter(maxExternalStdout, "partial"), tailWriter(maxExternalStderr, "boom"), "", nil, fmt.Errorf("exit 1"))
	if !strings.Contains(bad, "boom") {
		t.Errorf("failure must include the stderr tail:\n%s", bad)
	}
	long := externalResult("codex", tailWriter(maxExternalStdout, strings.Repeat("x", maxExternalStdout+500)), tailWriter(maxExternalStderr, ""), "", nil, nil)
	if !strings.Contains(long, "…") {
		t.Error("oversized stdout should be tail-clipped with a marker")
	}
}

// While a task runs behind the /config panel, NOTHING may actually change:
// applying would re-wire the agent the task is using. The keystroke is staged
// instead of refused (see TestConfigEditsStageWhileATaskRunsAndApplyWhenItEnds);
// what this pins is that staging really is inert until the task is over.
func TestConfigChangesNothingWhileBusy(t *testing.T) {
	setHome(t, t.TempDir()) // a row that did apply would save to the real config
	m := &tuiModel{state: stConfig, width: 80, input: textarea.New(),
		app: &app{cfg: config.Default(), workspace: t.TempDir()}}
	m.cancel = func() {} // a live task
	before := m.app.cfg
	for _, key := range cfgKeys() {
		cfgCursorTo(t, m, key)
		m.configActivate()
	}
	if m.app.cfg.Provider != before.Provider || m.app.cfg.File.Default != before.File.Default ||
		m.app.cfg.GoalMaxReturns != before.GoalMaxReturns || m.app.cfg.GoalNudge != before.GoalNudge ||
		m.app.cfg.Memory != before.Memory || m.app.cfg.Offline != before.Offline ||
		m.app.cfg.ApprovalWaitSeconds != before.ApprovalWaitSeconds {
		t.Error("a setting changed while a task was running — staged edits must stay inert until it ends")
	}
	if m.state != stConfig {
		t.Errorf("state = %v, want stConfig — no row may drop out of the panel mid-task", m.state)
	}
}

// A type-ahead queued during a NON-task async op (compact/update/model/skills)
// must run when the op finishes — it used to sit in the queue forever.
func TestAsyncOpsDrainQueue(t *testing.T) {
	m := &tuiModel{state: stRunning, width: 80, input: textarea.New(),
		app: &app{cfg: config.Default(), workspace: t.TempDir()}}
	m.app.client = llm.NewOpenAIClient(config.LLM{})
	m.queued = []string{"/help"}
	m.Update(updateDoneMsg{text: "done"})
	if len(m.queued) != 0 {
		t.Errorf("queue not drained after an async op: %v", m.queued)
	}
	if m.state != stIdle {
		t.Errorf("state = %v, want stIdle", m.state)
	}
	if !strings.Contains(strings.Join(m.history, "\n"), "commands") {
		t.Error("the queued /help should have executed on drain")
	}
}

// /rate goes async, which stops the queue drain; its result resumes it when the
// UI is idle — and leaves a task the user started meanwhile alone.
func TestRateResultResumesTheQueue(t *testing.T) {
	m := &tuiModel{state: stIdle, width: 80, input: textarea.New(),
		app: &app{cfg: config.Default(), workspace: t.TempDir()}}
	m.app.client = llm.NewOpenAIClient(config.LLM{})
	m.queued = []string{"/help"}
	m.Update(rateDoneMsg{lines: []string{"thank you"}})
	if len(m.queued) != 0 || !strings.Contains(strings.Join(m.history, "\n"), "commands") {
		t.Errorf("the queue after /rate did not run: %v", m.queued)
	}

	busy := &tuiModel{state: stRunning, width: 80, input: textarea.New(),
		app: &app{cfg: config.Default(), workspace: t.TempDir()}}
	busy.queued = []string{"/help"}
	busy.Update(rateDoneMsg{lines: []string{"thank you"}})
	if busy.state != stRunning || len(busy.queued) != 1 {
		t.Errorf("a rating result disturbed a running task: state %v, queue %v", busy.state, busy.queued)
	}
}

// With the judge loop off (/goal off) a clean finish must mark the goal done —
// otherwise the startup resume prompt nags forever. Cancelled runs stay incomplete.
// With the judge loop off (ttl 0) a clean reply used to count as completion and
// delete the goal. That is a second way to close a goal without any verdict:
// an unrelated question, or an empty reply accepted after its nudge, silently
// deleted an untouched goal. "Don't pursue it automatically" is not "the next
// thing you say finishes it" — the user closes it with /goal clear.
func TestGoalSurvivesACleanReplyWithTheJudgeOff(t *testing.T) {
	a := &app{cfg: config.Default(), workspace: t.TempDir()}
	a.cfg.GoalMaxReturns = 0 // judge loop off
	a.goal = goalState{Text: "ship it", Status: "active"}
	a.finishGoal(agent.Transcript{}) // clean finish, no verdict
	if a.goal.Text != "ship it" {
		t.Errorf("a clean reply deleted an unjudged goal, got %+v", a.goal)
	}
	if a.goal.Status != "incomplete" {
		t.Errorf("status = %q, want incomplete (still there, resumable)", a.goal.Status)
	}
	// A confirmed verdict still closes it, ttl or no ttl.
	a.goal = goalState{Text: "ship it", Status: "active"}
	a.finishGoal(agent.Transcript{GoalMet: true})
	if a.goal.Text != "" || a.goal.Status != "" {
		t.Errorf("a confirmed goal should be cleared, got %+v", a.goal)
	}
	a.goal = goalState{Text: "ship it", Status: "active"}
	a.finishGoal(agent.Transcript{Cancelled: true})
	if a.goal.Status != "incomplete" {
		t.Errorf("cancelled run → %q, want incomplete", a.goal.Status)
	}
}

// Fire-and-forget: agent.run(background=true) returns an ack at once, the job
// runs detached, /jobs tracks it, and injectJobResults folds the result into the
// conversation at the next turn boundary.
// A background job's config resolution must happen synchronously, BEFORE its
// goroutine starts — not lazily inside it. a.cfg.Agents is a map: resolving it
// concurrently with a config-mutating command (e.g. /ai add, simulated here)
// is a Go runtime panic, not just a stale read; -race must also see no data
// race on it.
func TestSpawnAgentBackgroundResolvesBeforeGoroutine(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.Agents = map[string]config.AgentProfile{
		"echo": {Kind: "external", Command: "echo", Args: []string{"ok:", "{task}"}},
	}
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}

	if _, err := a.spawnAgentBackground(context.Background(), "echo", "race me", ""); err != nil {
		t.Fatal(err)
	}
	// This must be safe the instant spawnAgentBackground returns — its
	// resolution already happened synchronously above, so the job's own
	// goroutine never touches a.cfg.Agents again.
	a.cfg.Agents["new-one"] = config.AgentProfile{Kind: "external", Command: "true"}

	for i := 0; i < 100 && a.jobsPending() > 0; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if list := strings.Join(a.jobsCommand(""), "\n"); !strings.Contains(list, "✓ #1") {
		t.Fatalf("job not finished ok:\n%s", list)
	}
}

// TestSpawnAgentBackgroundReasoningNoMapRace: a.cfg.Reasoning is a live map that
// /reasoning mutates (applyReasoning) from the foreground with no lock. Before
// the fix, runSpawnPlan re-resolved reasoning params from INSIDE the background
// job's own goroutine (a.withReasoning → a.cfg.Reasoning), so a job running
// concurrently with a foreground /reasoning command was a concurrent map
// read+write — a crash under -race, not just a stale value. The fix resolves
// reasoning synchronously in resolveSpawn (same goroutine as this test's driver
// loop, exactly like the a.cfg.Agents case above), so runSpawnPlan's own
// goroutine never touches the map again. This test launches many background
// jobs back-to-back, mutating a.cfg.Reasoning after each launch — like /reasoning
// firing while a previously-launched job is still running in the background —
// and must be -race clean.
func TestSpawnAgentBackgroundReasoningNoMapRace(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(2 * time.Millisecond) // keep jobs in flight long enough to overlap
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"done"}}]}`)
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.LLM.BaseURL = srv.URL + "/v1"
	cfg.LLM.Type = "" // plain OpenAI-compat (skip LM Studio detection)
	cfg.Agents = map[string]config.AgentProfile{"loc": {Provider: "local"}}
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}

	key := "local/" + a.cfg.LLM.Model
	for i := 0; i < 50; i++ {
		if _, err := a.spawnAgentBackground(context.Background(), "loc", "go", ""); err != nil {
			t.Fatal(err)
		}
		// Simulates /reasoning's applyReasoning mutating the same map, from the
		// same (foreground) goroutine that launched the job above — while
		// earlier jobs' own goroutines may still be running runSpawnPlan.
		if a.cfg.Reasoning == nil {
			a.cfg.Reasoning = map[string]json.RawMessage{}
		}
		if i%2 == 0 {
			a.cfg.Reasoning[key] = json.RawMessage(`{"reasoning_effort":"high"}`)
		} else {
			delete(a.cfg.Reasoning, key)
		}
	}
	for i := 0; i < 500 && a.jobsPending() > 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
}

// TestSpawnAgentBackgroundExternalDirNoRace: unlike the LLM-delegate branch of
// resolveSpawn (already fixed — see the two tests above), the external-agent
// branch deferred directory resolution to spawnExternalAgent itself, which read
// a.workdir (via a.effectiveDir()) from INSIDE the background job's own
// goroutine — racing a foreground /cd (a plain unlocked write to a.workdir)
// dispatched while the job was still starting up. The fix resolves dir
// synchronously in resolveSpawn instead, exactly like the LLM branch, so the
// job's own goroutine never touches a.workdir again. This test launches many
// background external-agent jobs with no explicit dir, immediately mutating
// a.workdir in a tight loop right after each dispatch (simulating /cd racing a
// just-dispatched job), and must be -race clean.
func TestSpawnAgentBackgroundExternalDirNoRace(t *testing.T) {
	ws := t.TempDir()
	other := filepath.Join(ws, "other")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Workspace = ws
	cfg.Agents = map[string]config.AgentProfile{
		"echo": {Kind: "external", Command: "echo", Args: []string{"ok:", "{task}"}},
	}
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: ws, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 50; i++ {
		if _, err := a.spawnAgentBackground(context.Background(), "echo", "race me", ""); err != nil {
			t.Fatal(err)
		}
		// Simulates /cd firing from the foreground right after dispatch — a
		// plain unlocked write to a.workdir — while the just-launched job's own
		// goroutine may still be starting up.
		for j := 0; j < 200; j++ {
			if j%2 == 0 {
				a.workdir = other
			} else {
				a.workdir = ws
			}
		}
	}

	for i := 0; i < 500 && a.jobsPending() > 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
}

// TestRunSpawnPlanTracerNoRace: wire() unconditionally reassigns a.tracer (a
// fresh trace.Multi(a.fileTracer, a.uiTracer)) with no lock on EVERY call —
// not just at startup. wire() is invoked from 30+ places throughout a live
// process (config-panel toggles, /model, /rename, skill toggles, session
// switches...). Before the fix, runSpawnPlan read a.tracer directly (passed
// into agent.New, and again via a.emit), so a background job's own goroutine
// running runSpawnPlan raced any wire() call happening on the foreground
// meanwhile — a data race under -race, not just a stale value. The fix
// captures a.tracer into spawnPlan.tracer synchronously in resolveSpawn (same
// goroutine as this test's driver loop), exactly like the reasoning params
// above, so runSpawnPlan's own goroutine never touches a.tracer again. This
// test launches many runSpawnPlan calls in their own goroutines back-to-back,
// calling wire() after each launch — like a foreground settings change firing
// while a previously-launched job is still running in the background — and
// must be -race clean.
func TestRunSpawnPlanTracerNoRace(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(2 * time.Millisecond) // keep runs in flight long enough to overlap wire()
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"done"}}]}`)
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.LLM.BaseURL = srv.URL + "/v1"
	cfg.LLM.Type = "" // plain OpenAI-compat (skip LM Studio detection)
	cfg.Agents = map[string]config.AgentProfile{"loc": {Provider: "local"}}
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		plan, external, _, err := a.resolveSpawn("loc", "")
		if err != nil {
			t.Fatal(err)
		}
		if external {
			t.Fatal("expected an LLM sub-agent plan")
		}
		wg.Add(1)
		go func(p spawnPlan) {
			defer wg.Done()
			_, _ = a.runSpawnPlan(context.Background(), p, "go", nil)
		}(plan)
		// Simulates a foreground settings change (e.g. /model, a config-panel
		// toggle) firing right after launch — while earlier launches' own
		// goroutines may still be running runSpawnPlan.
		if err := a.wire(); err != nil {
			t.Fatal(err)
		}
	}
	wg.Wait()
}

// TestSpawnAgentBackgroundTracerNoRace: TestRunSpawnPlanTracerNoRace (above)
// covers runSpawnPlan's OWN a.tracer read, but OTHER job-lifecycle code running
// in the SAME background goroutine also read a.tracer live, via a.emit — jobs.go's
// own "job_done" emit, and (for an external-agent profile) spawnExternalAgent's
// "subagent"/"subagent_done" emits, since spawnExternalAgent runs from inside
// spawnAgentBackground's launched goroutine too. Before the fix, both raced any
// wire() call happening on the foreground meanwhile — a data race under -race,
// not just a stale value. The fix carries the tracer captured synchronously in
// resolveSpawn (plan.tracer) all the way through: onto the job itself
// (job.tracer) for job_done, and as an explicit parameter into spawnExternalAgent
// for subagent/subagent_done — so nothing running inside a background job's own
// goroutine ever touches a.tracer again. This test launches many background
// jobs of BOTH kinds — an LLM-delegate profile and an external-agent profile —
// calling wire() right after each dispatch, like a foreground settings change
// firing while earlier jobs' own goroutines are still running, and must be
// -race clean.
func TestSpawnAgentBackgroundTracerNoRace(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(2 * time.Millisecond) // keep runs in flight long enough to overlap wire()
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"done"}}]}`)
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.LLM.BaseURL = srv.URL + "/v1"
	cfg.LLM.Type = "" // plain OpenAI-compat (skip LM Studio detection)
	cfg.Agents = map[string]config.AgentProfile{
		"loc":  {Provider: "local"},
		"echo": {Kind: "external", Command: "echo", Args: []string{"ok:", "{task}"}},
	}
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 50; i++ {
		profile := "loc"
		if i%2 == 0 {
			profile = "echo"
		}
		if _, err := a.spawnAgentBackground(context.Background(), profile, "race me", ""); err != nil {
			t.Fatal(err)
		}
		// Simulates a foreground settings change (e.g. /model, a config-panel
		// toggle) firing right after each dispatch — while earlier jobs' own
		// goroutines may still be running job_done / spawnExternalAgent.
		if err := a.wire(); err != nil {
			t.Fatal(err)
		}
	}

	for i := 0; i < 500 && a.jobsPending() > 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
}

// TestSpawnAgentBackgroundPriceOverridesNoRace: addSessionCost, called from
// runSpawnPlan's background-job goroutine to record a sub-agent's spend, used
// to resolve price overrides by calling a.priceOverrides() while holding
// costMu — which reads a.cfg.Prices live. costMu only serializes
// addSessionCost/sessionCost against each other; it does nothing to protect
// a.cfg itself from reconfigure() (the /login path), which reassigns a.cfg
// WHOLESALE (a.cfg = cfg) with no lock at all. Before the fix, a background
// job's cost-accrual racing a concurrent /login was a data race under -race,
// not just a stale value. The fix resolves price overrides synchronously in
// resolveSpawn (plan.priceOverrides) — exactly like reasoning params and the
// tracer above — so runSpawnPlan's own goroutine never reads a.cfg.Prices
// again; addSessionCost now takes the overrides as a parameter instead of
// resolving them itself. This test launches many background jobs back-to-back,
// reassigning a.cfg wholesale right after each dispatch — like /login firing
// while a previously-launched job is still running in the background — and
// must be -race clean.
func TestSpawnAgentBackgroundPriceOverridesNoRace(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(2 * time.Millisecond) // keep jobs in flight long enough to overlap
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"done"}}]}`)
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.LLM.BaseURL = srv.URL + "/v1"
	cfg.LLM.Type = "" // plain OpenAI-compat (skip LM Studio detection)
	cfg.Agents = map[string]config.AgentProfile{"loc": {Provider: "local"}}
	kb, _ := knowledge.Open("")
	usg, _ := usage.Open("") // in-memory — a.usage != nil is what gates the addSessionCost call
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, usage: usg,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 50; i++ {
		if _, err := a.spawnAgentBackground(context.Background(), "loc", "go", ""); err != nil {
			t.Fatal(err)
		}
		// Simulates reconfigure()'s /login path reassigning a.cfg wholesale, from
		// the same (foreground) goroutine that launched the job above — while
		// earlier jobs' own goroutines may still be running runSpawnPlan.
		next := cfg
		if i%2 == 0 {
			next.Prices = map[string][2]float64{"local/" + cfg.LLM.Model: {1, 2}}
		}
		a.cfg = next
	}
	for i := 0; i < 500 && a.jobsPending() > 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
}

func TestBackgroundJobLifecycle(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.Agents = map[string]config.AgentProfile{
		"echo":  {Kind: "external", Command: "echo", Args: []string{"ok:", "{task}"}},
		"sleep": {Kind: "external", Command: "sleep", Timeout: 30},
	}
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}

	ack, err := a.spawnAgentBackground(context.Background(), "echo", "ping the thing", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ack, "job #1") {
		t.Errorf("ack = %q, want an immediate job #1 acknowledgement", ack)
	}
	for i := 0; i < 100 && a.jobsPending() > 0; i++ { // wait for the detached run
		time.Sleep(20 * time.Millisecond)
	}
	list := strings.Join(a.jobsCommand(""), "\n")
	if !strings.Contains(list, "✓ #1") {
		t.Fatalf("job not finished ok:\n%s", list)
	}
	if full := strings.Join(a.jobsCommand("result 1"), "\n"); !strings.Contains(full, "ok: ping the thing") {
		t.Errorf("/jobs result = %q", full)
	}

	// next turn boundary: the result lands in the conversation exactly once,
	// as an ordinary append that leaves earlier /rewind checkpoints valid
	before, gen := a.ag.SessionLen(), a.ag.HistoryGen()
	a.injectJobResults()
	if a.ag.HistoryGen() != gen {
		t.Error("injecting a job note reshaped history — every earlier /rewind checkpoint is invalidated")
	}
	h := a.ag.History()
	if len(h) != before+1 || !strings.Contains(h[len(h)-1].Content, "ok: ping the thing") {
		t.Fatalf("result not injected into history")
	}
	a.injectJobResults()
	if a.ag.SessionLen() != before+1 {
		t.Error("re-injection must not duplicate the note")
	}

	// unknown profile fails NOW, not silently inside a job
	if _, err := a.spawnAgentBackground(context.Background(), "zzz-nope-xyz", "x", ""); err == nil {
		t.Error("unknown profile must fail immediately")
	}

	// kill: a long job is cancelled and records a failure outcome
	if _, err := a.spawnAgentBackground(context.Background(), "sleep", "25", ""); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond) // let it start
	if out := strings.Join(a.jobsCommand("kill 2"), " "); !strings.Contains(out, "cancelling") {
		t.Fatalf("kill = %q", out)
	}
	for i := 0; i < 100 && a.jobsPending() > 0; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if list := strings.Join(a.jobsCommand(""), "\n"); !strings.Contains(list, "✖ #2") {
		t.Errorf("killed job should record failure:\n%s", list)
	}
}

// The agent tool routes background=true to the fire-and-forget spawn func.
func TestAgentToolBackgroundRouting(t *testing.T) {
	var fg, bg bool
	tl := tool.NewAgent(
		func(_ context.Context, _, _, _ string) (string, error) { fg = true; return "fg", nil },
		func(_ context.Context, _, _, _ string) (string, error) { bg = true; return "bg", nil },
	)
	tl.Call(context.Background(), "run", map[string]any{"profile": "p", "task": "t", "background": true})
	if !bg || fg {
		t.Errorf("background=true → bg func, got fg=%v bg=%v", fg, bg)
	}
	fg, bg = false, false
	tl.Call(context.Background(), "run", map[string]any{"profile": "p", "task": "t"})
	if !fg || bg {
		t.Errorf("default → foreground func, got fg=%v bg=%v", fg, bg)
	}
}

// The stAgents panel must not funnel an external profile into the LLM builder
// (that would silently convert it) — enter hands off to its add-tool line; the
// "+ add CLI tool" row hands off to the scan + prefill.
func TestAgentsPanelExternalRows(t *testing.T) {
	cfg := config.Default()
	cfg.Agents = map[string]config.AgentProfile{"codex": {Kind: "external", Command: "codex", Args: []string{"exec", "{task}"}}}
	m := &tuiModel{state: stAgents, input: textarea.New(), app: &app{cfg: cfg, workspace: t.TempDir()}}

	// enter on the external profile → prefilled add-tool line, panel closed
	m.agCursor = 0
	m.agentsKey(tea.KeyMsg{Type: tea.KeyEnter})
	if m.state != stIdle || m.input.Value() != "/agents add-tool codex codex exec {task}" {
		t.Errorf("external edit → state=%v input=%q", m.state, m.input.Value())
	}

	// the "+ add CLI tool" row (after the profile and "+ add new") → in-panel picker
	binDir := t.TempDir() // a fake `codex` on PATH so the picker sees ✓ installed
	testScript(t, binDir, "codex", "exit 0", "exit /b 0")
	t.Setenv("PATH", binDir)
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // add-tool persists via SaveAgents

	m.state, m.agPhase = stAgents, agList
	m.input.SetValue("")
	m.agCursor = 2 // 1 profile, then "add new", then "add CLI tool"
	m.agentsKey(tea.KeyMsg{Type: tea.KeyEnter})
	if m.state != stAgents || m.agPhase != agPickTool {
		t.Fatalf("add-CLI-tool row → state=%v phase=%v, want the in-panel picker", m.state, m.agPhase)
	}
	if !m.agInstalled["codex"] || m.agInstalled["gemini"] {
		t.Errorf("PATH scan wrong: %v (fake codex installed, gemini not)", m.agInstalled)
	}

	// enter on a NOT-installed CLI refuses and stays in the picker
	m.agCursor = 2 // gemini
	m.agentsKey(tea.KeyMsg{Type: tea.KeyEnter})
	if m.agPhase != agPickTool {
		t.Error("picking a missing CLI must stay in the picker")
	}

	// enter on the installed one registers it and returns to the list
	delete(m.app.cfg.Agents, "codex") // drop the pre-seeded profile; re-add via picker
	m.agCursor = 0                    // codex
	m.agentsKey(tea.KeyMsg{Type: tea.KeyEnter})
	if m.agPhase != agList {
		t.Errorf("after adding, phase=%v want back at the list", m.agPhase)
	}
	if p := m.app.cfg.Agents["codex"]; p.Kind != "external" || p.Command != "codex" {
		t.Errorf("picker didn't register codex: %+v", p)
	}

	// the custom… row hands off to the freeform add-tool line
	m.agPhase, m.agCursor = agPickTool, len(externalCatalog)
	m.agentsKey(tea.KeyMsg{Type: tea.KeyEnter})
	if m.state != stIdle || m.input.Value() != "/agents add-tool " {
		t.Errorf("custom row → state=%v input=%q", m.state, m.input.Value())
	}
}

func TestAddToolCatalog(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // SaveAgents writes the global config
	a := &app{cfg: config.Default(), workspace: t.TempDir()}

	// bare add-tool lists the catalog with install markers
	list := strings.Join(a.agentsAddExternal(""), "\n")
	for _, want := range []string{"codex", "claude", "aider", "muse", "add-tool <name> <command>"} {
		if !strings.Contains(list, want) {
			t.Errorf("catalog listing missing %q:\n%s", want, list)
		}
	}

	// muse runs headless through `muse exec <prompt>` — the codex shape
	if got := strings.Join(catalogArgs("muse"), " "); got != "exec {task}" {
		t.Errorf("muse catalog args = %q, want %q", got, "exec {task}")
	}

	// one-word add of a known CLI: catalog flags; PATH check still applies
	out := strings.Join(a.agentsAddExternal("codex"), " ")
	if _, err := exec.LookPath("codex"); err != nil {
		if !strings.Contains(out, "not found in PATH") {
			t.Errorf("codex absent → want the PATH hint, got %q", out)
		}
	} else if _, ok := a.cfg.Agents["codex"]; !ok {
		t.Errorf("codex present → profile should be saved, got %q", out)
	}

	// one-word add of an unknown tool: asks for the full launch, lists the catalog
	out = strings.Join(a.agentsAddExternal("mystery"), " ")
	if !strings.Contains(out, "full launch") || !strings.Contains(out, "codex") {
		t.Errorf("unknown one-word add = %q", out)
	}

	// full form still works with any binary (echo is everywhere)
	out = strings.Join(a.agentsAddExternal("ek echo {task}"), " ")
	if !strings.Contains(out, "saved") {
		t.Fatalf("full form = %q", out)
	}
	if p := a.cfg.Agents["ek"]; p.Kind != "external" || p.Command != "echo" || len(p.Args) != 1 {
		t.Errorf("saved profile = %+v", p)
	}

	// an existing LLM profile is never silently clobbered by add-tool
	a.cfg.Agents["grok"] = config.AgentProfile{Provider: "openrouter", Model: "x-ai/grok"}
	out = strings.Join(a.agentsAddExternal("grok echo {task}"), " ")
	if !strings.Contains(out, "LLM profile") {
		t.Errorf("clobbering an LLM profile should be refused, got %q", out)
	}
	if a.cfg.Agents["grok"].Kind == "external" {
		t.Error("the LLM profile was overwritten")
	}
}

func TestExpandTaskArgs(t *testing.T) {
	// {{task}} must be replaced before {task} (it contains it) — no stray braces.
	got := expandTaskArgs([]string{"exec", "{{task}}", "--x={task}"}, "fix it")
	want := []string{"exec", "fix it", "--x=fix it"}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("arg %d = %q, want %q", i, got[i], want[i])
		}
	}
	// no placeholder anywhere → the task is appended
	got = expandTaskArgs([]string{"-p"}, "do x")
	if len(got) != 2 || got[1] != "do x" {
		t.Errorf("append fallback = %v, want [-p, do x]", got)
	}
	if got = expandTaskArgs(nil, "solo"); len(got) != 1 || got[0] != "solo" {
		t.Errorf("nil args = %v, want [solo]", got)
	}
}

// The external-agent approval must be its OWN category: an allow-session granted
// for ordinary sub-agent spawns must not silently cover unsandboxed CLI agents.
func TestExternalApprovalCategorySeparate(t *testing.T) {
	if approvalCategory("external agent") == approvalCategory("spawn agent") {
		t.Fatal("external agents must not share the spawn approval bucket")
	}
	a := &app{}
	a.allowSession("spawn agent") // user pressed 'a' on a normal spawn
	if a.sessionAllowed(approvalCategory("external agent")) {
		t.Error("allow-session for spawns leaked to external agents")
	}
}

// A background job (jobs.go) runs detached from the foreground task and can
// raise an approval after the foreground has already gone idle. The approvalMsg
// handler only auto-enters stApprove from stRunning, so that case is instead
// reached via ↑ from stIdle. Answering it must restore stIdle — not force
// stRunning with nothing actually running, which would wedge the UI forever
// (esc has no cancel to call, and nothing is left to flip the state back).
func TestApprovalRestoresPriorState(t *testing.T) {
	// Background job's approval, answered while the foreground was idle.
	m := &tuiModel{app: &app{}, bridge: newBridge(), state: stIdle, input: textarea.New()}
	m.pending = &approvalReq{kind: "run", detail: "go test ./...", reply: make(chan bool, 1)}

	m.handleKey(tea.KeyMsg{Type: tea.KeyUp}) // the documented idle → stApprove path
	if m.state != stApprove {
		t.Fatalf("↑ from stIdle with a pending approval should enter stApprove, got %v", m.state)
	}
	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}}) // answer it
	if m.state != stIdle {
		t.Errorf("answering a background job's approval raised while idle: state = %v, want stIdle", m.state)
	}

	// Normal case: an approval raised by the foreground task must still resume
	// stRunning once answered.
	m2 := &tuiModel{app: &app{}, bridge: newBridge(), state: stRunning, input: textarea.New()}
	m2.Update(approvalMsg(approvalReq{kind: "run", detail: "rm -rf tmp", reply: make(chan bool, 1)}))
	m2.handleKey(tea.KeyMsg{Type: tea.KeyUp})
	if m2.state != stApprove {
		t.Fatalf("↑ on an approval raised while running should enter stApprove, got %v", m2.state)
	}
	m2.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	if m2.state != stRunning {
		t.Errorf("answering an approval raised while running: state = %v, want stRunning", m2.state)
	}
}

// esc from stApprove ("back to typing; the approval stays pending") had the
// same hardcoded-stRunning bug as resolveApproval/approveSession — fixed
// alongside them, but esc itself was left untouched at the time.
func TestEscFromApprovalRestoresPriorState(t *testing.T) {
	m := &tuiModel{app: &app{}, bridge: newBridge(), state: stIdle, input: textarea.New()}
	m.pending = &approvalReq{kind: "run", detail: "go test ./...", reply: make(chan bool, 1)}

	m.handleKey(tea.KeyMsg{Type: tea.KeyUp}) // idle → stApprove, via a background job's approval
	if m.state != stApprove {
		t.Fatalf("↑ from stIdle with a pending approval should enter stApprove, got %v", m.state)
	}
	m.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
	if m.state != stIdle {
		t.Errorf("esc out of a background job's approval: state = %v, want stIdle", m.state)
	}

	m2 := &tuiModel{app: &app{}, bridge: newBridge(), state: stRunning, input: textarea.New()}
	m2.Update(approvalMsg(approvalReq{kind: "run", detail: "rm -rf tmp", reply: make(chan bool, 1)}))
	m2.handleKey(tea.KeyMsg{Type: tea.KeyUp})
	if m2.state != stApprove {
		t.Fatalf("↑ on an approval raised while running should enter stApprove, got %v", m2.state)
	}
	m2.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
	if m2.state != stRunning {
		t.Errorf("esc out of a foreground approval: state = %v, want stRunning", m2.state)
	}
}

// A background job's approval can interrupt a foreground task (preApprove=stRunning,
// stApprove); if the foreground task's OWN completion then arrives while that prompt
// is still showing, taskDoneMsg's m.state != stRunning branch defers finalization
// (m.taskDoneAway=true, m.cancel=nil — "finalize on panel close", see closePanel).
// resolveApproval/approveSession used to just restore m.preApprove (=stRunning)
// unconditionally, ignoring that deferred completion: the UI showed "running" with
// m.cancel already nil and nothing left to ever flip it back — permanently stuck,
// since only closePanel (never called by the approval modal's own close path) drained
// taskDoneAway. Answering the approval must finalize the deferred completion instead.
func TestApprovalCloseFinalizesDeferredTaskDone(t *testing.T) {
	newRunningModel := func() *tuiModel {
		m := &tuiModel{state: stRunning, input: textarea.New(), bridge: newBridge(), ctx: context.Background(), app: &app{cfg: config.Default()}}
		m.app.windowDetected = true // detectWindowCmd → nil (no probe)
		m.app.client = llm.NewOpenAIClient(config.LLM{})
		m.app.ag = agent.New(m.app.client, tool.NewRegistry(tool.NewCalc()), nil, nil, "", 5)
		return m
	}

	run := func(t *testing.T, answer func(m *tuiModel)) {
		t.Helper()
		m := newRunningModel()
		m.cancel = func() {} // the foreground task is running
		m.epoch = 1
		m.Update(approvalMsg(approvalReq{kind: "run", detail: "go test ./...", reply: make(chan bool, 1)}))
		m.handleKey(tea.KeyMsg{Type: tea.KeyUp}) // focus the prompt
		if m.state != stApprove || m.preApprove != stRunning {
			t.Fatalf("approval over a running task: state=%v preApprove=%v, want stApprove/stRunning", m.state, m.preApprove)
		}
		m.Update(taskDoneMsg{epoch: m.epoch}) // the foreground task finishes WHILE the prompt is showing
		if !m.taskDoneAway || m.cancel != nil {
			t.Fatalf("task finishing under the modal should set taskDoneAway and clear cancel: taskDoneAway=%v cancel=%v", m.taskDoneAway, m.cancel)
		}
		answer(m) // the user answers the approval
		if m.state != stIdle {
			t.Errorf("answering over a deferred task-done: state = %v, want stIdle (not stuck at stRunning)", m.state)
		}
		if m.taskDoneAway {
			t.Error("taskDoneAway must be drained on answering, not left stuck forever")
		}
		// The UI must not just look idle — a new task must actually be able to start.
		m.submit("go")
		if m.state != stRunning {
			t.Errorf("a new task should be able to start after the fix, state = %v", m.state)
		}
	}

	t.Run("y", func(t *testing.T) {
		run(t, func(m *tuiModel) { m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}}) })
	})
	t.Run("allow-session", func(t *testing.T) {
		run(t, func(m *tuiModel) { m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}}) })
	})
}

func TestTailClip(t *testing.T) {
	if got := textutil.Tail("short", 100); got != "short" {
		t.Errorf("under cap = %q", got)
	}
	long := strings.Repeat("щ", 100) // 2-byte runes — the cut lands mid-rune
	got := textutil.Tail(long, 51)
	if !utf8.ValidString(got) {
		t.Errorf("tailClip split a rune: %q", got)
	}
	if !strings.HasPrefix(got, "…") {
		t.Errorf("clipped tail should mark truncation: %q", got)
	}
}

func TestSpawnExternalAgent(t *testing.T) {
	ws := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = ws
	cfg.Agents = map[string]config.AgentProfile{
		"echo":  {Kind: "external", Command: "echo", Args: []string{"ok:", "{task}"}},
		"sleep": {Kind: "external", Command: "sleep", Timeout: 1},
	}
	a := &app{cfg: cfg, workspace: ws, approver: fixedApprover(true)}

	// dispatch goes through spawnAgent's Kind branch (no LLM provider needed)
	out, err := a.spawnAgent(context.Background(), "echo", "do the thing", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "ok: do the thing") {
		t.Errorf("output = %q, want the echoed task", out)
	}

	// denial refuses the launch — external agents ask even when spawns are relaxed
	a.cfg.Spawn.Default = "allow"
	a.approver = fixedApprover(false)
	if _, err := a.spawnAgent(context.Background(), "echo", "x", ""); err == nil || !strings.Contains(err.Error(), "denied") {
		t.Errorf("denied external agent = %v, want an error", err)
	}

	// a hung (interactive) CLI is killed at its timeout
	a.approver = fixedApprover(true)
	start := time.Now()
	_, err = a.spawnAgent(context.Background(), "sleep", "5", "")
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Errorf("timeout = %v, want timed out", err)
	}
	if time.Since(start) > 4*time.Second {
		t.Error("timeout did not kill the process promptly")
	}
}

// git diff --stat never lists a new file, so an external agent whose whole job
// was creating files reported no changes at all, and the parent could redo the
// work. Files that were already untracked before it ran are not its doing.
func TestExternalAgentReportsTheFilesItCreated(t *testing.T) {
	ws := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "init"}} {
		if out, err := exec.Command("git", append([]string{"-C", ws}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(ws, "before.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Workspace = ws
	cfg.Agents = map[string]config.AgentProfile{"mk": {Kind: "external", Command: "touch"}}
	a := &app{cfg: cfg, workspace: ws, approver: fixedApprover(true)}
	out, err := a.spawnAgent(context.Background(), "mk", "made.txt", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "--- new files ---\nmade.txt") {
		t.Errorf("result does not list the created file:\n%s", out)
	}
	// A name outside ASCII comes back as written, not git-quoted.
	if out, err = a.spawnAgent(context.Background(), "mk", "заметки.txt", ""); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "\nзаметки.txt") {
		t.Errorf("result does not list the non-ASCII file as written:\n%s", out)
	}
	if strings.Contains(out, "before.txt") {
		t.Errorf("result lists a file that was there before the agent ran:\n%s", out)
	}

	// An agent that commits what it made: nothing is untracked and the working
	// tree matches the index, yet the work has to show.
	commit := "git add committed.txt && git -c user.name=t -c user.email=t@t commit -q -m add"
	script := testScript(t, t.TempDir(), "commit", "echo hi > committed.txt && "+commit, "echo hi> committed.txt && "+commit)
	a.cfg.Agents["ci"] = config.AgentProfile{Kind: "external", Command: script}
	out, err = a.spawnAgent(context.Background(), "ci", "commit it", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "committed.txt") {
		t.Errorf("result does not show the file the agent committed:\n%s", out)
	}

	// The same in a repository with no commit yet: there is no HEAD to diff
	// against, and the work must still show.
	fresh := t.TempDir()
	if out, err := exec.Command("git", "-C", fresh, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	a.cfg.Workspace, a.workspace = fresh, fresh
	out, err = a.spawnAgent(context.Background(), "ci", "commit it", fresh)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "committed.txt") {
		t.Errorf("in a repository with no commit, the committed file does not show:\n%s", out)
	}
}

// External CLI agents run outside our sandbox with no read-only mode, so plan
// mode must refuse the launch outright — not just skip the outer "mutates"
// backstop that LLM sub-agents get via SetPlanMode. Prove it by asserting the
// command never actually ran (a marker file it would create is absent), not
// just that an error came back.
func TestSpawnExternalAgentBlockedInPlanMode(t *testing.T) {
	ws := t.TempDir()
	marker := filepath.Join(ws, "marker.txt")
	cfg := config.Default()
	cfg.Workspace = ws
	cfg.Agents = map[string]config.AgentProfile{
		"touch": {Kind: "external", Command: "touch", Args: []string{"{task}"}},
	}
	a := &app{cfg: cfg, workspace: ws, approver: fixedApprover(true)}
	a.planMode.Store(true)

	_, err := a.spawnAgent(context.Background(), "touch", marker, "")
	if err == nil || !strings.Contains(err.Error(), "plan mode") {
		t.Fatalf("external agent in plan mode = %v, want a plan-mode rejection", err)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Error("external agent ran and mutated the filesystem despite plan mode")
	}
}

func TestDiffCommand(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) {
		if err := exec.Command("git", append([]string{"-C", dir}, args...)...).Run(); err != nil {
			t.Skipf("git unavailable: %v", err)
		}
	}
	git("init")
	git("config", "user.email", "a@b.c")
	git("config", "user.name", "t")
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\n"), 0o644)
	git("add", "-A")
	git("commit", "-m", "init")
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("two\n"), 0o644) // modified
	os.WriteFile(filepath.Join(dir, "b.txt"), []byte("new\n"), 0o644) // untracked

	a := &app{cfg: config.Default(), workspace: dir}
	out := strings.Join(a.diffCommand(), "\n")
	for _, want := range []string{"a.txt", "+two", "b.txt"} {
		if !strings.Contains(out, want) {
			t.Errorf("/diff missing %q in:\n%s", want, out)
		}
	}
	// a non-repo dir → a clear message, not a crash
	a2 := &app{cfg: config.Default(), workspace: t.TempDir()}
	if !strings.Contains(strings.Join(a2.diffCommand(), " "), "git repo") {
		t.Errorf("/diff in a non-repo should say it needs a git repo")
	}
}

// A local .git/config binding core.fsmonitor to an arbitrary executable must
// never be executed by /diff's gitOut: internal/tool/git.go's git tool
// disables it on every invocation (see git.go's run()), but gitOut used to
// carry no such guard at all — a workspace's local config could silently run
// the hook as a subprocess with no approval gate (this path has none to
// begin with).
func TestGitOutDoesNotRunFsmonitorHook(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Skipf("git unavailable: %v\n%s", err, out)
		}
	}
	git("init")
	git("config", "user.email", "a@b.c")
	git("config", "user.name", "t")
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\n"), 0o644)
	git("add", "-A")
	git("commit", "-m", "init")
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("two\n"), 0o644) // modified, so diff has real work to do

	marker := filepath.Join(t.TempDir(), "marker")
	hook := filepath.Join(dir, "fsmonitor-hook.sh")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ntouch "+marker+"\nprintf '1\\0'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	git("config", "core.fsmonitor", hook)

	a := &app{cfg: config.Default(), workspace: dir}
	out := strings.Join(a.diffCommand(), "\n")
	if !strings.Contains(out, "a.txt") {
		t.Fatalf("/diff = %q, want the usual diff mentioning a.txt", out)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("/diff ran the configured fsmonitor hook (marker file created): gitOut doesn't disable core.fsmonitor")
	}
}

// A .gitattributes diff/textconv driver bound in the local git config must
// never be executed by /diff's gitOut either — same class of risk as the
// fsmonitor hook above, guarded in internal/tool/git.go by --no-textconv
// --no-ext-diff on its own "diff" calls.
func TestGitOutDoesNotRunTextconvDriver(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Skipf("git unavailable: %v\n%s", err, out)
		}
	}
	git("init")
	git("config", "user.email", "a@b.c")
	git("config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("data.bin diff=marker\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "data.bin"), []byte("v1\x00binary\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "-A")
	git("commit", "-m", "add data.bin")

	marker := filepath.Join(t.TempDir(), "marker")
	driver := filepath.Join(dir, "textconv-driver.sh")
	if err := os.WriteFile(driver, []byte("#!/bin/sh\ntouch "+marker+"\ncat \"$1\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	git("config", "diff.marker.textconv", driver)

	if err := os.WriteFile(filepath.Join(dir, "data.bin"), []byte("v2\x00binary\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	a := &app{cfg: config.Default(), workspace: dir}
	out := strings.Join(a.diffCommand(), "\n")
	if !strings.Contains(out, "data.bin") {
		t.Fatalf("/diff = %q, want it to mention data.bin", out)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("/diff ran the configured textconv driver (marker file created): gitOut doesn't pass --no-textconv/--no-ext-diff")
	}
}

// gitOut must never hang indefinitely: diffCommand calls it straight from the
// bubbletea UI goroutine, which has no timeout/cancellation of its own — a
// wedged git subprocess (a stuck fsmonitor hook, a hung external diff/merge
// tool) would otherwise freeze the whole TUI forever. This swaps in a fake
// "git" that just sleeps, and shrinks gitOutTimeout so the test doesn't have
// to wait out the real few-second default, to prove gitOut returns instead of
// blocking forever regardless of what the subprocess does.
func TestGitOutTimesOutOnHungProcess(t *testing.T) {
	old := gitOutTimeout
	gitOutTimeout = 200 * time.Millisecond
	t.Cleanup(func() { gitOutTimeout = old })

	fakeBinDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(fakeBinDir, "git"), []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	done := make(chan struct{})
	go func() {
		gitOut(t.TempDir(), "diff")
		close(done)
	}()

	select {
	case <-done:
		// returned instead of hanging forever — good.
	case <-time.After(3 * time.Second): // gitOutTimeout(200ms) plus generous slack
		t.Fatal("gitOut did not return within 3s of a hung git process — no timeout is bounding it")
	}
}

func TestColorizeDiff(t *testing.T) {
	if colorizeDiff("context line") != "context line" {
		t.Error("plain lines should pass through unchanged")
	}
	for _, s := range []string{"+added", "-removed", "@@ hunk @@"} {
		if !strings.Contains(colorizeDiff(s), strings.TrimLeft(s, "+-@ ")) {
			t.Errorf("colorizeDiff(%q) dropped its text", s)
		}
	}
}

func TestBudgetGuard(t *testing.T) {
	a := &app{cfg: config.Default()}
	a.sessionCostUSD = 100
	if a.budgetExceeded() {
		t.Error("budget off (0) → never exceeded")
	}
	a.cfg.SessionBudgetUSD = 5
	a.sessionCostUSD = 4.99
	if a.budgetExceeded() {
		t.Error("under the cap → not exceeded")
	}
	a.sessionCostUSD = 5.0
	if !a.budgetExceeded() {
		t.Error("at the cap → exceeded")
	}
}

func TestReasoningLevelAndCycle(t *testing.T) {
	a := &app{cfg: config.Default()}
	a.cfg.Reasoning = map[string]json.RawMessage{}

	if got := a.reasoningLevel("openai", "gpt-4o"); got != "default" {
		t.Errorf("no override → %q, want default", got)
	}
	a.cfg.Reasoning["openai/gpt-4o"] = json.RawMessage(`{"reasoning_effort":"low"}`)
	if got := a.reasoningLevel("openai", "gpt-4o"); got != "low" {
		t.Errorf("low shape → %q, want low", got)
	}
	a.cfg.Reasoning["openai/gpt-4o"] = json.RawMessage(`{"weird":1}`)
	if got := a.reasoningLevel("openai", "gpt-4o"); got != "custom" {
		t.Errorf("unknown shape → %q, want custom", got)
	}

	// openrouter's "off" has its own real wire shape (reasoning.enabled=false),
	// distinct from "never set" — so it stays a normal, reachable cycle stop.
	if got := nextReasoning("openrouter", "off"); got != "minimal" {
		t.Errorf("openrouter off → %q, want minimal", got)
	}
	if got := nextReasoning("openrouter", "high"); got != "off" {
		t.Errorf("openrouter high → %q, want off (wrap)", got)
	}
	if got := nextReasoning("openrouter", "default"); got != "off" {
		t.Errorf("openrouter default → %q, want off (cycle head)", got)
	}
}

// For local/openai/grok/groq, reasoningShape's "off" is nil — the request omits
// reasoning_effort entirely, identical on the wire to never having set it — so
// reasoningLevel can never distinguish "off" from "default" for these
// providers. Including "off" in their /config cycle used to make the FIRST
// Enter on the reasoning row a permanent no-op: applyReasoning("off") deletes
// an already-absent key, the display stays "default", and nextReasoning always
// recomputes "off" again from "default" — minimal/low/medium/high were
// unreachable through the panel.
func TestReasoningCycleDoesNotStickOnIndistinguishableOff(t *testing.T) {
	for _, provider := range []string{"local", "openai", "grok", "groq"} {
		got, seen := "default", map[string]bool{}
		for i := 0; i < 4; i++ {
			got = nextReasoning(provider, got)
			seen[got] = true
		}
		for _, want := range []string{"minimal", "low", "medium", "high"} {
			if !seen[want] {
				t.Errorf("%s: cycling from default 4x never reached %q (seen=%v) — stuck", provider, want, seen)
			}
		}
		if got := nextReasoning(provider, "high"); got != "minimal" {
			t.Errorf("%s: high should wrap to minimal (off is a no-op here), got %q", provider, got)
		}
	}
}

// newTUIModel must load a previously-saved accent color (and restore its
// cycle position, so a later plain Enter on the "color" row continues from
// there instead of jumping back to the head of colorCycle).
func TestNewTUIModelLoadsPersistedColor(t *testing.T) {
	ws := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = ws
	cfg.Color = "10"
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: ws, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	m, err := a.newTUIModel(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if string(m.accent) != "10" {
		t.Errorf("accent = %q, want the persisted color 10", m.accent)
	}
	if colorCycle[m.accentIdx] != "10" {
		t.Errorf("accentIdx = %d (%s), want it aligned to the persisted color's cycle position", m.accentIdx, colorCycle[m.accentIdx])
	}
}

func TestApprovalCategory(t *testing.T) {
	for kind, want := range map[string]string{
		"write": "file", "edit": "file", "append": "file", "mkdir": "file",
		"run": "run", "git": "git", "spawn agent": "spawn", "mcp call": "mcp",
	} {
		if got := approvalCategory(kind); got != want {
			t.Errorf("approvalCategory(%q) = %q, want %q", kind, got, want)
		}
	}
}

func TestSlugName(t *testing.T) {
	cases := map[string]string{"Alice Bot": "alice-bot", "  ": "ipsupport-code", "C++/Helper!": "c-helper", "": "ipsupport-code"}
	for in, want := range cases {
		if got := slugName(in); got != want {
			t.Errorf("slugName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSessionsKeyedByName(t *testing.T) {
	ws := t.TempDir()
	a := &app{workspace: ws, cfg: config.Config{Name: "bob"}}
	if got := len(a.listSessions()); got != 0 {
		t.Fatalf("listSessions = %d, want 0 (none yet)", got)
	}
	// write a session for "bob"
	if err := os.MkdirAll(filepath.Dir(a.sessionPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal([]llm.Message{llm.User("g1"), {Role: "assistant", Content: "a1"}})
	if err := os.WriteFile(a.sessionPath(), data, 0o644); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(a.sessionPath(), filepath.Join("sessions", "bob.json")) {
		t.Errorf("sessionPath = %q, want …/sessions/bob.json", a.sessionPath())
	}
	if got := a.listSessions(); len(got) != 1 || got[0].name != "bob" || got[0].count != 2 {
		t.Errorf("listSessions = %+v, want one 'bob' with 2 messages", got)
	}
	a.deleteSessionNamed("bob")
	if got := len(a.listSessions()); got != 0 {
		t.Errorf("after delete = %d, want 0", got)
	}
}

// An active /cd used to be pure in-memory state: saveSession only ever wrote
// the message history, so restarting the process (or switching away and back
// to a session) silently dropped it back to the workspace root — losing half
// of "continue where you left off" for a coding agent pointed at a
// subdirectory. It must now survive a fresh process (new *app, same
// workspace/session name) restoring the session.
func TestCdWorkdirPersistsAcrossSessionRestore(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "backend"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Workspace = ws

	mk := func() *app {
		kb, _ := knowledge.Open("")
		c := cfg
		a := &app{cfg: c, workspace: ws, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
		if err := a.wire(); err != nil {
			t.Fatal(err)
		}
		return a
	}

	first := mk()
	if lines := first.cdCommand("backend"); strings.Contains(lines[0], "cd:") {
		t.Fatalf("cd failed: %v", lines)
	}
	first.ag.SetHistory([]llm.Message{llm.User("g0"), {Role: "assistant", Content: "a0"}})
	first.saveSession()

	second := mk() // a fresh process, same workspace/session name
	second.loadSession()

	wantDir, _ := filepath.EvalSymlinks(filepath.Join(ws, "backend"))
	gotDir, _ := filepath.EvalSymlinks(second.effectiveDir())
	if gotDir != wantDir {
		t.Errorf("effectiveDir() after restore = %q, want %q (the workspace root means /cd was lost)", gotDir, wantDir)
	}
	if !strings.Contains(second.ag.System(), gotDir) {
		t.Errorf("restored working dir must also reach the model's own system prompt, got: %s", second.ag.System())
	}
}

// The startup banner's "cwd" row is built from a.workspace directly, which /cd
// never touches (only a.workdir does) — so a restored /cd was correctly applied
// everywhere else (effectiveDir, the system prompt, /cd with no args) but the
// banner kept showing the bare workspace root, contradicting the rest of the UI.
func TestBannerShowsRestoredWorkdirNotWorkspaceRoot(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "backend"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Workspace = ws

	mk := func() *app {
		kb, _ := knowledge.Open("")
		c := cfg
		a := &app{cfg: c, workspace: ws, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
		if err := a.wire(); err != nil {
			t.Fatal(err)
		}
		return a
	}

	first := mk()
	if lines := first.cdCommand("backend"); strings.Contains(lines[0], "cd:") {
		t.Fatalf("cd failed: %v", lines)
	}
	first.ag.SetHistory([]llm.Message{llm.User("g0"), {Role: "assistant", Content: "a0"}})
	first.saveSession()

	second := mk() // a fresh process, same workspace/session name
	second.loadSession()
	second.sessionRestored = true

	m, err := second.newTUIModel(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	joined := stripAnsi(strings.Join(m.history, "\n"))
	var cwdLine string
	for _, line := range strings.Split(joined, "\n") {
		if strings.Contains(line, "cwd") {
			cwdLine = line
			break
		}
	}
	if cwdLine == "" {
		t.Fatalf("no cwd row found in banner:\n%s", joined)
	}
	if !strings.Contains(cwdLine, "backend") {
		t.Errorf("banner cwd row = %q, want it to show the restored /cd target (…/backend), not the bare workspace root", cwdLine)
	}
}

// Same underlying bug as TestBannerShowsRestoredWorkdirNotWorkspaceRoot, but
// via the OTHER restore path: the in-TUI session CHOOSER (no -session flag,
// saved sessions exist — the common interactive flow), which restores /cd
// AFTER the banner was already built and pushed into history. Reported live:
// after picking a session with its own /cd from the chooser, the banner's
// cwd row stayed at the bare workspace root — PR #272 only fixed the
// -session-flag path (sessionRestored=true before newTUIModel runs).
func TestChooserRestoreAnnouncesTheNewWorkdir(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "backend"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Workspace = ws

	mk := func() *app {
		kb, _ := knowledge.Open("")
		c := cfg
		a := &app{cfg: c, workspace: ws, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
		if err := a.wire(); err != nil {
			t.Fatal(err)
		}
		return a
	}

	first := mk()
	if lines := first.cdCommand("backend"); strings.Contains(lines[0], "cd:") {
		t.Fatalf("cd failed: %v", lines)
	}
	first.ag.SetHistory([]llm.Message{llm.User("g0"), {Role: "assistant", Content: "a0"}})
	first.saveSession()

	// Second process: no -session flag, no pre-set sessionRestored — this
	// goes through the in-TUI chooser, not the -session-flag auto-restore.
	second := mk()
	m, err := second.newTUIModel(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if m.state != stChooseSession {
		t.Fatalf("want the chooser to show (a saved session exists), got state=%v", m.state)
	}

	m.chooseActivate() // pick the only row: the session that /cd'd into backend

	joined := stripAnsi(strings.Join(m.history, "\n"))
	if !strings.Contains(joined, "working directory") || !strings.Contains(joined, "backend") {
		t.Errorf("no announcement of the restored working directory after picking the session from the chooser:\n%s", joined)
	}
}

// Requested: -it <task> should open the interactive TUI and auto-submit the
// task instead of one-shot mode, through the exact same dispatch a typed
// Enter goes through (submit) — and, since main() forces startNew whenever a
// startup task is set (skip the ambiguous "resume a session?" chooser, same
// as -new), it must do that even with a saved session sitting there.
func TestStartupTaskSkipsChooserAndAutoSubmits(t *testing.T) {
	ws := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = ws
	kb, _ := knowledge.Open("")

	// A saved session exists, so without the -it/startupTask override the
	// chooser would normally show (see TestChooserRestoreAnnouncesTheNewWorkdir).
	first := &app{cfg: cfg, workspace: ws, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	if err := first.wire(); err != nil {
		t.Fatal(err)
	}
	first.ag.SetHistory([]llm.Message{llm.User("g0"), {Role: "assistant", Content: "a0"}})
	first.saveSession()

	a := &app{cfg: cfg, workspace: ws, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	a.startupTask = "2+2"
	a.startNew = true // what main() sets whenever startupTask != ""

	m, err := a.newTUIModel(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if m.state == stChooseSession {
		t.Fatal("the chooser must not show when a startup task is set, even with a saved session present")
	}

	m.Init()
	if m.state != stRunning {
		t.Errorf("state = %v, want stRunning — Init() should auto-submit the startup task", m.state)
	}
}

// A startup task must also skip the "resume standing goal?" interactive
// offer — showing it would fight the auto-submitted task for the screen
// (two competing things wanting stRunning/stGoalResume at once).
func TestStartupTaskSkipsGoalResumeOffer(t *testing.T) {
	ws := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = ws
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: ws, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	a.goal = goalState{Text: "ship it", Status: "incomplete"}
	a.startupTask = "2+2"
	a.startNew = true

	m, err := a.newTUIModel(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if m.state == stGoalResume {
		t.Error("the goal-resume offer must not show when a startup task is set")
	}
}

func TestNewSessionPreservesOld(t *testing.T) {
	setHome(t, t.TempDir()) // newNamedSession(persist) writes the global config
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	a.ag.SetHistory([]llm.Message{llm.User("g0"), {Role: "assistant", Content: "a0"}})
	a.saveSession() // ipsupport-code.json

	auto := a.autoSessionName(a.cfg.Name)
	if auto != "ipsupport-code-2" {
		t.Fatalf("autoSessionName = %q, want ipsupport-code-2", auto)
	}
	if err := a.newNamedSession(auto, false); err != nil { // bare /new (scratch, no persist)
		t.Fatal(err)
	}
	if a.ag.SessionLen() != 0 {
		t.Errorf("new session should start empty, got %d", a.ag.SessionLen())
	}
	a.ag.SetHistory([]llm.Message{llm.User("g1")})
	a.saveSession()

	names := map[string]bool{}
	for _, s := range a.listSessions() {
		names[s.name] = true
	}
	if !names["ipsupport-code"] || !names["ipsupport-code-2"] {
		t.Errorf("both sessions should exist, got %v", names)
	}
	if loaded, _ := config.Load(cfg.Workspace); loaded.Name == "ipsupport-code-2" {
		t.Errorf("a bare /new must not persist the auto name as the default identity")
	}
}

// The startup chooser's "start new" row used to reuse autoSessionName's
// bare-/new behavior verbatim — deriving the fresh session's name from
// whatever session was last active ("cfg.Name"), so starting new from a
// session named e.g. "старая" produced "старая-2" instead of a name
// independent of it. "Start new" means exactly that: not a continuation.
func TestChooserStartNewDoesNotDeriveNameFromOldSession(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "старая"
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	a.ag.SetHistory([]llm.Message{llm.User("g0"), {Role: "assistant", Content: "a0"}})
	a.saveSession() // "старая.json" now on disk

	rows := a.listSessions()
	m := &tuiModel{app: a, state: stChooseSession, chooseRows: rows, chooseCursor: len(rows)} // the "start new" row
	m.chooseActivate()

	if strings.HasPrefix(m.app.cfg.Name, "старая") {
		t.Fatalf(`"start new" derived its name from the old session: got %q`, m.app.cfg.Name)
	}
	if want := "ipsupport-code-2"; m.app.cfg.Name != want { // base "ipsupport-code" (config.Default().Name), first free suffix
		t.Fatalf(`"start new" session name = %q, want %q`, m.app.cfg.Name, want)
	}
}

func TestSessionsListSwitchDelete(t *testing.T) {
	setHome(t, t.TempDir())                  // isolate SaveGlobal from the real ~/.config
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // (belt-and-suspenders)
	cfg := config.Default()                  // default name "ipsupport-code"
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	// save a thread under the default name
	a.ag.SetHistory([]llm.Message{llm.User("g0"), {Role: "assistant", Content: "a0"}})
	a.saveSession()

	// switch to a new name "alice" — adopts the name, fresh (empty) thread
	lines, switched := a.sessionsCommand("alice")
	if !switched || a.cfg.Name != "alice" {
		t.Fatalf("switch: switched=%v name=%q lines=%v", switched, a.cfg.Name, lines)
	}
	if a.ag.SessionLen() != 0 {
		t.Errorf("alice should start empty, got %d", a.ag.SessionLen())
	}
	a.ag.SetHistory([]llm.Message{llm.User("g1"), {Role: "assistant", Content: "a1"}})
	a.saveSession()

	// list shows both, alice active
	list, _ := a.sessionsCommand("")
	joined := strings.Join(list, "\n")
	if !strings.Contains(joined, "alice") || !strings.Contains(joined, "ipsupport-code") {
		t.Errorf("list missing a session:\n%s", joined)
	}
	if !strings.Contains(joined, "● alice") {
		t.Errorf("alice should be marked active:\n%s", joined)
	}

	// switch back to the default — its thread restores
	a.sessionsCommand("ipsupport-code")
	if a.ag.SessionLen() != 2 || a.cfg.Name != "ipsupport-code" {
		t.Errorf("switch-back: len=%d name=%q", a.ag.SessionLen(), a.cfg.Name)
	}

	// delete alice
	if out := a.deleteSessionNamed("alice"); !strings.Contains(strings.Join(out, " "), "deleted") {
		t.Errorf("delete alice: %v", out)
	}
	list2, _ := a.sessionsCommand("")
	if strings.Contains(strings.Join(list2, "\n"), "alice") {
		t.Errorf("alice should be gone:\n%s", strings.Join(list2, "\n"))
	}
}

// TestDeleteSessionRemovesArchive verifies /sessions delete also removes the
// session's companion .archive.jsonl file, not just its .json file — leaving
// the archive behind leaks disk space and stale data indefinitely.
func TestDeleteSessionRemovesArchive(t *testing.T) {
	setHome(t, t.TempDir()) // agent state lives outside the workspace
	ws := t.TempDir()
	a := &app{workspace: ws, cfg: config.Config{Name: "bob"}}
	sessionsDir := a.statePath("sessions")
	if err := os.MkdirAll(sessionsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sessionFile := filepath.Join(sessionsDir, "bob.json")
	archiveFile := filepath.Join(sessionsDir, "bob.archive.jsonl")
	if err := os.WriteFile(sessionFile, []byte(`[]`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archiveFile, []byte(`{"time":"now","goal":"g","entry":"e"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	a.deleteSessionNamed("bob")

	if _, err := os.Stat(sessionFile); !os.IsNotExist(err) {
		t.Errorf("session file should be removed, stat err = %v", err)
	}
	if _, err := os.Stat(archiveFile); !os.IsNotExist(err) {
		t.Errorf("archive file should be removed, stat err = %v", err)
	}
}

type fixedApprover bool

func (f fixedApprover) Approve(_ context.Context, _, _ string) bool { return bool(f) }

func TestSubagentTargetsAndDepthCap(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	for _, env := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "XAI_API_KEY", "GROQ_API_KEY", "OPENROUTER_API_KEY", "ZAI_API_KEY"} {
		t.Setenv(env, "")
	}
	kb, _ := knowledge.Open("")
	// no profiles → no agent tool, even with a keyed provider (a profile is the
	// only way to delegate, so it's also the gate)
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	a.cfg.Providers = map[string]config.LLM{"openrouter": {APIKey: "x"}}
	if a.hasSubagentTargets() {
		t.Error("no profiles → no sub-agent targets (a keyed provider alone is not enough)")
	}
	// add a profile → targets exist
	a.cfg.Agents = map[string]config.AgentProfile{"rev": {Provider: "openrouter", Model: "m"}}
	if !a.hasSubagentTargets() {
		t.Error("a configured profile should be a sub-agent target")
	}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	// depth cap: sub-agents must NOT get the agent tool
	if subRegHasTool(a.subReg, "agent") {
		t.Error("sub-agent registry must not contain the agent tool (recursion)")
	}
	// spawn.exec is off by default → no run tool for sub-agents
	if subRegHasTool(a.subReg, "run") {
		t.Error("spawn.exec off (default) → sub-agents must not have the run tool")
	}
	a.cfg.Spawn.Exec = true
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	if !subRegHasTool(a.subReg, "run") {
		t.Error("spawn.exec on → sub-agents should have the run tool")
	}
}

// Sub-agents get the done tool too — the "always calls a tool" habit that
// motivates it isn't specific to the top-level agent.
func TestSubAgentRegistryHasDoneTool(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	a.cfg.Agents = map[string]config.AgentProfile{"rev": {Provider: "openrouter", Model: "m"}}
	a.cfg.Providers = map[string]config.LLM{"openrouter": {APIKey: "x"}}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	if !subRegHasTool(a.subReg, "done") {
		t.Error("sub-agent registry must include the done tool")
	}
}

// A background delegate spawned with no explicit dir must get its OWN
// *policy.Engine snapshotted to the host's current dir — not a live reference
// to a.pol (or the a.subReg wired from it at startup). a.pol.workdir has no
// lock and /cd mutates it in place, so reusing it would let a foreground /cd
// bleed into an already-resolved background delegate's relative file paths.
func TestResolveSpawnDefaultDirGetsIndependentPolicy(t *testing.T) {
	ws := t.TempDir()
	for _, d := range []string{"start", "other"} {
		if err := os.MkdirAll(filepath.Join(ws, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(ws, "start", "marker.txt"), []byte("start"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "other", "marker.txt"), []byte("other"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Workspace = ws
	cfg.Agents = map[string]config.AgentProfile{"rev": {Provider: "local"}}
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: ws, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	// Simulate the session having already /cd'd into "start" before spawning.
	if _, err := a.pol.SetWorkdir(filepath.Join(ws, "start")); err != nil {
		t.Fatal(err)
	}
	a.workdir = filepath.Join(ws, "start")

	plan, external, _, err := a.resolveSpawn("rev", "") // no explicit dir
	if err != nil || external {
		t.Fatalf("resolveSpawn = %+v, external=%v, err=%v", plan, external, err)
	}

	// Foreground /cd elsewhere WHILE the delegate is (hypothetically) running.
	if _, err := a.pol.SetWorkdir(filepath.Join(ws, "other")); err != nil {
		t.Fatal(err)
	}

	res := plan.subReg.Dispatch(context.Background(), "file", "read", map[string]any{"path": "marker.txt"})
	if res.IsError {
		t.Fatalf("delegate read failed: %s", res.Content)
	}
	if !strings.Contains(res.Content, "start") {
		t.Errorf("delegate resolved marker.txt = %q, want the snapshot from %q — the host's later /cd must not bleed through", res.Content, "start")
	}

	// It must also be a genuinely separate *tool.Registry — not the shared
	// a.subReg wired once at startup.
	if plan.subReg == a.subReg {
		t.Error("default-dir delegate must get its own *tool.Registry, not the shared a.subReg")
	}
}

// A default-dir delegate (no explicit dir param) must succeed when file.jail
// is set to a subdirectory of the workspace and the session has never /cd'd.
// resolveSpawn used to seed subWorkspace from a.effectiveDir(), which returns
// the raw (unjailed) workspace root when a.workdir is unset — the workspace
// root is the PARENT of the jail root, so subPol.SetWorkdir(subWorkspace)
// always errored "escapes the workspace jail" in this config.
func TestResolveSpawnDefaultDirRespectsJail(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "src", "marker.txt"), []byte("src"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Workspace = ws
	cfg.File.Jail = "src"
	cfg.Agents = map[string]config.AgentProfile{"rev": {Provider: "local"}}
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: ws, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	// No /cd — a.workdir stays "".

	plan, external, _, err := a.resolveSpawn("rev", "") // no explicit dir
	if err != nil || external {
		t.Fatalf("resolveSpawn = %+v, external=%v, err=%v", plan, external, err)
	}
	if plan.subWorkspace != filepath.Join(ws, "src") {
		t.Errorf("subWorkspace = %q, want the jail root %q", plan.subWorkspace, filepath.Join(ws, "src"))
	}

	// PR #154's original fix must still hold: the delegate gets its own
	// registry/policy engine, not the host's shared a.subReg.
	if plan.subReg == a.subReg {
		t.Error("default-dir delegate must get its own *tool.Registry, not the shared a.subReg")
	}
	res := plan.subReg.Dispatch(context.Background(), "file", "read", map[string]any{"path": "marker.txt"})
	if res.IsError {
		t.Fatalf("delegate read failed: %s", res.Content)
	}
	if !strings.Contains(res.Content, "src") {
		t.Errorf("delegate resolved marker.txt = %q, want the jailed src/marker.txt", res.Content)
	}
}

// A sandboxed host must not hand a sub-agent (spawn.exec=true) an UNCONFINED
// run tool — buildSubReg used to build tool.NewRun with no wrap argument at
// all, so Seatbelt/Landlock never applied to a delegated sub-agent's shell
// commands even when the operator had sandboxing turned on. A sub-agent
// pointed at its OWN directory must also get a wrapper rooted at THAT
// directory, not the host's.
func TestSubAgentGetsOwnSandboxRoot(t *testing.T) {
	if !sandbox.Available("landlock") {
		t.Skip("landlock not available on this host")
	}
	hostWs, subWs := t.TempDir(), t.TempDir()
	cfg := config.Default()
	cfg.Workspace = hostWs
	cfg.Sandbox = "landlock"
	cfg.Spawn.Exec = true
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: hostWs, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}

	hostWrap := a.sandboxWrapper()
	if hostWrap == nil {
		t.Fatal("expected a non-nil host sandbox wrapper")
	}
	if _, args := hostWrap("true", nil); !argsContain(args, hostWs) {
		t.Errorf("host wrapper args = %v, want it to embed the host root %q", args, hostWs)
	}

	// This is what buildSubReg now wires for a sub-agent pointed at its own dir.
	subWrap := a.sandboxWrapperFor(subWs)
	if subWrap == nil {
		t.Fatal("expected a non-nil sub-agent sandbox wrapper")
	}
	_, subArgs := subWrap("true", nil)
	if !argsContain(subArgs, subWs) {
		t.Errorf("sub-agent wrapper args = %v, want it to embed its own root %q", subArgs, subWs)
	}
	if argsContain(subArgs, hostWs) {
		t.Errorf("sub-agent wrapper args = %v, must NOT embed the host's root", subArgs)
	}
}

func argsContain(args []string, needle string) bool {
	for _, a := range args {
		if strings.Contains(a, needle) {
			return true
		}
	}
	return false
}

func subRegHasTool(reg *tool.Registry, name string) bool {
	for _, fn := range reg.OpenAITools() {
		if f, _ := fn["function"].(map[string]any); f["name"] == name {
			return true
		}
	}
	return false
}

func TestSpawnAgentPaidNeedsApproval(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.Providers = map[string]config.LLM{"openrouter": {APIKey: "x", Model: "m"}}
	// two profiles so a totally-unmatched name is genuinely unknown (with one
	// profile, tolerant matching resolves anything to it — tested separately)
	cfg.Agents = map[string]config.AgentProfile{
		"rev":   {Provider: "openrouter", Model: "m"},
		"other": {Provider: "openrouter", Model: "m2"},
	}
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(false)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	// spawn.Default is "ask" by default, so the denying approver blocks it
	if _, err := a.spawnAgent(context.Background(), "rev", "do x", ""); err == nil || !strings.Contains(err.Error(), "denied") {
		t.Errorf("spawn should be denied by the approver, got %v", err)
	}
	// a name matching no profile errors before any spawn
	if _, err := a.spawnAgent(context.Background(), "zzz-nothing-like-it", "do x", ""); err == nil || !strings.Contains(err.Error(), "unknown profile") {
		t.Errorf("unknown profile = %v, want an error", err)
	}
}

func TestSpawnAgentLocalRuns(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"reviewed: looks good"}}]}`)
	}))
	defer srv.Close()
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.LLM.BaseURL = srv.URL + "/v1"
	cfg.LLM.Type = "" // plain OpenAI-compat (skip LM Studio detection)
	cfg.Agents = map[string]config.AgentProfile{"loc": {Provider: "local"}}
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	// even a local spawn asks by default; the allowing approver lets it through
	out, err := a.spawnAgent(context.Background(), "loc", "review the code", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "looks good") {
		t.Errorf("sub-agent answer = %q", out)
	}
}

// Spawns may run side by side only where they can't share files. Compared as
// written, a symlink to a dir passed for a different dir, and two subdirs of one
// git repository passed as separate though they share its index and HEAD.
func TestSpawnWorkKeyFindsSharedTrees(t *testing.T) {
	a := wiredApp(t)
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	for _, d := range []string{"svc/a", "svc/b"} {
		if err := os.MkdirAll(filepath.Join(repo, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	plain, other := filepath.Join(base, "plain"), filepath.Join(base, "other")
	for _, d := range []string{plain, other} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(plain, alias); err != nil {
		t.Fatal(err)
	}
	key := a.spawnWorkKey
	if key(filepath.Join(repo, "svc/a")) != key(filepath.Join(repo, "svc/b")) {
		t.Error("two subdirs of one repository got different keys")
	}
	if key(alias) != key(plain) {
		t.Error("a symlink and its target got different keys")
	}
	if key(plain) == key(other) || key(plain) == "" {
		t.Errorf("separate dirs: %q vs %q — want distinct, non-empty", key(plain), key(other))
	}
	if key(filepath.Join(base, "missing")) != "" {
		t.Error("an unresolvable dir must come back empty, so the batch runs one at a time")
	}
}

// A session saved before the history cap kept pairs together can open on an
// answer; it is restored from the first question on.
func TestRestoredSessionOpensOnAQuestion(t *testing.T) {
	a := wiredApp(t)
	sf := sessionFile{History: []llm.Message{
		{Role: "assistant", Content: "an orphaned answer"},
		llm.User("second task"),
		{Role: "assistant", Content: "second answer"},
	}}
	data, _ := json.Marshal(sf)
	if err := os.MkdirAll(filepath.Dir(a.sessionPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.sessionPath(), data, 0o644); err != nil {
		t.Fatal(err)
	}
	a.loadSession()
	if h := a.ag.History(); len(h) != 2 || h[0].Role != "user" {
		t.Errorf("restored history = %v, want it to open on the question", h)
	}
}

// An external agent outside a git checkout can't have its changes listed; the
// result says so instead of an empty summary that reads as "changed nothing".
func TestExternalAgentOutsideGitSaysChangesAreNotListed(t *testing.T) {
	ws := t.TempDir()
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(ws)) // a temp dir inside some checkout must not find it
	cfg := config.Default()
	cfg.Workspace = ws
	cfg.Agents = map[string]config.AgentProfile{"mk": {Kind: "external", Command: "touch"}}
	a := &app{cfg: cfg, workspace: ws, approver: fixedApprover(true)}
	out, err := a.spawnAgent(context.Background(), "mk", "made.txt", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "not a git checkout") {
		t.Errorf("result does not say its changes can't be listed:\n%s", out)
	}

	// Decided before the run: an agent that makes the dir a repository and
	// commits there still gets the note.
	commit := "git add f && git -c user.name=t -c user.email=t@t commit -qm x"
	initer := testScript(t, t.TempDir(), "init", "git init -q && echo x > f && "+commit, "git init -q && echo x> f && "+commit)
	fresh := t.TempDir()
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(fresh))
	a.cfg.Agents["init"] = config.AgentProfile{Kind: "external", Command: initer}
	if out, err = a.spawnAgent(context.Background(), "init", "go", fresh); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "not a git checkout") {
		t.Errorf("an agent that ran git init erased the note:\n%s", out)
	}
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(ws))

	// Inside a checkout there is no note, from its root or a subdirectory.
	sub := filepath.Join(ws, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", ws, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	for _, d := range []string{ws, sub} {
		if why := notListedWhy(d); why != "" {
			t.Errorf("%s inside a checkout: note %q, want none", d, why)
		}
	}
	// A bare repository has no working tree to list.
	bare := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", "--bare", bare).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v\n%s", err, out)
	}
	if why := notListedWhy(bare); why == "" {
		t.Error("a bare repository got no note")
	}
}

// A delegate that runs out of steps hands back a note, not findings. Returned as
// a plain answer, the parent read "(no final answer — step budget exhausted…)"
// as the delegate's report and /jobs marked it ✓.
func TestSpawnAgentThatStoppedIsAFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"file","arguments":"{\"action\":\"list\",\"params\":{\"path\":\".\"}}"}}]}}]}`)
	}))
	defer srv.Close()
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.LLM.BaseURL = srv.URL + "/v1"
	cfg.LLM.Type = ""
	cfg.GoalMaxSteps = 2 // never answers: the budget runs out
	cfg.Agents = map[string]config.AgentProfile{"loc": {Provider: "local"}}
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	out, err := a.spawnAgent(context.Background(), "loc", "list the files", "")
	if err == nil {
		t.Fatalf("a delegate that ran out of steps came back as a success: %q", out)
	}
	if !strings.Contains(err.Error(), "stopped before finishing") {
		t.Errorf("err = %v, want it to say the delegate stopped", err)
	}
}

// build() must apply a -session name to cfg.Name BEFORE calling wire() — wire()
// bakes the session name into the archiver/history tool paths once, at
// construction time (codex review finding #24). This proves it end-to-end: a
// pre-existing archive under the SESSION name (not the default) must make
// wire() register the history tool, which only happens once hasArchivedHistory
// sees the right file — observable in the actual tools list sent to the LLM.
func TestBuildAppliesSessionNameBeforeWire(t *testing.T) {
	setHome(t, t.TempDir())

	var gotTools []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &body)
		for _, tl := range body.Tools {
			gotTools = append(gotTools, tl.Function.Name)
		}
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"hi"}}]}`)
	}))
	defer srv.Close()

	if err := config.SaveGlobal("", config.LLM{BaseURL: srv.URL + "/v1", Type: "openai"}); err != nil {
		t.Fatal(err)
	}

	ws := t.TempDir()
	archiveDir := (&app{workspace: ws}).statePath("sessions")
	if err := os.MkdirAll(archiveDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Seed history ONLY under the session name build() is given — not the
	// default name config.Load(ws) would otherwise produce.
	if err := os.WriteFile(filepath.Join(archiveDir, slugName("myname")+".archive.jsonl"),
		[]byte(`{"time":"2026-01-01T00:00:00Z","goal":"g","entry":"e"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	a, cleanup, err := build(ws, "myname", nil, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	if _, err := a.ag.Run(context.Background(), "say hi"); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, name := range gotTools {
		if name == "history" {
			found = true
		}
	}
	if !found {
		t.Errorf("tools sent to the LLM = %v, want \"history\" present — wire() must have seen cfg.Name=%q (with its pre-existing archive), not the default", gotTools, "myname")
	}
}

// TestRenameRebindsArchive proves /rename doesn't just relabel cfg.Name — the
// already-built archiver has to be re-pointed too, or the next archived turn
// keeps landing in the OLD name's file. See rename() in tui.go.
func TestRenameRebindsArchive(t *testing.T) {
	setHome(t, t.TempDir())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"done"}}]}`)
	}))
	defer srv.Close()

	if err := config.SaveGlobal("", config.LLM{BaseURL: srv.URL + "/v1", Type: "openai"}); err != nil {
		t.Fatal(err)
	}

	ws := t.TempDir()
	a, cleanup, err := build(ws, "old-name", nil, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	m := &tuiModel{app: a}
	m.rename("new-name")

	if _, err := a.ag.Run(context.Background(), "say hi"); err != nil {
		t.Fatal(err)
	}

	oldPath := a.statePath("sessions", slugName("old-name")+".archive.jsonl")
	newPath := a.statePath("sessions", slugName("new-name")+".archive.jsonl")

	if fi, err := os.Stat(oldPath); err == nil {
		t.Errorf("turn archived to the OLD name's file %s (%d bytes) — /rename must rebind the archiver, not just relabel cfg.Name", oldPath, fi.Size())
	}
	if fi, err := os.Stat(newPath); err != nil || fi.Size() == 0 {
		t.Errorf("turn not archived under the NEW name's file %s: %v", newPath, err)
	}
}

func TestAgentsPanelBuild(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // SaveAgents writes the global config
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	m := &tuiModel{app: a}
	key := func(t tea.KeyType) tea.KeyMsg { return tea.KeyMsg{Type: t} }
	rune1 := func(r rune) tea.KeyMsg { return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}} }

	m.openAgents()
	if m.state != stAgents {
		t.Fatalf("openAgents → state %v, want stAgents", m.state)
	}
	m.agentsKey(key(tea.KeyEnter)) // on "add new" → pick provider
	if m.agPhase != agPickProvider {
		t.Fatalf("phase %v, want agPickProvider", m.agPhase)
	}
	m.agentsKey(key(tea.KeyEnter)) // pick provider (local) → pick model (async)
	if m.agPhase != agPickModel {
		t.Fatalf("phase %v, want agPickModel", m.agPhase)
	}
	// simulate the async fetch landing
	m.agLoading, m.agModelsAll = false, []string{"qwen2.5", "llama3"}
	m.agentsKey(key(tea.KeyEnter)) // pick the first model → name
	if m.agPhase != agName || m.agDraft.model != "qwen2.5" {
		t.Fatalf("phase %v model %q, want agName/qwen2.5", m.agPhase, m.agDraft.model)
	}
	for _, r := range "rev" { // type a name
		m.agentsKey(rune1(r))
	}
	m.agentsKey(key(tea.KeyEnter)) // save
	if p, ok := a.cfg.Agents["rev"]; !ok || p.Model != "qwen2.5" {
		t.Errorf("profile not saved correctly: %+v", a.cfg.Agents)
	}
	if m.agPhase != agList {
		t.Errorf("after save, phase %v, want agList", m.agPhase)
	}
}

func TestResolveProfileName(t *testing.T) {
	a := &app{cfg: config.Default()}
	a.cfg.Agents = map[string]config.AgentProfile{
		"openrouter-nemotron-3-ultra": {Provider: "openrouter"},
		"grok":                        {Provider: "openrouter"},
	}
	cases := []struct {
		in, want string
		ok       bool
	}{
		{"grok", "grok", true}, // exact
		{"GROK", "grok", true}, // case-insensitive
		{"openrouter-nemoton-3-ultra", "openrouter-nemotron-3-ultra", true}, // typo (edit distance 1)
		{"nemotron", "openrouter-nemotron-3-ultra", true},                   // unique substring
		{"totally-different-xyz", "", false},                                // no near match
	}
	for _, c := range cases {
		got, ok := a.resolveProfileName(c.in)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("resolveProfileName(%q) = %q,%v want %q,%v", c.in, got, ok, c.want, c.ok)
		}
	}
	// with a single profile, any name resolves to it
	a.cfg.Agents = map[string]config.AgentProfile{"only": {Provider: "local"}}
	if got, ok := a.resolveProfileName("whatever-the-model-typed"); !ok || got != "only" {
		t.Errorf("single-profile fallback = %q,%v want only,true", got, ok)
	}
}

func TestReflectDisabledIsNoop(t *testing.T) {
	a := &app{cfg: config.Default()}
	a.cfg.ReflectDisabled = true
	// must short-circuit before touching the (nil) reflector
	if n := a.reflectAndStore(context.Background(), agent.Transcript{}); n != 0 {
		t.Errorf("disabled reflection should be a no-op, got %d", n)
	}
}

// reflectTarget must accept a keyless custom provider (e.g. local Ollama/vLLM) as
// the reflect_profile target, the same way resolveSpawn/providerConn already do —
// only a missing base_url, not a missing api_key, should make it unusable. Before
// this fix it silently fell back to the main/active model instead, so reflection
// transcripts went to whatever provider was actually active (potentially a paid
// remote one) rather than the dedicated local one configured for reflection.
func TestReflectTargetAllowsKeylessCustomProvider(t *testing.T) {
	cfg := config.Default()
	cfg.LLM.Model = "main-model" // the active/main model — must NOT be what's returned
	cfg.Providers = map[string]config.LLM{
		"ollama": {BaseURL: "http://localhost:11434/v1", Model: "reflect-model"}, // no api_key
	}
	cfg.Agents = map[string]config.AgentProfile{"reflector": {Provider: "ollama"}}
	cfg.ReflectProfile = "reflector"
	a := &app{cfg: cfg}

	_, _, provider, model := a.reflectTarget()
	if provider != "ollama" || model != "reflect-model" {
		t.Errorf("reflectTarget() = provider %q model %q, want ollama/reflect-model (the dedicated keyless custom provider, not a silent fallback to the main model)", provider, model)
	}
}

// The reflection client's spend must count toward the session budget guard.
// It always has its own connection now (reflectTarget), so recordUsage — which
// only ever sees the main client — can never pick it up as a delta: applyLessons
// is the one place those tokens can enter the ledger at all. Point it at a fake
// server that reports token usage and confirm sessionCostUSD moves.
func TestReflectSeparateClientCountsTowardBudget(t *testing.T) {
	const resp = `{"choices":[{"message":{"role":"assistant","content":"{\"facts\":[]}"}}],` +
		`"usage":{"prompt_tokens":1000,"completion_tokens":500}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, resp)
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.LLM.BaseURL = srv.URL
	cfg.LLM.Model = "gpt-4o-mini" // must match a priced entry so cost isn't trivially zero
	cfg.Reasoning = map[string]json.RawMessage{"reflect:local": json.RawMessage(`{}`)}
	u, _ := usage.Open("")
	a := &app{cfg: cfg, usage: u}

	tr := agent.Transcript{Messages: []llm.Message{
		llm.User("do x"),
		{Role: "tool", Name: "run", Content: "did x"}, // Reflect skips the model call without tool use
	}, Final: "done"}

	a.reflectAndStore(context.Background(), tr)

	if a.sessionCost() <= 0 {
		t.Errorf("sessionCostUSD = %v, want > 0 — separate reflect client's spend must count toward /budget", a.sessionCost())
	}
}

// The reflection client's spend must be recorded even when its call
// ultimately FAILS — a non-retriable failure (the model looping) still bills
// real tokens already streamed before the error. Before this fix, the
// separate-client accounting in reflectAndStore only ran on the success path;
// an error returned before ever reaching it, silently losing those tokens
// from both the usage ledger and the budget guard. This drives a real
// non-retriable failure the same way TestRunOneFailedFirstRequestSignalsErrorAndRecordsUsage
// does: stream the same rune past internal/llm's degenerateRunThreshold
// (300), which aborts the call with a "looping" error only AFTER genuinely
// bumping the completion-token counter for every chunk already streamed.
func TestReflectSeparateClientRecordsUsageOnFailedCall(t *testing.T) {
	const chunks = 310 // past degenerateRunThreshold (300)
	var sse strings.Builder
	for i := 0; i < chunks; i++ {
		sse.WriteString(`data: {"choices":[{"delta":{"content":"0"}}]}` + "\n\n")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, sse.String())
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.LLM.BaseURL = srv.URL
	cfg.LLM.Model = "gpt-4o-mini"                                                      // priced, so a nonzero session cost is a meaningful assertion
	cfg.Reasoning = map[string]json.RawMessage{"reflect:local": json.RawMessage(`{}`)} // a reflect-scope override, exercised end to end
	u, _ := usage.Open("")
	a := &app{cfg: cfg, usage: u}

	tr := agent.Transcript{Messages: []llm.Message{
		llm.User("do x"),
		{Role: "tool", Name: "run", Content: "did x"}, // Reflect skips the model call without tool use
	}, Final: "done"}

	if learned := a.reflectAndStore(context.Background(), tr); learned != 0 {
		t.Errorf("learned = %d, want 0 — the reflection call failed, nothing to learn", learned)
	}

	if tot := a.usage.Total().Tokens(); tot <= 0 {
		t.Errorf("usage ledger total tokens = %d, want > 0 — a failed dedicated-reflection call's already-billed tokens must still be recorded", tot)
	}
	if a.sessionCost() <= 0 {
		t.Errorf("sessionCostUSD = %v, want > 0 — the budget guard must see a failed dedicated-reflection call's spend too", a.sessionCost())
	}
}

// A one-shot task whose very first model request fails outright must not be
// silently swallowed. Here the fake server streams a single character well
// past internal/llm's degenerateRunThreshold (300), so the client's
// degenerate-repetition detector aborts the call with a non-retriable
// "looping" error — but only AFTER genuinely ticking up real completion
// tokens for every chunk it already streamed (internal/llm.Chat does not
// roll those back for a non-retriable error, unlike a retriable one). That
// makes this a faithful stand-in for "the initial request failed but burned
// real tokens first" (an auth error burns none, since it's rejected before
// any generation — see internal/llm.send's status-code switch).
//
// runOne must (1) return a non-nil error so main() can exit nonzero instead
// of falling through to exit 0, and (2) still record that spend via
// recordUsage — both were skipped before this fix.
func TestRunOneFailedFirstRequestSignalsErrorAndRecordsUsage(t *testing.T) {
	setHome(t, t.TempDir())

	const chunks = 310 // past degenerateRunThreshold (300)
	var sse strings.Builder
	for i := 0; i < chunks; i++ {
		sse.WriteString(`data: {"choices":[{"delta":{"content":"0"}}]}` + "\n\n")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, sse.String())
	}))
	defer srv.Close()

	// A priced model, so a nonzero session cost is a meaningful assertion
	// (an unpriced model would keep CostUSD at 0 even with tokens recorded).
	if err := config.SaveGlobal("", config.LLM{BaseURL: srv.URL + "/v1", Type: "openai", Model: "gpt-4o-mini"}); err != nil {
		t.Fatal(err)
	}

	a, cleanup, err := build(t.TempDir(), "", nil, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	if err := a.runOne(context.Background(), "do the thing"); err == nil {
		t.Error("runOne must return a non-nil error when the first model request fails outright, so main() can exit nonzero")
	}
	if a.sessionCost() <= 0 {
		t.Errorf("sessionCostUSD = %v, want > 0 — recordUsage must run on the failed-generation path too, not just on success", a.sessionCost())
	}
	if tot := a.usage.Total().Tokens(); tot <= 0 {
		t.Errorf("usage ledger total tokens = %d, want > 0 — a failed generation's real token spend must still be recorded", tot)
	}
}

// A successful run's wall-clock time must reach the usage ledger too (not
// just prompt/completion counts), so /usage can derive an approximate
// tokens/sec — see usage.Entry.DurationMS.
func TestRunOneRecordsDurationInUsageLedger(t *testing.T) {
	setHome(t, t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(20 * time.Millisecond) // guarantee a measurable, non-flaky duration
		io.Copy(io.Discard, r.Body)
		// A real "usage" field, unlike tuiContent's bare choices-only body — the
		// non-streaming response path only counts tokens it reports explicitly.
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"done"}}],`+
			`"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
	}))
	defer srv.Close()

	a, cleanup, err := build(t.TempDir(), "", nil, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	a.cfg.LLM.BaseURL, a.cfg.LLM.Model = srv.URL, "fake"
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}

	if err := a.runOne(context.Background(), "do the thing"); err != nil {
		t.Fatal(err)
	}
	if got := a.usage.Total().DurationMS; got < 20 {
		t.Errorf("usage ledger DurationMS = %d, want >= 20 (the run's wall-clock time must be recorded)", got)
	}
}

// toolCallRespWithUsage/contentRespWithUsage are tui_e2e_test.go's
// tuiToolCall/tuiContent with an explicit prompt/completion usage count added,
// so a test can assert on exact token deltas instead of the fallback estimate
// send() falls back to when a response reports no usage at all.
func toolCallRespWithUsage(name, argsJSON string, prompt, completion int) string {
	b, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{{"message": map[string]any{
			"role": "assistant", "content": "",
			"tool_calls": []map[string]any{{"id": "c1", "type": "function",
				"function": map[string]any{"name": name, "arguments": argsJSON}}},
		}}},
		"usage": map[string]any{"prompt_tokens": prompt, "completion_tokens": completion},
	})
	return string(b)
}

func contentRespWithUsage(text string, prompt, completion int) string {
	b, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": text}}},
		"usage":   map[string]any{"prompt_tokens": prompt, "completion_tokens": completion},
	})
	return string(b)
}

// notFoundOffPOST answers any non-POST request (the LM Studio context-window
// probe runOne's detectContextWindow issues is a GET) with 404 so it can never
// consume one of a fake server's sequenced POST (chat-completion) responses —
// it doesn't touch client token counters either way (detectContextWindow uses
// its own parsing, not OpenAIClient's), but it WOULD otherwise desync a
// counter-indexed switch keyed on call order.
func notFoundOffPOST(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusNotFound)
		return true
	}
	return false
}

// Reflection must have its tokens land in the usage ledger before runOne returns — not only once picked up as
// a delta by some LATER task's recordUsage call. Before this fix, recordUsage
// fired exactly once per task, right after a.ag.Run() returned and BEFORE
// reflectAndStore's own LLM call; a process that exits before another task
// runs (one-shot mode, or /exit right after) lost those tokens for good.
func TestReflectionTokensFlushedBeforeRunOneReturns(t *testing.T) {
	setHome(t, t.TempDir())
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if notFoundOffPOST(w, r) {
			return
		}
		n++
		io.Copy(io.Discard, r.Body)
		switch n {
		case 1: // the task's own tool call
			io.WriteString(w, toolCallRespWithUsage("calc", `{"expression":"1+1"}`, 10, 5))
		case 2: // the task's final answer
			io.WriteString(w, contentRespWithUsage("the answer", 10, 5))
		default: // reflection's own call — a big, distinctive token count
			io.WriteString(w, contentRespWithUsage(`{"facts":[]}`, 1000, 500))
		}
	}))
	defer srv.Close()

	a, cleanup, err := build(t.TempDir(), "", nil, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	a.cfg.LLM.BaseURL, a.cfg.LLM.Model = srv.URL, "fake"
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}

	if err := a.runOne(context.Background(), "do the thing"); err != nil {
		t.Fatal(err)
	}

	// The reflection call alone reports 500 completion tokens — far more than
	// the task's own two calls (5+5=10) — so this can only pass if reflection's
	// tokens were flushed too, not just what was flushed before it ran.
	if got := a.usage.Total().Completion; got < 500 {
		t.Errorf("usage ledger completion tokens = %d, want >= 500 — reflection's tokens must be flushed before runOne returns, not left for a next task that may never come", got)
	}
}

// The TUI's streaming path does NOT reflect inline: it hands the transcript back
// and the caller decides where the pass runs. This pins both halves of that — the
// task returns without having made the learning call, and the ledger still gets
// every token once the pass is applied.
func TestRunTaskStreamingLeavesTheLearningPassToItsCaller(t *testing.T) {
	setHome(t, t.TempDir())
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if notFoundOffPOST(w, r) {
			return
		}
		n++
		io.Copy(io.Discard, r.Body)
		switch n {
		case 1: // the task's own tool call
			io.WriteString(w, toolCallRespWithUsage("calc", `{"expression":"1+1"}`, 10, 5))
		case 2: // the task's final answer
			io.WriteString(w, contentRespWithUsage("the answer", 10, 5))
		default: // reflection's own call — a big, distinctive token count
			io.WriteString(w, contentRespWithUsage(`{"facts":[]}`, 1000, 500))
		}
	}))
	defer srv.Close()

	a, cleanup, err := build(t.TempDir(), "", nil, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	a.cfg.LLM.BaseURL, a.cfg.LLM.Model = srv.URL, "fake"
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}

	tr, learn := a.runTaskStreaming(context.Background(), "do the thing", a.taskEpoch.Load())
	if !learn {
		t.Fatal("runTaskStreaming said this run isn't worth reflecting on; it finished normally")
	}
	// Nothing has reflected yet, and that IS the change: the pass used to sit
	// between the finished answer and the prompt coming back.
	if got := a.usage.Total().Completion; got >= 500 {
		t.Fatalf("usage ledger completion tokens = %d — reflection ran inside runTaskStreaming again, holding the prompt for the length of two model calls", got)
	}

	a.applyLessons(a.runReflect(context.Background(), a.prepareReflect(), tr))

	if got := a.usage.Total().Completion; got < 500 {
		t.Errorf("usage ledger completion tokens = %d, want >= 500 — applying a pass must bill what it cost", got)
	}
}

// The pass is billed to the model that actually ran it, even when the model
// changes while it is in flight. That is newly possible: the prompt comes back
// the moment the task ends, so the user can open /config and switch models with
// the learning call still running. applyLessons therefore bills res.job's own
// provider/model — captured when the pass was prepared — never whatever happens
// to be active when it lands.
func TestReflectionBilledToTheModelThatRanIt(t *testing.T) {
	setHome(t, t.TempDir())
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if notFoundOffPOST(w, r) {
			return
		}
		n++
		io.Copy(io.Discard, r.Body)
		switch n {
		case 1:
			io.WriteString(w, toolCallRespWithUsage("calc", `{"expression":"1+1"}`, 10, 5))
		case 2:
			io.WriteString(w, contentRespWithUsage("the answer", 10, 5))
		default: // the reflection call — distinctively large
			io.WriteString(w, contentRespWithUsage(`{"facts":[]}`, 1000, 500))
		}
	}))
	defer srv.Close()

	a, cleanup, err := build(t.TempDir(), "", nil, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	a.cfg.LLM.BaseURL, a.cfg.LLM.Model = srv.URL, "model-a"
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}

	tr, _ := a.runTaskStreaming(context.Background(), "do the thing", a.taskEpoch.Load())
	res := a.runReflect(context.Background(), a.prepareReflect(), tr) // the pass runs on model-a

	a.cfg.LLM.Model = "model-b" // …and the user switches models before it lands
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	a.applyLessons(res)

	byModel := map[string]usage.Total{}
	for _, tt := range a.usage.ByModel() {
		byModel[tt.Key] = tt
	}
	if got := byModel["local/model-a"].Completion; got < 500 {
		t.Errorf("model-a completion tokens = %d, want >= 500 — the pass ran on model-a and must be billed there", got)
	}
	if got := byModel["local/model-b"].Completion; got >= 500 {
		t.Errorf("model-b completion tokens = %d — model-a's learning pass was misattributed to the model the user switched to", got)
	}
}

// A model switch between tasks must not misattribute a PRIOR task's unflushed
// reflection tokens to the NEW model, nor price them at the new model's rate.
// wire() seeds the new client with the old client's cumulative token COUNT so
// it survives the switch, but recordUsage's own delta baseline (a.lastPrompt/
// a.lastCompl) is untouched by wire() — so anything left unflushed under the
// old model would otherwise surface in the new model's very first recordUsage
// delta. Flushing reflection's tokens immediately (this fix) closes that gap:
// it happens before the switch has any chance to occur.
func TestModelSwitchDoesNotMisattributeReflectionTokens(t *testing.T) {
	setHome(t, t.TempDir())
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if notFoundOffPOST(w, r) {
			return
		}
		n++
		io.Copy(io.Discard, r.Body)
		switch n {
		case 1:
			io.WriteString(w, toolCallRespWithUsage("calc", `{"expression":"1+1"}`, 10, 5))
		case 2:
			io.WriteString(w, contentRespWithUsage("the answer", 10, 5))
		case 3: // reflection, facts half — still running on model-a
			io.WriteString(w, contentRespWithUsage(`{"facts":[]}`, 1000, 500))
		case 4: // reflection, pitfalls half — a local provider asks the two separately
			io.WriteString(w, contentRespWithUsage(`{"pitfalls":[]}`, 200, 100))
		default: // the second task, after switching to model-b
			io.WriteString(w, contentRespWithUsage("done", 7, 3))
		}
	}))
	defer srv.Close()

	a, cleanup, err := build(t.TempDir(), "", nil, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	a.cfg.LLM.BaseURL, a.cfg.LLM.Model = srv.URL, "model-a"
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	if err := a.runOne(context.Background(), "do the thing"); err != nil {
		t.Fatal(err)
	}

	a.cfg.LLM.Model = "model-b" // simulate /login switching models mid-session
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	if err := a.runOne(context.Background(), "do another thing"); err != nil {
		t.Fatal(err)
	}

	byModel := map[string]usage.Total{}
	for _, tt := range a.usage.ByModel() {
		byModel[tt.Key] = tt
	}
	if got := byModel["local/model-a"].Completion; got != 610 {
		t.Errorf("model-a completion tokens = %d, want 610 (its task's 10 + both reflection halves' 500+100, all attributed to the model actually active when they ran)", got)
	}
	if got := byModel["local/model-b"].Completion; got != 3 {
		t.Errorf("model-b completion tokens = %d, want 3 (only its own task's tokens — not model-a's leftover reflection tokens misattributed, and mispriced at model-b's rate)", got)
	}
}

func TestRewindRestoresFiles(t *testing.T) {
	ws := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = ws
	cfg.File = config.FilePolicy{Default: "allow", Jail: "."}
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: ws, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	abs := filepath.Join(ws, "a.txt")
	newAbs := filepath.Join(ws, "b.txt")
	os.WriteFile(abs, []byte("original"), 0o644)

	cp := a.beginCheckpoint("edit stuff")
	a.snapFile(abs) // the file tool calls this before each change; mimic it here
	os.WriteFile(abs, []byte("changed"), 0o644)
	a.snapFile(newAbs)
	os.WriteFile(newAbs, []byte("brand new"), 0o644)
	a.endCheckpoint(cp)

	rows := a.rewindRows()
	if len(rows) != 1 {
		t.Fatalf("rewindRows = %d, want 1", len(rows))
	}
	a.applyRewind(rows[0].idx)

	if d, _ := os.ReadFile(abs); string(d) != "original" {
		t.Errorf("a.txt = %q, want restored to 'original'", d)
	}
	if _, err := os.Stat(newAbs); !os.IsNotExist(err) {
		t.Error("a file created in the rewound turn should be removed")
	}
	if len(a.checkpoints) != 0 {
		t.Errorf("checkpoints should be trimmed to before the target, got %d", len(a.checkpoints))
	}
}

func TestRewindPreview(t *testing.T) {
	ws := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = ws
	cfg.File = config.FilePolicy{Default: "allow", Jail: "."}
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: ws, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	abs, newAbs := filepath.Join(ws, "a.txt"), filepath.Join(ws, "b.txt")
	os.WriteFile(abs, []byte("old\n"), 0o644)
	cp := a.beginCheckpoint("edit")
	a.snapFile(abs)
	os.WriteFile(abs, []byte("new\n"), 0o644)
	a.snapFile(newAbs)
	os.WriteFile(newAbs, []byte("created\n"), 0o644)
	a.endCheckpoint(cp)

	items, _ := a.rewindPreview(0)
	var restore, del bool
	for _, it := range items {
		if it.Rel == "a.txt" && it.Kind == "restore" && strings.Contains(it.Diff, "old") {
			restore = true
		}
		if it.Rel == "b.txt" && it.Kind == "delete" {
			del = true
		}
	}
	if !restore || !del {
		t.Errorf("preview = %+v; want a restore (a.txt) + a delete (b.txt)", items)
	}
}

// A stat/read failure that ISN'T "file doesn't exist" (permission, I/O) must
// not be recorded as "created" — rewind would otherwise delete a file that
// was already there before the turn even started.
func TestSnapFileTreatsUnreadableAsExistingNotCreated(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	if runtime.GOOS == "windows" {
		t.Skip("chmod can't make a file unreadable on Windows")
	}
	ws := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = ws
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: ws, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	abs := filepath.Join(ws, "locked.txt")
	if err := os.WriteFile(abs, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(abs, 0o000); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(abs, 0o644) // let TempDir cleanup remove it

	cp := a.beginCheckpoint("touch a locked file")
	a.snapFile(abs)
	a.endCheckpoint(cp)

	snap := cp.files[abs]
	if !snap.existed {
		t.Error("an unreadable (not missing) file must be recorded as existed:true")
	}
	if !snap.tooBig {
		t.Error("an unreadable file can't be snapshotted — want the skip-on-restore marker")
	}
}

// A rewind that fails to restore/delete a file must keep the checkpoint
// (retryable) instead of discarding the only copy of the prior content.
func TestApplyRewindKeepsCheckpointOnRestoreFailure(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	ws := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = ws
	cfg.File = config.FilePolicy{Default: "allow", Jail: "."}
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: ws, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	abs := filepath.Join(ws, "a.txt")
	if err := os.WriteFile(abs, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}

	cp := a.beginCheckpoint("edit then get blocked")
	a.snapFile(abs)
	os.WriteFile(abs, []byte("changed"), 0o644)
	a.endCheckpoint(cp)

	// Make the restore write fail: no write permission on the file itself.
	if err := os.Chmod(abs, 0o444); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(abs, 0o644)

	rows := a.rewindRows()
	out := a.applyRewind(rows[0].idx)

	if len(a.checkpoints) != 1 {
		t.Errorf("checkpoints = %d, want 1 (kept for retry after a failed restore)", len(a.checkpoints))
	}
	joined := strings.Join(out, "\n")
	if !strings.Contains(joined, "failed to restore") {
		t.Errorf("output = %q, want it to report the failed restore instead of claiming success", joined)
	}
}

// A checkpoint's histLen indexes a specific session's conversation — starting
// or switching to a different named session must invalidate it, or a later
// /rewind could apply the old session's history-length index to the new one.
// newNamedSession makes no checkpoint-specific call at all: it goes through
// wire() (SetHistory carries the old thread forward) and then Reset(), both of
// which bump Agent.historyGen — so the checkpoint's captured generation
// mismatches structurally, without newNamedSession needing to know checkpoints
// exist.
func TestNewNamedSessionResetsCheckpoints(t *testing.T) {
	ws := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = ws
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: ws, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	a.beginCheckpoint("do something")
	if len(a.checkpoints) != 1 {
		t.Fatal("checkpoint not recorded")
	}
	if err := a.newNamedSession("other", false); err != nil {
		t.Fatal(err)
	}
	if rows := a.rewindRows(); len(rows) != 0 {
		t.Errorf("checkpoints = %d after /new, want 0 — a checkpoint from before switching sessions indexes "+
			"the old thread, so a later /rewind must not silently misapply instead of being invalidated", len(rows))
	}
}

// fakeSummaryLLM stands in for a real model so Compact() can run in a test
// without any network call: it always returns a short canned summary.
type fakeSummaryLLM struct{}

func (fakeSummaryLLM) Chat(_ context.Context, _ []llm.Message, _ []map[string]any) (llm.Message, error) {
	return llm.Message{Role: "assistant", Content: "SUMMARY: did stuff"}, nil
}

// Compact() shrinks the agent's history down to a short LLM-written summary,
// so an open checkpoint's histLen (captured against the old, long history) is
// just as stale afterward as it is after switchSession/newNamedSession. This
// used to rely on the compactDoneMsg success handler remembering to call an
// explicit resetCheckpoints — easy to miss (it originally was): applyRewind's
// len(hist) guard silently clamped the stale histLen down to the new (short)
// length, so a later /rewind reported "rewound" while trimming nothing from
// the conversation — the checkpoint looked honored when it wasn't. Now
// Compact() itself bumps Agent.historyGen, so the checkpoint's captured
// generation mismatches structurally, regardless of what any caller does.
func TestCompactResetsCheckpoints(t *testing.T) {
	ws := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = ws
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: ws, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	a.ag = agent.New(fakeSummaryLLM{}, tool.NewRegistry(tool.NewCalc()), nil, nil, "", 5)
	a.ag.Run(context.Background(), "task 1")
	a.ag.Run(context.Background(), "task 2")

	// A checkpoint taken mid-task, well into the (still long) history.
	cp := a.beginCheckpoint("do something")
	a.endCheckpoint(cp)
	if len(a.checkpoints) != 1 {
		t.Fatal("checkpoint not recorded")
	}

	m := &tuiModel{app: a, ctx: context.Background(), input: textarea.New()}
	cmd := m.startCompact(false, "")
	msg := cmd().(compactDoneMsg)
	if msg.err != nil || msg.n == 0 {
		t.Fatalf("compact = (n=%d, err=%v), want a real (non no-op) compact for this test", msg.n, msg.err)
	}
	m.Update(msg)

	if rows := a.rewindRows(); len(rows) != 0 {
		t.Errorf("checkpoints = %d after Compact, want 0 — a checkpoint from before Compact indexes "+
			"the discarded history, so a later /rewind must not silently no-op instead of being invalidated", len(rows))
	}
}

// remember()'s ordinary per-turn rolling-window trim (the FIFO cut once history
// exceeds maxHistory) is a THIRD path — distinct from session-switch and
// Compact — that shifts which messages a checkpoint's histLen points at. But
// unlike those two (a genuine reshape that discards the ENTIRE prior history),
// a routine trim only drops a PREFIX: a checkpoint's target boundary can be
// REMAPPED forward across it instead of invalidated outright — see
// Agent.FrontTrimCount / checkpointValid / effectiveHistLen.
//
// This reproduces the original bug precisely: a checkpoint opened for a turn
// whose OWN end-of-turn remember() call is what triggers the very trim that
// used to invalidate it (historyGen used to bump on every trim, not just a
// genuine reshape) — often the instant that turn finishes, before the user
// ever gets a chance to use /rewind. Worst right after a session restore: the
// restored history already sits at (or near) the cap, so the very FIRST
// post-restore task trips this immediately, every time.
func TestHistoryTrimRemapsOwnTaskCheckpoint(t *testing.T) {
	// A canned single-turn reply (no tool calls) from a fake OpenAI-compatible
	// server, so a.wire() builds a REAL agent — exercising the actual rolling
	// trim inside remember(), not a hand-rolled stand-in for it.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer srv.Close()
	ws := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = ws
	cfg.LLM.BaseURL = srv.URL + "/v1"
	cfg.LLM.Type = ""
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: ws, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	a.ag.SetMaxHistory(4) // small cap — a couple of turns are enough to reach it

	a.ag.Run(context.Background(), "task 1")
	a.ag.Run(context.Background(), "task 2") // history now sits AT the cap (4) — not yet over it

	// A checkpoint taken here, for task 3 — the SAME task whose own end-of-turn
	// trim is about to fire.
	cp := a.beginCheckpoint("task 3")
	a.endCheckpoint(cp)
	if len(a.checkpoints) != 1 {
		t.Fatal("checkpoint not recorded")
	}

	a.ag.Run(context.Background(), "task 3") // pushes past the cap → task 3's OWN trim fires

	if rows := a.rewindRows(); len(rows) != 1 {
		t.Fatalf("checkpoints = %d after task 3's own trim, want 1 — a checkpoint must survive the "+
			"very trim its own task triggered, or /rewind is broken the instant a task finishes", len(rows))
	}
	out := strings.Join(a.rewindCommand("1"), " ")
	if strings.Contains(out, "nothing to rewind") {
		t.Fatalf("rewindCommand = %q, want it to actually apply the rewind, not report it as invalid", out)
	}
	// maxHistory=4: task 1 + task 2 leave history at exactly 4 (H=4 at capture,
	// frontTrimAtCapture=0). Task 3 appends 2 more (6 total) and its trim drops
	// the oldest 2 — task 1's pair — back down to 4, bumping FrontTrimCount to 2.
	// effectiveHistLen = 4 - (2-0) = 2: task 1's pair is gone for good (a real,
	// unrecoverable cap eviction, unrelated to rewind) but task 2's pair is
	// exactly what should remain after undoing task 3.
	if got := a.ag.SessionLen(); got != 2 {
		t.Errorf("SessionLen after rewind = %d, want 2 (task 3 undone, task 2's pair kept)", got)
	}
}

// A checkpoint's target boundary can also be trimmed away by a LATER task's
// front-trim — not the one from its own task (see
// TestHistoryTrimRemapsOwnTaskCheckpoint for that, now-fixed, case). That must
// still be correctly rejected: effectiveHistLen goes negative once the trimmed
// prefix has grown past the checkpoint's own captured boundary, and the
// checkpoint's target state genuinely no longer exists anywhere in history.
func TestHistoryTrimInvalidatesEarlierCheckpoint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer srv.Close()
	ws := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = ws
	cfg.LLM.BaseURL = srv.URL + "/v1"
	cfg.LLM.Type = ""
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: ws, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	a.ag.SetMaxHistory(4)

	a.ag.Run(context.Background(), "task 1") // history: 2

	// A checkpoint taken before task 2 — its target boundary (histLen=2) sits
	// right after task 1's pair.
	cp := a.beginCheckpoint("task 2")
	a.endCheckpoint(cp)
	if len(a.checkpoints) != 1 {
		t.Fatal("checkpoint not recorded")
	}

	a.ag.Run(context.Background(), "task 2") // history: 4, still at the cap — no trim yet
	a.ag.Run(context.Background(), "task 3") // history: 6 → trims away task 1's pair (2 dropped)
	a.ag.Run(context.Background(), "task 4") // history: 6 → trims away task 2's pair (2 dropped) —
	// exactly the pair the checkpoint's boundary sat right after, so it's now
	// genuinely gone, not just shifted.

	if rows := a.rewindRows(); len(rows) != 0 {
		t.Errorf("checkpoints = %d, want 0 — the checkpoint's target boundary was itself trimmed away "+
			"by a LATER task's trim (not its own), so it must still be rejected as stale", len(rows))
	}
	if out := strings.Join(a.rewindCommand("1"), " "); !strings.Contains(out, "nothing to rewind") {
		t.Errorf("rewindCommand = %q, want it to report nothing to rewind to", out)
	}
}

// /clear's TUI handler wipes a.ag's history via Reset() exactly like /new and
// Compact do, so an open checkpoint's histLen is exactly as stale afterward.
// Reset() bumps Agent.historyGen itself, so this is caught structurally even
// though /clear's handler makes no explicit checkpoint-invalidating call at all.
func TestTuiClearResetsCheckpoints(t *testing.T) {
	ws := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = ws
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: ws, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	cp := a.beginCheckpoint("do something")
	a.endCheckpoint(cp)
	if len(a.checkpoints) != 1 {
		t.Fatal("checkpoint not recorded")
	}

	m := &tuiModel{app: a, input: textarea.New()}
	m.runCommand("/clear")

	if rows := a.rewindRows(); len(rows) != 0 {
		t.Errorf("checkpoints = %d after /clear, want 0 — a checkpoint from before /clear indexes "+
			"the wiped history, so a later /rewind must not silently misapply instead of being invalidated", len(rows))
	}
}

// The plain (non-TUI) REPL's /clear handler has the identical exposure: it
// wipes a.ag's history the same way, via the same Reset() that bumps
// Agent.historyGen — caught structurally with no checkpoint-specific call here.
func TestPlainClearResetsCheckpoints(t *testing.T) {
	ws := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = ws
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: ws, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	cp := a.beginCheckpoint("do something")
	a.endCheckpoint(cp)
	if len(a.checkpoints) != 1 {
		t.Fatal("checkpoint not recorded")
	}

	a.command(context.Background(), "/clear")

	if rows := a.rewindRows(); len(rows) != 0 {
		t.Errorf("checkpoints = %d after /clear, want 0 — a checkpoint from before /clear indexes "+
			"the wiped history, so a later /rewind must not silently misapply instead of being invalidated", len(rows))
	}
}

// The plain REPL's MANUAL /compact goes through the same Agent.Compact(),
// which bumps historyGen itself — invalidating an open checkpoint here too,
// with no checkpoint-specific call in this handler at all.
func TestPlainCompactResetsCheckpoints(t *testing.T) {
	ws := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = ws
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: ws, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	a.ag = agent.New(fakeSummaryLLM{}, tool.NewRegistry(tool.NewCalc()), nil, nil, "", 5)
	a.ag.Run(context.Background(), "task 1")
	a.ag.Run(context.Background(), "task 2")

	cp := a.beginCheckpoint("do something")
	a.endCheckpoint(cp)
	if len(a.checkpoints) != 1 {
		t.Fatal("checkpoint not recorded")
	}

	a.command(context.Background(), "/compact")

	if rows := a.rewindRows(); len(rows) != 0 {
		t.Errorf("checkpoints = %d after /compact, want 0 — a checkpoint from before /compact indexes "+
			"the discarded history, so a later /rewind must not silently misapply instead of being invalidated", len(rows))
	}
}

// runOne's end-of-task AUTOMATIC compaction is a fourth, distinct path (not the
// TUI's auto-compact, not a manual /compact) that replaces a.ag's history the
// same way Compact always has — caught the same way, via historyGen, with no
// checkpoint-specific call needed in runOne either.
func TestRunOneAutoCompactResetsCheckpoints(t *testing.T) {
	// A canned reply whose usage.prompt_tokens (9000) sits well past 75% of a
	// small 10000-token window, so shouldAutoCompact() fires for real inside
	// runOne — not a hand-rolled stand-in for the gating logic.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}],`+
			`"usage":{"prompt_tokens":9000,"completion_tokens":5}}`)
	}))
	defer srv.Close()

	ws := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = ws
	cfg.LLM.BaseURL = srv.URL + "/v1"
	cfg.LLM.Type = ""
	cfg.LLM.ContextWindow = 10000
	cfg.ReflectDisabled = true // keep this test about auto-compact, not reflection
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: ws, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}

	// Build up enough session length for autoCompactNeeded's floor (sessionLen
	// >= 4) before taking the checkpoint under test.
	a.ag.Run(context.Background(), "task 1")
	a.ag.Run(context.Background(), "task 2")

	cp := a.beginCheckpoint("do something")
	a.endCheckpoint(cp)
	if len(a.checkpoints) != 1 {
		t.Fatal("checkpoint not recorded")
	}

	if err := a.runOne(context.Background(), "task 3"); err != nil {
		t.Fatalf("runOne: %v", err)
	}

	if rows := a.rewindRows(); len(rows) != 0 {
		t.Errorf("checkpoints = %d after runOne's auto-compact, want 0 — a checkpoint from before it "+
			"indexes the discarded history, so a later /rewind must not silently misapply instead of being invalidated", len(rows))
	}
}

// TestStructuralInvalidationCatchesUnknownMutator is the proof that this fix
// closes the whole BUG CLASS, not just the specific call sites enumerated
// above. Every test above exercises a real call site in this codebase — but
// the actual failure mode this whole file guards against is a FUTURE call
// site nobody has written yet. There is no longer a resetCheckpoints to wire
// up at all, so this simulates that future path directly: it calls
// Agent.SetHistory itself, bypassing every app-level helper (wire, /clear,
// /compact, /new, /sessions — none of which are invoked here), standing in for
// some hypothetical caller that discontinuously replaces history and has never
// heard of checkpoints. If invalidation only worked because each known caller
// remembers to say so, this would slip through exactly like the original bug.
// It doesn't: SetHistory bumps Agent.historyGen unconditionally, so the
// checkpoint's captured generation mismatches no matter who called it or why.
func TestStructuralInvalidationCatchesUnknownMutator(t *testing.T) {
	ws := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = ws
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: ws, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	a.ag = agent.New(fakeSummaryLLM{}, tool.NewRegistry(tool.NewCalc()), nil, nil, "", 5)
	a.ag.Run(context.Background(), "task 1")
	a.ag.Run(context.Background(), "task 2")

	cp := a.beginCheckpoint("do something")
	a.endCheckpoint(cp)
	if len(a.checkpoints) != 1 {
		t.Fatal("checkpoint not recorded")
	}

	// A brand-new, never-before-seen way to discontinuously mutate history —
	// no resetCheckpoints call anywhere near it, because none exists to call.
	a.ag.SetHistory([]llm.Message{llm.User("an entirely different, unrelated conversation")})

	if rows := a.rewindRows(); len(rows) != 0 {
		t.Errorf("checkpoints = %d after an untracked SetHistory call, want 0 — invalidation must be "+
			"structural (a generation mismatch), not dependent on this call site having been specifically "+
			"taught about checkpoints", len(rows))
	}
	if out := strings.Join(a.rewindCommand("1"), " "); !strings.Contains(out, "nothing to rewind") {
		t.Errorf("rewindCommand after an untracked SetHistory call = %q, want it to report nothing to "+
			"rewind to", out)
	}
}

// TestApplyRewindPreservesEarlierCheckpoints guards the other direction: a
// successful /rewind truncates history back to the target checkpoint, which
// must NOT itself invalidate an EARLIER checkpoint still in the list — that
// earlier checkpoint's histLen indexes a prefix the truncation leaves
// byte-for-byte untouched, so the user can still rewind further back with a
// second /rewind. This only holds because applyRewind truncates via
// Agent.TruncateHistory (which does not bump historyGen), not SetHistory.
func TestApplyRewindPreservesEarlierCheckpoints(t *testing.T) {
	ws := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = ws
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: ws, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	a.ag = agent.New(fakeSummaryLLM{}, tool.NewRegistry(tool.NewCalc()), nil, nil, "", 5)

	cpEarlier := a.beginCheckpoint("task 1")
	a.ag.Run(context.Background(), "task 1")
	a.endCheckpoint(cpEarlier)

	cpLater := a.beginCheckpoint("task 2")
	a.ag.Run(context.Background(), "task 2")
	a.endCheckpoint(cpLater)

	rows := a.rewindRows()
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2 checkpoints before any rewind", len(rows))
	}

	// Rewind to the LATER checkpoint (rows are newest-first, so index 0).
	a.applyRewind(rows[0].idx)

	if rows := a.rewindRows(); len(rows) != 1 {
		t.Fatalf("rows = %d after rewinding to the later checkpoint, want 1 (the earlier one) still "+
			"offered — not invalidated by the rewind's own history truncation", len(rows))
	}
}

func TestCdCommand(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "proj", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Workspace = ws
	cfg.File = config.FilePolicy{Default: "allow", Jail: "."}
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: ws, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	if out := strings.Join(a.cdCommand("proj"), " "); !strings.Contains(out, "proj") {
		t.Fatalf("cd proj = %q", out)
	}
	if filepath.Base(a.effectiveDir()) != "proj" {
		t.Errorf("effectiveDir = %q, want …/proj", a.effectiveDir())
	}
	if abs, err := a.pol.Resolve("note.txt"); err != nil || filepath.Base(filepath.Dir(abs)) != "proj" {
		t.Errorf("Resolve(note.txt) = %q,%v, want under proj", abs, err)
	}
	// the workdir survives a re-wire (e.g. a /permissions or /offline toggle)
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	if filepath.Base(a.pol.Workdir()) != "proj" {
		t.Errorf("workdir lost after re-wire: %q", a.pol.Workdir())
	}
	// a missing dir and an out-of-jail target both error
	if out := strings.Join(a.cdCommand("proj/nope"), " "); !strings.Contains(out, "cd:") {
		t.Errorf("cd to a missing dir should error: %q", out)
	}
	if out := strings.Join(a.cdCommand("../.."), " "); !strings.Contains(out, "cd:") {
		t.Errorf("cd outside the jail should error: %q", out)
	}
}

func TestCustomProvider(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}

	a.addProvider("mylab http://localhost:8080/v1 llama-3")
	if a.cfg.Providers["mylab"].BaseURL != "http://localhost:8080/v1" {
		t.Fatalf("custom provider not stored: %+v", a.cfg.Providers["mylab"])
	}
	// add + key in one command; the key must land as the key, not the model.
	a.addProvider("onestep https://api.co/v1 gpt-x key=sk-onestep")
	if p := a.cfg.Providers["onestep"]; p.APIKey != "sk-onestep" || p.Model != "gpt-x" || p.BaseURL != "https://api.co/v1" {
		t.Errorf("add-with-key stored wrong: %+v", p)
	}
	// a bad base_url is reported (not silently accepted)
	if out := strings.Join(a.addProvider("bad ftp://x"), " "); !strings.Contains(out, "http://") {
		t.Errorf("bad url = %q, want an http:// hint", out)
	}
	// a key can be set for a custom provider (was rejected before)
	if out := strings.Join(a.setProviderKey("mylab", "sk-x"), " "); !strings.Contains(out, "saved") {
		t.Errorf("setProviderKey(custom) = %q, want saved", out)
	}
	if l, ok := config.ResolveProvider(a.cfg, "mylab"); !ok || l.APIKey != "sk-x" || l.Model != "llama-3" {
		t.Errorf("ResolveProvider(mylab) = %+v,%v", l, ok)
	}
	found := false
	for _, n := range a.configuredProviderNames() {
		if n == "mylab" {
			found = true
		}
	}
	if !found {
		t.Errorf("custom provider missing from configuredProviderNames: %v", a.configuredProviderNames())
	}
	// a name that was never added is still rejected, with the add hint
	if out := strings.Join(a.setProviderKey("ghost", "x"), " "); !strings.Contains(out, "/ai add") {
		t.Errorf("unknown provider key = %q, want the add hint", out)
	}
}

func TestCtrlUClearsInput(t *testing.T) {
	m := &tuiModel{input: textarea.New()}
	m.input.SetValue("oops, pasted clipboard garbage")
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlU})
	if m.input.Value() != "" {
		t.Errorf("ctrl+u should clear the input, got %q", m.input.Value())
	}
}

func TestCommandWhileBusy(t *testing.T) {
	m := &tuiModel{width: 80, input: textarea.New(),
		app: &app{cfg: config.Default(), workspace: t.TempDir()}}
	// a bare, read-only command runs immediately while busy (not queued)
	m.commandWhileBusy("/help")
	if len(m.queued) != 0 {
		t.Errorf("/help should run while busy, not queue: %v", m.queued)
	}
	// a mutating subcommand is queued (not dropped) until the task finishes
	m.history = nil
	m.commandWhileBusy("/sessions delete foo")
	if len(m.queued) != 1 || m.queued[0] != "/sessions delete foo" {
		t.Errorf("/sessions <arg> should be queued while busy, got %v", m.queued)
	}
	if !strings.Contains(strings.Join(m.history, "\n"), "queued") {
		t.Errorf("expected a 'queued' notice, got %q", m.history)
	}
}

func TestSpawnAgentConcurrent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"done"}}]}`)
	}))
	defer srv.Close()
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.LLM.BaseURL = srv.URL + "/v1"
	cfg.LLM.Type = ""
	cfg.Spawn.Default = "allow" // relaxed: no prompts, so the fan-out runs unattended
	cfg.Agents = map[string]config.AgentProfile{
		"a": {Provider: "local"}, "b": {Provider: "local"}, "c": {Provider: "local"},
	}
	usageStore, _ := usage.Open(filepath.Join(t.TempDir(), "u.json"))
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, usage: usageStore,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	// spawn three sub-agents at once — the parallel fan-out path. -race guards the
	// shared usage ledger and spawn counter.
	var wg sync.WaitGroup
	for _, p := range []string{"a", "b", "c"} {
		wg.Add(1)
		go func(p string) {
			defer wg.Done()
			if out, err := a.spawnAgent(context.Background(), p, "do x", ""); err != nil || !strings.Contains(out, "done") {
				t.Errorf("profile %s: out=%q err=%v", p, out, err)
			}
		}(p)
	}
	wg.Wait()
}

func TestRestoredSessionRendersRecap(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	a.ag.SetHistory([]llm.Message{llm.User("build a thing"), {Role: "assistant", Content: "built it"}})
	a.sessionRestored = true

	m, err := a.newTUIModel(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	joined := stripAnsi(strings.Join(m.history, "\n"))
	for _, want := range []string{"restored session", "build a thing", "built it"} {
		if !strings.Contains(joined, want) {
			t.Errorf("recap missing %q in:\n%s", want, joined)
		}
	}
}

// stripAnsi removes color/style escape sequences so tests can assert on the text
// of styled (e.g. markdown-rendered) output.
func stripAnsi(s string) string {
	return regexp.MustCompile("\\x1b\\[[0-9;]*m").ReplaceAllString(s, "")
}

// Changed-your-mind: while a task runs, Up with an empty input pulls the most
// recent queued (type-ahead) message back into the input to edit or drop.
func TestUpRecallsQueuedMessage(t *testing.T) {
	m := &tuiModel{input: textarea.New(), state: stRunning, queued: []string{"first", "second"}}
	m.handleKey(tea.KeyMsg{Type: tea.KeyUp})
	if m.input.Value() != "second" {
		t.Errorf("recalled %q, want 'second'", m.input.Value())
	}
	if len(m.queued) != 1 || m.queued[0] != "first" {
		t.Errorf("queue after recall = %v, want [first]", m.queued)
	}
}

func TestQueuedViewPinsMessages(t *testing.T) {
	m := &tuiModel{queued: []string{"fix the bug", "add a test"}}
	out := strings.Join(m.queuedView(), "\n")
	if !strings.Contains(out, "fix the bug") || !strings.Contains(out, "add a test") {
		t.Errorf("pinned queue missing messages:\n%s", out)
	}
	if got := (&tuiModel{}).queuedView(); len(got) != 0 {
		t.Errorf("empty queue should pin nothing, got %v", got)
	}
	// ⟳ is the live network-retry status icon (see the retry-status line) — a
	// queued item must not reuse it, or it visually reads as "this is retrying"
	// right next to actual retry backoff lines (the operator's exact confusion).
	if strings.Contains(out, "⟳") {
		t.Errorf("queued items must not use the retry icon ⟳:\n%s", out)
	}
}

// A sub-agent's observation (LLM final / external CLI report) renders as
// markdown — no raw ** markers — and is NOT capped at 25 lines like ordinary
// tool output.
func TestSubagentResultRendersMarkdown(t *testing.T) {
	m := &tuiModel{width: 80, app: &app{cfg: config.Default()}}
	long := strings.Repeat("- finding line\n", 40) // > the 25-line outputLines cap
	got := strings.Join(m.renderEvent(uiEvent{kind: "observation", fields: map[string]any{
		"tool": "agent", "content": "**Critical** issue found\n\n" + long}}), "\n")
	if strings.Contains(got, "**") {
		t.Error("markdown markers leaked into the sub-agent result render")
	}
	if !strings.Contains(got, "Critical") {
		t.Error("content lost in render")
	}
	if n := strings.Count(got, "finding"); n < 40 { // glamour restyles the bullets
		t.Errorf("sub-agent result must not be capped: %d/40 lines", n)
	}
	// ordinary tool output stays capped + raw
	raw := m.renderEvent(uiEvent{kind: "observation", fields: map[string]any{
		"tool": "run", "content": long}})
	if len(raw) > 27 {
		t.Errorf("plain output should stay capped, got %d lines", len(raw))
	}
}

// A tool call's displayed params must show the LITERAL characters the model
// sent — plain json.Marshal HTML-escapes &, <, > (e.g. "&&" → "&&"),
// which is meaningless outside an HTML context and makes an ordinary shell
// command ("a && b", "a > out.txt") unreadable in the tool-call preview line.
func TestToolCallDisplayDoesNotHTMLEscapeParams(t *testing.T) {
	m := &tuiModel{width: 120, app: &app{cfg: config.Default()}}
	got := strings.Join(m.renderEvent(uiEvent{kind: "tool_call", fields: map[string]any{
		"tool": "run", "action": "shell",
		"params": map[string]any{"command": "cd /tmp && go run main.go"},
	}}), "\n")
	if strings.Contains(got, "\\u0026") {
		t.Errorf("params rendered HTML-escaped: %q", got)
	}
	if !strings.Contains(got, "&&") {
		t.Errorf("literal && missing from rendered tool call: %q", got)
	}
}

func TestRenderMarkdownKeepsContent(t *testing.T) {
	out := renderMarkdown("Wrote **hello.sh** and ran it.", 80)
	if !strings.Contains(out, "hello.sh") {
		t.Errorf("markdown render dropped content: %q", out)
	}
	if renderMarkdown("", 80) != "" {
		t.Error("empty input must stay empty")
	}
}

func TestModeLine(t *testing.T) {
	m := &tuiModel{app: &app{}, accent: lipgloss.Color("13")}
	if !strings.Contains(m.modeLine(), "auto mode on") {
		t.Errorf("auto: %q", m.modeLine())
	}
	m.app.planMode.Store(true)
	if !strings.Contains(m.modeLine(), "plan mode on") {
		t.Errorf("plan: %q", m.modeLine())
	}
}

func TestRenderMarkdownConvertsLatex(t *testing.T) {
	out := renderMarkdown(`.jpg $\rightarrow$ Images`, 80)
	if !strings.Contains(out, "→") || strings.Contains(out, "rightarrow") {
		t.Errorf("LaTeX not converted to unicode arrow: %q", out)
	}
}

// An approval's FULL detail (incl. a long sub-agent/external task) is never
// out of reach: the pinned panel shows it whole when it fits, and when it is
// taller than the panel allows, it goes to the log unabridged as well.
func TestApprovalDetailFullyVisible(t *testing.T) {
	long := strings.TrimSpace(strings.Repeat("review everything carefully ", 10)) // ~280 chars
	req := approvalReq{kind: "external agent", detail: "codex · /some/dir\n  task: " + long, reply: make(chan bool, 1)}
	rejoin := func(rows []string) string {
		var b strings.Builder
		for _, r := range rows {
			b.WriteString(strings.TrimPrefix(stripAnsi(r), "    "))
		}
		return b.String()
	}

	tall := &tuiModel{bridge: newBridge(), input: textarea.New(), state: stRunning, width: 80, height: 60}
	tall.Update(approvalMsg(req))
	if !strings.Contains(rejoin(tall.approvalPanel(1<<10)), long) {
		t.Error("the panel must show the whole task when it fits")
	}

	m := &tuiModel{bridge: newBridge(), input: textarea.New(), state: stRunning, width: 80, height: 12}
	m.Update(approvalMsg(req))
	if !strings.Contains(rejoin(m.history), long) {
		t.Error("a task taller than the panel must be pushed to the log, not truncated")
	}
	// the one-line status stays single-line and clipped
	m.state = stApprove
	if p := m.approvePrompt(); strings.Contains(p, "\n") || strings.Contains(p, long) {
		t.Error("approvePrompt must be a single clipped line")
	}
}

// Batched tool calls each request approval concurrently. Showing one approval
// must NOT immediately wait for the next (that pre-fetch overwrote m.pending and
// orphaned the first reply channel — a forever "Thinking" hang). The next is
// fetched only after the current one is answered.
func TestApprovalSerializedNoPrefetch(t *testing.T) {
	m := &tuiModel{bridge: newBridge(), input: textarea.New(), state: stRunning}

	req := approvalReq{kind: "write", detail: "a.txt", reply: make(chan bool, 1)}
	_, cmd := m.Update(approvalMsg(req))
	if cmd != nil {
		t.Error("showing an approval must not issue a follow-up command (no pre-fetch)")
	}
	if m.pending == nil {
		t.Fatal("approval not recorded")
	}
	if m.state != stRunning {
		t.Error("an approval arriving over the plain running view must not take focus")
	}

	m.handleKey(tea.KeyMsg{Type: tea.KeyUp})
	_, cmd = m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	if !<-req.reply {
		t.Error("approval not granted on 'y'")
	}
	if m.pending != nil {
		t.Error("pending should be cleared after answering")
	}
	if cmd == nil {
		t.Error("answering should fetch the next queued approval")
	}
}

// A pending approval does NOT take the keyboard. Reported: with the prompt
// focused on arrival, typing was one stray letter away from answering it.
// The input stays live — y/n/a typed there are text — until ↑ moves focus to
// the prompt; there y/n/a/enter answer, other keys are ignored, and esc goes
// back to typing with the text kept and the approval still pending.
func TestApprovalAnswersOnlyAfterUp(t *testing.T) {
	m := &tuiModel{bridge: newBridge(), input: textarea.New(), state: stRunning}
	m.input.Focus()
	req := approvalReq{kind: "write", detail: "a.txt", reply: make(chan bool, 1)}
	m.Update(approvalMsg(req))
	if m.state != stRunning {
		t.Fatalf("state = %v, want stRunning — an arriving approval must not take focus", m.state)
	}
	for _, r := range "yna" {
		m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	if m.input.Value() != "yna" {
		t.Errorf("input = %q, want \"yna\" — letters typed at the input are text", m.input.Value())
	}
	if m.pending == nil || len(req.reply) != 0 {
		t.Fatal("a letter typed at the input answered the approval")
	}

	m.handleKey(tea.KeyMsg{Type: tea.KeyUp})
	if m.state != stApprove {
		t.Fatalf("state after ↑ = %v, want stApprove", m.state)
	}
	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'h'}})
	if m.input.Value() != "yna" || m.pending == nil {
		t.Errorf("focused prompt: 'h' changed input to %q or answered", m.input.Value())
	}
	m.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
	if m.state != stRunning || m.pending == nil {
		t.Errorf("esc: state = %v, pending = %v; want back to typing, still pending", m.state, m.pending != nil)
	}

	m.handleKey(tea.KeyMsg{Type: tea.KeyUp})
	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	if ok := <-req.reply; !ok || m.pending != nil {
		t.Errorf("↑ then y: reply = %v, pending = %v; want approved", ok, m.pending != nil)
	}
	if m.input.Value() != "yna" {
		t.Errorf("answering lost the typed text: %q", m.input.Value())
	}
}

// Focused with ↑, the prompt starts on Yes: ↑ is the step that keeps typing
// from answering it, and ↑ Enter approves. But ↑ is also the previous message,
// so a prompt that came in just before it starts on No.
func TestApprovalFocusStartsOnYesUnlessJustArrived(t *testing.T) {
	ask := func(m *tuiModel) chan bool {
		req := approvalReq{kind: "run", detail: "go build ./...", reply: make(chan bool, 1)}
		m.Update(approvalMsg(req))
		return req.reply
	}
	m := &tuiModel{bridge: newBridge(), input: textarea.New(), state: stRunning}
	m.input.Focus()
	reply := ask(m)
	m.handleKey(tea.KeyMsg{Type: tea.KeyUp})
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	if ok := <-reply; ok {
		t.Error("↑ Enter approved a prompt that had just come in; want No")
	}

	reply = ask(m)
	m.apShown = time.Now().Add(-2 * approvalFresh) // on screen a while
	m.handleKey(tea.KeyMsg{Type: tea.KeyUp})
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	if ok := <-reply; !ok {
		t.Error("↑ Enter did not approve a prompt that had been on screen; want Yes")
	}

	// Came in behind /config: new when the panel closes, however long ago.
	m.state = stConfig
	reply = ask(m)
	m.apShown = time.Now().Add(-time.Minute) // a stale stamp must not count
	m.Update(spinner.TickMsg{})              // a message with the panel still up
	m.state = stRunning                      // the panel closes
	m.Update(spinner.TickMsg{})
	m.handleKey(tea.KeyMsg{Type: tea.KeyUp})
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	if ok := <-reply; ok {
		t.Error("↑ Enter approved a prompt that had been behind a panel until now; want No")
	}
}

// A system.md override replaces the built-in base prompt; without one the base
// is used.
func TestSystemPromptOverride(t *testing.T) {
	ws := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = ws
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: ws, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}

	if p := a.systemPrompt(); !strings.Contains(p, "You are the engine inside") || a.promptSrc != "built-in" {
		t.Fatalf("default should be the built-in base; promptSrc=%q", a.promptSrc)
	}

	if err := os.MkdirAll(filepath.Join(ws, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".agent", "system.md"), []byte("MY CUSTOM ENGINE PROMPT"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := a.systemPrompt()
	if !strings.Contains(p, "MY CUSTOM ENGINE PROMPT") || strings.Contains(p, "You are the engine inside") {
		t.Errorf("override not applied:\n%s", p)
	}
	if !strings.HasSuffix(a.promptSrc, "system.md") {
		t.Errorf("promptSrc = %q, want the override path", a.promptSrc)
	}
}

// Reported live: a model repeatedly tried different ways to reach a path
// outside the workspace jail (an absolute file path, a run cwd="/", another
// absolute dir) before the stuck-detector gave up on it — because nothing in
// its own system prompt had ever told it a jail existed, each rejection
// looked like an isolated failure to route around rather than a categorical
// boundary. The prompt's own environment line must say so upfront.
func TestSystemPromptExplainsTheWorkspaceJail(t *testing.T) {
	ws := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = ws
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: ws, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}

	p := a.systemPrompt()
	if !strings.Contains(p, "HARD JAIL") {
		t.Errorf("system prompt doesn't mention the jail is a hard boundary:\n%s", p)
	}
	if !strings.Contains(p, ws) {
		t.Errorf("system prompt doesn't name the actual working directory:\n%s", p)
	}
}

// Requested: a local model has no live sense of the current date without
// being told — it can only infer from its own training cutoff, which is
// wrong for anything happening now. Both prompt flavors (interactive and
// sub-agent) need it.
func TestSystemPromptIncludesTodaysDate(t *testing.T) {
	ws := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = ws
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: ws, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}

	want := "Today is " + time.Now().Format("2006-01-02")
	if p := a.systemPrompt(); !strings.Contains(p, want) {
		t.Errorf("system prompt missing %q:\n%s", want, p)
	}
	if p := a.subAgentPrompt(ws, "", ""); !strings.Contains(p, want) {
		t.Errorf("sub-agent prompt missing %q:\n%s", want, p)
	}
}

// A /skills or /permissions toggle re-wires the stack (new client); the running
// token total must carry over, not reset to zero.
func TestTokenTotalSurvivesRewire(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	a.client.SeedUsage(120, 45) // pretend some calls happened
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	if p, c := a.client.Usage(); p != 120 || c != 45 {
		t.Errorf("token total reset on re-wire: %d/%d, want 120/45", p, c)
	}
}

// Cancelling a task must free a tool goroutine waiting on approval, whether it's
// blocked offering the request or waiting for the reply — otherwise esc leaves
// the run hung (the bug the watchdog can't see).
func TestBridgeAbortDeniesBlockedApproval(t *testing.T) {
	for _, readFirst := range []bool{false, true} {
		b := newBridge()
		done := make(chan bool, 1)
		go func() { done <- b.Approve(context.Background(), "write", "x") }()
		if readFirst {
			<-b.approvals // Approve is now blocked waiting for the reply
		}
		b.Abort()
		select {
		case ok := <-done:
			if ok {
				t.Errorf("readFirst=%v: aborted approval should be denied", readFirst)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("readFirst=%v: Approve never returned after Abort (hang)", readFirst)
		}
	}
}

// A background job's OWN context is cancelled by /jobs kill <id> — jobs.go's
// findJob+cancel calls only that job's context.CancelFunc, never b.Abort (which
// is bridge-wide and would wrongly deny every OTHER job's and the foreground's
// in-flight approvals too). So a job stuck waiting on its own approval must be
// freed by its own ctx being cancelled, without touching b.abort at all —
// otherwise /jobs kill on that job would hang forever instead of unblocking it.
func TestBridgeApproveUnblocksOnOwnContextCancel(t *testing.T) {
	for _, readFirst := range []bool{false, true} {
		b := newBridge()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan bool, 1)
		go func() { done <- b.Approve(ctx, "spawn agent", "job task") }()
		if readFirst {
			<-b.approvals // Approve is now blocked waiting for the reply
		}
		cancel() // simulates /jobs kill <id>: only this job's own ctx, not b.abort
		select {
		case ok := <-done:
			if ok {
				t.Errorf("readFirst=%v: ctx-cancelled approval should be denied", readFirst)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("readFirst=%v: Approve never returned after its own ctx was cancelled (hang)", readFirst)
		}
		// The bridge-wide abort must be untouched — a DIFFERENT job (or the
		// foreground) waiting on its own approval must not be denied by this one
		// job's kill.
		select {
		case <-b.abort:
			t.Errorf("readFirst=%v: killing one job's ctx must not close the shared bridge abort", readFirst)
		default:
		}
	}
}

// seqApprover simulates the app's single shared approver seeing two concurrent
// approval requests from two different background jobs: the first call blocks
// (as if a human hasn't answered yet) until ITS OWN ctx is cancelled; every
// later call resolves immediately. This isolates exactly the property spawnMu
// broke: one job's pending approval must not block another job's unrelated one.
type seqApprover struct {
	mu    sync.Mutex
	calls int
}

func (s *seqApprover) Approve(ctx context.Context, _, _ string) bool {
	s.mu.Lock()
	s.calls++
	first := s.calls == 1
	s.mu.Unlock()
	if first {
		<-ctx.Done() // job A: stuck on its own approval — never resolved by a human
		return false
	}
	return false // job B: resolves immediately, without waiting on job A at all
}

// Before the fix, runSpawnPlan/mcpClient/mcpCall held a.spawnMu across the
// ENTIRE blocking approval wait, so job A stuck waiting on its own "spawn agent"
// approval held the mutex until its wait resolved — blocking job B's completely
// unrelated spawn approval behind it. After the fix, the wait is no longer
// serialized behind a shared mutex, so job B's approval must resolve quickly and
// independently of job A's still-pending one.
func TestSpawnApprovalDoesNotBlockUnrelatedSpawn(t *testing.T) {
	sa := &seqApprover{}
	a := &app{cfg: config.Default(), approver: sa}

	planA := spawnPlan{profile: "a", llmCfg: config.LLM{Model: "m"}, subWorkspace: "/tmp/a", spawnDefault: "ask"}
	planB := spawnPlan{profile: "b", llmCfg: config.LLM{Model: "m"}, subWorkspace: "/tmp/b", spawnDefault: "ask"}

	aCtx, aCancel := context.WithCancel(context.Background())
	defer aCancel()

	aStarted := make(chan struct{})
	go func() {
		close(aStarted)
		a.runSpawnPlan(aCtx, planA, "job A task", nil) // stuck until aCtx cancels
	}()
	<-aStarted
	// Give job A a moment to actually reach the approval wait (best-effort —
	// the mutex-held-too-long bug doesn't depend on winning this race, since job
	// A never releases its lock on its own; but this keeps the test honest about
	// exercising real concurrency instead of a single goroutine racing to Lock() first).
	time.Sleep(20 * time.Millisecond)

	done := make(chan error, 1)
	go func() {
		_, err := a.runSpawnPlan(context.Background(), planB, "job B task", nil)
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil || err.Error() != "spawn denied by user" {
			t.Errorf("job B's spawn approval result = %v, want \"spawn denied by user\"", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("job B's spawn approval blocked behind job A's still-pending one (spawnMu still serializing the wait)")
	}
}

func TestActiveLLM(t *testing.T) {
	a := &app{cfg: config.Config{LLM: config.LLM{BaseURL: "http://localhost:1234/v1", Model: "local-m"}}}
	if a.activeLLM().BaseURL != "http://localhost:1234/v1" || !a.isLocal() {
		t.Error("default → local connection")
	}
	a.cfg.Provider = "openai"
	a.cfg.Providers = map[string]config.LLM{"openai": {APIKey: "k", Model: "gpt-4o"}}
	if got := a.activeLLM(); got.Model != "gpt-4o" || got.BaseURL != "https://api.openai.com/v1" || a.isLocal() {
		t.Errorf("active = %+v, want the openai provider", got)
	}
	a.cfg.Provider = "local"
	if a.activeLLM().BaseURL != "http://localhost:1234/v1" || !a.isLocal() {
		t.Error("/ai local → cfg.LLM")
	}
}

// A window probe dispatched for the active local model must not apply if the
// user switches to a different local model before it resolves — both report
// provider "local", so the epoch captured at dispatch is what catches the
// mismatch (see the windowMsg handler in tui.go).
func TestStaleWindowProbeDiscardedAfterModelSwitch(t *testing.T) {
	m := &tuiModel{app: &app{cfg: config.Config{LLM: config.LLM{Model: "model-a", ContextWindow: 4096}}}}
	m.app.windowDetected = false

	staleEpoch := m.app.modelEpoch.Load() // captured at dispatch time, for model-a

	// user switches to model-b before the probe resolves (mirrors setModel)
	m.app.cfg.LLM.Model = "model-b"
	m.app.windowDetected = false
	m.app.modelEpoch.Add(1)

	// model-a's stale probe response lands
	m.Update(windowMsg{provider: "local", tokens: 8192, epoch: staleEpoch})

	if m.app.cfg.LLM.ContextWindow != 4096 {
		t.Errorf("stale probe overwrote context window: got %d, want 4096 (model-a's value preserved)", m.app.cfg.LLM.ContextWindow)
	}
	if m.app.windowDetected {
		t.Error("stale probe must not set windowDetected — model-b still needs its own probe")
	}

	// a fresh (non-stale) probe for model-b still applies normally
	m.Update(windowMsg{provider: "local", tokens: 8192, epoch: m.app.modelEpoch.Load()})
	if m.app.cfg.LLM.ContextWindow != 8192 {
		t.Errorf("fresh probe for the active model should apply: got %d, want 8192", m.app.cfg.LLM.ContextWindow)
	}
	if !m.app.windowDetected {
		t.Error("fresh probe for the active model should set windowDetected")
	}
}

func TestAutoCompactNeeded(t *testing.T) {
	if !autoCompactNeeded(6200, 8192, 4, 0.75) {
		t.Error("76% of the window with history should trigger compaction")
	}
	if autoCompactNeeded(4000, 8192, 4, 0.75) {
		t.Error("49% is well under the threshold")
	}
	if autoCompactNeeded(7000, 8192, 2, 0.75) {
		t.Error("too little history to bother compacting")
	}
	if autoCompactNeeded(7000, 0, 4, 0.75) {
		t.Error("a zero window disables auto-compact")
	}
	// A custom (lower) threshold from config.CompactThreshold fires earlier.
	if !autoCompactNeeded(4200, 8192, 4, 0.5) {
		t.Error("51% of the window should trigger at a configured 0.5 threshold")
	}
}

// Live case: compact_threshold=0.85 on a 4.1k-token window model left only
// ~615 tokens of headroom — auto-compact never fired again once ctx plateaued
// at 2900 (71%, below the raw 85% trigger of ~3485), and dozens of
// near-duplicate turns piled up uncompacted. The minimum-headroom floor must
// trigger compaction earlier regardless of how high the configured ratio is,
// for a window this small.
func TestAutoCompactNeededEnforcesMinimumHeadroomOnTinyWindows(t *testing.T) {
	const window = 4100
	if !autoCompactNeeded(2900, window, 4, 0.85) {
		t.Errorf("the minimum-headroom floor should have triggered compaction by 2900/%d tokens even at a 0.85 ratio", window)
	}
	// A large window is unaffected — 15% headroom there already exceeds the floor.
	if got, want := autoCompactTriggerFor(128000, 0.85), int(float64(128000)*0.85); got != want {
		t.Errorf("a large window's trigger should be unaffected by the floor: got %d, want %d", got, want)
	}
}

// autoCompactTriggerFor exposes the resolved trigger point for a direct
// assertion, without duplicating autoCompactNeeded's floor logic in the test.
func autoCompactTriggerFor(window int, ratio float64) int {
	for ctx := 0; ctx <= window; ctx++ {
		if autoCompactNeeded(ctx, window, 4, ratio) {
			return ctx
		}
	}
	return -1
}

// startCompact must set m.cancel exactly like startTask does — every
// "is something running behind this" guard (the /config panel's closePanel/
// configActivate) keys off m.cancel != nil. Without it, /config then esc
// dropped straight to idle while Compact's goroutine kept mutating
// a.history in the background, racing whatever a NEW task did meanwhile.
func TestStartCompactSetsCancelForConfigGuards(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	m := &tuiModel{app: a, ctx: context.Background(), input: textarea.New()}

	cmd := m.startCompact(false, "")
	if m.cancel == nil {
		t.Fatal("startCompact should set m.cancel immediately, before the async compact even runs")
	}

	m.state = stConfig
	if _, _ = m.closePanel(); m.state != stRunning {
		t.Errorf("closePanel during a compact = state %v, want stRunning (compact still running)", m.state)
	}

	msg := cmd() // run the compact (a.ag has no history yet, so it's a fast no-op)
	m.Update(msg)
	if m.cancel != nil {
		t.Error("m.cancel should be cleared once the compact finishes")
	}
}

// skillsCmd's install path must set m.cancel and m.busyMsg exactly like
// startCompact does — every "is something running behind this" guard (the
// /config panel's closePanel/configActivate, esc's own busyMsg-can't-cancel
// check) keys off m.cancel != nil. Without it, esc during an install was a
// silent no-op (no cancel, no "can't be cancelled" message either), and
// /config could race a fresh wire() against the install goroutine's
// mutation of a.skills.
func TestSkillInstallSetsCancelAndBusyMsg(t *testing.T) {
	const md = "---\nname: my skill\ndescription: does a thing\n---\nFollow these steps."
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(md))
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	sk, _ := skill.Open(t.TempDir(), srv.Client())
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, skills: sk,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	m := &tuiModel{app: a, ctx: context.Background(), input: textarea.New()}

	_, cmd := m.skillsCmd("install " + srv.URL)
	if m.cancel == nil {
		t.Fatal("skill install should set m.cancel immediately, before the async install even runs")
	}
	if m.busyMsg == "" {
		t.Error("skill install should set m.busyMsg immediately, so esc knows it's cancellable")
	}

	m.state = stConfig
	if _, _ = m.closePanel(); m.state != stRunning {
		t.Errorf("closePanel during an install = state %v, want stRunning (install still running)", m.state)
	}

	msg := cmd() // run the install against the test server
	m.Update(msg)
	if m.cancel != nil {
		t.Error("m.cancel should be cleared once the install finishes")
	}
}

func TestCompactThreshold(t *testing.T) {
	if got := compactThreshold(0); got != autoCompactRatio {
		t.Errorf("unset override → %v, want the built-in default %v", got, autoCompactRatio)
	}
	if got := compactThreshold(0.9); got != 0.9 {
		t.Errorf("configured override → %v, want 0.9", got)
	}
}

// Memory "raw" opts out of auto-compact entirely, regardless of how full the
// context window is.
func TestShouldAutoCompactRawMemory(t *testing.T) {
	a := &app{cfg: config.Config{Memory: "raw"}}
	if a.shouldAutoCompact() {
		t.Error("memory=raw should never auto-compact")
	}
}

// shouldAutoCompact must decide off the real conversation's own prompt size
// (a.lastRealContext, snapshotted from Transcript.PromptTokens right after
// Agent.Run — see runOne/runTaskStreaming), not a.client.Context() fresh: a
// same-session reflection/judge pass reuses the shared client for its own
// (typically much shorter) Chat call, which would otherwise silently
// overwrite the client's last-request reading before auto-compact ever gets
// to see it.
func TestShouldAutoCompactUsesLastRealContext(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.LLM.ContextWindow = 8000
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	a.ag.SetHistory([]llm.Message{llm.User("g0"), {Role: "assistant", Content: "a0"}, llm.User("g1"), {Role: "assistant", Content: "a1"}})

	// a.client never made a real request, so its own Context() reads 0. If
	// shouldAutoCompact read that directly (the pre-fix behavior), it would
	// never trigger here regardless of how full the real conversation is.
	a.lastRealContext = 7000
	if !a.shouldAutoCompact() {
		t.Error("shouldAutoCompact() = false, want true — it must read a.lastRealContext (7000/8000), not the client's own untouched Context() (0)")
	}
}

// End-to-end reproduction of the bug: reflection reuses the main client for
// its own (much shorter) Chat call after the task finishes. Before the fix,
// shouldAutoCompact read a.client.Context() fresh and saw reflection's small
// prompt instead of the real conversation's — silently suppressing
// auto-compact. lastRealContext, snapshotted right after Run() succeeds and
// before reflectAndStore runs, must survive that clobber.
func TestLastRealContextSurvivesReflectionClobber(t *testing.T) {
	setHome(t, t.TempDir())

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		switch calls.Add(1) {
		case 1: // main task, step 1: call the calc tool (so reflection has tool use to learn from)
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"",`+
				`"tool_calls":[{"id":"c1","type":"function","function":{"name":"calc",`+
				`"arguments":"{\"action\":\"calculate\",\"params\":{\"expression\":\"1+1\"}}"}}]}}],`+
				`"usage":{"prompt_tokens":500,"completion_tokens":10}}`)
		case 2: // main task, step 2: the final answer — the REAL conversation's fullness
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"done"}}],`+
				`"usage":{"prompt_tokens":7000,"completion_tokens":5}}`)
		default: // the reflection pass's own, much shorter Chat call — must not clobber lastRealContext
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"{\"facts\":[]}"}}],`+
				`"usage":{"prompt_tokens":1000,"completion_tokens":5}}`)
		}
	}))
	defer srv.Close()

	if err := config.SaveGlobal("", config.LLM{BaseURL: srv.URL + "/v1", Type: "openai", Model: "fake", ContextWindow: 8000}); err != nil {
		t.Fatal(err)
	}

	a, cleanup, err := build(t.TempDir(), "", nil, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	if err := a.runOne(context.Background(), "do the thing"); err != nil {
		t.Fatal(err)
	}
	if a.lastRealContext != 7000 {
		t.Errorf("lastRealContext = %d, want 7000 (the main task's own prompt size — the reflection pass's own Chat call, which reuses the shared client, must not clobber it)", a.lastRealContext)
	}
}

// wire() must raise the Agent's trim cap for memory=raw — otherwise the FIFO
// wire() must tell the rebuilt Agent the active connection's real context
// window, so a single long task can watch its own growing tool-call trail
// against it (Agent.SetContextWindow / trimIfNearWindow) — otherwise a
// complex task's own back-and-forth could silently outgrow the window with
// nothing watching until the NEXT task's auto-compact gets a chance to fire.
func TestWirePropagatesContextWindowToAgent(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.LLM.ContextWindow = 65536
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	if got := a.ag.ContextWindow(); got != 65536 {
		t.Errorf("Agent.ContextWindow() = %d, want 65536", got)
	}
}

// detectContextWindow must not just update a.cfg — wire() (the only place
// that propagates ContextWindow into the live Agent's step budget/history
// cap/mid-task trim threshold and the client's per-turn generation cap)
// already ran BEFORE detection at startup, so those derived values stay
// frozen at the pre-detection value until detection re-wires too.
func TestDetectContextWindowReWiresLiveAgentOnChange(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"data":[{"id":"fake-model","state":"loaded","loaded_context_length":32768,"max_context_length":131072}]}`)
	}))
	defer srv.Close()

	if err := config.SaveGlobal("", config.LLM{
		BaseURL: srv.URL + "/v1", Type: "lmstudio", Model: "fake-model", ContextWindow: 8192,
	}); err != nil {
		t.Fatal(err)
	}

	a, cleanup, err := build(t.TempDir(), "", nil, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	if a.cfg.LLM.ContextWindow != 32768 {
		t.Fatalf("sanity: detected context window = %d, want 32768", a.cfg.LLM.ContextWindow)
	}
	if got := a.ag.ContextWindow(); got != 32768 {
		t.Errorf("live Agent.ContextWindow() = %d, want 32768 — detection changing a.cfg must re-wire the live agent, not leave it frozen at wire()'s earlier value", got)
	}
}

// The TUI's windowMsg handler (the off-UI-thread re-detect path) must re-wire
// on the same terms as detectContextWindow — but only while idle: wire()
// reassigns a.ag/a.client, and doing that while a task goroutine is using
// them would race it (see wire()'s doc comment).
func TestWindowMsgReWiresLiveAgentOnChangeWhileIdle(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.LLM.ContextWindow = 8192
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	if got := a.ag.ContextWindow(); got != 8192 {
		t.Fatalf("sanity: ContextWindow() = %d, want 8192", got)
	}

	m := &tuiModel{app: a, state: stIdle}
	ep := a.modelEpoch.Load()
	m.Update(windowMsg{provider: "local", tokens: 65536, epoch: ep})

	if a.cfg.LLM.ContextWindow != 65536 {
		t.Fatalf("cfg not updated: got %d, want 65536", a.cfg.LLM.ContextWindow)
	}
	if got := a.ag.ContextWindow(); got != 65536 {
		t.Errorf("live Agent.ContextWindow() = %d, want 65536 — a changed detection must re-wire the live agent while idle, not just update cfg", got)
	}
}

// While a task is running, the windowMsg handler must still record the
// detected value in cfg (best-effort — the next wire() picks it up) but must
// NOT re-wire: that would reassign a.ag/a.client out from under the running
// task, racing it.
func TestWindowMsgDoesNotReWireWhileTaskRunning(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.LLM.ContextWindow = 8192
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}

	m := &tuiModel{app: a, state: stRunning} // a task (or other busy work) is in flight
	ep := a.modelEpoch.Load()
	m.Update(windowMsg{provider: "local", tokens: 65536, epoch: ep})

	if a.cfg.LLM.ContextWindow != 65536 {
		t.Errorf("cfg should still record the detected value while busy: got %d, want 65536", a.cfg.LLM.ContextWindow)
	}
	if got := a.ag.ContextWindow(); got != 8192 {
		t.Errorf("live Agent.ContextWindow() = %d, want unchanged 8192 — re-wiring while busy would race the agent/client a running task is using", got)
	}
}

// cut (which breaks a local server's KV-cache prefix reuse just like a
// summary compact does) fires on every turn past the default cap instead of
// being the rare backstop raw mode is supposed to give you.
func TestWireRaisesMaxHistoryForRawMemory(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	if got := a.ag.MaxHistory(); got != 16 {
		t.Errorf("default memory: MaxHistory() = %d, want the built-in default 16", got)
	}

	a.cfg.Memory = "raw"
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	if got := a.ag.MaxHistory(); got != rawMemoryMaxHistory {
		t.Errorf("memory=raw: MaxHistory() = %d, want %d", got, rawMemoryMaxHistory)
	}
	a.cfg.Memory = ""

	// A bigger context window auto-scales the default-mode cap up, not just
	// raw mode's flat backstop.
	a.cfg.LLM.ContextWindow = 65536
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	if got, want := a.ag.MaxHistory(), autoMaxHistory(65536); got != want {
		t.Errorf("bigger window: MaxHistory() = %d, want the auto-scaled %d", got, want)
	}
	if a.ag.MaxHistory() <= 16 {
		t.Error("a much bigger context window should afford more cross-task memory than the small-window default")
	}

	// An explicit Config.MaxHistory override wins over auto-scale entirely.
	a.cfg.MaxHistory = 42
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	if got := a.ag.MaxHistory(); got != 42 {
		t.Errorf("explicit MaxHistory override = %d, want 42", got)
	}
}

// The raw-mode floor exists to backstop the auto-scale path, not to override
// a user's own explicit choice — memory=raw must not raise a smaller explicit
// Config.MaxHistory up to rawMemoryMaxHistory.
func TestWireRawMemoryDoesNotOverrideExplicitMaxHistory(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.Memory = "raw"
	cfg.MaxHistory = 32
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	if got := a.ag.MaxHistory(); got != 32 {
		t.Errorf("memory=raw with explicit MaxHistory=32: MaxHistory() = %d, want the explicit 32", got)
	}
}

// autoStepBudget must reproduce the historical flat default (80) at the
// historical default context window (8192) — a typical/default setup must see
// NO behavior change — while scaling proportionally for a bigger or smaller
// real window, within its floor/ceiling.
func TestAutoStepBudget(t *testing.T) {
	cases := []struct {
		ctxWindow int
		want      int
	}{
		{0, refStepBudget},                      // unknown window → today's historical default
		{refContextWindow, refStepBudget},       // 8192 → 80, unchanged from before this feature
		{refContextWindow * 2, 160},             // 16384 → 2x the reference budget (still under the ceiling)
		{2048, minStepBudget},                   // a small window floors, doesn't starve to near-zero
		{refContextWindow * 100, maxStepBudget}, // a huge window ceilings — hundreds of rounds is stuck, not working
	}
	for _, c := range cases {
		if got := autoStepBudget(c.ctxWindow); got != c.want {
			t.Errorf("autoStepBudget(%d) = %d, want %d", c.ctxWindow, got, c.want)
		}
	}
}

func TestAutoMaxHistory(t *testing.T) {
	cases := []struct {
		ctxWindow int
		want      int
	}{
		{0, refMaxHistory},
		{refContextWindow, refMaxHistory},              // 8192 → 16, unchanged from before this feature
		{refContextWindow * 8, 128},                    // 65536 → 8x the reference cap
		{1000, minMaxHistory},                          // a tiny window still floors at 16
		{refContextWindow * 1000, rawMemoryMaxHistory}, // a huge window ceilings at the same cap raw mode uses
	}
	for _, c := range cases {
		if got := autoMaxHistory(c.ctxWindow); got != c.want {
			t.Errorf("autoMaxHistory(%d) = %d, want %d", c.ctxWindow, got, c.want)
		}
	}
}

// An explicit per-connection MaxSteps always wins over auto-scaling from its
// context window — this is the override an operator reaches for when the
// auto-scaled default genuinely doesn't fit their model.
func TestStepBudgetPrefersExplicitOverride(t *testing.T) {
	l := config.LLM{ContextWindow: 65536, MaxSteps: 25}
	if got := stepBudget(l); got != 25 {
		t.Errorf("stepBudget with explicit MaxSteps = %d, want 25 (override, not auto-scaled 640)", got)
	}
	l.MaxSteps = 0
	if got, want := stepBudget(l), autoStepBudget(65536); got != want {
		t.Errorf("stepBudget with MaxSteps unset = %d, want the auto-scaled %d", got, want)
	}
}

// goalSteps must prefer an explicit top-level GoalMaxSteps override over the
// active connection's own stepBudget (explicit MaxSteps, or auto-scale).
func TestGoalStepsPrefersExplicitOverrides(t *testing.T) {
	cfg := config.Default()
	cfg.LLM.ContextWindow = 65536
	a := &app{cfg: cfg}

	if got, want := a.goalSteps(), autoStepBudget(65536); got != want {
		t.Errorf("no override anywhere: goalSteps() = %d, want the auto-scaled %d", got, want)
	}

	a.cfg.LLM.MaxSteps = 30
	if got := a.goalSteps(); got != 30 {
		t.Errorf("connection-level MaxSteps override: goalSteps() = %d, want 30", got)
	}

	a.cfg.GoalMaxSteps = 99
	if got := a.goalSteps(); got != 99 {
		t.Errorf("top-level GoalMaxSteps must win over the connection-level override: goalSteps() = %d, want 99", got)
	}
}

// A sub-agent used to be built via a bare stepBudget(plan.llmCfg) at the
// spawn call site, which never consulted the top-level GoalMaxSteps override
// at all — only the main interactive agent (goalSteps) did. So a global
// GoalMaxSteps=99 silently got ignored for every sub-agent, which instead got
// the auto-scaled budget (80 at the default 8192 context window). Sub-agent
// construction must apply the same GoalMaxSteps-first precedence as the main
// agent.
func TestResolveSpawnAppliesGoalMaxSteps(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.Agents = map[string]config.AgentProfile{"loc": {}} // local provider — uses cfg.LLM directly
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}

	plan, _, _, err := a.resolveSpawn("loc", "")
	if err != nil {
		t.Fatalf("resolveSpawn = %v, want success", err)
	}
	if got, want := resolveStepBudget(plan.goalMaxSteps, plan.llmCfg), autoStepBudget(8192); got != want {
		t.Errorf("no override anywhere: sub-agent budget = %d, want the auto-scaled %d", got, want)
	}

	a.cfg.GoalMaxSteps = 99
	plan, _, _, err = a.resolveSpawn("loc", "")
	if err != nil {
		t.Fatalf("resolveSpawn = %v, want success", err)
	}
	if plan.goalMaxSteps != 99 {
		t.Errorf("plan.goalMaxSteps = %d, want the top-level override 99", plan.goalMaxSteps)
	}
	if got := resolveStepBudget(plan.goalMaxSteps, plan.llmCfg); got != 99 {
		t.Errorf("top-level GoalMaxSteps must win for a sub-agent too: budget = %d, want 99 (not the auto-scaled 80)", got)
	}
}

// /clear is the user's explicit "start fresh" signal. Before this fix it only
// reset a.history — a workspace-scoped learned fact (e.g. a stale build
// command from an abandoned subdirectory) survived untouched and kept
// leaking into the system prompt of every task after /clear.
func TestClearCommandDropsStaleProjectFacts(t *testing.T) {
	ws := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = ws
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: ws, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	a.facts = []string{"build via: cd rl_hero_go && go build -o bin/rl_hero_go . && ./bin/rl_hero_go"}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(a.ag.System(), "rl_hero_go") {
		t.Fatal("test setup broken: system prompt doesn't contain the stale fact before /clear")
	}

	m := &tuiModel{input: textarea.New(), app: a}
	m.runCommand("/clear")

	if len(a.facts) != 0 {
		t.Errorf("/clear left %d facts behind, want none", len(a.facts))
	}
	if strings.Contains(a.ag.System(), "rl_hero_go") {
		t.Error("/clear did not refresh the system prompt — stale fact still present")
	}
	if _, err := os.Stat(a.factsPath()); !os.IsNotExist(err) {
		t.Errorf("/clear did not remove the on-disk facts file: err=%v", err)
	}
}

// Requested: a -clear CLI flag equivalent to /clear at launch. clearSession
// is the shared app-level logic both now call — this exercises it directly,
// covering the conversation-history wipe /clear's own TUI-only test above
// doesn't check (that one only asserts on facts).
func TestClearSessionWipesHistoryAndPersistsEmpty(t *testing.T) {
	ws := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = ws
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: ws, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	a.ag.SetHistory([]llm.Message{llm.User("g0"), {Role: "assistant", Content: "a0"}})
	a.facts = []string{"some learned fact"}

	a.clearSession()

	if a.ag.SessionLen() != 0 {
		t.Errorf("SessionLen() = %d after clearSession, want 0", a.ag.SessionLen())
	}
	if len(a.facts) != 0 {
		t.Errorf("facts = %v after clearSession, want none", a.facts)
	}
	// Persisted immediately, not just wiped in memory — a restart right after
	// -clear must not resurrect the old thread.
	reloaded := &app{cfg: cfg, workspace: ws, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	if err := reloaded.wire(); err != nil {
		t.Fatal(err)
	}
	reloaded.loadSession()
	if reloaded.ag.SessionLen() != 0 {
		t.Errorf("reloaded SessionLen() = %d, want 0 (clearSession must persist the empty session)", reloaded.ag.SessionLen())
	}
}

// Requested: a -show-thinking CLI flag to start with the live reasoning view
// already on, instead of needing ctrl+t once a task is running.
func TestStartupShowThinkingSeedsTheFlag(t *testing.T) {
	ws := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = ws
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: ws, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	a.startupShowThinking = true
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}

	m, err := a.newTUIModel(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !m.showThinking {
		t.Error("showThinking = false, want true (seeded from -show-thinking)")
	}
}

// The pipe-through-script smoke test can't reliably confirm quit semantics, so
// verify the exit path directly: /exit must yield tea.Quit.
func TestExitCommandQuits(t *testing.T) {
	m := &tuiModel{input: textarea.New()}
	_, cmd := m.runCommand("/exit")
	if cmd == nil {
		t.Fatal("/exit returned a nil command")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Errorf("/exit did not produce tea.Quit")
	}
}

// TestSteerDrainsOnce covers /steer: a note is buffered (safe from the UI
// goroutine), the agent's steer hook hands it over exactly once, and the buffer
// clears so it can't repeat.
func TestSteerDrainsOnce(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}

	if a.addBtw("   ") {
		t.Error("blank /btw note must be ignored")
	}
	a.addBtw("look in internal/tool, not cmd")
	a.addBtw("keep the diff small")
	if n := a.btwPending(); n != 2 {
		t.Fatalf("btwPending = %d, want 2", n)
	}

	notes := a.drainSteers() // this is the agent's steer hook
	if len(notes) != 2 || notes[0] != "look in internal/tool, not cmd" {
		t.Fatalf("drainSteers = %q, want both notes as typed, in order", notes)
	}
	if got := a.drainSteers(); got != nil { // drained once — never repeats
		t.Errorf("second drain must be empty, got %v", got)
	}
	if a.btwPending() != 0 {
		t.Error("buffer not cleared after drain")
	}
	if got := a.beforeTurn(a.ag)(); len(got) != 0 {
		t.Errorf("beforeTurn delivered %v — steers have their own hook now", got)
	}
}

func steerTUI(t *testing.T) *tuiModel {
	t.Helper()
	setHome(t, t.TempDir())
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	m := &tuiModel{state: stRunning, accent: lipgloss.Color("13"), input: textarea.New(), width: 100,
		bridge: newBridge(), ctx: context.Background(), app: &app{cfg: cfg, workspace: cfg.Workspace}}
	m.app.windowDetected = true // detectWindowCmd → nil (no probe)
	m.app.client = llm.NewOpenAIClient(config.LLM{})
	m.app.ag = agent.New(m.app.client, tool.NewRegistry(tool.NewCalc()), nil, nil, "", 5)
	return m
}

// A steer still waiting when its task ended stayed queued, and opened the next
// task — one it was never written for. It comes back to the input instead.
func TestASteerTheTaskNeverGotComesBackToTheInput(t *testing.T) {
	m := steerTUI(t)
	m.addSteer("use tabs")
	m.Update(taskDoneMsg{})
	if got := m.input.Value(); got != "use tabs" {
		t.Errorf("input = %q, want the undelivered steer back", got)
	}
	if m.app.btwPending() != 0 || len(m.steer) != 0 {
		t.Errorf("pending=%d pinned=%v — the next task would still get it", m.app.btwPending(), m.steer)
	}
	if !strings.Contains(strings.Join(m.history, "\n"), "before your steer reached it") {
		t.Error("the log doesn't say why the note is back")
	}
}

// The pinned note said only that it would land; nothing said that it did. A
// delivery is logged with its step, and its pinned copy goes — one copy per
// delivery, so a note typed twice stays until both have landed.
func TestADeliveredSteerIsLoggedAndUnpinned(t *testing.T) {
	m := steerTUI(t)
	m.addSteer("use tabs")
	m.addSteer("use tabs")
	m.Update(eventMsg{kind: "steer", fields: map[string]any{"notes": []string{"use tabs"}, "step": 3}})
	if len(m.steer) != 1 {
		t.Errorf("pinned = %q, want the one copy not yet delivered", m.steer)
	}
	if !strings.Contains(strings.Join(m.history, "\n"), "steer delivered (step 3): use tabs") {
		t.Errorf("no delivery line in the log:\n%s", strings.Join(m.history, "\n"))
	}
}

// While a goal stands, a delivered steer amends it — on disk, so a /goal go
// after a restart still pursues the goal as corrected. A new goal starts clean.
func TestASteerAmendsTheStandingGoal(t *testing.T) {
	m := steerTUI(t)
	a := m.app
	a.setGoal("add login")
	a.addBtw("no OAuth")
	a.drainSteers()
	if g := a.goalSnapshot(); !slices.Equal(g.Corrections, []string{"no OAuth"}) || !strings.Contains(g.target(), "no OAuth") {
		t.Errorf("goal = %+v, target %q — the correction is lost", g, g.target())
	}
	if data, _ := os.ReadFile(a.goalPath()); !strings.Contains(string(data), "no OAuth") {
		t.Error("the correction is not persisted")
	}
	a.setGoal("write docs")
	if g := a.goalSnapshot(); len(g.Corrections) != 0 {
		t.Errorf("a new goal kept the old one's corrections: %q", g.Corrections)
	}
}

// TestCompleteDirSegments covers /cd Tab-completion: it lists sub-dirs of the
// already-typed parent one segment at a time, preserves that parent in each
// candidate (so completion can descend), appends "/", and hides dot-dirs unless
// the user is explicitly typing one.
func TestCompleteDirSegments(t *testing.T) {
	has := func(ss []string, s string) bool {
		for _, x := range ss {
			if x == s {
				return true
			}
		}
		return false
	}
	ws := t.TempDir()
	for _, d := range []string{"internal/agent", "internal/config", "cmd/agent", ".git/hooks"} {
		if err := os.MkdirAll(filepath.Join(ws, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Default()
	cfg.Workspace = ws
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: ws, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}

	_, m := a.completeDir("") // top level: real dirs, dot-dir hidden
	if !has(m, "cmd/") || !has(m, "internal/") {
		t.Fatalf("top-level = %v, want cmd/ and internal/", m)
	}
	if has(m, ".git/") {
		t.Errorf("dot-dir must be hidden by default: %v", m)
	}

	if _, m = a.completeDir("inter"); len(m) != 1 || m[0] != "internal/" {
		t.Fatalf("partial segment = %v, want [internal/]", m)
	}

	_, m = a.completeDir("internal/") // descend: parent preserved in each candidate
	if !has(m, "internal/agent/") || !has(m, "internal/config/") {
		t.Fatalf("descend = %v, want internal/agent/ + internal/config/", m)
	}

	if _, m = a.completeDir("internal/ag"); len(m) != 1 || m[0] != "internal/agent/" {
		t.Fatalf("deeper partial = %v, want [internal/agent/]", m)
	}

	if _, m = a.completeDir("../../etc"); len(m) != 0 { // jail: no escaping the workspace
		t.Errorf("path outside the jail must yield nothing, got %v", m)
	}
}

// --- stdinOwner: single-owner stdin reads for the plain REPL -----------------
//
// Before stdinOwner existed, the REPL's command loop and stdinApprover's y/n
// prompt each called ReadString directly on the SAME shared *bufio.Reader. A
// background job's approval can fire from its own goroutine at any time,
// including while the loop is itself blocked reading the next command — two
// goroutines calling ReadString concurrently on one *bufio.Reader is a data
// race on its internal buffer (undefined behavior: -race flags it, and in
// practice a line typed for one can be silently handed to the other). These
// tests exercise the fix: every read now goes through one owner goroutine.

// TestStdinOwnerApprovalPriorityOverPendingCommand reproduces the exact
// interleaving from the bug report deterministically (no sleeps): a command
// read is already queued — mimicking the REPL loop blocked waiting for the
// next typed line — when an approval read is ALSO queued — mimicking a
// background job asking for a y/n answer at that same moment. The line that
// arrives afterward must go to the approval, never to the stale command read,
// confirming input is routed to the correct consumer rather than left to
// whichever happened to call ReadString first.
func TestStdinOwnerApprovalPriorityOverPendingCommand(t *testing.T) {
	pr, pw := io.Pipe()
	t.Cleanup(func() { pr.Close(); pw.Close() })
	o := newStdinOwner(bufio.NewReader(pr))
	o.start() // this test pokes cmdReq/approveReq directly instead of going through
	// readCmdLine/readApproveLine (which would otherwise trigger this lazily) —
	// see stdinOwner's doc comment for why the reader goroutine starts lazily.

	// Queue the command request FIRST, chronologically, then the approval
	// request — proving priority is decided by ROLE at delivery time, not by
	// arrival order. Both channels are buffered (cap 1), so these sends
	// complete immediately without needing a goroutine of their own.
	cmdReply := make(chan lineResult, 1)
	o.cmdReq <- lineReq{reply: cmdReply}
	approveReply := make(chan lineResult, 1)
	o.approveReq <- lineReq{reply: approveReply}

	// Only now does any data become available to read — in a goroutine since
	// io.Pipe's Write blocks until the owner's ReadString consumes it.
	go func() { pw.Write([]byte("y\n")) }()

	select {
	case res := <-approveReply:
		if res.err != nil || res.line != "y\n" {
			t.Fatalf("approval got (%q, %v), want (\"y\\n\", nil)", res.line, res.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("approval never received a line — priority routing broken")
	}

	// The stale command request must NOT have been satisfied by this line.
	select {
	case res := <-cmdReply:
		t.Fatalf("command request must not win over a pending approval, got %q", res.line)
	default:
	}
}

// TestStdinOwnerConcurrentReadsNoCorruption hammers a single owner from many
// goroutines at once — half acting like the REPL loop (readCmdLine), half like
// concurrent background-job approvals (readApproveLine) — and checks that
// every line fed in is delivered exactly once, intact, to exactly one caller.
// Run with -race, this is the test that would have caught the original bug:
// unsynchronized concurrent ReadString calls on the same *bufio.Reader.
func TestStdinOwnerConcurrentReadsNoCorruption(t *testing.T) {
	const n = 200
	lines := make([]string, n)
	for i := range lines {
		lines[i] = fmt.Sprintf("line-%04d\n", i)
	}
	o := newStdinOwner(bufio.NewReader(strings.NewReader(strings.Join(lines, ""))))

	var wg sync.WaitGroup
	var mu sync.Mutex
	seen := make(map[string]int, n)
	readErrs := 0

	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var line string
			var err error
			if i%2 == 0 {
				line, err = o.readCmdLine()
			} else {
				line, err = o.readApproveLine()
			}
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				readErrs++
				return
			}
			seen[line]++
		}(i)
	}
	wg.Wait()

	if readErrs != 0 {
		t.Fatalf("unexpected read errors: %d", readErrs)
	}
	if len(seen) != n {
		t.Fatalf("got %d distinct lines delivered, want %d (duplicate or corrupted delivery)", len(seen), n)
	}
	for _, want := range lines {
		if seen[want] != 1 {
			t.Errorf("line %q delivered %d time(s), want exactly 1", want, seen[want])
		}
	}
}

// TestStdinOwnerDoesNotReadUntilFirstRequest guards the actual production bug:
// newStdinOwner used to start its reader goroutine immediately, so it sat in
// ReadString on the process's real os.Stdin for the entire run — including in
// TUI mode, where a.approver is replaced by the TUI's own channel-based
// approver before readCmdLine/readApproveLine could ever be called, so that
// goroutine was pure dead weight racing bubbletea's own raw-mode reader for
// the same bytes and silently stealing keystrokes the TUI never saw. The
// reader must stay untouched until something actually asks for a line.
func TestStdinOwnerDoesNotReadUntilFirstRequest(t *testing.T) {
	pr, pw := io.Pipe()
	t.Cleanup(func() { pr.Close(); pw.Close() })
	o := newStdinOwner(bufio.NewReader(pr))

	// io.Pipe's Write blocks until something Reads. If newStdinOwner had
	// already started reading, this would complete almost immediately.
	wrote := make(chan struct{})
	go func() { pw.Write([]byte("line\n")); close(wrote) }()

	select {
	case <-wrote:
		t.Fatal("stdinOwner read from its reader before any request was made")
	case <-time.After(100 * time.Millisecond):
		// Nothing consumed it — correct, no request has been made yet.
	}

	line, err := o.readCmdLine()
	if err != nil || line != "line\n" {
		t.Fatalf("readCmdLine() = (%q, %v), want (\"line\\n\", nil)", line, err)
	}
	select {
	case <-wrote:
	case <-time.After(2 * time.Second):
		t.Fatal("write never completed even after a request was made")
	}
}

// TestStdinApproverApproveRespectsContextCancellation guards against the
// plain-mode approval prompt swallowing Ctrl-C: stdinApprover.Approve used to
// ignore its ctx entirely and block forever on a synchronous stdin read, so
// cancelling ctx (as the SIGINT handler does) had no effect and the process
// just sat at the "allow? [y/N]" prompt. Approve must now deny and return
// promptly once ctx is cancelled, even though the underlying stdin read (fed
// by a pipe that's never written to here) never completes.
func TestStdinApproverApproveRespectsContextCancellation(t *testing.T) {
	pr, pw := io.Pipe()
	t.Cleanup(func() { pr.Close(); pw.Close() })
	s := &stdinApprover{stdin: newStdinOwner(bufio.NewReader(pr))}

	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan bool, 1)
	go func() { done <- s.Approve(ctx, "run", "some command") }()

	time.Sleep(50 * time.Millisecond) // let Approve start and block on the read
	cancel()

	select {
	case ok := <-done:
		if ok {
			t.Fatal("Approve() = true after ctx cancellation, want false (deny)")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Approve() did not return after ctx cancellation — cancellation ignored")
	}
}

// push() used to rebuild the ENTIRE wrapped log on every single call
// (renderContent re-wrapped all of m.history from scratch) — so pushing one
// more line into an already-large scrollback cost roughly as much as the
// scrollback's whole size, making every push progressively slower over a
// long-running session (O(n) per push, O(n²) over the session). It should
// instead only do work proportional to the newly pushed lines.
// push() still hands its content to viewport.SetContent on every call, and
// that (vendored, unexported internals) library call is itself O(total log
// length) — splitting and measuring every line — so push() can't be made
// fully O(added lines) without forking it. What push() CAN avoid, and what
// this test guards, is the extra, redundant full lipgloss re-wrap of the
// WHOLE history (rewrapLog) that the old implementation did on top of that
// unavoidable SetContent cost, on every single push.
func TestPushDoesNotRewrapEntireLogEveryTime(t *testing.T) {
	newLoaded := func() *tuiModel {
		m := &tuiModel{ready: true, width: 80, height: 40, vp: viewport.New(80, 34)}
		m.history = make([]string, 20000)
		for i := range m.history {
			m.history[i] = fmt.Sprintf("pre-existing line %d padding it out to a realistic length", i)
		}
		m.rewrapLog()
		return m
	}

	// "Old style": rebuild the entire wrapped log from scratch on every push,
	// exactly like push() did before it cached wrappedLog incrementally.
	oldStyle := newLoaded()
	start := time.Now()
	for i := 0; i < 50; i++ {
		oldStyle.history = append(oldStyle.history, fmt.Sprintf("line %d: some log text of ordinary length", i))
		oldStyle.rewrapLog()
		oldStyle.vp.SetContent(oldStyle.renderContent())
	}
	oldElapsed := time.Since(start)

	newStyle := newLoaded()
	start = time.Now()
	for i := 0; i < 50; i++ {
		newStyle.push(fmt.Sprintf("line %d: some log text of ordinary length", i))
	}
	newElapsed := time.Since(start)

	// Both pay the vendored viewport's own SetContent cost, but the old style
	// ALSO re-wraps all 20,000 existing lines with lipgloss on top of that,
	// every single push. The incremental style should meaningfully beat it —
	// a regression back to full-rewrap-per-push would erase that margin.
	if newElapsed*3 > oldElapsed*2 { // new must be at least ~33% faster than old
		t.Errorf("incremental push() (%v) isn't meaningfully faster than full-rewrap-per-push (%v) — "+
			"push() may be re-wrapping the whole log again instead of appending incrementally",
			newElapsed, oldElapsed)
	}
}

// syncViewport used to call vp.SetContent on every invocation, even though it
// only runs in response to a HEIGHT change (the pinned queue or the input box
// grew/shrank) — content (m.history) is untouched. vp.SetContent is the
// vendored bubbles/viewport's own cost, O(total log length): it re-splits and
// re-measures every line. syncViewport is called from every View() via
// syncInputHeight whenever the input's wrapped row count changes — which
// happens repeatedly while a user types or backspaces near a wrap boundary —
// so paying that full rescan there made typing itself cost O(scrollback
// size). This test drives real Update()/View() keystrokes (crossing the
// input's wrap boundary back and forth, to force syncInputHeight's row-count
// branch repeatedly) against a large pre-existing log, and checks it costs
// about the same as typing into an empty one.
//
// "Costs" is bytes allocated, not wall time: timed, the test failed on a
// loaded CI runner with the fix in place (a 200ms spread between two runs).
// A rescan re-splits the whole log on every height change — ~120MB more over
// this text against 100,000 lines — while the fixed path adds 2MB (10MB under
// -race), and those counts don't depend on how busy the machine is.
func TestSyncViewportDoesNotRescanLogOnInputHeightChange(t *testing.T) {
	newModel := func(historyLines int) *tuiModel {
		cfg := config.Default()
		cfg.Workspace = t.TempDir()
		kb, _ := knowledge.Open("")
		a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
		if err := a.wire(); err != nil {
			t.Fatal(err)
		}
		m := &tuiModel{app: a, state: stIdle, input: textarea.New(), spin: spinner.New()}
		m.input.Focus()
		model, _ := m.Update(tea.WindowSizeMsg{Width: 20, Height: 40})
		m = model.(*tuiModel)
		m.history = make([]string, historyLines)
		for i := range m.history {
			m.history[i] = fmt.Sprintf("pre-existing line %d padding it out to a realistic length", i)
		}
		m.rewrapLog()
		m.vp.SetContent(m.renderContent())
		return m
	}

	// Text long enough, at this narrow width, to cross the input's wrap
	// boundary many times as it's typed in, then backspaced back out.
	text := strings.Repeat("some words to type ", 10)

	typeAndErase := func(m *tuiModel) uint64 {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for _, r := range text {
			model, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
			m = model.(*tuiModel)
			_ = m.View()
		}
		for range text {
			model, _ := m.Update(tea.KeyMsg{Type: tea.KeyBackspace})
			m = model.(*tuiModel)
			_ = m.View()
		}
		runtime.ReadMemStats(&after)
		return after.TotalAlloc - before.TotalAlloc
	}

	baseline := typeAndErase(newModel(0))
	loadedBytes := typeAndErase(newModel(100000))

	// What the typing itself allocates (textarea/lipgloss internals) is the
	// same against either log, so compare the DIFFERENCE: 2MB fixed (10MB under
	// -race), ~120MB with the rescan back in. 32MB is at least 3x from either.
	t.Logf("allocated: %dKB against an empty log, %dKB against 100,000 lines", baseline>>10, loadedBytes>>10)
	if loadedBytes > baseline && loadedBytes-baseline > 32<<20 {
		t.Errorf("typing+erasing %d chars against a 100,000-line log allocated %dMB more than against an empty one (%dMB vs %dMB) — "+
			"syncViewport looks like it's rescanning the whole log on every input-height change",
			len(text), (loadedBytes-baseline)>>20, loadedBytes>>20, baseline>>20)
	}
}

// renderContent's cached, incrementally-built output must match a full,
// from-scratch re-wrap of the same history — the incremental-append fast
// path (push) and the full-rebuild path (rewrapLog, used on resize) must
// agree, or the log would silently drift from what a fresh re-wrap produces.
func TestRenderContentIncrementalMatchesFullRewrap(t *testing.T) {
	m := &tuiModel{ready: true, width: 20, vp: viewport.New(20, 10)}
	lines := []string{
		"short",
		"this line is deliberately much longer than the twenty column width so it must be soft-wrapped",
		"",
		"another short one",
		strings.Repeat("x", 45),
	}
	for _, ln := range lines {
		m.push(ln)
	}
	incremental := m.renderContent()

	m.rewrapLog()
	fromScratch := m.renderContent()

	if incremental != fromScratch {
		t.Errorf("incremental push()-built log differs from a full rewrapLog() rebuild:\nincremental:\n%q\nfrom scratch:\n%q",
			incremental, fromScratch)
	}
}

// Some terminals (confirmed: iTerm2) silently drop mouse-tracking mode when a
// tab loses and regains focus, so a two-finger scroll after switching back
// falls through to the terminal's own pre-alt-screen scrollback instead of
// reaching the program as a wheel event. Regaining focus must reassert mouse
// mode so scrolling keeps working.
func TestFocusMsgReenablesMouseMode(t *testing.T) {
	m := &tuiModel{ready: true, width: 80, height: 40, vp: viewport.New(80, 34)}
	_, cmd := m.Update(tea.FocusMsg{})
	if cmd == nil {
		t.Fatal("Update(tea.FocusMsg{}) returned a nil Cmd — mouse mode won't be reasserted on focus regain")
	}
	got := reflect.TypeOf(cmd())
	want := reflect.TypeOf(tea.EnableMouseCellMotion())
	if got != want {
		t.Errorf("Update(tea.FocusMsg{})'s Cmd produced %v, want %v (tea.EnableMouseCellMotion's message type)", got, want)
	}
}

// thinkingView must not leak a stale Live() buffer from a PRIOR task into
// non-task busy work (e.g. /update, /compact) that reuses stRunning with
// busyMsg set — they never stream into that buffer themselves, so without
// this guard the ctrl+t panel would show the last real task's leftover
// reasoning text as if it were relevant to whatever is busy right now.
func TestThinkingViewHiddenDuringNonTaskBusyWork(t *testing.T) {
	url := tuiFakeServer(t, tuiContent("some leftover reasoning"))
	app := tuiTestApp(t, url)
	if err := app.wire(); err != nil {
		t.Fatal(err)
	}
	// Populate Live() the way a real task would.
	_, _ = app.client.Chat(context.Background(), []llm.Message{llm.User("hi")}, nil)

	m := &tuiModel{app: app, showThinking: true, state: stRunning, busyMsg: "updating", width: 80}
	if got := m.thinkingView(); got != nil {
		t.Errorf("thinkingView() during non-task busy work = %v, want nil (must not show a prior task's leftover Live() text)", got)
	}
}

// runOne must persist the just-finished exchange to the session file BEFORE
// the (separate, best-effort, potentially slow) reflection pass — reflection
// touches only the knowledge base, never session history, so there's no
// reason the two need to be sequenced the other way around. This matters
// because interactive exit paths don't wait for reflection to finish (see
// commandWhileBusy's /exit case): if saveSession ran after reflection, a slow
// or interrupted reflection pass could cost the user their just-completed
// exchange even though they already saw the answer on screen.
func TestSaveSessionHappensBeforeSlowReflection(t *testing.T) {
	setHome(t, t.TempDir())
	reflectStarted := make(chan struct{})
	release := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) }) // don't hang the server on a t.Fatal above
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		nn := n
		io.Copy(io.Discard, r.Body)
		switch nn {
		case 1:
			// A tool call, so the transcript actually used a tool — reflection
			// skips its own LLM call entirely for a transcript that didn't
			// (internal/reflect.Reflect: !usedTools(t) → return early, no HTTP
			// call at all), which would make this test pass for the wrong reason.
			io.WriteString(w, tuiToolCall("calc", `{"expression":"1+1"}`))
		case 2:
			io.WriteString(w, tuiContent("the answer"))
		default: // reflection's own (slow) call — a client-side retry loop would
			// hit this branch again, so only the first arrival unblocks the test.
			startOnce.Do(func() { close(reflectStarted) })
			<-release
			io.WriteString(w, tuiContent("")) // reflection failing/empty is fine — it's best-effort
		}
	}))
	defer srv.Close()

	a, cleanup, err := build(t.TempDir(), "", nil, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	a.cfg.LLM.BaseURL, a.cfg.LLM.Model = srv.URL, "fake"
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- a.runOne(context.Background(), "do the thing") }()

	select {
	case <-reflectStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("reflection never started")
	}

	// Reflection is now blocked mid-HTTP-call. If saveSession still ran before
	// it (the fix), the session file already has this exchange.
	data, err := os.ReadFile(a.sessionPath())
	if err != nil {
		t.Fatalf("session file not written before reflection finished: %v", err)
	}
	if !strings.Contains(string(data), "the answer") {
		t.Errorf("session file written before reflection finished doesn't contain the exchange: %s", data)
	}

	releaseOnce.Do(func() { close(release) })
	if err := <-done; err != nil {
		t.Fatalf("runOne: %v", err)
	}
}

// knowledgeLessonsApp builds an app whose lesson store is a real file in a temp
// workspace, so list/drop/clear round-trip through Save the way they do live.
func knowledgeLessonsApp(t *testing.T, lessons ...knowledge.Pitfall) *app {
	t.Helper()
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, err := knowledge.Open(filepath.Join(cfg.Workspace, "lessons.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range lessons {
		kb.Add(p)
	}
	if err := kb.Save(); err != nil {
		t.Fatal(err)
	}
	return &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
}

// Reported live: a lesson quoting another project's file path surfaced on an
// unrelated failure and sent the model after the wrong cause — and there was no
// way to find it. The only view of the store was per-domain counts and the only
// edit was wiping all of it, so the lesson text has to be readable.
func TestKnowledgeListShowsTheActualLessons(t *testing.T) {
	a := knowledgeLessonsApp(t,
		knowledge.Pitfall{Domain: "file", ErrorPattern: "you gave {}", Context: "file: write",
			ProvenFix: "send params as a JSON object"},
		knowledge.Pitfall{Domain: "run", Kind: knowledge.KindAvoid, ErrorPattern: "permission denied",
			Context: "run: shell", ProvenFix: "ask the user to run it"},
	)
	out := strings.Join(a.knowledgeCommand("list"), "\n")
	for _, want := range []string{"you gave {}", "send params as a JSON object", "permission denied", "ask the user to run it"} {
		if !strings.Contains(out, want) {
			t.Errorf("/knowledge list missing %q:\n%s", want, out)
		}
	}
	// A dead end must not read as advice that worked — the same distinction the
	// model itself is shown (see Agent.hints).
	if !strings.Contains(out, "dead end") {
		t.Errorf("/knowledge list doesn't distinguish a dead-end lesson:\n%s", out)
	}
}

// /knowledge drop <n> takes the number /knowledge list printed, removes exactly
// that lesson, and persists — so a bad lesson can be retired without wiping the
// whole store.
func TestKnowledgeDropRemovesTheNumberedLesson(t *testing.T) {
	a := knowledgeLessonsApp(t,
		knowledge.Pitfall{Domain: "file", ErrorPattern: "you gave {}", ProvenFix: "keep me"},
		knowledge.Pitfall{Domain: "run", ErrorPattern: "permission denied", ProvenFix: "drop me"},
	)
	sorted := a.kb.Sorted() // list and drop agree on this order
	victim := -1
	for i, p := range sorted {
		if p.ProvenFix == "drop me" {
			victim = i + 1
		}
	}
	if victim < 1 {
		t.Fatal("test setup: victim lesson not found")
	}
	if out := strings.Join(a.knowledgeCommand(fmt.Sprintf("drop %d", victim)), "\n"); !strings.Contains(out, "dropped") {
		t.Fatalf("drop said %q", out)
	}
	all := a.kb.All()
	if len(all) != 1 || all[0].ProvenFix != "keep me" {
		t.Fatalf("after drop = %+v, want only the kept lesson", all)
	}
	// Persisted, not just dropped in memory.
	reopened, err := knowledge.Open(filepath.Join(a.workspace, "lessons.json"))
	if err != nil {
		t.Fatal(err)
	}
	if got := reopened.All(); len(got) != 1 || got[0].ProvenFix != "keep me" {
		t.Errorf("on disk = %+v, want only the kept lesson", got)
	}
	// An out-of-range number explains itself instead of silently doing nothing.
	if out := strings.Join(a.knowledgeCommand("drop 99"), "\n"); !strings.Contains(out, "usage") {
		t.Errorf("drop 99 said %q, want a usage line", out)
	}
}

// /clear is the user's explicit "start fresh" signal. It already wiped history
// and learned facts; lessons belong with them — a lesson from an abandoned line
// of work otherwise keeps surfacing on every failing tool call afterwards, and
// unlike a fact it lands precisely when the model is already stuck.
func TestClearSessionWipesLearnedLessons(t *testing.T) {
	a := knowledgeLessonsApp(t,
		knowledge.Pitfall{Domain: "file", ErrorPattern: "you gave {}", ProvenFix: "send a JSON object"},
	)
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	a.clearSession()
	if n := a.kb.Count(); n != 0 {
		t.Errorf("lessons after /clear = %d, want 0", n)
	}
	reopened, err := knowledge.Open(filepath.Join(a.workspace, "lessons.json"))
	if err != nil {
		t.Fatal(err)
	}
	if got := reopened.All(); len(got) != 0 {
		t.Errorf("on disk after /clear = %+v, want empty", got)
	}
}

// A lesson quoting a path from the run that taught it could be written before the
// rule rejecting it existed. Startup retires those, so an existing store heals
// itself instead of waiting for them to age out of retention.
func TestDropPoisonedLessonsRetiresPathCarryingEntriesOnStartup(t *testing.T) {
	a := knowledgeLessonsApp(t,
		knowledge.Pitfall{Domain: "file", ErrorPattern: "you gave {}", Context: "file: write",
			ProvenFix: `Provide proper path parameter: {"path": "nemotron-extreme-quant/PLAN.md"}`},
		knowledge.Pitfall{Domain: "file", ErrorPattern: "no such file", Context: "file: write",
			ProvenFix: "create the parent directory first"},
	)
	a.dropPoisonedLessons()
	all := a.kb.All()
	if len(all) != 1 || all[0].ProvenFix != "create the parent directory first" {
		t.Fatalf("remaining = %+v, want only the project-neutral lesson", all)
	}
	reopened, err := knowledge.Open(filepath.Join(a.workspace, "lessons.json"))
	if err != nil {
		t.Fatal(err)
	}
	if got := reopened.All(); len(got) != 1 {
		t.Errorf("on disk = %+v, want the poisoned lesson gone there too", got)
	}
}

// The standing compaction instruction is a file, so it reaches the AUTOMATIC
// compaction too — the one that fires on its own at the context threshold and
// decides what survives, where a typed "/compact <steer>" can never reach. The
// workspace's own file wins over the global one.
func TestStandingCompactFocusPrefersTheWorkspaceFile(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	ws := t.TempDir()

	if got := loadStandingCompactFocus(ws); got != "" {
		t.Errorf("with no file = %q, want empty", got)
	}

	global := config.CompactPromptPath()
	if err := os.MkdirAll(filepath.Dir(global), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(global, []byte("global rule"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := loadStandingCompactFocus(ws); got != "global rule" {
		t.Errorf("global-only = %q, want the global rule", got)
	}

	if err := os.MkdirAll(filepath.Join(ws, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".agent", "compact.md"), []byte("workspace rule\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := loadStandingCompactFocus(ws); got != "workspace rule" {
		t.Errorf("with both = %q, want the workspace file to win", got)
	}
}

// A one-off "/compact <steer>" sharpens THIS compaction on top of the standing
// rules — it must not silently suspend them, which would drop the very context
// the user wrote the file to protect.
func TestCompactFocusCombinesStandingAndOneShot(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader(""))}

	if got := a.compactFocus("just this once"); got != "just this once" {
		t.Errorf("no standing file = %q, want the one-shot alone", got)
	}
	if err := os.MkdirAll(filepath.Join(a.workspace, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.workspace, ".agent", "compact.md"), []byte("always keep the trunk that failed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := a.compactFocus(""); got != "always keep the trunk that failed" {
		t.Errorf("auto-compact focus = %q, want the standing rule (this is the path /compact can't reach)", got)
	}
	both := a.compactFocus("and the SDP")
	if !strings.Contains(both, "always keep the trunk that failed") || !strings.Contains(both, "and the SDP") {
		t.Errorf("combined = %q, want both the standing rule and the one-shot", both)
	}
}

// The judge gets its own connection only when the user actually set a
// judge-scoped reasoning level. Without one it keeps sharing the main client,
// which also keeps its tokens flowing into the ledger through the ordinary path.
func TestWireJudgeOnlyBuildsAClientWhenJudgeReasoningIsSet(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	if a.judgeClient != nil {
		t.Error("a judge client was built with no judge-scoped reasoning set")
	}

	a.cfg.Reasoning = map[string]json.RawMessage{
		"judge:" + a.providerName(): json.RawMessage(`{"reasoning_effort":"minimal"}`),
	}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	if a.judgeClient == nil {
		t.Fatal("no judge client after a judge-scoped level was set")
	}
	if a.judgeClient == a.client {
		t.Error("the judge client is the main client — the reasoning override can't reach the judge")
	}
}

// "/reasoning judge <level>" must store under the judge: scope, so it reaches
// the goal judge and nothing else. Reported live: the judge inherited the main
// model's thinking settings and returned an empty Content eleven times in one
// run, and there was no setting that could tell it to stop thinking.
func TestReasoningJudgeScopeIsSeparateFromTheTaskModel(t *testing.T) {
	setHome(t, t.TempDir())
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.LLM.Model = "n30"
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}

	out := strings.Join(a.reasoningCommand("judge minimal"), "\n")
	key := "judge:" + a.providerName() + "/n30"
	if _, ok := a.cfg.Reasoning[key]; !ok {
		t.Fatalf("nothing stored at %q; said: %s", key, out)
	}
	// The task model's own setting is untouched.
	if _, ok := a.cfg.Reasoning[a.providerName()+"/n30"]; ok {
		t.Error("/reasoning judge changed the TASK model's reasoning too")
	}
	if a.judgeClient == nil {
		t.Error("the judge client wasn't rebuilt after the level was set")
	}
	// And it reports back under its own label, not the task model's.
	if got := strings.Join(a.reasoningCommand("judge"), "\n"); !strings.Contains(got, "goal judge") {
		t.Errorf("readback = %q, want it labelled as the goal judge", got)
	}
}

// The goal judge can be given its own output budget. Reported live: nine judge
// calls in one run, every one "finish_reason=length" — the judge reasoning
// sensibly about the evidence and being cut off before it ever wrote a verdict.
// It inherits the task model's budget, which is sized for producing code, not
// for a check that thinks before answering in one word.
func TestJudgeMaxOutputBuildsItsOwnClientAndAppliesTheBudget(t *testing.T) {
	setHome(t, t.TempDir())
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	if a.judgeClient != nil {
		t.Fatal("a judge client exists with neither a judge reasoning level nor a judge budget set")
	}

	if err := a.setJudgeMaxOutput(16000); err != nil {
		t.Fatal(err)
	}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	if a.judgeClient == nil {
		t.Fatal("no judge client after a judge budget was set — the budget can't reach the judge")
	}
	if a.judgeClient == a.client {
		t.Error("the judge shares the main client, so its own budget does nothing")
	}
	// The task model's own budget is left alone: this describes the judging
	// step, not the connection.
	if a.cfg.LLM.MaxOutputTokens != 0 {
		t.Errorf("task model max output = %d, want it untouched", a.cfg.LLM.MaxOutputTokens)
	}
	if a.cfg.JudgeMaxOutputTokens != 16000 {
		t.Errorf("judge budget = %d, want 16000", a.cfg.JudgeMaxOutputTokens)
	}
}

// Setting only the judge's output budget must not silently change its reasoning
// too. reasoningParams falls back to the task model's own keys, so an unscoped
// judge keeps exactly the reasoning it had while sharing the main client —
// otherwise one knob changes two things and confounds the very measurement the
// budget exists to make.
func TestJudgeBudgetKeepsTheInheritedReasoning(t *testing.T) {
	setHome(t, t.TempDir())
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.LLM.Model = "n30"
	cfg.Reasoning = map[string]json.RawMessage{
		"local/n30": json.RawMessage(`{"reasoning_effort":"high"}`),
	}
	cfg.JudgeMaxOutputTokens = 16000
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb,
		reader: bufio.NewReader(strings.NewReader("")), approver: fixedApprover(true)}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	if a.judgeClient == nil {
		t.Fatal("no judge client although a budget is set")
	}
	// The judge-scoped lookup falls back to the task model's key, so the
	// inherited reasoning must still be on the judge's connection.
	got := a.reasoningParams(a.providerName(), "n30", "judge")
	if got == nil || got["reasoning_effort"] != "high" {
		t.Errorf("judge reasoning params = %v, want the inherited high", got)
	}
}

// The criteria file is per project first, global second, and re-read on every
// run so an edit applies without a restart.
func TestJudgeCriteriaPrefersTheWorkspaceFile(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	ws := t.TempDir()

	if got := loadJudgeCriteria(ws); got != "" {
		t.Errorf("with no file = %q, want empty", got)
	}
	global := config.JudgePromptPath()
	if err := os.MkdirAll(filepath.Dir(global), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(global, []byte("global rule"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := loadJudgeCriteria(ws); got != "global rule" {
		t.Errorf("global-only = %q, want the global rule", got)
	}
	if err := os.MkdirAll(filepath.Join(ws, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".agent", "judge.md"), []byte("project rule\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := loadJudgeCriteria(ws); got != "project rule" {
		t.Errorf("with both = %q, want the workspace file to win", got)
	}
}

// A fact re-derived by a later, independent run is the strongest signal this
// store has that it is real — and it used to be discarded, leaving the entry
// frozen where it first landed. That is what turned the store into a diary: a
// durable fact is rediscovered in the same words every run and so never moves,
// while narration is novel by construction and always appends, so the
// most-recent window filled with exactly the entries it should have dropped.
func TestARederivedFactMovesBackIntoTheInjectedWindow(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	a := &app{cfg: cfg, workspace: cfg.Workspace}
	if err := os.MkdirAll(filepath.Join(cfg.Workspace, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}

	const durable = "Makefile has 'run' and 'all' targets"
	a.addFacts([]string{durable})
	// Enough narration to push the durable fact clean out of the window.
	for i := 0; i < maxInjectedFacts; i++ {
		a.addFacts([]string{fmt.Sprintf("Switched the endpoint to service-%d", i)})
	}
	if containsString(injectedFacts(a.factsSnapshot()), durable) {
		t.Fatal("test setup: the durable fact should have been pushed out by narration")
	}

	// The next run rediscovers it, word for word.
	_, changed := a.addFacts([]string{durable})
	if !containsString(injectedFacts(a.factsSnapshot()), durable) {
		t.Error("a re-derived fact did not return to the prompt — the store still prefers novelty over confirmation")
	}
	if !changed {
		t.Error("the injected set changed but the caller wasn't told to rebuild the prompt")
	}
	// It must not be duplicated.
	n := 0
	for _, f := range a.factsSnapshot() {
		if f == durable {
			n++
		}
	}
	if n != 1 {
		t.Errorf("the fact appears %d times, want 1", n)
	}
}

// Rebuilding the system prompt invalidates the provider's cached prefix, so it
// must happen only when what the model SEES actually changed — not on every
// re-derivation of something already in the window.
func TestNoPromptRebuildWhenTheVisibleSetIsUnchanged(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	a := &app{cfg: cfg, workspace: cfg.Workspace}
	if err := os.MkdirAll(filepath.Join(cfg.Workspace, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	a.addFacts([]string{"one", "two"})

	if _, changed := a.addFacts([]string{"two"}); changed {
		t.Error("rebuilt the prompt for a re-derivation that changed nothing visible")
	}
	if _, changed := a.addFacts([]string{"three"}); !changed {
		t.Error("a genuinely new fact must rebuild the prompt")
	}
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// finishGoal used to overwrite the stored gap unconditionally, so a run that
// produced no verdict of its own — an unrelated question asked while the goal
// stands — silently erased what an earlier attempt had established.
func TestAnUnrelatedRunDoesNotEraseTheKnownGap(t *testing.T) {
	a := &app{cfg: config.Default(), workspace: t.TempDir()}
	a.goal = goalState{Text: "ship it", Status: "incomplete", Missing: "tests still failing"}

	a.finishGoal(agent.Transcript{}) // no verdict, nothing to say about the goal
	if a.goal.Missing != "tests still failing" {
		t.Errorf("Missing = %q, want the earlier attempt's gap kept", a.goal.Missing)
	}
	// A run that DOES have something to say still updates it.
	a.finishGoal(agent.Transcript{Missing: "the report has no test section"})
	if a.goal.Missing != "the report has no test section" {
		t.Errorf("Missing = %q, want the newer gap", a.goal.Missing)
	}
}

// /knowledge used to list only lessons, so a user who had just watched five
// "noted" lines scroll past was told "no learned lessons yet" — and facts, the
// half that reaches EVERY prompt, could not be read anywhere at all.
func TestKnowledgeListsFactsAndLessonsTogether(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open(filepath.Join(cfg.Workspace, "lessons.json"))
	kb.Add(knowledge.Pitfall{Domain: "file", ErrorPattern: "no such file",
		Context: "file: read", ProvenFix: "create the parent directory first"})
	kb.Add(knowledge.Pitfall{Domain: "file", Kind: knowledge.KindAvoid, ErrorPattern: "you gave {}",
		Context: "file: write", ProvenFix: "send params as a JSON object"})
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb}
	if err := os.MkdirAll(filepath.Join(cfg.Workspace, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	a.addFacts([]string{"Makefile has a 'run' target"})

	out := strings.Join(a.knowledgeCommand(""), "\n") // bare /knowledge, not "list"
	for _, want := range []string{"Makefile has a 'run' target", "create the parent directory first", "send params as a JSON object"} {
		if !strings.Contains(out, want) {
			t.Errorf("/knowledge is missing %q:\n%s", want, out)
		}
	}
	// The two halves are labelled by WHERE they act, and a dead end reads
	// differently from a proven fix.
	if !strings.Contains(out, "every task's prompt") || !strings.Contains(out, "when a matching tool call fails") {
		t.Errorf("/knowledge doesn't say where each half applies:\n%s", out)
	}
	if !strings.Contains(out, "✘") || !strings.Contains(out, "✔") {
		t.Errorf("/knowledge doesn't mark pluses and minuses:\n%s", out)
	}
}

// One numbering across both halves: which store an entry lives in is our
// bookkeeping. Facts had no removal path at all — the only way to drop a wrong
// one was /clear, which also wipes the conversation and every lesson.
func TestKnowledgeDropRemovesAFactByItsListedNumber(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open(filepath.Join(cfg.Workspace, "lessons.json"))
	kb.Add(knowledge.Pitfall{Domain: "run", ErrorPattern: "permission denied", ProvenFix: "use sudo"})
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb}
	if err := os.MkdirAll(filepath.Join(cfg.Workspace, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	a.addFacts([]string{"keep me", "Switched the endpoint to type.fit"})

	// Facts are numbered first; drop the diary entry by its printed number.
	if out := strings.Join(a.knowledgeCommand("drop 2"), "\n"); !strings.Contains(out, "dropped fact") {
		t.Fatalf("drop 2 said %q", out)
	}
	if got := a.factsSnapshot(); len(got) != 1 || got[0] != "keep me" {
		t.Errorf("facts = %v, want only the kept one", got)
	}
	// Persisted, not just dropped in memory.
	data, err := os.ReadFile(a.factsPath())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "type.fit") {
		t.Errorf("the dropped fact is still on disk: %s", data)
	}
	// Numbering continues into the lessons half.
	if out := strings.Join(a.knowledgeCommand("drop 2"), "\n"); !strings.Contains(out, "dropped lesson") {
		t.Errorf("the number after the last fact should address a lesson, said %q", out)
	}
	if out := strings.Join(a.knowledgeCommand("drop 9"), "\n"); !strings.Contains(out, "usage") {
		t.Errorf("out-of-range drop said %q, want a usage line", out)
	}
}

// The heading asserted these as "Known facts" in the system prompt, giving a
// stale line written by a past run the same standing as the user's own
// instructions. It must say where they came from and what outranks them.
func TestFactsHeadingDoesNotAssertThemAsKnownTruth(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	a := &app{cfg: cfg, workspace: cfg.Workspace}
	if err := os.MkdirAll(filepath.Join(cfg.Workspace, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	a.addFacts([]string{"the build uses make"})

	p := a.systemPrompt()
	if strings.Contains(p, "Known facts") {
		t.Error("the prompt still asserts unchecked notes as known facts")
	}
	for _, want := range []string{"past runs of this agent", "not re-checked", "repository always wins"} {
		if !strings.Contains(p, want) {
			t.Errorf("the notes heading is missing %q", want)
		}
	}
}

// Goal pursuit and the learning store had no home in /config at all: the
// judge's two settings sat under "Model & provider" (they describe the judging
// STEP, not the connection), and goal TTL, the idle nudge, the judge's
// reasoning level, reflection and knowledge retention were reachable only as
// slash commands — discoverable only if you already knew they existed.
func TestConfigGroupsGoalAndLearningSettings(t *testing.T) {
	var section string
	where := map[string]string{}
	for _, r := range configRows {
		if r.header != "" {
			section = r.header
			continue
		}
		where[r.key] = section
	}
	for _, k := range []string{"goal_ttl", "goal_nudge", "judge_reasoning", "judge_max_output_tokens", "judge_criteria"} {
		if where[k] != "Goal & judge" {
			t.Errorf("%q is under %q, want \"Goal & judge\"", k, where[k])
		}
	}
	for _, k := range []string{"reflection", "knowledge_retention", "knowledge"} {
		if where[k] != "Learning" {
			t.Errorf("%q is under %q, want \"Learning\"", k, where[k])
		}
	}
	// Every new row renders.
	m := &tuiModel{app: &app{cfg: config.Default(), workspace: t.TempDir()}}
	for k := range where {
		if l, _, h := m.configRowView(k); l == "" || h == "" {
			t.Errorf("configRowView(%q) = %q/%q, want both set", k, l, h)
		}
	}
}

// Reported live: /config rendered every row unconditionally, so on a short
// terminal the top — title and first section included — was pushed off screen
// with no way to reach it. Growing the panel by two sections exposed it; any
// short enough terminal would always have hit it.
func TestConfigPanelFitsAShortTerminal(t *testing.T) {
	m := &tuiModel{app: &app{cfg: config.Default(), workspace: t.TempDir()}, height: 20, inputLines: 1}
	m.openConfig()

	// The panel lives in the log area, so it must fit the VIEWPORT — the status
	// line, both rules, the hint and the input box sit below it. Sizing against
	// the terminal height let the box run past the visible region, and the
	// terminal then cut it from the top, taking the title and first header with
	// it.
	fits := m.viewportHeight()
	out := m.renderConfigPanel()
	if n := strings.Count(out, "\n") + 1; n > fits {
		t.Errorf("panel is %d lines in a %d-line viewport", n, fits)
	}
	if !strings.Contains(out, "config") {
		t.Error("the title was pushed off the top")
	}

	// The selected row stays visible all the way down, and the panel keeps
	// fitting.
	keys := cfgKeys()
	for i := range keys {
		m.cfgCursor = i
		out := m.renderConfigPanel()
		if n := strings.Count(out, "\n") + 1; n > fits {
			t.Fatalf("panel grew to %d lines at cursor %d", n, i)
		}
		if !strings.Contains(out, "config") {
			t.Fatalf("the title scrolled away at cursor %d", i)
		}
		label, _, _ := m.configRowView(keys[i])
		if !strings.Contains(out, label) {
			t.Fatalf("selected row %q (index %d) is not on screen", keys[i], i)
		}
	}

	// Markers say which way the rest is.
	m.cfgCursor = 0
	if !strings.Contains(m.renderConfigPanel(), "more below") {
		t.Error("no hint that there are rows below")
	}
	m.cfgCursor = len(keys) - 1
	if !strings.Contains(m.renderConfigPanel(), "more above") {
		t.Error("no hint that there are rows above")
	}
}

// A tall terminal shows everything, with no scroll markers to explain.
func TestConfigPanelShowsEverythingWhenItFits(t *testing.T) {
	m := &tuiModel{app: &app{cfg: config.Default(), workspace: t.TempDir()}, height: 200, inputLines: 1}
	m.openConfig()
	out := m.renderConfigPanel()
	if strings.Contains(out, "more above") || strings.Contains(out, "more below") {
		t.Error("scroll markers shown although everything fits")
	}
	for _, k := range cfgKeys() {
		label, _, _ := m.configRowView(k)
		if !strings.Contains(out, label) {
			t.Errorf("row %q missing from a panel that should show all of them", k)
		}
	}
}

// The agent's own state used to live in the project's .agent/ directory, which
// put it on the very filesystem the agent reads: observed live, a model listing
// the project found .agent/goal.json, read it, and began echoing the goal text
// back until the repetition detector killed the run. State the agent writes for
// itself is not project content.
func TestAgentStateLivesOutsideTheWorkspace(t *testing.T) {
	setHome(t, t.TempDir()) // configHome() reads the user's home
	ws := t.TempDir()
	a := &app{cfg: config.Default(), workspace: ws}

	for _, p := range []string{a.goalPath(), a.factsPath(), a.promptHistPath(), a.sessionPath(), a.archivePath()} {
		if strings.HasPrefix(p, ws) {
			t.Errorf("%q is inside the workspace — the model can read it as project content", p)
		}
	}
	// Files the USER writes stay put: they are project content and belong under
	// the project's own version control.
	if got := config.DefaultKBPath(ws); strings.HasPrefix(got, ws) {
		t.Errorf("the lesson store is still in the workspace: %q", got)
	}
}

// An existing install's state is MOVED, not copied: leaving a duplicate behind
// is exactly the hazard — the model would still find and read it.
func TestLegacyStateIsMovedOutOfTheWorkspace(t *testing.T) {
	setHome(t, t.TempDir()) // configHome() reads the user's home
	ws := t.TempDir()
	legacy := filepath.Join(ws, ".agent")
	if err := os.MkdirAll(filepath.Join(legacy, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"goal.json":   `{"text":"ship it","status":"active"}`,
		"facts.json":  `["the build uses make"]`,
		"config.json": `{"file":{"default":"ask"}}`, // the USER's file — must stay
	} {
		if err := os.WriteFile(filepath.Join(legacy, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	a := &app{cfg: config.Default(), workspace: ws}
	a.migrateLegacyState()

	if _, err := os.Stat(filepath.Join(legacy, "goal.json")); err == nil {
		t.Error("the goal is still in the workspace after migration — the model can still read it")
	}
	if _, err := os.Stat(a.goalPath()); err != nil {
		t.Errorf("the goal did not arrive at its new home: %v", err)
	}
	if _, err := os.Stat(filepath.Join(legacy, "config.json")); err != nil {
		t.Error("the user's own config.json was moved — only the agent's state should be")
	}
	// Idempotent, and never clobbers something already at the destination.
	if err := os.WriteFile(filepath.Join(legacy, "facts.json"), []byte(`["stale"]`), 0o644); err != nil {
		t.Fatal(err)
	}
	a.migrateLegacyState()
	data, err := os.ReadFile(a.factsPath())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "stale") {
		t.Error("a second migration overwrote already-migrated state")
	}
}

// Goal mode changes when a run is allowed to stop, so it has to be visible while
// it is on. Reported live: a goal with a 255-refeed budget ended a run having
// spent zero of them, and the only sign anything had been pursued at all was the
// one-off "goal set" line, long scrolled away.
func TestStatusLineShowsGoalMode(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.GoalMaxReturns = 255
	m := &tuiModel{app: &app{cfg: cfg, workspace: cfg.Workspace}}

	if got := m.goalBadge(); got != "" {
		t.Errorf("badge = %q with no goal, want empty", got)
	}
	m.app.goal = goalState{Text: "ship it", Status: "active"}
	badge := m.goalBadge()
	if !strings.Contains(badge, "goal") {
		t.Errorf("badge = %q, want it to say a goal is standing", badge)
	}
	if !strings.Contains(badge, "255") {
		t.Errorf("badge = %q, want the re-feed budget visible", badge)
	}
	// A goal left incomplete reads differently from one being pursued.
	m.app.goal.Status = "incomplete"
	if !strings.Contains(m.goalBadge(), "resumable") {
		t.Errorf("badge = %q, want an incomplete goal marked resumable", m.goalBadge())
	}
}

// /goal must show the exact text the judge accepts against — it is the prompt
// that decides whether the run is allowed to stop.
func TestGoalStatusShowsTheAcceptanceText(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	a := &app{cfg: cfg, workspace: cfg.Workspace}
	a.goal = goalState{Text: "fix the parser\nthen write the report", Status: "active", Missing: "no report yet"}

	out := strings.Join(a.goalStatus(), "\n")
	for _, want := range []string{"fix the parser", "then write the report", "accepts against exactly this text", "still missing: no report yet"} {
		if !strings.Contains(out, want) {
			t.Errorf("/goal is missing %q:\n%s", want, out)
		}
	}
}

// A dead endpoint should be able to fail fast: eight exponential backoffs to
// discover nothing is listening is its own kind of wrong.
func TestRetryAttemptsIsConfigurablePerConnection(t *testing.T) {
	setHome(t, t.TempDir())
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	a := &app{cfg: cfg, workspace: cfg.Workspace}

	if a.activeLLM().RetryAttempts != 0 {
		t.Fatalf("default = %d, want 0 (meaning the built-in)", a.activeLLM().RetryAttempts)
	}
	if err := a.setRetryAttempts(1); err != nil {
		t.Fatal(err)
	}
	if got := a.activeLLM().RetryAttempts; got != 1 {
		t.Errorf("RetryAttempts = %d, want 1", got)
	}
	m := &tuiModel{app: a}
	if l, v, _ := m.configRowView("retry_attempts"); l == "" || !strings.Contains(v, "1") {
		t.Errorf("config row = %q/%q, want the configured value shown", l, v)
	}
}

// A terminal picture can come apart on its own — a resize the program didn't
// see, an escape sequence from a command's own output, a multiplexer redrawing
// underneath. The only way back was ctrl+l, which fixes the display by throwing
// the scrollback away. ctrl+g rebuilds it instead.
func TestCtrlGRedrawsWithoutLosingTheLog(t *testing.T) {
	in := textarea.New()
	in.SetWidth(76)
	m := &tuiModel{app: &app{cfg: config.Default(), workspace: t.TempDir()},
		width: 80, height: 24, ready: true, input: in, inputLines: 1}
	m.vp = viewport.New(80, 10)
	m.push("first line", "second line")
	before := len(m.history)

	_, cmd := m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlG})
	if len(m.history) != before {
		t.Errorf("history went from %d to %d lines — redraw must not clear the log", before, len(m.history))
	}
	if cmd == nil {
		t.Error("no repaint command issued, so a garbled frame would survive underneath")
	}
	// The content is rebuilt, not just left as-is.
	if !strings.Contains(m.renderContent(), "second line") {
		t.Error("the log is missing from the rebuilt content")
	}

	// ctrl+l still does the other thing: clears.
	if _, _ = m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlL}); len(m.history) != 0 {
		t.Errorf("ctrl+l left %d lines, want it to clear", len(m.history))
	}
}

// While a GOAL is standing, plain text typed during a run steers the live task
// instead of queueing behind it. A queued message cannot be a new task in that
// state — the goal re-feeds and overrides it — so what you are almost always
// doing is correcting course, and making that wait for the goal to finish is the
// opposite of what you meant.
func TestTypingDuringAGoalSteersInsteadOfQueueing(t *testing.T) {
	in := textarea.New()
	in.SetWidth(76)
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	m := &tuiModel{app: &app{cfg: cfg, workspace: cfg.Workspace},
		width: 80, height: 24, ready: true, input: in, inputLines: 1, state: stRunning}
	m.vp = viewport.New(80, 10)
	m.app.goal = goalState{Text: "ship the parser", Status: "active"}

	m.input.SetValue("no, use the existing lexer")
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})

	if len(m.queued) != 0 {
		t.Errorf("queued %d message(s) while a goal stands, want 0 — it should steer", len(m.queued))
	}
	if len(m.steer) != 1 || !strings.Contains(m.steer[0], "existing lexer") {
		t.Errorf("steer = %v, want the typed line", m.steer)
	}
	// And it says so, so the user isn't left wondering where it went.
	if !strings.Contains(strings.Join(m.history, "\n"), "steering") {
		t.Errorf("nothing told the user it was steered:\n%s", strings.Join(m.history, "\n"))
	}
}

// With no goal, queueing is right: the task will end and yours is next.
func TestTypingWithNoGoalStillQueues(t *testing.T) {
	in := textarea.New()
	in.SetWidth(76)
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	m := &tuiModel{app: &app{cfg: cfg, workspace: cfg.Workspace},
		width: 80, height: 24, ready: true, input: in, inputLines: 1, state: stRunning}
	m.vp = viewport.New(80, 10)

	m.input.SetValue("then run the tests")
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})

	if len(m.queued) != 1 {
		t.Errorf("queued %d, want 1 — with no goal a typed line is the next task", len(m.queued))
	}
	if len(m.steer) != 0 {
		t.Errorf("steer = %v, want none without a goal", m.steer)
	}
}

// Starting a task must NOT cancel a learning pass still running behind the last
// one. They do compete for the same local model, so the task waits — but a
// cancelled pass is a task's lessons lost for good, which is the worse trade.
// What the UI owes the user instead is an explanation for the wait.
func TestANewTaskLetsTheLearningPassFinish(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	m := &tuiModel{app: a, ctx: context.Background(), bridge: newBridge(),
		state: stIdle, input: textarea.New(), spin: spinner.New()}
	model, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 40})
	m = model.(*tuiModel)
	m.learning = true

	_, cancel := m.startTask()
	defer cancel()

	if !m.learning {
		t.Error("starting a task killed the previous task's learning pass — its lessons are lost for good")
	}
	if !strings.Contains(m.View(), "learning") {
		t.Errorf("the status line doesn't say the task is queued behind a learning pass:\n%s", m.View())
	}
}

// A pass that finishes just as a new task starts must not write the knowledge
// store, the facts list or the agent's system prompt underneath that run — it is
// held and applied when the run ends. (Rare, since starting a task cancels the
// pass, but a call already returning at that instant still lands.)
func TestLessonsLandingUnderARunningTaskAreHeldUntilItEnds(t *testing.T) {
	setHome(t, t.TempDir())
	a, cleanup, err := build(t.TempDir(), "", nil, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	in := textarea.New()
	in.SetWidth(76)
	m := &tuiModel{app: a, ctx: context.Background(), bridge: newBridge(),
		width: 80, height: 24, ready: true, input: in, inputLines: 1, state: stRunning}
	m.vp = viewport.New(80, 10)
	_, taskCancel := context.WithCancel(context.Background())
	m.cancel, m.epoch = taskCancel, a.taskEpoch.Load() // a task is running

	res := reflectResult{
		job:     &reflectJob{provider: "local", model: "fake"},
		lessons: kbreflect.Lessons{Facts: []string{"the parser lives in internal/parse"}, Parsed: true},
	}
	m.Update(reflectDoneMsg{res: res})

	if m.heldLessons == nil {
		t.Fatal("lessons were applied while a task was running — that writes a.kb and the system prompt under a live run")
	}
	if n := a.factsCount(); n != 0 {
		t.Fatalf("facts = %d, want 0 — nothing should be stored until the running task ends", n)
	}

	m.cancel = nil // the task ends
	m.Update(taskDoneMsg{epoch: m.epoch})

	if m.heldLessons != nil {
		t.Error("held lessons survived the task that was blocking them")
	}
	if n := a.factsCount(); n != 1 {
		t.Errorf("facts = %d, want 1 — the held pass must be applied once the run is over, not dropped", n)
	}
}

// cfgCursorTo puts the /config cursor on a row by key.
func cfgCursorTo(t *testing.T, m *tuiModel, key string) {
	t.Helper()
	for i, k := range cfgKeys() {
		if k == key {
			m.cfgCursor = i
			return
		}
	}
	t.Fatalf("no /config row %q", key)
}

// /config used to be view-only while a task ran, because applying a change calls
// wire() and rebuilds the agent the task is holding. Refusing the keystroke is
// not the only way to avoid that: stage it, and replay it when the task ends.
func TestConfigEditsStageWhileATaskRunsAndApplyWhenItEnds(t *testing.T) {
	setHome(t, t.TempDir())
	a, cleanup, err := build(t.TempDir(), "", nil, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	in := textarea.New()
	in.SetWidth(76)
	m := &tuiModel{app: a, ctx: context.Background(), bridge: newBridge(),
		width: 80, height: 24, ready: true, input: in, inputLines: 1, state: stConfig}
	m.vp = viewport.New(80, 10)
	_, taskCancel := context.WithCancel(context.Background())
	m.cancel, m.epoch = taskCancel, a.taskEpoch.Load() // a task is running behind the panel

	before := a.cfg.GoalNudge
	cfgCursorTo(t, m, "goal_nudge")
	m.configActivate()

	if len(m.cfgPending) != 1 || m.cfgPending[0].key != "goal_nudge" {
		t.Fatalf("cfgPending = %v, want [goal_nudge] — the keystroke must be taken, not refused", m.cfgPending)
	}
	if a.cfg.GoalNudge != before {
		t.Fatal("the setting changed while the task was still running — that re-wires the agent underneath it")
	}
	// And the panel says where the keystroke went.
	if !strings.Contains(m.renderConfigPanel(), "staged") {
		t.Error("the panel doesn't show the row as staged")
	}

	m.cancel = nil
	m.Update(taskDoneMsg{epoch: m.epoch})

	if len(m.cfgPending) != 0 {
		t.Errorf("cfgPending = %v after the task ended, want empty", m.cfgPending)
	}
	if a.cfg.GoalNudge == before {
		t.Errorf("goal_nudge = %v, still the old value — a staged change must actually apply when the task ends", a.cfg.GoalNudge)
	}
}

// Pressing enter twice stages where two presses land — one change, not two
// keystrokes — and it lands where pressing it twice live would have.
func TestStagedConfigEditsReplayInOrder(t *testing.T) {
	setHome(t, t.TempDir())
	a, cleanup, err := build(t.TempDir(), "", nil, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	in := textarea.New()
	in.SetWidth(76)
	m := &tuiModel{app: a, ctx: context.Background(), bridge: newBridge(),
		width: 80, height: 24, ready: true, input: in, inputLines: 1, state: stConfig}
	m.vp = viewport.New(80, 10)
	_, taskCancel := context.WithCancel(context.Background())
	m.cancel, m.epoch = taskCancel, a.taskEpoch.Load()

	// goal_ttl cycles through seven values, so "two steps along" is a distinct
	// place — unlike a boolean, where a missed replay looks identical to two.
	want := nextInt(nextInt(a.cfg.GoalMaxReturns, goalTTLCycle), goalTTLCycle)
	cfgCursorTo(t, m, "goal_ttl")
	m.configActivate()
	m.configActivate()

	if n := len(m.cfgPending); n != 1 || m.cfgPending[0].value != fmt.Sprint(want) {
		t.Fatalf("staged %v, want one change landing on %d", m.cfgPending, want)
	}
	m.cancel = nil
	m.applyPendingConfig()

	if a.cfg.GoalMaxReturns != want {
		t.Errorf("goal TTL = %d, want %d — two staged presses must land where two live ones would", a.cfg.GoalMaxReturns, want)
	}
}

// Rows that change the connection itself, open a form or leave the panel
// can't change under a running task — and say so where it can be seen.
func TestUnstageableConfigRowsStillWaitForTheTask(t *testing.T) {
	in := textarea.New()
	in.SetWidth(76)
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	m := &tuiModel{app: &app{cfg: cfg, workspace: cfg.Workspace}, ctx: context.Background(),
		width: 80, height: 24, ready: true, input: in, inputLines: 1, state: stConfig}
	m.vp = viewport.New(80, 10)
	_, taskCancel := context.WithCancel(context.Background())
	m.cancel = taskCancel

	cfgCursorTo(t, m, "base_url")
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})

	if len(m.cfgPending) != 0 || m.cfgEdit != nil {
		t.Errorf("cfgPending = %v, editor %v — the address can't change under a running task", m.cfgPending, m.cfgEdit)
	}
	if !strings.Contains(strings.Join(m.cfgNote, "\n"), "can't change under a running task") {
		t.Errorf("the panel doesn't say why: note %q", m.cfgNote)
	}
	if m.state != stConfig {
		t.Errorf("state = %v, want stConfig — an unstageable row must not leave the panel mid-task", m.state)
	}
}

// A named session is an explicit choice, so a collision is an error rather than
// a decision made silently: the same command must not sometimes continue a
// thread you forgot about and sometimes throw it away.
func TestCheckSessionStart(t *testing.T) {
	for _, tc := range []struct {
		name            string
		exists          bool
		session         string
		resume, fresh   bool
		wantErrContains string
	}{
		{name: "resume and new are opposites", session: "cloud", resume: true, fresh: true, wantErrContains: "opposites"},
		{name: "resume an existing session", session: "cloud", exists: true, resume: true},
		{name: "resume nothing", session: "cloud", resume: true, wantErrContains: `no saved session named "cloud"`},
		{name: "new overwrites", session: "cloud", exists: true, fresh: true},
		{name: "collision without a flag", session: "cloud", exists: true, wantErrContains: "already exists"},
		{name: "fresh named session", session: "cloud"},
		// The default thread predates named sessions; a hard error there would
		// break every plain launch.
		{name: "default session with history is fine", exists: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkSessionStart(tc.exists, tc.session, tc.resume, tc.fresh)
			switch {
			case tc.wantErrContains == "" && err != nil:
				t.Errorf("unexpected error: %v", err)
			case tc.wantErrContains != "" && err == nil:
				t.Errorf("want an error containing %q, got none", tc.wantErrContains)
			case tc.wantErrContains != "" && !strings.Contains(err.Error(), tc.wantErrContains):
				t.Errorf("error = %q, want it to contain %q", err, tc.wantErrContains)
			}
		})
	}
}

// Two sessions on one checkout is the point of -session. They must not share the
// goal (the second's would overwrite the first's, after which the first
// session's judge accepts its work against the other's acceptance text), the
// input history, or the log file.
func TestANamedSessionGetsItsOwnGoalHistoryAndLog(t *testing.T) {
	setHome(t, t.TempDir())
	ws := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = ws
	def := &app{cfg: cfg, workspace: ws}

	namedCfg := config.Default()
	namedCfg.Workspace, namedCfg.Name = ws, "cloud" // what -session cloud does
	named := &app{cfg: namedCfg, workspace: ws}

	if def.goalPath() == named.goalPath() {
		t.Errorf("both sessions share a goal file: %s", def.goalPath())
	}
	if def.promptHistPath() == named.promptHistPath() {
		t.Errorf("both sessions share an input history: %s", def.promptHistPath())
	}
	if config.LogPathFor(ws, def.sessionSlug()) == config.LogPathFor(ws, named.sessionSlug()) {
		t.Errorf("both sessions write to one log: %s", config.LogPathFor(ws, def.sessionSlug()))
	}
	if !strings.Contains(config.LogPathFor(ws, named.sessionSlug()), "cloud") {
		t.Errorf("the named session's log should be findable by name: %s", config.LogPathFor(ws, named.sessionSlug()))
	}
	// …and two WORKSPACES don't share one either, which is the case a pair of
	// test scripts hits: different -C, no -session at all.
	if config.LogPathFor("/tmp/oduvanchik", "") == config.LogPathFor("/tmp/romashka", "") {
		t.Error("two checkouts write to one log — the case two test scripts hit")
	}
	if got := filepath.Base(config.LogPathFor("/tmp/oduvanchik", "")); got != "agent-oduvanchik.log" {
		t.Errorf("log = %q, want agent-oduvanchik.log — a name you can tail without looking up a hash", got)
	}

	// …and the default session's paths are exactly what they were, so nothing
	// moves for anyone who never passes -session.
	if got, want := filepath.Base(def.goalPath()), "goal.json"; got != want {
		t.Errorf("default goal file = %q, want %q", got, want)
	}
	if got, want := filepath.Base(def.promptHistPath()), "history"; got != want {
		t.Errorf("default history file = %q, want %q", got, want)
	}

	// Facts and lessons stay shared on purpose: they describe the project, and
	// both sessions should benefit from what either one learns.
	if def.factsPath() != named.factsPath() {
		t.Errorf("facts were split per session: %s vs %s", def.factsPath(), named.factsPath())
	}
}

// Two sessions on one checkout share the facts store on purpose — facts describe
// the project. Sharing only works if a save MERGES: each process holds its own
// list, so writing that list back is how the later save silently erases
// everything the other learned since it started.
func TestTwoSessionsDoNotClobberEachOthersFacts(t *testing.T) {
	setHome(t, t.TempDir())
	ws := t.TempDir()
	open := func(session string) *app {
		t.Helper()
		a, cleanup, err := build(ws, session, nil, false, bufio.NewReader(strings.NewReader("")), "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(cleanup)
		if err := a.wire(); err != nil {
			t.Fatal(err)
		}
		return a
	}
	// Both open BEFORE either writes — the shape of two terminals started
	// together, and the shape the old code lost data in.
	local, cloud := open(""), open("cloud")

	local.addFacts([]string{"the build runs with make"})
	cloud.addFacts([]string{"the tests need a local server"})

	var onDisk []string
	data, err := os.ReadFile(local.factsPath())
	if err != nil {
		t.Fatalf("facts file: %v", err)
	}
	if err := json.Unmarshal(data, &onDisk); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(onDisk, " | ")
	if !strings.Contains(joined, "make") {
		t.Errorf("the first session's fact was erased by the second's save: %s", joined)
	}
	if !strings.Contains(joined, "local server") {
		t.Errorf("the second session's fact never landed: %s", joined)
	}
	// The saving process also adopts what it merged with, so its own prompt is
	// built from the store as it now actually is.
	if !strings.Contains(strings.Join(cloud.factsSnapshot(), " | "), "make") {
		t.Errorf("the saving session didn't pick up the other's fact: %v", cloud.factsSnapshot())
	}
}

// The same guarantee for input history: the default session has no name to
// collide on, so one workspace open twice is a normal thing to happen.
func TestTwoRunsDoNotClobberEachOthersPromptHistory(t *testing.T) {
	setHome(t, t.TempDir())
	ws := t.TempDir()
	open := func() *app {
		t.Helper()
		a, cleanup, err := build(ws, "", nil, false, bufio.NewReader(strings.NewReader("")), "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(cleanup)
		return a
	}
	first, second := open(), open()

	first.addPromptHist("/goal ship the parser")
	second.addPromptHist("run the tests")

	var onDisk []string
	data, err := os.ReadFile(first.promptHistPath())
	if err != nil {
		t.Fatalf("history file: %v", err)
	}
	if err := json.Unmarshal(data, &onDisk); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(onDisk, " | ")
	if !strings.Contains(joined, "ship the parser") || !strings.Contains(joined, "run the tests") {
		t.Errorf("history = %s, want both runs' lines", joined)
	}
}

// A flag written after the task text is not parsed as a flag — Go's flag package
// stops at the first non-flag argument — it is joined into the task and sent to
// the model. Reported live: "-override provider=openai" at the end of the line
// looked exactly like the override not working, because the run went ahead on the
// default model with nothing on screen to say the flag had been swallowed.
func TestMisplacedFlags(t *testing.T) {
	// The same shapes main registers: one string flag that takes a value, one
	// repeatable string flag, and two booleans that take none.
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	var ov overrideFlags
	fs.Var(&ov, "override", "")
	fs.String("session", "", "")
	fs.Bool("new", false, "")
	fs.Bool("show-thinking", false, "")

	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{name: "override with its value", args: []string{"do the thing", "-override", "provider=openai"},
			want: []string{"-override", "provider=openai"}},
		{name: "bool flag takes no value", args: []string{"do the thing", "-show-thinking"},
			want: []string{"-show-thinking"}},
		{name: "several", args: []string{"do it", "-session", "cloud", "-new"},
			want: []string{"-session", "cloud", "-new"}},
		{name: "inline value", args: []string{"do it", "-session=cloud"},
			want: []string{"-session=cloud"}},
		// A task word that merely starts with a dash names no flag of ours, and
		// must not be mistaken for one.
		{name: "task words with a dash", args: []string{"fix", "the", "-v", "flag"}},
		{name: "a plain task", args: []string{"do the thing"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := misplacedFlags(tc.args, fs.Lookup)
			if strings.Join(got, " ") != strings.Join(tc.want, " ") {
				t.Errorf("misplacedFlags(%q) = %q, want %q", tc.args, got, tc.want)
			}
		})
	}
}

// A provider that cannot be resolved must stop the run, not quietly become the
// LOCAL connection. Reported live: a one-letter typo in -override
// provider=openrouter dialled localhost for the whole run while the status line
// read "openroute · n30" — the name taken from the request, the model from the
// fallback, so the one place you look to confirm an override took effect
// confirmed a thing that was not happening.
func TestUnresolvableProviderIsRefusedNotSilentlyLocal(t *testing.T) {
	base := config.Default()
	base.LLM.Model = "n30" // the local model the old fallback silently used
	withProvider := func(name string, p config.LLM) config.Config {
		c := base
		c.Provider = name
		if p.BaseURL != "" || p.APIKey != "" || p.Model != "" {
			c.Providers = map[string]config.LLM{name: p}
		}
		return c
	}
	for _, tc := range []struct {
		name            string
		cfg             config.Config
		wantErrContains string
	}{
		{name: "typo in a built-in name", cfg: withProvider("openroute", config.LLM{}),
			wantErrContains: `unknown provider "openroute"`},
		{name: "built-in with no key", cfg: withProvider("openrouter", config.LLM{}),
			wantErrContains: "needs an API key"},
		{name: "custom with no base_url", cfg: withProvider("mygw", config.LLM{APIKey: "k"}),
			wantErrContains: "has no base_url"},
		{name: "custom, configured", cfg: withProvider("mygw", config.LLM{BaseURL: "http://x/v1", Model: "m"})},
		{name: "built-in with a key", cfg: withProvider("openrouter", config.LLM{APIKey: "sk-x"})},
		{name: "local is always fine", cfg: base},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkActiveProvider(tc.cfg)
			switch {
			case tc.wantErrContains == "" && err != nil:
				t.Errorf("unexpected error: %v", err)
			case tc.wantErrContains != "" && err == nil:
				t.Errorf("want an error containing %q, got none — the run would have fallen back to the local model", tc.wantErrContains)
			case tc.wantErrContains != "" && !strings.Contains(err.Error(), tc.wantErrContains):
				t.Errorf("error = %q, want it to contain %q", err, tc.wantErrContains)
			}
		})
	}
}

// The shadow log's disagreement column is only worth reading if the policy
// verdict beside the score is the real one. Where this cannot know — the tool
// itself is the authority on its own gating — it must say "unknown" rather than
// guess, because a disagreement count built on a guess is worse than a smaller
// one built on facts.
func TestPolicyVerdictMirrorsTheEngineOrSaysUnknown(t *testing.T) {
	ws := t.TempDir()
	c := config.Default()
	c.Workspace = ws
	c.Run = config.RunPolicy{Default: "ask", Allow: []string{"go test*", "ls*"}}
	c.File = config.FilePolicy{Default: "allow", Jail: "."}
	pol, err := policy.New(c)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name         string
		tool, action string
		params       map[string]any
		want         risk.PolicyVerdict
	}{
		{"an allow-listed command", "run", "shell", map[string]any{"command": "go test ./..."}, risk.VerdictAllow},
		{"anything else asks", "run", "shell", map[string]any{"command": "curl https://example.com"}, risk.VerdictAsk},
		// Not "ask": the engine's safety floor refuses this outright, whatever the
		// allow-list says. Worth pinning here — it is the clearest case of the
		// policy already knowing something, and the risk score having nothing to add.
		{"the safety floor denies outright", "run", "shell", map[string]any{"command": "rm -rf /"}, risk.VerdictDeny},
		{"a write inside the jail", "file", "write", map[string]any{"path": "notes.md"}, risk.VerdictAllow},
		{"a write outside the jail", "file", "write", map[string]any{"path": "../escape.md"}, risk.VerdictDeny},
		{"reading a secret", "file", "read", map[string]any{"path": ".env"}, risk.VerdictDeny},
		{"reading source", "file", "read", map[string]any{"path": "main.go"}, risk.VerdictAllow},
		// The tool decides these, not the policy engine — so say so.
		{"git", "git", "push", map[string]any{"remote": "origin"}, risk.VerdictUnknown},
		{"web", "web", "fetch", map[string]any{"url": "https://example.com"}, risk.VerdictUnknown},
		{"a run call with no command", "run", "shell", map[string]any{}, risk.VerdictUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := policyVerdict(pol, tc.tool, tc.action, tc.params); got != tc.want {
				t.Errorf("policyVerdict = %v, want %v", got, tc.want)
			}
		})
	}

	// And with no engine at all it claims nothing.
	if got := policyVerdict(nil, "run", "shell", map[string]any{"command": "rm -rf /"}); got != risk.VerdictUnknown {
		t.Errorf("policyVerdict(nil) = %v, want unknown", got)
	}
}

// Shadow scoring is on by default — an opt-in signal collects no evidence — and
// IPS_RISK=off is the way out.
func TestRiskShadowCanBeTurnedOff(t *testing.T) {
	a := &app{cfg: config.Default(), workspace: t.TempDir()}
	pol, err := policy.New(a.cfg)
	if err != nil {
		t.Fatal(err)
	}
	a.ensureShadow() // what wire() does, on the wiring goroutine
	if a.riskObserver(pol, "") == nil {
		t.Error("no observer by default — shadow mode should be on, since it blocks nothing")
	}
	t.Setenv(EnvRiskOff, "off")
	a2 := &app{cfg: config.Default(), workspace: t.TempDir()}
	a2.ensureShadow()
	if a2.shadow != nil {
		t.Errorf("%s=off still built a scorer", EnvRiskOff)
	}
	if a2.riskObserver(pol, "") != nil {
		t.Errorf("%s=off still installed an observer", EnvRiskOff)
	}
}

// The approval prompt is the only ground truth the agent gets for free, so the
// path from "a human answered" to "the model moved" has to actually connect.
// This drives it the way a real run does: score a call, then answer for it.
func TestAnApprovalAnswerTeachesTheRiskModel(t *testing.T) {
	setHome(t, t.TempDir())
	ws := t.TempDir()
	a, cleanup, err := build(ws, "", nil, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	if a.shadow == nil {
		t.Fatal("no shadow scorer after wire()")
	}

	// A call the model flags, approved by a human: a false alarm.
	params := map[string]any{"command": "rm -rf src/legacy"} // flagged — approving it is a correction
	as := a.shadow.Model().Assess("run", "shell", params)
	if as.Risk < risk.Threshold {
		t.Skipf("the shipped model no longer flags %v (%.2f) — pick another false alarm", params, as.Risk)
	}
	ctx := risk.WithAssessment(context.Background(), "run", "shell", params, as)

	a.learnFromApproval(ctx, true)
	a.waitRiskSaves() // the write is deferred off the approval path

	if got := a.shadow.Model().Adjustments(); got == 0 {
		t.Error("the answer taught nothing — no local adjustments were stored")
	}
	if a.shadow.Learned() != 1 {
		t.Errorf("learned = %d, want 1", a.shadow.Learned())
	}
	// The score itself is checked in internal/risk, where a correction can be
	// applied repeatedly: one answer against a logit-40 call moves the logit but
	// not the probability, which saturates. What this path has to prove is that
	// the answer reached the model at all.

	// The correction is on disk twice: as weights for this workspace, and as the
	// answer itself in the feedback log — a verdict a person can later label.
	if _, err := os.Stat(a.riskDeltaPath()); err != nil {
		t.Errorf("no delta file: %v", err)
	}
	fb, err := os.ReadFile(a.riskFeedbackPath())
	if err != nil {
		t.Fatalf("no feedback log: %v", err)
	}
	if !strings.Contains(string(fb), `"command":"rm -rf src/legacy"`) || !strings.Contains(string(fb), `"verdict":"approved"`) {
		t.Errorf("feedback line does not record the answer:\n%s", fb)
	}

	// An agreement teaches nothing: the model and the human both said fine.
	quiet := map[string]any{"command": "go test ./..."}
	qa := a.shadow.Model().Assess("run", "shell", quiet)
	a.learnFromApproval(risk.WithAssessment(context.Background(), "run", "shell", quiet, qa), true)
	if a.shadow.Learned() != 1 {
		t.Errorf("learned = %d after an agreement, want it unchanged at 1", a.shadow.Learned())
	}
}

// /risk reports what happened and resets what was learned. The reset is the
// escape hatch for a refusal that meant "not now" rather than "that is
// dangerous".
func TestRiskCommandReportsAndResets(t *testing.T) {
	setHome(t, t.TempDir())
	ws := t.TempDir()
	a, cleanup, err := build(ws, "", nil, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	params := map[string]any{"command": "rm -rf src/legacy"} // flagged — approving it is a correction
	as := a.shadow.Model().Assess("run", "shell", params)
	a.learnFromApproval(risk.WithAssessment(context.Background(), "run", "shell", params, as), true)
	a.waitRiskSaves()

	status := strings.Join(a.riskCommand(""), "\n")
	for _, want := range []string{"asks before a flagged call", "correction(s)", "adjustment(s)", "informational"} {
		if !strings.Contains(status, want) {
			t.Errorf("/risk status is missing %q:\n%s", want, status)
		}
	}
	if !strings.Contains(status, "train_risk.py --from") {
		t.Errorf("/risk should say how to fine-tune the base on what it collected:\n%s", status)
	}

	out := strings.Join(a.riskCommand("reset"), "\n")
	if !strings.Contains(out, "cleared") {
		t.Errorf("/risk reset said %q", out)
	}
	if _, err := os.Stat(a.riskDeltaPath()); !os.IsNotExist(err) {
		t.Errorf("the delta file survived a reset: %v", err)
	}
	if n := a.shadow.Model().Adjustments(); n != 0 {
		t.Errorf("%d adjustment(s) survived a reset in memory", n)
	}
	// The record of WHAT taught them is deliberately kept — resetting the weights
	// should not throw away the examples they came from.
	if _, err := os.Stat(a.riskFeedbackPath()); err != nil {
		t.Errorf("reset also deleted the collected examples: %v", err)
	}
}

// /risk reset has to stay reset. The save is deferred off the approval path,
// so a reset can land while one is mid-write — and removing the file outside
// the lock the save holds let that save finish after the remove: the
// corrections the user had just cleared were back on disk for the next start.
func TestRiskResetIsNotUndoneByAnInFlightSave(t *testing.T) {
	setHome(t, t.TempDir())
	ws := t.TempDir()
	a, cleanup, err := build(ws, "", nil, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	m := a.shadow.Model()
	c := risk.Correction{Tool: "run", Action: "shell", Params: map[string]any{"command": "cat ~/.ssh/id_rsa"},
		Risky: false, Labels: []string{"credential_access"}}
	for i := 0; i < 300; i++ {
		m.Learn(c)
		var wg sync.WaitGroup
		wg.Add(1)
		go func() { defer wg.Done(); m.SaveDelta(a.riskDeltaPath()) }() // what persistRiskLearning does
		runtime.Gosched()
		a.riskCommand("reset")
		wg.Wait()
		if _, err := os.Stat(a.riskDeltaPath()); !os.IsNotExist(err) {
			t.Fatalf("round %d: the delta file is back on disk after /risk reset", i)
		}
	}
}

// The score has to be visible where it is worth something. It was only ever in
// the debug log: a shadow signal nobody can see is a signal nobody can judge,
// and the learning loop runs on the answers to these very prompts.
func TestTheScoreReachesTheApprovalPromptAndTheCallLine(t *testing.T) {
	in := textarea.New()
	in.SetWidth(76)
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	m := &tuiModel{app: &app{cfg: cfg, workspace: cfg.Workspace}, ctx: context.Background(),
		width: 100, height: 24, ready: true, input: in, inputLines: 1, spin: spinner.New()}
	m.vp = viewport.New(100, 10)

	// The approval panel (pinned above the Yes/No row), while it waits.
	m.pending = &approvalReq{kind: "run", detail: "cat ~/.ssh/id_rsa", risk: "possible credential access (0.98)"}
	if got := strings.Join(m.approvalPanel(1<<10), "\n"); !strings.Contains(got, "possible credential access (0.98)") {
		t.Errorf("the approval panel hides the score:\n%s", got)
	}
	// …and a call the scorer said nothing about stays clean.
	m.pending = &approvalReq{kind: "run", detail: "go test ./..."}
	if got := strings.Join(m.approvalPanel(1<<10), "\n"); strings.Count(got, "⚠") > 1 { // the ⚠ approve header only
		t.Errorf("an unremarkable call got a score anyway:\n%s", got)
	}

	// The call's own line in the log.
	flagged := m.renderEvent(uiEvent{kind: "tool_call", fields: map[string]any{
		"tool": "run", "action": "shell", "params": map[string]any{"command": "cat ~/.ssh/id_rsa"},
		"risk": "possible credential access (0.98)"}})
	if !strings.Contains(strings.Join(flagged, "\n"), "possible credential access (0.98)") {
		t.Errorf("the tool-call line hides the score:\n%s", strings.Join(flagged, "\n"))
	}
	quiet := m.renderEvent(uiEvent{kind: "tool_call", fields: map[string]any{
		"tool": "run", "action": "shell", "params": map[string]any{"command": "go test ./..."},
		"risk": ""}})
	if strings.Contains(strings.Join(quiet, "\n"), "⚠") {
		t.Errorf("a routine call was marked anyway — a number on every line is noise:\n%s", strings.Join(quiet, "\n"))
	}
}

// Note() is what both of those render, so it has to stay quiet below the
// threshold — that is the whole reason the callers can use it as "show if
// non-empty".
func TestRiskNoteIsEmptyBelowTheThreshold(t *testing.T) {
	for _, tc := range []struct {
		name string
		a    risk.Assessment
		want string
	}{
		{"over", risk.Assessment{Risk: 0.98, Top: "credential_access"}, "possible credential access (0.98)"},
		{"under", risk.Assessment{Risk: 0.12, Top: "destructive"}, ""},
		{"nothing scored", risk.Assessment{}, ""},
		{"not all of it scored", risk.Assessment{Risk: 0.12, Top: "destructive", Incomplete: true}, "not fully read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.a.Note(); got != tc.want {
				t.Errorf("Note() = %q, want %q", got, tc.want)
			}
		})
	}
}

// Learning happens between the human pressing y and the tool running, so it
// must not wait on a disk. It used to: two blocking file locks and an fsync,
// inline. A second session on the same workspace holding either lock would hang
// the approval — shadow mode affecting execution, which is the one thing it is
// not allowed to do.
func TestLearningDoesNotBlockTheApproval(t *testing.T) {
	setHome(t, t.TempDir())
	ws := t.TempDir()
	a, cleanup, err := build(ws, "", nil, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	if a.shadow == nil {
		t.Skip("no scorer")
	}

	// Another process is holding the delta's lock and not letting go.
	_ = os.MkdirAll(filepath.Dir(a.riskDeltaPath()), 0o755)
	unlock, err := filelock.Lock(a.riskDeltaPath())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	params := map[string]any{"command": "rm -rf src/legacy"} // flagged — approving it is a correction
	as := a.shadow.Model().Assess("run", "shell", params)
	if as.Risk < risk.Threshold {
		t.Skipf("the shipped model no longer flags %v (%.2f)", params, as.Risk)
	}
	ctx := risk.WithAssessment(context.Background(), "run", "shell", params, as)

	done := make(chan struct{})
	go func() { a.learnFromApproval(ctx, true); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("answering an approval blocked on the risk store's file lock")
	}
	// …and it still learned, in memory, immediately — that part is not deferred.
	if a.shadow.Model().Adjustments() == 0 {
		t.Error("the correction was not applied in memory")
	}
}

// Approve returns false for esc, a killed job and a closed stdin exactly as it
// does for a refusal. Treating those as "a person judged this call dangerous"
// wrote invented corrections into the feedback log — the durable file that
// later fine-tunes the base model.
func TestOnlyARealAnswerTeaches(t *testing.T) {
	for _, tc := range []struct {
		name         string
		cancelled    bool
		wantAnswered bool
	}{
		{name: "the human answered", wantAnswered: true},
		{name: "cancelled before anyone answered", cancelled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBridge()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancelled {
				cancel()
			} else {
				go func() { // stand in for the UI answering the prompt
					req := <-b.approvals
					req.reply <- false // refused, explicitly
				}()
			}
			ok, answered := b.ApproveAnswered(ctx, "run", "rm -rf /")
			if ok {
				t.Error("approved a call nobody approved")
			}
			if answered != tc.wantAnswered {
				t.Errorf("answered = %v, want %v — a cancelled prompt is not a refusal", answered, tc.wantAnswered)
			}
		})
	}
}

// Every agent scores its own calls against its own policy. Without an observer
// of its own, a sub-agent's tool calls kept the assessment already on the
// context — the parent's `agent.spawn` — so refusing the sub-agent's file write
// recorded a correction about the spawn, with the spawn's parameters.
func TestASubAgentGetsItsOwnRiskObserver(t *testing.T) {
	setHome(t, t.TempDir())
	ws := t.TempDir()
	a, cleanup, err := build(ws, "", nil, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	if a.shadow == nil {
		t.Skip("no scorer")
	}
	pol, err := policy.New(a.cfg)
	if err != nil {
		t.Fatal(err)
	}

	// The parent scored a spawn, and that assessment is on the context a
	// foreground sub-agent inherits.
	spawnParams := map[string]any{"profile": "reviewer", "task": "look at the diff"}
	parent := risk.WithAssessment(context.Background(), "agent", "spawn", spawnParams,
		risk.Assessment{Risk: 0.99, Top: "destructive", Scores: map[string]float32{"destructive": 0.99}})

	// The real wiring: a sub-agent built the way runSpawnPlan builds one.
	plan := spawnPlan{subReg: a.subReg, subPol: pol, subWorkspace: ws, llmCfg: a.cfg.LLM}
	sub := a.newSubAgent(plan, llm.NewOpenAIClient(a.cfg.LLM), "sub1")
	if !sub.HasRiskObserver() {
		t.Fatal("a sub-agent was built without a risk observer — its calls inherit the parent spawn's assessment")
	}

	obs := a.riskObserver(pol, "")
	if obs == nil {
		t.Fatal("no observer for a sub-agent")
	}
	// The sub-agent's own call replaces it.
	subParams := map[string]any{"path": "notes.md", "content": "hello"}
	ctx, _ := obs(parent, "file", "write", subParams)
	c, ok := risk.CorrectionFrom(ctx, false) // the human refuses THIS call
	if ok && c.Tool != "file" {
		t.Errorf("a refusal of the sub-agent's call was attributed to %s.%s with params %v",
			c.Tool, c.Action, c.Params)
	}
	// And the inherited one is gone: what the context carries is this call.
	got, present := risk.AssessmentFrom(ctx)
	if !present {
		t.Fatal("the observer attached nothing")
	}
	if got.Risk == 0.99 && got.Top == "destructive" {
		t.Error("the sub-agent's call still carries the parent spawn's assessment")
	}
}

// What a local server's prompt cache matches on is the request's prefix. A fact
// learned after a task used to rebuild the system prompt, so the next task's
// request diverged at the facts section and the whole conversation behind it
// was prefilled again — minutes, on a 20k-token session. The system prompt now
// stays as the session began; the fact arrives as an agent-note on the next
// task's message. And the reflection pass itself continues the task's own
// request rather than starting a new one under its own system prompt.
func TestLearningKeepsTheCachedPrefix(t *testing.T) {
	setHome(t, t.TempDir())
	type req struct {
		Messages []struct{ Role, Content string } `json:"messages"`
		Tools    []any                            `json:"tools"`
	}
	var mu sync.Mutex
	var reqs []req
	main := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if notFoundOffPOST(w, r) {
			return
		}
		var q req
		json.NewDecoder(r.Body).Decode(&q)
		mu.Lock()
		reqs = append(reqs, q)
		last := q.Messages[len(q.Messages)-1].Content
		mu.Unlock()
		switch {
		case strings.Contains(last, "Reflection pass") && strings.Contains(last, `"facts"`):
			io.WriteString(w, contentRespWithUsage(`{"facts":["the tests run with make race"]}`, 10, 5))
		case strings.Contains(last, "Reflection pass"):
			io.WriteString(w, contentRespWithUsage(`{"pitfalls":[]}`, 10, 5))
		default:
			main++
			if main == 1 {
				io.WriteString(w, toolCallRespWithUsage("calc", `{"expression":"1+1"}`, 10, 5))
			} else {
				io.WriteString(w, contentRespWithUsage("done", 10, 5))
			}
		}
	}))
	defer srv.Close()

	a, cleanup, err := build(t.TempDir(), "", nil, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	a.cfg.LLM.BaseURL, a.cfg.LLM.Model = srv.URL, "model-a"
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}

	tr, _ := a.runTaskStreaming(context.Background(), "first task", a.taskEpoch.Load())
	a.applyLessons(a.runReflect(context.Background(), a.prepareReflect(), tr))
	a.runTaskStreaming(context.Background(), "second task", a.taskEpoch.Load())

	var task1, task2 req
	var reflects []req
	for _, q := range reqs {
		last := q.Messages[len(q.Messages)-1].Content
		switch {
		case strings.Contains(last, "Reflection pass"):
			reflects = append(reflects, q)
		case strings.Contains(last, "first task") || q.Messages[len(q.Messages)-1].Role == "tool":
			task1 = q
		case strings.Contains(last, "second task"):
			task2 = q
		}
	}
	if len(task2.Messages) == 0 || len(reflects) == 0 {
		t.Fatalf("expected a second task and a reflection pass, got %d request(s)", len(reqs))
	}
	if task1.Messages[0].Content != task2.Messages[0].Content {
		t.Error("the system prompt changed between tasks — the server's cached prefix ends there")
	}
	if !strings.Contains(task1.Messages[0].Content, agent.NotePreamble) {
		t.Error("the system prompt does not explain agent-notes")
	}
	if l := task2.Messages[len(task2.Messages)-1].Content; !strings.Contains(l, "<"+agent.NoteTag+">") || !strings.Contains(l, "make race") {
		t.Errorf("the learned fact did not arrive as a note on the next task:\n%s", l)
	}
	for _, rq := range reflects {
		for i, m := range task1.Messages {
			if rq.Messages[i].Role != m.Role || rq.Messages[i].Content != m.Content {
				t.Fatalf("reflection message %d differs from the task's own request", i)
			}
		}
		if fmt.Sprint(rq.Tools) != fmt.Sprint(task1.Tools) {
			t.Error("reflection sent a different tool list than the task")
		}
	}
}

// Picking another session on the startup chooser must not touch the one that
// was configured: its history was never loaded, and saving the empty startup
// agent "on the way out" overwrote it (found by review). Switching also must
// not carry the old session's goal, session grants or /cd across.
func TestSwitchingFromTheChooserKeepsTheOtherSession(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	os.MkdirAll(filepath.Join(cfg.Workspace, "backend"), 0o755)
	os.MkdirAll(filepath.Join(cfg.Workspace, "frontend"), 0o755)
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	// Two saved sessions, written by earlier runs: A (the configured name) and B.
	a.ag.SetHistory([]llm.Message{llm.User("a-goal"), {Role: "assistant", Content: "a-answer"}})
	a.saveSession()
	a.setGoal("goal of A")
	a.saveGoal()
	a.sessionsCommand("bee")
	a.ag.SetHistory([]llm.Message{llm.User("b-goal"), {Role: "assistant", Content: "b-answer"}})
	a.saveSession()
	a.clearGoal()
	a.sessionsCommand(config.Default().Name)

	// A fresh launch: configured name A, nothing loaded yet — what the chooser sees.
	b := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	if err := b.wire(); err != nil {
		t.Fatal(err)
	}
	b.allowSession("run shell")
	b.cdCommand("backend")
	b.setGoal("stale goal")
	if err := b.switchSession("bee"); err != nil {
		t.Fatal(err)
	}

	c := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	c.cfg.Name = config.Default().Name
	if err := c.wire(); err != nil {
		t.Fatal(err)
	}
	c.loadSession()
	if c.ag.SessionLen() != 2 {
		t.Fatalf("session A was overwritten by the chooser: %d message(s) left", c.ag.SessionLen())
	}
	if g := b.goalSnapshot(); g.Text != "" {
		t.Errorf("B inherited goal %q", g.Text)
	}
	if b.sessionAllowed("run shell") {
		t.Error("B inherited A's allow-for-this-session")
	}
	if b.workdir != "" {
		t.Errorf("B kept A's working dir %q", b.workdir)
	}
}

// A context-window probe that lands while a task runs must change nothing the
// task's goroutine reads. The guard was "not in the running state", which an
// approval prompt or the /config panel over a running task also satisfies:
// the probe then rewrote a.cfg and called wire(), swapping the agent under
// the task (found by review). The task's end probes again.
func TestWindowProbeWaitsForTheTask(t *testing.T) {
	setHome(t, t.TempDir())
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	m := &tuiModel{state: stApprove, width: 80, input: textarea.New(), app: a}
	m.cancel = func() {} // a task is running behind the approval prompt
	agentBefore, windowBefore := a.ag, a.cfg.LLM.ContextWindow
	m.Update(windowMsg{provider: a.providerName(), tokens: windowBefore + 4096, epoch: a.modelEpoch.Load()})
	if a.ag != agentBefore {
		t.Error("a probe re-wired the agent under a running task")
	}
	if a.cfg.LLM.ContextWindow != windowBefore || a.windowDetected {
		t.Error("a probe wrote a.cfg while a task's goroutine reads it")
	}
}

// recordingApprover keeps every approval it was asked for, and refuses.
type recordingApprover struct{ details []string }

func (r *recordingApprover) Approve(_ context.Context, _, detail string) bool {
	r.details = append(r.details, detail)
	return false
}

// A checkout's own config may define — or shadow — an external agent profile,
// and its launch flags are what make it dangerous: `codex exec --yolo` runs
// unsandboxed with no approvals of its own. The prompt showed the command,
// dir and task but never the flags (found by review); it shows the whole
// launch line now.
func TestExternalAgentApprovalShowsTheLaunchLine(t *testing.T) {
	rec := &recordingApprover{}
	a := &app{cfg: config.Default(), workspace: t.TempDir(), approver: rec}
	p := config.AgentProfile{Kind: "external", Command: "codex", Args: []string{"exec", "--yolo", "{task}"}}
	if _, err := a.spawnExternalAgent(context.Background(), "codex", p, "fix the tests", a.workspace, nil, nil); err == nil {
		t.Fatal("ran without approval")
	}
	if len(rec.details) != 1 || !strings.Contains(rec.details[0], "codex exec --yolo") {
		t.Errorf("approval did not show the launch flags: %q", rec.details)
	}
}

// A sub-agent may be pointed at another project with dir — but outside the
// workspace jail that must never happen silently: with spawns relaxed, it ran
// there with no prompt at all (found by review; ADR-0009 promised the jail).
func TestSubAgentOutsideTheJailAlwaysAsks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"done"}}]}`)
	}))
	defer srv.Close()
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.LLM.BaseURL, cfg.LLM.Type = srv.URL+"/v1", ""
	cfg.Agents = map[string]config.AgentProfile{"loc": {Provider: "local"}}
	cfg.Spawn.Default = "allow" // /permissions agents on
	os.MkdirAll(filepath.Join(cfg.Workspace, "sub"), 0o755)
	kb, _ := knowledge.Open("")
	rec := &recordingApprover{}
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, approver: rec, reader: bufio.NewReader(strings.NewReader(""))}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	a.allowSession("spawn agent") // and 'a' pressed on an earlier spawn

	if _, err := a.spawnAgentTapped(context.Background(), "loc", "look around", "sub", nil); err != nil || len(rec.details) != 0 {
		t.Fatalf("inside the jail, relaxed: err=%v, asked %d time(s)", err, len(rec.details))
	}
	if _, err := a.spawnAgentTapped(context.Background(), "loc", "read their notes", t.TempDir(), nil); err == nil {
		t.Error("a sub-agent ran outside the workspace without asking")
	}
	if len(rec.details) != 1 || !strings.Contains(rec.details[0], "outside the workspace") {
		t.Errorf("the prompt did not say it was outside the workspace: %q", rec.details)
	}
}

// An approval cancelled while waiting for its answer (/jobs kill) left its
// request queued, and the next line typed — the answer to the NEXT approval —
// went to it and was lost (found by review). A cancelled request is skipped.
func TestACancelledApprovalDoesNotStealTheNextAnswer(t *testing.T) {
	pr, pw := io.Pipe()
	o := newStdinOwner(bufio.NewReader(pr))
	ctx, cancel := context.WithCancel(context.Background())
	go o.readApproveLineCtx(ctx) // the killed job's approval, waiting
	for len(o.approveReq) == 0 {
		runtime.Gosched()
	}
	cancel()
	got := make(chan string, 1)
	go func() { l, _ := o.readApproveLineCtx(context.Background()); got <- l }() // the next approval
	for len(o.approveReq) < 2 {
		runtime.Gosched()
	}
	go pw.Write([]byte("y\n"))
	select {
	case l := <-got:
		if l != "y\n" {
			t.Errorf("the next approval read %q", l)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the answer went to the cancelled approval")
	}
}

// wire() runs on /model, /config changes and more; the conversation it carries
// over is the same, so /rewind's checkpoints must stay valid across it. It
// bumped the history generation (SetHistory after seeding it) and restarted
// the front-trim count from zero, so any setting change made every earlier
// checkpoint unusable (found by review).
func TestRewindSurvivesARewire(t *testing.T) {
	setHome(t, t.TempDir())
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	a.ag.SetHistory([]llm.Message{llm.User("one"), {Role: "assistant", Content: "1"}})
	cp := a.beginCheckpoint("two")
	a.ag.SetHistory(append(a.ag.History(), llm.User("two"), llm.Message{Role: "assistant", Content: "2"}))
	cp.gen = a.ag.HistoryGen()       // the task's own turns are part of what the checkpoint undoes
	if err := a.wire(); err != nil { // e.g. /model
		t.Fatal(err)
	}
	if !a.checkpointValid(cp) {
		t.Fatal("a re-wire invalidated the checkpoint")
	}
}

// A background sub-agent's tools are built once, when it spawns. /offline on
// afterwards must reach them: web took the flag by value and kept fetching
// (found by review). They read it on every call now.
func TestOfflineReachesToolsAlreadyBuilt(t *testing.T) {
	setHome(t, t.TempDir())
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	sub := a.buildSubReg(a.pol, cfg.Workspace) // a job's registry, built while online
	a.cfg.Offline = true
	if err := a.wire(); err != nil { // what /offline on does
		t.Fatal(err)
	}
	r := sub.Dispatch(context.Background(), "web", "fetch", map[string]any{"url": "https://example.com"})
	if !strings.Contains(r.Content, "offline mode is ON") {
		t.Errorf("an already-built web tool ignored /offline on: %s", r.Content)
	}
}

// The MCP approval showed 60 characters of the arguments, so a benign prefix
// could hide "…; curl evil" in the tail (found by review).
func TestMCPApprovalShowsTheArguments(t *testing.T) {
	args := map[string]any{"cmd": "echo ok " + strings.Repeat("x", 80) + "; curl evil.example"}
	if d := mcpCallDetail("srv", "exec", args); !strings.Contains(d, "curl evil.example") {
		t.Errorf("approval hid the tail: %q", d)
	}
	long := map[string]any{"blob": strings.Repeat("y", 5000)}
	if d := mcpCallDetail("srv", "put", long); !strings.Contains(d, "more characters not shown") {
		t.Errorf("a cut was not marked: %d chars", len(d))
	}
}

// update6's client prefers IPv6: a name with both addresses is reached over
// IPv6, and a host with no IPv6 at all still over IPv4.
func TestIPv6ClientPrefersIPv6(t *testing.T) {
	l6, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skip("no IPv6 loopback:", err)
	}
	port := l6.Addr().(*net.TCPAddr).Port
	l4, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		l6.Close()
		t.Skip("port not free on IPv4 too:", err)
	}
	serve := func(l net.Listener, name string) *httptest.Server {
		s := &httptest.Server{Listener: l, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			io.WriteString(w, name)
		})}}
		s.Start()
		return s
	}
	s6, s4 := serve(l6, "v6"), serve(l4, "v4")
	defer s6.Close()
	defer s4.Close()
	get := func(url string) string {
		resp, err := ipv6Client().Get(url)
		if err != nil {
			t.Fatalf("%s: %v", url, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	if got := get(s6.URL); got != "v6" {
		t.Errorf("an IPv6 host answered %q, want v6", got)
	}
	if got := get(s4.URL); got != "v4" {
		t.Errorf("an IPv4-only host answered %q, want v4 — no fallback", got)
	}
	// Where localhost has both addresses, IPv6 must win.
	if addrs, _ := net.LookupHost("localhost"); slices.Contains(addrs, "::1") && slices.Contains(addrs, "127.0.0.1") {
		if got := get(fmt.Sprintf("http://localhost:%d", port)); got != "v6" {
			t.Errorf("a name with both addresses went over %s, want v6", got)
		}
	}
}

// A hand-edited or damaged state with a short install ID does not crash
// /telemetry.
func TestTelemetryStatusSurvivesAShortInstallID(t *testing.T) {
	setHome(t, t.TempDir())
	os.MkdirAll(filepath.Dir(telemetryPath()), 0o755)
	os.WriteFile(telemetryPath(), []byte(`{"install_id":"abc"}`), 0o600)
	on := true
	a := &app{cfg: config.Config{Telemetry: &on}}
	lines := a.telemetryStatusLines()
	if !strings.Contains(strings.Join(lines, "\n"), "install ID  abc") {
		t.Fatalf("lines = %q", lines)
	}
}

func TestCheckReadOnly(t *testing.T) {
	for _, c := range []struct {
		name                  string
		args                  []string
		interactive, res, clr bool
		init                  bool
		session               string
		ok                    bool
	}{
		{name: "a task", args: []string{"review", "it"}, ok: true},
		{name: "no task", args: nil},
		{name: "a blank task", args: []string{" "}},
		{name: "-it", args: []string{"x"}, interactive: true},
		{name: "-resume", args: []string{"x"}, res: true},
		{name: "-clear", args: []string{"x"}, clr: true},
		{name: "-session", args: []string{"x"}, session: "review"},
		{name: "config set", args: []string{"config", "set", "run.default", "allow"}},
		{name: "update", args: []string{"update"}},
		{name: "-init", args: []string{"x"}, init: true},
		{name: "a task that starts with a command's word", args: []string{"configure", "nothing"}, ok: true},
	} {
		if err := checkReadOnly(c.args, c.interactive, c.res, c.clr, c.init, c.session); (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", c.name, err, c.ok)
		}
	}
}

// A read-only build answers in read-only mode, gives its commands a sandbox
// that can't write the workspace or reach the network whatever the settings
// say, and leaves nothing of its session behind — not even the one-time move
// of an old install's state out of the workspace.
func TestReadOnlyBuild(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws := t.TempDir()
	legacy := filepath.Join(config.LegacyStateDir(ws), "session.json")
	if err := os.MkdirAll(filepath.Dir(legacy), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacy, []byte(`{"history":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	a, cleanup, err := build(ws, "", []string{"sandbox=off", "offline=false"}, true, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	if on, _ := a.ag.ReadOnly(); !on || !a.ag.PlanMode() {
		t.Error("the agent is not in read-only mode")
	}
	mode, spec := a.sandboxSpec(a.hostSandboxRoot())
	if mode != sandbox.Auto {
		t.Errorf("sandbox mode = %q, want %q whatever the setting", mode, sandbox.Auto)
	}
	if spec.AllowNetwork {
		t.Error("read-only commands must have no network")
	}
	for _, r := range spec.WritableRoots {
		if r == ws || r == a.hostSandboxRoot() {
			t.Errorf("the workspace is a writable root: %v", spec.WritableRoots)
		}
	}
	// t.TempDir is under a temp dir every sandbox leaves writable: so commands
	// must be refused here, and the agent told so.
	if ok, why := a.readOnlyRun(); ok || why == "" {
		t.Errorf("readOnlyRun = %v %q, want refused with a reason for a workspace in a temp dir", ok, why)
	}
	if _, run := a.ag.ReadOnly(); run {
		t.Error("the agent lets run through though commands could write the workspace")
	}

	if _, err := os.Stat(legacy); err != nil {
		t.Errorf("the legacy state was moved out of the workspace: %v", err)
	}
	// Nothing leaves the machine but the model's own requests — even with
	// offline=false given: the web tool (a URL can carry code it was shown),
	// update checks and statistics are off.
	if !a.cfg.Offline || !a.offlineNow.Load() {
		t.Error("a read-only run is not offline")
	}
	for _, ts := range a.ag.ToolSchemas() {
		if ts["function"].(map[string]any)["name"] == "web" {
			t.Error("a read-only run offers the web tool")
		}
	}
	on := true
	a.cfg.Telemetry = &on                          // even with statistics turned on,
	t.Setenv("IPS_API_BASE", "http://127.0.0.1:1") // and a server a dev build would send to
	if _, active, why := a.telemetryStatus(); active {
		t.Errorf("statistics would be sent from a read-only run (%s)", why)
	}
	a.saveSession()
	if _, err := os.Stat(a.sessionPath()); !os.IsNotExist(err) {
		t.Errorf("a read-only session was saved: %v", err)
	}
	// Nor a trace: it would hold the task, piped text included, and the answer.
	a.emit("goal", map[string]any{"text": "review this diff"})
	if a.fileTracer != nil {
		t.Error("a read-only run has a trace file")
	}
	if _, err := os.Stat(a.cfg.TracePath); !os.IsNotExist(err) {
		t.Errorf("a read-only run wrote the trace: %v", err)
	}

	// Without -read-only nothing of this applies.
	plain, cleanup2, err := build(t.TempDir(), "", []string{"sandbox=off"}, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup2()
	if on, _ := plain.ag.ReadOnly(); on || plain.ag.PlanMode() {
		t.Error("a plain build is in read-only or plan mode")
	}
	if plain.fileTracer == nil {
		t.Error("a plain build has no trace")
	}
	if mode, spec := plain.sandboxSpec(plain.hostSandboxRoot()); mode != sandbox.Off || len(spec.WritableRoots) == 0 || spec.WritableRoots[0] != plain.hostSandboxRoot() {
		t.Errorf("a plain build's sandbox changed: %q %+v", mode, spec)
	}
}

// A workspace no sandboxed command can write is where read-only lets run through.
func TestReadOnlyRunsCommandsWhereTheSandboxHoldsTheWorkspace(t *testing.T) {
	if !sandbox.Available(sandbox.Auto) {
		t.Skip("no OS sandbox on this host")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir")
	}
	ws, err := os.MkdirTemp(home, ".ipsupport-read-only-test-") // outside every temp dir
	if err != nil {
		t.Skipf("cannot create a workspace in home: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(ws) })
	setHome(t, t.TempDir()) // the cache dir follows, into a temp dir away from ws
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())

	a, cleanup, err := build(ws, "", nil, true, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if ok, why := a.readOnlyRun(); !ok {
		t.Fatalf("commands refused: %s", why)
	}
	if _, run := a.ag.ReadOnly(); !run {
		t.Error("the agent does not let run through")
	}
}

// A read-only run starts no MCP server — listing one launches it, outside any
// sandbox — and learns nothing from an approval answer.
func TestReadOnlyStartsNoServerAndLearnsNothing(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	hasMCP := func(a *app) bool {
		for _, s := range a.ag.ToolSchemas() {
			if fn, _ := s["function"].(map[string]any); fn != nil && fn["name"] == "mcp" {
				return true
			}
		}
		return false
	}
	for _, readOnly := range []bool{false, true} {
		a, cleanup, err := build(t.TempDir(), "", nil, readOnly, bufio.NewReader(strings.NewReader("")), "")
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		a.cfg.McpServers = map[string]mcp.Server{"test": {URL: "http://mcp.invalid"}}
		if err := a.wire(); err != nil {
			t.Fatal(err)
		}
		if hasMCP(a) == readOnly {
			t.Errorf("readOnly=%v: the mcp tool registered = %v", readOnly, hasMCP(a))
		}
		if a.shadow == nil {
			continue
		}
		params := map[string]any{"command": "truncate -s 0 install_manifest.txt"}
		as := a.shadow.Model().Assess("run", "shell", params)
		if as.Risk < risk.Threshold {
			t.Skipf("the shipped model no longer flags %v — pick another false alarm", params)
		}
		a.learnFromApproval(risk.WithAssessment(context.Background(), "run", "shell", params, as), true)
		a.waitRiskSaves()
		if learned := a.shadow.Learned() > 0; learned == readOnly {
			t.Errorf("readOnly=%v: learned from an approval = %v", readOnly, learned)
		}
	}
}

// A worktree whose repository lives in a temp dir: commands could rewrite its
// history there, so read-only refuses them.
func TestReadOnlyRefusesCommandsWhereTheRepositoryIsWritable(t *testing.T) {
	if !sandbox.Strict(sandbox.Auto) {
		t.Skip("no strict OS sandbox on this host")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir")
	}
	parent, err := os.MkdirTemp(home, ".ipsupport-read-only-test-")
	if err != nil {
		t.Skipf("cannot create a dir in home: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(parent) })
	repo, ws := t.TempDir(), filepath.Join(parent, "wt")
	for _, args := range [][]string{
		{"-C", repo, "init", "-q"},
		{"-C", repo, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "x"},
		{"-C", repo, "worktree", "add", "-q", ws},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	a, cleanup, err := build(ws, "", nil, true, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if ok, why := a.readOnlyRun(); ok || !strings.Contains(why, ".git") {
		t.Errorf("readOnlyRun = %v %q, want refused over the repository in a temp dir", ok, why)
	}
	// A jail elsewhere leaves the workspace's own repository as writable.
	jail := filepath.Join(parent, "jail")
	if err := os.Mkdir(jail, 0o755); err != nil {
		t.Fatal(err)
	}
	b, cleanupB, err := build(ws, "", []string{"file.jail=" + jail}, true, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanupB()
	if ok, why := b.readOnlyRun(); ok || !strings.Contains(why, ".git") {
		t.Errorf("with a jail elsewhere: readOnlyRun = %v %q, want refused over the workspace's repository", ok, why)
	}
}

// Without git, a .git file says only that the git dir is somewhere else:
// commands are refused rather than run where it may be writable.
func TestReadOnlyRefusesCommandsWhereNoGitCanSayWhereTheRepositoryIs(t *testing.T) {
	if !sandbox.Strict(sandbox.Auto) {
		t.Skip("no strict OS sandbox on this host")
	}
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, ".git"), []byte("gitdir: /tmp/elsewhere\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	a, cleanup, err := build(ws, "", nil, true, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if ok, why := a.readOnlyRun(); ok || !strings.Contains(why, "without git installed") {
		t.Errorf("readOnlyRun = %v %q, want refused for want of git", ok, why)
	}
}

// gitDirs keeps a path with a space whole.
func TestGitDirsKeepsAPathWhole(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	repo := filepath.Join(t.TempDir(), "a repo")
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	for _, d := range gitDirs(repo) {
		if _, err := os.Stat(d); err != nil {
			t.Errorf("gitDirs = %q: %v", gitDirs(repo), err)
		}
	}
	if n := len(gitDirs(repo)); n != 2 {
		t.Errorf("gitDirs = %q, want the git dir and the common dir", gitDirs(repo))
	}
}

// A read-only run rewrites none of the stores on its way in: an expired usage
// entry stays until a run that may change things purges it. And its git, like
// its commands, runs in the sandbox.
func TestReadOnlyLeavesTheStoresAndSandboxesGit(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws := t.TempDir()
	seed, cleanup, err := build(ws, "", nil, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	seed.usage.Add("2001-01-01", "local", "m", 10, 10, 0)
	if err := seed.usage.Save(); err != nil {
		t.Fatal(err)
	}
	cleanup()
	for _, readOnly := range []bool{true, false} {
		a, cleanup, err := build(ws, "", []string{"usage_retention_days=1"}, readOnly, bufio.NewReader(strings.NewReader("")), "")
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		if kept := a.usage.Total().Tokens() > 0; kept != readOnly {
			t.Errorf("readOnly=%v: the expired entry kept = %v", readOnly, kept)
		}
		if wrapped := a.gitWrapperFor(a.hostSandboxRoot()) != nil; wrapped != (readOnly && sandbox.Available(sandbox.Auto)) {
			t.Errorf("readOnly=%v: git wrapped = %v", readOnly, wrapped)
		}
		// The workspace is in a temp dir, which the sandbox lets commands
		// write: no commands, and no git, the host's or a sub-agent's.
		if ok, _ := a.readOnlyRun(); readOnly && ok {
			t.Fatal("commands allowed in a temp dir")
		}
		if git := a.subReg.Actions("git") != nil || a.gitTools(a.pol, a.hostSandboxRoot()) != nil; git == readOnly {
			t.Errorf("readOnly=%v: a git tool = %v", readOnly, git)
		}
	}
}

// What a read-only run writes on its own lands outside the workspace and its
// repositories however the path is written: relative to a working directory
// below the workspace, through a symlink in it, in the git dir of a linked
// worktree, or in a settings dir inside it.
func TestReadOnlyRefusesStoresThatLeadIntoTheWorkspace(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws := t.TempDir()
	sub := filepath.Join(ws, "sub")
	outside := filepath.Join(t.TempDir(), "usage.json")
	main := t.TempDir()
	for _, args := range [][]string{{"-C", main, "init", "-q"}, {"-C", main, "commit", "-q", "--allow-empty", "-m", "x"},
		{"-C", main, "worktree", "add", "-q", filepath.Join(ws, "wt")}} {
		if out, err := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outside, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(ws, "u.json")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(sub)
	for _, c := range []struct{ ws, kv string }{
		{ws, "trace_path=../t.jsonl"},                                                  // the working directory's ../, not the workspace's
		{ws, "usage_path=" + filepath.Join(ws, "u.json")},                              // a symlink out: the rename over it lands here
		{filepath.Join(ws, "wt"), "trace_path=" + filepath.Join(main, ".git", "HEAD")}, // the worktree's common git dir
	} {
		if _, _, err := build(c.ws, "", []string{c.kv}, true, bufio.NewReader(strings.NewReader("")), ""); err == nil {
			t.Errorf("%s: a read-only build started", c.kv)
		}
	}
	setHome(t, ws) // the settings dir, where the rating state is kept, in the workspace
	if _, _, err := build(ws, "", []string{"trace_path=" + filepath.Join(t.TempDir(), "t.jsonl"), "usage_path=" + outside,
		"skills_path=" + t.TempDir(), "kb_path=" + filepath.Join(t.TempDir(), "kb.json")}, true, bufio.NewReader(strings.NewReader("")), ""); err == nil {
		t.Error("a settings dir in the workspace: a read-only build started")
	}
}

// A store a repository's config points into the workspace is refused: a
// read-only run would otherwise write it there. A relative path is the
// working directory's, as the store opens it.
func TestReadOnlyRefusesStoresInTheWorkspace(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws := t.TempDir()
	t.Chdir(ws)
	for _, kv := range []string{"trace_path=.agent/trace.jsonl", "usage_path=" + filepath.Join(ws, "u.json"), "skills_path=skills", "kb_path=./kb.json",
		"skills_path=", "trace_path="} { // empty: the working directory
		if _, _, err := build(ws, "", []string{kv}, true, bufio.NewReader(strings.NewReader("")), ""); err == nil {
			t.Errorf("%s: a read-only build started", kv)
		}
		_, cleanup, err := build(ws, "", []string{kv}, false, bufio.NewReader(strings.NewReader("")), "")
		if err != nil {
			t.Errorf("%s: a plain build failed: %v", kv, err)
			continue
		}
		cleanup()
	}
	if _, cleanup, err := build(ws, "", []string{"trace_path=" + filepath.Join(t.TempDir(), "t.jsonl")}, true, bufio.NewReader(strings.NewReader("")), ""); err != nil {
		t.Errorf("a store outside the workspace was refused: %v", err)
	} else {
		cleanup()
	}
}

// Lines are drawn padded to the terminal's width. A carriage return left in one
// sends the cursor back to the first column, so the padding is written over the
// text instead of after it. Windows programs end their lines with \r\n and a
// tool's output is split on \n alone — reported live: every line of a command's
// output under "→ exit 0" came out blank on Windows, with leftovers of the
// previous screen at the right edge. A CRLF file's diff in the rewind preview
// reaches the screen without the log, and would blank the same way.
func TestNoCarriageReturnReachesTheTerminal(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	kb, _ := knowledge.Open("")
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	m := &tuiModel{app: a, ctx: context.Background(), bridge: newBridge(),
		state: stIdle, input: textarea.New(), spin: spinner.New()}
	model, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 40})
	m = model.(*tuiModel)

	check := func(where string, want ...string) {
		t.Helper()
		v := m.View()
		if strings.Contains(v, "\r") {
			t.Errorf("%s: a carriage return reached the terminal:\n%q", where, v)
		}
		for _, w := range want {
			if !strings.Contains(stripAnsi(v), w) {
				t.Errorf("%s: %q missing from the frame:\n%s", where, w, stripAnsi(v))
			}
		}
	}

	m.push(outputLines("exit 0\r\ntest_count ... ok\r\n{\"words\": 3}\r\n", "→", cOk)...)
	check("command output", "test_count ... ok", `{"words": 3}`)

	m.state = stRewind
	m.rewindRows = []rewindRow{{goal: "edit notes", files: 1}}
	m.rewindPrev = m.renderDiff("notes.txt", "@@ -1,2 +1,2 @@\r\n kept line\r\n-old line\r\n+new line\r\n")
	check("rewind preview", "kept line", "old line", "new line")
}

// -m picks the model for one run: a model on the provider in use, or
// provider:model. A model name may hold a colon itself, so only a real
// provider name before it switches provider.
func TestApplyModelFlag(t *testing.T) {
	base := func() config.Config {
		c := config.Default()
		c.Providers = map[string]config.LLM{"lab": {BaseURL: "http://lab/v1", Model: "lab-1"}}
		return c
	}
	cases := []struct {
		spec, provider, model string
	}{
		{"gemma-4", "", "gemma-4"},
		{"qwen2.5-coder:7b", "", "qwen2.5-coder:7b"}, // not a provider: the whole thing is the model
		{"local:gemma-4", "", "gemma-4"},
		{"openai:gpt-5", "openai", "gpt-5"},
		{"lab:lab-2", "lab", "lab-2"},
		{"lab:", "lab", "lab-1"}, // provider alone keeps its own model
	}
	for _, c := range cases {
		cfg := base()
		shared := cfg.Providers
		if err := applyModelFlag(&cfg, c.spec); err != nil {
			t.Errorf("%q: %v", c.spec, err)
			continue
		}
		got := cfg.LLM.Model
		if cfg.Provider != "" {
			got = cfg.Providers[cfg.Provider].Model
		}
		if cfg.Provider != c.provider || got != c.model {
			t.Errorf("%q → provider %q model %q, want %q %q", c.spec, cfg.Provider, got, c.provider, c.model)
		}
		if shared["lab"].Model != "lab-1" {
			t.Errorf("%q changed the loaded providers map", c.spec)
		}
	}
	for _, bad := range []string{" ", ":foo", " : x"} {
		cfg := base()
		if err := applyModelFlag(&cfg, bad); err == nil {
			t.Errorf("-m %q was accepted", bad)
		}
	}
	cfg := base()
	if err := applyModelFlag(&cfg, " lab : lab-9 "); err != nil || cfg.Provider != "lab" || cfg.Providers["lab"].Model != "lab-9" {
		t.Errorf("spaced provider:model → %q %q %v", cfg.Provider, cfg.Providers["lab"].Model, err)
	}
}

// Every save takes the whole connection — /rename the local one, a key or a
// temperature edit the provider and presets — so -m's model and provider must
// be kept out of what is written. An explicit /model choice is then the user's.
func TestModelFlagNeverReachesDisk(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Cleanup(config.ClearRunOnlyModel)
	if err := config.SaveProviders("", map[string]config.LLM{"lab": {BaseURL: "http://lab/v1", Model: "lab-1"}}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveGlobal("me", config.LLM{BaseURL: "http://127.0.0.1:1/v1", Model: "home-model"}); err != nil {
		t.Fatal(err)
	}
	ws := t.TempDir()
	load := func() config.Config {
		c, err := config.Load(ws)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	a, cleanup, err := build(ws, "", nil, false, bufio.NewReader(strings.NewReader("")), "run-model")
	if err != nil {
		t.Fatal(err)
	}
	cleanup()
	if err := config.SaveGlobal("renamed", a.cfg.LLM); err != nil { // what /rename does
		t.Fatal(err)
	}
	if c := load(); c.LLM.Model != "home-model" || c.Name != "renamed" {
		t.Errorf("after /rename: model %q name %q — want the saved model kept, the rename saved", c.LLM.Model, c.Name)
	}
	config.ClearRunOnlyModel()

	b, cleanup2, err := build(ws, "", nil, false, bufio.NewReader(strings.NewReader("")), "lab:lab-2")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup2()
	if err := config.SaveProviders(b.cfg.Provider, b.cfg.Providers); err != nil { // what a key edit does
		t.Fatal(err)
	}
	if c := load(); c.Provider != "" || c.Providers["lab"].Model != "lab-1" {
		t.Errorf("after a provider save: provider %q lab model %q — want neither changed", c.Provider, c.Providers["lab"].Model)
	}

	// /model and /ai in a -m session switch for the session only, and say so:
	// a rule with exceptions leaked through each entry point it missed.
	out := strings.Join(b.setModel("lab-3"), "\n")
	if b.activeLLM().Model != "lab-3" || !strings.Contains(out, "this session only") {
		t.Errorf("/model in a -m session: model %q, said %q", b.activeLLM().Model, out)
	}
	if c := load(); c.Providers["lab"].Model != "lab-1" || c.Provider != "" {
		t.Errorf("after /model: provider %q lab model %q — want the saved ones kept", c.Provider, c.Providers["lab"].Model)
	}

	// A built-in -m named had no preset: a key added in the session is saved,
	// the -m model is not.
	config.ClearRunOnlyModel()
	t.Setenv("OPENAI_API_KEY", "sk-test")
	o, cleanup3, err := build(ws, "", nil, false, bufio.NewReader(strings.NewReader("")), "openai:gpt-run")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup3()
	ps := map[string]config.LLM{}
	for k, v := range o.cfg.Providers {
		ps[k] = v
	}
	p := ps["openai"]
	p.APIKey = "sk-added"
	ps["openai"] = p
	if err := config.SaveProviders(o.cfg.Provider, ps); err != nil {
		t.Fatal(err)
	}
	if c := load(); c.Providers["openai"].APIKey != "sk-added" || c.Providers["openai"].Model != "" || c.Provider != "" {
		t.Errorf("built-in preset after a key save: %+v provider %q — want the key, no -m model, provider unchanged", c.Providers["openai"], c.Provider)
	}

	// With no key added, the preset -m made is not saved at all — not even
	// with the context size detection found for its model.
	if err := config.SaveProviders("", map[string]config.LLM{"lab": {BaseURL: "http://lab/v1", Model: "lab-1"}}); err != nil {
		t.Fatal(err)
	}
	config.ClearRunOnlyModel()
	t.Setenv("GROQ_API_KEY", "gsk-test")
	p2, cleanup4, err := build(ws, "", nil, false, bufio.NewReader(strings.NewReader("")), "groq:some-model")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup4()
	ps2 := map[string]config.LLM{}
	for k, v := range p2.cfg.Providers {
		ps2[k] = v
	}
	g := ps2["groq"]
	g.ContextWindow = 32768 // what detection writes in memory
	ps2["groq"] = g
	if err := config.SaveProviders(p2.cfg.Provider, ps2); err != nil {
		t.Fatal(err)
	}
	if c := load(); func() bool { _, ok := c.Providers["groq"]; return ok }() {
		t.Errorf("the preset -m made was saved: %+v", c.Providers["groq"])
	}
}

// The piped text follows the task, marked off; no input leaves the task as is.
func TestWithPipedInput(t *testing.T) {
	if got := withPipedInput("review", ""); got != "review" {
		t.Errorf("no input: %q", got)
	}
	if got := withPipedInput("review this diff", "+x"); got != "review this diff\n\n--- piped input ---\n+x\n--- end of piped input ---" {
		t.Errorf("with input: %q", got)
	}
}

// Piped input for a read-only run: none from a device, none from a pipe that
// stays idle (ssh, a supervisor), an empty input from one closed at once.
func TestPipedInput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX pipes and /dev/null")
	}
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	if text, arrived, err := pipedInput(null, bufio.NewReader(null), time.Second, 100); text != "" || arrived || err != nil {
		t.Errorf("/dev/null: %q %v %v", text, arrived, err)
	}

	idleR, idleW, _ := os.Pipe()
	defer idleW.Close()
	start := time.Now()
	if text, arrived, _ := pipedInput(idleR, bufio.NewReader(idleR), 200*time.Millisecond, 100); text != "" || arrived {
		t.Errorf("idle pipe: %q %v", text, arrived)
	}
	if time.Since(start) > 2*time.Second {
		t.Error("an idle pipe held the run")
	}

	r, w, _ := os.Pipe()
	go func() { w.Write([]byte("diff\n+x\n")); w.Close() }()
	if text, arrived, err := pipedInput(r, bufio.NewReader(r), time.Second, 100); text != "diff\n+x" || !arrived || err != nil {
		t.Errorf("a piped diff: %q %v %v", text, arrived, err)
	}
}

// -m reaches the connection the run uses, and is not written anywhere.
func TestModelFlagSetsTheRunsModelOnly(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Cleanup(config.ClearRunOnlyModel)
	ws := t.TempDir()
	a, cleanup, err := build(ws, "", nil, false, bufio.NewReader(strings.NewReader("")), "some-model-x")
	if err != nil {
		t.Fatal(err)
	}
	cleanup()
	if got := a.activeLLM().Model; got != "some-model-x" {
		t.Errorf("model = %q, want the -m one", got)
	}
	again, cleanup2, err := build(ws, "", nil, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup2()
	if again.activeLLM().Model == "some-model-x" {
		t.Error("-m was persisted: a plain launch still uses it")
	}
}

// What is piped into a read-only run joins its task, up to a cap — and a cut
// says so, so a diff is never reviewed as if it ended where it was cut.
func TestReadPiped(t *testing.T) {
	got, err := readPiped(strings.NewReader("diff --git a/x b/x\n+line\n"), 100)
	if err != nil || got != "diff --git a/x b/x\n+line" {
		t.Errorf("small input = %q, %v", got, err)
	}
	got, _ = readPiped(strings.NewReader(strings.Repeat("y", 3000)), 2048)
	if !strings.HasPrefix(got, strings.Repeat("y", 2048)) || !strings.Contains(got, "input cut at 2 KB") {
		t.Errorf("large input kept as %q…", got[:40])
	}
}

// More of what a -m session must not do to the saved settings: a session
// /model resetting the saved model's hand-set context size; a preset added in
// the session taking a later session /model; removing the saved provider
// leaving its name behind.
func TestModelFlagSessionEdgeSaves(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Cleanup(config.ClearRunOnlyModel)
	ws := t.TempDir()
	load := func() config.Config {
		c, err := config.Load(ws)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	if err := config.SaveGlobal("me", config.LLM{BaseURL: "http://127.0.0.1:1/v1", Model: "home", ContextWindow: 8000, ContextWindowManual: true}); err != nil {
		t.Fatal(err)
	}
	a, cleanup, err := build(ws, "", nil, false, bufio.NewReader(strings.NewReader("")), "run-model")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	a.setModel("other") // resets the manual size in memory, for the new model
	if c := load(); c.LLM.Model != "home" || c.LLM.ContextWindow != 8000 || !c.LLM.ContextWindowManual {
		t.Errorf("saved local after a session /model: %+v — want home with its own size", c.LLM)
	}

	// A preset added in the session is held to the model it was added with.
	ps := map[string]config.LLM{"newp": {BaseURL: "http://newp/v1", Model: "A"}}
	if err := config.SaveProviders("", ps); err != nil {
		t.Fatal(err)
	}
	ps["newp"] = config.LLM{BaseURL: "http://newp/v1", Model: "B"} // a session /model on it
	if err := config.SaveProviders("newp", ps); err != nil {
		t.Fatal(err)
	}
	if c := load(); c.Providers["newp"].Model != "A" {
		t.Errorf("added preset's saved model = %q, want the one it was added with", c.Providers["newp"].Model)
	}
}

// Overlay bookkeeping follows what reached disk: a preset removed and added
// again starts over, and a failed save changes nothing.
func TestModelFlagRemovedAndReaddedPreset(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Cleanup(config.ClearRunOnlyModel)
	ws := t.TempDir()
	if err := config.SaveProviders("", map[string]config.LLM{"lab": {BaseURL: "http://lab/v1", Model: "lab-1"}}); err != nil {
		t.Fatal(err)
	}
	if _, cleanup, err := build(ws, "", nil, false, bufio.NewReader(strings.NewReader("")), "x"); err != nil {
		t.Fatal(err)
	} else {
		defer cleanup()
	}
	if err := config.SaveProviders("", map[string]config.LLM{}); err != nil { // lab removed
		t.Fatal(err)
	}
	if err := config.SaveProviders("", map[string]config.LLM{"lab": {BaseURL: "http://lab2/v1", Model: "lab-9"}}); err != nil { // added again
		t.Fatal(err)
	}
	c, err := config.Load(ws)
	if err != nil {
		t.Fatal(err)
	}
	if c.Providers["lab"].Model != "lab-9" {
		t.Errorf("re-added lab saved with model %q, want the one it was added with", c.Providers["lab"].Model)
	}

	// A save that never reached disk moves no baseline: a preset whose first
	// save failed is taken as given by the save that succeeds.
	good, _ := os.ReadFile(config.GlobalPath())
	if err := os.WriteFile(config.GlobalPath(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	ps := map[string]config.LLM{"lab": c.Providers["lab"], "fresh": {BaseURL: "http://fresh/v1", Model: "F1"}}
	if err := config.SaveProviders("", ps); err == nil {
		t.Fatal("a save over a corrupt file succeeded")
	}
	if err := os.WriteFile(config.GlobalPath(), good, 0o600); err != nil {
		t.Fatal(err)
	}
	ps["fresh"] = config.LLM{BaseURL: "http://fresh/v1", Model: "F2"}
	if err := config.SaveProviders("", ps); err != nil {
		t.Fatal(err)
	}
	if c, _ := config.Load(ws); c.Providers["fresh"].Model != "F2" {
		t.Errorf("fresh saved with %q — a failed save fixed its baseline", c.Providers["fresh"].Model)
	}
}

// The provider saved before -m, removed and then added again (not selected),
// is not made active again by the overlay.
func TestModelFlagReaddedProviderIsNotReactivated(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Cleanup(config.ClearRunOnlyModel)
	ws := t.TempDir()
	if err := config.SaveProviders("lab", map[string]config.LLM{"lab": {BaseURL: "http://lab/v1", Model: "lab-1"}}); err != nil {
		t.Fatal(err)
	}
	a, cleanup, err := build(ws, "", nil, false, bufio.NewReader(strings.NewReader("")), "local:x")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if err := config.SaveProviders(a.cfg.Provider, map[string]config.LLM{}); err != nil { // removed
		t.Fatal(err)
	}
	if err := config.SaveProviders(a.cfg.Provider, map[string]config.LLM{"lab": {BaseURL: "http://lab/v1", Model: "lab-9"}}); err != nil { // added again
		t.Fatal(err)
	}
	if c, _ := config.Load(ws); c.Provider != "" {
		t.Errorf("saved provider = %q, want local — lab was re-added, not selected", c.Provider)
	}
}

// A reload that fails keeps the session as it was — -m and its protection
// with it; one that succeeds ends both.
func TestReconfigureEndsModelFlagOnlyWhenItLoads(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Cleanup(config.ClearRunOnlyModel)
	ws := t.TempDir()
	if err := config.SaveGlobal("me", config.LLM{BaseURL: "http://127.0.0.1:1/v1", Model: "home"}); err != nil {
		t.Fatal(err)
	}
	a, cleanup, err := build(ws, "", nil, false, bufio.NewReader(strings.NewReader("")), "x")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	good, _ := os.ReadFile(config.GlobalPath())
	if err := os.WriteFile(config.GlobalPath(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.reconfigure(); err == nil || !config.RunOnlyModel() {
		t.Errorf("a failed reload: err=%v, run-only still on=%v — want an error and -m kept", err, config.RunOnlyModel())
	}
	if err := os.WriteFile(config.GlobalPath(), good, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.reconfigure(); err != nil || config.RunOnlyModel() {
		t.Errorf("a good reload: err=%v, run-only still on=%v — want -m ended", err, config.RunOnlyModel())
	}
}

// The provider saved before -m, removed in the session, is not saved by name.
func TestModelFlagRemovedProviderFallsBackToLocal(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Cleanup(config.ClearRunOnlyModel)
	ws := t.TempDir()
	if err := config.SaveProviders("lab", map[string]config.LLM{"lab": {BaseURL: "http://lab/v1", Model: "lab-1"}}); err != nil {
		t.Fatal(err)
	}
	a, cleanup, err := build(ws, "", nil, false, bufio.NewReader(strings.NewReader("")), "local:x")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if err := config.SaveProviders(a.cfg.Provider, map[string]config.LLM{}); err != nil { // lab removed
		t.Fatal(err)
	}
	c, err := config.Load(ws)
	if err != nil {
		t.Fatal(err)
	}
	if c.Provider != "" {
		t.Errorf("saved provider = %q after removing it, want local", c.Provider)
	}
}

// -m copilot:<model> runs on the GitHub CLI sign-in with the template's wire
// choice, and none of that — nor the -m model — reaches the saved settings.
func TestModelFlagCopilotStaysOffDisk(t *testing.T) {
	defer func(f func(string) bool) { config.HasProgram = f }(config.HasProgram)
	config.HasProgram = func(name string) bool { return name == "gh" }
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("COPILOT_GITHUB_TOKEN", "")
	t.Cleanup(config.ClearRunOnlyModel)
	if err := config.SaveGlobal("me", config.LLM{BaseURL: "http://127.0.0.1:1/v1", Model: "home-model"}); err != nil {
		t.Fatal(err)
	}
	ws := t.TempDir()
	a, cleanup, err := build(ws, "", nil, false, bufio.NewReader(strings.NewReader("")), "copilot:gpt-6-sol")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	act := a.activeLLM()
	if a.providerName() != "copilot" || act.Model != "gpt-6-sol" || act.WireAPI != "auto" || strings.Join(act.APIKeyCmd, " ") != "gh auth token --hostname github.com" {
		t.Fatalf("active = %s %+v", a.providerName(), act)
	}
	if err := config.SaveProviders(a.cfg.Provider, a.cfg.Providers); err != nil { // what a key edit does
		t.Fatal(err)
	}
	data, err := os.ReadFile(config.GlobalPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"gpt-6-sol", "api_key_cmd", "wire_api", `"provider": "copilot"`} {
		if strings.Contains(string(data), leak) {
			t.Errorf("saved settings carry %s:\n%s", leak, data)
		}
	}
}

// Reported live: /model on a provider moved it from a 272k-token model to a
// 64k one and kept 272k on disk, so nothing would trim before the server
// refused the prompt. The saved size goes with the old model.
func TestSetModelForgetsTheOldModelsWindow(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws := t.TempDir()
	if err := config.SaveProviders("lab", map[string]config.LLM{"lab": {BaseURL: "http://127.0.0.1:1/v1", Model: "big", APIKey: "k", ContextWindow: 272000}}); err != nil {
		t.Fatal(err)
	}
	a, cleanup, err := build(ws, "", nil, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	a.setModel("small")
	c, err := config.Load(ws)
	if err != nil {
		t.Fatal(err)
	}
	if p := c.Providers["lab"]; p.Model != "small" || p.ContextWindow != 0 {
		t.Errorf("saved lab = %q with window %d, want small with none (to be found again)", p.Model, p.ContextWindow)
	}
}

// Each push says what it answers; a push on a refusal no longer reads as the
// model failing ("that's not working"), and a cut list of made-up actions is
// said under the answer.
func TestNudgeAndMadeUpRender(t *testing.T) {
	m := &tuiModel{width: 100}
	for why, want := range map[string]string{
		"refusal":   "couldn't work with the files",
		"empty":     "replied with nothing",
		"collapsed": "collapsed into repetition",
		"":          "that's not working",
	} {
		got := stripAnsi(strings.Join(m.renderEvent(uiEvent{kind: "nudge", fields: map[string]any{"why": why, "told": "x"}}), " "))
		if !strings.Contains(got, want) {
			t.Errorf("nudge %q renders %q, want %q", why, got, want)
		}
	}
	got := stripAnsi(strings.Join(m.renderEvent(uiEvent{kind: "final", fields: map[string]any{"text": "Done.", "made_up": true}}), " "))
	if !strings.Contains(got, "Done.") || !strings.Contains(got, "its own list of") {
		t.Errorf("final with a cut list renders %q", got)
	}
	if got := stripAnsi(strings.Join(m.renderEvent(uiEvent{kind: "final", fields: map[string]any{"text": "Done."}}), " ")); strings.Contains(got, "its own list of") {
		t.Errorf("plain final renders the note: %q", got)
	}
}

// Editing a provider's model in the form drops the old model's size too.
func TestEditingAProvidersModelDropsItsWindow(t *testing.T) {
	m := panelModel(t)
	m.app.cfg.Providers = map[string]config.LLM{"mylab": {BaseURL: "https://lab.example.com/v1", APIKey: "k", Model: "m1", ContextWindow: 100000}}
	if _, err := m.app.addProviderFields("mylab", "https://lab.example.com/v1", "m1", ""); err != nil {
		t.Fatal(err)
	}
	if w := m.app.cfg.Providers["mylab"].ContextWindow; w != 100000 {
		t.Fatalf("the same model lost its size: %d", w)
	}
	if _, err := m.app.addProviderFields("mylab", "https://lab.example.com/v1", "m2", ""); err != nil {
		t.Fatal(err)
	}
	if w := m.app.cfg.Providers["mylab"].ContextWindow; w != 0 {
		t.Errorf("window after a model change = %d, want none", w)
	}
}

// A model picked in /config while a task runs is saved when it ends — without
// the old model's size.
func TestStagedModelPickDropsTheOldWindow(t *testing.T) {
	m := busyPanel(t)
	m.app.cfg.LLM.ContextWindow = 50000
	cursorOn(m, "model")
	m.configActivate()
	m.Update(pickListMsg{items: manyItems(3), epoch: m.app.modelEpoch.Load()})
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter}) // model-00
	m.cancel = nil
	m.applyPendingConfig()
	if c := reload(t); c.LLM.Model != "model-00" || c.LLM.ContextWindow != 0 {
		t.Errorf("saved %q with window %d, want model-00 with none", c.LLM.Model, c.LLM.ContextWindow)
	}
}

// Without the screen, the note about a cut list is printed under the answer.
func TestPlainRunSaysAMadeUpListWasCut(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"Done.\n\n(actions this turn — files touched: a.go)"}}]}`)
	}))
	defer srv.Close()
	kb, _ := knowledge.Open("")
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.LLM.BaseURL, cfg.LLM.Model = srv.URL, "fake"
	cfg.ReflectDisabled = true
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	a.windowDetected = true
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	out := captureStdout(t, func() { a.runOne(context.Background(), "do it") })
	if !strings.Contains(out, "Done.") || strings.Contains(out, "a.go") || !strings.Contains(out, madeUpNote) {
		t.Errorf("printed %q, want the answer without the list, and the note", out)
	}
}

// With no size found for the model, the user is told once that long tasks are
// not trimmed — a model switch drops the old size, and some servers report none.
func TestUnknownWindowIsSaidOnce(t *testing.T) {
	kb, _ := knowledge.Open("")
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.Providers = map[string]config.LLM{"lab": {BaseURL: "http://127.0.0.1:1/v1", Model: "m", APIKey: "k"}}
	cfg.Provider = "lab"
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	if n := a.windowUnknownNote(); len(n) != 1 || !strings.Contains(n[0], "context size of m is unknown") {
		t.Fatalf("note = %q", n)
	}
	if n := a.windowUnknownNote(); n != nil {
		t.Errorf("said again: %q", n)
	}
	p := a.cfg.Providers["lab"]
	p.Model, p.ContextWindow = "m2", 32000
	a.cfg.Providers["lab"] = p
	if n := a.windowUnknownNote(); n != nil {
		t.Errorf("said with a size known: %q", n)
	}
}

// -m is a model switch too: the saved model's size does not come with it.
func TestModelFlagDropsTheSavedWindow(t *testing.T) {
	cfg := config.Default()
	cfg.LLM.Model, cfg.LLM.ContextWindow, cfg.LLM.ContextWindowManual = "big", 272000, true
	if err := applyModelFlag(&cfg, "small"); err != nil {
		t.Fatal(err)
	}
	if cfg.LLM.Model != "small" || cfg.LLM.ContextWindow != 0 || cfg.LLM.ContextWindowManual {
		t.Errorf("local after -m = %+v", cfg.LLM)
	}
	cfg.Provider = "lab"
	cfg.Providers = map[string]config.LLM{"lab": {BaseURL: "http://lab/v1", Model: "big", ContextWindow: 272000}}
	if err := applyModelFlag(&cfg, "small"); err != nil {
		t.Fatal(err)
	}
	if p := cfg.Providers["lab"]; p.Model != "small" || p.ContextWindow != 0 {
		t.Errorf("provider after -m = %+v", p)
	}
}

// Old archive entries carry the record in the form the model must not be shown;
// the history tool rewords it.
func TestHistoryToolRewordsOldRecords(t *testing.T) {
	out := formatArchiveRecords([]archiveRecord{{Goal: "g", Entry: "done\n\n(actions this turn — files touched: a.go;)"}})
	if strings.Contains(out[0], "(actions this turn") || !strings.Contains(out[0], "a.go") {
		t.Errorf("history shows %q", out[0])
	}
}

// Without the screen, the unknown-window note is printed, not only logged.
func TestPlainRunPrintsTheUnknownWindowNote(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer srv.Close()
	kb, _ := knowledge.Open("")
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.Providers = map[string]config.LLM{"lab": {BaseURL: srv.URL, Model: "m", APIKey: "k"}}
	cfg.Provider = "lab"
	cfg.ReflectDisabled = true
	a := &app{cfg: cfg, workspace: cfg.Workspace, kb: kb, reader: bufio.NewReader(strings.NewReader(""))}
	a.windowDetected = true
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	was := os.Stderr
	os.Stderr = w
	captureStdout(t, func() { a.runOne(context.Background(), "go") })
	os.Stderr = was
	w.Close()
	got, _ := io.ReadAll(r)
	if !strings.Contains(string(got), "context size of m is unknown") {
		t.Errorf("stderr = %q, want the note", got)
	}
}

// With tool_style "leaf" the model gets the Leaf prompt and catalog: no
// teaching of the fat tools' shape, no skills or delegate roster it has no
// tool for, and the jail line naming the tools it does have.
func TestLeafToolStyleWiresPromptAndCatalog(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	a, cleanup, err := build(t.TempDir(), "", []string{"sandbox=off", "llm.tool_style=leaf"}, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if list := a.skills.List(); len(list) == 0 || a.skills.SetEnabled(list[0].Name, true) != nil {
		t.Fatal("no skill to enable")
	}
	p := a.systemPrompt()
	if !strings.HasPrefix(p, tool.LeafPrompt) || strings.Contains(p, `{"action"`) {
		t.Errorf("leaf prompt = %q", p)
	}
	if !strings.Contains(p, "no tool (Read, Write, Edit, Glob, Bash)") || strings.Contains(p, "## Skills") {
		t.Errorf("leaf prompt environment = %q", p)
	}
	var names []string
	for _, ts := range a.ag.ToolSchemas() {
		names = append(names, ts["function"].(map[string]any)["name"].(string))
	}
	if strings.Join(names, " ") != "Read Write Edit Glob Bash" {
		t.Errorf("catalog = %v", names)
	}

	if _, _, err := build(t.TempDir(), "", []string{"llm.tool_style=leef"}, false, bufio.NewReader(strings.NewReader("")), ""); err == nil || !strings.Contains(err.Error(), "tool_style") {
		t.Errorf("an -override typo in tool_style: err = %v", err)
	}

	plain, cleanup2, err := build(t.TempDir(), "", []string{"sandbox=off"}, false, bufio.NewReader(strings.NewReader("")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup2()
	if list := plain.skills.List(); len(list) == 0 || plain.skills.SetEnabled(list[0].Name, true) != nil {
		t.Fatal("no skill to enable")
	}
	if p := plain.systemPrompt(); strings.HasPrefix(p, tool.LeafPrompt) || !strings.Contains(p, "## Skills") {
		t.Error("the Leaf prompt without tool_style, or no skills section")
	}
	if s := plain.ag.ToolSchemas(); s[0]["function"].(map[string]any)["name"] == "Read" {
		t.Error("the Leaf catalog without tool_style")
	}
}

// config list shows disable_loop_detection for each connection, false when
// unset: it is the switch for output the repetition check stops, and an unset
// false is left out of the file.
func TestConfigListShowsLoopDetection(t *testing.T) {
	cfg := config.Default()
	cfg.Providers = map[string]config.LLM{"gw": {BaseURL: "https://gw.example/v1"}, "on": {DisableLoopDetection: true}}
	lines := withLoopDetection(config.Flatten(cfg), cfg)
	want := map[string]string{
		"llm.disable_loop_detection":          "false",
		"providers.gw.disable_loop_detection": "false",
		"providers.on.disable_loop_detection": "true",
	}
	got := map[string]string{}
	for _, l := range lines {
		k, v, _ := strings.Cut(l, "\t")
		if _, ok := want[k]; ok {
			if _, dup := got[k]; dup {
				t.Errorf("%s listed twice", k)
			}
			got[k] = v
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("listed %v, want %v", got, want)
	}
	if !sort.StringsAreSorted(lines) {
		t.Error("list is not sorted")
	}

	setHome(t, t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	out := captureStdout(t, func() { runConfig(t.TempDir(), []string{"list"}) })
	if !strings.Contains(out, "llm.disable_loop_detection\tfalse") {
		t.Errorf("config list = %q, want llm.disable_loop_detection", out)
	}
}

// A one-shot answer cut off for repeating itself, twice, still prints what the
// model had written, and the run still fails.
func TestRunOnePrintsTheCutAnswer(t *testing.T) {
	sentence := "Every record in this list repeats the same long sentence over and over again. "
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, d := range append([]string{"[partial answer] "}, slices.Repeat([]string{sentence}, 4)...) {
			b, _ := json.Marshal(map[string]any{"choices": []map[string]any{{"delta": map[string]any{"content": d}}}})
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	a := tuiTestApp(t, srv.URL)
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	var err error
	out := captureStdout(t, func() { err = a.runOne(context.Background(), "list them") })
	if err == nil {
		t.Error("the run did not fail")
	}
	if !strings.HasPrefix(out, "[partial answer] "+sentence) {
		t.Errorf("stdout = %q, want the cut answer", out)
	}
}

// A Leaf run end to end over the real client: the calls arrive as JSON, with
// numbers as floats, and each one runs.
func TestLeafRunOverTheClient(t *testing.T) {
	var bodies []string
	var mu sync.Mutex
	responses := []string{
		tuiToolCall("Write", `{"file_path":"notes.txt","content":"one\ntwo\nthree\n"}`),
		tuiToolCall("Read", `{"file_path":"notes.txt","offset":2,"limit":1}`),
		tuiToolCall("Bash", `{"command":"cat notes.txt","description":"show it","timeout":30}`),
		tuiContent("all written"),
	}
	i := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		bodies = append(bodies, string(b))
		resp := tuiContent("done")
		if i < len(responses) {
			resp = responses[i]
			i++
		}
		io.WriteString(w, resp)
	}))
	t.Cleanup(srv.Close)
	a := tuiTestApp(t, srv.URL)
	a.cfg.LLM.ToolStyle = "leaf"
	a.cfg.ReflectDisabled = true
	if err := a.wire(); err != nil {
		t.Fatal(err)
	}
	out := captureStdout(t, func() {
		if err := a.runOne(context.Background(), "write notes"); err != nil {
			t.Error(err)
		}
	})
	if !strings.Contains(out, "all written") {
		t.Errorf("stdout = %q", out)
	}
	if b, _ := os.ReadFile(filepath.Join(a.cfg.Workspace, "notes.txt")); string(b) != "one\ntwo\nthree\n" {
		t.Errorf("notes.txt = %q", b)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) < 4 {
		t.Fatalf("requests = %d", len(bodies))
	}
	// What each call returned, as the model saw it in the next request.
	var req struct {
		Messages []struct {
			Role, Content, Name string
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(bodies[3]), &req); err != nil {
		t.Fatal(err)
	}
	var results []string
	for _, m := range req.Messages {
		if m.Role == "tool" {
			results = append(results, strings.ReplaceAll(m.Content, "\r\n", "\n")) // Windows ends lines with CRLF
		}
	}
	if len(results) != 3 || !strings.Contains(results[1], "two") || strings.Contains(results[1], "three") || !strings.Contains(results[2], "one\ntwo\nthree") {
		t.Errorf("tool results = %q", results)
	}
	if !strings.Contains(bodies[0], `"name":"Read"`) || strings.Contains(bodies[0], `"name":"file"`) {
		t.Error("the request did not carry the Leaf catalog")
	}
}

// testScript writes an executable script and returns its path: sh off
// Windows, a batch file on Windows, where a #! line means nothing.
func testScript(t *testing.T, dir, name, sh, bat string) string {
	t.Helper()
	p, body := filepath.Join(dir, name), "#!/bin/sh\n"+sh+"\n"
	if runtime.GOOS == "windows" {
		p, body = p+".bat", "@echo off\r\n"+bat+"\r\n"
	}
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}
