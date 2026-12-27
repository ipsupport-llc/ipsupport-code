package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/ipsupport-llc/ipsupport-code/internal/llm"
)

func runningTUI(t *testing.T) (*tuiModel, *bool) {
	t.Helper()
	cancelled := false
	m := &tuiModel{app: wiredApp(t), state: stRunning, width: 80, input: textarea.New(), ctx: context.Background()}
	m.bridge = newBridge()
	m.input.Focus()
	m.cancel = func() { cancelled = true }
	return m, &cancelled
}

// Messages typed one after another while a task ran go as one task; a
// command between them still runs on its own.
func TestQueuedMessagesGoAsOneTask(t *testing.T) {
	m := &tuiModel{app: wiredApp(t), state: stIdle, width: 80, input: textarea.New(), ctx: context.Background(), bridge: newBridge()}
	m.queued = []string{"first", "second", "/help", "third"}
	m.drainQueue()
	if want := []string{"/help", "third"}; !slices.Equal(m.queued, want) {
		t.Fatalf("queue after the first task = %q, want %q — the first two should have gone as one", m.queued, want)
	}
	if m.state != stRunning {
		t.Fatalf("state = %v, want a running task", m.state)
	}
}

// ctrl+x ctrl+s stops the task and goes on with what was typed: the queue in
// its order, the input last.
func TestCtrlXCtrlSSendsNow(t *testing.T) {
	m, cancelled := runningTUI(t)
	m.queued = []string{"one", "/status", "two"}
	m.input.SetValue("three")
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlX})
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlS})
	if !*cancelled || !m.taskCancelled {
		t.Fatal("the running task wasn't cancelled")
	}
	// The queue keeps its order — /status still applies before "two" — and the
	// input joins the message before it.
	if want := []string{"one", "/status", "two\n\nthree"}; !slices.Equal(m.queued, want) {
		t.Fatalf("queue = %q, want %q", m.queued, want)
	}
	if m.input.Value() != "" {
		t.Fatalf("input not cleared: %q", m.input.Value())
	}
}

// ctrl+x ctrl+x sends what was typed into the running task instead.
func TestCtrlXCtrlXSteers(t *testing.T) {
	m, cancelled := runningTUI(t)
	m.queued = []string{"one"}
	m.input.SetValue("two")
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlX})
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlX})
	if *cancelled {
		t.Fatal("steering cancelled the task")
	}
	if want := []string{"one\n\ntwo"}; !slices.Equal(m.steer, want) {
		t.Fatalf("steer = %q, want %q", m.steer, want)
	}
	if len(m.queued) != 0 || m.input.Value() != "" {
		t.Fatalf("queue = %q, input = %q, want both taken", m.queued, m.input.Value())
	}
}

// With a /command queued, what follows it was written for after it: only
// the input steers.
func TestCtrlXCtrlXLeavesAQueueWithACommand(t *testing.T) {
	m, _ := runningTUI(t)
	m.queued = []string{"/manual", "one"}
	m.input.SetValue("two")
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlX})
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlX})
	if want := []string{"two"}; !slices.Equal(m.steer, want) {
		t.Fatalf("steer = %q, want %q", m.steer, want)
	}
	if want := []string{"/manual", "one"}; !slices.Equal(m.queued, want) {
		t.Fatalf("queue = %q, want it untouched", m.queued)
	}
}

// A ctrl+x left hanging when a task ends doesn't carry into the next one.
func TestCtrlXDoesNotOutliveTheTask(t *testing.T) {
	m, _ := runningTUI(t)
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlX})
	m.afterTask()
	if m.chordX {
		t.Fatal("ctrl+x still armed after the task ended")
	}
	m.chordX = true
	m.startTask()
	if m.chordX {
		t.Fatal("ctrl+x still armed when the next task started")
	}
}

// A held-back typo stays out of the prompt history, and ctrl+x checks it too.
func TestTypoIsNotRecordedOrSent(t *testing.T) {
	m := idleTUI(t)
	m.input.SetValue("/ia key openai sk-secret")
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	for _, h := range m.app.promptHist {
		if strings.Contains(h, "sk-secret") {
			t.Fatalf("the held line went into the history: %q", h)
		}
	}
	r, _ := runningTUI(t)
	r.input.SetValue("/ia key openai sk-secret")
	r.handleKey(tea.KeyMsg{Type: tea.KeyCtrlX})
	r.handleKey(tea.KeyMsg{Type: tea.KeyCtrlS})
	if len(r.queued) != 0 || r.taskCancelled {
		t.Fatalf("ctrl+x ctrl+s sent a held line: queue %q", r.queued)
	}
	r, _ = runningTUI(t) // a fresh guard: the same line twice is a deliberate send
	r.input.SetValue("/ia key openai sk-secret")
	r.handleKey(tea.KeyMsg{Type: tea.KeyCtrlX})
	r.handleKey(tea.KeyMsg{Type: tea.KeyCtrlX})
	if len(r.steer) != 0 {
		t.Fatalf("ctrl+x ctrl+x steered with a held line: %q", r.steer)
	}
}

// Any other key after ctrl+x is an ordinary key.
func TestCtrlXThenOtherKeyTypes(t *testing.T) {
	m, cancelled := runningTUI(t)
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlX})
	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("a")})
	if m.input.Value() != "a" || *cancelled || m.chordX {
		t.Fatalf("input = %q, cancelled = %v, chord still armed = %v", m.input.Value(), *cancelled, m.chordX)
	}
}

func idleTUI(t *testing.T) *tuiModel {
	t.Helper()
	m := &tuiModel{app: wiredApp(t), state: stIdle, width: 80, input: textarea.New(), ctx: context.Background(), bridge: newBridge()}
	m.input.Focus()
	return m
}

// Home and End move in the input; with nothing typed they still scroll the log.
func TestHomeEndMoveInTheInput(t *testing.T) {
	for _, running := range []bool{false, true} {
		m := idleTUI(t)
		if running {
			m.state = stRunning
			m.cancel = func() {}
		}
		m.input.SetValue("hello world")
		m.handleKey(tea.KeyMsg{Type: tea.KeyHome})
		m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(">")})
		if got := m.input.Value(); got != ">hello world" {
			t.Errorf("running=%v: after Home and a key, input = %q", running, got)
		}
		m.handleKey(tea.KeyMsg{Type: tea.KeyEnd})
		m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("<")})
		if got := m.input.Value(); got != ">hello world<" {
			t.Errorf("running=%v: after End and a key, input = %q", running, got)
		}
	}
	m := idleTUI(t)
	if m.inputTakes("home") || m.inputTakes("end") {
		t.Error("Home/End with an empty input should scroll the log")
	}
}

// ↑ and ↓ move between the lines of a multi-line input; past its first or
// last line they do what they did before.
func TestArrowsMoveBetweenInputLines(t *testing.T) {
	m := idleTUI(t)
	m.input.SetValue("one\ntwo\nthree") // the cursor ends on the last line
	if m.inputTakes("down") {
		t.Error("↓ on the last line should be the log's")
	}
	if !m.inputTakes("up") {
		t.Fatal("↑ on the last line of three should move in the input")
	}
	m.handleKey(tea.KeyMsg{Type: tea.KeyUp})
	m.handleKey(tea.KeyMsg{Type: tea.KeyUp})
	if m.input.Line() != 0 {
		t.Fatalf("after ↑↑ the cursor is on line %d, want 0", m.input.Line())
	}
	if m.inputTakes("up") {
		t.Error("↑ on the first line should recall history again")
	}
	m.input.SetValue("one line")
	if m.inputTakes("up") || m.inputTakes("down") {
		t.Error("a one-line input should leave ↑/↓ to history and the log")
	}
}

// A backslash at the end and Enter make a new line instead of sending.
func TestBackslashEnterIsANewline(t *testing.T) {
	m := idleTUI(t)
	m.input.SetValue(`first line\`)
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	if got := m.input.Value(); got != "first line\n" {
		t.Fatalf("input = %q, want the backslash turned into a newline", got)
	}
	if m.state != stIdle {
		t.Fatalf("Enter after a backslash sent the message (state %v)", m.state)
	}
}

// stubClipboard stands in for the macOS clipboard: img is what it holds (nil
// for no image), err what reading it fails with.
func stubClipboard(t *testing.T, img []byte, err error) {
	t.Helper()
	old, oldOK := clipboardImage, imagePasteSupported
	t.Cleanup(func() { clipboardImage, imagePasteSupported = old, oldOK })
	imagePasteSupported = true
	clipboardImage = func(dst string) (bool, error) {
		if err != nil || img == nil {
			return false, err
		}
		return true, os.WriteFile(dst, img, 0o600)
	}
	oldText := clipboardText
	t.Cleanup(func() { clipboardText = oldText })
	clipboardText = func() (string, error) { return "copied text", nil }
}

// ctrlV presses ctrl+v and lands the clipboard read the way the program does.
func ctrlV(t *testing.T, m *tuiModel) {
	t.Helper()
	_, cmd := m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlV})
	if cmd == nil {
		t.Fatal("ctrl+v started no clipboard read")
	}
	msg, ok := cmd().(imagePastedMsg)
	if !ok {
		t.Fatal("the clipboard read brought back no imagePastedMsg")
	}
	m.imagePasted(msg)
}

// ctrl+v with an image on the clipboard saves it and puts its mark where the
// cursor is; the task carrying the mark sends the image.
func TestCtrlVPastesAnImage(t *testing.T) {
	stubClipboard(t, []byte("png bytes"), nil)
	m := idleTUI(t)
	m.input.SetValue("what is on  ?")
	m.input.SetCursor(len("what is on "))
	ctrlV(t, m)
	if got := m.input.Value(); got != "what is on [image #1] ?" {
		t.Fatalf("input = %q", got)
	}
	path := m.images[1]
	if data, err := os.ReadFile(path); err != nil || string(data) != "png bytes" {
		t.Fatalf("saved image %q: %q, %v", path, data, err)
	}
	ctrlV(t, m)
	if got := m.imagesIn("[image #2] and [image #1] and [image #1] and [image #9]"); !slices.Equal(got, []string{m.images[2], m.images[1]}) {
		t.Fatalf("imagesIn = %q", got)
	}
}

// Numbers go on from the images kept from earlier runs, so an old prompt's
// mark can't name a new image.
func TestImageNumbersGoOn(t *testing.T) {
	stubClipboard(t, []byte("png bytes"), nil)
	m := idleTUI(t)
	dir := m.app.statePath("images")
	os.MkdirAll(dir, 0o700)
	os.WriteFile(filepath.Join(dir, "41-1700000000.png"), []byte("old"), 0o600)
	ctrlV(t, m)
	if got := m.input.Value(); got != "[image #42]" {
		t.Fatalf("input = %q, want the number after the kept 41", got)
	}
}

// Off macOS ctrl+v is the input's own text paste; with no image on the
// clipboard it falls back to that; a clipboard that can't be read says so.
func TestCtrlVWithoutAnImage(t *testing.T) {
	stubClipboard(t, nil, nil)
	imagePasteSupported = false
	m := idleTUI(t)
	if m.pasteImage() != nil {
		t.Fatal("ctrl+v read the clipboard for an image off macOS")
	}
	imagePasteSupported = true
	ctrlV(t, m)
	if len(m.images) != 0 || strings.Contains(strings.Join(m.history, "\n"), "can't paste") {
		t.Fatalf("no image on the clipboard: images = %v, log %q", m.images, m.history)
	}
	if got := m.input.Value(); got != "copied text" {
		t.Fatalf("with text on the clipboard ctrl+v put %q in the input, want the text", got)
	}
	stubClipboard(t, nil, errors.New("osascript: boom"))
	m = idleTUI(t)
	ctrlV(t, m)
	if !strings.Contains(strings.Join(m.history, "\n"), "can't paste the image") {
		t.Errorf("a failed clipboard read wasn't reported: %q", m.history)
	}
}

// While a task runs, ctrl+v pastes an image into what is being typed for after it.
func TestCtrlVWhileRunning(t *testing.T) {
	stubClipboard(t, []byte("png bytes"), nil)
	m, _ := runningTUI(t)
	ctrlV(t, m)
	if got := m.input.Value(); got != "[image #1]" || m.images[1] == "" {
		t.Fatalf("input = %q, images = %v", got, m.images)
	}
}

// A steer note is text: one marking an image is refused and the draft kept.
func TestImageCannotSteer(t *testing.T) {
	stubClipboard(t, []byte("png bytes"), nil)
	m, _ := runningTUI(t)
	ctrlV(t, m)
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlX})
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlX})
	if len(m.steer) != 0 || m.input.Value() != "[image #1]" {
		t.Fatalf("steer = %q, input = %q — want refused, draft kept", m.steer, m.input.Value())
	}
}

// A line that goes still lands in the prompt history.
func TestSentLineIsRecorded(t *testing.T) {
	m := idleTUI(t)
	m.input.SetValue("fix the build")
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	if !slices.Contains(m.app.promptHist, "fix the build") {
		t.Fatalf("history = %q", m.app.promptHist)
	}
}

// ctrl+x ctrl+s with only commands typed leaves the task running.
func TestCtrlXCtrlSWithOnlyCommands(t *testing.T) {
	m, cancelled := runningTUI(t)
	m.queued = []string{"/manual"}
	m.input.SetValue("/status")
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlX})
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlS})
	if *cancelled || m.input.Value() != "/status" || len(m.queued) != 1 {
		t.Fatalf("cancelled = %v, input = %q, queue = %q", *cancelled, m.input.Value(), m.queued)
	}
}

// Any key between ctrl+x and its second key disarms it.
func TestCtrlXIsAnsweredByTheNextKeyOnly(t *testing.T) {
	m, cancelled := runningTUI(t)
	m.queued = []string{"queued"}
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlX})
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlU})
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlS})
	if *cancelled {
		t.Fatal("ctrl+x, ctrl+u, ctrl+s stopped the task")
	}
}

// Enter on "/steer … [image #N]" while a task runs keeps the draft.
func TestSteerWithAnImageKeepsTheDraft(t *testing.T) {
	stubClipboard(t, []byte("png bytes"), nil)
	m, _ := runningTUI(t)
	m.input.SetValue("/steer look at ")
	m.input.CursorEnd()
	ctrlV(t, m)
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	if got := m.input.Value(); got != "/steer look at [image #1]" || len(m.steer) != 0 {
		t.Fatalf("input = %q, steer = %q", got, m.steer)
	}
}

// The plain REPL keeps a held-back typo out of the prompt history too.
func TestREPLTypoIsNotRecorded(t *testing.T) {
	a := wiredApp(t)
	a.stdin = newStdinOwner(bufio.NewReader(strings.NewReader("/ia key openai sk-secret\n")))
	a.repl(context.Background())
	for _, h := range a.promptHist {
		if strings.Contains(h, "sk-secret") {
			t.Fatalf("the held line went into the history: %q", h)
		}
	}
}

// A message typed right after another while a task runs joins it in the
// queue, and shows as one entry; a /command stays on its own.
func TestQueuedMessagesJoinAsTyped(t *testing.T) {
	m, _ := runningTUI(t)
	for _, line := range []string{"ну или нет", "или да", "/compact", "и ещё"} {
		m.input.SetValue(line)
		m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	}
	if want := []string{"ну или нет\n\nили да", "/compact", "и ещё"}; !slices.Equal(m.queued, want) {
		t.Fatalf("queue = %q, want %q", m.queued, want)
	}
}

// A restored session shows each message whole: the end of a long answer and
// every line of a long message are on screen.
func TestRecapShowsWholeMessages(t *testing.T) {
	m := idleTUI(t)
	var answer []string
	for i := 1; i <= 30; i++ {
		answer = append(answer, fmt.Sprintf("line %d of the answer", i))
	}
	m.app.ag.SetHistory([]llm.Message{
		llm.User("first line of the ask\nsecond line of the ask\n" + strings.Repeat("x", 300) + " tail of the ask"),
		{Role: "assistant", Content: strings.Join(answer, "\n\n")},
	})
	joined := stripAnsi(strings.Join(m.sessionRecap(), "\n"))
	for _, want := range []string{"second line of the ask", "tail of the ask", "line 30 of the answer"} {
		if !strings.Contains(joined, want) {
			t.Errorf("recap lacks %q:\n%s", want, joined)
		}
	}
}

// Each queue entry takes one row on screen, a joined one included: the space
// kept for the queue counts entries.
func TestQueueEntryIsOneRow(t *testing.T) {
	m, _ := runningTUI(t)
	m.queued = []string{"first\n\nsecond", "line one\nline two"}
	for _, row := range m.queuedView() {
		if strings.Contains(row, "\n") {
			t.Fatalf("a queue row spans lines: %q", row)
		}
	}
	if got := stripAnsi(strings.Join(m.queuedView(), "|")); !strings.Contains(got, "first ⏎ second") {
		t.Fatalf("queue view = %q, want the join shown", got)
	}
}

// The queue's header says how to send now or steer, on one row at any width.
func TestQueueHeaderNamesTheKeys(t *testing.T) {
	m, _ := runningTUI(t)
	m.queued = []string{"test"}
	for _, w := range []int{200, 100, 60, 30} {
		m.width = w
		h := stripAnsi(m.queuedView()[0])
		if lipgloss.Width(h) > w {
			t.Errorf("width %d: header is %d wide: %q", w, lipgloss.Width(h), h)
		}
		if w >= 60 && !(strings.Contains(h, "^X^S") || strings.Contains(h, "ctrl+x ctrl+s")) {
			t.Errorf("width %d: header doesn't name the send-now keys: %q", w, h)
		}
	}
}

// Where ctrl+x does nothing — an approval, a panel, a chore — the header
// doesn't offer it.
func TestQueueHeaderOnlyOffersLiveKeys(t *testing.T) {
	for name, set := range map[string]func(*tuiModel){
		"approval": func(m *tuiModel) { m.state = stApprove },
		"config":   func(m *tuiModel) { m.state = stConfig },
		"chore":    func(m *tuiModel) { m.busyMsg = "compacting" },
	} {
		m, _ := runningTUI(t)
		m.width = 200
		set(m)
		if h := m.queueHeader(); strings.Contains(h, "ctrl+x") {
			t.Errorf("%s: header offers dead keys: %q", name, h)
		}
	}
}

// A pasted path of an image file — as terminals write a dragged screenshot —
// becomes a mark, and the image outlives the temporary file.
func TestPastedImagePathBecomesAMark(t *testing.T) {
	const png = "\x89PNG\r\n\x1a\nrest"
	// macOS puts a narrow no-break space before AM, which terminals don't escape.
	src := filepath.Join(t.TempDir(), "Screenshot 2026-12-27 at 3.22.12\u202fAM.png")
	forms := map[string]string{
		"quoted": "'" + src + "'",
		"url":    (&url.URL{Scheme: "file", Path: filepath.ToSlash(src)}).String(),
	}
	if runtime.GOOS != "windows" {
		forms["escaped"] = strings.ReplaceAll(src, " ", "\\ ") + " "
	} else {
		forms["url"] = "file:///" + strings.ReplaceAll(filepath.ToSlash(src), " ", "%20")
	}
	for name, text := range forms {
		for _, running := range []bool{false, true} {
			if err := os.WriteFile(src, []byte(png), 0o600); err != nil {
				t.Fatal(err)
			}
			m := idleTUI(t)
			if running {
				m, _ = runningTUI(t)
			}
			_, cmd := m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(text), Paste: true})
			os.Remove(src)
			// The mark is in before the command runs: an Enter now carries it.
			if m.input.Value() != "[image #1]" {
				t.Fatalf("%s: input = %q", name, m.input.Value())
			}
			if cmd != nil {
				cmd()
			}
			if data, err := os.ReadFile(m.images[1]); err != nil || string(data) != png {
				t.Fatalf("%s: kept image = %q, %v", name, data, err)
			}
		}
	}
}

// Anything but the path of a real image goes in as the text it is.
func TestOtherPastesStayText(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "notes.png")
	os.WriteFile(fake, []byte("just text"), 0o600)
	real := filepath.Join(dir, "a.png")
	os.WriteFile(real, []byte("\x89PNG\r\n\x1a\nrest"), 0o600)
	for _, text := range []string{fake, filepath.Join(dir, "gone.png"), dir, "a.png", "look at " + real, real + "\n" + real, "// comment"} {
		m := idleTUI(t)
		m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(text), Paste: true})
		if got := m.input.Value(); got != text || len(m.images) != 0 {
			t.Errorf("pasted %q, input = %q", text, got)
		}
	}
}

// The text as it is comes first, and a Windows file:// URL loses the slash
// before its drive.
func TestPathForms(t *testing.T) {
	for _, c := range []struct {
		text    string
		windows bool
		want    []string
	}{
		{`/tmp/a\b.png`, false, []string{`/tmp/a\b.png`, "/tmp/ab.png"}},
		{`C:\pics\a.png`, true, []string{`C:\pics\a.png`}},
		{"file:///C:/my%20pics/a.png", true, []string{"file:///C:/my%20pics/a.png", "C:/my pics/a.png"}},
		{"file:///tmp/a.png", false, []string{"file:///tmp/a.png", "/tmp/a.png"}},
		{`"/tmp/a b.png"`, false, []string{`"/tmp/a b.png"`, "/tmp/a b.png"}},
	} {
		if got := pathForms(c.text, c.windows); !slices.Equal(got, c.want) {
			t.Errorf("pathForms(%q, windows=%v) = %q, want %q", c.text, c.windows, got, c.want)
		}
	}
}

// Two images pasted quickly keep their order, whichever command ends first.
func TestQuickImagePathsKeepOrder(t *testing.T) {
	m := idleTUI(t)
	for _, name := range []string{"a.png", "b.png"} {
		p := filepath.Join(t.TempDir(), name)
		os.WriteFile(p, []byte("\x89PNG\r\n\x1a\n"+name), 0o600)
		m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(p), Paste: true})
	}
	if got := m.input.Value(); got != "[image #1][image #2]" {
		t.Fatalf("input = %q", got)
	}
}
