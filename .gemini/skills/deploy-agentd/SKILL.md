---
name: deploy-agentd
description: >
  Deploy agentd (local macOS/launchd or remote Linux/systemd) with services/agents/install/deploy.sh,
  including the macOS code signing that keeps agentd's Local Network permission across deploys.
  Use when asked to deploy, redeploy or upgrade agentd, when agent sessions suddenly get
  "no route to host" / EHOSTUNREACH / "fetch failed" to LAN hosts on macOS, or when the
  issues CLI or MCP fails only inside agent sessions after a deploy.
---

# Deploy agentd

`services/agents/install/deploy.sh` builds agentd from the current checkout and installs it: launchd on the local Mac, or systemd on a remote host over SSH. This skill covers running it safely and keeping macOS Local Network access working.

## Before you deploy

- **Deploy from an up-to-date main checkout**, not a feature branch. The script builds whatever is checked out.
- **Never deploy to "test" a change.** QA happens on throwaway instances (sandbox overrides, `install/test-deploy.sh`, `commands/lead/scripts/qa-agent-services.sh`). A real deploy restarts the installed agentd.
- **Inside an agent session** (`$AGENTD_SESSION_ID` is set), a local deploy, or a `--host` deploy to the host running your session, is refused without `--detach`. Restarting agentd can end your own session.

## Run it

Local Mac, from inside a session:

```bash
bash services/agents/install/deploy.sh --name mac --detach --force
```

Remote Linux host:

```bash
bash services/agents/install/deploy.sh --name bootsy --host bootsy
```

- `--detach` runs the deploy once as a one-shot launchd job (macOS) or `systemd-run --user --collect` unit (Linux) and prints `DEPLOY_LOG=<path>`. read_file that log afterwards, from a new session if yours ended.
- `--force` lets the deploy proceed while sessions without a PTY holder are live; they lose their terminal. Sessions with a holder survive and are only listed.
- **Never** background a deploy with `launchctl submit`. Submitted jobs are KeepAlive and re-run the deploy, restarting agentd in a loop.

## macOS signing and Local Network access

On macOS, every process an agent session starts (node, the `issues` CLI, MCP servers, the ticket watcher) has its local-network access attributed to the agentd launchd agent. Launchd agents are not exempt from Local Network privacy, and macOS tracks the agent by its code signature (Apple TN3179). Go signs builds ad-hoc, and an ad-hoc signature is a bare cdhash that changes with every build. With it, every deploy is a new program and silently loses the Local Network permission.

So a local macOS deploy signs the build before it stops the running agentd:

- Identifier `com.cadence.agentd`, with `AGENTD_CODESIGN_IDENTITY` if set. Otherwise the first valid "Developer ID Application" identity in the keychain is used, then "Apple Development". The designated requirement is then the same on every deploy, so the grant carries over.
- It prints `agentd designated requirement: ...`. Expect `identifier "com.cadence.agentd" and ...certificate...`. A bare `cdhash H"..."` means an ad-hoc signature.
- If the code identity differs from the installed binary (the first signed deploy, or a changed identity), it warns that Local Network must be enabled again after the deploy.
- With no identity, or if signing fails or times out (`AGENTD_CODESIGN_TIMEOUT`, default 60 s), it falls back to ad-hoc with a warning and still deploys.
- If nothing can be signed or verified, it stops before touching the running agentd.
- With `--detach`, the caller first signs a scratch copy, so a keychain prompt or a missing identity shows up before detaching. The first use of a signing key can raise a "codesign wants to access key" dialog: choose **Always Allow**.

Check the installed binary:

```bash
codesign -d -r - ~/bin/agentd
```

## Symptom: sessions lose the LAN after a deploy

**Signs** (macOS, inside agent sessions only):
- `fetch failed` from the `issues` CLI.
- "Authentication failed" from the issues MCP server. This is really the same network failure.
- `NETWORK DOWN` in the ticket watcher log.
- Node reports `EHOSTUNREACH`, or Go reports `connect: no route to host`, to a LAN address. A public-looking hostname may resolve to a LAN address on the home network (split DNS).
- Meanwhile `curl` (Apple binaries are exempt) and Homebrew Python (`Python.app` has its own grant) still reach the same host. That makes it look like a Node bug. It is not.

**Confirm:**
- `codesign -d -r - ~/bin/agentd` shows the requirement. Compare it with the deploy log.
- In a session, `node -e 'fetch(process.env.CADENCE_API_URL+"/version.json").then(r=>console.log(r.status)).catch(e=>console.log(e.cause&&e.cause.code))'` prints `EHOSTUNREACH`.

**Fix (needs the user at the Mac):**
1. Open System Settings > Privacy & Security > Local Network.
2. Enable `agentd`, which may be listed as `a.out` for older ad-hoc builds. If it is already on, toggle it off and on.
3. If the binary was ad-hoc, deploy again with a signing identity so the grant sticks.

Sessions started before the fix may need restarting. A detached process keeps its responsible agentd, such as a watcher started with `nohup`.

Do not route around the block, for example with a local proxy, unless the user asks. It bypasses a macOS privacy control.

## Related

- `services/agents/docs/INSTALL.md`, "Local Network permission blocked (macOS)".
- `skills/agent-service/SKILL.md`, the deploy-from-a-session rules.
- `services/agents/install/test-deploy.sh` stubs `codesign` and `security`. Run it after changing `deploy.sh`.