package main

import (
	"context"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/ipsupport-llc/ipsupport-code/internal/llm"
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
	scaleDown(ctx, dst)
	return true, nil
}

// scaleDown brings an image over maxImageSide down to it. Best effort, and
// only with macOS's sips: an image that can't be scaled goes as it is. Its
// size is checked first, since sips -Z would blow a small one up.
func scaleDown(ctx context.Context, path string) {
	if runtime.GOOS != "darwin" {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	c, _, err := image.DecodeConfig(f)
	f.Close()
	if err != nil || max(c.Width, c.Height) <= maxImageSide {
		return
	}
	_ = exec.CommandContext(ctx, "sips", "-Z", strconv.Itoa(maxImageSide), path).Run()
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
	n, path, err := m.newImageFile()
	if err != nil {
		m.push(cErr.Render("  can't paste the image: " + err.Error()))
		return func() tea.Msg { return nil }
	}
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

// newImageFile takes the next image number and names the file for it.
func (m *tuiModel) newImageFile() (n int, path string, err error) {
	dir := m.app.statePath("images")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 0, "", err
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
	return m.imageN, filepath.Join(dir, fmt.Sprintf("%d-%d.png", m.imageN, time.Now().UnixNano())), nil
}

// pasteImagePath is a paste that is the path of an image file — what a
// terminal inserts for a screenshot dragged or pasted into it. The file is
// copied, since macOS keeps a fresh screenshot in a temporary place and soon
// removes it, and imagePasted puts its mark in. nil when the paste is
// anything else, so it goes in as text.
func (m *tuiModel) pasteImagePath(k tea.KeyMsg) tea.Cmd {
	if !k.Paste {
		return nil
	}
	text := string(k.Runes)
	src := imagePath(text)
	if src == "" {
		return nil
	}
	n, dst, err := m.newImageFile()
	if err != nil {
		return nil
	}
	return func() tea.Msg {
		data, err := os.ReadFile(src)
		if err == nil {
			err = os.WriteFile(dst, data, 0o600)
		}
		if err != nil {
			os.Remove(dst)
			return imagePastedMsg{text: text} // the path as it came
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		scaleDown(ctx, dst)
		return imagePastedMsg{n: n, path: dst, ok: true}
	}
}

// imagePath is the image file text names, "" when text isn't just the
// absolute path of one: bare, quoted, with a shell's backslash escapes, or a
// file:// URL. What the file holds decides, not its name.
func imagePath(text string) string {
	p := strings.Trim(text, " \r\n\t")
	if strings.ContainsAny(p, "\r\n") {
		return ""
	}
	if u, err := url.Parse(p); err == nil && u.Scheme == "file" {
		p = u.Path
	} else if len(p) > 1 && (p[0] == '\'' || p[0] == '"') && p[len(p)-1] == p[0] {
		p = p[1 : len(p)-1]
	} else if runtime.GOOS != "windows" { // there "\\" separates directories
		p = shellEscape.ReplaceAllString(p, "$1")
	}
	if !filepath.IsAbs(p) {
		return ""
	}
	fi, err := os.Stat(p)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > llm.MaxImageBytes {
		return ""
	}
	f, err := os.Open(p)
	if err != nil {
		return ""
	}
	defer f.Close()
	head := make([]byte, 512)
	n, _ := io.ReadFull(f, head)
	switch http.DetectContentType(head[:n]) {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return p
	}
	return ""
}

var shellEscape = regexp.MustCompile(`\\(.)`)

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
