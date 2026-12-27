package main

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"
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

// ctrl+x ctrl+s stops the task and puts what was typed — queued and in the
// input — first in line, as one message; queued commands keep their place.
func TestCtrlXCtrlSSendsNow(t *testing.T) {
	m, cancelled := runningTUI(t)
	m.queued = []string{"one", "/status", "two"}
	m.input.SetValue("three")
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlX})
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlS})
	if !*cancelled || !m.taskCancelled {
		t.Fatal("the running task wasn't cancelled")
	}
	if want := []string{"one\n\ntwo\n\nthree", "/status"}; !slices.Equal(m.queued, want) {
		t.Fatalf("queue = %q, want %q", m.queued, want)
	}
	if m.input.Value() != "" {
		t.Fatalf("input not cleared: %q", m.input.Value())
	}
}

// ctrl+x ctrl+x sends what was typed into the running task instead.
func TestCtrlXCtrlXSteers(t *testing.T) {
	m, cancelled := runningTUI(t)
	m.queued = []string{"one", "/status"}
	m.input.SetValue("two")
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlX})
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlX})
	if *cancelled {
		t.Fatal("steering cancelled the task")
	}
	if want := []string{"one\n\ntwo"}; !slices.Equal(m.steer, want) {
		t.Fatalf("steer = %q, want %q", m.steer, want)
	}
	if want := []string{"/status"}; !slices.Equal(m.queued, want) {
		t.Fatalf("queue = %q, want %q", m.queued, want)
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

// stubClipboard stands in for the system clipboard: img is what it holds
// (nil for no image), err what reading it fails with.
func stubClipboard(t *testing.T, img []byte, err error) {
	t.Helper()
	old := clipboardImage
	t.Cleanup(func() { clipboardImage = old })
	clipboardImage = func(dst string) (bool, error) {
		if err != nil || img == nil {
			return false, err
		}
		return true, os.WriteFile(dst, img, 0o600)
	}
}

// ctrl+v with an image on the clipboard saves it and puts its mark where the
// cursor is; the task carrying the mark sends the image.
func TestCtrlVPastesAnImage(t *testing.T) {
	stubClipboard(t, []byte("png bytes"), nil)
	m := idleTUI(t)
	m.input.SetValue("what is on  ?")
	m.input.SetCursor(len("what is on "))
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlV})
	if got := m.input.Value(); got != "what is on [image #1] ?" {
		t.Fatalf("input = %q", got)
	}
	path := m.images[1]
	if data, err := os.ReadFile(path); err != nil || string(data) != "png bytes" {
		t.Fatalf("saved image %q: %q, %v", path, data, err)
	}
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlV})
	if got := m.imagesIn("[image #2] and [image #1] and [image #1] and [image #9]"); !slices.Equal(got, []string{m.images[2], m.images[1]}) {
		t.Fatalf("imagesIn = %q", got)
	}
	m.runTask("look at [image #2]")
	if !slices.Equal(m.app.taskImages, []string{m.images[2]}) {
		t.Fatalf("task images = %q", m.app.taskImages)
	}
}

// Without an image, or off macOS, ctrl+v is the input's text paste as before;
// a clipboard that can't be read says so.
func TestCtrlVWithoutAnImage(t *testing.T) {
	for _, err := range []error{nil, errNoImagePaste} {
		stubClipboard(t, nil, err)
		m := idleTUI(t)
		if m.pasteImage() {
			t.Errorf("err=%v: pasteImage took the key with no image to paste", err)
		}
		if len(m.images) != 0 {
			t.Errorf("err=%v: images = %v", err, m.images)
		}
	}
	stubClipboard(t, nil, errors.New("osascript: boom"))
	m := idleTUI(t)
	if !m.pasteImage() || !strings.Contains(strings.Join(m.history, "\n"), "can't paste the image") {
		t.Errorf("a failed clipboard read wasn't reported: %q", m.history)
	}
}

// While a task runs, ctrl+v pastes an image into what is being typed for after it.
func TestCtrlVWhileRunning(t *testing.T) {
	stubClipboard(t, []byte("png bytes"), nil)
	m, _ := runningTUI(t)
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlV})
	if got := m.input.Value(); got != "[image #1]" || m.images[1] == "" {
		t.Fatalf("input = %q, images = %v", got, m.images)
	}
}
