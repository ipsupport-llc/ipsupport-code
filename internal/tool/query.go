package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/ipsupport-llc/ipsupport-code/internal/textutil"
)

// queryNote is the file query action's line in the tool help.
const queryNote = `(JSON/YAML: ".a[0].b" ".x[*].id" "|keys")`

// query reads a JSON or YAML file and returns the part select picks out —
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
	out := renderQueryValue(v)
	if len(out) > maxReadBytes {
		clipped, _ := textutil.Clip(out, maxReadBytes)
		out = clipped + fmt.Sprintf("\n…[truncated; %d bytes total — select a narrower part]", len(out))
	}
	return Ok(out)
}

// decodeData parses data as JSON or YAML: by the extension, and otherwise
// JSON first, then YAML (which JSON is a subset of). A YAML file with
// several documents is a list of them.
func decodeData(path string, data []byte) (any, error) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")) // a BOM, as Windows tools write
	ext := strings.ToLower(filepath.Ext(path))
	if ext != ".yaml" && ext != ".yml" {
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
		if ext == ".json" {
			return nil, fmt.Errorf("%s is not valid JSON: %v", path, err)
		}
	}
	var docs []any
	dec := yaml.NewDecoder(bytes.NewReader(data))
	for {
		var v any
		err := dec.Decode(&v)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%s is not valid JSON or YAML: %v", path, err)
		}
		docs = append(docs, normalizeYAML(v))
	}
	switch len(docs) {
	case 0:
		return nil, nil
	case 1:
		return docs[0], nil
	}
	return docs, nil
}

// normalizeYAML turns what yaml.v3 decodes into what JSON decodes: maps with
// string keys (a key like 1 or true becomes "1", "true") and timestamps as
// text, so one query language works on both.
func normalizeYAML(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, e := range t {
			t[k] = normalizeYAML(e)
		}
		return t
	case map[any]any:
		m := make(map[string]any, len(t))
		for k, e := range t {
			m[fmt.Sprint(k)] = normalizeYAML(e)
		}
		return m
	case []any:
		for i, e := range t {
			t[i] = normalizeYAML(e)
		}
		return t
	case time.Time:
		return t.Format(time.RFC3339Nano)
	}
	return v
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
	return strings.Join(keys, ", ") + more
}

// renderQueryValue prints a result: a string as itself, anything else as
// indented JSON (object keys sorted).
func renderQueryValue(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return fmt.Sprint(v)
	}
	return strings.TrimRight(b.String(), "\n")
}
