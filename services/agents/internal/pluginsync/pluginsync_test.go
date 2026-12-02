package pluginsync

import (
	"bytes"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/dokipen/claude-cadence/services/agents/internal/config"
)

// gitEnv isolates test git commands from the user's git config.
func gitEnv(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "test")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "test")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.com")
}

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func commit(t *testing.T, dir, file, content string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	run(t, dir, "add", file)
	run(t, dir, "commit", "-q", "-m", file+" "+content)
	return run(t, dir, "rev-parse", "HEAD")
}

// setup returns an upstream work repo (pushes to a bare origin) and a clone
// of origin standing in for the plugin checkout. Both start at one commit.
func setup(t *testing.T) (upstream, plugin string) {
	t.Helper()
	gitEnv(t)
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	upstream = filepath.Join(root, "upstream")
	plugin = filepath.Join(root, "plugin")
	run(t, root, "init", "-q", "--bare", "-b", "main", origin)
	run(t, root, "init", "-q", "-b", "main", upstream)
	commit(t, upstream, "SKILL.md", "v1")
	run(t, upstream, "remote", "add", "origin", origin)
	run(t, upstream, "push", "-q", "-u", "origin", "main")
	run(t, root, "clone", "-q", origin, plugin)
	return upstream, plugin
}

func newSyncer(dirs ...string) *Syncer {
	return New(dirs, time.Hour, nil)
}

func TestSyncFastForwardsWhenBehind(t *testing.T) {
	upstream, plugin := setup(t)
	before := run(t, plugin, "rev-parse", "HEAD")
	want := commit(t, upstream, "SKILL.md", "v2")
	run(t, upstream, "push", "-q")

	r := newSyncer(plugin).Sync(plugin)
	if r.Status != StatusUpdated {
		t.Fatalf("status = %s (%s), want updated", r.Status, r.Detail)
	}
	if got := run(t, plugin, "rev-parse", "HEAD"); got != want {
		t.Fatalf("HEAD = %s, want %s", got, want)
	}
	if r.From != short(before) || r.To != short(want) {
		t.Fatalf("from/to = %s/%s, want %s/%s", r.From, r.To, short(before), short(want))
	}
	if b, _ := os.ReadFile(filepath.Join(plugin, "SKILL.md")); string(b) != "v2" {
		t.Fatalf("SKILL.md = %q, want v2", b)
	}
}

func TestSyncCurrent(t *testing.T) {
	_, plugin := setup(t)
	if r := newSyncer(plugin).Sync(plugin); r.Status != StatusCurrent {
		t.Fatalf("status = %s (%s), want current", r.Status, r.Detail)
	}
}

func TestSyncDirtyIsReportedAndLeftAlone(t *testing.T) {
	upstream, plugin := setup(t)
	before := run(t, plugin, "rev-parse", "HEAD")
	commit(t, upstream, "SKILL.md", "v2")
	run(t, upstream, "push", "-q")
	if err := os.WriteFile(filepath.Join(plugin, "SKILL.md"), []byte("local edit"), 0o644); err != nil {
		t.Fatal(err)
	}

	r := newSyncer(plugin).Sync(plugin)
	if r.Status != StatusDirty || !strings.Contains(r.Detail, "SKILL.md") {
		t.Fatalf("got %s (%s), want dirty naming SKILL.md", r.Status, r.Detail)
	}
	if got := run(t, plugin, "rev-parse", "HEAD"); got != before {
		t.Fatalf("HEAD moved to %s", got)
	}
	if b, _ := os.ReadFile(filepath.Join(plugin, "SKILL.md")); string(b) != "local edit" {
		t.Fatalf("local edit lost: %q", b)
	}
}

func TestSyncUntrackedFilesDoNotBlock(t *testing.T) {
	upstream, plugin := setup(t)
	commit(t, upstream, "SKILL.md", "v2")
	run(t, upstream, "push", "-q")
	if err := os.WriteFile(filepath.Join(plugin, "notes.swp"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if r := newSyncer(plugin).Sync(plugin); r.Status != StatusUpdated {
		t.Fatalf("status = %s (%s), want updated", r.Status, r.Detail)
	}
}

func TestSyncDivergedIsReportedNotReset(t *testing.T) {
	upstream, plugin := setup(t)
	commit(t, upstream, "SKILL.md", "v2")
	run(t, upstream, "push", "-q")
	local := commit(t, plugin, "LOCAL.md", "mine")

	r := newSyncer(plugin).Sync(plugin)
	if r.Status != StatusDiverged {
		t.Fatalf("status = %s (%s), want diverged", r.Status, r.Detail)
	}
	if got := run(t, plugin, "rev-parse", "HEAD"); got != local {
		t.Fatalf("HEAD moved to %s, want %s", got, local)
	}
}

func TestSyncAheadIsReported(t *testing.T) {
	_, plugin := setup(t)
	local := commit(t, plugin, "LOCAL.md", "mine")
	r := newSyncer(plugin).Sync(plugin)
	if r.Status != StatusAhead {
		t.Fatalf("status = %s (%s), want ahead", r.Status, r.Detail)
	}
	if got := run(t, plugin, "rev-parse", "HEAD"); got != local {
		t.Fatalf("HEAD moved to %s", got)
	}
}

func TestSyncDetachedHead(t *testing.T) {
	_, plugin := setup(t)
	run(t, plugin, "checkout", "-q", "--detach")
	r := newSyncer(plugin).Sync(plugin)
	if r.Status != StatusNoUpstream || !strings.Contains(r.Detail, "detached") {
		t.Fatalf("got %s (%s), want no-upstream/detached", r.Status, r.Detail)
	}
}

func TestSyncBranchWithoutUpstream(t *testing.T) {
	_, plugin := setup(t)
	run(t, plugin, "checkout", "-q", "-b", "local-only")
	r := newSyncer(plugin).Sync(plugin)
	if r.Status != StatusNoUpstream || !strings.Contains(r.Detail, "local-only") {
		t.Fatalf("got %s (%s), want no-upstream naming the branch", r.Status, r.Detail)
	}
}

func TestSyncNotGit(t *testing.T) {
	gitEnv(t)
	dir := t.TempDir()
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(dir))
	if r := newSyncer(dir).Sync(dir); r.Status != StatusNotGit {
		t.Fatalf("status = %s (%s), want not-git", r.Status, r.Detail)
	}
}

func TestSyncFetchFailureIsError(t *testing.T) {
	_, plugin := setup(t)
	run(t, plugin, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "missing.git"))
	r := newSyncer(plugin).Sync(plugin)
	if r.Status != StatusError || !strings.HasPrefix(r.Detail, "fetch:") {
		t.Fatalf("got %s (%s), want error from fetch", r.Status, r.Detail)
	}
}

func TestSyncDoesNotRunHooks(t *testing.T) {
	upstream, plugin := setup(t)
	commit(t, upstream, "SKILL.md", "v2")
	run(t, upstream, "push", "-q")
	marker := filepath.Join(t.TempDir(), "hook-ran")
	hook := filepath.Join(plugin, ".git", "hooks", "post-merge")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if r := newSyncer(plugin).Sync(plugin); r.Status != StatusUpdated {
		t.Fatalf("status = %s (%s), want updated", r.Status, r.Detail)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("post-merge hook ran")
	}
}

func TestEnvStripsCredentialsAndDisablesPrompts(t *testing.T) {
	t.Setenv("AGENTD_SECRET_TOKEN", "s3cret")
	t.Setenv("GIT_TERMINAL_PROMPT", "1")
	s := New(nil, time.Hour, []string{"AGENTD_SECRET_TOKEN"})
	env := s.env()
	prompt := 0
	for _, e := range env {
		if strings.HasPrefix(e, "AGENTD_SECRET_TOKEN=") {
			t.Fatal("credential env var passed to git")
		}
		if strings.HasPrefix(e, "GIT_TERMINAL_PROMPT=") {
			prompt++
			if e != "GIT_TERMINAL_PROMPT=0" {
				t.Fatalf("got %s", e)
			}
		}
	}
	if prompt != 1 {
		t.Fatalf("GIT_TERMINAL_PROMPT set %d times", prompt)
	}
}

func TestDirs(t *testing.T) {
	root := t.TempDir()
	repos := filepath.Join(root, "repos")
	inRepo := filepath.Join(repos, "dokipen", "claude-cadence")
	worktree := filepath.Join(inRepo, ".worktrees", "1-x")
	plugin := filepath.Join(root, "plugins", "claude-cadence")
	other := filepath.Join(t.TempDir(), "opt-plugin")
	for _, d := range []string{worktree, plugin, other} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(t.TempDir(), "link-to-repo")
	if err := os.Symlink(inRepo, link); err != nil {
		t.Fatal(err)
	}
	reposLookalike := filepath.Join(root, "repos-old", "x")

	profiles := map[string]config.Profile{
		"a":      {PluginDir: plugin},
		"b":      {PluginDir: plugin},
		"c":      {PluginDir: inRepo},
		"d":      {PluginDir: worktree},
		"e":      {PluginDir: link},
		"f":      {PluginDir: other},
		"g":      {},
		"h":      {PluginDir: reposLookalike},
		"shell":  {Type: "shell"},
		"repos":  {PluginDir: repos},
		"repos2": {PluginDir: repos + string(filepath.Separator)},
	}
	safe, bad := Dirs(profiles, root)

	wantSafe := []string{other, plugin, reposLookalike}
	if !reflect.DeepEqual(safe, sortedCopy(wantSafe)) {
		t.Fatalf("safe = %v, want %v", safe, sortedCopy(wantSafe))
	}
	wantBad := map[string][]string{
		inRepo:                             {"c"},
		worktree:                           {"d"},
		link:                               {"e"},
		repos:                              {"repos"},
		repos + string(filepath.Separator): {"repos2"},
	}
	if !reflect.DeepEqual(bad, wantBad) {
		t.Fatalf("inRepos = %v, want %v", bad, wantBad)
	}

	// No root_dir: nothing can be inside root_dir/repos.
	safe, bad = Dirs(map[string]config.Profile{"c": {PluginDir: inRepo}}, "")
	if len(bad) != 0 || len(safe) != 1 {
		t.Fatalf("no root_dir: safe=%v bad=%v", safe, bad)
	}
}

func sortedCopy(s []string) []string {
	out := append([]string(nil), s...)
	sort.Strings(out)
	return out
}

// captureLogs routes slog to a buffer for the test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestReportWarnsOncePerProblem(t *testing.T) {
	buf := captureLogs(t)
	s := newSyncer("/p")
	dirty := Result{Status: StatusDirty, Detail: "uncommitted changes to tracked files: M a"}

	s.report("/p", dirty)
	s.report("/p", dirty)
	if n := strings.Count(buf.String(), "NOT updated"); n != 1 {
		t.Fatalf("warned %d times for the same problem:\n%s", n, buf)
	}
	s.report("/p", Result{Status: StatusDiverged, Detail: "x"})
	if n := strings.Count(buf.String(), "NOT updated"); n != 2 {
		t.Fatalf("a new problem was not warned:\n%s", buf)
	}
	s.report("/p", Result{Status: StatusCurrent})
	if !strings.Contains(buf.String(), "up to date again") {
		t.Fatalf("recovery not logged:\n%s", buf)
	}
	s.report("/p", dirty)
	if n := strings.Count(buf.String(), "NOT updated"); n != 3 {
		t.Fatalf("problem after recovery not warned again:\n%s", buf)
	}
	if !strings.Contains(buf.String(), "level=WARN") {
		t.Fatalf("problem not logged at warn:\n%s", buf)
	}
}

func TestReportUpdatedLogsInfo(t *testing.T) {
	buf := captureLogs(t)
	newSyncer("/p").report("/p", Result{Status: StatusUpdated, From: "aaa", To: "bbb"})
	out := buf.String()
	if !strings.Contains(out, "level=INFO") || !strings.Contains(out, "from=aaa") || !strings.Contains(out, "to=bbb") {
		t.Fatalf("got %s", out)
	}
}

func TestStartStop(t *testing.T) {
	upstream, plugin := setup(t)
	captureLogs(t)
	want := commit(t, upstream, "SKILL.md", "v2")
	run(t, upstream, "push", "-q")

	s := New([]string{plugin}, time.Hour, nil)
	s.Start()
	deadline := time.Now().Add(30 * time.Second)
	for run(t, plugin, "rev-parse", "HEAD") != want {
		if time.Now().After(deadline) {
			t.Fatal("initial pass did not fast-forward the checkout")
		}
		time.Sleep(20 * time.Millisecond)
	}
	done := make(chan struct{})
	go func() { s.Stop(); s.Stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Stop did not return")
	}
}
