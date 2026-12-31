package tool

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const queryJSON = `{
  "name": "app",
  "scripts": {"build": "go build ./...", "test": "go test ./..."},
  "my-key": {"a.b": 1},
  "items": [{"id": 1, "on": true}, {"id": 2, "on": false}, {"id": 3}],
  "big": 12345678901234567890
}`

const queryYAML = `name: svc
ports:
  - 80
  - 443
defaults: &d
  retries: 3
prod:
  <<: *d
  region: eu-west-1
1: one
when: 2024-05-01T10:00:00Z
`

// query answers what a shell pipeline would (Get-Content | ConvertFrom-Json,
// jq, yq), without running one and without asking: it only reads, inside the
// workspace, like read. Reported: every JSON lookup was a run prompt.
func TestFileQueryPicksValuesOutOfJSONAndYAML(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "package.json"), []byte("\xef\xbb\xbf"+queryJSON), 0o644)
	os.WriteFile(filepath.Join(dir, "svc.yaml"), []byte(queryYAML), 0o644)
	os.WriteFile(filepath.Join(dir, "many.yml"), []byte("a: 1\n---\na: 2\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "data.txt"), []byte(`{"k": "json in a .txt"}`), 0o644)
	asked := 0
	tl := fileToolFor(t, dir, "ask", approverFunc(func(_, _ string) bool { asked++; return false }))
	q := func(path, sel string) (string, bool) {
		t.Helper()
		r := tl.Call(context.Background(), "query", map[string]any{"path": path, "select": sel})
		return r.Content, r.IsError
	}
	for _, c := range []struct{ path, sel, want string }{
		{"package.json", ".name", "app"}, // a string comes back as itself
		{"package.json", "name", "app"},  // the leading dot is optional
		{"package.json", ".scripts.test", "go test ./..."},
		{"package.json", `.["my-key"]["a.b"]`, "1"},
		{"package.json", ".items[1].id", "2"},
		{"package.json", ".items[-1].id", "3"},
		{"package.json", ".items[*].id", "[\n  1,\n  2,\n  3\n]"},
		{"package.json", ".items[] | length", "[\n  2,\n  2,\n  1\n]"}, // after [*], a function applies to each
		{"package.json", ".scripts | keys", "[\n  \"build\",\n  \"test\"\n]"},
		{"package.json", ".items | length", "3"},
		{"package.json", ".items[0] | type", "object"},
		{"package.json", ".big", "12345678901234567890"}, // every digit kept
		{"svc.yaml", ".ports[1]", "443"},
		{"svc.yaml", ".prod.retries", "3"}, // merge key followed
		{"svc.yaml", `.["1"]`, "one"},      // a non-string key as text
		{"svc.yaml", ".when", "2024-05-01T10:00:00Z"},
		{"many.yml", ".[1].a", "2"}, // several documents are a list
		{"data.txt", ".k", "json in a .txt"},
	} {
		got, isErr := q(c.path, c.sel)
		if isErr || got != c.want {
			t.Errorf("%s %s = %q (err %v), want %q", c.path, c.sel, got, isErr, c.want)
		}
	}
	if whole, isErr := q("package.json", "."); isErr || !strings.Contains(whole, `"scripts": {`) {
		t.Errorf("select . should be the whole document, got %q", whole)
	}
	if asked != 0 {
		t.Errorf("query asked %d time(s); it only reads", asked)
	}
}

// A wrong path says what is there, so the model's next try can be right.
func TestFileQueryErrorsSayWhatIsThere(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "p.json"), []byte(queryJSON), 0o644)
	os.WriteFile(filepath.Join(dir, "bad.json"), []byte(`{"a": `), 0o644)
	os.WriteFile(filepath.Join(dir, ".env"), []byte(`{"TOKEN": "s3cr3t-value"}`), 0o644)
	tl := fileToolFor(t, dir, "allow", yes())
	for _, c := range []struct{ path, sel, want string }{
		{"p.json", ".scrpts", "its keys: big, items, my-key, name, scripts"},
		{"p.json", ".items.id", "is a list of 3, not an object"},
		{"p.json", ".items[7]", "has 3 items"},
		{"p.json", ".items[x]", `a key goes in quotes: ["x"]`},
		{"p.json", ".name | sum", "unknown function"},
		{"p.json", ".a..b", "empty key"},
		{"bad.json", ".", "not valid JSON"},
		{".env", ".", ""}, // secret files stay unreadable, as for read
		{"../outside.json", ".", ""},
	} {
		r := tl.Call(context.Background(), "query", map[string]any{"path": c.path, "select": c.sel})
		if !r.IsError || !strings.Contains(r.Content, c.want) {
			t.Errorf("%s %s: err=%v %q, want an error containing %q", c.path, c.sel, r.IsError, r.Content, c.want)
		}
		if strings.Contains(r.Content, "s3cr3t-value") {
			t.Errorf("%s leaked a secret: %q", c.path, r.Content)
		}
	}
}

// A model that leaves out "action" but sends "select" means query.
func TestFileQueryIsInferredFromSelect(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "p.json"), []byte(queryJSON), 0o644)
	d := fileToolFor(t, dir, "allow", yes()).(*Domain)
	if got := d.InferAction(map[string]any{"path": "p.json", "select": ".name"}); got != "query" {
		t.Errorf("inferred %q, want query", got)
	}
}
