---
name: headless-browser
description: "Headless Chromium for agent sessions on Linux agentd hosts, driven through the Playwright MCP (call_mcp_tool browser/* tools). Use for web QA or any interactive web page from a Linux host, and to hand a browser step (test-account login, CAPTCHA, OAuth consent) to a human over an SSH tunnel. On macOS use Claude in Chrome instead."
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

It does four things:

- Installs `@playwright/mcp@0.0.86` into `/opt/agentd-browser` with `npm ci --ignore-scripts`, from this skill's committed `package.json` and `package-lock.json`.
- Installs Chromium and its system libraries into `/opt/ms-playwright` with the lockfile's own `playwright-core` (`install --with-deps chromium`). Nothing is fetched with npx.
- Creates `/var/lib/agentd/browsers` (mode 0700, owned by the agentd user) with a `.hb-root` marker.
- Checks paths. Install dirs must be under `/opt/` or `/usr/local/` and not a standard system dir such as `/usr/local/bin`. Existing ones must be root-owned and not group- or other-writable, and after the install nothing in them may be. The state root must be under `/var/lib/` or `/opt/`, and an existing non-empty one must already carry `.hb-root`.

`--user` defaults to `agentd`. Re-running it is safe. A non-default `--state-root` also needs `HB_STATE_ROOT` set to match, in `/etc/agentd/env` or the MCP `env` object.

## Profile Wiring

In `/etc/agentd/config.yaml`, add the `--mcp-config ...` argument to your existing Linux profile `command`:

```
--mcp-config '{"mcpServers":{"browser":{"command":"bash","args":["{{.PluginDir}}/skills/headless-browser/scripts/mcp-server.sh"],"env":{"AGENTD_SESSION_ID":"{{.SessionID}}"}}}}'
```

agentd renders `command` with Go text/template and runs the result with `bash -c`. The JSON's double quotes clash with a double-quoted YAML string, so write `command` as a folded block scalar (`>-`). For example:

```yaml
profiles:
  claude-opus:
    plugin_dir: /var/lib/agentd/plugins/claude-cadence
    command: >-
      claude --session-id {{.SessionID}} --model opus --plugin-dir {{.PluginDir}}
      --mcp-config '{"mcpServers":{"browser":{"command":"bash","args":["{{.PluginDir}}/skills/headless-browser/scripts/mcp-server.sh"],"env":{"AGENTD_SESSION_ID":"{{.SessionID}}"}}}}'
      --cwd {{.WorktreePath}} {{.ExtraArgs}}
```

Claude Code may not pass its full environment to stdio MCP servers, so the `env` entry hands the session id over explicitly. Put any `HB_*` override in that `env` object too, or host-wide in `/etc/agentd/env`.

The server is kept out of `.claude-plugin/plugin.json` on purpose, so macOS hosts and CI never start it.

The tools then appear as `call_mcp_tool browser/*`: `browser_navigate`, `browser_click`, `browser_type`, `browser_take_screenshot`, `browser_console_messages`, `browser_network_requests`, and the rest of the Playwright MCP set.

`mcp-server.sh` fails closed. If `/opt/agentd-browser/node_modules/.bin/playwright-mcp` is missing, it exits with "run install-host.sh". It never fetches code with npx at runtime.

## Session Usage

The MCP server starts the browser when the session starts. You rarely need the script. When you do:

```bash
B=/var/lib/agentd/plugins/claude-cadence/skills/headless-browser/scripts/browser.sh
bash "$B" status     # session, pid, port, cdp, profile; exit 1 if not running
bash "$B" start      # idempotent; --json for JSON
bash "$B" stop       # kill the browser and delete the profile
```

The session id comes from `AGENTD_SESSION_ID`. State lives in `/var/lib/agentd/browsers/<session>/`. `start` is locked per session, so the MCP wrapper and the agent can both call it safely. A second `start` waits for the first; a lock older than `HB_START_TIMEOUT`+10s is stolen, and `start` gives up after `HB_START_TIMEOUT`+15s.

## Human Takeover

Use this when a step needs a person: a test-account login, a CAPTCHA, an OAuth consent screen.

**Dedicated test accounts only.** Anything the human types is visible to the agent through page snapshots, network logs and browser storage. Never ask for a real personal or production login.

1. Run `bash "$B" takeover --reason "log in to staging as the QA test user"`.
2. Paste its output to the user and stop. Start your message with `NEEDS HUMAN:` so the lead watcher's log shows it. Say exactly what you are waiting for.
3. Wait for "continue". Then take a fresh snapshot of the page before you act. The page has changed.

The output names the real port and host:

```
NEEDS HUMAN: log in to staging as the QA test user
1. On your Mac: ssh -N -L 127.0.0.1:9333:127.0.0.1:<port> -- bootsy
2. Open chrome://inspect/#devices in Chrome, click Configure..., add localhost:9333
3. Under Remote Target, click "inspect" on the page (https://staging.example.com)
4. Do the step in the DevTools screencast, then tell the agent "continue"
5. When done, close the tunnel (Ctrl-C in the ssh terminal)
```

The page URL shows only scheme and host, capped at 200 characters. Paths, query strings and fragments can carry tokens (OAuth codes, `/reset/<token>`), so they are dropped. Pages that are not http(s), such as `data:` or `javascript:`, show as `(non-http page)`.

`HB_SSH_HOST` overrides the host (letters, digits, `.`, `_`, `@`, `-`). `HB_LOCAL_PORT` overrides 9333 (1024 to 65535).

## Cleanup Guarantees

Chromium never outlives its session. Its state dir can, briefly:

1. **agentd reap.** Chromium runs in the agent's process group (no setsid). agentd's Destroy SIGKILLs that group, Chromium and watchdog together. Nothing deletes the session dir on this path.
2. **Owner watchdog.** A watchdog checks the session leader every 5s. When the leader is gone but the watchdog survives, it kills Chromium and deletes the session dir.
3. **stop / sweep.** `browser.sh stop` ends this session's browser and deletes its dir. `browser.sh sweep` removes every session dir whose owner is dead. Every `start` runs a sweep first. Sweep is also safe from cron, but run it as the agentd user, not root: `browser.sh` only touches a state root owned by the calling uid, so a root cron job is refused.

So the process dies at session end. The directory goes at the next sweep, or earlier through the watchdog or `stop`. Until then `chromium.log` and `profile/` can hold page data (cookies, cache, history of the test session).

Deletion is guarded:

- `browser.sh` deletes only under a state root that holds the `.hb-root` marker, is owned by the session's uid, and is not group- or other-writable. It refuses a non-empty root without the marker.
- Sweep also removes start locks older than `HB_START_TIMEOUT`+30s.
- Sweep skips symlinked session dirs.
- `stop` and `sweep` kill a pid only if its command line still has this session's exact `--user-data-dir`. A reused pid is never killed.

## Security

- CDP has no authentication. It binds 127.0.0.1 only. Never bind 0.0.0.0. Never expose it through agent-hub.
- Chromium binds CDP to loopback by default anyway. The explicit `--remote-debugging-address=127.0.0.1` and the `ss` check are belt and braces.
- `start` checks the listener with `ss` and kills the browser if it binds anything else. On Linux a missing `ss` is an error. Check by hand with `ss -ltnp | grep <port>`.
- **Accepted risk: local users.** 127.0.0.1 CDP is reachable by any local user on the host. The skill assumes a single-tenant agent host such as bootsy. Do not use it on a shared multi-user host without a firewall owner rule.
- Profiles are throwaway: no real user cookies or credentials. Keeping a signed-in profile needs a separate decision and dedicated test accounts.
- Takeover goes through an SSH tunnel only, and is for dedicated test accounts only.
- Chromium gets its own `HOME` and XDG dirs under the session dir, and runs with `--disable-crash-reporter`.

## noVNC

Not implemented. The DevTools screencast cannot show popups, file pickers or native dialogs. See follow-up ticket #819.

## Troubleshooting

- **Chromium exits at start with "No usable sandbox".** On Ubuntu 23.10+ and 24.04 the usual cause is `kernel.apparmor_restrict_unprivileged_userns=1`. Preferred fix: an AppArmor profile that lets the Playwright Chromium create user namespaces:
  ```
  # /etc/apparmor.d/agentd-chromium
  abi <abi/4.0>,
  include <tunables/global>

  profile agentd-chromium /opt/ms-playwright/chromium-*/chrome-linux*/chrome flags=(unconfined) {
    userns,
    include if exists <local/agentd-chromium>
  }
  ```
  Load it with `sudo apparmor_parser -r /etc/apparmor.d/agentd-chromium`. The host-wide alternative is `sudo sysctl kernel.apparmor_restrict_unprivileged_userns=0`, persisted in `/etc/sysctl.d/`. systemd `NoNewPrivileges` also breaks the setuid sandbox; bootsy's drop-in disables it.
- **Last resort: `HB_NO_SANDBOX=1`.** Use it only for trusted QA URLs. Profiles have no env field, so an admin adds it to `/etc/agentd/env` (the unit's EnvironmentFile) and restarts agentd. `start` prints a warning while it is set.
- **Missing shared libraries, or "no Chromium found".** Re-run `install-host.sh`.
- **Snap Chromium.** On Ubuntu, `chromium` / `chromium-browser` from apt is often a snap shim. Snap confinement cannot use a profile under `/var/lib/agentd`. Use the Playwright build from `install-host.sh`; `browser.sh` searches it first.
- **"has no .hb-root marker".** The state root is non-empty and was not made by this skill. Point `HB_STATE_ROOT` elsewhere, or re-run `install-host.sh` for the default root.
- **Sessions of another uid swept as dead.** With `/proc` mounted `hidepid=2`, a process of another uid is hidden from both `/proc` and `ps`, so an owner of another uid looks dead to the watchdog and sweep. bootsy is not affected: the owner is always the agentd user, the same uid as the browser.
- **`agent_session_send` / `agent_session_find` fail with HTTP 401 "missing or invalid authorization header".** Not a browser problem, but it shows up first on a Linux host that also runs the hub, such as bootsy: a `remote-test` reply never reaches the caller. agentd's `hub.url` is `ws://127.0.0.1:4200/ws/agent`, so sessions get `AGENT_HUB_URL=http://127.0.0.1:4200/api/v1` and skip the Caddy proxy that adds the hub token. Fix: under `hub:` in `/etc/agentd/config.yaml`, set `api_url: "https://<HUB_URL>/api/v1"` (bootsy: `https://cadence.whatisbackdoor.com/api/v1`), then restart agentd. Sessions started before the restart keep the old URL. See the `agent-service` skill, Configuration.
- **Anything else.** Check `/var/lib/agentd/browsers/<session>/chromium.log`.

Other knobs: `HB_CHROMIUM` (explicit binary), `HB_START_TIMEOUT` (default 20s), `HB_WATCHDOG_INTERVAL` (default 5s), `HB_STATE_ROOT`, `HB_OWNER_PID`, `HB_MCP_BIN`, `HB_TOOLS_DIR`. `HB_FORCE_SS_CHECK` and `HB_LOCK_GRACE` are for tests only.

<!-- Generated by scripts/sync-agy.py from skills/headless-browser/SKILL.md. Do not edit by hand. -->
