package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/ipsupport-llc/ipsupport-code/internal/textutil"
)

// queryNote is the file query action's line in the tool help.
const queryNote = `(JSON: ".a[0].b" ".x[*].id" "|keys")`

// query reads a JSON file and returns the part select picks out —
// so a value in a big config or API dump needs neither a shell pipeline
// (Get-Content | ConvertFrom-Json, jq) nor the whole file in context. Read
// only and jailed like read, so it never asks.
func (f *fileTool) query(_ context.Context, a Args) Result {
	path := a.Str("path")
	if err := f.pol.Read(path); err != nil {
		return Err(err.Error())
	}
	abs, err := f.pol.Resolve(path)
	if err != nil {
		return Err(err.Error())
	}
	info, err := os.Stat(abs)
	if err != nil {
		return Err("cannot read " + path + ": " + err.Error())
	}
	if !info.Mode().IsRegular() {
		return Err("cannot read " + path + ": not a regular file")
	}
	if info.Size() > maxEditBytes {
		return Err(fmt.Sprintf("%s is %d bytes, over the %d a query loads; use read with offset/limit, or search", path, info.Size(), maxEditBytes))
	}
	file, err := os.Open(abs)
	if err != nil {
		return Err("cannot read " + path + ": " + err.Error())
	}
	data, err := io.ReadAll(io.LimitReader(file, maxEditBytes+1))
	file.Close()
	if err != nil {
		return Err("cannot read " + path + ": " + err.Error())
	}
	doc, err := decodeData(path, data)
	if err != nil {
		return Err(err.Error())
	}
	v, err := evalQuery(doc, a.Str("select"))
	if err != nil {
		return Err(err.Error())
	}
	out, full := renderQueryValue(v, maxReadBytes)
	if full {
		out += "\n…[truncated — select a narrower part]"
	}
	return Ok(out)
}

// decodeData parses data as JSON. Not YAML: yaml.v3 compares a mapping's
// keys pair by pair, so a checkout's 1 MB file with 100,000 keys in one
// mapping took longer than 30 seconds, and 300 copies of one key made a
// 2.4 MB error message (measured in review). encoding/json reads in one pass
// and stops at 10,000 levels of nesting.
func decodeData(path string, data []byte) (any, error) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")) // a BOM, as Windows tools write
	var v any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber() // big integers keep every digit
	err := dec.Decode(&v)
	if err == nil {
		if _, extra := dec.Token(); extra == io.EOF {
			return v, nil
		}
		err = errors.New("more than one JSON value in the file")
	}
	return nil, fmt.Errorf("%s is not valid JSON: %v", path, err)
}

// qStep is one step of a select path: a key, an index, every element (*),
// or a function after a pipe (keys, length, type).
type qStep struct {
	kind  byte // 'k' key, 'i' index, '*' each, 'f' function
	key   string
	index int
}

// parseQuery parses a select path: .a.b, a.b, .["a key"], .items[0],
// .items[-1], .items[*] (or []), then optionally | keys, | length, | type.
// "" and "." are the whole document.
func parseQuery(q string) ([]qStep, error) {
	path, fns, piped := strings.Cut(q, "|")
	var steps []qStep
	s := strings.TrimSpace(path)
	for i := 0; i < len(s); {
		switch c := s[i]; {
		case c == '.' && i+1 < len(s) && s[i+1] == '.':
			return nil, fmt.Errorf("empty key in %q", q)
		case c == '.':
			i++ // a dot leads a key, or stands alone (the whole document / before [)
		case isKeyByte(c):
			j := i
			for j < len(s) && isKeyByte(s[j]) {
				j++
			}
			steps = append(steps, qStep{kind: 'k', key: s[i:j]})
			i = j
		case c == '[':
			j := i + 1
			for j < len(s) && s[j] == ' ' {
				j++
			}
			if j < len(s) && (s[j] == '"' || s[j] == '\'') { // a quoted key: may hold any character but its quote
				end := strings.IndexByte(s[j+1:], s[j])
				if end < 0 {
					return nil, fmt.Errorf("unclosed quote in %q", q)
				}
				key := s[j+1 : j+1+end]
				k := j + 1 + end + 1
				for k < len(s) && s[k] == ' ' {
					k++
				}
				if k >= len(s) || s[k] != ']' {
					return nil, fmt.Errorf("missing ] after the key %q in %q", key, q)
				}
				steps = append(steps, qStep{kind: 'k', key: key})
				i = k + 1
				continue
			}
			end := strings.IndexByte(s[i:], ']')
			if end < 0 {
				return nil, fmt.Errorf("missing ] in %q", q)
			}
			in := strings.TrimSpace(s[i+1 : i+end])
			if in == "" || in == "*" {
				steps = append(steps, qStep{kind: '*'})
			} else {
				n, err := strconv.Atoi(in)
				if err != nil {
					return nil, fmt.Errorf("[%s] in %q is not an index; a key goes in quotes: [\"%s\"]", in, q, in)
				}
				steps = append(steps, qStep{kind: 'i', index: n})
			}
			i += end + 1
		default:
			return nil, fmt.Errorf("can't read %q at %q: keys are letters, digits, _ - $ @ (use [\"…\"] for others)", q, s[i:])
		}
	}
	if piped {
		for _, fn := range strings.Split(fns, "|") {
			switch fn = strings.TrimSpace(fn); fn {
			case "keys", "length", "type":
				steps = append(steps, qStep{kind: 'f', key: fn})
			default:
				return nil, fmt.Errorf("unknown function %q after | (there are keys, length, type)", fn)
			}
		}
	}
	return steps, nil
}

func isKeyByte(c byte) bool {
	return c == '_' || c == '-' || c == '$' || c == '@' ||
		'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c >= 0x80
}

// evalQuery applies select to doc. A path through [*] gives a list, one
// entry per element; otherwise the one value it reaches.
func evalQuery(doc any, q string) (any, error) {
	steps, err := parseQuery(q)
	if err != nil {
		return nil, err
	}
	vals, many := []any{doc}, false
	at := "."
	for _, st := range steps {
		var next []any
		for _, v := range vals {
			got, err := applyStep(v, st, at)
			if err != nil {
				return nil, err
			}
			next = append(next, got...)
		}
		if st.kind == '*' {
			many = true
		}
		vals = next
		at = describeStep(at, st)
	}
	if many {
		if vals == nil {
			vals = []any{}
		}
		return vals, nil
	}
	return vals[0], nil
}

func applyStep(v any, st qStep, at string) ([]any, error) {
	switch st.kind {
	case 'k':
		m, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s is %s, not an object: no key %q", at, describeValue(v), st.key)
		}
		e, ok := m[st.key]
		if !ok {
			return nil, fmt.Errorf("%s has no key %q; its keys: %s", at, st.key, keyList(m, 40))
		}
		return []any{e}, nil
	case 'i':
		l, ok := v.([]any)
		if !ok {
			return nil, fmt.Errorf("%s is %s, not a list: no index [%d]", at, describeValue(v), st.index)
		}
		i := st.index
		if i < 0 {
			i += len(l)
		}
		if i < 0 || i >= len(l) {
			return nil, fmt.Errorf("%s has %d items: [%d] is out of range", at, len(l), st.index)
		}
		return []any{l[i]}, nil
	case '*':
		switch t := v.(type) {
		case []any:
			return t, nil
		case map[string]any:
			keys := sortedKeys(t)
			out := make([]any, len(keys))
			for i, k := range keys {
				out[i] = t[k]
			}
			return out, nil
		}
		return nil, fmt.Errorf("%s is %s: [*] needs a list or an object", at, describeValue(v))
	case 'f':
		switch st.key {
		case "keys":
			switch t := v.(type) {
			case map[string]any:
				keys := sortedKeys(t)
				out := make([]any, len(keys))
				for i, k := range keys {
					out[i] = k
				}
				return []any{out}, nil
			case []any:
				out := make([]any, len(t))
				for i := range t {
					out[i] = i
				}
				return []any{out}, nil
			}
			return nil, fmt.Errorf("%s is %s: keys needs an object or a list", at, describeValue(v))
		case "length":
			switch t := v.(type) {
			case map[string]any:
				return []any{len(t)}, nil
			case []any:
				return []any{len(t)}, nil
			case string:
				return []any{len([]rune(t))}, nil
			case nil:
				return []any{0}, nil
			}
			return nil, fmt.Errorf("%s is %s: length needs an object, list or string", at, describeValue(v))
		case "type":
			return []any{typeName(v)}, nil
		}
	}
	return nil, fmt.Errorf("bad step at %s", at)
}

func describeStep(at string, st qStep) string {
	if at == "." {
		at = ""
	}
	switch st.kind {
	case 'k':
		if st.key != "" && strings.IndexFunc(st.key, func(r rune) bool { return r > 0x7f || !isKeyByte(byte(r)) }) < 0 {
			return at + "." + st.key
		}
		return at + "[" + strconv.Quote(st.key) + "]"
	case 'i':
		return at + "[" + strconv.Itoa(st.index) + "]"
	case '*':
		return at + "[*]"
	}
	return at + " | " + st.key
}

func typeName(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	return "number"
}

func describeValue(v any) string {
	switch t := v.(type) {
	case []any:
		return fmt.Sprintf("a list of %d", len(t))
	case map[string]any:
		return "an object"
	case nil:
		return "null"
	}
	return "a " + typeName(v)
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func keyList(m map[string]any, max int) string {
	keys := sortedKeys(m)
	if len(keys) == 0 {
		return "(none)"
	}
	more := ""
	if len(keys) > max {
		more = fmt.Sprintf(", … %d more", len(keys)-max)
		keys = keys[:max]
	}
	shown := make([]string, len(keys))
	for i, k := range keys {
		shown[i], _ = textutil.Clip(k, 80) // a key can be a megabyte long
	}
	return strings.Join(shown, ", ") + more
}

// renderQueryValue prints a result in at most max bytes: a string as
// itself, anything else as indented JSON (object keys sorted), and whether it
// was cut. Written out piece by piece and stopped at max: encoding the whole
// value first, a list at the bottom of deep nesting grew by its indentation
// on every line, gigabytes from a 2 MB file (found by review).
func renderQueryValue(v any, max int) (string, bool) {
	w := &capWriter{max: max}
	if s, ok := v.(string); ok {
		w.put(s)
	} else {
		w.value(v, 0)
	}
	return w.b.String(), w.full
}

// capWriter collects output up to max bytes, then drops the rest.
type capWriter struct {
	b    strings.Builder
	max  int
	full bool
}

func (w *capWriter) put(s string) {
	if w.full {
		return
	}
	if room := w.max - w.b.Len(); len(s) > room {
		clipped, _ := textutil.Clip(s, room)
		w.b.WriteString(clipped)
		w.full = true
		return
	}
	w.b.WriteString(s)
}

func (w *capWriter) indent(depth int) {
	w.put("\n")
	for range depth {
		if w.full {
			return
		}
		w.put("  ")
	}
}

func (w *capWriter) value(v any, depth int) {
	if w.full {
		return
	}
	switch t := v.(type) {
	case map[string]any:
		if len(t) == 0 {
			w.put("{}")
			return
		}
		w.put("{")
		for i, k := range sortedKeys(t) {
			if i > 0 {
				w.put(",")
			}
			w.indent(depth + 1)
			w.put(jsonScalar(k) + ": ")
			w.value(t[k], depth+1)
			if w.full {
				return
			}
		}
		w.indent(depth)
		w.put("}")
	case []any:
		if len(t) == 0 {
			w.put("[]")
			return
		}
		w.put("[")
		for i, e := range t {
			if i > 0 {
				w.put(",")
			}
			w.indent(depth + 1)
			w.value(e, depth+1)
			if w.full {
				return
			}
		}
		w.indent(depth)
		w.put("]")
	default:
		w.put(jsonScalar(t))
	}
}

// jsonScalar is v as JSON, with <, > and & left as they are.
func jsonScalar(v any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return fmt.Sprint(v)
	}
	return strings.TrimRight(b.String(), "\n")
}
