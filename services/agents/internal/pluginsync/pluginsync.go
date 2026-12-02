// Package pluginsync keeps the git checkouts that profiles load as Claude Code
// plugins (profile plugin_dir) current with their upstream branch.
//
// A plugin_dir must be a checkout used only as the plugin, never a repo that
// agents edit: auto mode treats edits inside the loaded plugin as edits to
// the agent's own plugin and blocks them. Such a dedicated clone goes stale
// unless something pulls it, so agentd fast-forwards it on a timer. It never
// discards anything: a dirty, diverged or ahead checkout is reported and left
// alone.
package pluginsync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dokipen/claude-cadence/services/agents/internal/config"
)

// Status is the outcome of one sync attempt for a checkout.
type Status string

const (
	StatusUpdated    Status = "updated"     // fast-forwarded to upstream
	StatusCurrent    Status = "current"     // already at upstream
	StatusNotGit     Status = "not-git"     // plugin_dir is not in a git checkout; nothing to do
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

// DefaultTimeout bounds each git command a sync runs.
const DefaultTimeout = 2 * time.Minute

// Dirs returns the distinct plugin_dir values of profiles that are safe to
// update, sorted, and separately those that lie inside rootDir/repos (where
// agentd clones the repos agents work in, and their worktrees), mapped to the
// names of the profiles that use them. Those must not be loaded as a plugin
// and are never updated. Paths are compared after resolving symlinks.
func Dirs(profiles map[string]config.Profile, rootDir string) (safe []string, inRepos map[string][]string) {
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
		if rootDir != "" && isWithin(dir, filepath.Join(rootDir, "repos")) {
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

// resolve returns p made absolute and with symlinks resolved; when the path
// cannot be resolved (it does not exist yet) the cleaned absolute path.
func resolve(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

// isWithin reports whether path is parent or lies below it.
func isWithin(path, parent string) bool {
	rel, err := filepath.Rel(resolve(parent), resolve(path))
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// Syncer fast-forwards plugin checkouts on a timer.
type Syncer struct {
	dirs     []string
	interval time.Duration
	timeout  time.Duration
	stripEnv map[string]bool

	mu   sync.Mutex
	last map[string]string // dir -> last reported problem ("" = none)

	ctx    context.Context // cancelled by Stop, which aborts running git commands
	cancel context.CancelFunc
	doneCh chan struct{}
}

// New returns a Syncer for dirs that runs every interval. stripEnv names
// environment variables (agentd's own credentials) that git must not inherit.
func New(dirs []string, interval time.Duration, stripEnv []string) *Syncer {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Syncer{
		dirs:     dirs,
		interval: interval,
		timeout:  DefaultTimeout,
		stripEnv: map[string]bool{},
		last:     map[string]string{},
		ctx:      ctx,
		cancel:   cancel,
		doneCh:   make(chan struct{}),
	}
	for _, n := range stripEnv {
		if n != "" {
			s.stripEnv[n] = true
		}
	}
	return s
}

// Start runs a sync pass immediately and then every interval until Stop.
func (s *Syncer) Start() {
	go s.run()
}

// Stop ends the loop, aborting any git command in flight, and waits for it
// to exit. Safe to call more than once, but only after Start.
func (s *Syncer) Stop() {
	s.cancel()
	<-s.doneCh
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
		if s.ctx.Err() != nil {
			return // aborted by Stop; not a problem with the checkout
		}
		s.report(dir, r)
	}
}

// report logs r. Problems are logged at warn once each time they change, so
// a checkout that stays dirty does not repeat the warning every interval.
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
		key := string(r.Status)
		if prev != key {
			slog.Debug("plugin_dir is not a git checkout; not updating it", "plugin_dir", dir)
		}
		s.last[dir] = key
	default:
		key := string(r.Status) + "\x00" + r.Detail
		if prev != key {
			slog.Warn("plugin checkout NOT updated; leads keep running its current skills until it is fixed by hand",
				"plugin_dir", dir, "status", string(r.Status), "detail", r.Detail, "hint", hint(r.Status, dir))
		}
		s.last[dir] = key
	}
}

func hint(st Status, dir string) string {
	switch st {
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
	out, err := s.git(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		if strings.Contains(out, "not a git repository") {
			return Result{Status: StatusNotGit}
		}
		return Result{Status: StatusError, Detail: "rev-parse: " + describe(out, err)}
	}

	out, err = s.git(dir, "status", "--porcelain", "--untracked-files=no")
	if err != nil {
		return Result{Status: StatusError, Detail: "status: " + describe(out, err)}
	}
	if strings.TrimSpace(out) != "" {
		return Result{Status: StatusDirty, Detail: "uncommitted changes to tracked files: " + firstLines(out, 5)}
	}

	if out, err = s.git(dir, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}"); err != nil {
		branch, _ := s.git(dir, "rev-parse", "--abbrev-ref", "HEAD")
		branch = strings.TrimSpace(branch)
		if branch == "HEAD" || branch == "" {
			return Result{Status: StatusNoUpstream, Detail: "HEAD is detached"}
		}
		return Result{Status: StatusNoUpstream, Detail: fmt.Sprintf("branch %s has no upstream", branch)}
	}
	upstream := strings.TrimSpace(out)

	if out, err = s.git(dir, "fetch", "--quiet"); err != nil {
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

	if out, err = s.git(dir, "merge", "--ff-only", "--quiet", "@{u}"); err != nil {
		return Result{Status: StatusError, Detail: "fast-forward: " + describe(out, err)}
	}
	return Result{Status: StatusUpdated, From: short(head), To: short(up)}
}

func (s *Syncer) rev(dir, ref string) (string, error) {
	out, err := s.git(dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("rev-parse %s: %s", ref, describe(out, err))
	}
	return strings.TrimSpace(out), nil
}

// isAncestor reports whether a is an ancestor of b (git merge-base exits 1
// for "no"; any other failure is an error).
func (s *Syncer) isAncestor(dir, a, b string) (bool, error) {
	out, err := s.git(dir, "merge-base", "--is-ancestor", a, b)
	if err == nil {
		return true, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("merge-base %s %s: %s", a, b, describe(out, err))
}

// git runs git in dir with a timeout and returns its combined output. Hooks
// and fsmonitor are disabled, prompts fail instead of waiting, and agentd's
// own credential env vars are not passed on.
func (s *Syncer) git(dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(s.ctx, s.timeout)
	defer cancel()
	full := append([]string{"-C", dir, "-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false"}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Env = s.env()
	out, err := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		return string(out), fmt.Errorf("timed out after %s", s.timeout)
	}
	return string(out), err
}

func (s *Syncer) env() []string {
	environ := os.Environ()
	out := make([]string, 0, len(environ)+1)
	for _, e := range environ {
		k, _, _ := strings.Cut(e, "=")
		if s.stripEnv[k] || k == "GIT_TERMINAL_PROMPT" {
			continue
		}
		out = append(out, e)
	}
	return append(out, "GIT_TERMINAL_PROMPT=0")
}

func describe(out string, err error) string {
	out = strings.TrimSpace(out)
	if out == "" {
		return err.Error()
	}
	return fmt.Sprintf("%v: %s", err, firstLines(out, 3))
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
