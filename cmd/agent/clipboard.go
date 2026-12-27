package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// imagePasteSupported: reading an image off the clipboard is done on macOS.
var imagePasteSupported = runtime.GOOS == "darwin"

// clipboardImageScript writes the clipboard's image to the path it is given
// and prints what it wrote: "png", or "tiff" for an app that offers only
// TIFF; "none" when the clipboard holds no image.
const clipboardImageScript = `on run argv
	try
		set img to the clipboard as «class PNGf»
		set kind to "png"
	on error
		try
			set img to the clipboard as «class TIFF»
			set kind to "tiff"
		on error
			return "none"
		end try
	end try
	set f to open for access (POSIX file (item 1 of argv)) with write permission
	set eof f to 0
	write img to f
	close access f
	return kind
end run`

// maxImageSide is the longest side a pasted image is scaled down to: a
// Retina screenshot is several times that, and models scale it down anyway.
const maxImageSide = 2000

// clipboardImage writes the image on the clipboard to dst as PNG; ok is false
// when the clipboard holds none. A variable so tests can stand in for it.
var clipboardImage = func(dst string) (ok bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "osascript", "-", dst)
	cmd.Stdin = strings.NewReader(clipboardImageScript)
	out, err := cmd.Output()
	if err != nil {
		return false, fmt.Errorf("reading the clipboard: %w", err)
	}
	switch strings.TrimSpace(string(out)) {
	case "png":
	case "tiff":
		if err := exec.CommandContext(ctx, "sips", "-s", "format", "png", dst, "--out", dst).Run(); err != nil {
			return false, fmt.Errorf("converting the clipboard's TIFF to PNG: %w", err)
		}
	default:
		return false, nil
	}
	// Best effort: an image sips can't scale goes as it is.
	_ = exec.CommandContext(ctx, "sips", "-Z", strconv.Itoa(maxImageSide), dst).Run()
	return true, nil
}

// imageKeep is how long pasted images stay in the state directory.
const imageKeep = 7 * 24 * time.Hour

// imagePastedMsg is a clipboard read finished: n is the image's number; text
// is the clipboard's text when it held no image.
type imagePastedMsg struct {
	n    int
	path string
	ok   bool
	text string
	err  error
}

// clipboardText is the clipboard's text (macOS). A variable for tests.
var clipboardText = func() (string, error) {
	out, err := exec.Command("pbpaste").Output()
	if err != nil {
		return "", fmt.Errorf("reading the clipboard: %w", err)
	}
	return string(out), nil
}

// pasteImage is ctrl+v on macOS: the clipboard is read off the UI goroutine
// and imagePasted puts "[image #N]" where the cursor is, or pastes text when
// the clipboard holds no image. nil elsewhere, so the key pastes text as
// before.
func (m *tuiModel) pasteImage() tea.Cmd {
	if !imagePasteSupported {
		return nil
	}
	dir := m.app.statePath("images")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		m.push(cErr.Render("  can't paste the image: " + err.Error()))
		return func() tea.Msg { return nil }
	}
	pruneImages(dir, time.Now().Add(-imageKeep))
	if m.imageN == 0 {
		// Numbers go on from the images still kept, so a prompt recalled from
		// an earlier run can't name this run's image by the same number.
		m.imageN = lastImageNumber(dir)
	}
	m.imageN++
	// The time in the name keeps another window on the same workspace, which
	// numbers its own pastes, from writing over this file.
	n, path := m.imageN, filepath.Join(dir, fmt.Sprintf("%d-%d.png", m.imageN, time.Now().UnixNano()))
	return func() tea.Msg {
		ok, err := clipboardImage(path)
		if !ok {
			os.Remove(path)
		}
		msg := imagePastedMsg{n: n, path: path, ok: ok, err: err}
		if !ok && err == nil {
			msg.text, msg.err = clipboardText()
		}
		return msg
	}
}

// imagePasted lands a clipboard read: the mark goes in, or the reason it
// can't, or — no image there — the clipboard's text as a plain ctrl+v.
func (m *tuiModel) imagePasted(msg imagePastedMsg) (tea.Model, tea.Cmd) {
	switch {
	case msg.err != nil:
		m.push(cErr.Render("  can't paste the image: " + msg.err.Error()))
		return m, nil
	case !msg.ok:
		m.input.InsertString(msg.text)
		return m, nil
	}
	if m.images == nil {
		m.images = map[int]string{}
	}
	m.images[msg.n] = msg.path
	m.input.InsertString(fmt.Sprintf("[image #%d]", msg.n))
	return m, nil
}

// lastImageNumber is the highest N of the N-….png files in dir.
func lastImageNumber(dir string) int {
	entries, _ := os.ReadDir(dir)
	last := 0
	for _, e := range entries {
		num, _, _ := strings.Cut(strings.TrimSuffix(e.Name(), ".png"), "-")
		if n, err := strconv.Atoi(num); err == nil && n > last {
			last = n
		}
	}
	return last
}

// pruneImages removes pasted images older than before.
func pruneImages(dir string, before time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if fi, err := e.Info(); err == nil && fi.Mode().IsRegular() && fi.ModTime().Before(before) {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

var imageRef = regexp.MustCompile(`\[image #(\d+)\]`)

// imagesIn is the pasted images text refers to, in order, each once.
func (m *tuiModel) imagesIn(text string) []string {
	var out []string
	seen := map[int]bool{}
	for _, g := range imageRef.FindAllStringSubmatch(text, -1) {
		n, _ := strconv.Atoi(g[1])
		if p, ok := m.images[n]; ok && !seen[n] {
			seen[n] = true
			out = append(out, p)
		}
	}
	return out
}
