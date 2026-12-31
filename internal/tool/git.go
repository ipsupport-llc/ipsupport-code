package tool

import (
	"context"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/ipsupport-llc/ipsupport-code/internal/policy"
	"github.com/ipsupport-llc/ipsupport-code/internal/procgroup"
	"github.com/ipsupport-llc/ipsupport-code/internal/textutil"
)

type gitTool struct {
	pol     *policy.Engine
	ap      Approver
	maxOut  int         // per-call output cap in bytes (see OutputBudget)
	offline func() bool // asked on every call: see NewGitLive
	wrap    CmdWrapper  // optional OS-sandbox wrapper (nil = run directly)
}

// gitNetTimeout bounds the actions that talk to a server. The 60s a local action
// gets is barely a clone's warm-up on a real repository, and the cost of being
// generous is a wait, not a wedge: the process group is still killed on expiry.
const gitNetTimeout = 5 * time.Minute

// NewGit returns the git tool. It runs git directly (argv, no shell) in the
// workspace; read-only actions run freely, mutating ones ask for approval. When
// offline is true the actions that need a server refuse, the same way the web
// tool does.
func NewGit(p *policy.Engine, ap Approver, ctxWindow int, offline bool) Tool {
	return NewGitLive(p, ap, ctxWindow, func() bool { return offline })
}

// NewGitLive is NewGit with offline mode read on every networked call, for the
// same reason as NewWebLive.
//
// wrap, when given, confines git as the run tool's commands are: a read action
// still runs what the repository's config names — a clean filter, a textconv
// — and a read-only run wants that sandboxed too.
func NewGitLive(p *policy.Engine, ap Approver, ctxWindow int, offline func() bool, wrap ...CmdWrapper) Tool {
	g := &gitTool{pol: p, ap: ap, maxOut: OutputBudget(ctxWindow), offline: offline}
	if len(wrap) > 0 {
		g.wrap = wrap[0]
	}
	return NewDomain(DomainSpec{
		Name:    "git",
		Summary: "Git in the workspace. Mutating actions (add/commit/clone/pull/push…) ask approval.",
		NotHere: "NOT here — non-git shell → run; files → file.",
		Actions: []Action{
			{Name: "init", Mutates: true, Run: g.initRepo, Note: "(start a repo in the workspace)"},
			{Name: "status", Run: g.status},
			{Name: "diff", Params: []Param{Opt("path", "str", ""), Opt("staged", "bool", "")}, Run: g.diff},
			{Name: "log", Params: []Param{Opt("n", "int", "15")}, Run: g.log},
			{Name: "show", Params: []Param{Opt("ref", "str", "HEAD")}, Run: g.show},
			{Name: "add", Mutates: true, Params: []Param{Req("paths", "str")}, Note: "(space-separated)", Run: g.add},
			{Name: "commit", Mutates: true, Params: []Param{Req("message", "str")}, Run: g.commit},
			{Name: "branch", Mutates: true, Params: []Param{Opt("name", "str", "")}, Note: "(none=list, name=create)", Run: g.branch},
			{Name: "checkout", Mutates: true, Params: []Param{Req("ref", "str")}, Run: g.checkout},
			{Name: "clone", Mutates: true, Params: []Param{Req("url", "str"), Opt("dir", "str", "")},
				Note: "(into the workspace)", Run: g.clone},
			{Name: "fetch", Mutates: true, Params: []Param{Opt("remote", "str", "origin")}, Run: g.fetch},
			{Name: "pull", Mutates: true, Params: []Param{Opt("remote", "str", ""), Opt("branch", "str", "")},
				Note: "(ff-only)", Run: g.pull},
			{Name: "push", Mutates: true, Params: []Param{Opt("remote", "str", ""), Opt("branch", "str", ""), Opt("set_upstream", "bool", "")},
				Note: "(PUBLISHES; never force)", Run: g.push},
			{Name: "remote", Mutates: true, Params: []Param{Opt("name", "str", ""), Opt("url", "str", "")},
				Note: "(none=list)", Run: g.remote},
		},
	})
}

// checkRemoteURL rejects the two shapes that turn a remote into something other
// than a remote: git's remote-helper syntax, where "ext::sh -c …" runs its
// argument as the transport — an arbitrary command, from a plain-looking URL —
// and a leading dash, which git reads as an option instead of an address.
func checkRemoteURL(u string) error {
	switch {
	case u == "":
		return errors.New("url is required")
	case strings.HasPrefix(u, "-"):
		return errors.New("invalid url (leading dash): " + u)
	case strings.Contains(u, "::"):
		return errors.New("remote-helper URLs are not allowed (ext:: runs a command as the transport) — use https://, ssh:// or git@host:path")
	}
	return nil
}

// checkGitName guards a remote name, branch or refspec passed straight to git.
func checkGitName(what, v string) error {
	switch {
	case strings.HasPrefix(v, "-"):
		return errors.New("invalid " + what + " (leading dash): " + v)
	case strings.Contains(v, "::"):
		return errors.New("invalid " + what + " (remote-helper syntax): " + v)
	}
	return nil
}

// repoDirFromURL is the directory git itself would clone into, worked out here
// so the destination can be jailed BEFORE git runs rather than discovered after.
func repoDirFromURL(u string) string {
	s := strings.TrimSuffix(strings.TrimRight(u, "/"), ".git")
	if i := strings.LastIndexAny(s, "/:"); i >= 0 {
		s = s[i+1:]
	}
	return s
}

// localGitPath reports whether a clone URL or remote argument names a path on
// this machine rather than a server — /x, ./x, ~/x, file://x, or a bare
// relative path with a slash and no host — so the jail applies to it.
func localGitPath(v string) bool {
	switch {
	case strings.HasPrefix(v, "file:"):
		return true
	case windowsPaths && driveLetter(v): // C:x is a path there, not host C
		return true
	case strings.Contains(v, "://"):
		return false
	case strings.HasPrefix(v, "/"), strings.HasPrefix(v, "."), strings.HasPrefix(v, "~"), filepath.IsAbs(v):
		return true
	}
	slash, colon := strings.IndexAny(v, `/\`), strings.Index(v, ":")
	return slash >= 0 && (colon < 0 || colon > slash) // host:path (scp-style) is a server
}

// checkLocalGitPath keeps a local repository path inside the jail: cloning or
// fetching from one outside reads files the jail exists to keep out, and
// pushing to one writes there (found by review). A bare word is checked too:
// where git takes it as a path (clone mirror, or a remote that isn't one) it
// is ./mirror, and a link there could point anywhere. A remote's name passes,
// as it resolves into the workspace.
func (g *gitTool) checkLocalGitPath(v string) error {
	if strings.HasPrefix(v, "$") || strings.HasPrefix(v, "%") {
		// "$env:HOME/repo" reads as host:path to localGitPath, and git then
		// failed on ssh to a host named "$env"; no server is named like that.
		if _, err := g.pol.Resolve(v); errors.Is(err, policy.ErrNotShellExpanded) {
			return err
		}
	}
	if !localGitPath(v) && strings.Contains(v, ":") {
		return nil
	}
	_, err := g.resolveLocalGit(v)
	return err
}

// resolveLocalGit is the absolute path git will open for a local repository
// argument, or the jail's error. A file:// URL is read the way git reads it:
// file://localhost/x is /x, and %2e%2e is "..". Windows reads more of it:
// file://C:\x and file:///C:/x are C:\x, \x is the root of the drive git runs
// on, C:x is x in the current directory of drive C:, and a host part is a
// network share (git opened file://localhost/C$/x as \\localhost\C$\x),
// which no jail can hold.
func (g *gitTool) resolveLocalGit(v string) (string, error) {
	outside := errors.New("a local repository outside the workspace isn't reachable from here: " + v)
	p := strings.TrimPrefix(v, "file:")
	if rest, ok := strings.CutPrefix(v, "file://"); ok {
		// Decoded first, as git does before it finds the host: file://a%2fx/y
		// is host a, path /x/y. A bad escape fails Go's decoding whole, while
		// git decodes the good ones around it (%2e%2e/x%zz is ../x%zz to git),
		// so it is refused.
		dec, err := url.PathUnescape(rest)
		if err != nil {
			return "", outside
		}
		rest = dec
		switch {
		case windowsPaths:
			if !strings.HasPrefix(rest, "/") && !driveLetter(rest) {
				return "", outside
			}
		case !strings.HasPrefix(rest, "/"): // a host part: git only takes this machine's
			rest = rest[strings.IndexByte(rest+"/", '/'):]
		}
		if windowsPaths && strings.HasPrefix(rest, "/") && driveLetter(rest[1:]) {
			rest = rest[1:]
		}
		p = rest
	}
	if windowsPaths && (strings.ContainsAny(p[:min(len(p), 1)], `/\`) && filepath.VolumeName(p) == "" || driveLetter(p) && !filepath.IsAbs(p)) {
		wd, err := g.pol.Resolve(".")
		if err != nil {
			return "", err
		}
		switch {
		case !driveLetter(p): // \x: the root of the drive git runs on
			p = filepath.VolumeName(wd) + p
		case strings.EqualFold(p[:2], filepath.VolumeName(wd)): // C:x on git's own drive: from where it runs
			p = filepath.Join(wd, p[2:])
		default: // C:x on another drive: from wherever that drive was last
			return "", outside
		}
	}
	abs, err := g.pol.Resolve(p)
	if err != nil {
		if errors.Is(err, policy.ErrNotShellExpanded) {
			return "", err // its own hint says where the path meant
		}
		return "", outside
	}
	return abs, nil
}

// windowsPaths: git reads paths the Windows way (see resolveLocalGit).
var windowsPaths = runtime.GOOS == "windows"

// driveLetter reports whether s starts with a Windows drive, like C: or c:\.
func driveLetter(s string) bool {
	return len(s) >= 2 && s[1] == ':' && ('a' <= s[0]|0x20 && s[0]|0x20 <= 'z')
}

func (g *gitTool) clone(ctx context.Context, a Args) Result {
	url := strings.TrimSpace(a.Str("url"))
	if err := checkRemoteURL(url); err != nil {
		return Err(err.Error())
	}
	if err := g.checkLocalGitPath(url); err != nil {
		return Err(err.Error())
	}
	dir := strings.TrimSpace(a.Str("dir"))
	if dir == "" {
		dir = repoDirFromURL(url)
	}
	if dir == "" {
		return Err("could not work out a directory name from " + url + " — pass dir explicitly")
	}
	if strings.HasPrefix(dir, "-") {
		return Err("invalid dir (leading dash): " + dir)
	}
	// A clone writes a whole tree to disk, so its destination goes through the
	// same jail the file tool enforces — resolved here, and handed to git as an
	// absolute path, so a "../.." in dir is refused before git ever runs.
	abs, err := g.pol.Resolve(dir)
	if err != nil {
		return Err(err.Error())
	}
	return g.runNet(ctx, "clone", "clone", "--", url, abs)
}

func (g *gitTool) fetch(ctx context.Context, a Args) Result {
	remote := strings.TrimSpace(a.Str("remote"))
	if remote == "" {
		remote = "origin"
	}
	if err := checkGitName("remote", remote); err != nil {
		return Err(err.Error())
	}
	if err := g.checkLocalGitPath(remote); err != nil {
		return Err(err.Error())
	}
	return g.runNetTo(ctx, "fetch", remote, "fetch", "--", remote)
}

func (g *gitTool) pull(ctx context.Context, a Args) Result {
	remote, branch := strings.TrimSpace(a.Str("remote")), strings.TrimSpace(a.Str("branch"))
	if branch != "" && remote == "" {
		return Err("a branch needs a remote too (e.g. remote=origin branch=main)")
	}
	// --ff-only: a plain pull can start a MERGE, and a conflicted merge leaves a
	// working tree the agent then has to understand mid-task. Failing cleanly on
	// a diverged branch is the better answer — fetch and merge deliberately.
	args := []string{"pull", "--ff-only"}
	for what, v := range map[string]string{"remote": remote, "branch": branch} {
		if v != "" {
			if err := checkGitName(what, v); err != nil {
				return Err(err.Error())
			}
		}
	}
	if remote != "" {
		args = append(args, "--", remote)
		if branch != "" {
			args = append(args, branch)
		}
	}
	if err := g.checkLocalGitPath(remote); err != nil {
		return Err(err.Error())
	}
	return g.runNetTo(ctx, "pull", remote, args...)
}

func (g *gitTool) push(ctx context.Context, a Args) Result {
	remote, branch := strings.TrimSpace(a.Str("remote")), strings.TrimSpace(a.Str("branch"))
	if branch != "" && remote == "" {
		return Err("a branch needs a remote too (e.g. remote=origin branch=main)")
	}
	for what, v := range map[string]string{"remote": remote, "branch": branch} {
		if v != "" {
			if err := checkGitName(what, v); err != nil {
				return Err(err.Error())
			}
		}
	}
	// No --force, and no way to ask for one: a force-push destroys history on a
	// server, which is the one git mistake an approval prompt cannot undo. A
	// refspec starting with "+" is a force push too.
	if strings.HasPrefix(branch, "+") {
		return Err("refusing a force push (a refspec starting with +): push without it, or force-push yourself")
	}
	// A refspec with nothing before its colon (":main") pushes nothing into
	// the remote branch, which deletes it — as destructive as a force push, and
	// it reads as an ordinary push in the approval. local:remote still works.
	if strings.HasPrefix(branch, ":") {
		return Err("refusing to delete a remote branch (a refspec starting with :): delete it yourself if you mean to")
	}
	args := []string{"push"}
	if a.Bool("set_upstream") {
		args = append(args, "--set-upstream")
	}
	if remote != "" {
		args = append(args, "--", remote)
		if branch != "" {
			args = append(args, branch)
		}
	}
	if err := g.checkLocalGitPath(remote); err != nil {
		return Err(err.Error())
	}
	return g.runNetTo(ctx, "push", remote, args...)
}

// remote lists remotes, or adds one (repointing it if the name already exists).
// It touches no server, so it works offline and keeps the local timeout.
func (g *gitTool) remote(ctx context.Context, a Args) Result {
	name, url := strings.TrimSpace(a.Str("name")), strings.TrimSpace(a.Str("url"))
	if name == "" && url == "" {
		return g.run(ctx, "remote", false, "remote", "-v")
	}
	if name == "" || url == "" {
		return Err("adding a remote needs both name and url (pass neither to list them)")
	}
	if err := checkGitName("remote", name); err != nil {
		return Err(err.Error())
	}
	if err := checkRemoteURL(url); err != nil {
		return Err(err.Error())
	}
	// A later fetch or push names only the remote, so the path has to be
	// checked here, where it is set. Here even a bare word is a path (git
	// takes "mirror" as ./mirror), and the path stored is the absolute one
	// checked: git reads a relative one from the repository root, which need
	// not be where it was checked from.
	if err := g.checkLocalGitPath(url); err != nil {
		return Err(err.Error())
	}
	if localGitPath(url) || !strings.Contains(url, ":") {
		abs, err := g.resolveLocalGit(url)
		if err != nil {
			return Err(err.Error())
		}
		url = abs
	}
	// Probe first (read-only, no approval) so the one approved call is the right
	// one: "remote add" fails on an existing name, "set-url" on a missing one.
	verb := "add"
	if probe := g.run(ctx, "remote", false, "remote", "get-url", "--", name); !probe.IsError {
		verb = "set-url"
	}
	return g.run(ctx, "remote", true, "remote", verb, "--", name, url)
}

// runNet runs an action that talks to a server.
func (g *gitTool) runNet(ctx context.Context, action string, args ...string) Result {
	return g.runNetTo(ctx, action, "", args...)
}

// runNetTo is runNet for an action on a named remote: the approval shows where
// git will actually connect. A checkout's own config can rewrite a remote's
// URL (url.<x>.insteadOf), so "push origin" alone can send to somewhere the
// person approving never saw (found by review).
func (g *gitTool) runNetTo(ctx context.Context, action, remote string, args ...string) Result {
	note := ""
	// No remote named: git goes to the branch's upstream (or origin), and the
	// approval read just "git push" with nowhere named, nor was a local path
	// there checked against the jail. Resolve it the way git will.
	target := remote
	if target == "" && (action == "push" || action == "pull") { // clone names its own source
		target = g.defaultRemote(ctx, action)
	}
	if target != "" && !g.offline() {
		// A push goes to the push URL(s) when the remote has them; get-url
		// fails for a remote given as a URL, which ls-remote still expands.
		u := Result{IsError: true}
		if action == "push" {
			u = g.output(ctx, action, "remote", "get-url", "--push", "--all", "--", target)
		}
		if u.IsError {
			u = g.output(ctx, action, "ls-remote", "--get-url", "--", target)
		}
		if !u.IsError && strings.HasSuffix(u.Content, "…[truncated]") {
			// The URLs beyond the cap would go unchecked while git used them all.
			return Err("too many URLs on remote " + target + " to check — git " + action + " it yourself")
		}
		if !u.IsError {
			var urls []string // one per line; a local path may hold spaces
			for _, line := range strings.Split(u.Content, "\n") {
				if line = strings.TrimSpace(line); line != "" {
					urls = append(urls, line)
				}
			}
			// A named remote's URL is a path on this machine too, when it is
			// one: the jail applies to where git actually goes, not to the name.
			for _, url := range urls {
				if err := g.checkLocalGitPath(url); err != nil {
					return Err(err.Error())
				}
			}
			if url := strings.Join(urls, ", "); url != "" && url != remote {
				note = "   → " + url
				if remote == "" {
					note = "   → " + target + " (" + url + ")"
				}
			}
		}
	}
	if g.offline() {
		return Err("offline mode is ON — git " + action + " needs the network. This is temporary: run /offline off when you're back online.")
	}
	// protocol.ext.allow=never is the second lock behind checkRemoteURL: a
	// .gitmodules entry or a server redirect can name an ext:: URL that never
	// passed through the url parameter at all, and ext:: runs its argument as a
	// command. It's a global -c flag, so it's kept out of the approval text.
	flags := []string{"-c", "protocol.ext.allow=never"}
	// Without these, a private repo with no usable credentials does not fail —
	// it BLOCKS, on a username prompt or an ssh passphrase prompt, against a
	// stdin nobody is typing into, until the timeout kills it minutes later.
	env := []string{"GIT_TERMINAL_PROMPT=0"}
	if os.Getenv("GIT_SSH_COMMAND") == "" { // don't stomp a deliberately configured one
		env = append(env, "GIT_SSH_COMMAND=ssh -o BatchMode=yes")
	}
	return g.runWith(ctx, action, true, gitNetTimeout, env, flags, note, args...)
}

// defaultRemote is the remote a push or pull with none named goes to, as git
// picks it: the branch's pushRemote, then remote.pushDefault (push only), then
// the branch's remote, then origin when there is one. "" when none applies.
func (g *gitTool) defaultRemote(ctx context.Context, action string) string {
	get := func(args ...string) string {
		r := g.run(ctx, action, false, args...)
		if r.IsError {
			return ""
		}
		return strings.TrimSpace(r.Content)
	}
	keys := []string{}
	b := get("symbolic-ref", "--quiet", "--short", "HEAD")
	if b == "" && action == "push" {
		// Detached HEAD: only a configured push default can take a bare push
		// anywhere (with a push refspec); without one, git refuses it.
		return get("config", "--get", "remote.pushDefault")
	}
	if b != "" {
		if action == "push" {
			keys = append(keys, "branch."+b+".pushRemote", "remote.pushDefault")
		}
		keys = append(keys, "branch."+b+".remote")
	}
	for _, k := range keys {
		if v := get("config", "--get", k); v != "" {
			return v
		}
	}
	if get("config", "--get", "remote.origin.url") != "" {
		return "origin"
	}
	return ""
}

func (g *gitTool) initRepo(ctx context.Context, _ Args) Result {
	return g.run(ctx, "init", true, "init")
}

func (g *gitTool) status(ctx context.Context, _ Args) Result {
	return g.run(ctx, "status", false, "status", "--short", "--branch")
}

func (g *gitTool) diff(ctx context.Context, a Args) Result {
	staged := a.Bool("staged")
	p := a.Str("path")
	if p != "" {
		if err := g.checkPathPolicy(p); err != nil {
			return Err(err.Error())
		}
	}

	// checkPathPolicy(p) above only catches a path that IS the secret file
	// itself. An omitted path (whole-repo diff) or "." (which resolves to the
	// repo root DIRECTORY, never matched by the secret-file glob) can still
	// span a tracked secret file among the changed ones, so find the actual
	// changed files first and check each individually before diffing them.
	//
	// -z NUL-delimits the enumerated names instead of newlines, which also
	// leaves them raw and unquoted: git otherwise C-quotes non-ASCII/special
	// filenames in --name-only output, and a quoted name passed back to git
	// as a pathspec is NOT unquoted, silently matching nothing.
	//
	// --no-textconv --no-ext-diff: without them, a workspace's .gitattributes
	// can bind a diff/textconv driver to an arbitrary local command, which
	// plain git diff would execute as a subprocess with no approval gate at
	// all (diff is a read-only action here) — these flags force git to fall
	// back to its own built-in comparison instead of running that command.
	nameArgs := []string{"diff", "--no-textconv", "--no-ext-diff", "--name-only", "-z"}
	if staged {
		nameArgs = append(nameArgs, "--staged")
	}
	if p != "" {
		nameArgs = append(nameArgs, "--", p)
	}
	namesRes := g.output(ctx, "diff", nameArgs...)
	if namesRes.IsError {
		return namesRes
	}

	var allowed []string
	blocked := 0
	if namesRes.Content != "(ok, no output)" { // run()'s sentinel for empty output
		// --name-only output is always repository-root-relative, regardless of
		// the current effective directory (which cmd.Dir uses below for both
		// this call and the real diff). Resolving each name against the repo
		// root into an absolute path — rather than reusing it as-is — keeps
		// the pathspec correct even when a "/cd" has moved cwd into a subdir.
		root, err := g.repoRoot(ctx)
		if err != nil {
			return Err(err.Error())
		}
		// NUL-delimited entries need no trimming (that's the point of -z); a
		// bare TrimSpace here would corrupt a legitimately whitespace-leading
		// filename that git does NOT quote (plain spaces aren't special).
		for _, name := range strings.Split(namesRes.Content, "\x00") {
			if name == "" { // trailing delimiter after the last entry
				continue
			}
			abs := filepath.Join(root, name)
			if err := g.checkPathPolicy(abs); err != nil {
				blocked++
				continue
			}
			allowed = append(allowed, abs)
		}
	}

	if len(allowed) == 0 {
		if blocked > 0 {
			return Ok(strconv.Itoa(blocked) + " file(s) excluded (secrets/credentials); no other changes")
		}
		return Ok("(ok, no output)")
	}

	// --no-textconv/--no-ext-diff: this is a read-only action with no
	// approval gate, but a .gitattributes diff/textconv driver (or an
	// ext-diff command) configured in the local .git/config would otherwise
	// let plain "git diff" execute an arbitrary subprocess to produce the
	// diff content. Suppress both so diff can never run configured commands.
	// This is a second, separate "git diff" invocation from the enumeration
	// above, so it needs its own copy of these action-specific flags.
	args := []string{"diff", "--no-textconv", "--no-ext-diff"}
	if staged {
		args = append(args, "--staged")
	}
	args = append(args, "--")
	// ":(literal)" forces each path to match itself exactly. Without it, a
	// bare path is a pathspec GLOB: a tracked file literally named e.g. "*"
	// would make git match every other file too — including one excluded
	// above as a secret — and leak its content into this "read-only" diff.
	for _, p := range allowed {
		args = append(args, ":(literal)"+p)
	}
	res := g.run(ctx, "diff", false, args...)
	if blocked > 0 && !res.IsError {
		res.Content += "\n…[" + strconv.Itoa(blocked) + " secret/credential file(s) excluded from this diff]"
	}
	return res
}

// checkPathPolicy applies the SAME jail + secret-file checks file.read does to
// a path git is about to read the (possibly historical) content of — git's
// own argv access has no separate confinement, so show/diff would otherwise
// read straight through file.read's restrictions on the identical path.
func (g *gitTool) checkPathPolicy(path string) error {
	abs, err := g.pol.Resolve(path)
	if err != nil {
		return err
	}
	if g.pol.IsSecret(abs) {
		return errors.New("reading " + path + " is blocked (it looks like a secrets/credentials file)")
	}
	return nil
}

// repoRoot returns the repository's absolute top-level directory. It's used
// to resolve --name-only's repo-root-relative output into pathspecs that are
// unambiguous regardless of the current effective directory.
func (g *gitTool) repoRoot(ctx context.Context) (string, error) {
	res := g.output(ctx, "diff", "rev-parse", "--show-toplevel")
	if res.IsError {
		return "", errors.New(res.Content)
	}
	return res.Content, nil
}

func (g *gitTool) log(ctx context.Context, a Args) Result {
	n := a.Int("n", 15)
	if n < 1 {
		n = 15
	}
	return g.run(ctx, "log", false, "log", "--oneline", "-n", strconv.Itoa(n))
}

func (g *gitTool) show(ctx context.Context, a Args) Result {
	ref := a.Str("ref")
	if ref == "" {
		ref = "HEAD"
	}
	if strings.HasPrefix(ref, "-") { // a leading dash would be read as a git flag
		return Err("invalid ref (leading dash): " + ref)
	}
	if path, ok := blobPath(ref); ok {
		// <rev>:<path> blob/tree syntax returns the file's raw content at that
		// revision — --stat has no effect on a blob reference, so this is a
		// direct read of the path's content and must respect the same jail +
		// secret-file checks file.read enforces on the identical path. Unlike
		// an ordinary path, git ALWAYS resolves <path> here against the
		// REPOSITORY ROOT, never cwd or the configured jail — so when the
		// jail is a subdirectory of a larger repo, checking it the way
		// checkPathPolicy does (jail-relative) validates a different file
		// than the one git actually reads.
		if err := g.checkRevPathPolicy(ctx, path); err != nil {
			return Err(err.Error())
		}
	} else if kind := g.output(ctx, "show", "cat-file", "-t", ref); !kind.IsError && strings.TrimSpace(kind.Content) == "blob" {
		// A raw object ID names a file's content with no path to check: a
		// committed .env came back whole (found by review). The <rev>:<path>
		// form goes through the same jail and secret checks file.read applies.
		return Err("show a file as <rev>:<path> (e.g. HEAD:main.go), not by its object ID — the path is what the jail and secret checks need")
	}
	return g.run(ctx, "show", false, "show", "--stat", "--no-textconv", "--no-ext-diff", ref)
}

// blobPath extracts the <path> portion of a git "<rev>:<path>" blob/tree ref,
// including its index-stage variants ":<path>" and ":<n>:<path>" (stage 0-3,
// see gitrevisions(7)). ":0:.env" names the SAME path as "HEAD:.env", but a
// naive split on the first colon reads it as path "0:.env" — which never
// matches the secret-file glob (it isn't ".env") — letting git read the real
// .env blob straight out of the index while the policy check looks at the
// wrong string. Parsed per git's own grammar so the same path is checked
// whichever form selected it.
func blobPath(ref string) (path string, ok bool) {
	if strings.HasPrefix(ref, ":") {
		rest := ref[1:]
		if len(rest) >= 2 && rest[0] >= '0' && rest[0] <= '3' && rest[1] == ':' {
			rest = rest[2:]
		}
		return rest, rest != ""
	}
	_, p, cut := strings.Cut(ref, ":")
	return p, cut && p != ""
}

// checkRevPathPolicy applies the jail + secret-file checks to <path> from a
// "<rev>:<path>" blob/tree ref, resolved against the ACTUAL git repository
// root (not the configured jail) since that's what git itself resolves path
// against. The resulting absolute path is then checked against the jail same
// as any other read, so a path outside the jail (even if inside the repo) is
// rejected.
func (g *gitTool) checkRevPathPolicy(ctx context.Context, path string) error {
	root, err := g.repoRoot(ctx)
	if err != nil {
		return err
	}
	abs, err := g.pol.Resolve(filepath.Join(root, path))
	if err != nil {
		return err
	}
	if g.pol.IsSecret(abs) {
		return errors.New("reading " + path + " is blocked (it looks like a secrets/credentials file)")
	}
	return nil
}

func (g *gitTool) add(ctx context.Context, a Args) Result {
	paths := strings.Fields(a.Str("paths"))
	if len(paths) == 0 {
		return Err("paths is required (space-separated)")
	}
	// Check what would actually be STAGED, not what was typed. This matters now
	// that push exists: a secrets file the policy engine will not let the file
	// tool read can still be committed and published, and "git add ." — by far
	// the most common call — names no secret at all while staging every one of
	// them. --dry-run prints exactly the paths the real add would take, the same
	// enumerate-then-check shape diff already uses.
	dry := append([]string{"add", "--dry-run", "--ignore-missing", "--"}, paths...)
	listed := g.output(ctx, "add", dry...)
	// Fail closed. The list comes through the same output cap the model sees,
	// and a list cut short was checked only up to the cut — the rest was then
	// staged unchecked (found by review). A dry-run that errors checked nothing.
	if listed.IsError {
		return Err("could not check what would be staged, so nothing was: " + listed.Content)
	}
	if strings.HasSuffix(listed.Content, "…[truncated]") {
		return Err("too many files to check for secrets in one go — add them in smaller groups (a directory or a few paths at a time)")
	}
	{
		var blocked []string
		for _, line := range strings.Split(listed.Content, "\n") {
			name, ok := addedPath(line)
			if !ok {
				continue
			}
			root, err := g.repoRoot(ctx)
			if err != nil {
				return Err(err.Error())
			}
			if abs, err := g.pol.Resolve(filepath.Join(root, name)); err != nil || g.pol.IsSecret(abs) {
				blocked = append(blocked, name)
			}
		}
		if len(blocked) > 0 {
			return Err("refusing to stage " + strings.Join(blocked, ", ") +
				" — it looks like a secrets/credentials file, and a staged secret is one commit away from being pushed")
		}
	}
	return g.run(ctx, "add", true, append([]string{"add", "--"}, paths...)...)
}

// addedPath pulls the path out of one "git add --dry-run" line, which reads
// `add 'some/path'` (or `remove 'some/path'`). Anything else is not a staging.
func addedPath(line string) (string, bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(line), "add ")
	if !ok {
		return "", false
	}
	rest = strings.TrimSpace(rest)
	if len(rest) < 2 || rest[0] != '\'' || rest[len(rest)-1] != '\'' {
		return "", false
	}
	return rest[1 : len(rest)-1], true
}

func (g *gitTool) commit(ctx context.Context, a Args) Result {
	// add refuses to stage a secrets file, but commit takes whatever is staged,
	// however it got there — a .env staged with `run git add .env`, or before the
	// session began — one push from published. Check the staged set, the same
	// way, failing closed; and name it in the approval, which otherwise shows
	// only the message.
	// Deletions are left out of the check (--diff-filter=d): committing the
	// removal of a tracked .env is the cleanup, not a leak. The approval still
	// names everything staged.
	listed := g.output(ctx, "commit", "diff", "--cached", "--name-only", "-z")
	check := g.output(ctx, "commit", "diff", "--cached", "--name-only", "--diff-filter=d", "-z")
	for _, r := range []Result{listed, check} {
		if r.IsError {
			return Err("could not check what is staged, so nothing was committed: " + r.Content)
		}
		if strings.HasSuffix(r.Content, "…[truncated]") {
			return Err("too many staged files to check for secrets — commit them in smaller groups")
		}
	}
	root, err := g.repoRoot(ctx)
	if err != nil {
		return Err(err.Error())
	}
	var staged, blocked []string
	names := listed.Content
	if names == "(ok, no output)" { // run()'s sentinel: nothing is staged
		names = ""
	}
	for _, name := range strings.Split(names, "\x00") {
		if name != "" { // names are used exactly as git gives them — a space is part of one
			staged = append(staged, name)
		}
	}
	for _, name := range strings.Split(check.Content, "\x00") {
		if name == "" || name == "(ok, no output)" {
			continue
		}
		if abs, err := g.pol.Resolve(filepath.Join(root, name)); err != nil || g.pol.IsSecret(abs) {
			blocked = append(blocked, name)
		}
	}
	if len(blocked) > 0 {
		return Err("refusing to commit " + strings.Join(blocked, ", ") +
			" — it looks like a secrets/credentials file, and a committed secret is one push from published. Unstage it (git restore --staged) first")
	}
	note := ""
	if len(staged) > 0 {
		shown := staged
		if len(shown) > 10 {
			shown = shown[:10]
		}
		note = "\n  staged: " + strings.Join(shown, ", ")
		if len(staged) > len(shown) {
			note += " … and " + strconv.Itoa(len(staged)-len(shown)) + " more"
		}
	}
	return g.runWith(ctx, "commit", true, defaultRunTimeout, nil, nil, note, "commit", "-m", a.Str("message"))
}

func (g *gitTool) branch(ctx context.Context, a Args) Result {
	if name := a.Str("name"); name != "" {
		if strings.HasPrefix(name, "-") { // a leading dash would be read as a git flag
			return Err("invalid branch name (leading dash): " + name)
		}
		return g.run(ctx, "branch", true, "branch", "--", name)
	}
	return g.run(ctx, "branch", false, "branch")
}

func (g *gitTool) checkout(ctx context.Context, a Args) Result {
	ref := a.Str("ref")
	if strings.HasPrefix(ref, "-") { // e.g. "-f" → "git checkout -f" force-discards changes
		return Err("invalid ref (leading dash): " + ref)
	}
	// NOT "checkout -- ref": everything after "--" is a pathspec, not a
	// revision, so that always failed to switch branches at all (or, worse,
	// if a tracked file happened to share the branch's name, silently
	// discarded that file's uncommitted changes instead). The leading-dash
	// guard above already fully defends against flag injection, so "--"
	// bought no safety here, only breakage.
	return g.run(ctx, "checkout", true, "checkout", ref)
}

func (g *gitTool) run(ctx context.Context, action string, mutating bool, args ...string) Result {
	return g.runWith(ctx, action, mutating, defaultRunTimeout, nil, nil, "", args...)
}

// runWith is run with the knobs the networked actions need: a longer timeout,
// extra environment, and extra global "-c" flags. The flags are deliberately not
// part of the approval text — what the user is asked to approve is the command
// they would have typed, not our hardening.
func (g *gitTool) runWith(ctx context.Context, action string, mutating bool, timeout time.Duration, extraEnv, gitFlags []string, note string, args ...string) Result {
	return g.runGit(ctx, action, mutating, timeout, extraEnv, gitFlags, note, false, args...)
}

// output runs a read-only git command whose output the tool parses rather
// than shows: stdout only. Git writes warnings to stderr (Git for Windows'
// default core.autocrlf adds "LF will be replaced by CRLF" for every LF file),
// and mixed in they became part of the first file name, so diff came back
// empty. When git fails, stderr still says why.
func (g *gitTool) output(ctx context.Context, action string, args ...string) Result {
	return g.runGit(ctx, action, false, defaultRunTimeout, nil, nil, "", true, args...)
}

func (g *gitTool) runGit(ctx context.Context, action string, mutating bool, timeout time.Duration, extraEnv, gitFlags []string, note string, stdoutOnly bool, args ...string) Result {
	if mutating {
		if ok, gone := Ask(ctx, g.ap, "git", "git "+strings.Join(args, " ")+note); !ok {
			if gone != "" {
				return Err(gone)
			}
			return Err("git " + action + " denied by user")
		}
	}
	dir, err := g.pol.Resolve(".")
	if err != nil {
		return Err(err.Error())
	}

	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// -c core.fsmonitor=: applied to EVERY action, mutating or not. A
	// workspace's local .git/config can bind core.fsmonitor to an arbitrary
	// executable (a legitimate perf feature for large repos) that git would
	// otherwise invoke as a subprocess on actions like status/diff that
	// consult it — with no approval gate, since those are read-only. The
	// override is a harmless no-op for actions that never consult fsmonitor
	// (log, show, add, commit, branch, checkout, init), so it's applied here
	// once for all of them rather than requiring each action to remember it.
	// It must precede the subcommand (git -c is a global option, unlike
	// diff's --no-textconv/--no-ext-diff, which are the diff subcommand's own
	// flags and stay action-specific since they'd be invalid on e.g. commit).
	gitArgs := append(append([]string{"-c", "core.fsmonitor="}, gitFlags...), args...)
	name := "git"
	if g.wrap != nil {
		name, gitArgs = g.wrap(name, gitArgs)
	}
	cmd := exec.CommandContext(cctx, name, gitArgs...)
	cmd.Dir = dir
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	// Kill the WHOLE process group on timeout/cancel, and bound Wait so a
	// hook, pager, or external diff/merge tool that outlives git itself (and
	// keeps holding the shared stdout/stderr pipe) can't hang this call past
	// its timeout — the same class of wedge the run tool already guards
	// against (internal/procgroup).
	procgroup.Set(cmd)
	out := textutil.NewBoundedWriter(g.maxOut)
	cmd.Stdout, cmd.Stderr = out, out
	var stderr *textutil.BoundedWriter
	if stdoutOnly {
		stderr = textutil.NewBoundedWriter(g.maxOut)
		cmd.Stderr = stderr
	}
	runErr := cmd.Run()

	body := strings.TrimRight(out.String(), "\n")
	if out.Truncated {
		body += "\n…[truncated]"
	}

	if runErr != nil {
		var ee *exec.ExitError
		switch {
		case errors.Is(runErr, exec.ErrWaitDelay):
			// git itself exited fine; we just stopped waiting on a lingering
			// child (hook/pager) still holding the output pipe. What we
			// captured is git's complete output — treat it as success.
			runErr = nil
		case cctx.Err() == context.DeadlineExceeded:
			return Err("git " + action + " timed out")
		case errors.As(runErr, &ee):
			if stderr != nil && strings.TrimSpace(stderr.String()) != "" {
				body = strings.TrimRight(stderr.String(), "\n")
				if stderr.Truncated {
					body += "\n…[truncated]"
				}
			}
			if body == "" {
				body = runErr.Error()
			}
			return Result{Content: "git " + action + " failed:\n" + body, IsError: true}
		default:
			return Fail("git", action, "could not run git (is it installed?): "+runErr.Error(), runErr)
		}
	}
	if body == "" {
		body = "(ok, no output)"
	}
	return Ok(body)
}
