package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/alecthomas/chroma/v2/formatters"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/alecthomas/chroma/v2/styles"
	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/ipsupport-llc/ipsupport-code/internal/agent"
	"github.com/ipsupport-llc/ipsupport-code/internal/config"
	"github.com/ipsupport-llc/ipsupport-code/internal/legal"
	"github.com/ipsupport-llc/ipsupport-code/internal/llm"
	"github.com/ipsupport-llc/ipsupport-code/internal/selfupdate"
	"github.com/ipsupport-llc/ipsupport-code/internal/textutil"
	"github.com/ipsupport-llc/ipsupport-code/internal/tool"
)

type uiState int

const (
	stIdle uiState = iota
	stRunning
	stApprove
	stConfig        // interactive /config settings panel
	stChooseSession // startup: pick a saved session to restore / start new / delete
	stAgents        // interactive sub-agent profile manager (add/edit/delete)
	stPick          // a list to pick from: /model, /ai or /sessions with no argument
	stRewind        // pick a checkpoint to rewind to
	stPlanReview    // a plan-mode task just proposed a plan: accept (→auto+execute) or keep planning
	stHistSearch    // Ctrl+R incremental reverse-search over the prompt history
	stGoalResume    // startup: an unfinished standing goal — offer to resume it
)

// chromeFixed: status line + top rule + bottom rule + hint line + 1 margin. The
// input's own height (1..maxInputLines) is added separately, since it grows with
// multi-line content (pastes, alt+enter).
const chromeFixed = 5

// maxInputLines caps how tall the input box grows before it scrolls internally.
const maxInputLines = 10

// tuiModel is a full-screen coding-agent UI: a scrollable log fills the screen,
// and a bottom region (a titled top rule, the input line, a bottom rule, and a
// hint) holds the chat. The input stays live while a task runs — Enter queues
// type-ahead. Scrolling is in-app (↑↓ / PgUp/PgDn; iTerm maps the wheel to
// arrows in alt-screen); Ctrl-L clears the log.
type tuiModel struct {
	app    *app
	ctx    context.Context
	bridge *uiBridge

	vp    viewport.Model
	input textarea.Model
	spin  spinner.Model

	state      uiState
	history    []string
	wrappedLog strings.Builder // renderContent's cache — see wrapLine/rewrapLog for why; a
	// strings.Builder (not a plain string) specifically so appending a new
	// line in push() is amortized O(1) instead of reallocating+copying the
	// WHOLE accumulated log on every "+=" (strings are immutable in Go).
	queued        []string       // pending user messages (tasks + /commands), drained in order
	steer         []string       // /btw asides for the current run — pinned above the input, not in scrollback; cleared when the task ends
	histIdx       int            // recall cursor into app.promptHist; == len means "not browsing"
	histDraft     string         // in-progress input saved when history browsing begins
	pendingMode   *mode          // the last mode chosen via shift+tab mid-task — the base the next press cycles from; what applies is app.queuedMode
	taskDoneAway  bool           // a task finished while a modal panel was open over it; finalize on panel close
	planTask      bool           // the running task started in plan mode → offer accept-plan when it finishes
	taskCancelled bool           // the running task was cancelled by esc → don't offer accept-plan
	typo          typoGuard      // holds back a mistyped /command once
	chordX        bool           // ctrl+x was pressed while a task runs; the next key says what to do
	images        map[int]string // pasted images by their [image #N] number (see pasteImage)
	imageN        int            // the last [image #N] number given out
	epoch         int64          // current run's epoch (mirrors app.taskEpoch) — stale taskDoneMsgs are ignored
	searchQuery   string         // Ctrl+R reverse-search query (stHistSearch)
	searchIdx     int            // index into app.promptHist of the current match; -1 = none
	pending       *approvalReq
	preApprove    uiState         // state being interrupted when stApprove was entered — stRunning normally, or stIdle when a background job's approval is answered via ↑ while idle; restored when the approval is resolved
	approveChoice bool            // selected Yes(true)/No(false) while answering an approval
	approveBy     time.Time       // when the pending approval is denied for want of an answer (see approvalTimeout)
	apShown       time.Time       // since when it has been on screen, zero while a panel hides it (see focusApproval)
	cfgCursor     int             // selected row in the /config panel (stConfig)
	cfgPending    []stagedEdit    // /config changes made while a task ran; saved when it ends (staging.go)
	cfgPhase      int             // stConfig sub-flow: cfgPhaseList, or an add-provider form field
	cfgDraft      providerDraft   // the provider being added in the panel form
	cfgEdit       *cfgEditor      // a /config value being typed in place on its row, or nil
	cfgPick       *cfgPicker      // a /config list open on its row, or nil
	cfgNote       []string        // what the last /config key said, shown under the rows
	pick          *picker         // the list open in stPick (/model, /ai, /sessions)
	pickKind      string          // what stPick's list is: "model", "provider" or "session"
	agFromConfig  bool            // the profiles manager was opened from /config: esc returns there
	cfgWSKeys     map[string]bool // settings this project's .agent/config.json sets (they win over the panel's global saves)
	chooseRows    []sessionMeta   // saved sessions offered by the startup chooser (stChooseSession)
	chooseCursor  int             // selected row (0..len = the "new session" row)
	cancel        context.CancelFunc
	learning      bool           // a learning pass is running in the background — shown in the status line
	judging       bool           // the goal's judge is being asked — the status line says so, not "thinking"
	heldLessons   *reflectResult // a pass that landed while a task was running; applied when that task ends
	taskStart     time.Time
	startTok      int
	retry         *retryInfo
	accent        lipgloss.Color
	accentIdx     int
	width, height int
	ready         bool
	inputLines    int        // current input box height in rows (grows with content)
	busyMsg       string     // status label while running non-task work (update/compact/model); "" = a model task ("thinking")
	subs          []*liveSub // sub-agents running right now, one live status line each
	showThinking  bool       // ctrl+t toggled: show the model's live reasoning text while stRunning
	// lastKeyAt is when the previous key arrived. Windows Terminal has no
	// bracketed paste: a paste comes in as keystrokes, its newlines as Enter.
	// An Enter hard on the heels of another key is part of a paste — a
	// newline, not "send" (see pasteBurst).
	lastKeyAt time.Time
	// A shell call waiting for approval is shown in the footer panel only; the
	// log gets it once answered, "run shell" green (allowed) or red (denied).
	// Events and approvals come on separate channels, in either order, so:
	// runCalls are the last run calls drawn in the log, for one that landed
	// before its approval to be taken back out; apHold says the pending
	// approval's call is held; apCall is that call once it is in hand; and
	// lateCall is the detail of a call answered before it arrived.
	runCalls []*callRef
	apHold   bool
	apCall   *uiEvent
	lateCall string
	// lateAnswers are answers to approvals whose call (not a held shell call)
	// was not in the log yet; routeCall gives them to it.
	lateAnswers []lateAnswer
	// lastSetting is the log line of the last setting changed (see
	// noteSetting).
	lastSetting *settingNote
	// apLogged is whether the pending request went to the log whole, so the
	// panel may say so when it cuts it; apLogEnd is where that copy ends, so
	// a log cleared under it is noticed.
	apLogged bool
	apLogEnd int

	// sub-agent profile manager (stAgents): a list + a provider→model→name builder
	agPhase     agentPhase
	agCursor    int
	agDraft     agentDraft
	agModelsAll []string // models fetched for the chosen provider
	agModelsErr string
	agFilter    string // type-to-filter over the model list
	agLoading   bool
	agInstalled map[string]bool // PATH scan of the CLI catalog, cached on entering agPickTool

	rewindRows   []rewindRow // checkpoints offered by the /rewind picker (stRewind)
	rewindCursor int
	rewindPrev   []string // cached colored preview (diffs) of the selected step

	// model-proposed, Tab-acceptable next-step suggestion (parsed from NEXT:)
	suggestion string
}

// liveSub is a sub-agent currently running, shown as its own status line during a
// parallel fan-out. Its detailed steps stay out of the scrollback (which would
// interleave chaotically across several sub-agents); only spawn/finish markers go
// to the log.
type liveSub struct {
	id       string // matches the "agent" field on the sub-agent's events
	label    string // "profile · dir"
	activity string // what it's doing right now
	steps    int
}

// callRef is a shell or web call drawn in the log, kept so it can be drawn
// again: when its result comes (its words turn green or red) and when a newer
// call comes (it dims). start/rows and outStart/out are where its call and
// its output are in m.history, as last drawn.
type callRef struct {
	e        uiEvent
	start    int
	rows     []string
	obs      *uiEvent // its result, once in
	outStart int
	out      []string
	denied   bool
	approved bool   // someone was asked and said yes: its words are green
	verdict  string // a call not allowed: its status line, in place of its result
	// plain is a call other than a shell command or a web call (file, git, an
	// MCP tool...): tracked so an approval can color its words, while its
	// result is drawn as before (a file read highlighted, a diff...).
	plain bool
}

// lateAnswer is an approval answered before its call was in the log: it is
// given to the call when that comes in.
type lateAnswer struct {
	req      approvalReq
	ok       bool
	verdict  string
	note     string
	received int // how many calls came in since; dropped after a few
	// start and row are its own "→ allowed" line in the log, taken out when
	// the call comes.
	start int
	row   string
}

const defaultPlaceholder = "type a task, or /help"

// retryInfo tracks an in-progress LLM backoff so the UI can show it.
type retryInfo struct {
	attempt int
	until   time.Time
}

// Bubble Tea messages.
type eventMsg uiEvent
type approvalMsg approvalReq

// taskDoneMsg says which run finished (a force-detached run's is stale) and
// carries its transcript, so the UI can start the learning pass itself instead of
// the task goroutine blocking on it — see startReflect.
type taskDoneMsg struct {
	epoch   int64
	tr      agent.Transcript
	reflect bool // worth a learning pass (not cancelled, ran at all)
}

// reflectDoneMsg is a finished learning pass on its way back to the goroutine
// that owns the stores. Nothing in it has been applied yet. It needs no epoch
// guard: a force-detached run reports nothing to reflect on in the first place.
type reflectDoneMsg struct{ res reflectResult }
type compactDoneMsg struct {
	n     int
	err   error
	epoch int64 // which run this compaction belonged to — a force-detached one's is stale
}
type skillsMsg struct {
	names []string
	err   error
	epoch int64 // which run this install belonged to — a force-detached one's is stale
}
type updateMsg struct{ notice string }    // startup freshness check result
type updateDoneMsg struct{ text string }  // /update result
type rateDoneMsg struct{ lines []string } // /rate result, sent off the UI goroutine
type shellDoneMsg struct{}                // returned from a drop-to-shell
type shellCmdMsg struct{ out string }     // output of a one-off !cmd
type diffMsg struct{ lines []string }     // output of /diff
type windowMsg struct {                   // re-detected context window for a provider
	provider string
	tokens   int
	epoch    int64        // model active at dispatch time — a later model switch's is stale
	lm       llm.LMWindow // LM Studio's word on the model, for the warnings (lmNotes)
	model    string       // the model probed
	borrowed bool         // tokens came from another loaded model: keep probing
}
type modelsMsg struct { // /model result: lines to show, or setTo to switch model
	lines []string
	setTo string
	epoch int64 // the connection it was looked up on
}
type mcpMsg struct{ text string } // /mcp result: the server/tool catalog

// newTUIModel installs the UI bridge as the agent's tracer + approver, wires the
// stack, and builds the model. Split out from runTUI so tests can drive it.
func (a *app) newTUIModel(ctx context.Context) (*tuiModel, error) {
	b := newBridge()
	a.uiTracer = b
	a.approver = b
	a.tui = true // detect the context window off-thread, not inline
	if err := a.wire(); err != nil {
		return nil, err
	}

	in := textarea.New()
	in.Placeholder = defaultPlaceholder
	in.ShowLineNumbers = false
	in.CharLimit = 0 // no limit — allow large multi-line pastes (e.g. a YAML block)
	// "❯ " on the first row, aligned spaces on wrapped/continuation rows.
	in.SetPromptFunc(2, func(i int) string {
		if i == 0 {
			return "❯ "
		}
		return "  "
	})
	// Enter submits (handled in handleKey); alt+enter / ctrl+j insert a newline.
	in.KeyMap.InsertNewline = key.NewBinding(key.WithKeys("alt+enter", "ctrl+j"))
	in.FocusedStyle.CursorLine = lipgloss.NewStyle() // no full-width highlight bar
	in.SetHeight(1)
	in.Focus()

	sp := spinner.New()
	sp.Spinner = spinner.Points
	sp.Style = cToolCall

	name := a.cfg.Name
	if name == "" {
		name = "ipsupport-code"
	}
	accent := lipgloss.Color("13")
	accentIdx := 0
	if a.cfg.Color != "" {
		accent = lipgloss.Color(a.cfg.Color)
		for i, c := range colorCycle {
			if c == a.cfg.Color {
				accentIdx = i
				break
			}
		}
	}
	m := &tuiModel{app: a, ctx: ctx, bridge: b, input: in, spin: sp, state: stIdle, accent: accent, accentIdx: accentIdx, inputLines: 1, showThinking: a.startupShowThinking}
	m.histIdx = len(a.promptHist) // start "not browsing": first ↑ recalls the most recent prompt
	act := a.activeLLM()
	m.history = bannerLines(name, version, a.providerName(), act.Model, a.effectiveDir(), act.ContextWindow, m.accent)
	// Surface an unfinished standing goal AT MOST ONCE per restart: the passive
	// banner line below is shown here (cheap, no side effect); the interactive
	// offer — and marking it offered so it doesn't re-nag — happens wherever
	// offerGoalResume() actually ends up firing (directly below when idle, or
	// later in chooseActivate once the user picks/opens a session), never both,
	// never neither.
	g := a.goalSnapshot()
	showBanner := g.Text != "" && g.Status == "active" && !g.Offered
	if showBanner {
		m.history = append(m.history, cDim.Render("◎ standing goal: "+oneLine(g.Text, 60)+"  — /goal go to resume"))
	}
	switch {
	case a.sessionRestored: // -session restored it already
		m.history = append(m.history, m.sessionRecap()...)
	case !a.startNew: // offer the saved sessions to restore / start fresh / delete
		if rows := a.listSessions(); len(rows) > 0 {
			m.chooseRows = rows
			m.state = stChooseSession
		}
	}
	if m.state == stIdle && a.startupTask == "" {
		m.offerGoalResume() // no chooser is intervening — offer right away (once)
	}
	return m, nil
}

// goalPending reports whether there's a standing goal worth resuming that
// hasn't been offered yet.
func (m *tuiModel) goalPending() bool {
	g := m.app.goalSnapshot()
	return g.Text != "" && (g.Status == "active" || g.Status == "incomplete") && !g.Offered
}

// offerGoalResume, when a standing goal is unfinished and hasn't been offered
// yet, prompts to resume it instead of dropping straight to an empty prompt,
// then marks it offered so it won't nag again this or any later restart (until
// re-engaged or a new goal is set). This is the ONLY place that marks a goal
// offered, so every call site — the direct-idle startup path, or after a
// session is chosen from the startup chooser — gets correct once-only
// semantics for free, regardless of which path the user's session took.
func (m *tuiModel) offerGoalResume() {
	if !m.goalPending() {
		return
	}
	m.state = stGoalResume
	m.push("  " + m.attention("◎ RESUME GOAL") + " " + oneLine(m.app.goalSnapshot().Text, 60) +
		"  — enter: resume · esc: not now")
	m.app.markGoalOffered()
}

// sessionRecap renders the tail of a restored session as log lines, so the screen
// shows the recent conversation "as if you never left": each message whole,
// as it was on screen — clipped, the end of an answer is the part that went
// missing.
func (m *tuiModel) sessionRecap() []string {
	const maxExchanges, maxAnswerLines = 10, 200
	var h []llm.Message
	for _, msg := range m.app.ag.History() {
		// Full memory keeps the steps between as well: tool results, turns with
		// nothing but calls, and this program's own notes to the model.
		if msg.Role == "tool" || strings.TrimSpace(agent.StripNotes(msg.Content)) == "" {
			continue
		}
		h = append(h, msg)
	}
	if len(h) == 0 {
		return nil
	}
	if len(h) > maxExchanges*2 {
		h = h[len(h)-maxExchanges*2:]
	}
	out := []string{"", cDim.Render("  ── restored session ──")}
	for _, msg := range h {
		switch msg.Role {
		case "user":
			for i, l := range strings.Split(strings.TrimSpace(agent.StripNotes(msg.Content)), "\n") {
				if i == 0 {
					out = append(out, cYou.Render("❯ ")+l)
				} else {
					out = append(out, "  "+l)
				}
			}
		case "assistant":
			if strings.TrimSpace(msg.Content) == "" {
				continue
			}
			// Render like a live answer (markdown), not a raw dump with ** showing.
			// The recap is built before the first WindowSizeMsg → sane width fallback.
			w := m.width
			if w <= 0 {
				w = 100
			}
			lines := strings.Split(strings.TrimRight(renderMarkdown(msg.Content, w), "\n"), "\n")
			if len(lines) > maxAnswerLines { // the end is the part to keep
				lines = append([]string{cDim.Render(fmt.Sprintf("  … %d lines above", len(lines)-maxAnswerLines))}, lines[len(lines)-maxAnswerLines:]...)
			}
			out = append(out, lines...)
		}
	}
	return append(out, cDim.Render("  ── end of recap · continuing where you left off ──"), "")
}

// chooseActivate handles Enter/esc on the startup session chooser: open the
// highlighted session (restore its thread), or start a fresh one.
func (m *tuiModel) chooseActivate() (tea.Model, tea.Cmd) {
	m.state = stIdle
	if m.chooseCursor >= len(m.chooseRows) { // the "start new" row
		// Don't restore anything; take a fresh auto-named thread so we don't save
		// the empty startup state over an existing session. Don't persist the name.
		// Base it on the app's stable default identity, NOT the session that was
		// last active — "start new" from the chooser must not produce "<old>-2".
		m.app.cfg.Name = m.app.autoSessionName(config.Default().Name)
		if err := m.app.wire(); err != nil { // rebind the archiver/history-tool to the new name
			m.push(cErr.Render("couldn't start new session: " + err.Error()))
			return m, nil
		}
		m.app.ag.Reset()
		m.app.ag.SetSystem(m.app.systemPrompt())
		m.app.clearGoal() // an explicit fresh session must not inherit the old one's standing goal
		m.app.sessionLive = true
		m.push(cDim.Render("  — new session: " + m.app.cfg.Name + " —"))
		return m, nil
	}
	name := m.chooseRows[m.chooseCursor].name
	before := m.app.effectiveDir() // the banner's own cwd, built before any session was picked
	if name == slugName(m.app.cfg.Name) {
		m.app.loadSession() // the current name — restore, keep its display name
	} else if err := m.app.switchSession(name); err != nil {
		m.push(cErr.Render("couldn't open session: " + err.Error()))
		return m, nil
	}
	// Reported live: picking a saved session with its OWN /cd here left the
	// startup banner's "cwd" row stale — it was rendered once at newTUIModel
	// construction, before any session was chosen, and restoring a DIFFERENT
	// workdir doesn't retroactively rewrite already-pushed history. Announcing
	// the change the same way a manual /cd already does (see cdCommand) is
	// simpler than splicing the static banner lines.
	if after := m.app.effectiveDir(); after != before {
		m.push(cDim.Render("  working directory → " + after))
	}
	m.push(m.sessionRecap()...)
	m.offerGoalResume()
	return m, nil
}

// renderChooser draws the startup "resume a session?" picker.
func (m *tuiModel) renderChooser() string {
	accent := lipgloss.NewStyle().Foreground(m.accent)
	cur := slugName(m.app.cfg.Name)
	lines := []string{
		accent.Bold(true).Render("resume a session?") + cDim.Render("   ↑↓ move · enter open · d delete · esc = newest"),
		"",
	}
	for i, s := range m.chooseRows {
		label := fmt.Sprintf("%-22s %d exchange(s) · %s", s.name, s.count/2, humanizeAgo(s.mod))
		if s.name == cur {
			label += "  (current)"
		}
		if i == m.chooseCursor {
			lines = append(lines, accent.Render(" ▸ "+label))
		} else {
			lines = append(lines, "   "+cDim.Render(label))
		}
	}
	newRow := "＋ start a new session"
	if m.chooseCursor == len(m.chooseRows) {
		lines = append(lines, accent.Render(" ▸ "+newRow))
	} else {
		lines = append(lines, "   "+cDim.Render(newRow))
	}
	box := lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(m.accent).Padding(0, 1)
	return box.Render(strings.Join(lines, "\n"))
}

// bannerLines builds the Claude-Code-style startup card: a rounded box with the
// agent name + version, model, working directory, and detected context window,
// then a one-line key hint.
func bannerLines(name, ver, provider, model, cwd string, window int, accent lipgloss.Color) []string {
	if h, err := os.UserHomeDir(); err == nil && h != "" && strings.HasPrefix(cwd, h) {
		cwd = "~" + cwd[len(h):]
	}
	label := lipgloss.NewStyle().Bold(true).Foreground(accent)
	modelRow := cDim.Render("model  ") + cBot.Render(model)
	if provider != "" && provider != "local" { // surface the provider when it isn't the local default
		modelRow += cDim.Render("  (" + provider + ")")
	}
	rows := []string{
		label.Render("✦ "+name) + cDim.Render("  "+ver),
		modelRow,
		cDim.Render("cwd    ") + cBot.Render(cwd),
	}
	if window > 0 {
		rows = append(rows, cDim.Render("ctx    ")+cBot.Render(humanK(window)+" tokens"))
	}
	body := strings.Join(rows, "\n")
	box := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(accent).
		Padding(0, 2).
		Render(body)
	tip := cDim.Render(`type a task — e.g. "explain what main.go does" — or /help for commands`)
	keys := cDim.Render("Tab complete · ctrl+r history · alt+enter or \\ enter newline · ctrl+u clear · ctrl+g redraw · ctrl+c quit · shift+tab auto/plan/manual")
	return append(strings.Split(box, "\n"), "", tip, keys)
}

func (a *app) runTUI(ctx context.Context) error {
	m, err := a.newTUIModel(ctx)
	if err != nil {
		return err
	}
	tuiDebugHeartbeat(ctx)
	// WithMouseCellMotion lets the wheel scroll the log in the alt-screen (without
	// it the terminal swallows the wheel and nothing moves). WithReportFocus
	// pairs with the FocusMsg handler in Update(): some terminals (confirmed:
	// iTerm2) silently drop mouse-tracking mode when a tab loses and regains
	// focus, so a two-finger scroll after switching back falls through to the
	// terminal's own pre-alt-screen scrollback instead of reaching us as a
	// wheel event — reasserting mouse mode on every focus-gained event fixes it.
	_, err = tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseCellMotion(), tea.WithReportFocus(), tea.WithContext(ctx)).Run()
	return err
}

// tuiDebugHeartbeat, under IPSUPPORT_DEBUG_TIMING, runs an independent ticker
// that has nothing to do with bubbletea's own message loop or renderer. If a
// reported freeze shows up here too, the whole process (or the OS scheduling
// it) is stalled — not something specific to bubbletea's input/render path,
// which Update()/View() timing alone (see tuiDebugTiming above) can't tell
// apart: bubbletea writes each frame to the terminal (p.renderer.write) OUTSIDE
// of View(), so a slow terminal write would stall the whole event loop —
// including reading the next keystroke — without ever showing up as a slow
// Update() or View() call.
func tuiDebugHeartbeat(ctx context.Context) {
	if !tuiDebugTiming {
		return
	}
	go func() {
		const tick = 100 * time.Millisecond
		last := time.Now()
		t := time.NewTicker(tick)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-t.C:
				if d := now.Sub(last); d > tick+tuiDebugTimingThreshold {
					fmt.Fprintf(os.Stderr, "[timing] heartbeat gap %v — the process/OS stalled, not just bubbletea's render/input path\n", d)
				}
				last = now
			}
		}
	}()
}

func (m *tuiModel) Init() tea.Cmd {
	cmds := []tea.Cmd{m.spin.Tick, textarea.Blink, m.waitEvent(), m.waitApproval(), m.checkUpdate()}
	if t := m.app.startupTask; t != "" {
		// -it redirected a [task] argument here instead of one-shot mode.
		// submit() is the exact same dispatch a typed Enter goes through, so
		// a /command or !shell line works here too, not just a plain task —
		// newTUIModel already forced startNew (skip the chooser) and skipped
		// the goal-resume offer whenever this is set, so there's nothing else
		// competing for the screen right now.
		_, cmd := m.submit(t)
		cmds = append(cmds, cmd)
	}
	return tea.Batch(cmds...)
}

// detectWindowCmd re-detects the context window off the UI thread once the model
// is loaded (it's usually unloaded at startup, so the detector returned 0 then).
// Returns nil once we have the real value. It only reads config and returns the
// number via windowMsg — the write happens on the UI thread, so no race.
func (m *tuiModel) detectWindowCmd() tea.Cmd {
	if m.app.windowDetected {
		return nil
	}
	// Capture the target on the UI thread (race-free); probe off-thread; apply via
	// windowMsg on the UI thread. Handles local (LM Studio) and external providers
	// (context_length from /models) so a /ai or /model switch never blocks the UI.
	// The epoch is captured here too — if the model switches again before the
	// probe resolves, the response lands stale and is discarded (see the
	// windowMsg handler).
	act, provider, local := m.app.activeLLM(), m.app.providerName(), m.app.isLocal()
	ep := m.app.modelEpoch.Load()
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		msg := windowMsg{provider: provider, epoch: ep, model: act.Model}
		if local {
			if act.LMStudio() {
				msg.lm = llm.DetectContextWindow(ctx, act.BaseURL, act.Model, http.DefaultClient)
				msg.tokens = msg.lm.Tokens
				msg.borrowed = msg.lm.Borrowed(act.Model)
			}
		} else {
			if key, ok := llm.KnownKey(act); ok { // api_key_cmd not run yet: detected after the first request
				msg.tokens = llm.DetectModelContext(ctx, act.BaseURL, key, act.Model, http.DefaultClient)
			}
		}
		return msg
	}
}

// checkUpdate runs the startup freshness check off the UI thread.
func (m *tuiModel) checkUpdate() tea.Cmd {
	if m.app.cfg.Offline { // offline: don't reach GitHub at startup
		return nil
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, 3*time.Second)
		defer cancel()
		return updateMsg{notice: m.app.freshnessNotice(ctx)}
	}
}

func (m *tuiModel) waitEvent() tea.Cmd {
	return func() tea.Msg { return eventMsg(<-m.bridge.events) }
}

func (m *tuiModel) waitApproval() tea.Cmd {
	return func() tea.Msg { return approvalMsg(<-m.bridge.approvals) }
}

// tuiDebugTiming, set via IPSUPPORT_DEBUG_TIMING, logs any Update()/View()
// call slow enough to be felt while typing — a diagnostic for tracking down
// input lag reports that a synthetic benchmark doesn't reproduce (real
// config/workspace/provider setup, not the benchmark's minimal stand-in).
var tuiDebugTiming = os.Getenv("IPSUPPORT_DEBUG_TIMING") != ""

const tuiDebugTimingThreshold = 15 * time.Millisecond

func (m *tuiModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	defer m.keepPendingReadable()
	defer m.trackApprovalShown()
	if tuiDebugTiming {
		start := time.Now()
		defer func() {
			if d := time.Since(start); d > tuiDebugTimingThreshold {
				fmt.Fprintf(os.Stderr, "[timing] Update(%T) took %v\n", msg, d)
			}
		}()
	}
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		h := m.viewportHeight()
		if !m.ready {
			m.vp = viewport.New(msg.Width, h)
			m.vp.MouseWheelEnabled = true
			m.ready = true
		} else {
			m.vp.Width = msg.Width
			m.vp.Height = h
		}
		m.input.SetWidth(msg.Width - 4)
		m.rewrapLog() // width changed — every cached wrapped line is potentially stale
		m.vp.SetContent(m.renderContent())
		m.vp.GotoBottom()
		return m, nil

	case tea.FocusMsg:
		// Some terminals (confirmed: iTerm2) silently drop mouse-tracking mode
		// when a tab loses and regains focus — without this, a two-finger
		// scroll after switching back falls through to the terminal's own
		// pre-alt-screen scrollback instead of reaching us as a wheel event.
		// Resending the enable sequence is a harmless no-op if the terminal
		// never dropped it.
		return m, func() tea.Msg { return tea.EnableMouseCellMotion() }

	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spin, cmd = m.spin.Update(msg)
		// The spinner ticks for the life of the program, so this is where an
		// unanswered approval runs out — and where its countdown redraws.
		if m.pending != nil && !m.approveBy.IsZero() && !time.Now().Before(m.approveBy) {
			model, next := m.expireApproval()
			return model, tea.Batch(cmd, next)
		}
		return m, cmd

	case eventMsg:
		e := uiEvent(msg)
		if e.kind == "retry" {
			wait := time.Duration(toInt(e.fields["wait_ms"])) * time.Millisecond
			m.retry = &retryInfo{attempt: toInt(e.fields["attempt"]), until: time.Now().Add(wait)}
			m.push(cErr.Render(fmt.Sprintf("  ⟳ server hiccup — retry %d, backing off %s", m.retry.attempt, wait)))
			return m, m.waitEvent()
		}
		m.retry = nil // progress resumed
		switch {
		case e.kind == "subagent": // a sub-agent started — log it + open a live line
			m.subStart(e)
			m.push(m.renderEvent(e)...)
		case e.kind == "subagent_done": // finished — close the line, log the outcome
			m.push(m.subDone(e)...)
		case e.kind == "reflecting": // task is done; now distilling lessons
			if m.state == stRunning {
				// Only /loop still reflects inline, where the UI genuinely is busy.
				// After a normal task the pass runs in the background and the prompt
				// is already back, so labelling the UI "busy" would be a lie — the
				// status line says "learning…" next to "ready" instead.
				m.busyMsg = "distilling lessons from this task"
			}
		case e.fields["agent"] != nil: // a sub-agent's own step — update its line only
			m.subUpdate(e)
		default:
			m.judging = e.kind == "judging" // until the next event: the verdict, a re-feed, the final
			if e.kind == "steer" {
				m.steerDelivered(e)
			}
			if !m.routeCall(e) && !m.routeResult(e) {
				m.push(m.renderEvent(e)...)
			}
			if e.kind == "final" {
				m.subs = nil // a stray sub-agent line can't outlive the task
				if sug, _ := e.fields["suggest"].(string); strings.TrimSpace(sug) != "" {
					m.setSuggestion(strings.TrimSpace(sug))
				}
			}
		}
		return m, m.waitEvent()

	case approvalMsg:
		req := approvalReq(msg)
		if req.aborted != nil {
			select {
			case <-req.aborted: // asked after esc: the tool already has its no
				return m, m.waitApproval()
			default:
			}
		}
		m.pending = &req
		m.apShown = time.Time{} // set once it is on screen (trackApprovalShown)
		m.approveBy = time.Now().Add(approvalTimeout)
		// Do NOT fetch the next approval yet — that would overwrite m.pending and
		// orphan this one's reply channel (a hang when the model batches calls).
		// What is being ASKED lives in the approval panel pinned at the bottom
		// of the screen (approvalPanel), in full, for as long as it waits —
		// however far the log has scrolled. A shell call is not in the log
		// meanwhile: if it landed there first it is taken back out, and it goes
		// in once answered, "run shell" green or red (logAnswer). Reported: the
		// command showed in the log, the panel and the answer line, three times.
		// A request taller than the panel can show goes to the log as well,
		// whole, so none of it is out of reach.
		m.apCall, m.lateCall = nil, ""
		tall := m.approvalTooTall(req)
		m.apHold = req.kind == "run" && !tall
		switch {
		case m.apHold:
			m.takeBackRunCall(req.detail)
		case tall:
			// In full, a run call too: its own entry in the log stops at
			// maxRunCallLines, and the panel says the whole request is here
			// (found by review: a long script's tail showed nowhere).
			m.logPending()
		}
		m.apLogged = tall
		//
		// The prompt does NOT take the keyboard: the input stays live, and a
		// y/n/a typed there is text. ↑ moves focus to the prompt (the input
		// greys out); only then do y/n/a/enter answer, and esc goes back.
		// Reported: auto-focusing the prompt left typing one stray letter away
		// from answering it.
		return m, nil

	case imagePastedMsg:
		return m.imagePasted(msg)
	case taskDoneMsg:
		if msg.epoch != m.epoch {
			// A force-detached (orphaned) run finally landed — the UI moved on to a
			// fresh agent long ago. Ignore it: don't finalize/accept-plan/drain a
			// task nobody is waiting on.
			return m, nil
		}
		m.cancel = nil
		m.retry = nil
		for _, n := range m.app.windowUnknownNote() {
			m.push(cErr.Render("  ⚠ " + n))
		}
		m.restoreSteers()                                  // steering notes belonged to the run that just ended
		m.planTask = m.app.mode() == modePlan              // the mode the run ended in: a switch it took mid-task counts, whatever order the events arrive in
		m.applyPendingMode()                               // a shift+tab the run never took applies now, before the next task
		detect := m.detectWindowCmd()                      // model is loaded now — confirm the real window
		detect = tea.Batch(detect, m.applyPendingConfig()) // settings staged in /config while this task was running
		if held := m.heldLessons; held != nil {
			// A pass from the PREVIOUS task finished under this one — apply it now
			// that nothing is reading the stores (see the reflectDoneMsg handler).
			m.heldLessons = nil
			m.app.applyLessons(*held)
		}
		// The task is over and its answer is on screen: everything below returns to
		// the user, and the learning pass runs behind it instead of in front of it.
		detect = tea.Batch(detect, m.startReflect(msg))
		if m.state != stRunning { // a modal panel is open over the finished task — keep it; finalize on close
			m.taskDoneAway = true
			return m, detect
		}
		model, cmd := m.afterTask()
		return model, tea.Batch(detect, cmd)

	case reflectDoneMsg:
		m.learning = false
		if m.cancel != nil {
			// A task started while the pass was finishing. Applying now would write
			// a.kb, the facts list and the agent's system prompt underneath a run
			// that is reading them — hold it until that run ends (see taskDoneMsg).
			m.heldLessons = &msg.res
			return m, nil
		}
		m.app.applyLessons(msg.res)
		return m, nil

	case compactDoneMsg:
		if msg.epoch != m.epoch {
			// A force-detached (orphaned) compaction finally landed — the UI moved on
			// to a fresh agent long ago. Ignore it: don't finalize/drain/save a
			// compaction nobody is waiting on.
			return m, nil
		}
		m.cancel = nil
		switch {
		case msg.err != nil:
			m.push(cErr.Render("compact failed: " + msg.err.Error()))
		case msg.n == 0:
			m.push(cDim.Render("nothing to compact"))
		default:
			m.app.saveSession()
			m.push(cDim.Render(fmt.Sprintf("compacted %d messages → summary", msg.n)))
		}
		return m.idleDrain()

	case skillsMsg:
		if msg.epoch != m.epoch {
			// A force-detached (orphaned) install finally landed — the UI moved on
			// to a fresh agent long ago. Ignore it: don't clobber a newer run's
			// cancel func, pollute its log, or wire() a stale skill list on top of it.
			return m, nil
		}
		m.cancel = nil // clear the guard set in skillsCmd, exactly like compactDoneMsg does
		if msg.err != nil {
			m.push(cErr.Render("install failed: " + msg.err.Error()))
		} else {
			_ = m.app.wire() // register the skill tool + index on the UI thread (no race)
			m.push(cDim.Render("installed & enabled: " + strings.Join(msg.names, ", ")))
		}
		return m.idleDrain()

	case updateMsg:
		if strings.TrimSpace(msg.notice) != "" {
			m.push(m.accentBold().Render("  ⬆ " + msg.notice)) // a newer build is out
		}
		return m, nil

	case updateDoneMsg:
		m.push(cDim.Render("  " + msg.text))
		return m.idleDrain()

	case rateDoneMsg:
		m.pushLines(msg.lines)
		// The queue stopped at /rate (it went async); pick it up again — but
		// only if nothing else started meanwhile: unlike /update, /rate never
		// put the UI in a running state, so idleDrain's reset could clobber a
		// task the user began while the rating was in flight.
		if m.state == stIdle && len(m.queued) > 0 {
			return m.drainQueue()
		}
		return m, nil

	case shellDoneMsg:
		m.push(cDim.Render("  ⇱ back in ipsupport-code"))
		return m, m.input.Focus()

	case shellCmdMsg:
		if msg.out != "" {
			m.push(outputLines(msg.out, "→", cOk)...)
		}
		return m, nil

	case diffMsg:
		for _, l := range msg.lines {
			m.push(colorizeDiff(l))
		}
		return m, nil

	case windowMsg:
		// applied on the UI thread, so View/auto-compact never race the write.
		// A stale probe — dispatched for a model that's since been switched away
		// from — is discarded outright: same provider name doesn't mean same
		// model (e.g. two different local models both report provider "local").
		if msg.epoch != m.app.modelEpoch.Load() {
			return m, nil
		}
		say := func(applied bool) {
			for _, n := range m.app.unsaid(lmNotes(msg.lm, msg.model, applied)) {
				m.push(cErr.Render("  ⚠ " + n))
			}
		}
		say(false) // a missing id is worth saying even if this result is dropped below
		// A task is running — possibly behind an approval prompt or the /config
		// panel, states that are not stRunning but still have a task under them.
		// Its goroutine reads a.cfg and a.ag, so neither may change now: not the
		// cfg write below, not a wire(). Drop the result; windowDetected stays
		// false, and the task's end (taskDoneMsg) probes again.
		if m.cancel != nil {
			return m, nil
		}
		// A size set by hand is never replaced by a probe — not even one that
		// left before it was set.
		if m.app.activeLLM().ContextWindowManual {
			return m, nil
		}
		if msg.tokens > 0 {
			changed := m.app.applyWindow(msg.provider, msg.tokens)
			if msg.provider == m.app.providerName() {
				say(true) // the window is in use now, borrowed or not
				m.app.windowDetected = !msg.borrowed
				// Re-wire so the live agent/client immediately pick up the new
				// window (step budget, history cap, mid-task trim threshold,
				// per-turn generation cap) instead of waiting on some unrelated
				// later trigger. Only when nothing is running: wire() reassigns
				// a.ag/a.client, and reading/rebuilding those out from under an
				// in-flight task would race it (see wire()'s doc comment). If a
				// task IS running, this detection's cfg write above still stands
				// — the next wire() (task end, /model, /login) picks it up.
				if changed && m.state != stRunning {
					if err := m.app.wire(); err != nil {
						m.push(cErr.Render("context window re-wire failed: " + err.Error()))
					}
				}
			}
		}
		return m, nil

	case agentModelsMsg:
		m.agLoading = false
		m.agModelsAll, m.agModelsErr = msg.models, msg.err
		m.agCursor = 0
		return m, nil

	case pickListMsg:
		if msg.epoch != m.app.modelEpoch.Load() { // the connection changed since — not its list
			// Only the /config list can be open across a connection change; a
			// /model list is modal, so a stale reply there is an earlier fetch —
			// the list's own is still on its way.
			if m.cfgPick != nil && m.cfgPick.p.loading && m.cfgPick.epoch == msg.epoch {
				m.cfgPick.p.load(nil, "the connection changed since — esc and open the list again", "")
			}
			return m, nil
		}
		if m.cfgPick != nil && m.cfgPick.p.loading {
			m.cfgPick.p.load(msg.items, msg.err, m.app.activeLLM().Model)
		}
		if m.state == stPick && m.pick != nil && m.pick.loading {
			m.pick.load(msg.items, msg.err, m.app.activeLLM().Model)
		}
		return m, nil

	case modelsMsg:
		if msg.setTo != "" && m.cancel != nil {
			// A task started while it was looked up (/config, then esc, then a
			// task): switching now would re-wire under it.
			m.push(cDim.Render("  a task is running — /model " + msg.setTo + " again when it ends"))
			return m, nil
		}
		if msg.setTo != "" && msg.epoch != m.app.modelEpoch.Load() {
			// The connection changed while it was looked up (a /config switch):
			// that id was found on the old one.
			m.push(cDim.Render("  the connection changed during the lookup — /model " + msg.setTo + " again to use it here"))
			return m.idleDrain()
		}
		if msg.setTo != "" { // resolved a /model arg to one model — switch (UI thread)
			m.pushLines(m.app.setModel(msg.setTo))
			model, cmd := m.idleDrain()
			return model, tea.Batch(cmd, m.detectWindowCmd()) // re-detect off-thread
		}
		m.pushLines(msg.lines)
		return m.idleDrain()

	case mcpMsg:
		// Deliberately NOT idleDrain(): /mcp can run while a real task is still
		// stRunning (commandWhileBusy allows its bare form through), so this must
		// never touch m.state — just land the result, same as windowMsg.
		m.pushLines(strings.Split(msg.text, "\n"))
		return m, nil

	case tea.KeyMsg:
		return m.handleKey(msg)
	}

	var cmd tea.Cmd
	m.vp, cmd = m.vp.Update(msg)
	return m, cmd
}

// pasteGap is how close behind the previous key an Enter must come to count
// as part of a paste. Nobody types a letter and Enter 25ms apart; a pasted
// burst arrives in well under 1ms per key. Windows only: other terminals send
// a bracketed paste, one key carrying every line, and a quick Enter there is
// the user's own (Tab to take a suggestion, then Enter; found by review). A
// var so tests can set it.
var pasteGap = func() time.Duration {
	if runtime.GOOS == "windows" {
		return 25 * time.Millisecond
	}
	return 0
}()

// pasteBurst reports whether k is an Enter inside a paste, which should then
// be a newline in the input, not "send". Reported: on Windows Terminal a
// multi-line paste was sent at its first line break, and the model acted on
// half a message. Windows has no bracketed paste there — the paste arrives
// as plain keystrokes, its line breaks as Enter — so the only tell is speed.
// Only while typing (idle or running); panels and prompts keep their Enter.
func (m *tuiModel) pasteBurst(k tea.KeyMsg) bool {
	now := time.Now()
	prev := m.lastKeyAt
	m.lastKeyAt = now
	if k.Type != tea.KeyEnter || k.Alt || prev.IsZero() || now.Sub(prev) >= pasteGap {
		return false
	}
	return m.state == stIdle || m.state == stRunning
}

// insertedText returns the text a hand-rolled single-line field (one that
// doesn't use the textarea widget) should insert for k, or ok=false if k isn't
// printable input. A bracketed paste arrives as ONE KeyMsg of Type KeyRunes
// carrying every pasted rune — but k.String() wraps a paste in "[...]" (so it
// can't match key bindings) and is BYTE length, not rune count, so the old
// `len(k.String()) == 1` gate silently dropped every paste (any length) and
// even a single non-ASCII typed character (multi-byte in UTF-8). Reading
// k.Runes directly handles a single keystroke, a non-ASCII character, and a
// paste of any length uniformly. Alt-held runes are excluded — those are
// shortcuts, not text (matches the old gate's behavior for that case).
func insertedText(k tea.KeyMsg) (string, bool) {
	if k.Type != tea.KeyRunes || k.Alt {
		return "", false
	}
	return string(k.Runes), true
}

func (m *tuiModel) handleKey(k tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.pasteBurst(k) {
		m.input.InsertString("\n")
		return m, nil
	}
	if m.chordX && k.String() != "ctrl+s" && k.String() != "ctrl+x" {
		m.chordX = false // ctrl+x is answered by the very next key or not at all
	}
	switch k.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "ctrl+r": // reverse-search the prompt history (from the idle prompt)
		if m.state == stIdle && len(m.app.promptHist) > 0 {
			m.state = stHistSearch
			m.searchQuery = ""
			m.searchIdx = m.searchFrom(len(m.app.promptHist) - 1)
			return m, nil
		}
		if m.state != stHistSearch {
			return m, nil
		}
		// Already searching: fall through past this switch so the stHistSearch
		// case below (its own "ctrl+r") can step to an older match.
	case "ctrl+l":
		m.history = m.history[:0]
		m.wrappedLog.Reset()
		if m.ready {
			m.vp.SetContent("")
		}
		return m, nil
	case "ctrl+g":
		// Repaint everything, keeping the log. A terminal picture can come apart
		// on its own — a resize the program didn't see, an escape sequence from a
		// command's own output, a multiplexer redrawing underneath — and until
		// now the only way back was ctrl+l, which fixes the display by throwing
		// the scrollback away. This rebuilds it instead: every cached wrapped
		// line is recomputed at the current width (the cache is the thing most
		// likely to be stale), the viewport is re-laid-out, and the terminal is
		// told to clear so nothing of the old frame survives underneath.
		m.syncInputHeight()
		m.rewrapLog()
		if m.ready {
			m.vp.Height = m.viewportHeight()
			m.vp.SetContent(m.renderContent())
			m.vp.GotoBottom()
		}
		return m, tea.ClearScreen
	case "ctrl+u":
		// Nuke the whole input — fast recovery from a bad clipboard paste. (In the
		// profile builder's name step it clears that field instead; in a /config
		// field it is that field's own edit key.)
		if (m.state == stConfig && (m.cfgEdit != nil || m.cfgPick != nil || m.cfgPhase != cfgPhaseList)) || m.state == stPick {
			break
		}
		if m.state == stAgents && m.agPhase == agName {
			m.agDraft.name = ""
		} else {
			m.input.SetValue("")
		}
		return m, nil
	case "shift+tab":
		switch m.state {
		case stIdle:
			m.app.setMode(m.app.mode().next()) // cycle auto → plan → manual (and drop a queued one); the bottom indicator updates
			m.pendingMode = nil
		case stRunning, stApprove: // an approval waiting is a task running — and a likely moment to want manual
			// Not flipped here, mid-turn — a turn's calls would be judged under two
			// modes. Queued for the agent, which takes it at the start of the
			// model's next turn and says so (the "mode" event).
			cur := m.app.mode()
			if m.pendingMode != nil {
				cur = *m.pendingMode
			}
			next := cur.next()
			m.pendingMode = &next
			m.app.queueMode(next)
			m.push(cDim.Render("  ⇄ " + modeName(next) + " — from the model's next turn"))
		}
		// In a modal panel (config/sessions/agents/rewind) shift+tab is inert.
		return m, nil
	}

	// A pending approval doesn't grab the keyboard — keep typing. Press ↑ to
	// switch to answering it (your input text is preserved). Only from the plain
	// idle/running screens: inside a panel (e.g. /config over a task) ↑ must keep
	// moving the cursor — esc the panel first, then answer.
	if m.pending != nil && (m.state == stRunning || m.state == stIdle) && k.String() == "up" {
		m.focusApproval()
		return m, nil
	}

	switch m.state {
	case stChooseSession:
		n := len(m.chooseRows) + 1 // +1 for the "start new" row
		switch k.String() {
		case "up", "k":
			m.chooseCursor = (m.chooseCursor - 1 + n) % n
		case "down", "j":
			m.chooseCursor = (m.chooseCursor + 1) % n
		case "d": // delete the highlighted saved session
			if m.chooseCursor < len(m.chooseRows) {
				m.app.deleteSessionNamed(m.chooseRows[m.chooseCursor].name)
				m.chooseRows = m.app.listSessions()
				if len(m.chooseRows) == 0 {
					m.state = stIdle // nothing left — start fresh
				} else if m.chooseCursor >= len(m.chooseRows) {
					m.chooseCursor = len(m.chooseRows) // clamp onto "start new"
				}
			}
		case "enter", "right", "l", " ":
			return m.chooseActivate()
		case "esc", "q": // default = the most recent session (first row)
			m.chooseCursor = 0
			return m.chooseActivate()
		}
		return m, nil
	case stConfig:
		// What a key here says goes to the log — which the panel covers. It is
		// shown under the rows too: a refusal, a "staged" or an error used to
		// land out of sight, and enter looked like it did nothing at all.
		before := len(m.history)
		m.cfgNote = nil
		model, cmd := m.handleConfigKey(k)
		// Only while still in the panel: closing it can drain a queued /clear,
		// which empties the log under this index.
		if m.state == stConfig && len(m.history) > before {
			said := m.history[before:]
			m.cfgNote = said[max(len(said)-3, 0):]
		}
		return model, cmd
	case stAgents:
		return m.agentsKey(k)
	case stPick:
		return m.pickKey(k)
	case stRewind:
		switch k.String() {
		case "up", "k":
			if len(m.rewindRows) > 0 {
				m.rewindCursor = (m.rewindCursor - 1 + len(m.rewindRows)) % len(m.rewindRows)
				m.refreshRewindPreview()
			}
		case "down", "j":
			if len(m.rewindRows) > 0 {
				m.rewindCursor = (m.rewindCursor + 1) % len(m.rewindRows)
				m.refreshRewindPreview()
			}
		case "enter", "right", "l":
			if m.rewindCursor < len(m.rewindRows) {
				m.pushLines(m.app.applyRewind(m.rewindRows[m.rewindCursor].idx))
			}
			m.state = stIdle
		case "esc", "q":
			m.state = stIdle
		}
		return m, nil

	case stHistSearch:
		switch k.String() {
		case "ctrl+r": // step to an older match
			if m.searchIdx > 0 {
				if i := m.searchFrom(m.searchIdx - 1); i >= 0 {
					m.searchIdx = i
				}
			}
		case "enter": // use the match: drop it into the input
			if m.searchIdx >= 0 {
				m.input.SetValue(m.app.promptHist[m.searchIdx])
				m.input.CursorEnd()
			}
			m.state = stIdle
			m.histIdx = len(m.app.promptHist)
		case "esc", "ctrl+g":
			m.state = stIdle
		case "backspace":
			if r := []rune(m.searchQuery); len(r) > 0 {
				m.searchQuery = string(r[:len(r)-1])
				m.searchIdx = m.searchFrom(len(m.app.promptHist) - 1)
			}
		default:
			if s, ok := insertedText(k); ok { // narrow the search (typed or pasted)
				m.searchQuery += s
				m.searchIdx = m.searchFrom(len(m.app.promptHist) - 1)
			}
		}
		return m, nil

	case stGoalResume:
		switch k.String() {
		case "enter", "y": // resume the standing goal
			text := m.app.goalSnapshot().Text
			m.app.setGoal(text) // re-activate + persist
			m.push(cDim.Render("  " + m.app.goalSetLine()))
			m.push(cYou.Render("❯ ") + text)
			return m, m.runTask(text)
		case "esc", "n": // not now — drop to the prompt (goal stays; /goal go later)
			m.state = stIdle
			return m, m.input.Focus()
		}
		return m, nil

	case stPlanReview:
		switch k.String() {
		case "enter", "y", "a", "m", "M": // accept: execute the proposed plan, in auto — or manual (see planTarget)
			m.app.setMode(m.planTarget(k.String() == "m" || k.String() == "M"))
			m.push(cYou.Render("❯ ") + "execute the plan")
			return m, m.runTask("Execute the plan you just proposed above, step by step. If a detail is unclear, make a reasonable call and proceed.")
		case "esc", "n", "q": // keep planning — stay in plan mode; type to refine or shift+tab to auto
			m.state = stIdle
			return m, m.input.Focus()
		}
		return m, nil

	case stApprove:
		// Answer the prompt, then (and only then) wait for the next queued
		// approval — keeps exactly one reader, so none get overwritten.
		switch k.String() {
		case "left", "right", "tab":
			m.approveChoice = !m.approveChoice // toggle Yes/No
			return m, nil
		case "up": // already here
			return m, nil
		case "down": // the way ↑ came in: back to typing, nothing decided
			m.unfocusApproval()
			return m, nil
		case "y", "Y":
			model, cmd := m.resolveApproval(true)
			return model, tea.Batch(cmd, m.waitApproval())
		case "n", "N":
			model, cmd := m.resolveApproval(false)
			return model, tea.Batch(cmd, m.waitApproval())
		case "a", "A": // allow this kind for the rest of the session (in-memory)
			model, cmd := m.approveSession()
			return model, tea.Batch(cmd, m.waitApproval())
		case "enter":
			model, cmd := m.resolveApproval(m.approveChoice)
			return model, tea.Batch(cmd, m.waitApproval())
		case "esc":
			m.unfocusApproval() // back to typing; the approval stays pending
			return m, nil
		}
		return m, nil // ignore other keys; keep showing the prompt

	case stRunning:
		if m.chordX { // the key after ctrl+x
			m.chordX = false
			switch k.String() {
			case "ctrl+s":
				return m.sendNow()
			case "ctrl+x":
				m.steerNow()
				return m, nil
			}
		}
		if cmd, ok := m.pasteImagePath(k); ok {
			return m, cmd
		}
		if k.String() == "ctrl+v" {
			if cmd := m.pasteImage(); cmd != nil {
				return m, cmd
			}
		}
		if m.inputTakes(k.String()) {
			var cmd tea.Cmd
			m.input, cmd = m.input.Update(k)
			return m, cmd
		}
		switch k.String() {
		case "ctrl+x":
			m.chordX = true
			return m, nil
		// No bare y/n/a here: a pending approval is answered only from the
		// prompt (↑ first). A letter typed at the input is text — a "y" meant
		// for the chat must never run a command.
		case "esc":
			return m.cancelRun()
		case "enter":
			if m.backslashNewline() {
				return m, nil
			}
			line := strings.TrimSpace(m.input.Value())
			if line == "" {
				return m, nil
			}
			if hint := m.typo.check(line); hint != "" {
				m.push(cDim.Render("  " + hint))
				return m, nil // the line stays in the input, and out of the history
			}
			// A steer note is text: one that marks an image is refused here,
			// before the draft is cleared, whether /steer or a standing goal's.
			if name, rest := splitCommand(line); name == "/steer" && !m.steerable(rest) {
				return m, nil
			}
			if !isCommandLine(line) && m.app.goalSnapshot().Text != "" && !m.steerable(line) {
				return m, nil
			}
			m.recordInput(line)
			m.input.SetValue("")
			if isCommandLine(line) {
				return m.commandWhileBusy(line)
			}
			// While a GOAL is standing, plain text steers the live task instead of
			// queueing behind it. A queued message can't be a new task in that
			// state — the goal re-feeds and overrides it — so what you are almost
			// always doing is correcting course, and making that wait for the
			// goal to finish is the opposite of what you meant. Without a goal,
			// queueing is right: the task will end and yours is next.
			if m.app.goalSnapshot().Text != "" {
				m.addSteer(line)
				m.push(cYou.Render("❯ ") + line)
				m.push(cDim.Render("  ↪ steering the running task — it lands on its next turn (/goal off to queue instead)"))
				return m, nil
			}
			m.enqueue(line)  // type-ahead: run after the task
			m.syncViewport() // show it pinned above the input
			return m, nil
		case "tab":
			if strings.HasPrefix(m.input.Value(), "/") {
				m.completeCommand() // complete /commands while a task runs, too
			}
			return m, nil
		case "ctrl+t":
			m.showThinking = !m.showThinking // live reasoning panel, see thinkingView
			m.syncViewport()
			return m, nil
		case "up":
			// Changed your mind about a queued message? With an empty input, Up
			// pulls the last one back to edit (Enter re-queues it; clear to drop).
			if strings.TrimSpace(m.input.Value()) == "" && len(m.queued) > 0 {
				last := m.queued[len(m.queued)-1]
				m.queued = m.queued[:len(m.queued)-1]
				if redactSecrets(last) != last { // masked in the queue — don't unmask it into the input
					m.push(cDim.Render("  dropped the queued " + redactSecrets(last) + " — retype it to keep it"))
					m.syncViewport()
					return m, nil
				}
				m.input.SetValue(last)
				m.input.CursorEnd()
				m.syncViewport() // the pinned queue shrank
				return m, nil
			}
			fallthrough
		case "down", "pgup", "pgdown", "home", "end":
			var cmd tea.Cmd
			m.vp, cmd = m.vp.Update(k)
			return m, cmd
		}
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(k) // live typing while it thinks
		return m, cmd

	default: // idle
		if cmd, ok := m.pasteImagePath(k); ok {
			return m, cmd
		}
		if k.String() == "ctrl+v" {
			if cmd := m.pasteImage(); cmd != nil {
				return m, cmd
			}
		}
		if m.inputTakes(k.String()) {
			var cmd tea.Cmd
			m.input, cmd = m.input.Update(k)
			return m, cmd
		}
		switch k.String() {
		case "enter":
			if m.backslashNewline() {
				return m, nil
			}
			line := strings.TrimSpace(m.input.Value())
			if line == "" {
				return m, nil // empty Enter is a no-op (shell is `!` or /shell)
			}
			if hint := m.typo.check(line); hint != "" {
				m.push(cDim.Render("  " + hint))
				return m, nil // the line stays in the input, and out of the history
			}
			m.recordInput(line)
			m.input.SetValue("")
			return m.submit(line)
		case "tab":
			switch {
			case strings.HasPrefix(m.input.Value(), "/"):
				m.completeCommand()
			case strings.Contains(m.input.Value(), "@"):
				m.completeAtFile() // complete an @path reference against workspace files
			case m.input.Value() == "" && m.suggestion != "":
				m.input.SetValue(m.suggestion)
				m.input.CursorEnd()
				m.suggestion = ""
				m.input.Placeholder = defaultPlaceholder
			}
			return m, nil
		case "up":
			// Recall a previous message when the input is empty or already browsing
			// history; otherwise scroll the log. PgUp/wheel always scroll.
			if m.browsing() || strings.TrimSpace(m.input.Value()) == "" {
				m.historyPrev()
				return m, nil
			}
			var cmd tea.Cmd
			m.vp, cmd = m.vp.Update(k)
			return m, cmd
		case "down":
			if m.browsing() {
				m.historyNext()
				return m, nil
			}
			var cmd tea.Cmd
			m.vp, cmd = m.vp.Update(k)
			return m, cmd
		case "pgup", "pgdown", "home", "end":
			var cmd tea.Cmd
			m.vp, cmd = m.vp.Update(k)
			return m, cmd
		}
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(k)
		return m, cmd
	}
}

// planTarget is the mode an accepted plan runs in: manual when asked for with
// m, or when manual was already chosen with shift+tab while the plan was being
// written — accepting used to switch to auto regardless, and every change
// then ran without the yes the user had asked to give. Auto otherwise.
func (m *tuiModel) planTarget(manual bool) mode {
	if manual || m.app.mode() == modeManual {
		return modeManual
	}
	return modeAuto
}

// planReviewKeys is the PLAN READY handshake's key line, naming the mode the
// plan will run in.
func (m *tuiModel) planReviewKeys() string {
	if m.app.mode() == modeManual {
		return "enter: do it in manual (asks before each change) · esc: not now"
	}
	return "enter: do it (switch to auto & execute) · m: do it in manual (asks before each change) · esc: keep planning"
}

// modeName labels a mode for the mid-task mode-switch hint.
func modeName(m mode) string { return m.String() + " mode" }

// applyPendingMode applies a mode chosen via shift+tab that the task ended
// before taking — the model's last turn was already under way. What is still
// in the queue is what was not taken, so a choice the agent did take is never
// applied twice, and no event order can confuse the two.
func (m *tuiModel) applyPendingMode() {
	m.pendingMode = nil
	q := m.app.popQueuedMode()
	if q == nil {
		return
	}
	if want := *q; want != m.app.mode() {
		m.push(cDim.Render("  " + m.app.setMode(want)))
	}
}

// enqueue puts a message typed while a task runs in the queue. One typed
// right after another message joins it — they are one thought and go as one
// task, and the queue shows them as one; a /command stays an entry of its own.
func (m *tuiModel) enqueue(line string) {
	if n := len(m.queued); n > 0 && !isCommandLine(line) && !isCommandLine(m.queued[n-1]) {
		m.queued[n-1] += "\n\n" + line
		return
	}
	m.queued = append(m.queued, line)
}

// sendNow is ctrl+x ctrl+s: stop the running task and go on with what was
// typed for after it — the queue as it stands, what is in the input last —
// at once, in order, so a queued /command still applies before the text
// that follows it.
func (m *tuiModel) sendNow() (tea.Model, tea.Cmd) {
	s := strings.TrimSpace(m.input.Value())
	if s != "" {
		if hint := m.typo.check(s); hint != "" {
			m.push(cDim.Render("  " + hint))
			return m, nil
		}
	}
	// Stopping the task is for a message to go instead; commands alone wait
	// their turn as they would have.
	isText := func(q string) bool { return !isCommandLine(q) }
	if !slices.ContainsFunc(m.queued, isText) && (s == "" || isCommandLine(s)) {
		m.push(cDim.Render("  no message typed to send — esc stops the task"))
		return m, nil
	}
	if s != "" {
		m.recordInput(s)
		m.enqueue(s)
		m.input.SetValue("")
	}
	m.syncViewport()
	return m.cancelRun()
}

// steerNow is ctrl+x ctrl+x: what was typed goes into the running task, on
// its next turn. The queue goes too when it holds no /command; a queued
// command means what follows it was written for after it, so then only the
// input goes.
func (m *tuiModel) steerNow() {
	input := strings.TrimSpace(m.input.Value())
	if input != "" && isCommandLine(input) {
		m.push(cDim.Render("  a command can't steer the task — Enter queues it"))
		return
	}
	if input != "" {
		if hint := m.typo.check(input); hint != "" {
			m.push(cDim.Render("  " + hint))
			return
		}
	}
	takeQueue := !slices.ContainsFunc(m.queued, isCommandLine)
	var parts []string
	if takeQueue {
		parts = append(parts, m.queued...)
	}
	if input != "" {
		parts = append(parts, input)
	}
	text := strings.Join(parts, "\n\n")
	if text == "" {
		m.push(cDim.Render("  nothing typed to steer with"))
		return
	}
	if !m.steerable(text) {
		return
	}
	if takeQueue {
		m.queued = nil
	}
	if input != "" {
		m.recordInput(input)
		m.input.SetValue("")
	}
	m.addSteer(text)
	m.push(cYou.Render("❯ ") + text)
	m.push(cDim.Render("  ↪ steering the running task — it lands on its next turn"))
}

// steerable says whether text can go as a steer note, and why not when it
// can't: a note is text, so an image marked in it would never reach the model.
func (m *tuiModel) steerable(text string) bool {
	if len(m.imagesIn(text)) == 0 {
		return true
	}
	m.push(cDim.Render("  an image can't go into a running task — send it as a plain message: Enter queues it, ctrl+x ctrl+s sends it now"))
	return false
}

// inputTakes reports whether a cursor key moves in the input rather than
// scrolling the log or recalling history: Home and End whenever there is text,
// ↑ and ↓ inside text of several lines until the cursor is on its first or
// last line.
func (m *tuiModel) inputTakes(key string) bool {
	switch key {
	case "home", "end":
		return m.input.Value() != ""
	case "up":
		return m.input.LineCount() > 1 && m.input.Line() > 0
	case "down":
		return m.input.LineCount() > 1 && m.input.Line() < m.input.LineCount()-1
	}
	return false
}

// backslashNewline turns a backslash at the end of the input into a new line when
// Enter is pressed — a newline that needs no terminal setup, where alt+enter
// needs Option set to act as Meta.
func (m *tuiModel) backslashNewline() bool {
	v := m.input.Value()
	if !strings.HasSuffix(v, "\\") {
		return false
	}
	m.input.SetValue(strings.TrimSuffix(v, "\\") + "\n")
	return true
}

// cancelRun is esc while a task runs: cancel it, and force-detach when an
// earlier cancel is still stuck.
func (m *tuiModel) cancelRun() (tea.Model, tea.Cmd) {
	if m.cancel == nil && m.busyMsg != "" {
		// A non-task chore (update / compact / model list) has no cancel
		// hook — saying "cancelling" would be a lie.
		m.push(cDim.Render("  " + m.busyMsg + " can't be cancelled — it finishes on its own"))
		return m, nil
	}
	if m.state == stRunning && m.taskCancelled {
		// Already asked to cancel and it still hasn't stopped — the request
		// is wedged (classic after the laptop sleeps: a dead socket read that
		// ignores cancellation). Force-detach so the UI isn't held hostage.
		return m.forceDetach()
	}
	if m.cancel != nil {
		m.cancel()
	}
	m.taskCancelled = true // a cancelled plan run shouldn't pop the accept-plan prompt
	m.bridge.Abort()       // deny any in-flight approvals so no tool goroutine hangs
	m.push(cDim.Render("  …cancelling  (esc again to force-detach if it's stuck)"))
	if m.pending != nil {
		// The shown approval consumed the single reader; re-arm one so the
		// next task's approvals are still read. Deny it outright: one asked
		// before this task began holds an earlier abort signal, which
		// Abort never closes.
		if m.pending.dismiss != nil {
			close(m.pending.dismiss)
		}
		m.logAnswer(*m.pending, false, "denied · cancelled with the task")
		m.pending = nil
		return m, m.waitApproval()
	}
	return m, nil
}

// afterTask hands control back once a finished task is off the screen: the plan
// handshake for a plan-mode task, else idle — compacting first when the context
// is near its limit — then anything queued. A task that finished behind a modal
// gets the same through finalizeTaskDoneAway when the modal closes.
func (m *tuiModel) afterTask() (tea.Model, tea.Cmd) {
	m.chordX = false // a ctrl+x pressed as the task ended means nothing now
	if m.planTask && !m.taskCancelled && len(m.queued) == 0 {
		// A plan-mode task just proposed a plan — offer the accept→execute handshake.
		m.planTask = false
		m.state = stPlanReview
		m.push("  " + m.attention("▸ PLAN READY") + "  " + m.planReviewKeys() + " (type to refine)")
		return m, nil
	}
	m.planTask = false
	m.state = stIdle
	if m.app.shouldAutoCompact() { // context near the limit — fold it down before draining the queue
		return m, m.startCompact(true, "")
	}
	if len(m.queued) > 0 { // drain the next pending message(s): tasks + /commands
		return m.drainQueue()
	}
	if !m.taskCancelled {
		if h := m.app.rateHint(); h != "" { // at most once per two weeks — see rateHint
			m.push(cDim.Render("  " + h))
		}
	}
	return m, m.input.Focus()
}

// resolveApproval answers the pending approval and restores the state stApprove
// interrupted — unless the foreground task's own completion arrived while the
// prompt was showing (m.taskDoneAway), in which case that deferred completion is
// finalized instead of resuming a "running" that finished behind the modal.
func (m *tuiModel) resolveApproval(ok bool) (tea.Model, tea.Cmd) {
	m.state = m.preApprove
	if m.pending != nil {
		m.pending.reply <- ok
		m.logAnswer(*m.pending, ok, "")
		m.pending = nil
	}
	if model, cmd, drained := m.finalizeTaskDoneAway(); drained {
		return model, cmd
	}
	return m, nil
}

// expireApproval denies the pending approval nobody answered in time. Unlike an
// answer it leaves a panel open over the prompt where it is, and teaches the
// risk model nothing: nobody judged the call.
func (m *tuiModel) expireApproval() (tea.Model, tea.Cmd) {
	if m.state == stApprove {
		m.state = m.preApprove
	}
	if m.pending.expire != nil {
		close(m.pending.expire)
	}
	m.logAnswer(*m.pending, false, "auto-denied · no answer in "+approvalWait())
	m.pending = nil
	// A task that finished behind the prompt is finalized now — also when esc
	// had dropped back to typing, or nothing ever would — but one that finished
	// behind a panel waits for the panel to close, as it would have.
	if m.state == stRunning || m.state == stIdle {
		if model, cmd, drained := m.finalizeTaskDoneAway(); drained {
			return model, tea.Batch(cmd, m.waitApproval())
		}
	}
	return m, m.waitApproval()
}

// approvalLeft is the pending approval's countdown, for the status line.
func (m *tuiModel) approvalLeft() string {
	if m.pending == nil || m.approveBy.IsZero() {
		return ""
	}
	left := max(time.Until(m.approveBy), 0).Round(time.Second)
	return cDim.Render(fmt.Sprintf(" · no in %d:%02d", int(left.Minutes()), int(left.Seconds())%60))
}

// approveSession approves the pending request AND stops asking about its whole
// category for the rest of the session (in-memory; cleared on /new & /clear).
func (m *tuiModel) approveSession() (tea.Model, tea.Cmd) {
	if m.pending == nil {
		return m, nil
	}
	cat := categoryLabel(approvalCategory(m.pending.kind)) + flaggedToo(m.pending.risk)
	if m.pending.risk != "" {
		m.app.allowFlagged(m.pending.kind)
	} else {
		m.app.allowSession(m.pending.kind)
	}
	m.state = m.preApprove
	m.pending.reply <- true
	m.logAnswer(*m.pending, true, "won't ask about "+cat+" again this session")
	m.pending = nil
	if model, cmd, drained := m.finalizeTaskDoneAway(); drained {
		return model, cmd
	}
	return m, nil
}

// hist is the recall ring — the app's per-workspace prompt history, persisted so ↑
// reaches prompts from earlier runs.
func (m *tuiModel) hist() []string { return m.app.promptHist }

// recordInput persists a submitted line to the prompt history and resets the
// browse cursor to "not browsing".
func (m *tuiModel) recordInput(line string) {
	m.app.addPromptHist(line)
	m.histIdx = len(m.app.promptHist)
	m.histDraft = ""
}

// attention renders an unmissable input-needed badge: inverse video on the accent
// color. A handshake waiting for a key must not look like a dim footnote.
func (m *tuiModel) attention(text string) string {
	return lipgloss.NewStyle().Background(m.accent).Foreground(lipgloss.Color("0")).Bold(true).Render(" " + text + " ")
}

// browsing reports whether the input is currently showing a recalled history line.
func (m *tuiModel) browsing() bool { return m.histIdx < len(m.hist()) }

// searchFrom returns the highest index ≤ start whose prompt contains the current
// search query (case-insensitive), or -1 — the reverse-search step.
func (m *tuiModel) searchFrom(start int) int {
	h := m.app.promptHist
	if start >= len(h) {
		start = len(h) - 1
	}
	q := strings.ToLower(m.searchQuery)
	for i := start; i >= 0; i-- {
		if strings.Contains(strings.ToLower(h[i]), q) {
			return i
		}
	}
	return -1
}

// historyPrev recalls an older submitted line into the input (↑).
func (m *tuiModel) historyPrev() {
	h := m.hist()
	if len(h) == 0 {
		return
	}
	if m.histIdx >= len(h) {
		m.histIdx = len(h)
		m.histDraft = m.input.Value() // stash the in-progress line to restore on the way back
	}
	if m.histIdx > 0 {
		m.histIdx--
	}
	m.input.SetValue(h[m.histIdx])
	m.input.CursorEnd()
}

// historyNext walks back toward the newest line, restoring the draft past the end (↓).
func (m *tuiModel) historyNext() {
	h := m.hist()
	if m.histIdx >= len(h) {
		return
	}
	m.histIdx++
	if m.histIdx == len(h) {
		m.input.SetValue(m.histDraft)
	} else {
		m.input.SetValue(h[m.histIdx])
	}
	m.input.CursorEnd()
}

// idleDrain returns to idle after a non-task async op (compact / update / model
// list / skills install) and runs anything the user queued while it worked — the
// same finalization taskDoneMsg does. Without this, a type-ahead submitted during
// such an op sat in the queue until the NEXT task finished (or forever).
func (m *tuiModel) idleDrain() (tea.Model, tea.Cmd) {
	// The background work is over: settings staged in /config while it ran
	// apply now. Only a task's end used to do this, so a change staged during
	// /compact or a skill install stayed "staged" for good.
	var staged tea.Cmd
	if m.cancel == nil {
		staged = m.applyPendingConfig()
	}
	// A panel open over that work stays open — a /model listing or an update
	// landing used to close /config mid-edit. Closing the panel drains.
	if m.state == stConfig || m.state == stAgents {
		m.taskDoneAway = true
		return m, staged
	}
	m.state = stIdle
	if len(m.queued) > 0 {
		model, cmd := m.drainQueue()
		return model, tea.Batch(staged, cmd)
	}
	return m, tea.Batch(staged, m.input.Focus())
}

// drainQueue runs the next pending messages: it executes queued /commands in place
// (continuing to the next) and stops on the first task (going to running) or when a
// command opens a panel / goes async. Called when a task finishes.
func (m *tuiModel) drainQueue() (tea.Model, tea.Cmd) {
	for len(m.queued) > 0 {
		next := m.queued[0]
		m.queued = m.queued[1:]
		if !isCommandLine(next) {
			// Messages typed one after another while the last task ran are one
			// thought: they go as one task, not a task each.
			for len(m.queued) > 0 && !isCommandLine(m.queued[0]) {
				next += "\n\n" + m.queued[0]
				m.queued = m.queued[1:]
			}
		}
		m.syncViewport()                                // it left the pinned queue
		m.push(cYou.Render("❯ ") + redactSecrets(next)) // a queued /ai key carries its token
		if isCommandLine(next) {
			model, cmd := m.runCommand(next)
			m = model.(*tuiModel)
			if cmd != nil || m.state != stIdle { // started a task / opened a panel / went async
				return m, cmd
			}
			continue // synchronous command done → drain the next
		}
		return m, m.runTask(next)
	}
	return m, m.input.Focus()
}

// isCommandLine reports whether a queued message is one of our /commands or a
// bang-shell, not a task to run through the agent.
func isCommandLine(s string) bool {
	return isCommand(s) || strings.HasPrefix(s, "!")
}

func (m *tuiModel) submit(line string) (tea.Model, tea.Cmd) {
	switch {
	case line == "!": // bang alias for /shell
		return m.runCommand("/shell")
	case strings.HasPrefix(line, "!"): // !cmd — run one shell command
		return m, m.runShellCmd(strings.TrimPrefix(line, "!"))
	case isCommand(line):
		return m.runCommand(line)
	}
	m.push(cYou.Render("❯ ") + line)
	return m, m.runTask(line)
}

// runShellCmd runs a single shell command (the !cmd shortcut) in the workspace
// and shows its output — the user's own command, ungated by the agent policy.
func (m *tuiModel) runShellCmd(cmdline string) tea.Cmd {
	cmdline = strings.TrimSpace(cmdline)
	if cmdline == "" {
		return nil
	}
	m.push(cYou.Render("! ") + cmdline)
	dir := m.app.workspace
	shellName := m.app.cfg.Run.Shell
	c := m.app.userShellCommand(context.Background(), cmdline) // built here: cfg is read on the UI goroutine
	return func() tea.Msg {
		c.Dir = dir
		out, _ := c.CombinedOutput()
		return shellCmdMsg{out: strings.TrimRight(tool.Shell(shellName).CleanOutput(string(out)), "\n")}
	}
}

// runDiffCmd runs /diff's git calls off the UI goroutine — same pattern as
// runShellCmd above. /diff shells out (gitOut/mustGit), which used to run
// synchronously, inline in Update, with no timeout: a wedged git subprocess
// (a stuck fsmonitor hook, a hung external diff/merge tool) would freeze
// bubbletea's single event-loop goroutine indefinitely (no rendering, no
// input) — gitOut is now bounded (see gitOutTimeout), but dispatching here
// too means even a merely slow git call (a big repo, a slow disk) can't stall
// the UI. effectiveDir() is snapshotted here, on the UI goroutine, rather
// than read again inside the goroutine: /diff is one of the commands allowed
// to run while a task is already busy (commandWhileBusy), and a /cd typed
// right after would otherwise race a live write of a.workdir against this
// goroutine's read of it.
func (m *tuiModel) runDiffCmd() tea.Cmd {
	dir := m.app.effectiveDir()
	return func() tea.Msg {
		return diffMsg{lines: diffLinesForDir(dir)}
	}
}

func (m *tuiModel) runCommand(line string) (tea.Model, tea.Cmd) {
	cmd, rest := splitCommand(line)
	switch cmd {
	case "/help", "/?":
		m.push(m.renderHelp()...)
	case "/status":
		m.push(m.renderStatus()...)
	case "/context":
		for _, l := range m.app.contextReport().lines(func(c lipgloss.Color, s string) string { return lipgloss.NewStyle().Foreground(c).Render(s) }) {
			m.push("  " + l)
		}
	case "/usage":
		if lines, handled := m.app.usageManage(strings.TrimSpace(rest)); handled {
			m.pushLines(lines)
		} else {
			m.push(m.renderUsage()...)
		}
		return m, nil
	case "/sessions":
		// Bare, it is the one form allowed over a running task (commandWhileBusy):
		// there it stays a listing — a pick would switch the thread under the task.
		if strings.TrimSpace(rest) == "" && m.cancel == nil && m.state == stIdle {
			items := m.app.sessionPickItems()
			if len(items) == 0 {
				m.pushLines(m.app.listSessionsLines())
				return m, nil
			}
			return m.openPick("session", newPicker(items, m.app.cfg.Name))
		}
		lines, switched := m.app.sessionsCommand(rest)
		m.pushLines(lines)
		if switched {
			m.push(m.sessionRecap()...)
		}
		return m, nil
	case "/agents", "/agent":
		m.pushLines(m.app.agentsCommand(m.ctx, rest))
		return m, nil
	case "/login", "/init":
		if err := m.app.reconfigure(); err != nil {
			m.push(cErr.Render("reload failed: " + err.Error()))
			return m, nil
		}
		m.push(cDim.Render("config reloaded from " + config.GlobalPath() + " — edit it or run `ipsupport-code -init` to change the connection"))
		return m, m.detectWindowCmd()
	case "/new": // branch to a NEW session; the current one stays in /sessions
		name, persist := strings.TrimSpace(rest), true
		if name == "" {
			name, persist = m.app.autoSessionName(m.app.cfg.Name), false // scratch thread; don't drift the default name
		}
		hadContent := m.app.ag.SessionLen() > 0 // an empty session isn't saved — don't claim it's in /sessions
		if err := m.app.newNamedSession(name, persist); err != nil {
			m.push(cErr.Render("could not start session: " + err.Error()))
			return m, nil
		}
		m.history = m.history[:0]
		m.wrappedLog.Reset()
		if m.ready {
			m.vp.SetContent("")
		}
		msg := "started a new session “" + m.app.cfg.Name + "”"
		if hadContent {
			msg += " — the previous one is in /sessions"
		}
		m.push(cDim.Render(msg))
		return m, m.detectWindowCmd()
	case "/clear", "/reset": // wipe THIS thread + the screen
		m.app.clearSession()
		m.history = m.history[:0]
		m.wrappedLog.Reset()
		if m.ready {
			m.vp.SetContent("")
		}
		m.push(cDim.Render("cleared — fresh screen, same session"))
	case "/continue":
		// The note a cancelled or cut-off task ends with says "say 'continue'",
		// and /continue is what people type (reported: it went to the model as
		// text, and never completed with Tab). It sends just that, with
		// whatever follows as what to do next.
		text := strings.TrimSpace("continue " + rest)
		m.push(cYou.Render("❯ ") + text)
		return m, m.runTask(text)
	case "/compact":
		return m, m.startCompact(false, rest)
	case "/plan":
		m.push(cDim.Render(m.app.setMode(modePlan)))
	case "/auto":
		m.push(cDim.Render(m.app.setMode(modeAuto)))
	case "/manual":
		m.push(cDim.Render(m.app.setMode(modeManual)))
	case "/license", "/licenses":
		m.pushLines(append(strings.Split(legal.Summary(), "\n"), "", "Full texts: ipsupport-code --license"))
	case "/update":
		if m.app.cfg.Offline {
			m.push(cDim.Render("offline mode is on — /update needs the internet. Run /offline off first."))
			return m, nil
		}
		return m, m.startUpdate(strings.TrimSpace(rest))
	case "/offline":
		m.pushLines(m.app.offlineCommand(rest))
		return m, nil
	case "/cd":
		m.pushLines(m.app.cdCommand(rest))
		return m, nil
	case "/knowledge", "/kb":
		m.pushLines(m.app.knowledgeCommand(rest))
		return m, nil
	case "/mcp":
		// Off the UI thread: a not-yet-connected server's launch is approval-gated
		// (mcpClient → approveGated → the bridge), which blocks until Update
		// delivers an approvalMsg and the user answers it. Update runs on a single
		// goroutine, so calling mcpList inline here would wait on an answer only
		// Update can deliver — deadlocking the whole TUI. Dispatched as a tea.Cmd,
		// the blocking connect (and its approval wait) runs on ITS OWN goroutine
		// while Update keeps servicing waitApproval/keys as normal; the catalog
		// comes back via mcpMsg on a later Update call. /mcp can also be run while
		// a real task is busy (see commandWhileBusy), so — like windowMsg — this
		// must not touch m.state: pushing the result is all it does.
		//
		// servers is captured HERE, synchronously on the UI goroutine, before that
		// tea.Cmd's goroutine starts — mcpList must never read a.cfg.McpServers
		// live from it. This bare form doesn't set m.state busy, so nothing stops
		// the user from immediately running /login or /init, and reconfigure()
		// reassigns a.cfg wholesale with no lock: a live read racing that write.
		// Same capture-before-dispatch pattern as spawnPlan (resolveSpawn).
		ctx := m.ctx
		servers := m.app.cfg.McpServers
		return m, func() tea.Msg { return mcpMsg{text: m.app.mcpList(ctx, servers)} }
	case "/rewind":
		m.openRewind()
		return m, nil
	case "/reflect":
		m.pushLines(m.app.reflectCommand(rest))
		return m, nil
	case "/risk":
		m.pushLines(m.app.riskCommand(rest))
	case "/telemetry":
		m.pushLines(m.app.telemetryCommand(rest))
	case "/rate":
		lines, send := m.app.rateCommand(rest)
		m.pushLines(lines)
		if send != nil {
			ctx := m.ctx
			return m, func() tea.Msg { return rateDoneMsg{lines: send(ctx)} }
		}
		return m, nil
	case "/goal":
		if text, ok := m.app.launchGoalText(rest); ok {
			m.app.setGoal(text)
			m.push(cDim.Render("  " + m.app.goalSetLine()))
			m.push(cYou.Render("❯ ") + text)
			return m, m.runTask(text)
		}
		m.pushLines(m.app.goalCommand(rest))
		return m, nil
	case "/history":
		m.pushLines(m.app.historyCommand(rest))
		return m, nil
	case "/budget":
		m.pushLines(m.app.budgetCommand(rest))
		return m, nil
	case "/jobs":
		m.pushLines(m.app.jobsCommand(rest))
		return m, nil
	case "/snip":
		if act := m.app.snip(rest); act.recall != "" {
			m.input.SetValue(act.recall) // pull the template into the input to edit & send
			m.input.CursorEnd()
		} else {
			m.pushLines(act.lines)
		}
		return m, nil
	case "/steer": // idle: the note is pinned and steers the next run you start
		if m.steerable(rest) {
			m.addSteer(rest)
		}
		return m, nil
	case "/btw": // idle: no running task — answer the side question right away
		if q := strings.TrimSpace(rest); q != "" {
			m.push(cDim.Render("  ✦ by the way — asking on the side…"))
			// Snapshot the session AND capture the agent + tracer HERE,
			// synchronously, before launching the goroutine. The history/system
			// snapshot guards against a /clear or session switch run from the
			// idle prompt while the goroutine is still in flight (mutates
			// a.history/a.system with no lock); capturing a.ag and a.tracer
			// guards the same goroutine against /model, /permissions, /new, etc.
			// — all of which call wire(), which reassigns a.ag and a.tracer with
			// no lock on every call. Same pattern as resolveSpawn's tracer
			// capture (see spawnPlan): the goroutine must never read a.ag/a.tracer
			// live again.
			ag, tracer := m.app.ag, m.app.tracer
			base := append([]llm.Message{llm.System(ag.System())}, ag.History()...)
			go func() {
				answer := ag.AnswerAside(m.ctx, base, q)
				if tracer != nil {
					tracer.Emit("aside", map[string]any{"q": q, "a": answer})
				}
			}()
		} else {
			m.push(cDim.Render("  usage: /btw <question> — a quick answer, no tools"))
		}
		return m, nil
	case "/diff":
		return m, m.runDiffCmd()
	case "/reasoning":
		m.pushLines(m.app.reasoningCommand(rest))
		return m, nil
	case "/ai":
		// Over a running task, or behind other work (a /model lookup has no
		// cancel), it stays the listing: a pick would switch under it.
		if strings.TrimSpace(rest) == "" && m.cancel == nil && m.state == stIdle {
			return m.openPick("provider", newPicker(m.app.providerPickItems(), m.app.providerName()))
		}
		m.pushLines(m.app.aiCommand(rest))
		return m, m.detectWindowCmd() // re-detect the window off-thread after a switch
	case "/config":
		m.openConfig()
		return m, nil
	case "/model":
		act, name := m.app.activeLLM(), m.app.providerName()
		arg := strings.TrimSpace(rest)
		if arg == "" {
			model, _ := m.openPick("model", picker{loading: true, free: true})
			return model, m.fetchModelsCmd()
		}
		m.state = stRunning
		m.taskStart = time.Now()
		verb := "listing models on " + name
		if arg != "" {
			verb = "finding \"" + arg + "\" on " + name
		}
		m.busyMsg = verb
		m.push(cDim.Render("  " + verb + "…"))
		ctx, ep := m.ctx, m.app.modelEpoch.Load()
		return m, func() tea.Msg {
			c, cancel := context.WithTimeout(ctx, 8*time.Second)
			defer cancel()
			if arg == "" {
				return modelsMsg{lines: modelLines(c, act, name)}
			}
			setTo, lines := resolveModelArg(listModelIDs(c, act), arg)
			return modelsMsg{setTo: setTo, lines: lines, epoch: ep}
		}
	case "/shell", "/sh":
		sh := m.app.shellPath()
		c := tool.Shell(m.app.cfg.Run.Shell).InteractiveCommand(context.Background())
		c.Dir = m.app.workspace
		m.push(cDim.Render("  ⇲ dropping to " + sh + " — exit to return"))
		return m, tea.ExecProcess(c, func(error) tea.Msg { return shellDoneMsg{} })
	case "/skills":
		return m.skillsCmd(rest)
	case "/permissions", "/perms":
		m.pushLines(m.app.permissionsCommand(rest))
		return m, nil
	case "/color":
		m.setColor(rest)
	case "/rename":
		m.rename(rest)
	case "/loop":
		interval, max, goal, ok := parseLoop(rest)
		if !ok {
			m.push(cDim.Render(loopUsage))
			return m, nil
		}
		m.push(cYou.Render("❯ /loop "+loopLabel(interval, max)+" ") + goal)
		return m, m.runLoop(interval, max, goal)
	case "/exit", "/quit":
		return m, tea.Quit
	default:
		m.push(cDim.Render("unknown command " + cmd + " — try /help"))
	}
	return m, nil
}

// skillsCmd runs a /skills subcommand. install hits the network, so it runs off
// the UI thread (like /compact) and re-wires on the result; the rest are instant
// local filesystem ops.
func (m *tuiModel) skillsCmd(rest string) (tea.Model, tea.Cmd) {
	if m.app.skills == nil {
		m.push(cDim.Render("skills unavailable"))
		return m, nil
	}
	if sub, arg := splitCommand(rest); sub == "install" || sub == "add" {
		if strings.TrimSpace(arg) == "" {
			m.push(cDim.Render("usage: /skills install <url|git>"))
			return m, nil
		}
		m.state = stRunning
		m.taskStart = time.Now()
		m.busyMsg = "installing " + arg
		// A cancelable context + m.cancel set, exactly like startCompact: every
		// "is something running behind this" guard (the /config panel's, esc's
		// own busyMsg-can't-cancel check) keys off m.cancel != nil, and without
		// this esc during an install was a silent no-op (no cancel, no "can't
		// be cancelled" message either) — and /config could race a fresh wire()
		// against the install goroutine's mutation of a.skills.
		ctx, cancel := context.WithCancel(m.ctx)
		m.cancel = cancel
		src := arg
		m.push(cDim.Render("installing " + src + " …"))
		ep := m.epoch // captured synchronously so a later force-detach can't shift it
		return m, func() tea.Msg {
			names, err := m.app.skills.Install(ctx, src)
			return skillsMsg{names: names, err: err, epoch: ep}
		}
	}
	m.pushLines(m.app.skillsCommand(m.ctx, rest))
	return m, nil
}

// pushLines appends plain command-output lines to the log, dimmed.
func (m *tuiModel) pushLines(lines []string) {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = cDim.Render(l)
	}
	m.push(out...)
}

// commandWhileBusy handles a /command typed while a task is running: exit quits
// now, read-only commands run now, everything else waits — so you never have to
// sit through "thinking" just to leave or peek. (To queue a follow-up task, just
// type it — plain text is queued as type-ahead.)
func (m *tuiModel) commandWhileBusy(line string) (tea.Model, tea.Cmd) {
	cmd, rest := splitCommand(line)
	// A reasoning level goes into the running task's requests at once (see livetune.go).
	if cmd == "/reasoning" && strings.TrimSpace(rest) != "" && m.reasoningWhileBusy(rest) {
		return m, nil
	}
	switch cmd {
	case "/exit", "/quit":
		return m, tea.Quit
	case "/status", "/context", "/help", "/?", "/color", "/diff", "/history", "/jobs", "/snip", "/license", "/licenses":
		// Always safe: pure info (incl. /history <filter> and the read-only /diff),
		// /color which only recolors the frame, or /snip (edits the input / its own
		// store, never the running stack).
		return m.runCommand(line)
	case "/steer":
		// Steer the LIVE task without stopping it: buffer the note for the model's
		// next turn and pin it above the input — never into the scrolling log.
		if m.steerable(rest) {
			m.addSteer(rest)
		}
		return m, nil
	case "/btw":
		// A quick SIDE question — the agent answers it in one no-tools turn between
		// steps and keeps working; the answer arrives as an "aside" event.
		if m.app.addAside(rest) {
			m.push(cDim.Render("  ✦ by the way — answering on the side, then back to it…"))
		} else {
			m.push(cDim.Render("  usage: /btw <question>"))
		}
		return m, nil
	case "/config":
		// Open the settings panel OVER the running task. Changes are STAGED rather
		// than refused — applying one now would re-wire the agent the task is using
		// — and replay when the task ends (see configActivate). The panel stays put
		// when the task ends, and it finalizes (queue drain) on close.
		m.openConfig()
		return m, nil
	case "/usage", "/sessions", "/agents", "/agent", "/skills", "/permissions",
		"/budget", "/reasoning", "/goal", "/ai", "/knowledge", "/kb", "/mcp",
		"/offline", "/cd", "/reflect", "/risk":
		// The bare form is a read-only report/listing; a subcommand may mutate or
		// re-wire the running stack, so defer those until the task finishes.
		if strings.TrimSpace(rest) == "" {
			return m.runCommand(cmd)
		}
	}
	// Defer it into the queue (drained in order when the task finishes) — don't drop it.
	m.queued = append(m.queued, line)
	m.syncViewport()
	m.push(cDim.Render("queued — " + cmd + " runs when the current task finishes"))
	return m, nil
}

// rename changes the display name and persists it to the user config.
func (m *tuiModel) rename(name string) {
	if name = strings.TrimSpace(name); name == "" {
		m.push(cDim.Render("usage: /rename <new name>"))
		return
	}
	m.app.cfg.Name = name
	if err := config.SaveGlobal(name, m.app.cfg.LLM); err != nil {
		m.push(cErr.Render("could not save name: " + err.Error()))
		return
	}
	if err := m.app.wire(); err != nil { // rebind the archiver/history-tool to the new name
		m.push(cErr.Render("could not rebind session: " + err.Error()))
		return
	}
	m.push(m.accentBold().Render("renamed → " + name))
}

// setSuggestion shows a model-proposed next step (parsed from the final answer's
// NEXT: line) as Tab-acceptable ghost text in the empty input — and only there.
// It used to be printed into the log as well ("✦ next: … (Tab)"), where it
// stayed for good after the suggestion was taken or the next task had begun.
// The ghost text goes as soon as either happens.
func (m *tuiModel) setSuggestion(text string) {
	m.suggestion = text
	m.input.Placeholder = "✦ next: " + text + "   (Tab to accept)"
}

// startUpdate self-updates from GitHub in the background. An optional
// "stable"/"nightly" arg switches and saves the channel. The binary is replaced
// in place; a restart picks it up.
func (m *tuiModel) startUpdate(arg string) tea.Cmd {
	if by, cmd := selfupdate.PackageManager(); cmd != "" {
		m.push(cDim.Render("  installed with " + by + " — update it with: " + cmd))
		return nil
	}
	channel := m.app.cfg.Channel
	if channel == "" {
		channel = selfupdate.Stable
	}
	arg = strings.TrimLeft(arg, "-") // --nightly, as the CLI's update takes it
	if arg == selfupdate.Stable || arg == selfupdate.Nightly {
		if arg != channel {
			channel = arg
			if err := config.SaveChannel(channel); err != nil {
				m.push(cErr.Render("  channel not saved (this update still uses " + channel + "): " + err.Error()))
			} else {
				m.app.cfg.Channel = channel
				m.push(cDim.Render("  channel set to " + channel))
			}
		}
	} else if arg != "" {
		m.push(cDim.Render("usage: /update [stable|nightly]"))
		return nil
	}
	m.state = stRunning
	m.taskStart = time.Now()
	m.busyMsg = "⬆ updating (" + channel + ")"
	m.push(cDim.Render("  ⬆ checking the " + channel + " channel…"))
	ctx, cur := m.ctx, version
	return func() tea.Msg {
		c, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		rel, err := selfupdate.Latest(c, selfupdate.Repo, channel, http.DefaultClient)
		switch {
		case err != nil:
			return updateDoneMsg{"update failed: " + err.Error()}
		case rel.Version == cur:
			return updateDoneMsg{"already up to date — " + cur + " (" + channel + ")"}
		}
		path, err := selfupdate.Apply(c, rel, http.DefaultClient)
		if err != nil {
			return updateDoneMsg{"update failed: " + err.Error()}
		}
		return updateDoneMsg{"updated to " + rel.Version + " — restart to use it (" + path + ")"}
	}
}

// startCompact folds the session into a summary in the background (manual via
// /compact, or auto when the context nears the limit), ending with
// compactDoneMsg.
func (m *tuiModel) startCompact(auto bool, focus string) tea.Cmd {
	m.state = stRunning
	m.taskStart = time.Now()
	m.busyMsg = "compacting the session"
	_, c := m.app.client.Usage()
	m.startTok = c
	if auto {
		m.push(cDim.Render("  ⓘ context near limit — auto-compacting to free room"))
	}
	// A cancelable context + m.cancel set, exactly like startTask: every
	// "is something running behind this" guard (the /config panel's, esc's
	// own busyMsg-can't-cancel check) keys off m.cancel != nil, and without
	// this a compact left them thinking nothing was running — /config, then
	// esc, dropped straight to idle while Compact's goroutine kept mutating
	// a.history in the background, racing whatever a NEW task did meanwhile.
	// This also makes esc able to interrupt a runaway compact, which it
	// couldn't before (Compact(ctx) already forwards ctx into its LLM call).
	ctx, cancel := context.WithCancel(m.ctx)
	m.cancel = cancel
	ep := m.epoch // captured synchronously so a later force-detach can't shift it
	return func() tea.Msg {
		n, err := m.app.ag.Compact(ctx, m.app.compactFocus(focus))
		return compactDoneMsg{n: n, err: err, epoch: ep}
	}
}

// startTask flips to running state with a fresh cancelable context and abort
// signal, returning both so the caller's goroutine can defer the cancel.
func (m *tuiModel) startTask() (context.Context, context.CancelFunc) {
	// A learning pass still running is deliberately LEFT running. It competes with
	// this task for the same local model, so the task does wait behind it — but a
	// cancelled pass is a task's lessons lost for good, and that is the worse
	// trade. The status line says "✦ learning" while both are in flight so the
	// wait is explained rather than mysterious, and the result is held until this
	// task ends (see the reflectDoneMsg handler).
	m.state = stRunning
	m.taskStart = time.Now()
	m.busyMsg = "" // a real model task → "thinking", not a labelled chore
	m.judging = false
	m.subs = nil // no sub-agents from a previous task linger
	_, c := m.app.client.Usage()
	m.startTok = c // count completion (generated) tokens for this task
	m.suggestion = ""
	m.input.Placeholder = defaultPlaceholder
	m.bridge.arm()                     // fresh abort signal so a previous cancel doesn't deny this task's approvals
	m.planTask = m.app.planMode.Load() // remember so we can offer accept-plan when it finishes
	m.taskCancelled = false
	m.chordX = false
	m.epoch = m.app.taskEpoch.Add(1) // this run's identity — a force-detach bumps it to orphan the run
	tctx, cancel := context.WithCancel(m.ctx)
	m.cancel = cancel
	return tctx, cancel
}

// forceDetach abandons a wedged task's goroutine (a stuck request that ignored
// cancellation) and returns the UI to idle IMMEDIATELY. It orphans the stuck
// agent (Detach → its emit/remember become no-ops) and swaps in a FRESH agent
// carrying the same history (via wire), so a new task shares no state with the
// zombie. Bumping the epoch makes the zombie's eventual taskDoneMsg/side-effects
// no-ops too. Nothing blocks; the queue drains onto the fresh agent.
func (m *tuiModel) forceDetach() (tea.Model, tea.Cmd) {
	old := m.app.ag
	old.Detach()              // silence the wedged run (emit/remember → no-ops)
	old.KeepProgress()        // full memory: the fresh agent goes on from what it had done
	m.app.requeueMidRunJobs() // job results it took never reach history — the fresh agent gets them
	// Before the fresh agent is built: a mode the run took is in the app's
	// mode by now, and one it did not is ours to apply (takeMode's lock).
	queued := m.app.popQueuedMode()
	m.app.taskEpoch.Add(1) // orphan its run: its taskDoneMsg + side effects are stale now
	m.epoch = m.app.taskEpoch.Load()
	if err := m.app.wire(); err != nil {
		old.Reattach() // couldn't spin up a fresh agent — fall back to the old one
		m.push(cErr.Render("  ⚠ couldn't fully detach: " + err.Error()))
	}
	m.state = stIdle
	m.cancel = nil
	m.retry = nil
	m.restoreSteers() // the abandoned run will never take them
	m.pendingMode = nil
	if queued != nil { // nor a mode chosen for it: it applies now, not on the fresh agent's first turn
		m.push(cDim.Render("  " + m.app.setMode(*queued)))
	}
	m.busyMsg = ""
	m.taskCancelled = false
	staged := m.applyPendingConfig() // a detached run emits no taskDoneMsg — don't strand staged settings
	m.push(cErr.Render("  ⚠ force-detached") + cDim.Render(" — abandoned the stuck request; you're clear to work."))
	model, cmd := m.drainQueue() // run anything queued, on the fresh agent
	return model, tea.Batch(staged, cmd)
}

// runTask runs a single goal in the background, streaming via the bridge and
// ending with taskDoneMsg.
func (m *tuiModel) runTask(goal string) tea.Cmd {
	tctx, cancel := m.startTask()
	m.app.maybeRewireHistoryTool() // must run here, on this goroutine, before the task's own goroutine starts — see its doc
	images := m.imagesIn(goal)
	ep := m.epoch // captured synchronously so a later force-detach can't shift it
	return func() tea.Msg {
		defer cancel()
		tr, learn := m.app.runTaskWithImages(tctx, goal, images, ep)
		return taskDoneMsg{epoch: ep, tr: tr, reflect: learn}
	}
}

// startReflect runs the post-task learning pass on its own goroutine and brings
// the result back as a reflectDoneMsg for the UI to apply. Splitting it this way
// is the whole point: the pass is two more model calls on a local box — a minute
// and a half was normal — and it used to sit between the finished answer and the
// prompt coming back. The LLM half runs here; every write it implies happens on
// the UI goroutine, which owns those stores.
func (m *tuiModel) startReflect(done taskDoneMsg) tea.Cmd {
	if !done.reflect {
		return nil
	}
	job := m.app.prepareReflect() // resolved HERE: it reads a.cfg maps the panel writes
	if job == nil {               // /reflect off
		return nil
	}
	// Rooted at m.ctx, not the task's context, and nothing else cancels it: the
	// task's context is already cancelled by the time this runs (runTask defers
	// cancel()), and a pass that outlives its task is meant to finish.
	m.learning = true
	ctx, tr := m.ctx, done.tr
	return func() tea.Msg {
		return reflectDoneMsg{res: m.app.runReflect(ctx, job, tr)}
	}
}

// runLoop re-runs a goal on an interval: it runs once, waits interval, runs
// again, until max iterations (0 = until stopped) or the user cancels (esc).
func (m *tuiModel) runLoop(interval time.Duration, max int, goal string) tea.Cmd {
	tctx, cancel := m.startTask()
	m.app.maybeRewireHistoryTool() // must run here, on this goroutine, before the task's own goroutine starts — see its doc
	ep := m.epoch
	return func() tea.Msg {
		defer cancel()
		for i := 0; max == 0 || i < max; i++ {
			if i > 0 {
				select {
				case <-tctx.Done():
					return taskDoneMsg{epoch: ep}
				case <-time.After(interval):
				}
			}
			if tctx.Err() != nil {
				break
			}
			m.bridge.Emit("loop", map[string]any{"i": i + 1, "max": max, "every": interval.String()})
			// Inline here, unlike runTask: a loop holds the UI busy across every
			// iteration regardless, so there is no prompt to hand back early, and
			// each iteration's lessons should reach the store before the next one
			// builds its prompt.
			if tr, learn := m.app.runTaskStreaming(tctx, goal, ep); learn {
				m.app.reflectAndStore(tctx, tr)
			}
			// runLoop emits taskDoneMsg only once, after every iteration — the
			// per-task auto-compact check in the taskDoneMsg handler never fires
			// mid-loop, so check inline here instead, exactly like runOne does
			// synchronously for the plain (non-TUI) path.
			if m.app.shouldAutoCompact() {
				if n, err := m.app.ag.Compact(tctx, m.app.compactFocus("")); err == nil && n > 0 {
					m.app.saveSession()
				}
			}
		}
		return taskDoneMsg{epoch: ep}
	}
}

func (m *tuiModel) View() string {
	if tuiDebugTiming {
		start := time.Now()
		defer func() {
			if d := time.Since(start); d > tuiDebugTimingThreshold {
				fmt.Fprintf(os.Stderr, "[timing] View took %v\n", d)
			}
		}()
	}
	if !m.ready {
		return "loading…"
	}
	m.syncInputHeight()          // grow/shrink the input box to its content before layout
	_, c := m.app.client.Usage() // c = cumulative completion (generated) tokens

	var status string
	switch {
	case m.state == stChooseSession:
		status = cDim.Render("welcome back — pick up a session, or start fresh")
	case m.state == stAgents:
		status = cDim.Render("sub-agent profiles — models the assistant can delegate to")
	case m.state == stPick:
		status = cDim.Render(m.pickTitle())
	case m.state == stRewind:
		status = cDim.Render("rewind — ↑↓ pick a step, enter to return there, esc to cancel")
	case m.state == stConfig:
		switch { // /config is the one panel that can sit over a live task
		case m.pending != nil:
			status = m.attention("⚠ APPROVAL WAITING") + cDim.Render(" behind this panel — esc, then answer it") + m.approvalLeft()
		case m.cancel != nil:
			status = cDim.Render("settings — a task is running: tuning applies now, other changes when it ends · esc back to it")
		default:
			status = cDim.Render("settings — changes apply and save as you make them")
		}
	case m.state == stPlanReview:
		// Waiting for a keypress — animated spinner + inverse badge, NOT a dim footnote.
		status = m.spin.View() + " " + m.attention("▸ PLAN READY") + "  " + m.planReviewKeys()
	case m.state == stGoalResume:
		status = m.spin.View() + " " + m.attention("◎ RESUME GOAL") + "  enter: resume · esc: not now"
	case m.state == stHistSearch:
		match := cDim.Render("(no match)")
		if m.searchIdx >= 0 {
			match = cBot.Render("→ " + oneLine(m.app.promptHist[m.searchIdx], 56))
		}
		status = cToolCall.Render("(reverse-search) ") + m.accentBold().Render("`"+m.searchQuery+"`") + "  " + match +
			cDim.Render("  · ctrl+r older · enter use · esc cancel")
	case m.state == stApprove:
		status = m.approvePrompt()
	case m.pending != nil:
		// Waiting for a keypress (though you can keep typing) — same unmissable
		// badge as RESUME GOAL / PLAN READY, not a dim line indistinguishable from
		// the routine "⚙ run shell" / "⚙ file write" tool-call chatter above it.
		status = m.attention("⚠ APPROVAL NEEDED") + cDim.Render(" — ↑ to answer (y / n / a) · typing goes to the input") + m.approvalLeft()
	case m.state == stRunning:
		if m.retry != nil {
			remain := time.Until(m.retry.until).Truncate(100 * time.Millisecond)
			if remain < 0 {
				remain = 0
			}
			status = cErr.Render(fmt.Sprintf("⟳ retrying (attempt %d) — backing off, %s left", m.retry.attempt, remain))
		} else if m.busyMsg != "" {
			// Non-task work (update / compact / model list) — label it as itself,
			// not "thinking" (which reads as the model running).
			elapsed := time.Since(m.taskStart).Truncate(time.Second)
			status = m.spin.View() + cToolCall.Render(fmt.Sprintf(" %s… (%s)", m.busyMsg, elapsed))
		} else {
			raw := time.Since(m.taskStart)
			elapsed := raw.Truncate(time.Second)
			gen := c - m.startTok // completion tokens generated this task
			// Until the first token streams (the model is still reading the
			// prompt) show just the clock — a stuck "↑0 tok" reads as broken.
			detail := elapsed.String()
			if gen > 0 {
				detail = fmt.Sprintf("%s · ↑%s tok", elapsed, humanK(gen))
				// A rate over the first instant is too noisy to be useful (a
				// couple of tokens over a fraction of a second reads as an
				// absurd spike) — only show it once there's enough elapsed
				// time for the average to have settled down.
				if raw > 2*time.Second {
					detail += fmt.Sprintf(" (%.1f tok/s)", float64(gen)/raw.Seconds())
				}
			}
			doing := "thinking…"
			if m.judging {
				doing = "⚖ judge checking the goal…"
			}
			status = m.spin.View() + cToolCall.Render(fmt.Sprintf(" %s · %s (%s)", m.app.providerModel(), doing, detail))
			if meter := m.ctxMeter(); meter != "" { // watch the window fill during a long task
				status += cDim.Render(" · ") + meter
			}
			if m.learning {
				// The previous task's pass is still on the model. This task is
				// genuinely queued behind it — say so, rather than letting it look
				// like the model simply got slow.
				status += cDim.Render(" · ✦ learning")
			}
		}
	default:
		// ctx = size of the last prompt vs the window (auto-compacts as it fills);
		// ↑ = tokens the model generated this whole session.
		act := m.app.activeLLM()
		ctxStr := humanK(m.app.ag.PromptTokens()) // main turns only — see ctxMeter
		if act.ContextWindow > 0 {
			ctxStr += "/" + humanK(act.ContextWindow)
		}
		meter := ""
		if s := m.ctxMeter(); s != "" {
			meter = cDim.Render(" · ") + s
		}
		ready := "ready"
		if m.learning { // the task is done and the prompt is yours — this is the pass behind it
			ready = "ready · ✦ learning…"
		}
		status = cDim.Render(fmt.Sprintf("%s · %s · ctx %s", m.app.providerModel(), filepath.Base(m.app.effectiveDir()), ctxStr)) +
			meter + m.goalBadge() + cDim.Render(fmt.Sprintf(" · ↑%s · %s", humanK(c), ready))
	}

	bottom := m.modeLine()
	switch {
	case m.state == stApprove:
		bottom = cDim.Render("  y approve · n deny · a allow session · ←→ + enter · esc back to typing")
	case m.pending != nil:
		bottom = m.modeLine() + cDim.Render("  · ↑ to answer the approval")
	case m.state == stRunning:
		bottom += cDim.Render("  · esc cancels · ctrl+t thinking")
	case m.state == stAgents:
		bottom = cDim.Render(m.agentsHint())
	case m.state == stPick:
		bottom = cDim.Render("  ↑↓ move · pgup/pgdn page · type to filter · enter pick · esc cancel")
	case m.state == stRewind:
		bottom = cDim.Render("  ↑↓ move · enter rewind here · esc cancel")
	}

	frame := lipgloss.NewStyle().Foreground(m.accent)
	var subs, below []string
	if sub := m.renderSubs(); sub != "" { // live sub-agent lines, above the status
		subs = append(subs, fitWidth(sub, m.width))
	}
	below = append(below, fitWidth(status, m.width))
	below = append(below, m.thinkingView()...) // ctrl+t: the model's live reasoning text
	for _, l := range m.steerView() {          // /btw asides, pinned above the input
		below = append(below, fitWidth(l, m.width))
	}
	below = append(below, m.stagedView()...) // /config changes waiting for the task to end
	below = append(below, m.queuedView()...) // pinned just above the input
	input := m.input.View()
	if m.state == stApprove {
		// Only ↑ gets here (the prompt never takes focus by itself). The keys
		// answer the prompt now, not the input: grey it out, typed text and
		// all, and drop its cursor so it doesn't look live. esc brings it back.
		input = cDim.Render(ansi.Strip(input))
	}
	below = append(below, m.topRule(frame), input, frame.Render(strings.Repeat("─", m.width)), fitWidth(bottom, m.width))
	// The approval panel, pinned under the log while it waits, gets what the
	// rest leaves of the screen less a few rows of log: the input and the
	// sub-agent/thinking rows grow, and a frame taller than the screen has its
	// log drawn over. Reported: a tall panel hid the end of the command before.
	rest := lipgloss.Height(strings.Join(append(slices.Clone(subs), below...), "\n"))
	var panel []string
	for _, l := range m.approvalPanel(m.height - 1 - rest - minLogRows) {
		panel = append(panel, fitWidth(l, m.width))
	}
	below = slices.Concat(subs, panel, below)

	var content string
	switch m.state {
	case stConfig:
		content = m.renderConfigPanel()
	case stChooseSession:
		content = m.renderChooser()
	case stAgents:
		content = m.renderAgentsPanel()
	case stPick:
		content = m.renderPickPanel()
	case stRewind:
		content = m.renderRewindPanel()
	default:
		// The log gets what the rows below leave of the screen (less the one
		// row of margin), measured — viewportHeight only knows the queue and
		// the input, not the sub-agent, thinking and /btw rows. A frame taller
		// than the screen has its log's last rows drawn over.
		if h := max(m.height-1-lipgloss.Height(strings.Join(below, "\n")), 1); m.height > 0 && h != m.vp.Height {
			atBottom := m.vp.AtBottom()
			m.vp.Height = h
			if atBottom {
				m.vp.GotoBottom()
			}
		}
		content = m.vp.View()
	}
	parts := append([]string{content}, below...)
	// No carriage return may reach the terminal. Lines are padded to the
	// terminal's width, and a \r sends the cursor back so the padding blanks the
	// text instead of following it. Every line a Windows program prints, and
	// every line of a CRLF file's diff, ends in one.
	return strings.ReplaceAll(strings.Join(parts, "\n"), "\r", "")
}

// approvePrompt renders the Yes/No selector shown while answering an approval,
// on ONE row no wider than the terminal, right under the approval panel. It
// used to be ~160 columns whatever the width: on Windows that row wrapped,
// the frame came out taller than the screen, and the selector was drawn over
// the command. Nor does it repeat the request: the panel just above shows it
// whole, with its kind and risk. When room runs out the hints shorten, then
// go; Yes/No and the countdown always stay.
func (m *tuiModel) approvePrompt() string {
	yes, no := cDim.Render("  Yes  "), cDim.Render("  No  ")
	if m.approveChoice {
		yes = cOk.Bold(true).Render("  ▸Yes  ")
	} else {
		no = cErr.Bold(true).Render("  ▸No  ")
	}
	head, left := m.attention("⚠ APPROVE")+yes+no, m.approvalLeft()
	w := m.width
	if w <= 0 {
		w = 160
	}
	for _, hint := range []string{"  (a = allow all this session · ↓ back)", "  (a = all · ↓ back)", ""} {
		if row := head + cDim.Render(hint) + left; lipgloss.Width(row) <= w {
			return row
		}
	}
	return fitWidth(head+left, w)
}

// fitWidth clips every line of s to w display columns. A line wider than the
// terminal wraps there, the frame comes out taller than the layout counted,
// and the rows below get drawn over the log.
func fitWidth(s string, w int) string {
	if w <= 0 {
		return s
	}
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		if ansi.StringWidth(l) > w {
			lines[i] = ansi.Truncate(l, w, "…")
		}
	}
	return strings.Join(lines, "\n")
}

// modeLine is the bottom indicator: auto (executes), plan (proposes only) or
// manual (asks before every change), cycled with shift+tab — the same
// affordance as Claude Code.
func (m *tuiModel) modeLine() string {
	switch m.app.mode() {
	case modePlan:
		return "  " + m.accentBold().Render("⏸ plan mode on") + cDim.Render("  (shift+tab to cycle · read-only, it proposes)")
	case modeManual:
		return "  " + m.accentBold().Render("✋ manual mode on") + cDim.Render("  (shift+tab to cycle · asks before every change)")
	}
	return "  " + cOk.Render("⏵⏵ auto mode on") + cDim.Render("  (shift+tab to cycle)")
}

// topRule draws "────…──── <name> ──" with the label pinned right, in the
// current accent color.
func (m *tuiModel) topRule(frame lipgloss.Style) string {
	label := m.app.cfg.Name
	if label == "" {
		label = "ipsupport-code"
	}
	right := " " + label + " ──"
	n := m.width - lipgloss.Width(right)
	if n < 0 {
		n = 0
	}
	return frame.Render(strings.Repeat("─", n)+" ") + frame.Bold(true).Render(label) + frame.Render(" ──")
}

// setColor changes the frame accent: a name, a raw 0-255 code, or cycle on empty.
// settingNote is the log line of the last setting changed, kept so the next
// change to the same setting rewrites it, from where it first was, instead
// of adding a line. Reported: cycling the color wrote a line a press.
type settingNote struct {
	key, from string
	at        int    // its index in m.history
	row       string // as pushed
}

// noteSetting logs that key went from from to to, as format draws it. If the
// last line in the log is this setting's own, it is rewritten instead, still
// from the value it started at.
func (m *tuiModel) noteSetting(key, from, to string, format func(from, to string) string) {
	if n := m.lastSetting; n != nil && n.key == key && n.at == len(m.history)-1 {
		row := format(n.from, to)
		if m.replaceRows(n.at, []string{n.row}, []string{row}) != nil {
			n.row = row
			return
		}
	}
	row := format(from, to)
	m.lastSetting = &settingNote{key: key, from: from, at: len(m.history), row: row}
	m.push(row)
}

func (m *tuiModel) setColor(arg string) {
	arg = strings.ToLower(strings.TrimSpace(arg))
	wasAccent, wasIdx := m.accent, m.accentIdx
	switch {
	case arg == "":
		m.accentIdx = (m.accentIdx + 1) % len(colorCycle)
		m.accent = lipgloss.Color(colorCycle[m.accentIdx])
	case colorNames[arg] != "":
		m.accent = lipgloss.Color(colorNames[arg])
	default:
		m.accent = lipgloss.Color(arg) // raw ANSI 256 code
	}
	if err := config.SaveColor(string(m.accent)); err != nil {
		m.accent, m.accentIdx = wasAccent, wasIdx // shown only once it is on disk
		m.push(cErr.Render("  could not persist: " + err.Error()))
		return
	}
	style := lipgloss.NewStyle().Foreground(m.accent)
	m.noteSetting("color", colorLabel(wasAccent), colorLabel(m.accent), func(from, to string) string {
		if from == to {
			return style.Render("frame color back to " + to)
		}
		return style.Render("frame color: " + from + " → " + to)
	})
}

func (m *tuiModel) viewportHeight() int {
	// The pinned queue region and the (variable-height) input both eat into the
	// log height so nothing overflows the screen.
	if h := m.height - chromeFixed - m.inputLines - len(m.queuedView()) - len(m.stagedView()); h > 0 {
		return h
	}
	return 1
}

// syncInputHeight sizes the input box to its content (wrapped rows across all
// lines), capped at maxInputLines — so a multi-line paste or a long wrapped line
// grows the box instead of scrolling on one line.
func (m *tuiModel) syncInputHeight() {
	w := m.width - 4 - 2 // input width minus the 2-col prompt
	if w < 1 {
		w = 1
	}
	rows := 0
	for _, ln := range strings.Split(m.input.Value(), "\n") {
		rows += max(1, (lipgloss.Width(ln)+w-1)/w)
	}
	if rows < 1 {
		rows = 1
	}
	if rows > maxInputLines {
		rows = maxInputLines
	}
	if rows != m.inputLines {
		m.inputLines = rows
		m.input.SetHeight(rows)
		m.syncViewport() // input height changed → re-fit the log
	}
}

// queuedView renders the type-ahead queue pinned just above the input, so
// waiting messages stay visible (and ↑-editable) instead of scrolling away in
// the log. Empty when nothing is queued.
// addSteer records a /btw aside: buffer it for the model's next turn and pin it
// above the input. Deliberately NOT pushed to the log — a steering note must not
// scroll away, and it's not a fleeting status line either.
func (m *tuiModel) addSteer(note string) {
	if !m.app.addBtw(note) { // empty note — nothing to steer with
		return
	}
	m.steer = append(m.steer, strings.TrimSpace(note))
	m.syncViewport()
}

// steerDelivered drops the notes a "steer" event delivered from the pinned
// block — one pinned copy per delivered note, oldest first, so a note typed
// twice stays pinned until both have gone.
func (m *tuiModel) steerDelivered(e uiEvent) {
	notes, _ := e.fields["notes"].([]string)
	for _, n := range notes {
		if i := slices.Index(m.steer, strings.TrimSpace(n)); i >= 0 {
			m.steer = slices.Delete(m.steer, i, i+1)
		}
	}
	m.syncViewport()
}

// restoreSteers runs when a task ends: the /steer notes it never received come
// back into the input, where enter sends them as a follow-up. They used to stay
// queued and open the next task — one they were never written for.
func (m *tuiModel) restoreSteers() {
	m.steer = nil
	left := m.app.takeSteers()
	if len(left) == 0 {
		return
	}
	text := strings.Join(left, "\n")
	if cur := strings.TrimSpace(m.input.Value()); cur != "" {
		text += "\n" + cur
	}
	m.input.SetValue(text)
	m.input.CursorEnd()
	m.syncInputHeight()
	m.push(cDim.Render("  ↩ the task ended before your steer reached it — it's back in the input; enter sends it as a follow-up"))
}

// thinkingView renders the model's live output when toggled on with ctrl+t —
// a look into what it's doing while it's still generating, not a transcript
// to scroll back through. This is reasoning text for a model that streams a
// separate reasoning phase; for a plain model with no such phase (most local
// models — reported live: token counter climbing but the panel empty, unlike
// e.g. Open WebUI, for exactly this case) it falls back to the answer text
// itself as it's generated, via the same live buffer (see OpenAIClient.Live).
// Only shown while a task is actually running, so it disappears on its own
// once the task ends rather than leaving a stale trace behind; the ctrl+t
// toggle itself persists across tasks. Capped to the last few lines AND the
// last few columns of each one: a degenerate model looping on a single
// character (reported live: a wall of "0000...") produces one logical line
// with no newlines at all, which without a width cap would flood the screen
// with an unbroken, uncontrolled terminal wrap instead of the intended "peek,
// not a pager" panel.
//
// busyMsg gates this too: stRunning is shared with non-task busy work
// (/update, /compact, listing models) — that path never streams into the
// same Live() buffer, so without this check it would show the LAST real
// task's leftover reasoning text, stale and unrelated to what's actually
// happening (reported: /update showing the model's final "thinking").
func (m *tuiModel) thinkingView() []string {
	if !m.showThinking || m.state != stRunning || m.busyMsg != "" {
		return nil
	}
	text := strings.TrimSpace(m.app.client.Live())
	if text == "" {
		return []string{cDim.Render("  ◌ thinking (ctrl+t to hide) — nothing streamed yet")}
	}
	// Wrapped at the terminal's width (-4 for the "  │ " prefix), then the last
	// lines of THAT. It used to keep each line's tail, so a long line being
	// streamed slid sideways under the reader instead of flowing down.
	const maxLines = 12
	maxWidth := m.width - 4
	if maxWidth < 20 {
		maxWidth = 20
	}
	var lines []string
	for _, l := range strings.Split(text, "\n") {
		lines = append(lines, strings.Split(ansi.Wrap(l, maxWidth, ""), "\n")...)
	}
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	out := []string{cDim.Render("  ◌ thinking (ctrl+t to hide):")}
	for _, l := range lines {
		out = append(out, cDim.Render("  │ "+l))
	}
	return out
}

// steerView renders the pinned /btw block just above the input: the asides that
// will fold into the running task on its next step. Same pinned treatment as the
// queued-task view, so it stays put instead of scrolling into history.
func (m *tuiModel) steerView() []string {
	if len(m.steer) == 0 {
		return nil
	}
	verb := "waiting — lands when the current step finishes"
	if m.state != stRunning {
		verb = "steers the next run you start"
	}
	out := []string{cDim.Render("  ✦ by the way — " + verb + ":")}
	for _, s := range m.steer {
		out = append(out, m.accentBold().Render("  ▹ ")+s)
	}
	return out
}

func (m *tuiModel) queuedView() []string {
	if len(m.queued) == 0 {
		return nil
	}
	const max = 4
	out := []string{cDim.Render(m.queueHeader())}
	for i, q := range m.queued {
		if i == max {
			out = append(out, cDim.Render(fmt.Sprintf("  … +%d more", len(m.queued)-max)))
			break
		}
		// One row an entry, whatever it holds: viewportHeight counts entries,
		// and a joined or multi-line message would push the input off screen.
		w := m.width - 6
		if w < 20 {
			w = 74
		}
		line := oneLine(strings.ReplaceAll(redactSecrets(q), "\n\n", " ⏎ "), w)
		out = append(out, cYou.Render("  ▹ ")+line) // NOT ⟳ — that's the live network-retry status; a queued item isn't retrying anything
	}
	return out
}

// queueHeader heads the queue with what can be done with it — the longest
// wording that fits on one row, since the space kept for the queue counts it
// as one.
func (m *tuiModel) queueHeader() string {
	if m.state != stRunning || m.busyMsg != "" {
		return "  queued:" // a prompt or panel has the keys, or no task to stop or steer
	}
	for _, h := range []string{
		"  queued — runs after this · ↑ edit or drop the last · ctrl+x ctrl+s stop the task and send now · ctrl+x ctrl+x send into the task:",
		"  queued · ↑ edit the last · ctrl+x ctrl+s send now · ctrl+x ctrl+x into the task:",
		"  queued · ↑ edit · ^X^S send now · ^X^X into the task:",
	} {
		if m.width <= 0 || lipgloss.Width(h) <= m.width {
			return h
		}
	}
	return "  queued:"
}

// syncViewport re-fits the log to the current size (the queue region changed how
// much room it has), keeping the bottom pinned if we were there. It does NOT
// call vp.SetContent: content (m.history) hasn't changed, only the available
// height has, and vp.SetContent is O(total log length) — it re-splits and
// re-measures every line (bubbles/viewport's own cost, independent of our
// wrappedLog cache). syncViewport runs on every input-height transition while
// typing (via syncInputHeight, called from every View()), so paying that full
// rescan here made typing itself cost O(scrollback size) — this was the
// dominant cause of input lag in a long-running session.
func (m *tuiModel) syncViewport() {
	if !m.ready {
		return
	}
	atBottom := m.vp.AtBottom()
	m.vp.Height = m.viewportHeight()
	if atBottom {
		m.vp.GotoBottom()
	}
}

// push appends styled lines to the log, auto-scrolling to the bottom only if the
// user was already there (so scrolling up to read isn't interrupted).
func (m *tuiModel) push(lines ...string) {
	if len(lines) == 0 {
		return
	}
	atBottom := !m.ready || m.vp.AtBottom()
	m.history = append(m.history, lines...)
	for _, ln := range lines {
		if m.wrappedLog.Len() > 0 {
			m.wrappedLog.WriteByte('\n')
		}
		m.wrappedLog.WriteString(m.wrapLine(ln))
	}
	if m.ready {
		m.vp.SetContent(m.renderContent())
		if atBottom {
			m.vp.GotoBottom()
		}
	}
}

// wrapLine soft-wraps a single log line if it's wider than the viewport, so a
// long single-line input/answer doesn't run off the edge. A line that already
// fits (including the width-padded diff rows) passes through untouched.
func (m *tuiModel) wrapLine(ln string) string {
	if m.width < 1 || lipgloss.Width(ln) <= m.width {
		return ln
	}
	return lipgloss.NewStyle().Width(m.width).Render(ln)
}

// rewrapLog rebuilds the cached, wrapped log content from ALL of m.history —
// only correct to call when m.width has just changed (a resize): wrapping
// depends on width, so every cached line is potentially stale. Everywhere
// else (a plain push of new lines), wrapLog appends incrementally instead —
// re-wrapping the whole scrollback on every single pushed line made each
// subsequent push progressively more expensive as a session's log grew
// (O(n) per push, so O(n²) over a long-running session).
func (m *tuiModel) rewrapLog() {
	m.wrappedLog.Reset()
	for i, ln := range m.history {
		if i > 0 {
			m.wrappedLog.WriteByte('\n')
		}
		m.wrappedLog.WriteString(m.wrapLine(ln))
	}
}

// renderContent returns the cached, wrapped log content — see rewrapLog and
// push's incremental append for how it's kept in sync with m.history.
func (m *tuiModel) renderContent() string {
	return m.wrappedLog.String()
}

// keyHelp documents the keyboard shortcuts for /help.
var keyHelp = [][2]string{
	{"Enter", "send (or queue while a task runs)"},
	{"↑ / ↓", "recall & edit previous messages; ↑ also opens a pending approval / the last queued line"},
	{"ctrl+r", "reverse-search the prompt history (type to narrow · ctrl+r older · enter use)"},
	{"y / n / a", "on an approval, after ↑ (which lights up what's asked): approve · deny · allow all of that kind this session · ↓ back, undecided (typed at the input they're just text)"},
	{"alt+enter", "newline in the input (also ctrl+j, or end the line with \\ and press Enter)"},
	{"Tab", "complete a /command · a /cd dir · an @file path · or accept the NEXT suggestion"},
	{"shift+tab", "toggle plan ⇄ auto (mid-task: applies on the next task)"},
	{"!cmd  ·  !", "run one shell command · bare ! drops to a shell"},
	{"ctrl+u", "clear the input · ctrl+l clear the screen · PgUp/PgDn scroll the log"},
	{"esc", "cancel the running task, or back out of a panel"},
	{"ctrl+t", "while a task runs: toggle a live view of the model's reasoning/thinking text"},
	{"ctrl+v", "paste a screenshot from the clipboard as [image #N] — sent with the message (macOS; text pastes as before); an image file dragged or pasted in as its path works anywhere"},
	{"ctrl+x ctrl+s", "while a task runs: stop it and send what you typed (queued + input) at once"},
	{"ctrl+x ctrl+x", "while a task runs: send what you typed into it — it lands on its next turn"},
	{"ctrl+c", "quit"},
}

// subagentHelp is the short sub-agent primer for /help.
var subagentHelp = []string{
	"Define profiles in /config → Sub-agents (provider → model → name).",
	"Then ask, e.g. \"review internal/tool across grok and claude, then merge\".",
	"The assistant fans out in parallel; point one at another repo with a dir.",
	"/agents add|rm|exec · /permissions agents on relaxes the per-spawn prompt.",
}

// commandList is the single source for Tab completion and the /help display.
type cmdInfo struct{ name, desc string }

var commandList = []cmdInfo{
	{"/help", "this list"},
	{"/status", "config, knowledge base, trace paths"},
	{"/context", "where the context goes: system prompt, tools, memory, the task's work, free room"},
	{"/usage", "token history (day/week/month, by model); clear · purge <days> · retain <days>"},
	{"/budget", "<usd>|off — cap estimated spend per run; refuses new tasks once hit"},
	{"/jobs", "background sub-agent jobs: list · result <id> · kill <id>"},
	{"/continue", "[what next] — go on with a task that was cancelled or cut off"},
	{"/steer", "fold a note into a RUNNING task without stopping it (esc cancels)"},
	{"/btw", "ask a quick side question mid-task — one-turn answer, no tools, task keeps going"},
	{"/snip", "prompt templates: /snip <name> recalls into the input; save <name> [text]; list; rm <name>"},
	{"/diff", "show uncommitted changes in the workspace (what the agent changed)"},
	{"/login", "(re)configure server URL / model / key, then reload"},
	{"/new", "start a NEW session (old stays in /sessions); /new <name> to name it"},
	{"/clear", "wipe this session's context + the screen (same session)"},
	{"/compact", "[focus] — summarize the session so far to free up context"},
	{"/plan", "plan mode — propose a plan, change nothing"},
	{"/auto", "auto mode — execute the task (default)"},
	{"/manual", "manual mode — execute, but ask before every change"},
	{"/ai", "switch/add AI provider; key <name> <tok>; add <name> <url> [model] [key=<tok>] (custom, one step)"},
	{"/model", "list the provider's models, or pick one"},
	{"/config", "settings panel — interactive in the TUI (↑↓ · enter · esc); a static overview in the REPL"},
	{"/update", "self-update from GitHub (stable|nightly)"},
	{"/license", "licenses of ipsupport-code and what it links (full texts: --license)"},
	{"/offline", "on|off — work without internet (disables web + update checks)"},
	{"/cd", "set the working dir (Tab-completes sub-dirs; relative paths + sub-agents resolve there)"},
	{"/knowledge", "learned-lessons store: report · list · drop <n> · clear · purge <days> · retain <days>"},
	{"/mcp", "list configured MCP servers and their tools"},
	{"/rewind", "pick a step to roll back to (restores files + trims the chat)"},
	{"/reflect", "on|off|<profile> — post-task learning; run it on a stronger model"},
	{"/risk", "what the risk scorer did and learned this run (reset — drop the local corrections)"},
	{"/telemetry", "anonymous usage statistics: exactly what is sent · on · off · reset"},
	{"/rate", "rate ipsupport-code: /rate <1-5> <a few words> [--name <you>] · later · never"},
	{"/goal", "<text> — set & pursue a multi-turn goal; a judge re-feeds it until met (go · clear · ttl <n>)"},
	{"/reasoning", "off|minimal|low|medium|high (or reflect:) — trim a thinking model's reasoning"},
	{"/shell", "drop to a shell (or !cmd for one command); exit to return"},
	{"/skills", "list/toggle/install on-demand instruction packs"},
	{"/permissions", "relax approval for file / shell / sub-agent-spawn actions"},
	{"/color", "change the frame color (cycles if no name)"},
	{"/rename", "rename the agent (saved in settings)"},
	{"/sessions", "list / switch / delete saved sessions (per agent name)"},
	{"/history", "recent prompts (↑/↓ recalls them into the input); /history <text> to filter"},
	{"/agents", "sub-agent profiles: add (LLM) · add-tool (external CLI: codex/claude/…) · rm · exec"},
	{"/loop", "re-run a task on an interval: /loop 5m <task> (esc to stop)"},
	{"/exit", "leave"},
}

// completeCommand completes a partial /command on Tab. Before the first space it
// completes the command name; after it, the first argument for commands with a
// fixed candidate set (e.g. /ai <provider>, /color <name>).
// completeAtFile Tab-completes an @path token in the input against workspace files.
func (m *tuiModel) completeAtFile() {
	val := m.input.Value()
	at := strings.LastIndexByte(val, '@')
	if at < 0 || (at > 0 && val[at-1] != ' ' && val[at-1] != '\n') {
		return // no @, or @ isn't the start of the current token
	}
	prefix := val[at+1:]
	if strings.ContainsAny(prefix, " \n") {
		return // the @token isn't at the cursor
	}
	lcp, matches := m.app.completePath(prefix)
	switch len(matches) {
	case 0:
		return
	case 1:
		m.input.SetValue(val[:at] + "@" + matches[0] + " ")
		m.input.CursorEnd()
	default:
		if len(lcp) > len(prefix) {
			m.input.SetValue(val[:at] + "@" + lcp)
			m.input.CursorEnd()
		} else {
			if len(matches) > 12 {
				matches = matches[:12]
			}
			m.push(cDim.Render("  " + strings.Join(matches, "   ")))
		}
	}
}

func (m *tuiModel) completeCommand() {
	val := m.input.Value()
	if !strings.HasPrefix(val, "/") {
		return
	}
	if i := strings.IndexByte(val, ' '); i >= 0 {
		m.completeArg(val[:i], strings.TrimLeft(val[i+1:], " "))
		return
	}
	var matches []string
	for _, c := range commandList {
		if strings.HasPrefix(c.name, val) {
			matches = append(matches, c.name)
		}
	}
	switch len(matches) {
	case 0:
		return
	case 1:
		m.input.SetValue(matches[0] + " ")
		m.input.CursorEnd()
	default:
		if lcp := longestCommonPrefix(matches); len(lcp) > len(val) {
			m.input.SetValue(lcp)
			m.input.CursorEnd()
		} else {
			m.push(cDim.Render("  " + strings.Join(matches, "   ")))
		}
	}
}

// completeArg completes a command's argument against its candidates.
func (m *tuiModel) completeArg(name, arg string) {
	// "/ai key <provider>" — complete the provider (ANY known one, since you're
	// adding a key) as the second token; the third token is the secret.
	if name == "/ai" && strings.HasPrefix(arg, "key ") {
		sub := strings.TrimPrefix(arg, "key ")
		if !strings.ContainsRune(sub, ' ') {
			m.applyCompletion("/ai key", sub, config.KnownProviders())
		}
		return
	}
	// "/cd <dir>" — complete directory paths one segment at a time (shell-style),
	// resolved through the jail. Reuses applyCompletion, which adds no trailing
	// space on a unique match, so you can keep descending into sub-dirs.
	if name == "/cd" {
		_, matches := m.app.completeDir(arg)
		m.applyCompletion("/cd", arg, matches)
		return
	}
	if strings.ContainsRune(arg, ' ') { // only the first token completes
		return
	}
	m.applyCompletion(name, arg, m.argCandidates(name))
}

// applyCompletion sets the input to "prefix <match>" for a unique/common-prefix
// match of partial against cands, or lists the matches when ambiguous.
func (m *tuiModel) applyCompletion(prefix, partial string, cands []string) {
	if len(cands) == 0 {
		return
	}
	var matches []string
	for _, c := range cands {
		if strings.HasPrefix(c, partial) {
			matches = append(matches, c)
		}
	}
	switch len(matches) {
	case 0:
		return
	case 1:
		m.input.SetValue(prefix + " " + matches[0])
		m.input.CursorEnd()
	default:
		if lcp := longestCommonPrefix(matches); len(lcp) > len(partial) {
			m.input.SetValue(prefix + " " + lcp)
			m.input.CursorEnd()
		} else {
			m.push(cDim.Render("  " + strings.Join(matches, "   ")))
		}
	}
}

// argCandidates returns the completion candidates for a command's first argument
// (sorted), or nil for commands without a fixed set (e.g. /model is dynamic).
func (m *tuiModel) argCandidates(name string) []string {
	switch name {
	case "/ai":
		// The verbs plus providers you can actually switch to: local plus the
		// external ones (built-in or custom) with a key. Suggesting a keyless
		// provider is a dead end — /ai would just reject it.
		return append([]string{"add", "key"}, m.app.configuredProviderNames()...)
	case "/offline":
		return []string{"on", "off"}
	case "/reflect":
		return append([]string{"on", "off", "self"}, agentProfileNames(m.app.cfg)...)
	case "/goal":
		return []string{"go", "resume", "clear", "ttl", "off", "on"}
	case "/reasoning":
		return []string{"off", "minimal", "low", "medium", "high", "reflect"}
	case "/agents", "/agent":
		return append([]string{"add", "add-tool", "rm", "exec"}, agentProfileNames(m.app.cfg)...)
	case "/skills":
		return []string{"on", "off", "install", "remove"}
	case "/permissions":
		return []string{"files", "run", "agents", "reset"}
	case "/update":
		return []string{"stable", "nightly"}
	case "/budget":
		return []string{"off"}
	case "/jobs":
		return []string{"result", "kill"}
	case "/snip":
		return append([]string{"save", "list", "rm"}, m.app.snipNames()...)
	case "/knowledge", "/kb":
		return []string{"list", "drop", "clear", "purge", "retain"}
	case "/usage":
		return []string{"clear", "purge", "retain"}
	case "/sessions":
		names := []string{"delete"}
		for _, s := range m.app.listSessions() {
			names = append(names, s.name)
		}
		return names
	case "/color":
		names := make([]string, 0, len(colorNames))
		for n := range colorNames {
			names = append(names, n)
		}
		sort.Strings(names)
		return names
	}
	return nil
}

func longestCommonPrefix(ss []string) string {
	if len(ss) == 0 {
		return ""
	}
	p := ss[0]
	for _, s := range ss[1:] {
		for !strings.HasPrefix(s, p) {
			if p = p[:len(p)-1]; p == "" {
				return ""
			}
		}
	}
	return p
}

func (m *tuiModel) accentBold() lipgloss.Style {
	return lipgloss.NewStyle().Foreground(m.accent).Bold(true)
}

func (m *tuiModel) renderHelp() []string {
	cmd := m.accentBold()
	out := []string{cmd.Render("  commands") + cDim.Render("   (Tab completes, even while busy)")}
	for _, c := range commandList {
		out = append(out, "  "+cmd.Render(fmt.Sprintf("%-13s", c.name))+"  "+cDim.Render(c.desc))
	}
	out = append(out, cDim.Render("  anything else is run as a task"))
	out = append(out, "", cmd.Render("  keys"))
	for _, k := range keyHelp {
		out = append(out, "  "+cmd.Render(fmt.Sprintf("%-10s", k[0]))+"  "+cDim.Render(k[1]))
	}
	out = append(out, "", cmd.Render("  sub-agents"))
	for _, l := range subagentHelp {
		out = append(out, "  "+cDim.Render(l))
	}
	return out
}

func (m *tuiModel) renderKV(title string, rows [][2]string) []string {
	out := []string{m.accentBold().Render("  " + title)}
	for _, r := range rows {
		out = append(out, "    "+cDim.Render(fmt.Sprintf("%-13s", r[0]))+"  "+cBot.Render(r[1]))
	}
	return out
}

func (m *tuiModel) renderStatus() []string {
	c := m.app.cfg
	instr := m.app.instrSrc
	if instr == "" {
		instr = "(none)"
	}
	act := m.app.activeLLM()
	rows := [][2]string{
		{"version", fmt.Sprintf("%s (%s channel)", version, channelOf(c))},
		{"provider", m.app.providerName()},
		{"server", act.BaseURL},
		{"model", act.Model},
		{"reasoning", m.app.reasoningLevel(m.app.providerName(), act.Model)},
		{"workspace", c.Workspace},
		{"jail", c.File.Jail},
		{"defaults", fmt.Sprintf("run=%s  file=%s", c.Run.Default, c.File.Default)},
		{"prompt", promptOrDefault(m.app.promptSrc)},
		{"instructions", instr},
		{"session", fmt.Sprintf("%d messages", m.app.ag.SessionLen())},
		{"goal", m.app.goalStatusLine()},
		{"budget", m.app.budgetStatusLine()},
		{"jobs", fmt.Sprintf("%d running (/jobs)", m.app.jobsPending())},
		{"knowledge", fmt.Sprintf("%s (%d lessons)", c.KBPath, len(m.app.kb.All()))},
		{"facts", fmt.Sprintf("%s (%d learned)", m.app.factsPath(), m.app.factsCount())},
		{"trace", c.TracePath},
	}
	if c.Offline {
		rows = append(rows, [2]string{"offline", "ON — no internet egress"})
	}
	return m.renderKV("status", rows)
}

func (m *tuiModel) renderUsage() []string {
	p, c := m.app.client.Usage()
	tasks, steps, toolCalls := m.app.usageCounts()
	out := m.renderKV("usage (this session)", [][2]string{
		{"tasks", fmt.Sprintf("%d", tasks)},
		{"steps", fmt.Sprintf("%d", steps)},
		{"tool calls", fmt.Sprintf("%d", toolCalls)},
		{"tokens", fmt.Sprintf("%d + %d = %d", p, c, p+c)},
		{"lessons", fmt.Sprintf("%d", len(m.app.kb.All()))},
	})
	if roll := m.app.usageRollups(); len(roll) > 0 {
		out = append(out, "")
		out = append(out, m.renderKV("tokens (cumulative, saved · $ estimated)", roll)...)
	}
	days, models := m.app.usageLedger()
	if len(days) > 0 {
		out = append(out, "")
		out = append(out, m.renderKV("tokens by day", days)...)
	}
	if len(models) > 0 {
		out = append(out, "")
		out = append(out, m.renderKV("tokens by provider/model", models)...)
	}
	out = append(out, "", cDim.Render("  manage · /usage clear · /usage purge <days> · /usage retain <days>"))
	return out
}

// openRewind enters the checkpoint picker (or says there's nothing to rewind).
func (m *tuiModel) openRewind() {
	m.rewindRows = m.app.rewindRows()
	if len(m.rewindRows) == 0 {
		m.push(cDim.Render("nothing to rewind — no turns yet this session"))
		return
	}
	m.rewindCursor = 0
	m.refreshRewindPreview()
	m.state = stRewind
}

// refreshRewindPreview rebuilds the cached, colored diff preview for the selected
// step (computed on cursor move, not every frame). Total height is capped.
func (m *tuiModel) refreshRewindPreview() {
	m.rewindPrev = nil
	if m.rewindCursor >= len(m.rewindRows) {
		return
	}
	items, trimmed := m.app.rewindPreview(m.rewindRows[m.rewindCursor].idx)
	budget := 22
	for _, it := range items {
		if budget <= 0 {
			m.rewindPrev = append(m.rewindPrev, cDim.Render("    …(more files)"))
			break
		}
		switch it.Kind {
		case "delete":
			m.rewindPrev = append(m.rewindPrev, cErr.Render("  ✖ delete "+it.Rel)+cDim.Render(" (created in this step)"))
			budget--
		case "toobig":
			m.rewindPrev = append(m.rewindPrev, cDim.Render("  ~ "+it.Rel+" (too large — left as-is)"))
			budget--
		case "restore":
			d := m.renderDiff(it.Rel, it.Diff)
			if len(d) > budget {
				d = append(d[:budget], cDim.Render("    …"))
			}
			m.rewindPrev = append(m.rewindPrev, d...)
			budget -= len(d)
		}
	}
	if trimmed > 0 {
		m.rewindPrev = append(m.rewindPrev, cDim.Render(fmt.Sprintf("  conversation: trims %d message(s)", trimmed)))
	}
	if len(m.rewindPrev) == 0 {
		m.rewindPrev = []string{cDim.Render("  (no changes to undo for this step)")}
	}
}

// renderRewindPanel draws the boxed, navigable checkpoint list.
func (m *tuiModel) renderRewindPanel() string {
	accent := lipgloss.NewStyle().Foreground(m.accent)
	lines := []string{accent.Bold(true).Render("rewind — pick a step to return to (before it ran)")}
	for i, r := range m.rewindRows {
		label := fmt.Sprintf("%-46s %d file(s)", oneLine(r.goal, 46), r.files)
		lines = append(lines, agRow(accent, label, i == m.rewindCursor))
	}
	if len(m.rewindPrev) > 0 {
		lines = append(lines, "", accent.Render("  ── what rewinding here changes ──"))
		lines = append(lines, m.rewindPrev...)
	}
	lines = append(lines, "", cDim.Render("  shell/git/network are NOT undone"))
	box := lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(m.accent).Padding(0, 1)
	return box.Render(strings.Join(lines, "\n"))
}

// subStart opens a live status line for a freshly spawned sub-agent.
func (m *tuiModel) subStart(e uiEvent) {
	id, _ := e.fields["agent"].(string)
	label, _ := e.fields["profile"].(string)
	if dir, _ := e.fields["dir"].(string); dir != "" {
		label += " · " + filepath.Base(dir)
	}
	m.subs = append(m.subs, &liveSub{id: id, label: label, activity: "starting…"})
}

// subUpdate advances a sub-agent's live line from one of its own events.
func (m *tuiModel) subUpdate(e uiEvent) {
	id, _ := e.fields["agent"].(string)
	s := m.findSub(id)
	if s == nil {
		return
	}
	switch e.kind {
	case "tool_call":
		t, _ := e.fields["tool"].(string)
		act, _ := e.fields["action"].(string)
		s.steps++
		s.activity = strings.TrimSpace(t + " " + act)
	case "goal":
		s.activity = "reading the task…"
	case "nudge":
		s.activity = "rethinking…"
	case "final":
		s.activity = "wrapping up…"
	}
}

// toldLines is what the model was told, dim and wrapped under the line that
// says why — or nothing, for an event that carries no text.
func (m *tuiModel) toldLines(label, told string) []string {
	if strings.TrimSpace(told) == "" {
		return nil
	}
	return m.indented(cDim, "↳ "+label, strings.TrimSpace(told))
}

// indented wraps label+text to the screen, four spaces in, in one style.
func (m *tuiModel) indented(style lipgloss.Style, label, text string) []string {
	w := max(m.width-6, 20)
	lines := strings.Split(lipgloss.NewStyle().Width(w).Render(label+text), "\n")
	for i, l := range lines {
		lines[i] = style.Render("    " + strings.TrimRight(l, " "))
	}
	return lines
}

// judgingLine is the line the judge's check opens with: how the run got there.
func judgingLine(why string) string {
	switch why {
	case "done":
		return cOk.Render("  ■ the model says it's done (called done)") + cToolCall.Render(" — ⚖ judge checking the goal…")
	case "stopped":
		return cToolCall.Render("  ■ the model stopped without calling done — ⚖ judge checking the goal…")
	case "stuck_stop":
		return cErr.Render("  ■ the model got stuck and was stopped") + cToolCall.Render(" — ⚖ judge checking what got done…")
	case "step_exhaustion":
		return cErr.Render("  ■ out of steps") + cToolCall.Render(" — ⚖ judge checking what got done…")
	case "turn_failed":
		return cErr.Render("  ■ the model's reply failed") + cToolCall.Render(" — ⚖ judge checking what got done…")
	}
	return cToolCall.Render("  ⚖ judge checking the goal…")
}

// subDone closes a sub-agent's live line and returns its outcome marker for the log.
func (m *tuiModel) subDone(e uiEvent) []string {
	id, _ := e.fields["agent"].(string)
	prof, _ := e.fields["profile"].(string)
	m.dropSub(id)
	if ok, _ := e.fields["ok"].(bool); !ok {
		errs, _ := e.fields["error"].(string)
		return []string{cErr.Render("  ✖ sub-agent "+prof+" failed") + cDim.Render(" "+errs)}
	}
	return []string{cOk.Render("  ✓ sub-agent " + prof + " finished")}
}

func (m *tuiModel) findSub(id string) *liveSub {
	for _, s := range m.subs {
		if s.id == id {
			return s
		}
	}
	return nil
}

func (m *tuiModel) dropSub(id string) {
	for i, s := range m.subs {
		if s.id == id {
			m.subs = append(m.subs[:i], m.subs[i+1:]...)
			return
		}
	}
}

// renderSubs is the live block of running sub-agents, one line each, shown just
// above the status line during a fan-out.
func (m *tuiModel) renderSubs() string {
	if len(m.subs) == 0 {
		return ""
	}
	lines := make([]string, 0, len(m.subs))
	for _, s := range m.subs {
		lines = append(lines, cToolCall.Render("  ● "+s.label)+cDim.Render(fmt.Sprintf("  %s (step %d)", s.activity, s.steps)))
	}
	return strings.Join(lines, "\n")
}

// renderEvent renders one streamed agent event into styled history lines.
func (m *tuiModel) renderEvent(e uiEvent) []string {
	switch e.kind {
	case "assistant":
		if c, _ := e.fields["content"].(string); strings.TrimSpace(c) != "" {
			return strings.Split(renderMarkdown(c, m.width), "\n")
		}
	case "tool_call":
		t, _ := e.fields["tool"].(string)
		a, _ := e.fields["action"].(string)
		risk, _ := e.fields["risk"].(string)
		if t == "run" {
			if c := paramStr(e.fields["params"], "command"); c != "" {
				return m.runCallLines(c, e.fields["params"], risk, cToolCall.Render("  ⚙ run "+a), cDim)
			}
		}
		detail := compactJSON(e.fields["params"])
		if t == "file" { // the content shows below as a diff; just name the path here
			if p := paramStr(e.fields["params"], "path"); p != "" {
				detail = p
			}
		}
		line := cToolCall.Render("  ⚙ "+t+" "+a) + cDim.Render(" "+detail)
		// Only when the scorer had something to say. A number on every routine
		// call is noise, and noise is how a risk signal gets tuned out.
		if risk != "" {
			line += cErr.Render("  ⚠ " + risk)
		}
		return []string{line}
	case "observation":
		isErr, _ := e.fields["is_error"].(bool)
		c, _ := e.fields["content"].(string)
		tool, _ := e.fields["tool"].(string)
		if tool == "file" && !isErr {
			if action, _ := e.fields["action"].(string); action == "read" {
				path, _ := e.fields["path"].(string)
				return renderCode(c, path) // syntax-highlight file reads
			}
		}
		if tool == "agent" && !isErr {
			// A sub-agent's answer (an LLM final or an external CLI's report) is
			// markdown prose — render it like our own answers, uncapped, instead
			// of a raw 25-line dump with ** and [links]() showing.
			return append([]string{cOk.Render("  → sub-agent result")},
				strings.Split(renderMarkdown(c, m.width), "\n")...)
		}
		if isErr {
			return outputLines(c, "✖", cErr)
		}
		// Output is not colored (a file query's values, a search's matches),
		// as a shell command's is not: green says how a call went, on its words.
		return outputLines(c, "→", lipgloss.NewStyle())
	case "diff":
		path, _ := e.fields["path"].(string)
		d, _ := e.fields["diff"].(string)
		return m.renderDiff(path, d)
	case "final":
		var out []string
		if c, _ := e.fields["text"].(string); strings.TrimSpace(c) != "" {
			out = append([]string{""}, strings.Split(renderMarkdown(c, m.width), "\n")...)
		}
		if madeUp, _ := e.fields["made_up"].(bool); madeUp {
			out = append(out, cDim.Render("  "+madeUpNote))
		}
		return out
	case "nudge":
		// Each push says what it is answering. All of them used to read "that's
		// not working — asking it to rethink", which made a push on a perfectly
		// good answer look like the model was failing.
		head := "  ↻ that's not working — asking it to rethink"
		if idle, _ := e.fields["idle"].(bool); idle {
			head = "  ↻ it did nothing this turn — pushing it once"
		}
		switch why, _ := e.fields["why"].(string); why {
		case "refusal":
			head = "  ↻ it answered as if it couldn't work with the files — telling it it can"
		case "empty":
			head = "  ↻ it replied with nothing — asking once more"
		case "collapsed":
			head = "  ↻ its reply collapsed into repetition — asking it to go on from the last result"
		}
		told, _ := e.fields["told"].(string)
		return append([]string{cToolCall.Render(head)}, m.toldLines("told the model: ", told)...)
	case "continue":
		// The whole push, not a 60-character clip of it: what the judge found
		// missing, and what the model was told. told is the message as sent; its
		// gap is the line above and its goal the user's own, so only the push
		// itself is shown, with a note of what followed it.
		out := []string{cToolCall.Render(fmt.Sprintf("  ↻ goal not met yet — pushing on (%d/%d)", toInt(e.fields["return"]), toInt(e.fields["of"])))}
		miss, _ := e.fields["missing"].(string)
		if strings.TrimSpace(miss) != "" {
			out = append(out, m.indented(cToolCall, "judge — still missing: ", strings.TrimSpace(miss))...)
		}
		told, _ := e.fields["told"].(string)
		if push, _, more := strings.Cut(told, "\n\n"); more {
			told = push + " (then " + map[bool]string{true: "what's missing and "}[strings.TrimSpace(miss) != ""] + "the goal again)"
		}
		return append(out, m.toldLines("told the model: ", told)...)
	case "judging":
		// Reported live: the isolated judge call was indistinguishable from the
		// main model still "thinking" — nothing on screen said a separate check
		// was even happening. Fires right before the call; the eventual verdict
		// (or its absence, on the normal re-feed path with no gap) is its own
		// "judge"/"continue" line below. It says how the run got here, bright:
		// "the model is done" and "the model gave up" read the same in dim grey.
		why, _ := e.fields["why"].(string)
		return []string{judgingLine(why)}
	case "goal_done":
		worked, _ := e.fields["worked"].(time.Duration)
		return []string{cOk.Render("  ✓ " + goalDoneLine(worked, toInt(e.fields["runs"])))}
	case "judge":
		if done, _ := e.fields["done"].(bool); done {
			return []string{cOk.Render("  ✓ judge: goal met")}
		}
		if q, _ := e.fields["ask"].(string); strings.TrimSpace(q) != "" {
			return []string{"  " + m.attention("? waiting for your answer") + cDim.Render(" — "+oneLine(q, 80)+" · the goal goes on from your reply")}
		}
		// The give-up paths (stuck-stop, step-exhaustion) emit this with done=false
		// when the judge found a real gap — the normal re-feed path already shows
		// its own "continue" line, so this only ever fires for a run that's ending
		// anyway, not one that's about to loop again.
		if miss, _ := e.fields["missing"].(string); strings.TrimSpace(miss) != "" {
			return []string{cToolCall.Render("  ↻ judge: not done yet — " + oneLine(miss, 60))}
		}
	case "lesson":
		d, _ := e.fields["domain"].(string)
		f, _ := e.fields["proven_fix"].(string)
		return []string{cLesson.Render("  ✦ learned ["+d+"] ") + cDim.Render(f)}
	case "fact":
		f, _ := e.fields["text"].(string)
		return []string{cLesson.Render("  ✦ noted ") + cDim.Render(f)}
	case "reflected":
		// A pass that produced nothing used to print nothing, which looked exactly
		// like the pass never running — and sent a user to /knowledge list asking
		// why a run with three failed tool calls had taught nothing. The two
		// outcomes need different answers, so they read differently.
		if parsed, _ := e.fields["parsed"].(bool); parsed {
			return []string{cDim.Render("  ✦ nothing new to learn from this run")}
		}
		reply, _ := e.fields["reply"].(string)
		line := "  ✦ the learning pass returned nothing readable — try /reflect <profile> on a stronger model"
		if strings.TrimSpace(reply) != "" {
			clipped, _ := textutil.Clip(strings.ReplaceAll(reply, "\n", " "), 60)
			line += " (it said: " + clipped + ")"
		}
		return []string{cDim.Render(line)}
	case "job_started":
		return []string{cToolCall.Render(fmt.Sprintf("  ⚙ background job #%d — ", toInt(e.fields["job"]))) +
			fmt.Sprint(e.fields["profile"]) + cDim.Render("  · "+fmt.Sprint(e.fields["task"])+" · /jobs to watch")}
	case "job_done":
		id := toInt(e.fields["job"])
		if ok, _ := e.fields["ok"].(bool); !ok {
			return []string{cErr.Render(fmt.Sprintf("  ✖ job #%d (%v) failed", id, e.fields["profile"])) +
				cDim.Render("  · /jobs result "+strconv.Itoa(id))}
		}
		return []string{cOk.Render(fmt.Sprintf("  ✓ job #%d (%v) finished", id, e.fields["profile"])) +
			cDim.Render("  — result lands next turn · /jobs result "+strconv.Itoa(id)+" to read now")}
	case "mode":
		name, _ := e.fields["mode"].(string)
		return []string{cDim.Render(fmt.Sprintf("  ⇄ %s mode on — from step %d", name, toInt(e.fields["step"])))}
	case "steer":
		// The moment a /steer note reached the model — the pinned note said only
		// that it would, and nothing in the log said when, or that it ever did.
		var out []string
		notes, _ := e.fields["notes"].([]string)
		for _, n := range notes {
			out = append(out, m.indented(cToolCall, fmt.Sprintf("↪ steer delivered (step %d): ", toInt(e.fields["step"])), n)...)
		}
		return out
	case "aside":
		// A /btw side answer: the question on one line, the answer wrapped below.
		q, _ := e.fields["q"].(string)
		ans, _ := e.fields["a"].(string)
		out := []string{cLesson.Render("  ✦ by the way") + cDim.Render("  "+oneLine(q, 70))}
		tw := m.width - 4
		if tw < 20 {
			tw = 20
		}
		for _, l := range strings.Split(lipgloss.NewStyle().Width(tw).Render(ans), "\n") {
			out = append(out, cDim.Render("    "+l))
		}
		return out
	case "subagent":
		prof, _ := e.fields["profile"].(string)
		model, _ := e.fields["model"].(string)
		dir, _ := e.fields["dir"].(string)
		task, _ := e.fields["task"].(string)
		head := prof
		if model != "" {
			head += " · " + model
		}
		if dir != "" {
			head += " · " + filepath.Base(dir)
		}
		// The FULL task (an autonomous agent's whole instruction) goes on its own
		// wrapped, indented lines so it's never clipped to the viewport width.
		lines := []string{cToolCall.Render("  ⇉ spawned " + head)}
		tw := m.width - 5
		if tw < 20 {
			tw = 20
		}
		for _, tl := range strings.Split(lipgloss.NewStyle().Width(tw).Render(task), "\n") {
			lines = append(lines, cDim.Render("     "+tl))
		}
		return lines
	case "loop":
		label := fmt.Sprintf("↻ loop %d", toInt(e.fields["i"]))
		if total := toInt(e.fields["max"]); total > 0 {
			label += fmt.Sprintf("/%d", total)
		}
		if every, _ := e.fields["every"].(string); every != "" {
			label += " · every " + every
		}
		return []string{cDim.Render("— " + label + " —")}
	case "error":
		c, _ := e.fields["text"].(string)
		return []string{cErr.Render("error: " + c)}
	case "warning":
		c, _ := e.fields["text"].(string)
		return []string{cErr.Render("  ⚠ " + c)}
	case "keycmd":
		c, _ := e.fields["text"].(string)
		return []string{cDim.Render("  api_key_cmd: " + c)}
	}
	return nil
}

// renderDiff renders a unified diff like a code host: `● Update(path)` + a
// summary, then only the changed hunks (±3 context lines). Added rows get a
// green background WITH chroma syntax colors; removed rows a red background with
// plain white text; both fill the row width so the gutter is highlighted too.
func (m *tuiModel) renderDiff(path, diff string) []string {
	width := m.width
	if width < 1 {
		width = 80
	}
	add, del := 0, 0
	oldNo, newNo := 0, 0
	var body []string
	for _, ln := range strings.Split(strings.TrimRight(diff, "\n"), "\n") {
		switch {
		case strings.HasPrefix(ln, "+++"), strings.HasPrefix(ln, "---"):
			continue
		case strings.HasPrefix(ln, "@@"):
			oldNo, newNo = parseHunk(ln)
		case strings.HasPrefix(ln, "+"):
			add++
			body = append(body, diffAddRow(newNo, ln[1:], path, width))
			newNo++
		case strings.HasPrefix(ln, "-"):
			del++
			body = append(body, diffDelRow(oldNo, ln[1:], width))
			oldNo++
		default:
			body = append(body, diffCtx.Render(fmt.Sprintf(" %4d    %s", newNo, strings.TrimPrefix(ln, " "))))
			oldNo++
			newNo++
		}
	}
	const maxBody = 60
	if len(body) > maxBody {
		more := len(body) - maxBody
		body = append(body[:maxBody:maxBody], cDim.Render(fmt.Sprintf("    … %d more %s", more, plural(more, "line"))))
	}
	verb := "Update"
	if strings.Contains(diff, "@@ -0,0 ") { // new file → all additions
		verb = "Create"
	}
	h1 := lipgloss.NewStyle().Foreground(m.accent).Render("● ") + lipgloss.NewStyle().Bold(true).Render(verb+"("+path+")")
	h2 := cDim.Render(fmt.Sprintf("  ⎿  %d %s added, %d %s removed", add, plural(add, "line"), del, plural(del, "line")))
	return append([]string{h1, h2}, body...)
}

// paramStr extracts a field from a tool-call's params map as the tool reads
// it (tool.Str): a command sent as the number 123 runs as "123", so it shows,
// and pairs with its approval, as that (found by review).
func paramStr(v any, key string) string {
	if m, ok := v.(map[string]any); ok {
		return tool.Str(m, key)
	}
	return ""
}

// ANSI control sequences for building diff rows by hand (so a full-row
// background coexists with chroma's per-token foreground colors).
const (
	bgGreen = "\x1b[48;5;22m"
	bgRed   = "\x1b[48;5;52m"
	fgWhite = "\x1b[97m"
	fgReset = "\x1b[39m" // reset foreground only — keeps our background
	allOff  = "\x1b[0m"
)

// ansiBG matches background SGR sequences so chroma's own backgrounds can be
// stripped, letting our green/red show through.
var ansiBG = regexp.MustCompile("\x1b\\[(4[0-9]|48;5;[0-9]+|49)m")

// tabToSpaces expands raw tabs (gofmt's indentation char) to spaces before a
// line is measured/padded to a fixed terminal width. lipgloss.Width counts a
// tab as a single column, but a real terminal expands it to its next tab
// stop (up to 8 columns) — left as a raw byte, that mismatch understates how
// wide the row actually renders, so a background-filled row with an indented
// line silently overflows the intended width and wraps, showing up as a
// spurious blank line when the output is copied.
func tabToSpaces(s string) string { return strings.ReplaceAll(s, "\t", "    ") }

func diffAddRow(no int, code, path string, width int) string {
	code = tabToSpaces(code)
	hl := ansiBG.ReplaceAllString(highlightCode(code, path), "")
	hl = strings.ReplaceAll(strings.TrimRight(hl, "\r\n"), allOff, fgReset)
	content := fmt.Sprintf(" %4d +  ", no) + hl
	if pad := width - lipgloss.Width(content); pad > 0 {
		content += strings.Repeat(" ", pad)
	}
	return bgGreen + content + allOff
}

func diffDelRow(no int, code string, width int) string {
	content := fmt.Sprintf(" %4d -  %s", no, tabToSpaces(code))
	if pad := width - lipgloss.Width(content); pad > 0 {
		content += strings.Repeat(" ", pad)
	}
	return bgRed + fgWhite + content + allOff
}

func plural(n int, w string) string {
	if n == 1 {
		return w
	}
	return w + "s"
}

// renderCode syntax-highlights a file's content (capped) for a file.read result.
func renderCode(content, path string) []string {
	lines := strings.Split(content, "\n")
	capped := false
	if len(lines) > 40 {
		lines, capped = lines[:40], true
	}
	out := []string{cDim.Render("  → read:")}
	for _, ln := range strings.Split(highlightCode(strings.Join(lines, "\n"), path), "\n") {
		out = append(out, "    "+ln)
	}
	if capped {
		out = append(out, cDim.Render("    …"))
	}
	return out
}

// highlightCode colours code for the terminal, choosing the lexer by file path
// when known (reliable) and only falling back to content analysis otherwise —
// guessing alone often misses Python on short or single-line snippets.
func highlightCode(code, path string) string {
	lexer := lexers.Fallback
	if path != "" {
		if l := lexers.Match(path); l != nil {
			lexer = l
		}
	}
	if lexer == lexers.Fallback {
		if l := lexers.Analyse(code); l != nil {
			lexer = l
		}
	}
	style := styles.Get("github-dark")
	if style == nil {
		style = styles.Fallback
	}
	formatter := formatters.Get("terminal256")
	if formatter == nil {
		formatter = formatters.Fallback
	}
	it, err := lexer.Tokenise(nil, code)
	if err != nil {
		return code
	}
	var b strings.Builder
	if err := formatter.Format(&b, style, it); err != nil {
		return code
	}
	return b.String()
}

func parseHunk(s string) (oldStart, newStart int) {
	var a, bb, c, d int
	if n, _ := fmt.Sscanf(s, "@@ -%d,%d +%d,%d @@", &a, &bb, &c, &d); n >= 3 {
		return a, c
	}
	a, c = 0, 0
	fmt.Sscanf(s, "@@ -%d +%d @@", &a, &c)
	return a, c
}

// maxRunCallLines caps how many wrapped lines a shell command takes in the
// history, so a heredoc the size of a file doesn't push everything else off.
const maxRunCallLines = 40

// runCallLines renders a run call with its command in full, as the shell gets
// it: wrapped to the terminal, not clipped. Reported: a long Get-ChildItem path
// was cut at 80 characters of JSON (backslashes doubled), and nothing could
// show the rest, so what ran could not be checked.
func (m *tuiModel) runCallLines(command string, params any, risk string, words string, bodyStyle lipgloss.Style) []string {
	extra := ""
	if p, ok := params.(map[string]any); ok && len(p) > 1 {
		rest := make(map[string]any, len(p)-1)
		for k, v := range p {
			if k != "command" {
				rest[k] = v
			}
		}
		extra = cDim.Render(" " + compactJSON(rest))
	}
	head := words + extra // "⚙ run shell", already colored, with its status
	if risk != "" {
		head += cErr.Render("  ⚠ " + risk)
	}
	width := m.width
	if width <= 0 {
		width = 80
	}
	const indent = "    "
	limit := max(width-len(indent), 20)
	var body []string
	// Hardwrap, not Wrap: word wrapping drops the space it breaks at, and the
	// point here is to see exactly what ran.
	for _, l := range strings.Split(strings.TrimRight(command, "\n"), "\n") {
		body = append(body, strings.Split(ansi.Hardwrap(showControls(tabToSpaces(l)), limit, true), "\n")...)
	}
	out := []string{head}
	for i, l := range body {
		if i == maxRunCallLines {
			out = append(out, cDim.Render(fmt.Sprintf("%s… %d more lines", indent, len(body)-i)))
			break
		}
		out = append(out, bodyStyle.Render(indent+l))
	}
	return out
}

// approvalPanel is the pending approval, pinned at the bottom of the screen
// just above the Yes/No row — under the log, however far that has scrolled,
// for as long as the approval waits. What is being ASKED lives here, whole:
// header, risk, and the request hard-wrapped exactly as it will run, using as
// many rows as it needs. Focused (↑), the request lights up in the frame
// color. A request taller than the screen leaves room for is cut here with a
// count; its full text is in the log as well (see approvalMsg). room is the
// rows the screen has for the whole panel, rule and head included.
func (m *tuiModel) approvalPanel(room int) []string {
	if m.pending == nil {
		return nil
	}
	head, body := m.approvalLines(*m.pending)
	limit := max(min(m.panelRoom(), room-2), 1)
	if len(body) > limit {
		more := len(body) - (limit - 1)
		note := fmt.Sprintf("    … %d more lines — the whole request is in the log above", more)
		if !m.apLogged { // not in the log: it was cut only because the screen is full
			note = fmt.Sprintf("    … %d more lines don't fit — a taller window, or less in the input, shows them", more)
		}
		body = append(body[:limit-1:limit-1], cDim.Render(note))
	}
	if m.state == stApprove {
		hl := lipgloss.NewStyle().Foreground(m.accent).Bold(true)
		for i, l := range body {
			body[i] = hl.Render(ansi.Strip(l))
		}
	}
	rule := lipgloss.NewStyle().Foreground(m.accent).Render(strings.Repeat("╌", max(m.width, 1)))
	return append([]string{rule, head}, body...)
}

// panelRoom is how many rows the approval panel may give the request: the
// screen less the rest of the footer (rule, head, status, input and its
// rules, the bottom line) and a few rows of log.
func (m *tuiModel) panelRoom() int {
	return max(3, m.height-12)
}

// minLogRows is how much of the log the approval panel always leaves in sight.
const minLogRows = 3

// approvalTooTall reports whether the request needs more rows than the panel
// gives it now — then its full text goes to the log as well. Measured against
// the footer as it is (sub-agent rows, the input), the way approvalPanel cuts:
// against the bare screen, a request that sub-agent rows had already cut was
// held out of the log, and its tail showed nowhere (found by review).
func (m *tuiModel) approvalTooTall(req approvalReq) bool {
	_, body := m.approvalLines(req)
	room := m.height - 1 - m.footerRows() - minLogRows
	// Nor longer than a run call's own log entry: held, answered, it would go
	// there cut at maxRunCallLines, and once the prompt closed its tail was
	// readable nowhere (found by review, on a tall terminal).
	return len(body) > max(min(m.panelRoom(), room-2, maxRunCallLines), 1)
}

// footerRows is how many rows View puts under the log besides the approval
// panel: the sub-agents, the status line, thinking, /btw asides, staged
// /config changes, the queue, the input with its rules, and the bottom line.
func (m *tuiModel) footerRows() int {
	var rows []string
	if sub := m.renderSubs(); sub != "" {
		rows = append(rows, fitWidth(sub, m.width))
	}
	rows = append(rows, "status")
	rows = append(rows, m.thinkingView()...)
	rows = append(rows, m.steerView()...)
	rows = append(rows, m.stagedView()...)
	rows = append(rows, m.queuedView()...)
	top := "rule"
	if m.app != nil { // the session's name is in it, and may run to more rows
		top = m.topRule(lipgloss.NewStyle())
	}
	rows = append(rows, top, m.input.View(), "rule", "bottom")
	return lipgloss.Height(strings.Join(rows, "\n"))
}

// keepPendingReadable puts the pending request in the log whole once the
// panel would cut it: the input grew, sub-agent rows came up, the window
// shrank, or ctrl+l cleared the copy. Run after every message (Update), so
// what y answers can always be read somewhere (found by review).
func (m *tuiModel) keepPendingReadable() {
	if m.pending == nil {
		return
	}
	if len(m.history) < m.apLogEnd { // ctrl+l, /clear, /new: the copy is gone
		m.apLogged = false
	}
	if !m.apLogged && m.approvalTooTall(*m.pending) {
		m.logPending()
	}
}

// logPending puts the pending request in the log whole.
func (m *tuiModel) logPending() {
	head, body := m.approvalLines(*m.pending)
	m.push(head)
	m.push(body...)
	m.apLogged, m.apLogEnd = true, len(m.history)
}

// runDetail is what the run tool asks approval with for the call e — its
// command, and "\n  in: <cwd>" when it runs elsewhere (internal/tool/run.go)
// — or "" if e is not a shell call. It pairs a call with its approval.
func runDetail(e uiEvent) string {
	if e.kind != "tool_call" {
		return ""
	}
	if t, _ := e.fields["tool"].(string); t != "run" {
		return ""
	}
	c := paramStr(e.fields["params"], "command")
	if c == "" {
		return ""
	}
	if cwd := paramStr(e.fields["params"], "cwd"); cwd != "" && cwd != "." {
		c += "\n  in: " + cwd
	}
	return c
}

// tracksCall reports whether e is a call drawn as a tracked block (see
// callRef) with its result: a shell command or a web call. Other calls are
// tracked too, plain: only their words, for an approval to color.
func tracksCall(e uiEvent) bool {
	if e.kind != "tool_call" {
		return false
	}
	t, _ := e.fields["tool"].(string)
	return (t == "run" && paramStr(e.fields["params"], "command") != "") || t == "web"
}

// routeCall logs a call, or holds it, and reports whether e was one. The
// call of the approval now waiting is held until it is answered; one answered
// before it arrived is already in the log and is dropped; any other is
// logged, and remembered in case its approval comes after it.
func (m *tuiModel) routeCall(e uiEvent) bool {
	if e.kind != "tool_call" {
		return false
	}
	if !tracksCall(e) {
		c := &callRef{e: e, plain: true}
		m.logCall(c)
		m.takeLateAnswer(c)
		return true
	}
	if d := runDetail(e); d != "" {
		if m.pending != nil && m.apHold && m.apCall == nil && m.pending.detail == d {
			m.apCall = &e
			return true
		}
		if m.lateCall == d {
			m.lateCall = ""
			// Its row was drawn from the approval; give it the call's number,
			// or its result has nothing to pair with.
			for i := len(m.runCalls) - 1; i >= 0; i-- {
				if c := m.runCalls[i]; c.e.fields["call_seq"] == nil && runDetail(c.e) == d {
					c.e.fields["call_seq"] = e.fields["call_seq"]
					break
				}
			}
			return true
		}
	}
	c := &callRef{e: e}
	m.logCall(c)
	m.takeLateAnswer(c)
	return true
}

// routeResult draws the result of the tracked call it belongs to, and reports
// whether e was one. Calls that change nothing run side by side (two web
// fetches in one turn), so a result is paired by its call's number (the
// agent's call_seq), not taken to be the newest call's (found by review: the
// first fetch's page went under the second's URL). A result whose call is no
// longer tracked is drawn on its own. The call's "run shell" / "web fetch"
// turns green or red; the output itself is not colored.
func (m *tuiModel) routeResult(e uiEvent) bool {
	if e.kind != "observation" || len(m.runCalls) == 0 {
		return false
	}
	tool, _ := e.fields["tool"].(string)
	var c *callRef
	seq := e.fields["call_seq"]
	for i := len(m.runCalls) - 1; i >= 0 && c == nil; i-- {
		r := m.runCalls[i]
		ct, _ := r.e.fields["tool"].(string)
		switch {
		case seq != nil && r.e.fields["call_seq"] == seq:
			c = r
		case seq == nil && r.obs == nil && ct == tool:
			c = r // no number to pair by: the newest call of that tool still waiting
		}
	}
	if c == nil {
		return false
	}
	ct, _ := c.e.fields["tool"].(string)
	if c.obs != nil || tool != ct {
		return false
	}
	c.obs = &e
	latest := c == m.runCalls[len(m.runCalls)-1]
	if c.plain {
		// Its result is drawn as before (renderEvent), but a refusal: the
		// call's words are red and its status line is in, so the tool's
		// "edit x denied by user" would only repeat it.
		return c.denied && c.out != nil && deniedResult(e)
	}
	if c.denied && c.out != nil {
		if deniedResult(e) {
			return true // its status line is already there; the "was not run: <command>" would repeat it
		}
		// Not a refusal, so this row was not the denied call: a sub-agent
		// asked for the same command, and its denial was taken for this one
		// (found by review). What happened is shown, not hidden under
		// "denied" — a failure as much as a success.
		c.denied, c.verdict = false, ""
		m.redrawCall(c, latest)
		return true
	}
	m.redrawCall(c, latest)
	if !latest && len(c.rows) > 0 {
		// Another call came in after it: say whose output this is, or it
		// reads as the output of the call just above.
		m.push(cDim.Render(fitWidth("  ↳ "+strings.TrimSpace(ansi.Strip(c.rows[0])), m.width)))
	}
	c.outStart, c.out = len(m.history), m.resultRows(c, latest)
	m.push(c.out...)
	return true
}

// deniedResult reports whether e is a tool's answer to a refusal — the run
// tool's "command denied by user: …", the gate's "run … denied by user", a
// prompt that ran out ("… was not run: nobody answered …") — rather than what
// a command that ran printed, which starts "exit N", or its timeout.
func deniedResult(e uiEvent) bool {
	isErr, _ := e.fields["is_error"].(bool)
	content, _ := e.fields["content"].(string)
	return isErr && !strings.HasPrefix(content, "exit ") &&
		(strings.Contains(content, "denied by user") || strings.Contains(content, " was not run: nobody answered"))
}

// logCall pushes c as the newest call; the one before it dims.
func (m *tuiModel) logCall(c *callRef) {
	if n := len(m.runCalls); n > 0 {
		m.redrawCall(m.runCalls[n-1], false)
	}
	c.rows = m.callRows(c, true)
	c.start = len(m.history)
	m.runCalls = append(m.runCalls, c)
	if len(m.runCalls) > 32 { // every call is tracked now, not only shell and web ones
		m.runCalls = m.runCalls[1:]
	}
	m.push(c.rows...)
}

// callRows draws a tracked call. Every call's words ("⚙ run shell", "⚙ file
// edit") are in the color of its approval: green when someone was asked and
// said yes, red when it was refused, the tool color when nobody was asked.
// How a shell or web call went ends its first line, in its own color:
// "⚙ run shell: exit 0", "⚙ web fetch {"url":…}: failed". Reported: a file call got its
// approval as a line of its own under it, while "run shell" took the color
// of its exit code. The command is bright while it is the newest call and
// dim once a newer one is in the log; a plain call's detail is always dim.
func (m *tuiModel) callRows(c *callRef, latest bool) []string {
	head := cToolCall
	switch {
	case c.denied:
		head = cErr
	case c.approved:
		head = cOk
	}
	body := cDim
	if latest && !c.plain {
		body = cBright
	}
	t, _ := c.e.fields["tool"].(string)
	a, _ := c.e.fields["action"].(string)
	risk, _ := c.e.fields["risk"].(string)
	status := callStatus(c)
	if t == "run" && !c.plain {
		return m.runCallLines(paramStr(c.e.fields["params"], "command"), c.e.fields["params"], risk, head.Render("  ⚙ run "+a)+status, body)
	}
	detail := compactJSON(c.e.fields["params"])
	if t == "file" { // the content shows below as a diff; just name the path here
		if p := paramStr(c.e.fields["params"], "path"); p != "" {
			detail = p
		}
	}
	line := head.Render("  ⚙ "+t+" "+a) + body.Render(" "+detail) + status
	// Only when the scorer had something to say. A number on every routine
	// call is noise, and noise is how a risk signal gets tuned out.
	if risk != "" {
		line += cErr.Render("  ⚠ " + risk)
	}
	return []string{line}
}

// callStatus is how a finished shell or web call went, for its first line:
// ": exit N" (green for 0, red otherwise) from the shell result's first line
// (internal/tool/run.go), else ": ok" or ": failed". "" while it runs, for a
// refused call (its status line says so) and for plain calls, whose result
// below says it.
func callStatus(c *callRef) string {
	if c.plain || c.denied || c.obs == nil {
		return ""
	}
	isErr, _ := c.obs.fields["is_error"].(bool)
	content, _ := c.obs.fields["content"].(string)
	first, _, _ := strings.Cut(content, "\n")
	switch {
	case exitLine.MatchString(first):
		if first == "exit 0" {
			return cDim.Render(": ") + cOk.Render(first)
		}
		return cDim.Render(": ") + cErr.Render(first)
	case isErr:
		return cDim.Render(": ") + cErr.Render("failed")
	}
	return cDim.Render(": ") + cOk.Render("ok")
}

// resultLines draws a tracked call's output, uncolored: normal text while its
// call is the newest, dim after; the marker says how it went. A shell result
// starts with its "exit N" line (internal/tool/run.go), which is not output:
// it is on the call's own line (callStatus), so it is left out here.
func resultLines(e uiEvent, content string, latest bool) []string {
	style := cDim
	if latest {
		style = cBright
	}
	isErr, _ := e.fields["is_error"].(bool)
	marker := "→"
	if isErr {
		marker = "✖"
	}
	if first, rest, _ := strings.Cut(content, "\n"); exitLine.MatchString(first) {
		if tool, _ := e.fields["tool"].(string); tool == "run" {
			if strings.TrimSpace(rest) == "" {
				return nil
			}
			content = rest
		}
	}
	return outputLines(content, marker, style)
}

var exitLine = regexp.MustCompile(`^exit -?\d+$`)

// redrawCall draws c again in place, as the newest call or not, with its
// output if it has any. Rows changed since (a /clear wiped them) are left
// alone.
func (m *tuiModel) redrawCall(c *callRef, latest bool) {
	changed := m.replaceRows(c.start, c.rows, m.callRows(c, latest))
	if changed != nil {
		c.rows = changed
	}
	if c.out != nil {
		if out := m.replaceRows(c.outStart, c.out, m.resultRows(c, latest)); out != nil {
			c.out = out
		}
	}
}

// replaceRows swaps the log rows old, found at start, for rows, and returns
// rows — or nil if old is no longer there. Tracked rows after it move along
// if the count changed.
func (m *tuiModel) replaceRows(start int, old, rows []string) []string {
	end := start + len(old)
	if start < 0 || end > len(m.history) || !slices.Equal(m.history[start:end], old) {
		return nil
	}
	if slices.Equal(old, rows) {
		return rows
	}
	atBottom := !m.ready || m.vp.AtBottom()
	m.history = slices.Concat(m.history[:start], rows, m.history[end:])
	if d := len(rows) - len(old); d != 0 {
		for _, c := range m.runCalls {
			if c.start > start {
				c.start += d
			}
			if c.out != nil && c.outStart > start {
				c.outStart += d
			}
		}
	}
	m.rewrapLog()
	if m.ready {
		m.vp.SetContent(m.renderContent())
		if atBottom {
			m.vp.GotoBottom()
		}
	}
	return rows
}

// takeBackRunCall takes the shell call an approval is about out of the log,
// to hold until the answer, if it is there and its rows are untouched (a
// /clear since would have wiped them).
func (m *tuiModel) takeBackRunCall(detail string) {
	for i := len(m.runCalls) - 1; i >= 0; i-- {
		c := m.runCalls[i]
		if c.obs != nil || runDetail(c.e) != detail {
			continue
		}
		if m.replaceRows(c.start, c.rows, []string{}) == nil {
			continue // not in the log as drawn any more
		}
		m.runCalls = append(m.runCalls[:i], m.runCalls[i+1:]...)
		if n := len(m.runCalls); n > 0 && i == n {
			m.redrawCall(m.runCalls[n-1], true) // the one before is the newest again
		}
		e := c.e
		m.apCall = &e
		return
	}
}

// logAnswer logs the answer to req. A held shell call goes into the log now:
// if allowed, in the tool color until its result turns it green or red, with
// note, if any, under it ("won't ask about … again this session"); if not, in
// red with one status line in place of its result, like an exit code: note,
// or "denied". If its call event has not arrived yet, it is made from the
// approval itself, and the event is dropped when it comes. Anything else gets
// a "→ allowed/denied" line.
func (m *tuiModel) logAnswer(req approvalReq, ok bool, note string) {
	verdict := note
	if verdict == "" {
		verdict = "denied"
	}
	switch {
	case m.apHold:
		call := m.apCall
		if call == nil {
			params := map[string]any{"command": req.detail}
			if i := strings.LastIndex(req.detail, "\n  in: "); i >= 0 {
				params = map[string]any{"command": req.detail[:i], "cwd": req.detail[i+len("\n  in: "):]}
			}
			call = &uiEvent{kind: "tool_call", fields: map[string]any{"tool": "run", "action": "shell", "params": params, "risk": req.risk}}
			m.lateCall = req.detail
		}
		c := &callRef{e: *call, denied: !ok, approved: ok}
		m.logCall(c)
		switch {
		case !ok:
			// The tool's own "was not run: …" result repeats the command; this
			// line stands in for it, and the result is absorbed when it comes
			// (routeResult). Reported: a timed-out prompt showed the command
			// a second time, in full.
			c.verdict = verdict
			c.outStart, c.out = len(m.history), m.resultRows(c, true)
			m.push(c.out...)
		case note != "":
			m.push(cDim.Render("    " + note))
		}
	default:
		// Any other call: its words turn green or red where they are, with a
		// refusal's status line and the note under it — no "→ allowed" line of
		// its own. One not in the log yet gets it when it comes (routeCall).
		if c := m.callAnswered(req); c != nil {
			m.answerCall(c, ok, verdict, note)
			break
		}
		// No call of it in the log (a sub-agent's is drawn on its own line,
		// or it has not come in yet): the answer gets a line of its own, taken
		// back out if the call comes after all.
		line := cDim.Render("  → ") + cErr.Render(verdict)
		if ok {
			line = cDim.Render("  → ") + cOk.Render("allowed")
			if note != "" {
				line += cDim.Render(" · " + note)
			}
		}
		m.lateAnswers = append(m.lateAnswers, lateAnswer{req: req, ok: ok, verdict: verdict, note: note, start: len(m.history), row: line})
		m.push(line)
	}
	m.apHold, m.apCall = false, nil
}

// callAnswered is the newest call in the log still waiting for the answer to
// req, or nil.
func (m *tuiModel) callAnswered(req approvalReq) *callRef {
	for i := len(m.runCalls) - 1; i >= 0; i-- {
		if c := m.runCalls[i]; c.obs == nil && !c.approved && !c.denied && asks(req, c.e) {
			return c
		}
	}
	return nil
}

// asks reports whether req is the approval the call e asks for: a shell call
// by its command (and directory), a file call by its action and path (as the
// file tool and the risk check ask), git by the tool, anything else by the
// tool's name as the kind.
func asks(req approvalReq, e uiEvent) bool {
	t, _ := e.fields["tool"].(string)
	a, _ := e.fields["action"].(string)
	switch t {
	case "run":
		return req.kind == "run" && runDetail(e) == req.detail
	case "file":
		return req.kind == a && req.detail == paramStr(e.fields["params"], "path")
	}
	return req.kind == t
}

// answerCall gives c its answer: its words green or red, a refusal's status
// line in place of its result, the note under it.
func (m *tuiModel) answerCall(c *callRef, ok bool, verdict, note string) {
	c.approved, c.denied = ok, !ok
	m.redrawCall(c, c == m.runCalls[len(m.runCalls)-1])
	switch {
	case !ok:
		c.verdict = verdict
		c.outStart, c.out = len(m.history), m.resultRows(c, true)
		m.push(c.out...)
	case note != "":
		m.push(cDim.Render("    " + note))
	}
}

// takeLateAnswer gives c an answer that came in before it, if one did. An
// answer waits for a few calls at most: past that its call is not coming
// (a sub-agent's, drawn on its own line), and it would color the wrong one.
func (m *tuiModel) takeLateAnswer(c *callRef) {
	kept := m.lateAnswers[:0]
	var found *lateAnswer
	for i := range m.lateAnswers {
		la := m.lateAnswers[i]
		switch {
		case found == nil && asks(la.req, c.e):
			found = &la
		case la.received < 4:
			la.received++
			kept = append(kept, la)
		}
	}
	m.lateAnswers = kept
	if found == nil {
		return
	}
	// Its line goes; the call moves up into its place (replaceRows shifts it).
	m.replaceRows(found.start, []string{found.row}, []string{})
	for i := range m.lateAnswers {
		if m.lateAnswers[i].start > found.start {
			m.lateAnswers[i].start--
		}
	}
	m.answerCall(c, found.ok, found.verdict, found.note)
}

// resultRows draws c's result: for a call that was not allowed, its one
// status line ("✖ auto-denied · no answer in 5m"), red like a failed exit
// code; else its output (resultLines).
func (m *tuiModel) resultRows(c *callRef, latest bool) []string {
	if c.denied && c.verdict != "" {
		return []string{cDim.Render("  ✖ ") + cErr.Render(c.verdict)}
	}
	if c.obs == nil {
		return nil
	}
	content, _ := c.obs.fields["content"].(string)
	return resultLines(*c.obs, content, latest)
}

// focusApproval moves the keys to the pending prompt (↑): the input greys
// out and the request in the panel lights up. Yes is selected, so ↑ Enter
// answers it: ↑ is the step that keeps typing from answering, and ↑ ← Enter
// was one key too many (Stas). But ↑ is also the key for the previous
// message, and a prompt that came in just before it would be one Enter from
// yes, unseen (found by review): one on screen for less than approvalFresh
// starts on No, counted from when it could be seen: one that came in behind
// /config is new when the panel closes.
func (m *tuiModel) focusApproval() {
	m.preApprove = m.state
	m.state = stApprove
	m.approveChoice = !m.apShown.IsZero() && time.Since(m.apShown) >= approvalFresh
}

// trackApprovalShown keeps apShown: when the pending prompt came on screen,
// zero while a panel (config, sessions, agents, rewind...) covers it. Run after
// every message (Update).
func (m *tuiModel) trackApprovalShown() {
	visible := m.pending != nil && (m.state == stIdle || m.state == stRunning || m.state == stApprove)
	switch {
	case !visible:
		m.apShown = time.Time{}
	case m.apShown.IsZero():
		m.apShown = time.Now()
	}
}

// approvalFresh is how long a prompt has been on screen before ↑ Enter may
// approve it. A var so tests can set it.
var approvalFresh = time.Second

// unfocusApproval goes back to typing without answering (↓ or esc).
func (m *tuiModel) unfocusApproval() {
	m.state = m.preApprove
}

// approvalLines renders an approval request: a header (kind and risk), and
// the request hard-wrapped to the terminal exactly as it will run — word
// wrap would drop the space at each break. Every line goes through
// showControls, so the request cannot redraw itself into something else.
func (m *tuiModel) approvalLines(req approvalReq) (head string, body []string) {
	risk := ""
	if req.risk != "" {
		risk = cErr.Render("   ⚠ " + req.risk)
	}
	kind := req.kind
	if kind == "run" {
		kind = "run shell"
	}
	head = cToolCall.Render("  ⚠ approve "+kind) + risk
	width := m.width
	if width <= 0 {
		width = 80
	}
	const indent = "    "
	limit := max(width-len(indent), 1) // no wider than the screen: a clipped row loses part of the request
	for _, l := range strings.Split(strings.TrimRight(req.detail, "\n"), "\n") {
		for _, w := range strings.Split(ansi.Hardwrap(showControls(tabToSpaces(l)), limit, true), "\n") {
			body = append(body, indent+w)
		}
	}
	return head, body
}

// showControls spells out the characters a terminal would act on or hide
// instead of print: escape sequences, carriage returns, bidi marks, zero-width
// and non-breaking spaces. The command comes from the model, and printed raw it
// could redraw its own line or look like another command, so the history would
// show a command other than the one that ran.
func showControls(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r < 0x80 && unicode.IsControl(r):
			fmt.Fprintf(&b, "\\x%02x", r)
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || (unicode.Is(unicode.Zs, r) && r != ' '):
			fmt.Fprintf(&b, "\\u%04x", r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func compactJSON(v any) string {
	if v == nil {
		return ""
	}
	// json.Marshal HTML-escapes &, <, > into \uXXXX by default (meant for
	// embedding JSON in an HTML <script> tag) — irrelevant here, and it turns an
	// ordinary shell command like "a && b" into an unreadable escape sequence
	// in the tool-call preview.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return ""
	}
	s := strings.TrimRight(buf.String(), "\n") // Encoder appends a trailing newline
	if s == "{}" || s == "null" {
		return ""
	}
	if clipped, truncated := textutil.Clip(s, 80); truncated {
		s = clipped + "…"
	}
	return s
}

// outputLines renders a (possibly multi-line) tool result, capped, with a marker
// on the first line — so command output and multi-line errors are actually
// visible instead of truncated to one line.
func outputLines(content, marker string, style lipgloss.Style) []string {
	lines := strings.Split(strings.TrimRight(content, "\n"), "\n")
	capped := false
	if len(lines) > 25 {
		lines, capped = lines[:25], true
	}
	out := make([]string, 0, len(lines)+1)
	for i, ln := range lines {
		if i == 0 {
			out = append(out, cDim.Render("  "+marker+" ")+style.Render(ln))
		} else {
			out = append(out, cDim.Render("    ")+style.Render(ln))
		}
	}
	if capped {
		out = append(out, cDim.Render("    …"))
	}
	return out
}

// goalBadge shows that goal mode is ON, and how much of its budget is left.
//
// Nothing in the status line said a goal was standing. Reported live: a goal with
// a 255-refeed budget ended a run having spent zero of them, and the only sign
// anything had been pursued at all was the one-off "🎯 goal set" line, long
// scrolled away. A mode that changes when a run is allowed to stop should be
// visible while it is on.
func (m *tuiModel) goalBadge() string {
	g := m.app.goalSnapshot()
	if g.Text == "" {
		return ""
	}
	label := "🎯 goal"
	if g.Status == "incomplete" {
		label = "🎯 goal (resumable)"
	}
	if ttl := m.app.cfg.GoalMaxReturns; ttl > 0 {
		label += fmt.Sprintf(" · judge re-feeds up to %d×", ttl)
	} else {
		label += " · judge off"
	}
	return cDim.Render(" · ") + cGoal.Render(label)
}

// ctxMeter renders the current context fill as a colored percentage — dim under
// half, warn as it approaches the auto-compact threshold, red once it will compact.
// Empty when there's no window or nothing sent yet.
// Reads the agent's own main-turn figure, not client.Context(): the client
// reports whatever request went out LAST, and the judge, the reflection pass,
// Compact and /btw asides all share that client. Reported live: right after
// "/compact" the meter fell from 134% to 1% — the size of the compaction
// request itself, not of the session. Agent.PromptTokens moves on main turns
// and nothing else, so it still climbs live during a long task (which the
// host's end-of-task lastRealContext cannot do) without any side call
// repainting it.
func (m *tuiModel) ctxMeter() string {
	used := m.app.ag.PromptTokens()
	if m.app.cfg.Memory == "raw" {
		return ctxMeterFor(used, m.app.activeLLM().ContextWindow, 0) // no auto-compact threshold to warn toward
	}
	return ctxMeterFor(used, m.app.activeLLM().ContextWindow, compactThreshold(m.app.cfg.CompactThreshold))
}

// ctxMeterFor is the pure part of the meter, split out for tests. ratio <= 0
// means no auto-compact threshold applies (memory "raw") — the meter still
// shows fill level but never turns red.
func ctxMeterFor(used, win int, ratio float64) string {
	if win <= 0 || used <= 0 {
		return ""
	}
	pct := used * 100 / win
	s := fmt.Sprintf("ctx %d%%", pct)
	switch {
	case ratio > 0 && float64(used) >= float64(win)*ratio:
		return cErr.Render(s + "⚠") // at/over the auto-compact threshold
	case pct >= ctxWarnPercent:
		return cToolCall.Render(s)
	default:
		return cDim.Render(s)
	}
}

// ctxWarnPercent is the fill level at which the ctx meter turns to the warn color
// (the red ⚠ comes later, at the autoCompactRatio threshold).
const ctxWarnPercent = 50

// colorizeDiff tints one unified-diff line: added green, removed red, hunk headers
// accented, file headers dim — leaving stat/plain lines as-is.
func colorizeDiff(line string) string {
	switch {
	case strings.HasPrefix(line, "diff --git"), strings.HasPrefix(line, "index "),
		strings.HasPrefix(line, "+++"), strings.HasPrefix(line, "---"):
		return cDim.Render(line)
	case strings.HasPrefix(line, "@@"):
		return cToolCall.Render(line)
	case strings.HasPrefix(line, "+"):
		return cOk.Render(line)
	case strings.HasPrefix(line, "-"):
		return cErr.Render(line)
	default:
		return line
	}
}

func humanK(n int) string {
	if n >= 1000 {
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	}
	return fmt.Sprintf("%d", n)
}

func toInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	}
	return 0
}
