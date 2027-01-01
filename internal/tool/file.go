package tool

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	udiff "github.com/aymanbagabas/go-udiff"
	"github.com/bmatcuk/doublestar/v4"

	"github.com/ipsupport-llc/ipsupport-code/internal/policy"
	"github.com/ipsupport-llc/ipsupport-code/internal/textutil"
)

const maxReadBytes = 200_000

// maxEditBytes bounds what write and edit load into memory to diff or edit a
// file. Both read the existing file whole; on a multi-gigabyte data file that
// was enough to exhaust memory (found by review). Above it, write replaces the
// file without a diff, and edit refuses.
const maxEditBytes = 8 << 20

// fileMu serializes the actual read-modify-write filesystem work in write/
// append/edit/mkdir — NOT the approval prompt before it (that can wait
// arbitrarily long on the user, and would otherwise block an unrelated
// parallel sub-agent's approval prompt from even showing). Parallel
// sub-agents share a workspace by default (a fan-out of `agent` calls with no
// explicit dir all get the SAME registry), so two of them editing the same
// file is a real, unlocked read-then-write race: each reads the original,
// computes its own edit, and the later write silently discards the earlier
// one — both report success. One process-wide lock is enough; file I/O isn't
// the bottleneck next to the LLM calls around it, so per-path locking would
// be unneeded complexity.
var fileMu sync.Mutex

// Snapshotter is called with the absolute path of a file about to be modified,
// BEFORE the change, so a checkpoint can capture its prior content (for /rewind).
type Snapshotter func(absPath string)

type fileTool struct {
	pol  *policy.Engine
	ap   Approver
	snap Snapshotter
}

// NewFile returns the file tool, gated by the policy engine and (for "ask"
// decisions) the approver. snap (may be nil) is notified before each file change.
func NewFile(p *policy.Engine, ap Approver, snap Snapshotter) Tool {
	f := &fileTool{pol: p, ap: ap, snap: snap}
	return NewDomain(DomainSpec{
		Name:    "file",
		Summary: "Read/write/append/edit/list/find/search files in the workspace (relative paths, jailed).",
		NotHere: "NOT here — shell → run; web/fetch → web; math → calc.",
		Actions: []Action{
			{Name: "read", Params: []Param{Req("path", "str"), Opt("offset", "int", "0"), Opt("limit", "int", "0")}, Note: "(offset/limit: line window, big files)", Run: f.read},
			{Name: "write", Mutates: true, Params: []Param{Req("path", "str"), Opt("content", "str", "")}, Note: "(overwrites; omit content = empty file)", Run: f.write},
			{Name: "append", Mutates: true, Params: []Param{Req("path", "str"), Req("content", "str")}, Run: f.appendFile},
			{Name: "edit", Mutates: true, Params: []Param{Req("path", "str"), Opt("find", "str", ""), Opt("replace", "str", ""), Opt("replace_all", "bool", ""), Opt("edits", "str", "")}, Note: "(find must match exactly once, or set replace_all; or edits=JSON [{find,replace},…])", Run: f.edit},
			{Name: "list", Params: []Param{Opt("path", "str", ".")}, Run: f.list},
			{Name: "find", Params: []Param{Req("pattern", "str"), Opt("path", "str", ".")}, Note: "(glob names, e.g. **/*.go)", Run: f.find},
			{Name: "search", Params: []Param{Req("query", "str"), Opt("path", "str", ".")}, Note: "(regex; file:line: match)", Run: f.search},
			{Name: "query", Params: []Param{Req("path", "str"), Opt("select", "str", ".")}, Note: queryNote, Run: f.query},
			{Name: "mkdir", Mutates: true, Params: []Param{Req("path", "str")}, Run: f.mkdir},
		},
		// When a model omits "action", recover a READ-ONLY intent from the params
		// (never a mutation — if content/edits/find are present it's ambiguous with
		// a write, so make the model say so). This unblocks read-heavy work (e.g.
		// "review the repo") on models that skip the action field.
		Infer: func(p map[string]any) string {
			switch {
			case !isEmpty(p["content"]) || !isEmpty(p["edits"]) || !isEmpty(p["find"]):
				return "" // looks like a write/edit — don't guess a mutation
			case !isEmpty(p["select"]):
				return "query"
			case !isEmpty(p["query"]):
				return "search"
			case !isEmpty(p["pattern"]):
				return "find"
			case p["select"] != nil: // select "" is the whole document, a query too
				return "query"
			case !isEmpty(p["path"]):
				return "read"
			}
			return ""
		},
	})
}

func (f *fileTool) read(_ context.Context, a Args) Result {
	path := a.Str("path")
	if err := f.pol.Read(path); err != nil {
		return Err(err.Error())
	}
	abs, err := f.pol.Resolve(path)
	if err != nil {
		return Err(err.Error())
	}
	// Reject non-regular files (FIFOs etc.) here, before either path below opens
	// them — os.Open itself blocks forever on a FIFO with no writer, same class
	// of bug as search's (see !info.Mode().IsRegular() there). This is the one
	// entry point shared by the plain and windowed read paths, so one check
	// covers both.
	if info, err := os.Stat(abs); err != nil {
		return Err("cannot read " + path + ": " + err.Error())
	} else if !info.Mode().IsRegular() {
		return Err("cannot read " + path + ": not a regular file")
	}
	// Same "one entry point, one check" reasoning as the regular-file guard
	// above: reject binary content (a compiled executable, an image, an
	// archive) before either read path below loads and returns raw bytes that
	// were never going to be useful as text — wasted tokens on the model's
	// side, and raw control/escape bytes that can visibly corrupt a terminal
	// rendering the tool-call output on ours.
	if binary, err := looksBinaryFile(abs); err != nil {
		return Err("cannot read " + path + ": " + err.Error())
	} else if binary {
		return Err(path + " looks like a binary file, not text — reading its raw bytes wouldn't be useful. Use run (e.g. `file " + path + "`, `strings`, or a hex dump) if you need to inspect it.")
	}
	// Optional line window: stream a slice of a big file instead of loading the
	// whole thing into memory, to keep the context lean (offset is 1-based;
	// limit 0 = to the end).
	if offset, limit := a.Int("offset", 0), a.Int("limit", 0); offset > 0 || limit > 0 {
		return f.readWindow(abs, path, offset, limit)
	}
	return f.readPlain(abs, path)
}

// isBinarySniffLen is how much of a file looksBinaryFile inspects — enough to
// reliably tell binary from text without reading a potentially huge file
// twice in full.
const isBinarySniffLen = 8000

// looksBinaryFile reports whether the file at abs looks like binary content —
// a NUL byte anywhere in its first isBinarySniffLen bytes, the same heuristic
// git/grep use: NUL essentially never appears in real text but is common in
// binary formats (executables, images, archives).
func looksBinaryFile(abs string) (bool, error) {
	file, err := os.Open(abs)
	if err != nil {
		return false, err
	}
	defer file.Close()
	buf := make([]byte, isBinarySniffLen)
	n, err := io.ReadFull(file, buf)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return false, err
	}
	return bytes.IndexByte(buf[:n], 0) >= 0, nil
}

// readPlain returns the whole file, capped at maxReadBytes — via a bounded
// read instead of os.ReadFile, so a multi-gigabyte file in the workspace is
// never loaded fully into memory just to be immediately clipped back down. It
// reads at most maxReadBytes+1 bytes: enough to tell whether the file is
// larger than the cap (for the "truncated" footer) without ever holding more
// of it than that.
func (f *fileTool) readPlain(abs, path string) Result {
	file, err := os.Open(abs)
	if err != nil {
		return Err("cannot read " + path + ": " + err.Error())
	}
	defer file.Close()

	buf := make([]byte, maxReadBytes+1)
	n, err := io.ReadFull(file, buf)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return Err("cannot read " + path + ": " + err.Error())
	}
	buf = buf[:n]
	if n <= maxReadBytes {
		return Ok(string(buf))
	}

	total := int64(n)
	if info, statErr := file.Stat(); statErr == nil {
		total = info.Size()
	}
	out, _ := textutil.Clip(string(buf), maxReadBytes)
	return Ok(out + fmt.Sprintf("\n…[truncated; %d bytes total]", total))
}

// readLine reads one '\n'-delimited record from br, like
// bufio.Reader.ReadString('\n'), but retains at most max bytes of it — so a
// single pathologically long "line" (many MB, no '\n') is read through
// bufio's small fixed-size internal buffer in bounded fragments and
// truncated rather than forcing one unbounded allocation. Bytes beyond max
// are still consumed (to find the delimiter/EOF) but never copied. err is
// io.EOF exactly when the stream ended, matching ReadString; the returned
// line never includes the trailing '\n'.
func readLine(br *bufio.Reader, max int) (line string, err error) {
	var buf []byte
	for {
		frag, ferr := br.ReadSlice('\n')
		if room := max - len(buf); room > 0 {
			if len(frag) > room {
				buf = append(buf, frag[:room]...)
			} else {
				buf = append(buf, frag...)
			}
		}
		switch ferr {
		case bufio.ErrBufferFull:
			continue
		case nil:
			return strings.TrimSuffix(string(buf), "\n"), nil
		case io.EOF:
			return string(buf), io.EOF
		default:
			return "", ferr
		}
	}
}

// readWindow returns lines [offset, offset+limit) of the file at abs, streamed
// line by line so a huge file never has to sit fully in memory just to serve a
// small window near the end of it — only the requested lines (plus a running
// line count) are held. Splitting semantics match strings.Split(content, "\n")
// exactly, including its trailing empty element for content ending in "\n".
//
// The window's own accumulated content is capped at maxReadBytes+1 bytes as
// it's built (windowCap below) — exactly enough for the textutil.Clip call at
// the end (which only ever needs to see s[0..maxReadBytes] to make its
// rune-safe cut) to reproduce byte-identical output to fully joining every
// requested line first. Without this cap, `offset` with no `limit` on a huge
// file held the whole rest of the file in `window` before being clipped back
// down to size. Lines outside the window (or the part of an in-window line
// past the cap) are read via readLine with room=0, so they're never copied
// into a string at all — a plain ReadString there would allocate and
// immediately discard a full line, unbounded for one pathologically long line
// and wasted work for a large offset/limit.
func (f *fileTool) readWindow(abs, path string, offset, limit int) Result {
	file, err := os.Open(abs)
	if err != nil {
		return Err("cannot read " + path + ": " + err.Error())
	}
	defer file.Close()

	start := offset - 1
	if start < 0 {
		start = 0
	}
	end := -1 // unknown until total is known; -1 means "to the end"
	if limit > 0 {
		end = start + limit
	}
	const windowCap = maxReadBytes + 1

	br := bufio.NewReader(file)
	var window []string
	windowBytes := 0
	total := 0
	for {
		room := 0
		if total >= start && (end < 0 || total < end) {
			room = windowCap - windowBytes
			if len(window) > 0 {
				room-- // the "\n" this line will be joined with
			}
			if room < 0 {
				room = 0
			}
		}
		line, rerr := readLine(br, room)
		if rerr != nil && rerr != io.EOF {
			return Err("cannot read " + path + ": " + rerr.Error())
		}
		if room > 0 {
			sep := 0
			if len(window) > 0 {
				sep = 1
			}
			window = append(window, line)
			windowBytes += sep + len(line)
		}
		total++
		if rerr == io.EOF {
			break
		}
	}

	if start > total {
		start = total
	}
	winEnd := end
	if winEnd < 0 || winEnd > total {
		winEnd = total
	}
	hdr := fmt.Sprintf("(lines %d–%d of %d)\n", start+1, winEnd, total)
	out, truncated := textutil.Clip(strings.Join(window, "\n"), maxReadBytes)
	if truncated {
		out += "\n…[truncated]"
	}
	return Ok(hdr + out)
}

// search greps the workspace for a regex (literal if it doesn't compile), under
// the jail, skipping VCS/dep/build dirs and binary or oversized files. Read-only.
func (f *fileTool) search(ctx context.Context, a Args) Result {
	query := a.Str("query")
	root := a.Str("path")
	if root == "" {
		root = "."
	}
	if err := f.pol.Read(root); err != nil {
		return Err(err.Error())
	}
	abs, err := f.pol.Resolve(root)
	if err != nil {
		return Err(err.Error())
	}
	re, err := regexp.Compile(query)
	if err != nil {
		re = regexp.MustCompile(regexp.QuoteMeta(query)) // not valid regex → literal
	}

	const maxMatches = 200
	skipDir := map[string]bool{".git": true, "node_modules": true, "vendor": true, "dist": true, ".agent": true}
	var b strings.Builder
	n := 0
	_ = filepath.WalkDir(abs, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil { // cancelled (esc, a killed job): a walk over a big tree must not run on for minutes
			return ctx.Err()
		}
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != abs && prunedDir(d.Name(), skipDir) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 { // don't follow symlinks — they can point out of the jail
			return nil
		}
		if f.pol.IsSecret(p) { // don't surface .env / *secret* contents
			return nil
		}
		if info, e := d.Info(); e != nil || info.Size() > 1<<20 || !info.Mode().IsRegular() { // skip files > 1 MiB and non-regular files (FIFOs etc. can block forever on read)
			return nil
		}
		data, e := os.ReadFile(p)
		if e != nil {
			return nil
		}
		if bytes.IndexByte(data[:min(len(data), 512)], 0) >= 0 { // binary
			return nil
		}
		rel, _ := filepath.Rel(abs, p)
		rel = filepath.ToSlash(rel) // as find shows paths: / on every system
		for i, line := range strings.Split(string(data), "\n") {
			if !re.MatchString(line) {
				continue
			}
			clipped, _ := textutil.Clip(strings.TrimSpace(line), 200)
			fmt.Fprintf(&b, "%s:%d: %s\n", rel, i+1, clipped)
			if n++; n >= maxMatches {
				fmt.Fprintf(&b, "… stopped at %d matches\n", maxMatches)
				return filepath.SkipAll
			}
		}
		return nil
	})
	if n == 0 {
		return Ok("(no matches for " + query + ")" + hiddenDirsNote)
	}
	return Ok(strings.TrimRight(b.String(), "\n"))
}

func (f *fileTool) write(ctx context.Context, a Args) Result {
	return f.writeFile(ctx, "write", a, false)
}
func (f *fileTool) appendFile(ctx context.Context, a Args) Result {
	return f.writeFile(ctx, "append", a, true)
}

func (f *fileTool) writeFile(ctx context.Context, action string, a Args, appendMode bool) Result {
	path := a.Str("path")
	content := a.Str("content")

	d, err := f.pol.Write(path)
	if err != nil {
		return Err(err.Error()) // jail escape
	}
	switch d {
	case policy.Deny:
		return Err(action + " " + path + " denied by workspace policy")
	case policy.Ask:
		if ok, gone := Ask(ctx, f.ap, action, path); !ok {
			if gone != "" {
				return Err(gone)
			}
			return Err(action + " " + path + " denied by user")
		}
	}

	fileMu.Lock()
	defer fileMu.Unlock()

	abs, err := f.pol.Resolve(path)
	if err != nil {
		return Err(err.Error())
	}
	// Re-check the deny-write floor against the freshly re-resolved path: the
	// approval above may have waited a while, during which the target could
	// have been swapped to a symlink now pointing at a denied file (e.g.
	// .env). Resolve just re-ran the jail check, not this one.
	if f.pol.DeniedWrite(abs) {
		return Err(action + " " + path + " denied by workspace policy")
	}
	if err := notAFile(abs); err != nil && !(appendMode && isFIFO(abs)) {
		return Err(action + " " + path + ": " + err.Error())
	}
	f.snapshot(abs) // checkpoint the prior content before we change it
	var old string
	if !appendMode {
		if fi, e := os.Stat(abs); e == nil && fi.Size() <= maxEditBytes {
			if data, e := os.ReadFile(abs); e == nil {
				old = string(data)
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return Fail("file", action, "cannot create parent directory for "+path, err)
	}
	if appendMode {
		fh, err := openAppend(abs)
		if err != nil {
			return Fail("file", action, "cannot open "+path, err)
		}
		_, werr := fh.WriteString(content)
		if cerr := fh.Close(); werr == nil {
			werr = cerr // a failed flush on close is a failed write too
		}
		if werr != nil {
			return Fail("file", action, "write to "+path+" failed", werr)
		}
	} else {
		// A file that opened with a UTF-8 byte order mark keeps it: the model
		// never sees the BOM as a character, so a whole-file write dropped it
		// silently, and some tools (Windows ones above all) read the file
		// differently without it.
		const bom = "\ufeff"
		if content != "" && !strings.HasPrefix(content, bom) && startsWith(abs, bom) {
			content = bom + content
		}
		if err := replaceFile(abs, []byte(content)); err != nil {
			return Fail("file", action, "write to "+path+" failed", err)
		}
	}

	verb := "wrote"
	if appendMode {
		verb = "appended to"
	}
	res := Ok(fmt.Sprintf("%s %s (%d bytes)", verb, path, len(content)))
	if !appendMode && old != content { // show the change — for a new file, all additions
		res.Diff = udiff.Unified(path, path, old, content)
	}
	return res
}

// startsWith reports whether the file at abs begins with prefix, reading only
// that much — the whole file may be too big to have been read.
func startsWith(abs, prefix string) bool {
	fh, err := os.Open(abs)
	if err != nil {
		return false
	}
	defer fh.Close()
	buf := make([]byte, len(prefix))
	n, _ := io.ReadFull(fh, buf)
	return string(buf[:n]) == prefix
}

// toCRLF turns every lone \n into \r\n, leaving existing \r\n alone.
func toCRLF(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\n", "\r\n")
}

// contentDotDirs are dot-directories that hold the project's own files — CI
// workflows, editor and container setup — and are searched like any other.
var contentDotDirs = map[string]bool{".github": true, ".gitlab": true, ".circleci": true, ".devcontainer": true}

// prunedDir reports whether a walk skips the directory: the named ones, and any
// other dot-directory — caches, virtualenvs, build state — unless it holds the
// project's own files.
func prunedDir(name string, skip map[string]bool) bool {
	return skip[name] || strings.HasPrefix(name, ".") && !contentDotDirs[name]
}

// hiddenDirsNote follows a search that found nothing: hidden directories were
// not looked in, and the model can name one to look there.
const hiddenDirsNote = "\n(directories starting with a dot were skipped, except " +
	".github, .gitlab, .circleci and .devcontainer — give one as path to search it)"

// isFIFO reports whether abs is a named pipe. Appending to one that something
// reads is a real use; openAppend makes the one nobody reads fail instead of
// block.
func isFIFO(abs string) bool {
	fi, err := os.Stat(abs)
	return err == nil && fi.Mode()&os.ModeNamedPipe != 0
}

// notAFile refuses an existing path that is not a regular file: opening a FIFO
// for writing blocks until something reads it, with fileMu held — one such call
// wedged the file tool for the rest of the session. A missing path is fine.
func notAFile(abs string) error {
	fi, err := os.Stat(abs)
	if err != nil || fi.Mode().IsRegular() {
		return nil
	}
	if fi.IsDir() {
		return errors.New("is a directory")
	}
	return errors.New("is not a regular file (a pipe, socket or device)")
}

// replaceFile writes data over abs all at once: into a temporary file beside it,
// flushed to disk, then renamed over the original, keeping its permissions. A
// failure part-way — a full disk, a kill — leaves the original as it was; the
// old way truncated it first and could leave half a file, and /rewind keeps no
// copy of a file over 1 MiB.
//
// A file with other hard links is written in place: a new file renamed over
// one name would leave the others holding the old content.
func replaceFile(abs string, data []byte) (err error) {
	perm := os.FileMode(0o644)
	fi, statErr := os.Stat(abs)
	if statErr != nil {
		// A new file has no old content to lose: create it directly, so the
		// user's umask applies as it does to anything else written.
		return writeInPlace(abs, data, perm)
	}
	perm = fi.Mode().Perm()
	// What a new file renamed over this one can't carry over: other hard links
	// to it, ACLs and extended attributes, and an owner other than us. Writing
	// in place keeps them all; such files give up only the all-or-nothing write.
	if linkCount(abs, fi) > 1 || hasXattrs(abs) || !ownedByUs(fi) {
		return writeInPlace(abs, data, perm)
	}
	tmp, err := os.CreateTemp(filepath.Dir(abs), "."+filepath.Base(abs)+".ipco-*")
	if err != nil {
		// No room for a file beside it (a directory we may not create in, though
		// the file itself is writable): write in place, as before.
		return writeInPlace(abs, data, perm)
	}
	defer func() {
		if err != nil {
			os.Remove(tmp.Name())
		}
	}()
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err = os.Chmod(tmp.Name(), perm); err != nil {
		return err
	}
	keepOwner(tmp.Name(), fi) // the file is ours; its group may not be
	if err = os.Rename(tmp.Name(), abs); err != nil {
		// Renaming over can fail where writing doesn't — on Windows, a file
		// another program holds open. Write in place rather than not at all.
		os.Remove(tmp.Name())
		return writeInPlace(abs, data, perm)
	}
	return nil
}

// writeInPlace truncates and rewrites abs, reporting a failed flush on close.
func writeInPlace(abs string, data []byte, perm os.FileMode) error {
	fh, err := os.OpenFile(abs, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	_, err = fh.Write(data)
	if cerr := fh.Close(); err == nil {
		err = cerr
	}
	return err
}

type editPair struct {
	Find    string `json:"find"`
	Replace string `json:"replace"`
}

// editPairs pulls the edit list from an edit call, accepting every shape a weak
// model reaches for: a native JSON array (the model did the right thing), a
// stringified JSON array, a single {find,replace} object, or top-level
// find/replace. Returns a clear error only when nothing usable was given.
func editPairs(a Args) ([]editPair, error) {
	const usage = "edit needs {find, replace} (or edits=[{find,replace},…]), plus {path}"
	switch v := a.m["edits"].(type) {
	case nil: // no edits key → single top-level find/replace
		if strings.TrimSpace(a.Str("find")) == "" && strings.TrimSpace(a.Str("replace")) == "" {
			return nil, errors.New(usage)
		}
		return []editPair{{Find: a.Str("find"), Replace: a.Str("replace")}}, nil
	case string: // stringified JSON array (or empty → fall back to find/replace)
		if strings.TrimSpace(v) == "" {
			return editPairs(Args{m: withoutKey(a.m, "edits")})
		}
		var pairs []editPair
		if err := json.Unmarshal([]byte(v), &pairs); err != nil {
			return nil, errors.New("edit: 'edits' must be a JSON array of {find,replace}: " + err.Error())
		}
		if len(pairs) == 0 {
			return nil, errors.New(usage)
		}
		return pairs, nil
	default: // a native array, or a single object — round-trip through JSON
		blob, err := json.Marshal(v)
		if err != nil {
			return nil, errors.New(usage)
		}
		var pairs []editPair
		if json.Unmarshal(blob, &pairs) == nil && len(pairs) > 0 {
			return pairs, nil
		}
		var one editPair
		if json.Unmarshal(blob, &one) == nil && (one.Find != "" || one.Replace != "") {
			return []editPair{one}, nil
		}
		return nil, errors.New("edit: 'edits' must be a JSON array of {find,replace} — " + usage)
	}
}

// withoutKey returns a shallow copy of m with key removed (so an empty "edits"
// string falls back to the top-level find/replace path).
func withoutKey(m map[string]any, key string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		if k != key {
			out[k] = v
		}
	}
	return out
}

func (f *fileTool) edit(ctx context.Context, a Args) Result {
	path := a.Str("path")

	pairs, err := editPairs(a)
	if err != nil {
		return Err(err.Error())
	}
	// Validate the edits up front — before policy prompt, snapshot, and read — so a
	// weak model gets one clean, early error instead of a late one after the churn.
	for i, p := range pairs {
		if p.Find == "" {
			return Err(fmt.Sprintf("edit: empty 'find' in edit #%d — give the exact text to replace (with {path})", i+1))
		}
	}

	d, err := f.pol.Write(path)
	if err != nil {
		return Err(err.Error())
	}
	switch d {
	case policy.Deny:
		return Err("edit " + path + " denied by workspace policy")
	case policy.Ask:
		if ok, gone := Ask(ctx, f.ap, "edit", path); !ok {
			if gone != "" {
				return Err(gone)
			}
			return Err("edit " + path + " denied by user")
		}
	}

	fileMu.Lock()
	defer fileMu.Unlock()

	abs, err := f.pol.Resolve(path)
	if err != nil {
		return Err(err.Error())
	}
	// Re-check the deny-write floor against the freshly re-resolved path — see
	// the identical comment in writeFile.
	if f.pol.DeniedWrite(abs) {
		return Err("edit " + path + " denied by workspace policy")
	}
	if err := notAFile(abs); err != nil {
		return Err("edit " + path + ": " + err.Error())
	}
	f.snapshot(abs) // checkpoint the prior content before we change it
	if fi, e := os.Stat(abs); e == nil && fi.Size() > maxEditBytes {
		return Err(fmt.Sprintf("%s is %d MB — too large to edit by text replacement; rewrite it with write, or use a tool made for large files", path, fi.Size()>>20))
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return Err("cannot read " + path + ": " + err.Error())
	}
	old := string(data)

	n := 1
	all := a.Bool("replace_all")
	if all {
		n = -1 // strings.Replace: n<0 replaces every occurrence
	}
	// A file with Windows line endings: the model writes "\n" in find and
	// replace, so a multi-line find never matched and a multi-line replace left
	// mixed endings. Both are put in the file's own endings.
	crlf := strings.Count(old, "\r\n") > strings.Count(old, "\n")/2
	updated := old
	for i, p := range pairs {
		find, repl := p.Find, p.Replace
		// The text exactly as given first: in a file with mixed endings it can
		// name a place the CRLF form of it would miss — or find elsewhere.
		if crlf && !strings.Contains(updated, find) {
			find = toCRLF(find)
		}
		if crlf {
			repl = toCRLF(repl)
		}
		clip, _ := textutil.Clip(p.Find, 60)
		switch c := strings.Count(updated, find); {
		case c == 0:
			return Err(fmt.Sprintf("edit: 'find' text not present in %s (edit #%d): %s", path, i+1, clip))
		case c > 1 && !all:
			// The first of several was edited silently, and it is often not the
			// one meant — the classic `return nil`.
			return Err(fmt.Sprintf("edit: 'find' text occurs %d times in %s (edit #%d): %s — include enough surrounding lines to make it unique, or set replace_all to change every one", c, path, i+1, clip))
		}
		updated = strings.Replace(updated, find, repl, n)
	}
	if updated == old {
		return Err("edit: no change made to " + path)
	}
	if err := replaceFile(abs, []byte(updated)); err != nil {
		return Fail("file", "edit", "write to "+path+" failed", err)
	}
	diff := udiff.Unified(path, path, old, updated)
	add, del := diffStat(diff)
	return Result{Content: fmt.Sprintf("edited %s (+%d -%d)", path, add, del), Diff: diff}
}

// find globs filenames under the jail (paths only), skipping VCS/dep/build dirs
// and symlinks — locate a file without listing whole trees or reading contents.
func (f *fileTool) find(ctx context.Context, a Args) Result {
	pattern := a.Str("pattern")
	root := a.Str("path")
	if root == "" {
		root = "."
	}
	if err := f.pol.Read(root); err != nil {
		return Err(err.Error())
	}
	abs, err := f.pol.Resolve(root)
	if err != nil {
		return Err(err.Error())
	}
	const maxFind = 300
	skipDir := map[string]bool{".git": true, "node_modules": true, "vendor": true, "dist": true, ".agent": true}
	var out []string
	stopped := false
	_ = filepath.WalkDir(abs, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil { // cancelled (esc, a killed job): a walk over a big tree must not run on for minutes
			return ctx.Err()
		}
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != abs && prunedDir(d.Name(), skipDir) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		rel, _ := filepath.Rel(abs, p)
		rel = filepath.ToSlash(rel) // patterns use /, and so do the paths shown; Windows' Rel gives \
		ok, _ := doublestar.Match(pattern, rel)
		if !ok { // also match the bare name, so "*.go" works without a **/ prefix
			ok, _ = doublestar.Match(pattern, d.Name())
		}
		if ok {
			out = append(out, rel)
			if len(out) >= maxFind {
				stopped = true
				return filepath.SkipAll
			}
		}
		return nil
	})
	if len(out) == 0 {
		return Ok("(no files match " + pattern + ")" + hiddenDirsNote)
	}
	sort.Strings(out)
	if stopped {
		out = append(out, fmt.Sprintf("… stopped at %d", maxFind))
	}
	return Ok(strings.Join(out, "\n"))
}

func (f *fileTool) snapshot(abs string) {
	if f.snap != nil {
		f.snap(abs)
	}
}

// diffStat counts added and removed lines in a unified diff.
func diffStat(diff string) (added, removed int) {
	for _, ln := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(ln, "+++"), strings.HasPrefix(ln, "---"):
		case strings.HasPrefix(ln, "+"):
			added++
		case strings.HasPrefix(ln, "-"):
			removed++
		}
	}
	return added, removed
}

func (f *fileTool) mkdir(ctx context.Context, a Args) Result {
	path := a.Str("path")
	d, err := f.pol.Write(path)
	if err != nil {
		return Err(err.Error())
	}
	switch d {
	case policy.Deny:
		return Err("mkdir " + path + " denied by workspace policy")
	case policy.Ask:
		if ok, gone := Ask(ctx, f.ap, "mkdir", path); !ok {
			if gone != "" {
				return Err(gone)
			}
			return Err("mkdir " + path + " denied by user")
		}
	}

	fileMu.Lock()
	defer fileMu.Unlock()

	abs, err := f.pol.Resolve(path)
	if err != nil {
		return Err(err.Error())
	}
	// Re-check the deny-write floor against the freshly re-resolved path — see
	// the identical comment in writeFile.
	if f.pol.DeniedWrite(abs) {
		return Err("mkdir " + path + " denied by workspace policy")
	}
	// os.MkdirAll is a silent no-op when the directory already exists — check
	// first so the model is TOLD it already existed instead of always seeing
	// "created", which reads as a fresh start and hides the one fact (this
	// isn't new) that would let it skip a step it doesn't need to repeat.
	existed := false
	if info, statErr := os.Stat(abs); statErr == nil && info.IsDir() {
		existed = true
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return Fail("file", "mkdir", "mkdir "+path+" failed", err)
	}
	if existed {
		return Ok(path + " already exists — nothing to do")
	}
	return Ok("created directory " + path)
}

func (f *fileTool) list(_ context.Context, a Args) Result {
	path := a.Str("path")
	if path == "" {
		path = "."
	}
	if err := f.pol.Read(path); err != nil {
		return Err(err.Error())
	}
	abs, err := f.pol.Resolve(path)
	if err != nil {
		return Err(err.Error())
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return Err("cannot list " + path + ": " + err.Error())
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() {
			n += "/"
		}
		names = append(names, n)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return Ok("(empty)")
	}
	return Ok(strings.Join(names, "\n"))
}
