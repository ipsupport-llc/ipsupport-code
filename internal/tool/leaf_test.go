package tool

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func leafNamesOf(tools []map[string]any) []string {
	var out []string
	for _, ts := range tools {
		out = append(out, ts["function"].(map[string]any)["name"].(string))
	}
	return out
}

// The Leaf catalog is the five flat tools with plain parameters, and only
// those whose backing tool is there: no run tool, no Bash.
func TestLeafCatalog(t *testing.T) {
	dir := t.TempDir()
	reg := NewRegistry(fileToolFor(t, dir, "allow", yes()), runToolFor(t, dir, "allow", yes(), nil), NewCalc())
	if got := leafNamesOf(reg.OpenAITools()); reflect.DeepEqual(got, []string{"Read", "Write", "Edit", "Glob", "Bash"}) {
		t.Fatalf("the Leaf catalog is offered with the switch off: %v", got)
	}
	reg.SetLeaf(true)
	tools := reg.OpenAITools()
	if got := leafNamesOf(tools); !reflect.DeepEqual(got, []string{"Read", "Write", "Edit", "Glob", "Bash"}) {
		t.Fatalf("catalog = %v, want Read Write Edit Glob Bash", got)
	}
	edit := tools[2]["function"].(map[string]any)["parameters"].(map[string]any)
	if req := edit["required"].([]string); !reflect.DeepEqual(req, []string{"file_path", "old_string", "new_string"}) {
		t.Errorf("Edit required = %v", req)
	}
	if _, ok := edit["properties"].(map[string]any)["action"]; ok {
		t.Error("a Leaf tool takes an action param")
	}

	noRun := NewRegistry(fileToolFor(t, dir, "allow", yes()))
	noRun.SetLeaf(true)
	if got := leafNamesOf(noRun.OpenAITools()); !reflect.DeepEqual(got, []string{"Read", "Write", "Edit", "Glob"}) {
		t.Errorf("without a run tool the catalog = %v, want no Bash", got)
	}
	if noRun.IsLeafName("Bash") {
		t.Error("Bash counts as offered without a run tool")
	}
	if !strings.Contains(noRun.UnknownLeaf("file"), "Read, Write, Edit, Glob") || strings.Contains(noRun.UnknownLeaf("file"), "Bash") {
		t.Errorf("unknown-tool error = %q", noRun.UnknownLeaf("file"))
	}
}

// Each Leaf call becomes the file or run action behind it, and it runs.
func TestLeafCallMapsOntoTheTools(t *testing.T) {
	dir := t.TempDir()
	reg := NewRegistry(fileToolFor(t, dir, "allow", yes()), runToolFor(t, dir, "allow", yes(), nil))
	reg.SetLeaf(true)
	run := func(name string, args map[string]any) Result {
		t.Helper()
		tl, action, params, refuse, ok := reg.LeafCall(name, args)
		if !ok || refuse != "" {
			t.Fatalf("%s: ok=%v refuse=%q", name, ok, refuse)
		}
		return reg.Dispatch(context.Background(), tl, action, params)
	}
	if r := run("Write", map[string]any{"file_path": "a/b.txt", "content": "one\ntwo\nthree\n"}); r.IsError {
		t.Fatalf("Write: %s", r.Content)
	}
	if r := run("Edit", map[string]any{"file_path": "a/b.txt", "old_string": "two", "new_string": "TWO"}); r.IsError {
		t.Fatalf("Edit: %s", r.Content)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "a", "b.txt")); string(b) != "one\nTWO\nthree\n" {
		t.Errorf("file = %q", b)
	}
	if r := run("Read", map[string]any{"file_path": "a/b.txt", "offset": 2, "limit": 1}); r.IsError || !strings.Contains(r.Content, "TWO") || strings.Contains(r.Content, "three") {
		t.Errorf("Read window = %q", r.Content)
	}
	if r := run("Glob", map[string]any{"pattern": "**/*.txt"}); !strings.Contains(r.Content, "b.txt") {
		t.Errorf("Glob = %q", r.Content)
	}
	if r := run("Bash", map[string]any{"command": "echo hi", "description": "say hi", "timeout": 30}); r.IsError || !strings.Contains(r.Content, "hi") {
		t.Errorf("Bash = %q", r.Content)
	}

	tl, action, params, _, _ := reg.LeafCall("Edit", map[string]any{"file_path": "x", "old_string": "a", "new_string": "b", "replace_all": true})
	if tl != "file" || action != "edit" || !reflect.DeepEqual(params, map[string]any{"path": "x", "find": "a", "replace": "b", "replace_all": true}) {
		t.Errorf("Edit → %s.%s %v", tl, action, params)
	}
	if _, _, params, _, _ := reg.LeafCall("Bash", map[string]any{"command": "ls", "description": "list"}); !reflect.DeepEqual(params, map[string]any{"command": "ls"}) {
		t.Errorf("Bash params = %v, want the description dropped", params)
	}
}

// A required parameter missing is said in the Leaf tool's own terms, and
// nothing runs.
func TestLeafCallMissingParameter(t *testing.T) {
	reg := NewRegistry(fileToolFor(t, t.TempDir(), "allow", yes()))
	reg.SetLeaf(true)
	_, _, _, refuse, ok := reg.LeafCall("Write", map[string]any{"content": "x"})
	if !ok || refuse != "Write: missing required parameter(s): file_path" {
		t.Errorf("refuse = %q, ok = %v", refuse, ok)
	}
	if _, _, _, _, ok := reg.LeafCall("file", map[string]any{}); ok {
		t.Error("a fat tool name counts as a Leaf call")
	}
}
