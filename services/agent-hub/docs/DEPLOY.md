# Deploying agent-hub

agent-hub runs on bootsy as the systemd unit `agent-hub` (user `doki_pen`,
binary `/usr/local/bin/agent-hub`, config `/etc/agent-hub/config.yaml`, tokens
in `/etc/agent-hub/env`, mode 0600). A restart drops every agentd's hub
connection for a few seconds. Sessions keep running, and agentds reconnect on
their own.

## Automatic (default)

The **Deploy Issues UI + agent-hub** workflow (`.github/workflows/deploy-issues-ui.yml`)
deploys the hub and the UI together from the same commit whenever a push to
`main` touches `services/issues-ui/`, `services/agent-hub/` or
`services/shared/`. It can also be started by hand (`workflow_dispatch`), but
only from `main`: a dispatch from any other branch skips the hub deploy, and
the UI deploy with it. The UI and hub always run the same build, so the UI's
version check stays quiet (#809). Re-running an old workflow run redeploys
that old commit (a downgrade), and the UI with it.

Layout on bootsy:

| Path | Owner | Contents |
|---|---|---|
| `/srv/agent-hub/` | root, 0755 | `status` (latest deploy) and `results/<sha>-<run_id>-<attempt>` (one per request, kept 30 days), written only by root |
| `/srv/agent-hub/inbox/` | `github-runner` | `request` (`<sha> <run_id>-<attempt>`) and `releases/<sha>/agent-hub` |

How it works:

1. The `deploy-hub` job runs on a self-hosted runner on bootsy, as the
   unprivileged `github-runner` user. It builds the hub with
   `VERSION=<12-char sha>` and stages it in `inbox/releases/<sha>/agent-hub`.
   It then writes the sha and a token unique to the run attempt to
   `inbox/request`.
2. The root unit `agent-hub-autodeploy.path` sees the request and starts
   `agent-hub-autodeploy.service`, which runs `/usr/local/sbin/agent-hub-autodeploy`:
   - root never reads or writes anything in the inbox. The request and the
     release are read, and the release's `--version` is run, as `github-runner`,
     under timeouts. The version must name the requested sha and must not be
     dirty, and the binary may be at most 200 MiB;
   - if the same build is already running and healthy, it does nothing;
   - otherwise it refreshes `agent-hub.prev`, but only while the current hub
     is healthy. It then installs the new binary and restarts the hub;
   - it waits for `/api/v1/version` to report the new version. If that does
     not happen within 30s, it restores `.prev`, restarts and checks again.
     Any abort after the install (including a systemd timeout) restores
     `.prev` too;
   - a request written while a deploy runs is handled when it finishes,
     however it finishes.
3. The script writes the request's result to
   `/srv/agent-hub/results/<sha>-<token>`, which the job polls. A later
   request never overwrites it. The UI symlink swap (`deploy` job) runs
   only if the hub deployed.

Host requirements: systemd 253 or newer, for `TriggerLimitIntervalSec` on
the path unit (bootsy runs 260). The binary's directory (`/usr/local/bin`)
must be root-owned and not group- or world-writable, or the deploy refuses
with "binary directory is not root-only".

### Trust (accepted risk)

The runner user gets no sudo rights, and root treats the inbox as untrusted
(see the header of `install/autodeploy/agent-hub-autodeploy.sh`). The release,
though, is code that will run as the hub's service user (`doki_pen`, which
has passwordless sudo). Anything that can write the inbox as `github-runner`
can therefore get its binary run as the hub, provided it reports a matching
version string. That includes jobs of the other repos' runners on bootsy,
which share that Unix user. This is accepted because `github-runner` is already
in the `docker` group, which is root-equivalent on bootsy, so autodeploy does
not widen what those jobs can do. If that membership is ever removed, revisit
this. Give each repo's runners their own user, or have the workflow sign its
release with a key only this repo holds.

### One-time setup

```bash
bash services/agent-hub/install/install-autodeploy.sh            # bootsy, production paths
```

It installs the root script and the `.path`/`.service` units, creates the
root-owned spool with its `github-runner`-owned inbox, and enables the path
unit. Re-running is
safe. `--uninstall` removes the units and the script but keeps the spool. Pass
`--name`, `--spool`, `--hub-unit`, `--binary`, `--health-url`, `--script-path`
and `--units-dir /run/systemd/system` to install a throwaway copy for QA against
a throwaway hub unit (never the production one).

### Troubleshooting

- `cat /srv/agent-hub/status` (latest), or `ls -t /srv/agent-hub/results`
  for a given run. `state` is:
  - `ok`: deployed, or already running;
  - `rolled-back`: the new build did not come up healthy, or the deploy was
    aborted, and the previous binary is running again;
  - `failed`: usually nothing was changed, for example a bad request or a
    version mismatch. Read the message, because some failures happen after
    the install: there was no previous binary to restore, the restored hub is
    still unhealthy, or the deploy was killed during the restore;
  - `deploying`: in progress.
- `journalctl -u agent-hub-autodeploy` shows the script's log.
- `systemctl status agent-hub-autodeploy.path` must be `active`.
- To redeploy an earlier build, re-run the workflow for that commit. It
  rebuilds the release, and the five newest stay in the inbox.

## Manual

`make -C services/agent-hub deploy-hub` (`install/deploy.sh`) builds from the
local checkout, copies the binary over ssh, installs the config (only if
missing), the env file and the systemd unit, and restarts the hub. Use it for
first installs and for unit or config changes. It does not touch the
autodeploy units. `install/verify.sh` checks the service and the registered
agents.

Tests for the deploy scripts use PATH stubs, never a real deploy:
`bash services/agent-hub/install/test-autodeploy.sh`.
