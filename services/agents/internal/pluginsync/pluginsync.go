// Package pluginsync keeps the git checkouts that profiles load as Claude Code
// plugins (profile plugin_dir) current with their upstream branch.
//
// A plugin_dir must be a checkout used only as the plugin, never a repo that
// agents edit: auto mode treats edits inside the loaded plugin as edits to
// the agent's own plugin and blocks them. Such a dedicated clone goes stale
// unless something pulls it, so agentd fast-forwards it on a timer. It never
// discards anything: a dirty, diverged or ahead checkout is reported and left
// alone.
//
// agentd runs these git commands outside any session sandbox, so it refuses
// checkouts whose local git config or attributes could make git run programs
// (filters, credential helpers, ssh commands, includes), disables hooks,
// fsmonitor, auto gc and the ext:: transport, and gives git an allowlisted
// environment.
package pluginsync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/dokipen/claude-cadence/services/agents/internal/config"
)

// Status is the outcome of one sync attempt for a checkout.
type Status string

const (
	StatusUpdated    Status = "updated"     // fast-forwarded to upstream
	StatusCurrent    Status = "current"     // already at upstream
	StatusNotGit     Status = "not-git"     // plugin_dir is not in a git checkout; nothing to do
	StatusUnsafe     Status = "unsafe"      // not a dedicated plugin clone agentd may run git in; not updated
	StatusDirty      Status = "dirty"       // tracked files have local changes; not updated
	StatusNoUpstream Status = "no-upstream" // detached HEAD or branch without upstream; not updated
	StatusAhead      Status = "ahead"       // local commits not on upstream; not updated
	StatusDiverged   Status = "diverged"    // local and upstream both have new commits; not updated
	StatusError      Status = "error"       // a git command failed (fetch, merge, ...)
)

// Result describes one sync attempt.
type Result struct {
	Status Status
	From   string // HEAD before (StatusUpdated)
	To     string // HEAD after (StatusUpdated)
	Detail string // human-readable reason for any status that is not updated/current
}

const (
	// DefaultTimeout bounds each git command a sync runs.
	DefaultTimeout = 2 * time.Minute
	// waitDelay bounds how long a killed git's children may hold its output
	// pipes open before Wait gives up on them.
	waitDelay = 5 * time.Second
	// mergeTimeout bounds the fast-forward, which Stop does not cancel.
	mergeTimeout = 30 * time.Second
	// maxDetail caps git output quoted in logs.
	maxDetail = 500
)

// gitOverrides are -c settings for every git command: no hooks, no
// fsmonitor, no ext:: transport, no auto gc/maintenance (which would outlive
// the command), no submodule recursion.
var gitOverrides = []string{
	"-c", "core.hooksPath=" + os.DevNull,
	"-c", "core.fsmonitor=false",
	"-c", "protocol.ext.allow=never",
	"-c", "gc.auto=0",
	"-c", "maintenance.auto=false",
	"-c", "fetch.recurseSubmodules=no",
	"-c", "submodule.recurse=false",
}

// envAllow are the environment variables git inherits from agentd. Anything
// else (agentd's tokens, GIT_* overrides, askpass programs) is dropped.
var envAllow = map[string]bool{
	"PATH": true, "HOME": true, "USER": true, "LOGNAME": true, "TMPDIR": true,
	"SSH_AUTH_SOCK": true,
	"HTTP_PROXY":    true, "HTTPS_PROXY": true, "NO_PROXY": true, "ALL_PROXY": true,
	"http_proxy": true, "https_proxy": true, "no_proxy": true, "all_proxy": true,
}

// localConfigAllow matches the keys of a checkout's local git config that
// cannot make git run a program. A plain clone only has these; a checkout
// with any other key is refused rather than run.
var localConfigAllow = regexp.MustCompile(`^(` +
	`core\.(repositoryformatversion|filemode|bare|logallrefupdates|ignorecase|precomposeunicode|symlinks)` +
	`|extensions\.objectformat` +
	`|remote\..+\.(url|fetch|tagopt|prune)` +
	`|branch\..+\.(remote|merge|rebase)` +
	`|pull\.(rebase|ff)` +
	`|fetch\.prune` +
	`)$`)

// Dirs returns the distinct plugin_dir values of profiles, sorted, except
// those inside reposDir (root_dir/repos, where agentd clones the repos
// agents work in, and their worktrees). Those are returned separately,
// mapped to the names of the profiles that use them: they must not be loaded
// as a plugin and are never updated. reposDir "" disables that check.
func Dirs(profiles map[string]config.Profile, reposDir string) (safe []string, inRepos map[string][]string) {
	inRepos = map[string][]string{}
	seen := map[string]bool{}
	names := make([]string, 0, len(profiles))
	for name := range profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		dir := profiles[name].PluginDir
		if dir == "" {
			continue
		}
		if reposDir != "" && IsWithin(dir, reposDir) {
			inRepos[dir] = append(inRepos[dir], name)
			continue
		}
		if !seen[dir] {
			seen[dir] = true
			safe = append(safe, dir)
		}
	}
	sort.Strings(safe)
	return safe, inRepos
}

// resolve returns p made absolute with symlinks resolved. When p does not
// exist, its deepest existing ancestor is resolved and the rest appended.
func resolve(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	p = filepath.Clean(p)
	rest := ""
	for {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(r, rest)
		}
		parent := filepath.Dir(p)
		if parent == p {
			return filepath.Join(p, rest)
		}
		rest = filepath.Join(filepath.Base(p), rest)
		p = parent
	}
}

// IsWithin reports whether path is parent or lies below it. Both are
// resolved first; a path component matches parent if it is the same file or
// has the same name ignoring case (case-insensitive file systems), which
// errs toward "within".
func IsWithin(path, parent string) bool {
	rp, pp := resolve(path), resolve(parent)
	pi, perr := os.Stat(pp)
	for p := rp; ; p = filepath.Dir(p) {
		if strings.EqualFold(p, pp) {
			return true
		}
		if perr == nil {
			if fi, err := os.Stat(p); err == nil && os.SameFile(fi, pi) {
				return true
			}
		}
		if filepath.Dir(p) == p {
			return false
		}
	}
}

// Syncer fast-forwards plugin checkouts on a timer.
type Syncer struct {
	dirs     []string
	reposDir string
	interval time.Duration
	timeout  time.Duration

	mu   sync.Mutex
	last map[string]string // dir -> key of the last reported problem ("" = none)

	ctx     context.Context // cancelled by Stop
	cancel  context.CancelFunc
	started atomic.Bool
	doneCh  chan struct{}
}

// New returns a Syncer for dirs that runs every interval. A dir that turns
// out to be inside reposDir (root_dir/repos; "" disables the check) when a
// sync runs is refused.
func New(dirs []string, reposDir string, interval time.Duration) *Syncer {
	ctx, cancel := context.WithCancel(context.Background())
	return &Syncer{
		dirs:     dirs,
		reposDir: reposDir,
		interval: interval,
		timeout:  DefaultTimeout,
		last:     map[string]string{},
		ctx:      ctx,
		cancel:   cancel,
		doneCh:   make(chan struct{}),
	}
}

// Start runs a sync pass immediately and then every interval until Stop.
func (s *Syncer) Start() {
	if s.started.CompareAndSwap(false, true) {
		go s.run()
	}
}

// Stop ends the loop and waits for it to exit. A fetch in flight is
// aborted; a fast-forward in flight is allowed to finish, so the work tree
// is never left half updated. Safe to call more than once, and without Start.
func (s *Syncer) Stop() {
	s.cancel()
	if s.started.Load() {
		<-s.doneCh
	}
}

func (s *Syncer) run() {
	defer close(s.doneCh)
	s.SyncAll()
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.SyncAll()
		}
	}
}

// SyncAll syncs every directory once and logs the outcome.
func (s *Syncer) SyncAll() {
	for _, dir := range s.dirs {
		if s.ctx.Err() != nil {
			return
		}
		r := s.Sync(dir)
		if s.ctx.Err() != nil && r.Status == StatusError {
			return // aborted by Stop; not a problem with the checkout
		}
		s.report(dir, r)
	}
}

// problemKey identifies a problem for log dedupe. It leaves out details that
// change while the problem stays the same (commit ids, file lists), so a
// diverged checkout whose upstream keeps moving is not reported again.
func problemKey(r Result) string {
	switch r.Status {
	case StatusError:
		step, _, _ := strings.Cut(r.Detail, ":")
		return string(r.Status) + "\x00" + step
	case StatusUnsafe:
		return string(r.Status) + "\x00" + r.Detail
	default:
		return string(r.Status)
	}
}

// report logs r. A problem is logged at warn when it first appears or
// changes, not on every interval it persists.
func (s *Syncer) report(dir string, r Result) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.last[dir]
	switch r.Status {
	case StatusUpdated:
		slog.Info("plugin checkout fast-forwarded", "plugin_dir", dir, "from", r.From, "to", r.To)
		s.last[dir] = ""
	case StatusCurrent:
		if prev != "" {
			slog.Info("plugin checkout is up to date again", "plugin_dir", dir)
		}
		s.last[dir] = ""
	case StatusNotGit:
		key := problemKey(r)
		if prev != key {
			slog.Debug("plugin_dir is not a git checkout; not updating it", "plugin_dir", dir)
		}
		s.last[dir] = key
	default:
		key := problemKey(r)
		if prev != key {
			slog.Warn("plugin checkout NOT updated; sessions keep loading its current skills until it is fixed by hand",
				"plugin_dir", dir, "status", string(r.Status), "detail", r.Detail, "hint", hint(r.Status, dir))
		}
		s.last[dir] = key
	}
}

func hint(st Status, dir string) string {
	switch st {
	case StatusUnsafe:
		return "point plugin_dir at a plain clone of the plugin repo used only as the plugin (see the agent-service skill)"
	case StatusDirty:
		return fmt.Sprintf("commit, stash or discard the local changes in %s; agentd never discards them", dir)
	case StatusNoUpstream:
		return fmt.Sprintf("check out the default branch with an upstream in %s (git -C %s switch main)", dir, dir)
	case StatusAhead, StatusDiverged:
		return fmt.Sprintf("the checkout has commits its upstream lacks; if they are not needed run git -C %s reset --hard @{u}", dir)
	default:
		return "see detail; agentd retries every interval"
	}
}

// Sync brings one checkout up to date with its upstream if that is a pure
// fast-forward, and otherwise reports why it did not.
func (s *Syncer) Sync(dir string) Result {
	if s.reposDir != "" && IsWithin(dir, s.reposDir) {
		return Result{Status: StatusUnsafe, Detail: "plugin_dir is inside root_dir/repos, where agents work"}
	}

	out, err := s.git(s.ctx, dir, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-dir", "--git-common-dir")
	if err != nil {
		if strings.Contains(out, "not a git repository") {
			return Result{Status: StatusNotGit}
		}
		return Result{Status: StatusError, Detail: "rev-parse: " + describe(out, err)}
	}
	gitDir, r, ok := s.checkDedicated(dir, out)
	if !ok {
		return r
	}

	out, err = s.git(s.ctx, dir, "status", "--porcelain", "--untracked-files=no", "--ignore-submodules=all")
	if err != nil {
		return Result{Status: StatusError, Detail: "status: " + describe(out, err)}
	}
	if strings.TrimSpace(out) != "" {
		return Result{Status: StatusDirty, Detail: "uncommitted changes to tracked files: " + firstLines(out, 5)}
	}

	if out, err = s.git(s.ctx, dir, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}"); err != nil {
		branch, _ := s.git(s.ctx, dir, "rev-parse", "--abbrev-ref", "HEAD")
		branch = strings.TrimSpace(branch)
		if branch == "HEAD" || branch == "" {
			return Result{Status: StatusNoUpstream, Detail: "HEAD is detached"}
		}
		return Result{Status: StatusNoUpstream, Detail: fmt.Sprintf("branch %s has no upstream", branch)}
	}
	upstream := strings.TrimSpace(out)

	// Re-check right before the commands that can run helpers or filters, so
	// a config written after the first check is caught (it narrows, but
	// cannot close, the window for a writer racing agentd).
	if r, ok := s.checkConfig(dir, gitDir); !ok {
		return r
	}
	if out, err = s.git(s.ctx, dir, "fetch", "--quiet", "--no-recurse-submodules"); err != nil {
		return Result{Status: StatusError, Detail: "fetch: " + describe(out, err)}
	}

	head, err := s.rev(dir, "HEAD")
	if err != nil {
		return Result{Status: StatusError, Detail: err.Error()}
	}
	up, err := s.rev(dir, "@{u}")
	if err != nil {
		return Result{Status: StatusError, Detail: err.Error()}
	}
	if head == up {
		return Result{Status: StatusCurrent}
	}

	behind, err := s.isAncestor(dir, "HEAD", "@{u}")
	if err != nil {
		return Result{Status: StatusError, Detail: err.Error()}
	}
	if !behind {
		ahead, err := s.isAncestor(dir, "@{u}", "HEAD")
		if err != nil {
			return Result{Status: StatusError, Detail: err.Error()}
		}
		if ahead {
			return Result{Status: StatusAhead, Detail: fmt.Sprintf("HEAD %s has commits not on %s %s", short(head), upstream, short(up))}
		}
		return Result{Status: StatusDiverged, Detail: fmt.Sprintf("HEAD %s and %s %s have diverged", short(head), upstream, short(up))}
	}

	if r, ok := s.checkConfig(dir, gitDir); !ok {
		return r
	}
	// Not cancelled by Stop: killing a merge midway could leave index.lock
	// or a half-updated work tree. A fast-forward takes milliseconds, so it
	// gets a short timeout of its own and cannot stall shutdown for long.
	mctx, mcancel := context.WithTimeout(context.Background(), mergeTimeout)
	defer mcancel()
	if out, err = s.git(mctx, dir, "merge", "--ff-only", "--quiet", "@{u}"); err != nil {
		return Result{Status: StatusError, Detail: "fast-forward: " + describe(out, err)}
	}
	return Result{Status: StatusUpdated, From: short(head), To: short(up)}
}

// checkDedicated refuses checkouts agentd should not run git in: plugin_dir
// is not the checkout's root (git would update an enclosing repo), it is a
// linked worktree (of a repo agents may work in), or its local config or
// attributes could make git run a program. revParse is the output of
// rev-parse --path-format=absolute --show-toplevel --git-dir --git-common-dir
// (git 2.31+).
// On success it returns the checkout's git dir.
func (s *Syncer) checkDedicated(dir, revParse string) (string, Result, bool) {
	lines := strings.Split(strings.TrimSpace(revParse), "\n")
	if len(lines) != 3 {
		return "", Result{Status: StatusError, Detail: "rev-parse: unexpected output (agentd needs git 2.31 or newer): " + firstLines(revParse, 4)}, false
	}
	top, gitDir, common := lines[0], lines[1], lines[2]
	if !sameDir(top, dir) {
		return "", Result{Status: StatusUnsafe, Detail: fmt.Sprintf("plugin_dir is a subdirectory of the git checkout %s; agentd only updates a checkout whose root is plugin_dir", top)}, false
	}
	if !sameDir(common, gitDir) {
		return "", Result{Status: StatusUnsafe, Detail: fmt.Sprintf("plugin_dir is a linked worktree of %s; use a dedicated clone", filepath.Dir(resolve(common)))}, false
	}
	if s.reposDir != "" && IsWithin(gitDir, s.reposDir) {
		return "", Result{Status: StatusUnsafe, Detail: "plugin_dir's git dir is inside root_dir/repos, where agents work"}, false
	}
	r, ok := s.checkConfig(dir, gitDir)
	return gitDir, r, ok
}

// sameDir reports whether a and b name the same directory (same file, or the
// same resolved path).
func sameDir(a, b string) bool {
	ai, aerr := os.Stat(a)
	bi, berr := os.Stat(b)
	if aerr == nil && berr == nil {
		return os.SameFile(ai, bi)
	}
	return resolve(a) == resolve(b)
}

// checkConfig refuses a checkout whose attributes or local git config could
// make git run a program.
func (s *Syncer) checkConfig(dir, gitDir string) (Result, bool) {
	if _, err := os.Lstat(filepath.Join(gitDir, "info", "attributes")); err == nil {
		return Result{Status: StatusUnsafe, Detail: ".git/info/attributes exists (it can enable filter programs)"}, false
	}
	out, err := s.git(s.ctx, dir, "config", "--local", "--null", "--list")
	if err != nil {
		return Result{Status: StatusError, Detail: "config: " + describe(out, err)}, false
	}
	var bad []string
	for _, entry := range strings.Split(out, "\x00") {
		key, _, _ := strings.Cut(entry, "\n")
		if key != "" && !localConfigAllow.MatchString(strings.ToLower(key)) {
			bad = append(bad, key)
		}
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		return Result{Status: StatusUnsafe, Detail: "local git config has keys agentd does not run git with: " + strings.Join(bad, ", ")}, false
	}
	return Result{}, true
}

func (s *Syncer) rev(dir, ref string) (string, error) {
	out, err := s.git(s.ctx, dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("rev-parse %s: %s", ref, describe(out, err))
	}
	return strings.TrimSpace(out), nil
}

// isAncestor reports whether a is an ancestor of b (git merge-base exits 1
// for "no"; any other failure is an error).
func (s *Syncer) isAncestor(dir, a, b string) (bool, error) {
	out, err := s.git(s.ctx, dir, "merge-base", "--is-ancestor", a, b)
	if err == nil {
		return true, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("merge-base %s %s: %s", a, b, describe(out, err))
}

// git runs git in dir with gitOverrides, an allowlisted environment and a
// timeout, in its own process group so a timeout or cancel kills its
// children (ssh, helpers) too. Returns the combined output.
func (s *Syncer) git(parent context.Context, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, s.timeout)
	defer cancel()
	full := append(append([]string{"-C", dir}, gitOverrides...), args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Env = gitEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone // the group already exited
		}
		return err
	}
	cmd.WaitDelay = waitDelay
	out, err := cmd.CombinedOutput()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return string(out), fmt.Errorf("timed out after %s", s.timeout)
	}
	return string(out), err
}

// gitEnv is agentd's environment reduced to envAllow, plus settings that
// make git fail instead of prompting and print untranslated messages.
func gitEnv() []string {
	var out []string
	for _, e := range os.Environ() {
		k, _, _ := strings.Cut(e, "=")
		if envAllow[k] {
			out = append(out, e)
		}
	}
	return append(out,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ALLOW_PROTOCOL=file:git:ssh:https",
		"LC_ALL=C",
	)
}

var (
	// urlUserinfo matches credentials embedded in a URL (scheme://user:pw@).
	urlUserinfo = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)[^/@\s]+@`)
	// scpUserinfo matches a password or token in an scp-style address
	// (user:token@host:path).
	scpUserinfo = regexp.MustCompile(`(^|[\s'"])[^\s'"/@:]+:[^\s'"/@]+@([^\s'"/@:]+:)`)
)

func describe(out string, err error) string {
	out = strings.TrimSpace(out)
	msg := err.Error()
	if out != "" {
		msg = fmt.Sprintf("%v: %s", err, firstLines(out, 3))
	}
	msg = urlUserinfo.ReplaceAllString(msg, "${1}***@")
	msg = scpUserinfo.ReplaceAllString(msg, "${1}***@${2}")
	if len(msg) > maxDetail {
		cut := maxDetail
		for cut > 0 && !utf8.RuneStart(msg[cut]) {
			cut--
		}
		msg = msg[:cut] + "..."
	}
	return msg
}

func firstLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = append(lines[:n], "...")
	}
	return strings.Join(lines, "; ")
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
