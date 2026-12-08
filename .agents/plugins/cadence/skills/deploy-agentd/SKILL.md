---
name: deploy-agentd
description: "Deploy agentd (local macOS/launchd or remote Linux/systemd) with services/agents/install/deploy.sh, including the macOS code signing that keeps agentd's Local Network permission across deploys. Use when asked to deploy, redeploy or upgrade agentd, when agent sessions suddenly get \"no route to host\" / EHOSTUNREACH / \"fetch failed\" to LAN hosts on macOS, or when the issues CLI or MCP fails only inside agent sessions after a deploy."
---

# Deploy agentd

`services/agents/install/deploy.sh` builds agentd from the current checkout and installs it: launchd on the local Mac, or systemd on a remote host over SSH. This skill covers running it safely and keeping macOS Local Network access working.

## Before you deploy

- **Deploy from an up-to-date main checkout**, not a feature branch. The script builds whatever is checked out.
- **Never deploy to "test" a change.** QA happens on throwaway instances (sandbox overrides, `install/test-deploy.sh`, `commands/lead/scripts/qa-agent-services.sh`). A real deploy restarts the installed agentd.
- **Inside an agent session** (`$AGENTD_SESSION_ID` is set), a foreground local deploy, or a `--host` deploy to the host running your session, is refused only if your session has **no PTY holder**: restarting agentd ends such a session, and the deploy would die with it. A session with a holder survives the restart, so it can deploy in the foreground. A foreground deploy is also refused when the live-session check fails (local or `--host`), or when your session's file exists but the check didn't list it, since it can't tell whether your session has a holder.

## Run it

Local Mac, from a terminal or a session with a PTY holder:

```bash
bash services/agents/install/deploy.sh --name mac
```

Local Mac, from a session without a PTY holder (the deploy refuses a foreground run and says so):

```bash
bash services/agents/install/deploy.sh --name mac --detach --force
```

Remote Linux host:

```bash
bash services/agents/install/deploy.sh --name bootsy --host bootsy
```

- `--detach` runs the deploy once as a one-shot launchd job (macOS) or `systemd-run --user --collect` unit (Linux) and prints `DEPLOY_LOG=<path>`. Read that log afterwards, from a new session if yours ended. Use it when your session has no PTY holder.
- A detached deploy has no terminal, so it can't prompt for sudo. If the agentd binary lives in a root-owned dir (the `install.sh` layout, `/usr/local/bin`) and sudo isn't cached, `--detach` refuses: run the deploy in the foreground, from a terminal or a session with a PTY holder.
- `--force` lets the deploy proceed while sessions without a PTY holder are live; they lose their terminal. Sessions with a holder survive and are only listed.
- **Never** background a deploy with `launchctl submit`. Submitted jobs are KeepAlive and re-run the deploy, restarting agentd in a loop.

## macOS signing and Local Network access

On macOS, every process an agent session starts (node, the `issues` CLI, MCP servers, the ticket watcher) has its local-network access attributed to the agentd launchd agent. Launchd agents are not exempt from Local Network privacy, and macOS tracks the agent by its code signature (Apple TN3179). Go signs builds ad-hoc, and an ad-hoc signature is a bare cdhash that changes with every build. With it, every deploy is a new program and silently loses the Local Network permission.

So a local macOS deploy signs the build before it stops the running agentd:

- Identifier `com.cadence.agentd`, with `AGENTD_CODESIGN_IDENTITY` if set. Otherwise the first valid "Apple Development" identity in the keychain is used, then "Developer ID Application". The designated requirement is then the same on every deploy, so the grant carries over. The deploy prints the identity's name and SHA-1.
- Apple Development is preferred on purpose. Its certificate renews yearly, and a renewal may change the requirement, which needs a one-time re-enable of Local Network. A Developer ID key is a distribution key: anything it signs can ship to other Macs as yours. To use Developer ID anyway, name it in `AGENTD_CODESIGN_IDENTITY`.
- It prints `agentd designated requirement: ...`. Expect `identifier "com.cadence.agentd" and ...certificate...`. A bare `cdhash H"..."` means an ad-hoc signature.
- If the installed binary is signed differently (for example an earlier ad-hoc build, or another identity), it warns that Local Network must be enabled again after the deploy. A first install has nothing to compare, so it does not warn.
- `AGENTD_CODESIGN_IDENTITY=-` asks for ad-hoc. The deploy says so, and the Local Network grant then resets on every deploy.
- If signing with an identity fails or times out (`AGENTD_CODESIGN_TIMEOUT`, default 60 s), the deploy refuses before agentd is stopped when the identity was named in `AGENTD_CODESIGN_IDENTITY` or the installed binary is identity-signed. With no identity in the keychain, it also refuses when the installed binary is identity-signed. Set `AGENTD_CODESIGN_ALLOW_ADHOC=1` to fall back to ad-hoc anyway (with a loud warning). Otherwise, on a first install or over an ad-hoc binary, it warns, signs ad-hoc and still deploys.
- If nothing can be signed or verified, including the staged copy next to the installed binary, it stops before touching the running agentd.
- With `--detach`, the caller first signs a scratch copy, so a keychain prompt, a missing identity or a refusal shows up before detaching. The signing settings (`AGENTD_CODESIGN_IDENTITY`, `AGENTD_CODESIGN_TIMEOUT`, `AGENTD_CODESIGN_ALLOW_ADHOC`) are passed on to the detached deploy.

The first use of a signing key can raise a "codesign wants to access key" dialog:

- **Allow** lets this one signing through. You are asked again on every deploy.
- **Always Allow** lets any local process running as that user, agent sessions included, sign with that key without a prompt.
- For unattended deploys, use a dedicated identity that is not a distribution key (an Apple Development certificate, not Developer ID) before choosing **Always Allow**.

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

**Stale session (#835):** same signs (node `EHOSTUNREACH`, `curl` and `Python.app` fine), but only in a session created before the latest agentd restart, which survived it on its PTY holder. Stable signing does not prevent it, and granting the permission does not repair it: recreate the session. Spotting one:
- `deploy.sh` (local macOS) ends with a warning listing the sessions that were live before the restart.
- agentd logs a warning at startup for each such session.
- The hub session list sets `stale_network: true` on it; the issues-ui session list shows a "lost LAN" badge.

Linux is unaffected.

Do not route around the block, for example with a local proxy, unless the user asks. It bypasses a macOS privacy control.

## Related

- `services/agents/docs/INSTALL.md`, "Local Network permission blocked (macOS)".
- `skills/agent-service/SKILL.md`, the deploy-from-a-session rules.
- `services/agents/install/test-deploy.sh` stubs `codesign` and `security`. Run it after changing `deploy.sh`.

<!-- Generated by scripts/sync-agy.py from skills/deploy-agentd/SKILL.md. Do not edit by hand. -->
