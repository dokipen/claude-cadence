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
`services/shared/`. It can also be started by hand (`workflow_dispatch`). The
UI and hub always run the same build, so the UI's version check stays quiet
(#809).

How it works:

1. The `deploy-hub` job runs on a self-hosted runner on bootsy, as the
   unprivileged `github-runner` user. It builds the hub with
   `VERSION=<12-char sha>` and stages it in the runner-owned spool,
   `/srv/agent-hub/releases/<sha>/agent-hub`. It then writes the sha to
   `/srv/agent-hub/request`.
2. The root unit `agent-hub-autodeploy.path` sees the request and starts
   `agent-hub-autodeploy.service`, which runs `/usr/local/sbin/agent-hub-autodeploy`:
   - it reads the release as the hub's service user, never as root;
   - it checks that `--version` reports the requested sha and is not dirty;
   - it keeps the old binary as `agent-hub.prev`, installs the new one and
     restarts the hub;
   - it waits for `/api/v1/version` to report the new version, and if that
     does not happen within 30s it restores the old binary and restarts again.
3. The script writes `/srv/agent-hub/status`, which the job polls. The UI symlink
   swap (`deploy` job) runs only if the hub deployed.

The runner user gets no sudo rights. Everything in the spool is treated as
untrusted (see the header of `install/autodeploy/agent-hub-autodeploy.sh`).
The spool and the runner user are shared with the other repos' runners on
bootsy, and that user is in the `docker` group. The autodeploy design does not
widen that existing trust.

### One-time setup

```bash
bash services/agent-hub/install/install-autodeploy.sh            # bootsy, production paths
```

It installs the root script and the `.path`/`.service` units, creates the
spool owned by `github-runner`, and enables the path unit. Re-running is
safe. `--uninstall` removes the units and the script but keeps the spool. Pass
`--name`, `--spool`, `--hub-unit`, `--binary`, `--health-url`, `--script-path`
and `--units-dir /run/systemd/system` to install a throwaway copy for QA against
a throwaway hub unit (never the production one).

### Troubleshooting

- `cat /srv/agent-hub/status`. `state` is `ok`, `failed` (nothing was
  changed) or `rolled-back` (the new build did not come up healthy).
- `journalctl -u agent-hub-autodeploy` shows the script's log.
- `systemctl status agent-hub-autodeploy.path` must be `active`.
- To redeploy an earlier build, re-run the workflow for that commit. Its release
  may still be in the spool: the five newest are kept.

## Manual

`make -C services/agent-hub deploy-hub` (`install/deploy.sh`) builds from the
local checkout, copies the binary over ssh, installs the config (only if
missing), the env file and the systemd unit, and restarts the hub. Use it for
first installs and for unit or config changes. It does not touch the
autodeploy units. `install/verify.sh` checks the service and the registered
agents.

Tests for the deploy scripts use PATH stubs, never a real deploy:
`bash services/agent-hub/install/test-autodeploy.sh`.
