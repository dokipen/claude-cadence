---
name: headless-browser
description: Headless Chromium for agent sessions on Linux agentd hosts, driven through the Playwright MCP (mcp__browser__* tools). Use for web QA or any interactive web page from a Linux host, and to hand a browser step (login, CAPTCHA, 2FA) to a human over an SSH tunnel. On macOS use Claude in Chrome instead.
user-invokable: false
---

# Headless Browser

Each agentd session on a Linux host gets its own headless Chromium. CDP listens on 127.0.0.1 only. The profile is throwaway. The Playwright MCP drives it over CDP.

## Filesystem Scope

> **IMPORTANT:** See the **Filesystem Scope** section in `CLAUDE.md`.

## When to Use

- Linux agentd hosts (e.g. bootsy): use this skill.
- macOS: use Claude in Chrome. This skill does nothing there.

## Host Setup (once)

An admin runs this once per host. Sessions never run it.

```bash
sudo bash /var/lib/agentd/plugins/claude-cadence/skills/headless-browser/scripts/install-host.sh --user agentd
```

It installs Chromium and its system libraries into `/opt/ms-playwright`, installs `@playwright/mcp@0.0.86` into `/opt/agentd-browser`, and creates `/var/lib/agentd/browsers` owned by the agentd user. Re-running it is safe.

## Profile Wiring

In `/etc/agentd/config.yaml`, add the `--mcp-config ...` argument to your existing Linux profile `command`:

```
--mcp-config '{"mcpServers":{"browser":{"command":"bash","args":["{{.PluginDir}}/skills/headless-browser/scripts/mcp-server.sh"]}}}'
```

agentd renders `command` with Go text/template and runs the result with `bash -c`. The JSON's double quotes clash with a double-quoted YAML string, so write `command` as a folded block scalar (`>-`). For example:

```yaml
profiles:
  claude-opus:
    plugin_dir: /var/lib/agentd/plugins/claude-cadence
    command: >-
      claude --session-id {{.SessionID}} --model opus --plugin-dir {{.PluginDir}}
      --mcp-config '{"mcpServers":{"browser":{"command":"bash","args":["{{.PluginDir}}/skills/headless-browser/scripts/mcp-server.sh"]}}}'
      --cwd {{.WorktreePath}} {{.ExtraArgs}}
```

The server is kept out of `.claude-plugin/plugin.json` on purpose, so macOS hosts and CI never start it.

The tools then appear as `mcp__browser__*`: `browser_navigate`, `browser_click`, `browser_type`, `browser_take_screenshot`, `browser_console_messages`, `browser_network_requests`, and the rest of the Playwright MCP set.

## Session Usage

The MCP server starts the browser when the session starts. You rarely need the script. When you do:

```bash
B=/var/lib/agentd/plugins/claude-cadence/skills/headless-browser/scripts/browser.sh
bash "$B" status     # session, pid, port, cdp, profile; exit 1 if not running
bash "$B" start      # idempotent; --json for JSON
bash "$B" stop       # kill the browser and delete the profile
```

The session id comes from `AGENTD_SESSION_ID`. State lives in `/var/lib/agentd/browsers/<session>/`.

## Human Takeover

Use this when a step needs a person: login, CAPTCHA, 2FA, a consent screen.

1. Run `bash "$B" takeover --reason "log in to staging as the test user"`.
2. Paste its output to the user and stop. Start your message with `NEEDS HUMAN:` so the lead watcher's log shows it. Say exactly what you are waiting for.
3. Wait for "continue". Then take a fresh snapshot of the page before you act. The page has changed.

The output names the real port and host:

```
NEEDS HUMAN: log in to staging as the test user
1. On your Mac: ssh -N -L 9333:127.0.0.1:<port> bootsy
2. Open chrome://inspect/#devices in Chrome, click Configure..., add localhost:9333
3. Under Remote Target, click "inspect" on the page (<url>)
4. Do the step in the DevTools screencast, then tell the agent "continue"
```

`HB_SSH_HOST` overrides the host. `HB_LOCAL_PORT` overrides 9333.

## Cleanup Guarantees

Three layers stop a browser from outliving its session:

1. **agentd reap.** Chromium runs in the agent's process group (no setsid). agentd's Destroy SIGKILLs that group.
2. **Owner watchdog.** A watchdog checks the session leader every 5s. When it is gone, the watchdog kills Chromium and deletes the session dir.
3. **stop / sweep.** `browser.sh stop` ends this session's browser. `browser.sh sweep` removes every browser whose owner is dead. It is safe from any session or from cron.

`stop` and `sweep` kill a pid only if its command line still has this session's `--user-data-dir`. A reused pid is never killed.

## Security

- CDP has no authentication. It binds 127.0.0.1 only. Never bind 0.0.0.0. Never expose it through agent-hub.
- Chromium already binds CDP to loopback by default. The explicit `--remote-debugging-address=127.0.0.1` and the `ss` check are belt and braces.
- `start` checks the listener with `ss` and kills the browser if it binds anything else. Check by hand with `ss -ltnp | grep <port>`.
- Profiles are throwaway: no real user cookies or credentials. Keeping a signed-in profile needs a separate decision and dedicated test accounts.
- Takeover goes through an SSH tunnel only.

## noVNC

Not implemented. The DevTools screencast cannot show popups, file pickers or native dialogs. See follow-up ticket #819.

## Troubleshooting

- **Chromium exits at start with a sandbox error.** systemd `NoNewPrivileges` blocks the sandbox. Profiles have no env field, so an admin adds `HB_NO_SANDBOX=1` to `/etc/agentd/env` (the unit's EnvironmentFile) and restarts agentd. bootsy's drop-in already disables `NoNewPrivileges`, so it should not need this.
- **Missing shared libraries, or "no Chromium found".** Re-run `install-host.sh`.
- **Snap Chromium.** On Ubuntu, `chromium` / `chromium-browser` from apt is often a snap shim. Snap confinement cannot use a profile under `/var/lib/agentd`. Use the Playwright build from `install-host.sh`; `browser.sh` searches it first.
- **Anything else.** read_file `/var/lib/agentd/browsers/<session>/chromium.log`.

Other knobs: `HB_CHROMIUM` (explicit binary), `HB_START_TIMEOUT` (default 20s), `HB_WATCHDOG_INTERVAL` (default 5s), `HB_STATE_ROOT`, `HB_OWNER_PID`, `HB_MCP_BIN`, `HB_TOOLS_DIR`.