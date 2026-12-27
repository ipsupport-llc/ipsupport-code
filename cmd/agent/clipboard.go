package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// errNoImagePaste says pasting an image isn't done on this system.
var errNoImagePaste = errors.New("pasting an image works on macOS only")

// clipboardPNGScript writes the clipboard's image to the path it is given as
// PNG and prints "ok", or prints "none" when the clipboard holds no image.
const clipboardPNGScript = `on run argv
	try
		set img to the clipboard as «class PNGf»
	on error
		return "none"
	end try
	set f to open for access (POSIX file (item 1 of argv)) with write permission
	set eof f to 0
	write img to f
	close access f
	return "ok"
end run`

// maxImageSide is the longest side a pasted image is scaled down to: a
// Retina screenshot is several times that, and models scale it down anyway.
const maxImageSide = 2000

// clipboardImage writes the image on the clipboard to dst as PNG; ok is false
// when the clipboard holds none. A variable so tests can stand in for it.
var clipboardImage = func(dst string) (ok bool, err error) {
	if runtime.GOOS != "darwin" {
		return false, errNoImagePaste
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "osascript", "-", dst)
	cmd.Stdin = strings.NewReader(clipboardPNGScript)
	out, err := cmd.Output()
	if err != nil {
		return false, fmt.Errorf("reading the clipboard: %w", err)
	}
	if strings.TrimSpace(string(out)) != "ok" {
		return false, nil
	}
	// Best effort: sips ships with macOS; an image it can't scale goes as is.
	_ = exec.CommandContext(ctx, "sips", "-Z", strconv.Itoa(maxImageSide), dst).Run()
	return true, nil
}

// imageKeep is how long pasted images stay in the state directory.
const imageKeep = 7 * 24 * time.Hour

// pasteImage is ctrl+v with an image on the clipboard: it is saved in the
// state directory and "[image #N]" goes into the input where the cursor is;
// the task that carries that text sends the image with it. False when there
// is no image to paste, so the key pastes text as before.
func (m *tuiModel) pasteImage() bool {
	dir := m.app.statePath("images")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		m.push(cErr.Render("  can't paste the image: " + err.Error()))
		return true
	}
	pruneImages(dir, time.Now().Add(-imageKeep))
	path := filepath.Join(dir, fmt.Sprintf("%d.png", time.Now().UnixNano()))
	ok, err := clipboardImage(path)
	if errors.Is(err, errNoImagePaste) {
		return false
	}
	if err != nil {
		os.Remove(path)
		m.push(cErr.Render("  can't paste the image: " + err.Error()))
		return true
	}
	if !ok {
		os.Remove(path)
		return false
	}
	if m.images == nil {
		m.images = map[int]string{}
	}
	m.imageN++
	m.images[m.imageN] = path
	m.input.InsertString(fmt.Sprintf("[image #%d]", m.imageN))
	return true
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
