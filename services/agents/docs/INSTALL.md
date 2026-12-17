# agentd Installation and Operations Guide

`agentd` is a service for managing AI agent sessions. This guide covers
installation, configuration, and day-to-day operation.

---

## 1. System Requirements

**Supported operating systems:** macOS, Linux

| Dependency | Required | Notes |
|---|---|---|
| Go 1.21+ | Build only | Not needed if using a pre-built binary |
| git | Yes | Worktree and repo management |
| vault CLI | No | Secret injection for private repos |

---

## 2. Building

```bash
cd services/agents
make build
# Produces: ./agentd
```

If Go is unavailable, the `install/install.sh` script can drive the build automatically when run from the source tree.

`./agentd` and `./agentd-linux` (and `services/agent-hub/agent-hub{,-linux}`) are
gitignored build artefacts. `install/deploy.sh` in both services always rebuilds them
from the current checkout before installing, so a stale binary left in the service
directory is never shipped, and prints the installed version (`--version`) when done.
Go is therefore required on the machine running the deploy.

---

## 3. Installation

### Interactive installer (recommended)

The installer handles binary placement, user creation, directory setup, config
generation, and service registration in one step.

```bash
cd services/agents
./install/install.sh
```

The script detects the platform (macOS or Linux), checks prerequisites, prompts for
configuration values, and registers `agentd` as a launchd agent (macOS) or systemd
service (Linux).

### Manual installation

1. Build the binary: `make build`
2. Copy to a directory on your `$PATH`: `sudo cp agentd /usr/local/bin/agentd`
3. Create a config file (see Section 4)
4. Run directly or register as a service (see Section 10)

---

## 4. Configuration

### Config file location

agentd looks for its configuration in the following order:

1. Path given by `--config <path>` flag
2. Path in the `AGENTD_CONFIG` environment variable
3. `~/.config/agentd/config.yaml` (default)

Copy the example config as a starting point:

```bash
cp services/agents/config.example.yaml ~/.config/agentd/config.yaml
```

### Full configuration reference

```yaml
# Network binding
host: "127.0.0.1"   # default: 127.0.0.1

# Root directory for git clones and worktrees (required for git/worktree features)
root_dir: "/var/lib/agentd"

# Logging
log:
  level: "info"    # default: "info"  — debug, info, warn, error
  format: "json"   # default: "json"  — json, text

# Stale session cleanup
cleanup:
  stale_session_ttl: "24h"   # default: "24h" — destroy stopped sessions after this duration
  check_interval: "5m"       # default: "5m"  — how often to scan for stale sessions

# Authentication
auth:
  mode: "none"           # default: "none" — "none" or "token"
  token: ""              # shared bearer token (token mode)
  token_env_var: ""      # env var to read the token from (takes priority over token)

# HashiCorp Vault integration (optional — omit entire block if unused)
vault:
  address: "https://vault.example.com"
  auth_method: "token"        # "token" or "approle"

  # Token auth
  token: ""               # inline token (not recommended for production)
  token_env_var: ""       # env var override; falls back to VAULT_TOKEN if empty

  # AppRole auth
  role_id: ""
  secret_id: ""
  secret_id_env_var: ""   # env var override for secret_id

# Agent hub (optional — omit entire block if unused; see section 10)
hub:
  url: "wss://hub.example.com/ws/agent"
  name: "my-agentd"
  token_env_var: "HUB_AGENT_TOKEN"
  api_url: ""            # optional — hub REST base injected into sessions as AGENT_HUB_URL;
                         # derived from url when empty
  identity_file: ""      # optional — Ed25519 identity key (absolute path, mode 0600);
                         # default: <session.dir>/hub-identity.key (see section 10)

# Agent profiles
profiles:
  my-agent:
    repo: "https://github.com/org/project.git"
    command: "claude --model sonnet --permission-mode accept --cwd {{.WorktreePath}} {{.ExtraArgs}}"
    description: "Claude Code agent"
    vault_secret: ""   # optional — Vault path for repo credentials
    harness: ""        # optional — agent CLI it runs (claude, agy, codex, gemini, ...); default: inferred from the command (see "Harness")
    inherit_env: []    # optional — agentd credential env vars this profile may still inherit (see "Session environment: stripped credential variables")

```

### Configuration constraints

- `root_dir` is required whenever profiles use worktrees or repo cloning.
- Binding to a non-loopback address (`host` other than `127.0.0.1`, `localhost`, or
  `::1`) requires `auth.mode` to be `"token"`. The service will refuse to start if
  this constraint is violated.
- At least one profile must be defined.
- Every profile must have a non-empty `command`.
- A profile with `vault_secret` set requires a `vault` block in the config.
- `ttyd.advertise_address` (and the whole `ttyd:` block) is **deprecated**. Terminal
  connections use the hub relay by default; remove `ttyd:` from configs carried over
  from older installs. A stale address (e.g. an old DHCP lease) used to break terminal
  connects. If the address cannot be bound, agentd now logs an error and falls back to
  relay mode. `install/deploy.sh` strips the block on local deploys and warns on remote ones.

---

## 5. Running

```bash
# Using --config flag
agentd --config ~/.config/agentd/config.yaml

# Using environment variable
AGENTD_CONFIG=~/.config/agentd/config.yaml agentd
```

agentd logs to stderr in JSON format by default. Use a process supervisor or service
manager to capture and rotate logs.

---

## 6. Profile Configuration

Profiles define which agent command to run and against which repository. Each profile
name becomes an identifier used in API calls.

### Command template variables

Profile `command` strings are Go templates evaluated at session start:

| Variable | Description |
|---|---|
| `{{.WorktreePath}}` | Absolute path of the checked-out worktree |
| `{{.PluginDir}}` | Plugin directory from profile config (empty if not set) |
| `{{.ExtraArgs}}` | Additional arguments passed by the caller at session creation |
| `{{.SessionName}}` | Human-readable session name |
| `{{.SessionID}}` | Unique session UUID |

Use `{{if .PluginDir}}` conditionals to omit flags when the variable is unset.

### Plugin directory

`plugin_dir` must be a checkout used **only** as the plugin. Never point it at a repo that agents edit, or at anything under `<root_dir>/repos`. Auto mode blocks edits inside the loaded plugin, so leads working in that repo could not edit it, and agentd warns about such a `plugin_dir` at startup. Use a separate clone, for example `<root_dir>/plugins/claude-cadence` on `main`.

When `plugin_dir` is a git checkout, agentd fast-forwards it to its upstream at startup and then every `plugin_sync.interval` (default `5m`, `"0"` disables, otherwise at least `5s`). It never discards local changes. A checkout that is dirty, ahead, diverged or has no upstream is left alone and logged as `plugin checkout NOT updated`, with a hint for fixing it by hand.

Claude Code and Antigravity (`agy`) profiles can share one `plugin_dir`. Claude loads it with `--plugin-dir {{.PluginDir}}`; `agy` has no such flag and loads `<plugin_dir>/.agents/plugins/cadence/` in place with `--add-dir {{.PluginDir}}`. Both pick up each fast-forward on their next session, with no reinstall. Unlike `--plugin-dir`, `--add-dir` makes the clone a workspace directory of the `agy` session, so treat it as writable from there. Mount it read-only in a sandbox to harden this; the agent-service skill has the details.

Only a plain, dedicated clone is updated. agentd refuses, and logs the reason, when `plugin_dir` is a subdirectory of a larger checkout, a linked worktree, or under `<root_dir>/repos`. It also refuses when the clone has `.git/info/attributes` or any local git config key that can run a program (`credential.helper`, `core.sshCommand`, `filter.*`, `include.path`, ...). Git runs with hooks disabled and a minimal environment. Plugin updates need git 2.31 or newer. See the agent-service skill for the full key allowlist and other details.

```yaml
plugin_sync:
  interval: "5m"
```

### Harness

agentd reports each profile's harness, the agent CLI it runs, to agent-hub, which shows it as `harness` in the profile info from `GET /api/v1/agents`. The ticket watcher uses it to read a session's screen and answer its dialogs with that CLI's rules, so an Antigravity profile need not be named `agy` or `*-agy`.

When `harness:` is unset, agentd infers it from the command's binary: the first word, after any `env` (and its options), `exec` and `NAME=value` words, with its path removed. `claude`, `agy`, `codex` and `gemini` are recognized, so `agy{{if .PluginDir}} ...` is `agy` and `/opt/bin/claude ...` is `claude`. Any other binary, such as a `bwrap` wrapper or a script, reports no harness, and the watcher falls back to the profile name. Set `harness:` for such a profile:

```yaml
  sandboxed-agy:
    command: "bwrap ... -- agy {{.ExtraArgs}}"
    harness: agy
```

`harness:` is a lowercase name of up to 32 letters, digits, `-` or `_`. Shell profiles (`type: shell`) report a harness only when it is set. An older agentd ignores the key and reports no harness.

### Examples

```yaml
profiles:
  # Claude Code reviewer with plugin support
  claude-reviewer:
    repo: "https://github.com/org/project.git"
    command: "claude --model sonnet --permission-mode accept{{if .PluginDir}} --plugin-dir {{.PluginDir}}{{end}} --cwd {{.WorktreePath}} {{.ExtraArgs}}"
    plugin_dir: "/opt/cadence/plugin"
    description: "Claude Code reviewer"

  # Claude Opus for complex tasks
  claude-opus:
    repo: "https://github.com/org/project.git"
    command: "claude --model opus --permission-mode accept{{if .PluginDir}} --plugin-dir {{.PluginDir}}{{end}} --cwd {{.WorktreePath}} {{.ExtraArgs}}"
    plugin_dir: "/opt/cadence/plugin"
    description: "Claude Opus agent"

  # Antigravity (agy): no --plugin-dir flag; --add-dir loads
  # <plugin_dir>/.agents/plugins/cadence/ in place from the same clone.
  # See the agent-service skill for the caveats (ISSUES_API_URL, root AGENTS.md).
  agy-agent:
    repo: "https://github.com/org/project.git"
    command: "agy{{if .PluginDir}} --add-dir {{.PluginDir}}{{end}} {{.ExtraArgs}}"
    plugin_dir: "/opt/cadence/plugin"
    description: "Antigravity (agy) agent"

  # Custom agent script (no plugin)
  my-agent:
    repo: "https://github.com/org/project.git"
    command: "/usr/local/bin/my-agent --session {{.SessionID}} --dir {{.WorktreePath}} {{.ExtraArgs}}"
    description: "Custom agent"
```

---

## 7. Authentication

By default (`auth.mode: "none"`) the service accepts all connections without
credentials. This is safe when `agentd` is bound to localhost and accessed only by
trusted local processes.

### Token authentication

Set `auth.mode` to `"token"` and supply a token:

```yaml
auth:
  mode: "token"
  token_env_var: "AGENTD_TOKEN"   # preferred — read token from environment
```

Or inline (not recommended for shared configs):

```yaml
auth:
  mode: "token"
  token: "my-secret-token"
```

Token authentication is required whenever `agentd` is bound to a non-loopback
interface.

---

## 8. Git Credential Configuration

agentd can authenticate git operations using the GitHub CLI (`gh`) credential helper.
This is the recommended approach for GitHub repositories, as it reuses the existing
`gh auth login` session without requiring Vault.

### Setup

1. **Install and authenticate gh:**
   ```bash
   brew install gh   # macOS
   gh auth login
   ```

2. **Configure git to use gh as a credential helper** (add to `~/.gitconfig` or
   the service account's gitconfig):
   ```
   [credential "https://github.com"]
       helper = gh auth git-credential
   ```
   Or globally:
   ```bash
   git config --global credential.helper "gh auth git-credential"
   ```

3. **Ensure gh is on PATH for the agentd service:**
   - **macOS (launchd):** The installer automatically detects `gh`'s location and
     adds it to the `EnvironmentVariables.PATH` in the launchd plist. Re-run
     `install/install.sh` if `gh` was installed after initial setup.
   - **Linux (systemd):** Add `PATH=/path/to/gh/bin:...` to the environment file
     referenced by `EnvironmentFile` in the service unit (typically `/etc/agentd/env`).

4. **Omit `vault_secret` from your profile** — no token injection needed when
   the gh credential helper is configured.

### How it works

When agentd runs a git clone or fetch, it sets up the command environment to include
`gh`'s parent directory on `PATH`. Combined with the `credential.helper` in
`~/.gitconfig`, git automatically calls `gh auth git-credential` to obtain tokens.
No credentials are written to config files or temp files.

### Vault as an alternative

Vault integration (Section 9) remains available for:
- Non-GitHub hosts requiring token management
- Organizations that centrally manage repository credentials
- Environments where `gh` is not available on the service host

When a profile specifies `vault_secret`, Vault credentials take precedence over the
gh credential helper for that profile's git operations.

---

## 9. Vault Integration

HashiCorp Vault is used to supply credentials for private repositories at session
start time. When a profile specifies `vault_secret`, agentd fetches the secret from
Vault before cloning the repo.

### When to use Vault

- Profiles that clone private repositories requiring authentication tokens
- Environments where credentials must not be stored in config files

### Token authentication

```yaml
vault:
  address: "https://vault.example.com"
  auth_method: "token"
  token_env_var: "VAULT_TOKEN"   # standard Vault env var; used by default
```

### AppRole authentication

AppRole is suitable for automated deployments where a human-interactive token is not
available:

```yaml
vault:
  address: "https://vault.example.com"
  auth_method: "approle"
  role_id: "xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx"
  secret_id_env_var: "VAULT_SECRET_ID"   # inject secret_id at runtime
```

### Profile vault_secret field

```yaml
profiles:
  private-agent:
    repo: "https://github.com/org/private-repo.git"
    command: "claude --cwd {{.WorktreePath}} {{.ExtraArgs}}"
    vault_secret: "secret/data/agentd/github/private-repo"
```

The value is the Vault KV path from which agentd reads credentials before cloning.

---

## 10. Agent Hub Integration

agentd can optionally connect to a central agent-hub, making it visible and dispatchable from the issues UI. The hub block is optional — agentd runs standalone without it.

### Configuration

Add a `hub:` block to `config.yaml`:

```yaml
hub:
  url: "wss://cadence.whatisbackdoor.com/ws/agent"
  name: "mbp-bob"              # unique identifier for this machine
  token_env_var: "HUB_AGENT_TOKEN"  # read token from environment (recommended)
  reconnect_interval: "5s"    # default: 5s
```

The `token_env_var` field names an environment variable that holds the hub authentication token. This avoids embedding secrets directly in the config file. You can also set `token` inline (not recommended for production).

### Agent identity key

The hub token is shared by every agentd, so it does not prove which agent is connecting. agentd also holds an Ed25519 identity key and proves possession of it each time it registers; the hub pins `hub.name` to the first key it sees for that name, and from then on refuses that name from any other key (see "Agent Identity" in `services/agent-hub/docs/PLAN.md`).

```yaml
hub:
  identity_file: "/var/lib/agentd/hub-identity.key"   # optional
```

- **Default:** `<session.dir>/hub-identity.key`. agentd creates the key (mode 0600, parent directory 0700 if missing) on first start. Must be an absolute path.
- **Keep it out of a wipeable `session.dir`:** if `session.dir` may be wiped (cleanup scripts, reinstalls, a tmpfs), set an explicit `hub.identity_file` outside it, e.g. `/var/lib/agentd/hub-identity.key`. Wiping the key makes agentd generate a new one, and once the hub has pinned the name the agent is locked out until an operator re-pins it (below).
- **Permissions:** the file holds a private key. agentd refuses to start if it is readable by group or others (`chmod 600` it) or is corrupt. Back it up with the host, or plan to re-key (below) if the host is rebuilt.
- **Upgrade note:** this is a behavior change. Earlier agentd versions had no key file; from this version a corrupt or loose-permission key file is a **startup failure** (agentd exits and the log names the file), not a warning. A key file agentd creates itself is always correct; check any file you copied in or restored from backup.
- **Recovering from a corrupt key file:** if agentd refuses to start because the key file is corrupt or truncated (for example after a crash during first creation on a filesystem without hard links), the key is unusable and cannot be repaired. Delete the file, then start agentd (or run `agentd identity --config ...`) **as the agentd service user** so it creates a new key. If the hub had already pinned the name, it now refuses the new key: have the hub operator re-pin the name with `agent-hub pins pin NAME KEY` (the key printed by `agentd identity`) or clear it with `agent-hub pins release NAME` (see the re-key steps below).
- **No identity:** with neither `hub.identity_file` nor `session.dir` set, agentd sends no identity and logs a warning. A hub in `transitional` mode accepts it for a name that is not pinned; a hub in `required` mode refuses it.
- **Remote config writes** cannot change the effective key path; edit it on the agentd host.
- **Older hub:** a hub that predates identity ignores it; agentd still connects and logs a warning that the hub does not verify agent identity.

Print this agent's public key (creating the key if missing) with:

```bash
agentd identity --config /path/to/config.yaml
```

The base64 public key goes to stdout and the key file's path to stderr, so `KEY=$(agentd identity --config ...)` captures just the key. **Run it as the agentd service user** (e.g. `sudo -u agentd agentd identity --config ...`): a key created by root would be root-owned and mode 0600, so the agentd service could not read it. Run as root, `agentd identity` prints an existing key but refuses to create a missing one.

**Recommended rollout.** To turn on identity enforcement without locking anyone out:

1. Upgrade agentd on every host (the hub can stay in `transitional` mode meanwhile).
2. On each host, run `agentd identity --config ...` as the agentd service user and record the printed key with the host's `hub.name`.
3. On the hub host, as the hub service user, pre-pin each name: `agent-hub pins --config /etc/agent-hub/config.yaml pin NAME KEY`. Pre-pinning means a name is never pinned by whichever agentd happens to register first.
4. Check every agent registers with its key verified, then switch the hub to `required`.

**"agent name NAME is bound to a different identity key; an operator must release or re-pin it (agent-hub pins release NAME)"** (agentd logs `registration rejected: agent name NAME ...` and "hub rejected this agent's identity"; the hub logs the pinned and presented key fingerprints): the hub has NAME pinned to another key. This happens after a host rebuild or a lost/replaced key file, or when two agentds use the same `hub.name`. If two hosts share a name, give one a unique `hub.name`. If the host legitimately has a new key, re-key it on the hub (as the hub's service user):

```bash
# on the agentd host
agentd identity --config /path/to/config.yaml
# on the hub host
agent-hub pins --config /etc/agent-hub/config.yaml pin NAME <key printed above>
# or: agent-hub pins --config /etc/agent-hub/config.yaml release NAME   (next registration pins the new key)
```

agentd keeps retrying, so it registers on its next reconnect attempt. A similar error, "agent name NAME is bound to an identity key and this agentd sent no identity; upgrade agentd or ...", means NAME is pinned but this agentd sent no key: upgrade agentd or set `hub.identity_file`/`session.dir`. agentd logs the re-pin guidance only for these two messages; other identity errors (e.g. "identity pin store unavailable") are hub-side faults to fix on the hub, not by re-pinning.

### Session environment: `AGENT_HUB_URL`

When a hub is configured, agentd sets `AGENT_HUB_URL` in every new session's environment, alongside `AGENTD_SESSION_ID`. It holds the hub REST base URL (including `/api/v1`), which the `agent-hub-mcp` tools (`agent_session_find`, `agent_session_send`) use to reach the hub without per-profile configuration.

The value comes from `hub.api_url` when set. Otherwise agentd derives it from `hub.url`:

| `hub.url` | `AGENT_HUB_URL` |
|-----------|-----------------|
| `wss://hub.example.com/ws/agent` | `https://hub.example.com/api/v1` |
| `ws://127.0.0.1:4200/ws/agent` | `http://127.0.0.1:4200/api/v1` |
| `wss://hub.example.com/prefix/ws/agent` | `https://hub.example.com/prefix/api/v1` |

`ws` becomes `http` and `wss` becomes `https` (`http`/`https` are kept). A trailing `/ws/agent` is replaced with `/api/v1`, and any path before it is kept as a prefix. Credentials, query and fragment are dropped. Set `hub.api_url` (an `http(s)` URL without credentials, query or fragment) when the REST API is served somewhere the derivation cannot predict; agentd refuses to start if it is invalid. If `hub.url` cannot be converted, agentd logs a warning and does not inject the variable.

Notes:

- Without a `hub:` block, agentd does not set `AGENT_HUB_URL` (a value already in agentd's own environment is still inherited, as with any variable).
- `AGENT_HUB_URL` is reserved like `AGENTD_SESSION_ID` (whether or not a hub is configured, case-insensitively): a create-session request that sets it in `env` is rejected, and the injected value overrides inherited and Vault-provided values.
- `CADENCE_API_URL` is reserved in request `env` too, because `agent-hub-mcp` falls back to it when `AGENT_HUB_URL` is absent. agentd never sets it; a value in agentd's own environment or a Vault secret still reaches sessions.
- `HUB_API_TOKEN` is **not** injected. agentd's hub token is an agent credential and stays out of session environments. If your hub requires a token for its REST API, provide `HUB_API_TOKEN` to sessions yourself (e.g. from a Vault secret or agentd's service environment).
- `hub.api_url`, like `hub.url`, cannot be changed through remote config writes; edit it on the agentd host.
- **agentd on the hub's own host.** If `hub.url` points at the hub directly (`ws://127.0.0.1:4200/ws/agent`), the derived `AGENT_HUB_URL` (`http://127.0.0.1:4200/api/v1`) skips the reverse proxy too. When the hub runs with `auth.mode: token` and the proxy is what adds the REST token (as `infrastructure/install-caddy-site.sh` does), sessions on that host then get `HTTP 401 missing or invalid authorization header` from `agent_session_find` / `agent_session_send`, while sessions on other hosts work. Set `hub.api_url` to the proxied URL, e.g. `api_url: "https://cadence.example.com/api/v1"`, and restart agentd; sessions started before the restart keep the old value (#842). Sessions then act with the proxy's REST token, the same authority sessions on other hosts already have through it, and the token itself stays out of their environment. Sender identity for messages still comes from the session token.

### Session environment: stripped credential variables

Sessions start from agentd's own environment (so `PATH`, `HOME` and the like carry over), **except** the variables agentd reads its own credentials from. agentd removes these from every session's inherited environment:

| Variable | When stripped |
|----------|---------------|
| `VAULT_TOKEN` | Always (agentd's default Vault token variable) |
| the name in `vault.token_env_var` | When a `vault:` block sets it |
| the name in `vault.secret_id_env_var` | When a `vault:` block sets it |
| the name in `hub.token_env_var` (e.g. `HUB_AGENT_TOKEN`) | When a `hub:` block sets it |
| the name in `auth.token_env_var` (e.g. `AGENTD_TOKEN`) | When set |

Names match exactly (case-sensitively). The list is computed from the config when agentd starts. Variables with other names, including `HUB_API_TOKEN` when it is not one of the names above, are inherited as before. The same variables are also kept from agentd's git subprocesses (clone, fetch, worktree) and any hooks or credential helpers they run. Remote config writes cannot change the `*_env_var` names above, since renaming one would stop the old variable being stripped.

Limits:

- Stripping applies when a session is created. A session that was already running (including one that survives an agentd restart or upgrade) keeps the environment it started with.
- This is hygiene against accidental inheritance, not an isolation boundary. Sessions run as agentd's user, so a session process can still read agentd's environment (`/proc/<pid>/environ` on Linux, `ps eww` on macOS) and agentd's config file. Literal `token`, `secret_id` and `role_id` values in the config are not affected by stripping. Run agentd as a separate user if sessions must not be able to reach its credentials.

A profile that legitimately needs one of these values can get it in either of two ways:

- **`inherit_env`** — list the variable names in the profile, and its sessions inherit them from agentd's environment unchanged:

  ```yaml
  profiles:
    vault-tool:
      command: "my-vault-tool"
      inherit_env: [VAULT_TOKEN]
  ```

  `inherit_env` takes effect for sessions created after agentd restarts. Like `hub.url` and `vault.address`, it cannot be changed through remote config writes; edit it on the agentd host.

- **Explicit value** — a Vault secret on the profile (`vault_secret`) or the create-session request's `env` may set the variable; explicit values are never stripped.

### Installing with hub support

The interactive installer prompts for hub configuration:

```
==> Hub configuration (optional — connects this agent to an agent-hub)
Connect this agent to an agent-hub? [y/N]: y
Hub WebSocket URL [wss://cadence.whatisbackdoor.com/ws/agent]:
Agent name (identifier for this machine) [mbp-bob]:
Hub agent token (input hidden):
```

When you answer `y`, the installer adds the `hub:` block to `config.yaml` and sets `HUB_AGENT_TOKEN` in the launchd plist (macOS) so the token is injected into the service environment automatically.

### Manual token injection (macOS)

If you install manually or need to rotate the token, edit the plist at `~/Library/LaunchAgents/com.cadence.agentd.plist` and update the `HUB_AGENT_TOKEN` value under `EnvironmentVariables`:

```xml
<key>EnvironmentVariables</key>
<dict>
    <key>HUB_AGENT_TOKEN</key>
    <string>your-token-here</string>
</dict>
```

Reload the service after editing:

```bash
launchctl bootout "gui/$(id -u)/com.cadence.agentd"
launchctl bootstrap "gui/$(id -u)" ~/Library/LaunchAgents/com.cadence.agentd.plist
```

On Linux, write the token to the environment file (default `/etc/agentd/env`):

```bash
echo "HUB_AGENT_TOKEN=your-token-here" | sudo tee /etc/agentd/env
sudo chmod 600 /etc/agentd/env
sudo systemctl restart agentd   # ends sessions without a PTY holder (section 11)
```

### Security: allowed_origins (required for production)

The agent-hub's terminal WebSocket endpoint checks the browser `Origin` header against
the `allowed_origins` list in the agent-hub config. When `allowed_origins` is empty, the
check is skipped and terminal WebSocket connections are accepted from any browser origin
(CSRF risk).

**For production deployments, `allowed_origins` must be set** in the agent-hub config to
the URL(s) of the frontend served by your reverse proxy. Wildcard origins (e.g., `["*"]`)
are explicitly disallowed and will cause agent-hub to refuse to start.

```yaml
allowed_origins:
  - "https://your-cadence-domain.example.com"
```

agent-hub emits a startup warning when `allowed_origins` is unset and the server is
bound to a non-loopback address. The dev container config (`config.container.yaml`)
ships with `allowed_origins: ["http://localhost"]`.

### Verifying hub registration

After the service starts, verify the agent appears in the hub:

```bash
curl -s -H "Authorization: Bearer $HUB_API_TOKEN" \
  https://cadence.whatisbackdoor.com/api/v1/agents | jq '.[].name'
```

The agent's name (e.g. `"mbp-bob"`) should appear with `"status": "online"`. It will then be visible and dispatchable from the issues UI.

---

## 11. Session Lifecycle, Restarts and Cleanup

agentd automatically tracks session state. When a PTY session stops (the agent
process exits), the session transitions to a stopped state. The cleanup subsystem
runs on a configurable interval and destroys stopped sessions that have been idle
longer than `stale_session_ttl`.

```yaml
cleanup:
  stale_session_ttl: "24h"   # how long to keep stopped sessions before destroying them
  check_interval: "5m"       # how often to run the cleanup scan
```

### Sessions across an agentd restart

When `session.dir` is set, each session runs under a small **PTY holder**
process (`agentd __pty-holder`, #700). The holder owns the session's
terminal, is the agent's parent, and runs in its own session and process
group. When agentd stops, it only detaches from its holders. The next agentd
reconnects to them and restores the session with the same agent pid. Scrollback
is preserved too: the holder keeps buffering output while agentd is down. A
session's persisted record (`<session.dir>/<id>.json`) has `holder_socket` and
`holder_pid` when it has a holder.

Each holder writes its own errors, and any crash report, to a `<hash>.log`
file next to its `<hash>.sock` in the holder dir (mode 0600). When agentd loses
a holder it quotes the end of that log in its own warning. The log is removed
when the session is destroyed or the holder is swept.

agentd records every holder dir it has used in `<session.dir>/holder-dirs.state`.
If you change `pty.holder_dir`, sessions whose holders sit in the old dir are
still reconnected, and unclaimed holders there are still stopped at startup.
New sessions use the new dir. If you change `session.dir` itself, the old
sessions are not restored at all. Stop their holders by hand first:
`pkill -f '__pty-holder'` stops every holder, so run it only when no session
should survive.

Sessions **without** a holder lose their terminal when agentd stops. Claude
Code exits within seconds once the terminal master closes (#698). Processes
that ignore the hangup, such as a shell loop, keep running orphaned. The next
agentd restores them as `running` with no terminal: attaching fails, and after
`cleanup.no_pty_hold` (default 1h) the session is marked as an error. Its
process is not killed, so end it by hand (`kill -TERM -- -<agent_pid>`). A
session has no holder when:

- **it was started before the upgrade that introduced the holder.** The first
  deploy or install of a holder-capable agentd closes these sessions'
  terminals, and every session started afterwards has a holder.
- **the holder could not be used.** If the socket path under the holder dir is
  too long for a unix socket (about 104 bytes), agentd logs an error and falls
  back to in-process terminals. Set `pty.holder_dir` to a short absolute path
  to avoid that.
- **`session.dir` is not set.** Holders are only used together with session
  persistence.

What happens to a session that **has** a holder:

| Event | macOS (launchd) | Linux (systemd) |
|---|---|---|
| agentd SIGTERM / SIGKILL, no supervisor | survives (verified, #700) | survives (verified, #700) |
| `launchctl kickstart -k` | survives (verified, #702) | n/a |
| `launchctl bootout` + `bootstrap` | survives (verified, #702) | n/a |
| `systemctl restart`, `stop` + `start` | n/a | survives (verified, #702, `KillMode=process`) |
| `deploy.sh` | local: survives (verified, #702, sandbox deploy) | `--host`: not run end to end; its stop/restart and binary swap were verified separately |
| `install.sh` over an existing install | not run end to end; uses `bootout` + `bootstrap` | not run end to end; uses `daemon-reload` + `restart` |
| `uninstall.sh` | asks; see below | asks; see below |
| laptop sleep / wake | survives (verified, #737) | not tested |
| agentd crash, restarted by the supervisor | same as the supervised rows | same as the supervised rows |

**systemd:** the unit sets `KillMode=process` (#701). Holders live in agentd's
cgroup, and the default `control-group` mode would kill them on every stop.
Hosts provisioned before that change get the setting on their next
`deploy.sh --host` (as a drop-in, `agentd.service.d/10-killmode.conf`) or
`install.sh`. Both reload the unit definition *before* stopping agentd, so the
upgrade that introduces `KillMode=process` already spares holder sessions.
Sessions without a holder still lose their terminal, as above.

**Binary upgrades:** holders keep running the agentd binary they started
from. `deploy.sh` and `install.sh` therefore install the new binary under a
temporary name and rename it into place, never overwriting the running file.
If you replace the binary by hand, do the same (`install`, or `cp` to a temp
file then `mv`). On macOS an in-place `cp` invalidates the running file's code
signature, and launchd then kills the new agentd at every start
(`OS_REASON_CODESIGNING`). On Linux the `cp` fails with "Text file busy". With `KillMode=process`,
systemd logs `Found left-over process … Ignoring.` once per surviving process
on each start. That is expected.

**Upgrading an `install.sh` install on macOS (#810):** `deploy.sh --name <agent>`
(no `--host`) detects a plist that `install.sh` rendered (`<dir>/agentd --config
<config>`) and upgrades that install in place. It replaces the binary at the
plist's path, restarts the existing launchd job, and leaves the plist, config,
root_dir, hub URL and `HUB_AGENT_TOKEN` unchanged. It does not use ssh, and
`--hub-url`, `--hub-host` and any handed-over token are ignored. To rotate the
token, edit the plist (see "Manual token injection" in section 10). When the
binary's dir is root-owned (`/usr/local/bin`), it uses cached sudo credentials or
prompts for sudo on a terminal. Without a terminal (for example with `--detach`),
it stops before changing anything and prints the commands to run by hand.
macOS keeps sudo credentials per terminal, so cached credentials in the calling
terminal may not reach the `--detach` child. The child then stops with the
`needs root` message before anything is stopped. Unless sudo is `NOPASSWD`,
run the deploy in the foreground (from a terminal, or from a session with a
PTY holder) instead of with `--detach`. When it needs sudo, it
refuses a binary path that runs through a symlink not owned by root. It always
refuses a binary that is not a regular file and a plist that has neither shape,
and leaves them untouched.

In both local shapes, `deploy.sh` settles sudo, stages the new binary next to
the old one, and edits the config before it stops agentd. After the stop, only
the rename into place (and, for a `deploy.sh` install, its env, start script and
plist writes) remains. If one of those fails and the deploy had booted the job
out, it bootstraps the plist again so agentd is not left stopped. A job that was
not loaded stays unloaded.

**launchd:** the plist needs no change. Holders call `setsid`, and launchd does
not signal processes outside agentd's process group when it stops the job.

**Sleep/wake (#737):** sleep does not restart agentd. agentd and its sessions
are suspended with the machine and resume on wake. While the machine sleeps,
the hub marks the agent `offline`. After `agent_ttl` (default 5m) it evicts the
agent, and its sessions are unlisted until agentd reconnects after wake. That
takes about 2s on a local network, and up to the 30s reconnect backoff
otherwise.

**On startup** agentd restores the persisted records. A session whose holder
answers, and whose holder reports the persisted `agent_pid`, comes back
`running`. A session whose process is gone is marked stopped (and removed by
the stale-session cleanup after `stale_session_ttl`). A session interrupted
mid-create is marked as an error. A holder that no restored session claims is
killed, and stale holder sockets are removed.

### Restart guard (`deploy.sh`, `install.sh`) and shutdown log

`deploy.sh` (local, and `--host` over ssh + sudo) and `install.sh` read the
persisted session files under `session.dir` before they stop agentd:

- Live sessions **with** a live holder are listed as "will keep running across
  the restart" and do not block. A holder counts as live only if its persisted
  `holder_pid` is alive and runs `agentd __pty-holder`, and its
  `holder_socket` exists.
- Live sessions **without** a holder make the script refuse, unless `--force`
  is given. With `--force` they are listed and then lose their terminal, as
  described above.
- If the probe itself fails (for example ssh or sudo errors), the script
  refuses unless `--force` is given. If `session.dir` is not configured, it
  warns and continues.

Set `session.dir` to an absolute path: `~/` paths cannot be resolved when the
service user differs from the invoker.

When agentd receives a shutdown signal, it logs holder sessions at INFO
(`detaching from live sessions; their PTY holders keep them running`) and any
others at WARN (`… no PTY holder; their terminal closes …`). agentd decides
from the session record alone (a holder socket is recorded). It does not probe
the holder, so a session whose holder has died is still logged at INFO. The
deploy/install guard checks liveness and is the stricter of the two.

`uninstall.sh` stops the service, which no longer ends sessions. Before
stopping, it lists live sessions and asks whether to terminate them: TERM to
each agent's process group, then KILL after 5s. The default is to leave them
running, unsupervised. A terminated session's holder exits on its own within
10 minutes.

---

## 12. Service Management

The interactive installer registers agentd as a system service automatically. For
manual setups, use the templates in `install/`.

### macOS — launchd

```bash
# Install (done by install.sh, shown for reference)
launchctl bootstrap "gui/$(id -u)" ~/Library/LaunchAgents/com.cadence.agentd.plist

# Start / stop
launchctl kickstart -k "gui/$(id -u)/com.cadence.agentd"   # ends sessions without a PTY holder (section 11)
launchctl bootout "gui/$(id -u)/com.cadence.agentd"

# View logs (launchd redirects stdout/stderr to files configured in the plist)
tail -f ~/Library/Logs/agentd/agentd.stderr.log
```

The plist template (`install/agentd.plist.tmpl`) sets `KeepAlive` and `RunAtLoad`,
so agentd starts at login and restarts automatically on failure. It sets no
`AbandonProcessGroup`. None is needed, because PTY holders run in their own
process group (`setsid`), outside the job's group that launchd signals on stop.

It also sets `ProcessType` to `Interactive` (#864), and so does `deploy.sh`'s own
plist. Without it launchd runs agentd as a daemon (`spawn type = daemon (3)`),
whose threads run at priority 20, below ordinary user work (31). Under heavy load
(CI builds, Xcode, VMs) agentd then stalls for seconds and misses the hub's
liveness checks, and the hub drops the connection ("liveness check failed").
Sessions inherit agentd's tier, so with the key they compete equally with other
work on the host.

**Existing installs.** Only new installs get the key: `deploy.sh` keeps an
existing `install.sh` plist as it is. To add it by hand on an existing macOS
install (as your own user, not with sudo: a root-owned plist in
`~/Library/LaunchAgents` is rejected by launchd):

```bash
plist=~/Library/LaunchAgents/com.cadence.agentd.plist
# Chained: if the key is already set (insert fails) or the plist does not
# lint, nothing is restarted. kickstart -k does not re-read the plist;
# bootout + bootstrap does.
cp -p "$plist" "$plist.bak" &&
  plutil -insert ProcessType -string Interactive "$plist" &&
  plutil -lint "$plist" &&
  launchctl bootout "gui/$(id -u)/com.cadence.agentd" &&
  launchctl bootstrap "gui/$(id -u)" "$plist"
launchctl print "gui/$(id -u)/com.cadence.agentd" | grep 'spawn type'   # spawn type = interactive (4)
```

agentd is down between `bootout` and `bootstrap`. If `bootstrap` fails, it stays
stopped: restore the backup (`mv "$plist.bak" "$plist"`) and bootstrap again.
Remove the backup once agentd is running; it holds `HUB_AGENT_TOKEN`.

Restarting agentd this way ends sessions without a PTY holder (section 11), and
sessions that survive it can lose Local Network access on macOS (see
Troubleshooting), so do it when no sessions you care about are running. Nothing
automates this step.

### Linux — systemd

```bash
# Enable and start (done by install.sh, shown for reference)
sudo systemctl enable agentd
sudo systemctl start agentd

# Control
sudo systemctl stop agentd
sudo systemctl restart agentd   # ends sessions without a PTY holder (section 11)

# View logs
journalctl -u agentd -f
```

The systemd unit template (`install/agentd.service.tmpl`) sets `Restart=on-failure`
with a 5-second restart delay. Logs go to the journal (`SyslogIdentifier=agentd`).
It sets `KillMode=process` (#701), so `stop` and `restart` signal only agentd's
main process and leave PTY holders and session processes running. Units written
before this change get it from `deploy.sh --host` as the drop-in
`/etc/systemd/system/agentd.service.d/10-killmode.conf`. Check with
`systemctl show agentd -p KillMode`.

### Deploying from inside an agentd session

Agents run inside agentd sessions. If the calling session has no PTY holder
(section 11), a foreground `deploy.sh` kills its own caller when it stops
agentd. If the script dies between "stop" and "install", agentd stays down. A
session with a holder survives the restart, and so does a foreground deploy
run from it.

So when `$AGENTD_SESSION_ID` is set and the deploy isn't `--detach`ed,
`deploy.sh` checks the live sessions before it stops anything. It refuses if
the calling session is listed without a holder, on this host for a local
deploy or on the target host for a remote one (`--host`). It also refuses
when the live-session check fails or isn't configured (local or remote), or,
locally, when the caller's session file exists but the check skipped it,
because it can't tell whether the caller has a holder. Only the caller's own
`(<id>, ...)` group counts, so a session whose name contains the caller's id
can't stand in for it. `--force` does not override this
refusal. A caller that has a holder, or that isn't a session of the agentd
being deployed, deploys in the foreground. Otherwise use `--detach`:

```bash
bash install/deploy.sh --name mac --detach --force
# ==> Log: ~/.local/state/agentd-deploy/deploy-20261202-020000.log
# DEPLOY_LOG=/Users/you/.local/state/agentd-deploy/deploy-20261202-020000.log
```

`--detach` runs the same deploy **exactly once**, outside the caller's process
tree and outside the agentd service, and writes its output to the printed log:

- **macOS**: a one-shot launchd job (`com.cadence.agentd-deploy`) with `RunAtLoad`
  and `LaunchOnlyOnce`, and **no `KeepAlive`**. A finished job is replaced on the
  next `--detach`; while one is still running, a new `--detach` is refused.
- **Linux**: `systemd-run --user --collect --unit=com.cadence.agentd-deploy-<ts>`.
  This needs a user systemd manager (`loginctl enable-linger <user>`).

The live-session check runs before detaching, so a missing `--force` fails
immediately. The listing marks the calling session. If it has no PTY holder, it
ends when agentd restarts: read the log from a new session afterwards.

> **Never use `launchctl submit` for one-shot jobs.** Submitted jobs are
> KeepAlive: launchd re-runs the command every time it exits. A submitted
> deploy restarts agentd in a loop (27 times in one incident), until the job is
> removed with `launchctl remove`. That incident predates the PTY holder, and
> every session died on each restart.

The guard only checks the `$AGENTD_SESSION_ID` environment variable. Anything
that clears it (`env -i`, `sudo`, `ssh localhost`) bypasses the refusal and
leaves only the live-session check, which `--force` overrides.

For testing, deploy.sh honors sandbox overrides. Set all five of `AGENTD_LABEL`,
`AGENTD_BIN_DIR`, `AGENTD_CONFIG_DIR`, `AGENTD_ROOT_DIR` and `AGENTD_PLIST_DIR`,
or none of them; a partial set is refused. With the overrides set, the
stale-process kill only matches the sandbox binary. A sandbox plist in the
`install.sh` shape is adopted only when its binary and config dirs resolve (with
symlinks followed) to paths under the sandbox dir (the parent of
`AGENTD_PLIST_DIR`), and that dir must not resolve to `/`. `AGENTD_DEPLOY_PLUTIL`
(testing only) replaces `plutil`; naming a missing command tests the python3
fallback. `AGENTD_DEPLOY_LABEL` and
`AGENTD_DEPLOY_LOG_DIR` move the detach job, and `AGENTD_DEPLOY_HUB_TOKEN` skips
the ssh token read; `--detach` hands that token to the child in a 0600 file,
never through argv or the environment. See the header of `install/deploy.sh`.
`install/test-deploy.sh` covers all of this with stubbed `launchctl`,
`systemd-run`, `ssh` and `make`.

### Uninstalling

```bash
./install/uninstall.sh
```

---

## 13. Reverse Proxy (Caddy)

A shared Caddyfile in `infrastructure/Caddyfile` provides a single entry point for both the issues and agents services. See the [Caddy setup section](../../../infrastructure/README.md) for full details.

When running behind Caddy, agent-hub traffic is proxied through the configured routes. See the [infrastructure README](../../../infrastructure/README.md) for details.

---

## 14. Troubleshooting

### Permission errors on root_dir

agentd needs read/write access to `root_dir` and its subdirectories. Check ownership:

```bash
ls -la /var/lib/agentd
sudo chown -R agentd:agentd /var/lib/agentd
```

### Authentication rejected

Verify the token matches what was configured and that the `Authorization` header
is formatted correctly: `Bearer <token>` (case-sensitive).

### Enabling debug logging

Set `log.level` to `"debug"` in the config and restart the service. This produces
verbose output for all PTY interactions and session state transitions.

```yaml
log:
  level: "debug"
  format: "text"   # "text" is easier to read in a terminal; use "json" for log aggregators
```

### Local Network permission blocked (macOS)

**Symptom:** The hub connection fails with:

```
dial tcp 192.168.x.x:443: connect: no route to host
```

even though the host is otherwise reachable on the LAN. Processes started inside agent sessions fail the same way: Node reports `EHOSTUNREACH`, the `issues` CLI `fetch failed`, the issues MCP server "Authentication failed". Apple binaries such as `curl` still work, because they are exempt.

**Cause:** macOS requires explicit permission for processes to access local network hosts. Interactive terminal processes inherit the terminal's Local Network permission, but launchd agents must be independently approved, and every process an agent session starts is attributed to agentd. macOS may silently deny connections without prompting. It tracks the agent by its code signature, so an ad-hoc signed build (a bare cdhash that changes on every build) loses the permission on every deploy.

**Prevention:** `deploy.sh` signs agentd on macOS with a stable Apple identity and the identifier `com.cadence.agentd` (`AGENTD_CODESIGN_IDENTITY`, default: the first Apple Development, else Developer ID Application identity in the keychain), so the permission survives redeploys. Check with `codesign -d -r - ~/bin/agentd`: a bare `cdhash H"…"` means ad-hoc. See `skills/deploy-agentd/SKILL.md`.

- **Which identity.** Apple Development is preferred. Its certificate renews yearly, and a renewal may change the designated requirement, which needs a one-time re-enable of Local Network. A Developer ID key is a distribution key. Use it only by naming it in `AGENTD_CODESIGN_IDENTITY`.
- **Keychain prompt.** The first use of a key can raise a "codesign wants to access key" dialog. **Allow** means a prompt on each deploy. **Always Allow** lets any local process running as that user, agent sessions included, sign with that key without a prompt. For unattended deploys, use a dedicated, non-distribution identity.
- **No silent downgrade.** If signing with an identity fails or times out (`AGENTD_CODESIGN_TIMEOUT`, default 60 s), the deploy refuses before agentd is stopped when the identity was named explicitly or the installed binary is identity-signed. It also refuses when no identity is found but the installed binary is identity-signed. `AGENTD_CODESIGN_ALLOW_ADHOC=1` allows the ad-hoc fallback. `AGENTD_CODESIGN_IDENTITY=-` asks for ad-hoc on purpose; the permission then resets on every deploy.

**Fix:** Open **System Settings > Privacy & Security > Local Network** and enable access for `agentd`. If it does not appear by name, look for `a.out` — the default identifier for unsigned Go binaries.

After granting permission, restart the service:

```bash
launchctl kickstart -k "gui/$(id -u)/com.cadence.agentd"   # ends sessions without a PTY holder (section 11)
```
