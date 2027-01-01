package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
	"testing"
)

// Every name a command switch answers to must be a known command, or typing
// it would send it to the model as text.
func TestEveryCommandCaseIsKnown(t *testing.T) {
	fs := token.NewFileSet()
	for file, fn := range map[string]string{"tui.go": "runCommand", "main.go": "command"} {
		f, err := parser.ParseFile(fs, file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		found := 0
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Name.Name != fn {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				cc, ok := n.(*ast.CaseClause)
				if !ok {
					return true
				}
				for _, e := range cc.List {
					lit, ok := e.(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						continue
					}
					s, _ := strconv.Unquote(lit.Value)
					if !strings.HasPrefix(s, "/") {
						continue
					}
					found++
					if !knownCommand(s) {
						t.Errorf("%s: %s answers to %q, which isn't a known command", file, fn, s)
					}
				}
				return true
			})
		}
		if found < 30 {
			t.Fatalf("%s: found only %d command cases in %s — did it move?", file, found, fn)
		}
	}
}

func TestIsCommand(t *testing.T) {
	for line, want := range map[string]bool{
		"/model":                        true,
		"/model gpt-4o":                 true,
		"/?":                            true,
		"/goal fix it\nand test it":     true,
		"// a comment from a paste":     false,
		"/usr/local/bin is not in PATH": false,
		"/* block */":                   false,
		"/nosuchthing":                  false,
		"fix the build":                 false,
	} {
		if got := isCommand(line); got != want {
			t.Errorf("isCommand(%q) = %v, want %v", line, got, want)
		}
	}
}

func TestNearCommand(t *testing.T) {
	for line, want := range map[string]string{
		"/modle":              "/model",
		"/ia key openai sk-x": "/ai",
		"/stauts":             "/status",
		"/Model":              "/model",
		"/hepl":               "/help",
		"/qiut":               "/quit", // an alias
		"/model":              "",      // a command, not a typo
		"// note":             "",
		"/usr/bin/env":        "",
		"/xyzzy":              "",
		"/etc is full":        "",
	} {
		if got := nearCommand(line); got != want {
			t.Errorf("nearCommand(%q) = %q, want %q", line, got, want)
		}
	}
}

func TestTypoGuardHoldsOnce(t *testing.T) {
	var g typoGuard
	if g.check("/modle") == "" {
		t.Fatal("a mistyped command went through the first time")
	}
	if h := g.check("/modle"); h != "" {
		t.Fatalf("the same line again was held back: %q", h)
	}
	if g.check("/modle") == "" {
		t.Fatal("after going through once, the next slip should be held again")
	}
	if h := g.check("fix it"); h != "" {
		t.Fatalf("plain text held back: %q", h)
	}
}

// Reported: "/continue" wasn't a command (it is now), went to the model as
// text without a word, and looked accepted. A lone unknown /word is held
// once and says so; a path or a sentence starting with one is text, as before.
func TestTypoGuardHoldsALoneUnknownCommand(t *testing.T) {
	var g typoGuard
	if h := g.check("/proceed"); !strings.Contains(h, "/proceed isn't a command") || !strings.Contains(h, "/help") {
		t.Fatalf("/proceed: hint = %q, want it held as not a command", h)
	}
	if h := g.check("/proceed"); h != "" {
		t.Fatalf("the same line again was held back: %q", h)
	}
	for _, line := range []string{"/etc is full", "/usr/bin/env", "// note", "/model", "/continue", "/"} {
		if h := g.check(line); h != "" {
			t.Errorf("%q held back: %q", line, h)
		}
	}
}
