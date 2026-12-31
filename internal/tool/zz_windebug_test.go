package tool

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestZZWinDebugGitDiff(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip()
	}
	dir := initRepo(t)
	os.Mkdir(filepath.Join(dir, "sub"), 0o755)
	f := filepath.Join(dir, "sub", "x")
	os.WriteFile(f, []byte("v1\n"), 0o644)
	g := func(cwd string, args ...string) string {
		c := exec.Command("git", append([]string{"-c", "core.fsmonitor="}, args...)...)
		c.Dir = cwd
		out, err := c.CombinedOutput()
		e := "nil"
		if err != nil {
			e = err.Error()
		}
		return "[" + filepath.Base(cwd) + "] " + strings.Join(args, " ") + " => " + strings.ReplaceAll(string(out), "\x00", "<NUL>") + " err=" + e
	}
	sub := filepath.Join(dir, "sub")
	var log []string
	log = append(log, g(dir, "add", "sub/x"), g(dir, "commit", "-q", "-m", "a"))
	os.WriteFile(f, []byte("v2\n"), 0o644)
	log = append(log,
		g(dir, "status", "--porcelain"),
		g(dir, "diff", "--stat"),
		g(dir, "diff", "--no-textconv", "--no-ext-diff", "--name-only", "-z"),
		g(sub, "diff", "--no-textconv", "--no-ext-diff", "--name-only", "-z"),
		g(sub, "-c", "core.fscache=false", "diff", "--name-only", "-z"),
		g(dir, "ls-files", "-s", "--debug"),
	)
	tl := gitToolFor(t, dir, yes())
	r := tl.Call(context.Background(), "diff", nil)
	log = append(log, "TOOL(root): "+r.Content)
	log = append(log, g(dir, "diff", "--no-textconv", "--no-ext-diff", "--", ":(literal)"+filepath.Join(dir, "sub", "x")))
	log = append(log, g(dir, "diff", "--no-textconv", "--no-ext-diff", "--", ":(literal)"+filepath.ToSlash(filepath.Join(dir, "sub", "x"))))
	log = append(log, g(dir, "diff", "--no-textconv", "--no-ext-diff", "--", filepath.Join(dir, "sub", "x")))
	log = append(log, g(dir, "diff", "--no-textconv", "--no-ext-diff", "--", ":(literal)sub/x"))
	t.Errorf("DEBUG\n%s", strings.Join(log, "\n"))
}
