package tool

import (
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
	os.MkdirAll(filepath.Join(dir, "sub"), 0o755)
	f := filepath.Join(dir, "sub", "x")
	os.WriteFile(f, []byte("v1\n"), 0o644)
	g := func(args ...string) string {
		c := exec.Command("git", append([]string{"-c", "core.fsmonitor="}, args...)...)
		c.Dir = filepath.Join(dir, "sub")
		out, err := c.CombinedOutput()
		return strings.Join(args, " ") + " => " + strings.ReplaceAll(string(out), "\x00", "<NUL>") + " err=" + func() string {
			if err != nil {
				return err.Error()
			}
			return "nil"
		}()
	}
	var log []string
	log = append(log, g("add", "sub/x"), g("commit", "-q", "-m", "a"))
	os.WriteFile(f, []byte("v2\n"), 0o644)
	log = append(log, g("diff", "--no-textconv", "--no-ext-diff", "--name-only", "-z"))
	root := g("rev-parse", "--show-toplevel")
	log = append(log, root)
	abs := filepath.Join(strings.TrimSpace(strings.SplitN(strings.SplitN(root, "=> ", 2)[1], " err=", 2)[0]), "sub/x")
	log = append(log, "abs="+abs, "dir="+dir)
	log = append(log, g("diff", "--no-textconv", "--no-ext-diff", "--", ":(literal)"+abs))
	log = append(log, g("diff", "--no-textconv", "--no-ext-diff", "--", abs))
	log = append(log, g("diff", "--no-textconv", "--no-ext-diff", "--", ":(literal)"+filepath.ToSlash(abs)))
	log = append(log, g("diff", "--no-textconv", "--no-ext-diff", "--", ":(literal)"+filepath.Join(dir, "sub", "x")))
	log = append(log, g("config", "--show-origin", "-l"))
	t.Errorf("DEBUG\n%s", strings.Join(log, "\n"))
}
