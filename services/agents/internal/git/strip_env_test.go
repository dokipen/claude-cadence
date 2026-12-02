package git

import (
	"os/exec"
	"slices"
	"testing"
)

// TestStripEnv proves git subprocesses do not inherit agentd's own
// credential env vars once SetStripEnv names them (#759), on both the plain
// gitCmd path and the applyCredentials path.
func TestStripEnv(t *testing.T) {
	t.Setenv("QA_HUB_AGENT_TOKEN", "hub-secret")
	t.Setenv("QA_KEEP", "kept")
	c := newTestClient(t)
	c.SetStripEnv([]string{"QA_HUB_AGENT_TOKEN", ""})

	plain := c.gitCmd("version")
	withCreds := exec.Command("git", "version")
	c.applyCredentials(withCreds, "https://github.com/owner/repo.git", nil)

	for name, env := range map[string][]string{"gitCmd": plain.Env, "applyCredentials": withCreds.Env} {
		if slices.Contains(env, "QA_HUB_AGENT_TOKEN=hub-secret") {
			t.Errorf("%s: credential env var inherited", name)
		}
		if !slices.Contains(env, "QA_KEEP=kept") {
			t.Errorf("%s: unrelated env var dropped", name)
		}
	}
}

func TestStripEnv_UnsetKeepsEnviron(t *testing.T) {
	t.Setenv("QA_HUB_AGENT_TOKEN", "hub-secret")
	c := newTestClient(t)
	if !slices.Contains(c.gitCmd("version").Env, "QA_HUB_AGENT_TOKEN=hub-secret") {
		t.Error("without SetStripEnv, git env should be agentd's environment unchanged")
	}
}
