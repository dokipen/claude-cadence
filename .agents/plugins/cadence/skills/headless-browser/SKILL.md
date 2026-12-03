---
name: headless-browser
description: "Headless Chromium for agent sessions on Linux agentd hosts, driven through the Playwright MCP (call_mcp_tool browser/* tools). Use for web QA or any interactive web page from a Linux host, and to hand a browser step (test-account login, CAPTCHA, OAuth consent, file picker in headed mode) to a human over an SSH tunnel. On macOS use Claude in Chrome instead."
---

# Headless Browser

Each agentd session on a Linux host gets its own headless Chromium. CDP listens on 127.0.0.1 only. The profile is throwaway. The Playwright MCP drives it over CDP. An opt-in headed mode runs it on a virtual display instead, so a human can use file pickers, popups and native dialogs through noVNC.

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

It does five things:

- Installs `@playwright/mcp@0.0.86` into `/opt/agentd-browser` with `npm ci --ignore-scripts`, from this skill's committed `package.json` and `package-lock.json`.
- Installs Chromium and its system libraries into `/opt/ms-playwright` with the lockfile's own `playwright-core` (`install --with-deps chromium`). Nothing is fetched with npx.
- Installs `xvfb xauth openbox x11-utils x11vnc novnc websockify` with `apt-get update` and `apt-get install`, for headed mode. If apt-get fails it warns that headed mode is unavailable and carries on; without apt-get it prints the package names to install by hand. It disables and masks the distro's `novnc.service`, if there is one, so nothing else listens on 6080.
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

Claude Code may not pass its full environment to stdio MCP servers, so the `env` entry hands the session id over explicitly. Put any `HB_*` override in that `env` object too, or host-wide in `/etc/agentd/env`. For headed mode add `"HB_HEADED":"1"` there: `"env":{"AGENTD_SESSION_ID":"{{.SessionID}}","HB_HEADED":"1"}`.

The server is kept out of `.claude-plugin/plugin.json` on purpose, so macOS hosts and CI never start it.

The tools then appear as `call_mcp_tool browser/*`: `browser_navigate`, `browser_click`, `browser_type`, `browser_take_screenshot`, `browser_console_messages`, `browser_network_requests`, and the rest of the Playwright MCP set.

`mcp-server.sh` fails closed. If `/opt/agentd-browser/node_modules/.bin/playwright-mcp` is missing, it exits with "run install-host.sh". It never fetches code with npx at runtime.

## Session Usage

The MCP server starts the browser when the session starts. You rarely need the script. When you do:

```bash
B=/var/lib/agentd/plugins/claude-cadence/skills/headless-browser/scripts/browser.sh
bash "$B" status     # session, pid, port, cdp, profile, mode; exit 1 if not running
bash "$B" start      # idempotent; --json for JSON; --headed for headed mode
bash "$B" stop       # kill the browser (and headed helpers), delete the profile
```

A plain `start` reuses the running browser whatever its mode. `start --headed` (or `HB_HEADED=1`) against a running headless browser, or `HB_HEADED=0` against a headed one, fails: run `stop` first. The Playwright MCP stays bound to the old browser's CDP port, so for MCP use set `HB_HEADED` in the profile's MCP `env` and start a new session.

The session id comes from `AGENTD_SESSION_ID`. State lives in `/var/lib/agentd/browsers/<session>/`. `start` is locked per session, so the MCP wrapper and the agent can both call it safely. A second `start` waits for the first; a lock not touched for `HB_START_TIMEOUT`+10s is stolen (a headed start touches it after each slow phase), and the waiter gives up after `HB_START_TIMEOUT`+15s.

## Human Takeover

Use this when a step needs a person: a test-account login, a CAPTCHA, an OAuth consent screen.

**Dedicated test accounts only.** Anything the human types is visible to the agent through page snapshots, network logs and browser storage. Never ask for a real personal or production login.

1. Run `bash "$B" takeover --reason "log in to staging as the QA test user"`.
2. Paste its output to the user and stop. Start your message with `NEEDS HUMAN:` so the lead watcher's log shows it. Say exactly what you are waiting for.
3. Wait for "continue". Then take a fresh snapshot of the page before you act. The page has changed.

The output names the real port and host. Headless mode:

```
NEEDS HUMAN: log in to staging as the QA test user
1. On your Mac: ssh -N -L 127.0.0.1:9333:127.0.0.1:<port> -- bootsy
2. Open chrome://inspect/#devices in Chrome, click Configure..., add localhost:9333
3. Under Remote Target, click "inspect" on the page (https://staging.example.com)
4. Do the step in the DevTools screencast, then tell the agent "continue"
5. When done, close the tunnel (Ctrl-C in the ssh terminal)
```

The page URL shows only scheme and host, capped at 200 characters. Paths, query strings and fragments can carry tokens (OAuth codes, `/reset/<token>`), so they are dropped. Pages that are not http(s), such as `data:` or `javascript:`, show as `(non-http page)`.

Headed mode prints noVNC steps instead:

```
NEEDS HUMAN: attach the test PDF in the upload dialog
1. On your Mac: ssh -N -L 127.0.0.1:6080:127.0.0.1:<ws_port> -- bootsy
2. Open http://localhost:6080/vnc.html?autoconnect=1&resize=scale and enter the VNC password when asked:
   VNC password: <pw>
3. Do the step in the browser window (https://staging.example.com); file pickers, popups and dialogs show there. Then tell the agent "continue"
4. When done, close the tab and the tunnel (Ctrl-C in the ssh terminal)
```

`HB_SSH_HOST` overrides the host (letters, digits, `.`, `_`, `@`, `-`). `HB_LOCAL_PORT` overrides the local port, 9333 headless or 6080 headed (1024 to 65535).

## Cleanup Guarantees

Chromium, and in headed mode Xvfb, openbox, x11vnc and websockify, never outlive their session. The state dir can, briefly:

1. **agentd reap.** Chromium and the headed helpers run in the agent's process group (no setsid). agentd's Destroy SIGKILLs that group, all of them and the watchdog together. Nothing deletes the session dir on this path.
2. **Owner watchdog.** A watchdog checks the session leader every 5s. When the leader is gone but the watchdog survives, it kills Chromium and the helpers and deletes the session dir. When Chromium dies on its own, the watchdog stops the helpers and exits; the dir stays until the next `start`, `stop` or sweep.
3. **stop / sweep.** `browser.sh stop` ends this session's browser and deletes its dir. `browser.sh sweep` removes every session dir whose owner is dead. Every `start` runs a sweep first. Sweep is also safe from cron, but run it as the agentd user, not root: `browser.sh` only touches a state root owned by the calling uid, so a root cron job is refused.

So the process dies at session end. The directory goes at the next sweep, or earlier through the watchdog or `stop`. Until then `chromium.log` and `profile/` can hold page data (cookies, cache, history of the test session).

Deletion is guarded:

- `browser.sh` deletes only under a state root that holds the `.hb-root` marker, is owned by the session's uid, and is not group- or other-writable. It refuses a non-empty root without the marker.
- Sweep also removes start locks older than `HB_START_TIMEOUT`+30s.
- Sweep skips symlinked session dirs.
- `stop` and `sweep` kill a pid only if its command line still has this session's exact `--user-data-dir`. Headed helpers likewise: Xvfb by its `-auth <dir>/xauth`, x11vnc by its `-passwdfile <dir>/vncpass`, websockify by its `--log-file <dir>/websockify.log`. A reused pid is never killed.
- A `start` that fails at any step tears down everything it already started.

## Security

- CDP has no authentication. It binds 127.0.0.1 only. Never bind 0.0.0.0. Never expose it through agent-hub.
- Chromium binds CDP to loopback by default anyway. The explicit `--remote-debugging-address=127.0.0.1` and the `ss` check are belt and braces.
- `start` checks the listener with `ss` and kills the browser if it binds anything else. On Linux a missing `ss` is an error. Check by hand with `ss -ltnp | grep <port>`.
- **Accepted risk: local users.** 127.0.0.1 CDP is reachable by any local user on the host. The skill assumes a single-tenant agent host such as bootsy. Do not use it on a shared multi-user host without a firewall owner rule.
- Profiles are throwaway: no real user cookies or credentials. Keeping a signed-in profile needs a separate decision and dedicated test accounts.
- Takeover goes through an SSH tunnel only, and is for dedicated test accounts only.
- Chromium gets its own `HOME` and XDG dirs under the session dir, and runs with `--disable-crash-reporter`.
- **Headed mode.** x11vnc (`-localhost -noipv6 -rfbportv6 0`; without `-rfbportv6 0`, libvncserver also binds `[::1]:5900`) and websockify bind 127.0.0.1 only, and Xvfb runs with `-nolisten tcp`. `start` checks all five processes with `ss` and kills everything if any listens elsewhere. Xvfb only accepts clients holding the session's xauth cookie (`<dir>/xauth`, mode 600).
- The VNC password (8 random characters, `<dir>/vncpass`, mode 600) is defence in depth only. The human types it into noVNC's prompt; it is never in the URL or browser history. `takeover` prints it, so it reaches the agent transcript and the hub logs; `status` never prints it. CDP on loopback is already unauthenticated, so this falls under the single-tenant accepted risk above. Dedicated test accounts only.
- `HB_NOVNC_DIR` is served by websockify over the tunnel, so it must be an absolute path, not `/`, with no `..`, and hold `vnc.html`.

## Headed Mode (noVNC)

The DevTools screencast cannot show popups, file pickers or native dialogs. Headed mode can. It is Linux-only and off by default.

- **Enable:** `browser.sh start --headed`, or `HB_HEADED=1` (in the MCP `env` object for the Playwright MCP). `HB_HEADED=0` forces headless.
- **What runs**, all in the session's process group, all on 127.0.0.1:
  - `Xvfb :N -screen 0 1280x800x24 -nolisten tcp -auth <dir>/xauth`, on the first free display from `:99` (unix socket only, no TCP). A display is taken when its `/tmp/.X<N>-lock` names a live pid or its abstract socket `@/tmp/.X11-unix/X<N>` is in `/proc/net/unix`. A lock naming a dead pid and a leftover socket file are reclaimed. Readiness accepts the abstract socket alone, so a private `/tmp` (no `/tmp/.X11-unix`) works. A display lost to a race is retried on the next.
  - openbox on that display (`--sm-disable --config-file <dir>/openbox-rc.xml`). Without a window manager, GTK dialogs such as the file chooser are drawn without their Open/Cancel buttons, so a file pick cannot be finished. It is locked down for the VNC user: its root menu is an empty per-session `openbox-menu.xml`, `XDG_CONFIG_DIRS` points into the session so no system `menu.xml` or autostart is read (the data dirs keep `/usr/share`, for themes), `SESSION_MANAGER`, `DBUS_SESSION_BUS_ADDRESS` and `XDG_RUNTIME_DIR` are removed, and its built-in bindings (focus, raise, lower, Alt-Tab, Alt-F4) run no programs. `start` waits until the root window names it (`xprop`, from `x11-utils`), or without `xprop` until it has run for half a second.
  - Chromium without `--headless`, at 0,0 and 1280x800, with `DISPLAY` and `XAUTHORITY` set. CDP as in headless mode.
  - x11vnc on the first free port in 5900-5999, password from `<dir>/vncpass`.
  - websockify serving noVNC on the first free port in 6080-6179, proxying to x11vnc.
- **State files** in the session dir: `mode`, `display`, `vnc_port`, `ws_port`, `xauth`, `vncpass`, `openbox-rc.xml`, `openbox-menu.xml`, `xvfb.pid`, `openbox.pid`, `x11vnc.pid`, `websockify.pid`, and `xvfb.log`, `openbox.log`, `x11vnc.log`, `websockify.log`.
- `status` and `start` print `mode`, `display`, `vnc_port`, `ws_port` and `helpers=ok|down` (also in `--json`). `takeover` prints the noVNC steps above and fails while `helpers=down`. A `start` that reuses a headed browser with helpers down warns but still reuses it, since the Playwright MCP is bound to its CDP port.
- Check by hand: `ss -ltnp` must show the CDP, VNC and websockify ports on `127.0.0.1` only, and nothing for Xvfb or openbox.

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
- **"headed mode needs: ...".** Xvfb, xauth, openbox, x11vnc, websockify, noVNC (`vnc.html` in `/usr/share/novnc` or `/usr/share/webapps/novnc`) or `ss` is missing. Re-run `install-host.sh`, or set `HB_NOVNC_DIR` / the `HB_XVFB`-style overrides below. `install-host.sh` installs these only with apt. On Arch, run `pacman -Syu xorg-server-xvfb xorg-xauth openbox xorg-xprop x11vnc` (all in `extra`), then install the AUR package `novnc` (for example `yay -S novnc`), which pulls in the AUR `websockify` and puts `vnc.html` in `/usr/share/webapps/novnc`. Without the AUR, use `pipx install websockify` (set `HB_WEBSOCKIFY` if it is not on agentd's PATH) and a `git clone` of noVNC (set `HB_NOVNC_DIR`).
- **Headed: a file chooser has no Open/Cancel buttons.** openbox is not running. Check `openbox.log`; `status` shows `helpers=down`. `stop` and `start --headed` again.
- **Headed: Enter in the file chooser does nothing.** Over noVNC, Enter in the GTK location entry does not confirm (seen on bootsy). Type or pick the path, then click **Open**.
- **Headed: noVNC does not connect.** Check `x11vnc.log`, `websockify.log` and `xvfb.log` in the session dir. `status` shows `helpers=down` and `takeover` fails if Xvfb, openbox, x11vnc or websockify is gone; then `stop` and `start --headed` again.
- **Headed start is slower.** Each of the four steps waits up to `HB_START_TIMEOUT`. A concurrent `start` gives up after `HB_START_TIMEOUT`+15s.
- **`agent_session_send` / `agent_session_find` fail with HTTP 401 "missing or invalid authorization header".** Not a browser problem, but it shows up first on a Linux host that also runs the hub, such as bootsy: a `remote-test` reply never reaches the caller. agentd's `hub.url` is `ws://127.0.0.1:4200/ws/agent`, so sessions get `AGENT_HUB_URL=http://127.0.0.1:4200/api/v1` and skip the Caddy proxy that adds the hub token. Fix: under `hub:` in `/etc/agentd/config.yaml`, set `api_url: "https://<HUB_URL>/api/v1"` (bootsy: `https://cadence.whatisbackdoor.com/api/v1`), then restart agentd. Sessions started before the restart keep the old URL. See the `agent-service` skill, Configuration.
- **Anything else.** Check `/var/lib/agentd/browsers/<session>/chromium.log`.

Other knobs: `HB_CHROMIUM` (explicit binary), `HB_START_TIMEOUT` (default 20s), `HB_WATCHDOG_INTERVAL` (default 5s), `HB_STATE_ROOT`, `HB_OWNER_PID`, `HB_MCP_BIN`, `HB_TOOLS_DIR`, `HB_HEADED`, `HB_NOVNC_DIR` (see Security), and `HB_XVFB`, `HB_XAUTH`, `HB_OPENBOX`, `HB_X11VNC`, `HB_WEBSOCKIFY` (explicit binaries; default: PATH), `HB_XPROP` (optional; empty disables the xprop readiness check). `HB_FORCE_SS_CHECK`, `HB_LOCK_GRACE`, `HB_X11_DIR`, `HB_X_LOCK_DIR` and `HB_PROC_NET_UNIX` are for tests only.

<!-- Generated by scripts/sync-agy.py from skills/headless-browser/SKILL.md. Do not edit by hand. -->
