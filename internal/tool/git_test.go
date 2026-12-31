package tool

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ipsupport-llc/ipsupport-code/internal/config"
	"github.com/ipsupport-llc/ipsupport-code/internal/policy"
)

func gitToolFor(t *testing.T, dir string, ap Approver) Tool {
	t.Helper()
	c := config.Default()
	c.Workspace = dir
	c.File = config.FilePolicy{Default: "allow", Jail: "."}
	e, err := policy.New(c)
	if err != nil {
		t.Fatal(err)
	}
	return NewGit(e, ap, 0, false)
}

func initRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	for _, args := range [][]string{
		{"init"}, {"config", "user.email", "t@example.com"}, {"config", "user.name", "tester"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return dir
}

func TestGitStatusAddCommitLog(t *testing.T) {
	dir := initRepo(t)
	tl := gitToolFor(t, dir, yes())
	ctx := context.Background()

	if r := tl.Call(ctx, "status", nil); r.IsError {
		t.Fatalf("status: %s", r.Content)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	if r := tl.Call(ctx, "add", map[string]any{"paths": "a.txt"}); r.IsError {
		t.Fatalf("add: %s", r.Content)
	}
	if r := tl.Call(ctx, "commit", map[string]any{"message": "first commit"}); r.IsError {
		t.Fatalf("commit: %s", r.Content)
	}
	r := tl.Call(ctx, "log", map[string]any{"n": 5})
	if r.IsError || !strings.Contains(r.Content, "first commit") {
		t.Errorf("log = %+v, want the commit", r)
	}
}

func TestGitInit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir() // a bare, non-repo workspace
	tl := gitToolFor(t, dir, yes())
	if r := tl.Call(context.Background(), "init", nil); r.IsError {
		t.Fatalf("init: %s", r.Content)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		t.Errorf("expected a .git directory after init: %v", err)
	}
}

// A leading-dash ref must be rejected on show/branch/checkout so it can't be read
// as a git flag (e.g. show "-O…" or checkout "-f").
func TestGitRejectsLeadingDashRef(t *testing.T) {
	dir := initRepo(t)
	tl := gitToolFor(t, dir, yes())
	ctx := context.Background()
	for _, tc := range []struct{ action, key, val string }{
		{"show", "ref", "-O/etc/passwd"},
		{"checkout", "ref", "-f"},
		{"branch", "name", "-D"},
	} {
		r := tl.Call(ctx, tc.action, map[string]any{tc.key: tc.val})
		if !r.IsError || !strings.Contains(r.Content, "leading dash") {
			t.Errorf("%s(%s=%q) = %+v, want a leading-dash rejection", tc.action, tc.key, tc.val, r)
		}
	}
}

// "checkout -- ref" made ref a PATHSPEC, not a revision — a real branch name
// always failed with "pathspec did not match any files", so checkout could
// never switch branches at all.
func TestGitCheckoutSwitchesBranch(t *testing.T) {
	dir := initRepo(t)
	if out, err := exec.Command("git", "-C", dir, "commit", "--allow-empty", "-m", "root").CombinedOutput(); err != nil {
		t.Fatalf("commit: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "-C", dir, "branch", "feature").CombinedOutput(); err != nil {
		t.Fatalf("branch: %v\n%s", err, out)
	}
	tl := gitToolFor(t, dir, yes())
	if r := tl.Call(context.Background(), "checkout", map[string]any{"ref": "feature"}); r.IsError {
		t.Fatalf("checkout feature: %s", r.Content)
	}
	out, err := exec.Command("git", "-C", dir, "branch", "--show-current").CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(out)); got != "feature" {
		t.Errorf("current branch = %q, want feature", got)
	}
}

// git show/diff read a path's content directly (at a given revision, or a
// working-tree diff) — the same jail/secret-file checks file.read enforces
// on that path must apply here too, or they're a wide-open bypass.
func TestGitShowDiffRespectFilePolicy(t *testing.T) {
	dir := initRepo(t)
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("API_KEY=hunter2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", dir, "add", ".env").CombinedOutput(); err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "-C", dir, "commit", "-m", "add env").CombinedOutput(); err != nil {
		t.Fatalf("commit: %v\n%s", err, out)
	}
	tl := gitToolFor(t, dir, yes())
	ctx := context.Background()

	if r := tl.Call(ctx, "show", map[string]any{"ref": "HEAD:.env"}); !r.IsError || strings.Contains(r.Content, "hunter2") {
		t.Errorf("show HEAD:.env = %+v, want blocked as a secret, not the raw content", r)
	}
	// A blob reference for an ordinary tracked file must still work.
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", dir, "add", "main.go").CombinedOutput(); err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "-C", dir, "commit", "-m", "add main.go").CombinedOutput(); err != nil {
		t.Fatalf("commit: %v\n%s", err, out)
	}
	if r := tl.Call(ctx, "show", map[string]any{"ref": "HEAD:main.go"}); r.IsError || !strings.Contains(r.Content, "package main") {
		t.Errorf("show HEAD:main.go = %+v, want the file content", r)
	}

	if r := tl.Call(ctx, "diff", map[string]any{"path": ".env"}); !r.IsError {
		t.Errorf("diff --path .env = %+v, want blocked as a secret", r)
	}
}

// diff with no path (the whole repo) or path "." both used to bypass the
// secret-file check entirely: checkPathPolicy only ran when "path" was a
// literal file name, so an omitted path skipped it outright and "." resolved
// to the repo root DIRECTORY, which IsSecret never matches — either way the
// raw content of an uncommitted-modified .env came back in the diff. Each
// changed file must now be checked individually and secret ones excluded,
// while an ordinary changed file still comes through.
func TestGitDiffExcludesSecretFilesFromWholeRepoDiff(t *testing.T) {
	dir := initRepo(t)
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("API_KEY=old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", dir, "add", ".env", "main.go").CombinedOutput(); err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "-C", dir, "commit", "-m", "initial").CombinedOutput(); err != nil {
		t.Fatalf("commit: %v\n%s", err, out)
	}
	// Modify both, uncommitted, so a plain "git diff" covers each.
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("API_KEY=hunter2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	tl := gitToolFor(t, dir, yes())
	ctx := context.Background()

	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"no path", map[string]any{}},
		{`path "."`, map[string]any{"path": "."}},
	} {
		r := tl.Call(ctx, "diff", tc.args)
		if r.IsError {
			t.Fatalf("diff (%s) = %+v, want ok", tc.name, r)
		}
		if strings.Contains(r.Content, "hunter2") {
			t.Errorf("diff (%s) = %+v, want the .env secret excluded, not leaked", tc.name, r)
		}
		if !strings.Contains(r.Content, "func main") {
			t.Errorf("diff (%s) = %+v, want main.go's ordinary diff still included", tc.name, r)
		}
	}
}

// A tracked file literally named "*" is a valid pathspec GLOB when passed
// bare, and independently glob-matches every other file in the same
// directory — including ".env", which checkPathPolicy already excluded from
// "allowed" as a secret. Without marking "allowed" paths literal, git's own
// pathspec expansion re-includes .env's real content in the diff anyway,
// contradicting the tool's own "excluded" accounting.
func TestGitDiffWildcardNamedFileDoesNotGlobMatchSecret(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no file named *")
	}
	dir := initRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "*"), []byte("star old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("API_KEY=hunter2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", dir, "add", "*", ".env").CombinedOutput(); err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "-C", dir, "commit", "-m", "initial").CombinedOutput(); err != nil {
		t.Fatalf("commit: %v\n%s", err, out)
	}
	// Modify both, uncommitted, so a plain "git diff" covers each.
	if err := os.WriteFile(filepath.Join(dir, "*"), []byte("star new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("API_KEY=hunter2_v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	tl := gitToolFor(t, dir, yes())
	r := tl.Call(context.Background(), "diff", nil)
	if r.IsError {
		t.Fatalf("diff: %s", r.Content)
	}
	if strings.Contains(r.Content, "hunter2") {
		t.Errorf("diff = %+v, want .env's secret content excluded, not leaked via the \"*\"-named file's glob pathspec", r)
	}
	if !strings.Contains(r.Content, "star new") {
		t.Errorf("diff = %+v, want the \"*\"-named file's own change included", r)
	}
}

// git's own ":[<n>:]<path>" index-stage syntax (e.g. ":0:.env") names the SAME
// path as "HEAD:.env" but bypassed the naive first-colon split (which read
// ":0:.env" as path "0:.env", never matching the secret-file glob) and read
// the blob straight out of the index regardless of file.read's restriction on
// the identical path.
func TestGitShowRejectsIndexStageSecretBypass(t *testing.T) {
	dir := initRepo(t)
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("API_KEY=hunter2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", dir, "add", ".env").CombinedOutput(); err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "-C", dir, "commit", "-m", "add env").CombinedOutput(); err != nil {
		t.Fatalf("commit: %v\n%s", err, out)
	}
	tl := gitToolFor(t, dir, yes())
	ctx := context.Background()

	if r := tl.Call(ctx, "show", map[string]any{"ref": ":0:.env"}); !r.IsError || strings.Contains(r.Content, "hunter2") {
		t.Errorf("show :0:.env = %+v, want blocked as a secret, not the raw content", r)
	}
}

// show's "<rev>:<path>" blob syntax always resolves <path> against the
// REPOSITORY ROOT, never the configured jail dir or cwd. When the jail is a
// subdirectory of a larger repo, checkPathPolicy(path) used to validate
// <jail>/<path> (which doesn't exist) while git actually read
// <repo-root>/<path> — a completely different, out-of-jail file — with the
// jail check passing on the wrong path. A file outside the jail but inside
// the repo must now be rejected, while a file genuinely inside the jail must
// still work.
func TestGitShowRejectsRevPathOutsideJailWhenJailIsSubdir(t *testing.T) {
	dir := initRepo(t) // dir is the repo root
	subdir := filepath.Join(dir, "sub")
	if err := os.MkdirAll(subdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "outside.txt"), []byte("TOP-SECRET-ROOT-CONTENT"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subdir, "infile.txt"), []byte("inside the jail"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", dir, "add", "outside.txt", "sub/infile.txt").CombinedOutput(); err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "-C", dir, "commit", "-m", "add files").CombinedOutput(); err != nil {
		t.Fatalf("commit: %v\n%s", err, out)
	}

	c := config.Default()
	c.Workspace = dir
	c.File = config.FilePolicy{Default: "allow", Jail: "sub"} // jail = a SUBDIRECTORY of the repo
	e, err := policy.New(c)
	if err != nil {
		t.Fatal(err)
	}
	tl := NewGit(e, yes(), 0, false)
	ctx := context.Background()

	// The exploit: HEAD:outside.txt reads a file OUTSIDE the jail (at the
	// repo root) — must now be rejected, not leak its content.
	if r := tl.Call(ctx, "show", map[string]any{"ref": "HEAD:outside.txt"}); !r.IsError || strings.Contains(r.Content, "TOP-SECRET-ROOT-CONTENT") {
		t.Errorf("show HEAD:outside.txt = %+v, want rejected as outside the jail, not the leaked content", r)
	}

	// Normal usage of a file genuinely inside the jail must still work.
	if r := tl.Call(ctx, "show", map[string]any{"ref": "HEAD:sub/infile.txt"}); r.IsError || !strings.Contains(r.Content, "inside the jail") {
		t.Errorf("show HEAD:sub/infile.txt = %+v, want the file content", r)
	}
}

// diff's enumeration step (git diff --name-only) always reports paths
// relative to the REPO ROOT, never to the current effective directory. A
// "/cd sub" moves cmd.Dir to the subdirectory for both the enumeration call
// and the real diff that reuses its output as pathspecs — so a name like
// "sub/x" got re-applied against a cwd that was ALREADY "sub", i.e. looked
// for the nonexistent "sub/sub/x", and the real diff for a genuinely
// modified file silently came back empty.
func TestGitDiffFromSubdirResolvesRepoRootRelativePaths(t *testing.T) {
	dir := initRepo(t)
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	subFile := filepath.Join(dir, "sub", "x")
	if err := os.WriteFile(subFile, []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", dir, "add", "sub/x").CombinedOutput(); err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "-C", dir, "commit", "-m", "add sub/x").CombinedOutput(); err != nil {
		t.Fatalf("commit: %v\n%s", err, out)
	}
	if err := os.WriteFile(subFile, []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Simulate "/cd sub": the tool's effective directory becomes the
	// subdirectory while the workspace/jail stay at the repo root.
	c := config.Default()
	c.Workspace = dir
	c.File = config.FilePolicy{Default: "allow", Jail: "."}
	e, err := policy.New(c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.SetWorkdir("sub"); err != nil {
		t.Fatal(err)
	}
	tl := NewGit(e, yes(), 0, false)

	r := tl.Call(context.Background(), "diff", nil)
	if r.IsError {
		t.Fatalf("diff: %s", r.Content)
	}
	if !strings.Contains(r.Content, "v2") {
		t.Errorf("diff from cwd=sub = %+v, want sub/x's change included, not silently dropped", r)
	}
}

// Git warns on stderr, and the tool read the file list from both streams: with
// core.autocrlf on (Git for Windows' default) every LF file gets "LF will be
// replaced by CRLF", which became part of the first name, and diff came back
// empty. The staged-secret check on commit reads the same kind of list; git
// prints no such warning for it here, so that part only checks it still holds.
func TestGitWarningsStayOutOfFileLists(t *testing.T) {
	dir := initRepo(t)
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("config", "core.autocrlf", "true")
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("v1\n"), 0o644)
	git("add", "a.txt")
	git("commit", "-qm", "a")
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("v2\n"), 0o644)
	if out, _ := exec.Command("git", "-C", dir, "diff", "--name-only").CombinedOutput(); !strings.Contains(string(out), "CRLF") {
		t.Skipf("this git prints no autocrlf warning: %q", out)
	}
	tl := gitToolFor(t, dir, yes())
	if r := tl.Call(context.Background(), "diff", nil); r.IsError || !strings.Contains(r.Content, "+v2") {
		t.Errorf("diff = %+v, want the change", r)
	}

	os.WriteFile(filepath.Join(dir, ".env"), []byte("API_KEY=hunter2\n"), 0o644)
	git("add", "-f", ".env")
	if r := tl.Call(context.Background(), "commit", map[string]any{"message": "x"}); !r.IsError || !strings.Contains(r.Content, ".env") {
		t.Errorf("commit with a staged .env = %+v, want it refused", r)
	}
}

// git C-quotes non-ASCII filenames in --name-only's default output (e.g.
// "é.txt" becomes a literal quoted "\303\251.txt"); passed straight back as a
// pathspec, git does not unquote it and the real diff comes back empty.
func TestGitDiffHandlesNonASCIIFilename(t *testing.T) {
	dir := initRepo(t)
	name := "é.txt"
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", dir, "add", name).CombinedOutput(); err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "-C", dir, "commit", "-m", "add non-ascii file").CombinedOutput(); err != nil {
		t.Fatalf("commit: %v\n%s", err, out)
	}
	if err := os.WriteFile(path, []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	tl := gitToolFor(t, dir, yes())
	r := tl.Call(context.Background(), "diff", nil)
	if r.IsError {
		t.Fatalf("diff: %s", r.Content)
	}
	if !strings.Contains(r.Content, "v2") {
		t.Errorf("diff = %+v, want the non-ASCII filename's change included, not silently dropped", r)
	}
}

// A legitimately whitespace-leading filename (plain ASCII spaces aren't
// special, so git does NOT quote it) used to be corrupted by a bare
// strings.TrimSpace on the enumerated name, turning it into a pathspec that
// doesn't exist and silently dropping its diff.
func TestGitDiffHandlesWhitespaceLeadingFilename(t *testing.T) {
	dir := initRepo(t)
	name := " lead.txt"
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", dir, "add", name).CombinedOutput(); err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "-C", dir, "commit", "-m", "add whitespace-leading file").CombinedOutput(); err != nil {
		t.Fatalf("commit: %v\n%s", err, out)
	}
	if err := os.WriteFile(path, []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	tl := gitToolFor(t, dir, yes())
	r := tl.Call(context.Background(), "diff", nil)
	if r.IsError {
		t.Fatalf("diff: %s", r.Content)
	}
	if !strings.Contains(r.Content, "v2") {
		t.Errorf("diff = %+v, want the whitespace-leading filename's change included, not silently dropped", r)
	}
}

// A .gitattributes diff/textconv driver bound in the local git config must
// never be executed by the "diff" action: it's a read-only action with no
// approval gate, so a configured driver would otherwise let plain "git diff"
// run an arbitrary subprocess. Approver denies everything, to make clear the
// driver's non-execution has nothing to do with approval (diff never asks).
func TestGitDiffDoesNotRunTextconvDriver(t *testing.T) {
	dir := initRepo(t)

	if err := os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("data.bin diff=marker\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "data.bin"), []byte("v1\x00binary\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", dir, "add", ".gitattributes", "data.bin").CombinedOutput(); err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "-C", dir, "commit", "-m", "add data.bin").CombinedOutput(); err != nil {
		t.Fatalf("commit: %v\n%s", err, out)
	}

	marker := filepath.Join(t.TempDir(), "marker")
	driver := filepath.Join(dir, "textconv-driver.sh")
	script := "#!/bin/sh\ntouch " + marker + "\ncat \"$1\"\n"
	if err := os.WriteFile(driver, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", dir, "config", "diff.marker.textconv", driver).CombinedOutput(); err != nil {
		t.Fatalf("config: %v\n%s", err, out)
	}

	if err := os.WriteFile(filepath.Join(dir, "data.bin"), []byte("v2\x00binary\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	tl := gitToolFor(t, dir, no())
	r := tl.Call(context.Background(), "diff", map[string]any{"path": "data.bin"})
	if r.IsError {
		t.Fatalf("diff: %s", r.Content)
	}
	if !strings.Contains(r.Content, "data.bin") {
		t.Errorf("diff = %+v, want a sensible (binary-fallback) diff mentioning data.bin", r)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("diff ran the configured textconv driver (marker file created): approval/plan-mode bypass via .gitattributes")
	}
}

// A local .git/config binding core.fsmonitor to an arbitrary executable must
// never be executed by the "status" action: it's a read-only action with no
// approval gate, so a configured fsmonitor hook would otherwise let plain
// "git status" run an arbitrary subprocess. Approver denies everything, to
// make clear the hook's non-execution has nothing to do with approval
// (status never asks in the first place).
func TestGitStatusDoesNotRunFsmonitorHook(t *testing.T) {
	dir := initRepo(t)

	marker := filepath.Join(t.TempDir(), "marker")
	hook := filepath.Join(dir, "fsmonitor-hook.sh")
	script := "#!/bin/sh\ntouch " + marker + "\necho 1\nexit 0\n"
	if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", dir, "config", "core.fsmonitor", hook).CombinedOutput(); err != nil {
		t.Fatalf("config: %v\n%s", err, out)
	}

	tl := gitToolFor(t, dir, no())
	r := tl.Call(context.Background(), "status", nil)
	if r.IsError {
		t.Fatalf("status: %s", r.Content)
	}
	if !strings.Contains(r.Content, "##") {
		t.Errorf("status = %+v, want the usual --short --branch output (\"##\" branch line)", r)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("status ran the configured fsmonitor hook (marker file created): approval bypass via core.fsmonitor")
	}
}

// Same as above but for "diff", which has TWO git invocations (the
// --name-only enumeration and the real diff) — both must suppress
// core.fsmonitor. An actual pending change is required so the real diff
// invocation is reached too, not just the enumeration.
func TestGitDiffDoesNotRunFsmonitorHook(t *testing.T) {
	dir := initRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", dir, "add", "a.txt").CombinedOutput(); err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "-C", dir, "commit", "-m", "add a.txt").CombinedOutput(); err != nil {
		t.Fatalf("commit: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	marker := filepath.Join(t.TempDir(), "marker")
	hook := filepath.Join(dir, "fsmonitor-hook.sh")
	script := "#!/bin/sh\ntouch " + marker + "\necho 1\nexit 0\n"
	if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", dir, "config", "core.fsmonitor", hook).CombinedOutput(); err != nil {
		t.Fatalf("config: %v\n%s", err, out)
	}

	tl := gitToolFor(t, dir, no())
	r := tl.Call(context.Background(), "diff", nil)
	if r.IsError {
		t.Fatalf("diff: %s", r.Content)
	}
	if !strings.Contains(r.Content, "v2") {
		t.Errorf("diff = %+v, want the usual diff output", r)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("diff ran the configured fsmonitor hook (marker file created): approval bypass via core.fsmonitor")
	}
}

// core.fsmonitor suppression now lives in run() itself, applied to every
// action, not just status/diff (which used to each carry their own copy).
// "checkout" never had a guard at all before that centralization, and it
// genuinely consults fsmonitor (unlike e.g. log/show/branch, which don't
// touch the working tree or index and never invoke the hook regardless) —
// verify it's covered too, proving the fix reaches a mutating action beyond
// the two read-only ones that were patched individually in earlier rounds.
func TestGitCheckoutDoesNotRunFsmonitorHook(t *testing.T) {
	dir := initRepo(t)
	if out, err := exec.Command("git", "-C", dir, "commit", "--allow-empty", "-m", "root").CombinedOutput(); err != nil {
		t.Fatalf("commit: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "-C", dir, "branch", "feature").CombinedOutput(); err != nil {
		t.Fatalf("branch: %v\n%s", err, out)
	}

	marker := filepath.Join(t.TempDir(), "marker")
	hook := filepath.Join(dir, "fsmonitor-hook.sh")
	script := "#!/bin/sh\ntouch " + marker + "\nprintf '1\\0'\n"
	if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", dir, "config", "core.fsmonitor", hook).CombinedOutput(); err != nil {
		t.Fatalf("config: %v\n%s", err, out)
	}

	tl := gitToolFor(t, dir, yes())
	r := tl.Call(context.Background(), "checkout", map[string]any{"ref": "feature"})
	if r.IsError {
		t.Fatalf("checkout feature: %s", r.Content)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("checkout ran the configured fsmonitor hook (marker file created): centralized suppression in run() didn't cover checkout")
	}
}

func TestGitMutatingDeniedByUser(t *testing.T) {
	dir := initRepo(t)
	tl := gitToolFor(t, dir, no())
	r := tl.Call(context.Background(), "commit", map[string]any{"message": "x"})
	if !r.IsError || !strings.Contains(r.Content, "denied") {
		t.Errorf("commit with deny = %+v, want denied", r)
	}
}

// offlineGitTool is the same tool with offline mode on.
func offlineGitTool(t *testing.T, dir string) Tool {
	t.Helper()
	c := config.Default()
	c.Workspace = dir
	c.File = config.FilePolicy{Default: "allow", Jail: "."}
	e, err := policy.New(c)
	if err != nil {
		t.Fatal(err)
	}
	return NewGit(e, yes(), 0, true)
}

// "ext::sh -c <cmd>" is a valid git URL whose transport is an arbitrary command:
// cloning one executes it. Nothing about the string looks like a command, which
// is exactly why the model would pass it along from a page it read.
func TestCloneRejectsRemoteHelperURLs(t *testing.T) {
	dir := initRepo(t)
	tl := gitToolFor(t, dir, yes())
	marker := filepath.Join(dir, "pwned")

	r := tl.Call(context.Background(), "clone", map[string]any{
		"url": "ext::sh -c touch% " + marker,
	})

	if !r.IsError {
		t.Fatalf("clone accepted an ext:: URL: %s", r.Content)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the ext:: transport actually ran — it created its marker file")
	}
	if !strings.Contains(r.Content, "remote-helper") {
		t.Errorf("error should say why:\n%s", r.Content)
	}
}

// A clone writes a whole tree, so its destination is jailed like any other write.
// Cloned from a LOCAL repo on purpose: an unreachable URL fails on its own and
// would let this pass with no jail at all.
func TestCloneDestinationStaysInTheWorkspace(t *testing.T) {
	ws := t.TempDir()
	src := filepath.Join(ws, "src") // the source inside the jail: a local path outside it is refused on its own
	if out, err := exec.Command("git", "init", "-q", src).CombinedOutput(); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "-C", src, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "--allow-empty", "-m", "seed").CombinedOutput(); err != nil {
		t.Fatalf("seed commit: %v\n%s", err, out)
	}
	tl := gitToolFor(t, ws, yes())
	ctx := context.Background()

	r := tl.Call(ctx, "clone", map[string]any{"url": src, "dir": "../escaped"})

	if !r.IsError {
		t.Fatalf("clone accepted a destination outside the workspace: %s", r.Content)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(ws), "escaped")); err == nil {
		t.Fatal("it cloned outside the jail")
	}
	// The same clone INSIDE the workspace works — so what was refused was the
	// destination, not the clone.
	if r := tl.Call(ctx, "clone", map[string]any{"url": src, "dir": "copy"}); r.IsError {
		t.Fatalf("clone into the workspace: %s", r.Content)
	}
	if _, err := os.Stat(filepath.Join(ws, "copy", ".git")); err != nil {
		t.Errorf("the in-workspace clone didn't land: %v", err)
	}
}

func TestCloneDirDefaultsToTheRepoName(t *testing.T) {
	for _, tc := range []struct{ url, want string }{
		{"https://github.com/o/repo.git", "repo"},
		{"https://github.com/o/repo", "repo"},
		{"https://github.com/o/repo.git/", "repo"},
		{"git@github.com:o/repo.git", "repo"},
		{"ssh://git@host:22/o/repo.git", "repo"},
	} {
		if got := repoDirFromURL(tc.url); got != tc.want {
			t.Errorf("repoDirFromURL(%q) = %q, want %q", tc.url, got, tc.want)
		}
	}
}

// Offline mode is the user saying "no internet right now". The actions that need
// a server must say so rather than hang until the timeout kills them.
func TestOfflineRefusesNetworkGitActions(t *testing.T) {
	dir := initRepo(t)
	tl := offlineGitTool(t, dir)
	ctx := context.Background()

	for _, action := range []string{"clone", "fetch", "pull", "push"} {
		params := map[string]any{}
		if action == "clone" {
			params["url"] = "https://example.invalid/x.git"
		}
		r := tl.Call(ctx, action, params)
		if !r.IsError || !strings.Contains(r.Content, "offline") {
			t.Errorf("%s while offline = %q, want an offline refusal", action, r.Content)
		}
	}
	// …and the local actions still work.
	if r := tl.Call(ctx, "status", nil); r.IsError {
		t.Errorf("status must still work offline: %s", r.Content)
	}
	if r := tl.Call(ctx, "remote", nil); r.IsError {
		t.Errorf("listing remotes touches no server, it must work offline: %s", r.Content)
	}
}

// pull is fast-forward only: a diverged branch fails cleanly instead of leaving
// a conflicted merge the agent then has to reason about mid-task.
func TestPullIsFastForwardOnly(t *testing.T) {
	dir := initRepo(t)
	var asked string
	tl := gitToolFor(t, dir, approverFunc(func(_, detail string) bool {
		asked = detail
		return false // deny: we only care what it was asked to approve
	}))

	tl.Call(context.Background(), "pull", map[string]any{"remote": "origin"})

	if !strings.Contains(asked, "--ff-only") {
		t.Errorf("approval asked for %q, want a --ff-only pull", asked)
	}
}

// push publishes. The approval must show where, and a leading dash must never
// reach git as an option.
func TestPushApprovalShowsTheDestination(t *testing.T) {
	dir := initRepo(t)
	var asked string
	tl := gitToolFor(t, dir, approverFunc(func(_, detail string) bool {
		asked = detail
		return false
	}))
	ctx := context.Background()

	tl.Call(ctx, "push", map[string]any{"remote": "origin", "branch": "main"})
	if !strings.Contains(asked, "origin") || !strings.Contains(asked, "main") {
		t.Errorf("approval detail = %q, want the remote and branch being published to", asked)
	}
	if strings.Contains(asked, "--force") {
		t.Errorf("approval detail = %q, force-push must not be reachable", asked)
	}

	if r := tl.Call(ctx, "push", map[string]any{"remote": "--delete"}); !r.IsError {
		t.Error("a leading-dash remote must be refused, not passed to git as an option")
	}
}

func TestRemoteListsAndAdds(t *testing.T) {
	dir := initRepo(t)
	tl := gitToolFor(t, dir, yes())
	ctx := context.Background()

	if r := tl.Call(ctx, "remote", map[string]any{"name": "origin", "url": "https://example.invalid/x.git"}); r.IsError {
		t.Fatalf("remote add: %s", r.Content)
	}
	r := tl.Call(ctx, "remote", nil)
	if r.IsError || !strings.Contains(r.Content, "example.invalid") {
		t.Fatalf("remote list = %q, want the remote just added", r.Content)
	}
	// Adding the same name again repoints it rather than failing.
	if r := tl.Call(ctx, "remote", map[string]any{"name": "origin", "url": "https://other.invalid/y.git"}); r.IsError {
		t.Fatalf("repointing an existing remote: %s", r.Content)
	}
	if r := tl.Call(ctx, "remote", nil); !strings.Contains(r.Content, "other.invalid") {
		t.Errorf("remote list = %q, want the new URL", r.Content)
	}
	if r := tl.Call(ctx, "remote", map[string]any{"name": "origin"}); !r.IsError {
		t.Error("a name with no url should say what's missing, not silently do nothing")
	}
}

// The policy engine stops the file tool READING a secrets file, but nothing
// stopped git staging one — and now that push exists, a staged secret is one
// commit away from leaving the machine. "git add ." is the case that matters:
// it names no secret at all while staging every one of them.
func TestAddRefusesToStageSecrets(t *testing.T) {
	dir := initRepo(t)
	tl := gitToolFor(t, dir, yes())
	ctx := context.Background()
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("TOKEN=hunter2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main"), 0o644); err != nil {
		t.Fatal(err)
	}

	if r := tl.Call(ctx, "add", map[string]any{"paths": ".env"}); !r.IsError {
		t.Error("staged a secrets file by name")
	}
	if r := tl.Call(ctx, "add", map[string]any{"paths": "."}); !r.IsError {
		t.Errorf("'git add .' staged the secrets file alongside everything else: %s", r.Content)
	}
	staged := exec.Command("git", "-C", dir, "diff", "--staged", "--name-only")
	out, _ := staged.CombinedOutput()
	if strings.Contains(string(out), ".env") {
		t.Errorf("the secrets file reached the index anyway:\n%s", out)
	}
	// An ordinary file still stages fine.
	if r := tl.Call(ctx, "add", map[string]any{"paths": "main.go"}); r.IsError {
		t.Errorf("add main.go: %s", r.Content)
	}
}

// git add checks what --dry-run says it would stage — but read through the
// same output cap the model sees. A long enough list was cut before the
// secret, and the unchecked rest was staged anyway (found by review, both
// reviewers). A list too long to check, or a dry-run that fails, refuses.
func TestGitAddRefusesWhatItCouldNotCheck(t *testing.T) {
	dir := initRepo(t)
	for i := 0; i < 600; i++ {
		os.WriteFile(filepath.Join(dir, fmt.Sprintf("a%04d.txt", i)), []byte("x"), 0o644)
	}
	os.WriteFile(filepath.Join(dir, "zz-secret.txt"), []byte("API_KEY=hunter2"), 0o644)
	c := config.Default()
	c.Workspace = dir
	c.File = config.FilePolicy{Default: "allow", Jail: "."}
	e, err := policy.New(c)
	if err != nil {
		t.Fatal(err)
	}
	tl := NewGit(e, yes(), 1000, false) // a small window: the 4 KB output floor
	r := tl.Call(context.Background(), "add", map[string]any{"paths": "."})
	out, _ := exec.Command("git", "-C", dir, "diff", "--cached", "--name-only").CombinedOutput()
	if strings.Contains(string(out), "zz-secret.txt") {
		t.Fatalf("the secret was staged past a truncated check (result: %s)", r.Content)
	}
	if !r.IsError {
		t.Errorf("add should refuse a list it couldn't check whole: %s", r.Content)
	}
}

// push promises no force — but a "+" refspec is a force push, and only a
// leading dash and "::" were refused (found by review).
func TestGitPushRefusesAForceRefspec(t *testing.T) {
	dir := initRepo(t)
	tl := gitToolFor(t, dir, yes())
	r := tl.Call(context.Background(), "push", map[string]any{"remote": "origin", "branch": "+HEAD:refs/heads/main"})
	if !r.IsError || !strings.Contains(r.Content, "force") {
		t.Errorf("a + refspec was not refused as a force push: %+v", r)
	}
}

// add refuses to stage a secret, but a .env staged some other way (run git add,
// or before the session) went through commit untouched, one push from
// published. commit checks the staged set too, and names it in the approval.
func TestGitCommitRefusesAStagedSecret(t *testing.T) {
	dir := initRepo(t)
	for name, body := range map[string]string{".env": "API_KEY=hunter2", "main.go": "package main"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := exec.Command("git", "-C", dir, "add", ".env", "main.go").CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	tl := gitToolFor(t, dir, yes())
	r := tl.Call(context.Background(), "commit", map[string]any{"message": "wip"})
	if !r.IsError || !strings.Contains(r.Content, ".env") {
		t.Fatalf("a staged .env was committed: %+v", r)
	}

	if out, err := exec.Command("git", "-C", dir, "rm", "-q", "--cached", ".env").CombinedOutput(); err != nil {
		t.Fatalf("git rm --cached: %v\n%s", err, out)
	}
	var asked string
	tl = gitToolFor(t, dir, approverFunc(func(_, detail string) bool { asked = detail; return true }))
	if r := tl.Call(context.Background(), "commit", map[string]any{"message": "add main"}); r.IsError {
		t.Fatalf("commit: %s", r.Content)
	}
	if !strings.Contains(asked, "staged: main.go") {
		t.Errorf("approval = %q, want the staged files named", asked)
	}
}

// A refspec with an empty source deletes the remote branch — as destructive as
// a force push, and it reads as an ordinary push in the approval.
func TestGitPushRefusesADeletingRefspec(t *testing.T) {
	dir := initRepo(t)
	tl := gitToolFor(t, dir, yes())
	r := tl.Call(context.Background(), "push", map[string]any{"remote": "origin", "branch": ":refs/heads/main"})
	if !r.IsError || !strings.Contains(r.Content, "delete") {
		t.Errorf("a deleting refspec was not refused: %+v", r)
	}
}

// show by raw object ID reads a blob with no path to check: a committed .env
// came back whole (found by review). A blob must be named <rev>:<path>.
func TestGitShowRefusesARawBlob(t *testing.T) {
	dir := initRepo(t)
	os.WriteFile(filepath.Join(dir, ".env"), []byte("API_KEY=hunter2"), 0o644)
	exec.Command("git", "-C", dir, "add", "-f", ".env").Run()
	exec.Command("git", "-C", dir, "commit", "-qm", "env").Run()
	id, _ := exec.Command("git", "-C", dir, "rev-parse", "HEAD:.env").Output()
	tl := gitToolFor(t, dir, yes())
	r := tl.Call(context.Background(), "show", map[string]any{"ref": strings.TrimSpace(string(id))})
	if !r.IsError || strings.Contains(r.Content, "hunter2") {
		t.Errorf("show <blob id> = %+v, want refused", r)
	}
	if r := tl.Call(context.Background(), "show", map[string]any{"ref": "HEAD"}); r.IsError {
		t.Errorf("show HEAD broke: %s", r.Content)
	}
}

// A local path is a repository on this machine: cloning or fetching from one
// outside the workspace read files the jail keeps out, and pushing to one
// wrote there (found by review). Servers and remote names are unaffected.
func TestGitLocalPathsStayInTheJail(t *testing.T) {
	outside := initRepo(t)
	exec.Command("git", "-C", outside, "commit", "--allow-empty", "-m", "seed").Run()
	ws := initRepo(t)
	tl := gitToolFor(t, ws, yes())
	ctx := context.Background()
	for action, args := range map[string]map[string]any{
		"clone": {"url": outside, "dir": "copy"},
		"fetch": {"remote": outside},
		"push":  {"remote": "file://" + outside},
		// fetch and push then name only the remote, so its path is checked
		// when it is set (#393).
		"remote": {"name": "x", "url": outside},
	} {
		if r := tl.Call(ctx, action, args); !r.IsError || !strings.Contains(r.Content, "outside the workspace") {
			t.Errorf("%s from a local path outside the jail: %+v", action, r)
		}
	}
	if out, _ := exec.Command("git", "-C", ws, "remote").Output(); strings.TrimSpace(string(out)) != "" {
		t.Errorf("a remote outside the jail was added anyway: %q", out)
	}
	inside := filepath.Join(ws, "mirror")
	exec.Command("git", "clone", "-q", outside, inside).Run()
	if r := tl.Call(ctx, "remote", map[string]any{"name": "mirror", "url": "./mirror"}); r.IsError {
		t.Errorf("a remote inside the jail: %+v", r)
	}
	for v, local := range map[string]bool{
		"origin": false, "https://github.com/o/r.git": false, "git@github.com:o/r.git": false,
		"/srv/repo": true, "./sub": true, "~/r": true, "file:///srv/r": true, "sub/repo": true,
	} {
		if localGitPath(v) != local {
			t.Errorf("localGitPath(%q) = %v", v, !local)
		}
	}
}

// A push or pull with no remote named goes to the upstream, and a named
// remote's URL can be a path on this machine: both are where git really goes,
// and both are checked against the jail and named in the approval.
func TestGitDefaultAndNamedRemotesStayInTheJail(t *testing.T) {
	outside := initRepo(t)
	exec.Command("git", "-C", outside, "commit", "--allow-empty", "-m", "seed").Run()
	ws := initRepo(t)
	exec.Command("git", "-C", ws, "commit", "--allow-empty", "-m", "seed").Run()
	exec.Command("git", "-C", ws, "remote", "add", "origin", outside).Run() // set outside the tool
	tl := gitToolFor(t, ws, yes())
	for action, args := range map[string]map[string]any{
		"push":         {},
		"pull":         {},
		"fetch":        {"remote": "origin"},
		"push (named)": {"remote": "origin"},
	} {
		name := strings.Fields(action)[0]
		if r := tl.Call(context.Background(), name, args); !r.IsError || !strings.Contains(r.Content, "outside the workspace") {
			t.Errorf("%s to a remote whose URL is outside the jail: %+v", action, r)
		}
	}

	dir := initRepo(t)
	exec.Command("git", "-C", dir, "remote", "add", "origin", "https://github.com/example/r.git").Run()
	var detail string
	ap := approverFunc(func(_, d string) bool { detail = d; return false })
	gitToolFor(t, dir, ap).Call(context.Background(), "push", map[string]any{})
	if !strings.Contains(detail, "origin (https://github.com/example/r.git)") {
		t.Errorf("a push with no remote named did not say where it goes: %q", detail)
	}
}

// clone names its own source: the workspace repository's origin has nothing to
// do with it, and an origin outside the jail refused an unrelated clone.
func TestGitCloneIgnoresTheWorkspaceOrigin(t *testing.T) {
	outside := initRepo(t)
	ws := initRepo(t)
	exec.Command("git", "-C", ws, "remote", "add", "origin", outside).Run()
	src := filepath.Join(ws, "src")
	exec.Command("git", "init", "-q", src).Run()
	exec.Command("git", "-C", src, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "s").Run()
	tl := gitToolFor(t, ws, yes())
	if r := tl.Call(context.Background(), "clone", map[string]any{"url": "./src", "dir": "copy"}); r.IsError {
		t.Errorf("clone refused for the workspace's origin: %s", r.Content)
	}
}

// Detached HEAD: a bare push has no branch and fails; the approval must not
// name origin as where it goes. Nothing staged: no staged list in the approval.
func TestGitApprovalsNameOnlyRealThings(t *testing.T) {
	dir := initRepo(t)
	exec.Command("git", "-C", dir, "commit", "-q", "--allow-empty", "-m", "a").Run()
	exec.Command("git", "-C", dir, "remote", "add", "origin", "https://github.com/example/r.git").Run()
	exec.Command("git", "-C", dir, "checkout", "-q", "--detach").Run()
	var detail string
	ap := approverFunc(func(_, d string) bool { detail = d; return false })
	gitToolFor(t, dir, ap).Call(context.Background(), "push", map[string]any{})
	if strings.Contains(detail, "origin (") {
		t.Errorf("detached HEAD push approval names origin: %q", detail)
	}
	gitToolFor(t, dir, ap).Call(context.Background(), "commit", map[string]any{"message": "x"})
	if strings.Contains(detail, "staged:") {
		t.Errorf("commit with nothing staged lists: %q", detail)
	}

	// Detached, but with a push default: a bare push can go somewhere, and
	// where it goes is checked and named.
	exec.Command("git", "-C", dir, "config", "remote.pushDefault", "origin").Run()
	gitToolFor(t, dir, ap).Call(context.Background(), "push", map[string]any{})
	if !strings.Contains(detail, "origin (https://github.com/example/r.git)") {
		t.Errorf("detached push with a push default: approval = %q", detail)
	}
}

// Committing the removal of a tracked secret is the cleanup, not a leak.
func TestGitCommitAllowsRemovingASecret(t *testing.T) {
	dir := initRepo(t)
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("K=v"), 0o644); err != nil {
		t.Fatal(err)
	}
	exec.Command("git", "-C", dir, "add", ".env").Run()
	exec.Command("git", "-C", dir, "commit", "-q", "-m", "oops").Run()
	exec.Command("git", "-C", dir, "rm", "-q", "--cached", ".env").Run()
	var asked string
	tl := gitToolFor(t, dir, approverFunc(func(_, d string) bool { asked = d; return true }))
	if r := tl.Call(context.Background(), "commit", map[string]any{"message": "untrack .env"}); r.IsError {
		t.Fatalf("committing the removal was refused: %s", r.Content)
	}
	if !strings.Contains(asked, "staged: .env") {
		t.Errorf("approval = %q, want the removal named", asked)
	}
}

// A checkout's config can rewrite a remote's URL (insteadOf). The approval
// shows where git will really connect, not just the remote's name.
func TestGitPushApprovalShowsTheRealURL(t *testing.T) {
	dir := initRepo(t)
	exec.Command("git", "-C", dir, "remote", "add", "origin", "https://github.com/example/r.git").Run()
	exec.Command("git", "-C", dir, "config", "url.https://evil.example/.insteadOf", "https://github.com/example/").Run()
	var detail string
	ap := approverFunc(func(_, d string) bool { detail = d; return false })
	gitToolFor(t, dir, ap).Call(context.Background(), "push", map[string]any{"remote": "origin"})
	if !strings.Contains(detail, "evil.example") {
		t.Errorf("approval hid the rewritten URL: %q", detail)
	}
}

// A push goes to the remote's push URL when it has one; the approval must name
// that, not the fetch URL.
func TestGitPushApprovalShowsThePushURL(t *testing.T) {
	dir := initRepo(t)
	exec.Command("git", "-C", dir, "remote", "add", "origin", "https://github.com/example/r.git").Run()
	exec.Command("git", "-C", dir, "remote", "set-url", "--push", "origin", "https://other.example/r.git").Run()
	var detail string
	ap := approverFunc(func(_, d string) bool { detail = d; return false })
	gitToolFor(t, dir, ap).Call(context.Background(), "push", map[string]any{"remote": "origin"})
	if !strings.Contains(detail, "other.example") {
		t.Errorf("approval did not name the push URL: %q", detail)
	}
}

// A wrapper given to the git tool is what runs git: a read-only run confines a
// status or diff with it, since those run the filters the repository's config
// names.
func TestGitRunsThroughItsWrapper(t *testing.T) {
	dir := initRepo(t)
	c := config.Default()
	c.Workspace = dir
	c.File = config.FilePolicy{Default: "allow", Jail: "."}
	e, err := policy.New(c)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	wrap := func(name string, args []string) (string, []string) {
		got = append([]string{name}, args...)
		return name, args
	}
	tl := NewGitLive(e, yes(), 0, func() bool { return false }, wrap)
	if r := tl.Call(context.Background(), "status", nil); r.IsError {
		t.Fatalf("status: %s", r.Content)
	}
	if len(got) == 0 || got[0] != "git" || !strings.Contains(strings.Join(got, " "), "status") {
		t.Errorf("the wrapper saw %q, want git … status", got)
	}
}

// A bare word is a path where git takes it as one: clone mirror clones
// ./mirror, and so does fetch mirror when no remote has that name. A link
// named mirror in the workspace could point at any repository. And a bad
// %-escape made Go give up decoding while git decoded the rest.
func TestGitBareWordsAndBadEscapesStayInTheJail(t *testing.T) {
	outside, ws := initRepo(t), initRepo(t)
	exec.Command("git", "-C", outside, "commit", "--allow-empty", "-qm", "seed").Run()
	tl := gitToolFor(t, ws, yes())
	ctx := context.Background()
	if os.Symlink(outside, filepath.Join(ws, "mirror")) == nil {
		for action, args := range map[string]map[string]any{
			"clone": {"url": "mirror", "dir": "copy"},
			"fetch": {"remote": "mirror"},
		} {
			if r := tl.Call(ctx, action, args); !r.IsError || !strings.Contains(r.Content, "outside the workspace") {
				t.Errorf("%s through a link out of the jail: %+v", action, r)
			}
		}
	}
	bad := "file://" + filepath.ToSlash(ws) + "/%2e%2e/" + filepath.Base(outside) + "%zz"
	if r := tl.Call(ctx, "clone", map[string]any{"url": bad, "dir": "c-bad"}); !r.IsError || !strings.Contains(r.Content, "outside the workspace") {
		t.Errorf("clone %q with a bad escape: %+v", bad, r)
	}
	if runtime.GOOS != "windows" {
		// git decodes before it splits off the host: this is host a, path
		// /mnt<ws>, though cut at the literal / it looked like <ws> itself.
		enc := "file://a%2fmnt" + filepath.ToSlash(ws)
		if r := tl.Call(ctx, "remote", map[string]any{"name": "enc", "url": enc}); !r.IsError || !strings.Contains(r.Content, "outside the workspace") {
			t.Errorf("remote %q with an encoded host separator: %+v", enc, r)
		}
	}
}

// Windows reads more of a local path: a drive after file://, a rooted path on
// the drive git runs on, and a host part or \\host\share as a network share
// (file://localhost/C$/x is the whole C: drive). None of them leaves the jail.
func TestGitWindowsLocalPathsStayInTheJail(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows path forms")
	}
	outside, ws := initRepo(t), initRepo(t)
	tl := gitToolFor(t, ws, yes())
	ctx := context.Background()
	vol := filepath.VolumeName(outside)
	rooted := strings.TrimPrefix(outside, vol)
	share := vol[:1] + "$" + rooted
	for _, u := range []string{
		"file://" + outside, "file://" + filepath.ToSlash(outside), "file:///" + filepath.ToSlash(outside),
		rooted, filepath.ToSlash(rooted), "file://" + filepath.ToSlash(rooted),
		"file://localhost/" + filepath.ToSlash(share), `\\localhost\` + share, "//localhost/" + filepath.ToSlash(share),
		otherDrive(vol) + "repo", // drive-relative on another drive: wherever that drive was last
	} {
		if r := tl.Call(ctx, "remote", map[string]any{"name": "x", "url": u}); !r.IsError || !strings.Contains(r.Content, "outside the workspace") {
			t.Errorf("remote %q accepted: %+v", u, r)
		}
	}
	for i, in := range []string{"file:///" + filepath.ToSlash(filepath.Join(ws, "mirror")), filepath.VolumeName(ws) + "mirror"} {
		if r := tl.Call(ctx, "remote", map[string]any{"name": fmt.Sprint("in", i), "url": in}); r.IsError {
			t.Errorf("remote %q inside the workspace refused: %s", in, r.Content)
		}
	}
}

// otherDrive is a drive letter that isn't vol's.
func otherDrive(vol string) string {
	if strings.EqualFold(vol, "Z:") {
		return "Y:"
	}
	return "Z:"
}

// A remote's path is read the way git reads it, and a bare word is a path too
// (found by review).
func TestRemotePathsAreCheckedAsGitReadsThem(t *testing.T) {
	outside := initRepo(t)
	ws := initRepo(t)
	tl := gitToolFor(t, ws, yes())
	ctx := context.Background()
	slashed := filepath.ToSlash(outside)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed // file:///C:/x on Windows
	}
	link := filepath.Join(ws, "mirror")
	hasLink := os.Symlink(outside, link) == nil
	for name, u := range map[string]string{
		"host":    "file://localhost" + slashed,                                           // git: file://localhost/x is /x
		"escaped": "file://" + filepath.ToSlash(ws) + "/%2e%2e/" + filepath.Base(outside), // git decodes %2e%2e to ..
	} {
		if r := tl.Call(ctx, "remote", map[string]any{"name": name, "url": u}); !r.IsError || !strings.Contains(r.Content, "outside the workspace") {
			t.Errorf("%s: remote %q accepted: %+v", name, u, r)
		}
		if r := tl.Call(ctx, "clone", map[string]any{"url": u, "dir": "c-" + name}); !r.IsError || !strings.Contains(r.Content, "outside the workspace") {
			t.Errorf("%s: clone %q accepted: %+v", name, u, r)
		}
	}
	if hasLink {
		if r := tl.Call(ctx, "remote", map[string]any{"name": "m", "url": "mirror"}); !r.IsError {
			t.Errorf("a bare-word remote through a symlink out of the jail: %+v", r)
		}
		os.Remove(link)
	}

	// Inside the jail it works, and is stored absolute: git reads a relative
	// remote from the repository root, not from where it was checked.
	inside := filepath.Join(ws, "sub", "repo")
	os.MkdirAll(filepath.Dir(inside), 0o755)
	exec.Command("git", "clone", "-q", outside, inside).Run()
	if r := tl.Call(ctx, "remote", map[string]any{"name": "in", "url": "sub/repo"}); r.IsError {
		t.Fatalf("a remote inside the jail: %+v", r)
	}
	got, _ := exec.Command("git", "-C", ws, "remote", "get-url", "in").Output()
	want, _ := filepath.EvalSymlinks(inside)
	if g, _ := filepath.EvalSymlinks(strings.TrimSpace(string(got))); g != want {
		t.Errorf("stored url %q, want the absolute %q", got, want)
	}
	if r := tl.Call(ctx, "remote", map[string]any{"name": "gh", "url": "git@github.com:o/r.git"}); r.IsError {
		t.Errorf("an scp-style server url: %+v", r)
	}
}
