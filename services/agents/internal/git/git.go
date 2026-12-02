package git

import (
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

var (
	// refNameRe validates git ref names to prevent flag injection and traversal.
	refNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._/-]*$`)
	// repoSegmentRe validates owner/repo path segments.
	repoSegmentRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)
)

// Credentials holds authentication data for git operations.
type Credentials struct {
	// Token is used for HTTPS repos via a credential helper.
	Token string
	// SSHKey is a PEM-encoded private key for SSH repos.
	SSHKey string
}

// Client wraps git CLI operations for repo cloning and worktree management.
type Client struct {
	rootDir  string
	cloneMu  sync.Map        // keyed by clone path → *sync.Mutex
	stripEnv map[string]bool // agentd's own credential env vars, kept from git subprocesses
}

// SetStripEnv sets env var names (agentd's own credentials, see
// config.Config.CredentialEnvVars) that git subprocesses, and the hooks and
// credential helpers they run, do not inherit. Names match exactly.
func (c *Client) SetStripEnv(names []string) {
	set := make(map[string]bool, len(names))
	for _, n := range names {
		if n != "" {
			set[n] = true
		}
	}
	c.stripEnv = set
}

// baseEnv returns agentd's environment minus the stripped credential vars.
func (c *Client) baseEnv() []string {
	environ := os.Environ()
	if len(c.stripEnv) == 0 {
		return environ
	}
	out := make([]string, 0, len(environ))
	for _, e := range environ {
		k, _, _ := strings.Cut(e, "=")
		if !c.stripEnv[k] {
			out = append(out, e)
		}
	}
	return out
}

// gitCmd returns a git command that runs with baseEnv, so neither git nor
// the hooks it runs inherit agentd's own credentials.
func (c *Client) gitCmd(args ...string) *exec.Cmd {
	cmd := exec.Command("git", args...)
	cmd.Env = c.baseEnv()
	return cmd
}

// NewClient creates a git client that stores repos and worktrees under rootDir.
func NewClient(rootDir string) *Client {
	return &Client{rootDir: rootDir}
}

// getCloneLock returns a per-path mutex for serializing clone operations.
func (c *Client) getCloneLock(clonePath string) *sync.Mutex {
	actual, _ := c.cloneMu.LoadOrStore(clonePath, &sync.Mutex{})
	return actual.(*sync.Mutex)
}

// EnsureClone clones the repo if it doesn't exist, or pulls the default branch
// if it does. Returns the path to the clone directory.
// If creds is non-nil, credentials are injected into the git environment.
func (c *Client) EnsureClone(repoURL string, creds *Credentials) (string, error) {
	owner, repo, err := parseRepoURL(repoURL)
	if err != nil {
		return "", fmt.Errorf("parsing repo URL: %w", err)
	}

	cloneDir := filepath.Join(c.rootDir, "repos", owner, repo)

	// Verify the resolved path is under rootDir to prevent traversal.
	absCloneDir, err := filepath.Abs(cloneDir)
	if err != nil {
		return "", fmt.Errorf("resolving clone path: %w", err)
	}
	absRootDir, err := filepath.Abs(c.rootDir)
	if err != nil {
		return "", fmt.Errorf("resolving root dir: %w", err)
	}
	if !strings.HasPrefix(absCloneDir, absRootDir+string(filepath.Separator)) {
		return "", fmt.Errorf("clone path %q escapes root dir %q", absCloneDir, absRootDir)
	}

	// Serialize clone/pull operations per repo path.
	mu := c.getCloneLock(absCloneDir)
	mu.Lock()
	defer mu.Unlock()

	if _, err := os.Stat(filepath.Join(cloneDir, ".git")); err == nil {
		// Already cloned — pull default branch.
		if err := c.pullDefaultBranch(cloneDir, creds); err != nil {
			return "", fmt.Errorf("pulling default branch: %w", err)
		}
		return cloneDir, nil
	}

	// Clone fresh.
	if err := os.MkdirAll(filepath.Dir(cloneDir), 0o755); err != nil {
		return "", fmt.Errorf("creating repo parent dir: %w", err)
	}

	cmd := c.gitCmd("clone", repoURL, cloneDir)
	cleanup := c.applyCredentials(cmd, repoURL, creds)
	defer cleanup()
	if output, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("git clone: %w: %s", err, string(output))
	}

	return cloneDir, nil
}

// DefaultBranch returns the default branch name for the repo at cloneDir.
func (c *Client) DefaultBranch(cloneDir string) (string, error) {
	cmd := c.gitCmd("-C", cloneDir, "symbolic-ref", "refs/remotes/origin/HEAD")
	output, err := cmd.CombinedOutput()
	if err != nil {
		// Fallback: try common names.
		for _, name := range []string{"main", "master"} {
			check := c.gitCmd("-C", cloneDir, "rev-parse", "--verify", "refs/remotes/origin/"+name)
			if check.Run() == nil {
				return name, nil
			}
		}
		return "", fmt.Errorf("detecting default branch: %w: %s", err, string(output))
	}
	// Output is like "refs/remotes/origin/main"
	ref := strings.TrimSpace(string(output))
	parts := strings.Split(ref, "/")
	branch := parts[len(parts)-1]
	if !refNameRe.MatchString(branch) {
		return "", fmt.Errorf("detected branch name %q contains invalid characters", branch)
	}
	return branch, nil
}

// ValidateRef checks that a git ref name is safe to use in commands.
func ValidateRef(ref string) error {
	if ref == "" {
		return nil
	}
	if !refNameRe.MatchString(ref) {
		return fmt.Errorf("invalid ref name %q: must match %s", ref, refNameRe.String())
	}
	if strings.Contains(ref, "..") {
		return fmt.Errorf("invalid ref name %q: must not contain '..'", ref)
	}
	return nil
}

// CloneDir returns the standard clone path for a repo URL.
func (c *Client) CloneDir(repoURL string) (string, error) {
	owner, repo, err := parseRepoURL(repoURL)
	if err != nil {
		return "", err
	}
	return filepath.Join(c.rootDir, "repos", owner, repo), nil
}

// RemoveWorktree removes the git worktree at the given path. The path must be
// under the client's rootDir. Uses --force to remove even if the worktree has
// local modifications. Returns nil if the path does not exist (idempotent).
func (c *Client) RemoveWorktree(worktreePath string) error {
	if worktreePath == "" {
		return fmt.Errorf("worktree path is empty")
	}

	// If the worktree no longer exists, nothing to clean up.
	if _, err := os.Stat(worktreePath); os.IsNotExist(err) {
		return nil
	}

	// Resolve symlinks before the containment check so that a symlink inside
	// rootDir cannot point outside it to bypass the guard.
	absPath, err := filepath.EvalSymlinks(worktreePath)
	if err != nil {
		return fmt.Errorf("resolving worktree path: %w", err)
	}
	absRootDir, err := filepath.EvalSymlinks(c.rootDir)
	if err != nil {
		return fmt.Errorf("resolving root dir: %w", err)
	}
	if !strings.HasPrefix(absPath, absRootDir+string(filepath.Separator)) {
		return fmt.Errorf("worktree path %q escapes root dir %q", absPath, absRootDir)
	}

	// Run from within the worktree so git can locate the main repo via the
	// .git file that a linked worktree contains.
	cmd := c.gitCmd("-C", absPath, "worktree", "remove", "--force", absPath)
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git worktree remove: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func (c *Client) pullDefaultBranch(cloneDir string, creds *Credentials) error {
	branch, err := c.DefaultBranch(cloneDir)
	if err != nil {
		return err
	}

	// Fetch then update the local branch ref to match origin.
	fetch := c.gitCmd("-C", cloneDir, "fetch", "origin", branch)
	// Determine repo URL for credential type detection.
	urlCmd := c.gitCmd("-C", cloneDir, "remote", "get-url", "origin")
	var cleanup func()
	if urlOut, err := urlCmd.Output(); err == nil {
		cleanup = c.applyCredentials(fetch, strings.TrimSpace(string(urlOut)), creds)
	} else {
		cleanup = func() {}
	}
	output, err := fetch.CombinedOutput()
	cleanup()
	if err != nil {
		return fmt.Errorf("git fetch: %w: %s", err, string(output))
	}

	checkout := c.gitCmd("-C", cloneDir, "checkout", "-f", branch)
	if output, err := checkout.CombinedOutput(); err != nil {
		return fmt.Errorf("git checkout: %w: %s", err, string(output))
	}

	// Update the working tree so sessions starting in cloneDir see the latest
	// content. This runs under the per-clone mutex, but the mutex is released
	// before the PTY session starts. Concurrent sessions for the same repo
	// share this working tree; any uncommitted changes a session writes before
	// calling /new-work could be discarded by a subsequent pull. The workflow
	// contract (agents call /new-work immediately) keeps this window small.
	reset := c.gitCmd("-C", cloneDir, "reset", "--hard", "refs/remotes/origin/"+branch)
	if output, err := reset.CombinedOutput(); err != nil {
		return fmt.Errorf("git reset: %w: %s", err, string(output))
	}

	return nil
}

// ensureOnPath returns env with dir prepended to PATH if not already present.
// It modifies env in place and returns it. Membership is checked by exact
// path-element comparison, not substring match.
func ensureOnPath(env []string, dir string) []string {
	for i, entry := range env {
		if strings.HasPrefix(entry, "PATH=") {
			current := entry[5:]
			for _, elem := range strings.Split(current, string(os.PathListSeparator)) {
				if elem == dir {
					return env
				}
			}
			env[i] = "PATH=" + dir + string(os.PathListSeparator) + current
			return env
		}
	}
	return append(env, "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// applyCredentials sets environment variables on a git command for authentication.
// Returns a cleanup function that removes any temporary credential files.
func (c *Client) applyCredentials(cmd *exec.Cmd, repoURL string, creds *Credentials) func() {
	env := append(c.baseEnv(), "GIT_TERMINAL_PROMPT=0")

	if ghPath, err := exec.LookPath("gh"); err == nil {
		env = ensureOnPath(env, filepath.Dir(ghPath))
	}

	cmd.Env = env

	if creds == nil {
		return func() {}
	}

	var tempFiles []string

	if strings.HasPrefix(repoURL, "git@") || strings.Contains(repoURL, "ssh://") {
		// SSH repo — use SSH key via GIT_SSH_COMMAND with a temp key file.
		if creds.SSHKey != "" {
			keyFile, err := writeTempSecret(creds.SSHKey, "agentd-ssh-key-*")
			if err == nil {
				tempFiles = append(tempFiles, keyFile)
				cmd.Env = append(cmd.Env,
					fmt.Sprintf("GIT_SSH_COMMAND=ssh -i %s -o IdentitiesOnly=yes -o StrictHostKeyChecking=accept-new", keyFile),
				)
			}
		}
	} else {
		// HTTPS repo — use token via a git-credential-store temp file.
		if creds.Token != "" {
			credFile, err := writeGitCredentials(repoURL, creds.Token)
			if err == nil {
				tempFiles = append(tempFiles, credFile)
				cmd.Env = append(cmd.Env,
					"GIT_CONFIG_KEY_0=credential.helper",
					fmt.Sprintf("GIT_CONFIG_VALUE_0=store --file=%s", credFile),
					"GIT_CONFIG_COUNT=1",
				)
			}
		}
	}

	return func() {
		for _, f := range tempFiles {
			os.Remove(f)
		}
	}
}

// writeGitCredentials writes a git-credential-store formatted file for HTTPS auth.
// Format: https://username:token@hostname
func writeGitCredentials(repoURL, token string) (string, error) {
	u, err := url.Parse(repoURL)
	if err != nil {
		return "", fmt.Errorf("parsing repo URL for credentials: %w", err)
	}
	credLine := fmt.Sprintf("%s://x-access-token:%s@%s\n", u.Scheme, token, u.Host)
	return writeTempSecret(credLine, "agentd-git-cred-*")
}

// writeTempSecret writes sensitive data to a temp file with 0600 permissions.
func writeTempSecret(data, pattern string) (string, error) {
	f, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", err
	}
	if _, err := f.WriteString(data); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", err
	}
	f.Close()
	if err := os.Chmod(f.Name(), 0o600); err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// parseRepoURL extracts owner and repo from HTTPS, SSH, or local path git URLs.
func parseRepoURL(repoURL string) (owner, repo string, err error) {
	// Handle SSH format: git@github.com:owner/repo.git
	if strings.HasPrefix(repoURL, "git@") {
		parts := strings.SplitN(repoURL, ":", 2)
		if len(parts) != 2 {
			return "", "", fmt.Errorf("invalid SSH repo URL: %s", repoURL)
		}
		path := strings.TrimSuffix(parts[1], ".git")
		segments := strings.Split(path, "/")
		if len(segments) < 2 {
			return "", "", fmt.Errorf("invalid SSH repo URL path: %s", repoURL)
		}
		owner, repo = segments[len(segments)-2], segments[len(segments)-1]
		return validateRepoSegments(owner, repo)
	}

	// Handle HTTPS format: https://github.com/owner/repo.git
	if strings.HasPrefix(repoURL, "https://") || strings.HasPrefix(repoURL, "http://") {
		u, err := url.Parse(repoURL)
		if err != nil {
			return "", "", fmt.Errorf("parsing URL: %w", err)
		}
		path := strings.TrimSuffix(strings.TrimPrefix(u.Path, "/"), ".git")
		segments := strings.Split(path, "/")
		if len(segments) < 2 {
			return "", "", fmt.Errorf("invalid HTTPS repo URL path: %s", repoURL)
		}
		owner, repo = segments[len(segments)-2], segments[len(segments)-1]
		return validateRepoSegments(owner, repo)
	}

	// Handle local path (for testing): /path/to/repo.git
	if filepath.IsAbs(repoURL) {
		dir := strings.TrimSuffix(filepath.Base(repoURL), ".git")
		parent := filepath.Base(filepath.Dir(repoURL))
		if dir == "" || parent == "" {
			return "", "", fmt.Errorf("invalid local repo path: %s", repoURL)
		}
		return validateRepoSegments(parent, dir)
	}

	return "", "", fmt.Errorf("unsupported repo URL scheme: %s", repoURL)
}

func validateRepoSegments(owner, repo string) (string, string, error) {
	if !repoSegmentRe.MatchString(owner) {
		return "", "", fmt.Errorf("invalid repo owner %q: must match %s", owner, repoSegmentRe.String())
	}
	if !repoSegmentRe.MatchString(repo) {
		return "", "", fmt.Errorf("invalid repo name %q: must match %s", repo, repoSegmentRe.String())
	}
	return owner, repo, nil
}
