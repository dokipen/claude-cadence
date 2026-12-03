# Spike: Antigravity (`agy`) Plugin Runtime Facts

**Issue:** #824 (milestone: `milestone:823-agy-compatibility`, anchor: #823)
**Date:** 2026-12-03
**CLI Version Tested:** `agy 1.5.23` (macOS)

## Purpose

Empirically verify Antigravity (`agy`) plugin loading, MCP server runtime behavior, custom subagent tool allowlists, and slash-command expansion before implementing Tickets #825 (generator/bundle), #826 (staging/install + MCP CI), #827 (config precedence), #829 (docs), and #830 (`agentd` `agy` plugin sync).

## Summary of Findings

| Question | Verified Fact (`agy 1.5.23`) | Impact on Downstream Tickets |
|---|---|---|
| **1. In-place plugin loading** | No `--plugin-dir` flag. Workspace `.agents/plugins.json` and workspace symlinks **cannot** escape the workspace root. **`agy --add-dir <plugin_dir>` loads `<plugin_dir>/.agents/plugins/<name>/` 100% in place** from any consumer repo. | **#830 (`agentd`):** Pass `{{if .PluginDir}} --add-dir {{.PluginDir}}{{end}}` on `agy` profiles — zero global config mutation, zero stale snapshots, works natively with `pluginsync` fast-forward. **#825 (caveat):** `--add-dir` also loads `<plugin_dir>/AGENTS.md` into consumer repos, so keep `claude-cadence`-only rules scoped (or omit root `AGENTS.md`). |
| **2. MCP tool namespacing & subagent `tools:`** | Plugin MCP tools are lazy tools invoked via `call_mcp_tool` with `ServerName: "<plugin-name>_<server-name>"` (e.g., `cadence_issues-mcp`) and raw `ToolName` (e.g., `ticket_get`). Built-in `tools:` YAML-list allowlist **enforces read-only** (`edit_file`/`write_file` blocked), while CSV `tools:` and invalid `model:` tiers (e.g. `sonnet`) cause the loader to skip the agent. However, `call_mcp_tool` + all plugin MCP tools remain visible even with `mcpServers: []`. | **#825 (`sync-agy.py` & `check-agy-agent-tools.sh`):** Emit YAML-list `tools:` and `model: inherit\|flash\|pro`; map each agent's Claude `tools:` list (preserving read-only on `code-reviewer`, `security-engineer`, `performance-engineer`, and `ticket-refiner`, and `search_web` only on `claude-specialist`). Do **not** rely on frontmatter to restrict `ticket_create` per subagent (keep prompt guardrails, or add a `PreToolUse` hook on `call_mcp_tool` later). |
| **3. MCP server env & `cwd`** | Parent/session env vars (verified via `TEST_ISSUES_API_URL`, `TEST_AGENT_HUB_URL`, `TEST_AGENTD_TOKEN_SOCKET` proxy vars — confirming `*_TOKEN*` vars are not stripped) are inherited verbatim. Setting `"VAR": ""` in `mcp_config.json` **blanks out** the parent env var. **`process.cwd()` inside a plugin stdio MCP server is `$PLUGIN_ROOT`**, not the consumer workspace, and no consumer workspace-dir env var is injected. | **#825 / #826:** Never put URLs or empty-string env entries in `mcp_config.json`. **#826 / #827 / #829:** Under `agy`, `issues-mcp` cannot find a consumer repo's `CLAUDE.md`/`AGENTS.md`/`GEMINI.md` via `process.cwd()` — setting `ISSUES_API_URL` in session env or `apiUrl` in `~/.issues-cli/config.json` is required. |
| **4. Slash commands & subagents** | Plugin skills in `skills/<name>/SKILL.md` expand as `/<name>` slash commands (including in `-p` print mode). `agents/*.md` with `subagent: true`, `mainAgent: false` register cleanly with `invoke_subagent`. `agy plugin validate --strict --json` runs offline with zero auth. | **#825 / #826:** Merge `commands/*` (excluding `lead-watch`/`refine-watch`) and `skills/*` into `.agents/plugins/cadence/skills/`. `agy plugin validate --strict` works offline in CI wherever `agy` is installed. |

---

## Validated Plugin Layout & Manifest Syntax

The following layout and files passed `agy plugin validate --strict --json` offline with exit code `0` (0 errors, 0 warnings; 1 non-blocking `note` suggesting an optional `"logo"` field) and loaded live in `agy 1.5.23`:

```text
<plugin_dir>/
├── services/<server>/dist/index.js
└── .agents/
    └── plugins/
        └── <plugin_name>/
            ├── plugin.json             # Plugin root manifest (or .antigravity-plugin/plugin.json)
            ├── mcp_config.json         # Standalone MCP server config
            ├── rules/
            │   └── AGENTS.md           # Always-on plugin rules
            ├── agents/
            │   └── <agent_name>.md     # Custom subagents (YAML-list tools:, model: inherit|flash|pro)
            └── skills/
                └── <skill_name>/
                    └── SKILL.md        # Slash-invocable skills (/<skill_name>)
```

**`plugin.json`** (at plugin root):

```json
{
  "$schema": "https://antigravity.google/schemas/v1/plugin.json",
  "name": "spike-cadence",
  "displayName": "Spike Cadence",
  "version": "0.1.0",
  "description": "Temporary spike plugin to verify Antigravity runtime behavior.",
  "suggestedPrompts": ["Run /spike-hello"]
}
```

**`mcp_config.json`** (at plugin root; omit `env` keys rather than leaving `""` placeholders):

```json
{
  "mcpServers": {
    "echo-mcp": {
      "command": "node",
      "args": ["${PLUGIN_ROOT}/../../../services/echo-mcp/dist/index.js"]
    }
  }
}
```

**`plugins.json`** (tested at `<consumer_repo>/.agents/plugins.json`; rejected by workspace-root containment when pointing outside `<consumer_repo>`):

```json
{
  "entries": [
    { "path": "/abs/path/to/plugin-clone/.agents/plugins" }
  ]
}
```

---

## Detailed Test Results

All tests used throwaway fixtures outside the repo: a `plugin-clone/` containing `.agents/plugins/spike-cadence/` and `services/echo-mcp/dist/index.js` (a zero-dependency stdio MCP server exposing `echo_env` and `echo_secret`), plus separate git repos simulating consumer repositories.

### 1. In-Place Plugin Loading & CLI Flags

- **`agy --help` (v1.5.23):** No `--plugin-dir` flag exists. Relevant flags: `--add-dir` (repeatable), `--settings` (session-only JSON settings), `--log-file`, `-p` / `--print`, `--dangerously-skip-permissions`.
- **`agy plugin validate --json .` on repo root:** Fails with exit code 1:
  > `no plugin.json found at the plugin root or in .antigravity-plugin or .gemini-plugin. This looks like a Claude Code plugin: 'plugin install' converts it, but it doesn't load as is`
- **`agy plugin validate --strict --json <plugin-dir>` on native bundle:** Exits `0` offline (0 errors, 0 warnings; 1 non-blocking `note` suggesting an optional `"logo"` field). Detected `agents: 2`, `mcpServers: 1`, `rules: 1`, `skills: 1`.
- **Direct workspace `.agents/plugins/<name>/` (inside `plugin-clone/`):** Loaded in place — MCP server, `rules/AGENTS.md`, `skills/spike-hello`, and both `agents/*.md` subagents loaded cleanly.
- **Workspace `.agents/plugins.json` pointing outside workspace (`consumer-repo/` -> `plugin-clone/.agents/plugins`):** **Rejected** by the loader (`customization.go:655`):
  > `Failed to resolve path ".../plugin-clone/.agents/plugins": path ".../plugin-clone/.agents/plugins" escapes workspace root ".../consumer-repo"`
- **Workspace symlink (`consumer-symlink/.agents/plugins/spike-cadence` -> `plugin-clone/...`):** **Not loaded** (same workspace-root containment boundary).
- **`agy --add-dir <plugin_clone>` from clean `consumer-clean/`:** **Loaded 100% in place!**
  - `spike-cadence_echo-mcp/echo_env` started from `${PLUGIN_ROOT}/../../../services/echo-mcp/dist/index.js` and answered tool calls.
  - `rules/AGENTS.md` (`SPIKE_RULE_MARKER=loaded-from-in-place-plugin`) was injected.
  - `skills/spike-hello` appeared in `<skills>` and executed via `/spike-hello`.
  - `agents/spike-reviewer.md` and `agents/spike-writer.md` appeared in `<subagents>` (`spike-reviewer` invoked via `invoke_subagent`).
- **Side effects & caveats of `--add-dir <plugin_clone>`:**
  - A sentinel `AGENTS.md` placed at `<plugin_clone>/AGENTS.md` **was also loaded** into `consumer-clean/` (`ROOT_AGENTS_MD_SENTINEL=from-plugin-clone-root`). Keep cross-repo workflow rules in `.agents/plugins/cadence/rules/AGENTS.md`, and either omit a root `AGENTS.md` or explicitly scope it to "only when editing the `claude-cadence` repository itself."
  - Root `CLAUDE.md` was not tested in the fixture (Antigravity docs state only `AGENTS.md` and `GEMINI.md` are auto-discovered); #825 should confirm that `claude-cadence`'s root `CLAUDE.md` is ignored under `--add-dir`.
  - When an `agy` session runs inside a `claude-cadence` worktree itself with `--add-dir {{.PluginDir}}`, both the worktree and `<plugin_dir>` contain `.agents/plugins/cadence/`; #830 should verify plugin deduplication/precedence in that self-repo case.
- **Global `~/.gemini/config/plugins.json`:** Documented as supporting absolute paths outside the workspace, but could not be tested in isolation via `HOME=<temp>` because `agy` OAuth credentials are bound to the real `HOME`/Keychain. Regardless, `--add-dir {{.PluginDir}}` is strictly better for `agentd` (per-session scoped, no global config mutation, no stale copies).

### 2. MCP Tool Namespacing & Subagent `tools:` Allowlists

- **MCP server & tool naming:**
  - Server name: `<plugin-name>_<server-key>` (verified: `spike-cadence_echo-mcp`; for Cadence: `cadence_issues-mcp` and `cadence_agent-hub-mcp`).
  - Tool invocation: lazy tools dispatched through the generic `call_mcp_tool` tool with `ServerName` and raw `ToolName` (`echo_env`, `echo_secret`; for Cadence: `ticket_get`, `ticket_list`, `agent_session_find`, etc.), with schemas cached under `~/.gemini/antigravity-cli/mcp/<server>/<tool>.json`.
- **Frontmatter format requirements (`agy plugin validate --strict`):**
  - **`tools:` must be a YAML list (`[]string`).** Claude's single-line CSV form (`tools: read_file, run_command`) fails validation and is skipped at runtime:
    > `cannot unmarshal !!str 'read_fi...' into []string. The loader skips this agent`
  - **`model:` must be an AGY tier (`inherit`, `flash_lite`, `flash`, `pro`).** `model: sonnet` fails validation and is skipped at runtime:
    > `Invalid model tier sonnet. The loader skips this agent`
  - `agy plugin validate` does **not** fail on unknown tool names inside a YAML-list `tools:` (runtime filters against actual tool names), so `.github/scripts/check-agy-agent-tools.sh` (#825) should validate against the known AGY built-in tool names (`read_file`, `edit_file`, `write_file`, `run_command`, `search_web`).
- **Built-in `tools:` allowlist enforcement (verified live on `spike-reviewer` and `spike-nomcp`; `spike-writer` was verified as registered in `<subagents>` and validated via `agy plugin validate --strict`):**
  - `spike-reviewer.md` (`tools: [read_file, run_command]`) received: `read_file`, `run_command`, plus always-present infrastructure tools (`manage_task`, `send_message`, `call_mcp_tool`, `list_resources`, `read_resource`). Confirmed **`edit_file` and `write_file` were NOT available**.
  - `spike-nomcp.md` (`tools: [read_file]`, `mcpServers: []`) received: `read_file`, plus `manage_task`, `send_message`, `call_mcp_tool`, `list_resources`, `read_resource`.
- **Subagent MCP tool visibility (important security finding):**
  - Even with `tools: [read_file]` and `mcpServers: []`, `spike-nomcp` still saw `call_mcp_tool` and **both** lazy tools (`echo_env` and `echo_secret`) on `spike-cadence_echo-mcp`.
  - **Implication for #825:** `agy 1.5.23` enforces file-edit read-only restrictions via `tools:` (omitting `edit_file`/`write_file`), but does **not** filter individual plugin MCP tools per subagent via frontmatter. Non-`ticket-refiner` agents rely on prompt guardrails not to call `ticket_create` (or, if hard enforcement is needed in a follow-up, a `PreToolUse` hook in `hooks.json` matching `call_mcp_tool`).

### 3. MCP Server Environment & Working Directory

Observed output from `echo_env` when launched from `consumer-clean/` with `--add-dir plugin-clone` and parent env `TEST_ISSUES_API_URL=http://127.0.0.1:4999`, `TEST_AGENT_HUB_URL=http://127.0.0.1:4200/api/v1`, `TEST_AGENTD_TOKEN_SOCKET=/tmp/fake-agentd.sock`, `TEST_EMPTY_VAR=from-parent-env` (using `TEST_`-prefixed proxy vars to avoid colliding with live session env, with `"TEST_EMPTY_VAR": ""` in `mcp_config.json`):

```json
{
  "cwd": ".../plugin-clone/.agents/plugins/spike-cadence",
  "PLUGIN_ROOT": ".../plugin-clone/.agents/plugins/spike-cadence",
  "PLUGIN_DATA": null,
  "TEST_ISSUES_API_URL": "http://127.0.0.1:4999",
  "TEST_AGENT_HUB_URL": "http://127.0.0.1:4200/api/v1",
  "TEST_AGENTD_TOKEN_SOCKET": "/tmp/fake-agentd.sock",
  "TEST_EMPTY_VAR": "",
  "TEST_EMPTY_VAR_IN_ENV": true
}
```

Key takeaways:
1. **`${PLUGIN_ROOT}` expansion works in `args` and is exported as `PLUGIN_ROOT`**; relative `../../../services/.../dist/index.js` resolves cleanly in place.
2. **`PLUGIN_DATA` is unset (`null`)** for workspace/`--add-dir` plugins (only set for installed plugins).
3. **Host/session env vars (including `*_TOKEN*` names) are inherited automatically** without listing them in `mcp_config.json`.
4. **Empty-string `env` entries (`""`) overwrite and blank out inherited parent env vars** — checked-in `mcp_config.json` must omit `env` keys rather than leaving empty placeholders.
5. **`process.cwd()` inside a plugin stdio MCP server is `$PLUGIN_ROOT`**, not the consumer repo's workspace directory, and `agy` injects no consumer workspace-dir env var (and `CLAUDE_PROJECT_DIR` is not set). Therefore `issues-mcp` running as an AGY plugin will **not** read a consumer repo's `CLAUDE.md`/`AGENTS.md`/`GEMINI.md` via `process.cwd()` — consumers must configure `ISSUES_API_URL` in session env or `apiUrl` in `~/.issues-cli/config.json`.

### 4. Slash Commands & Subagents

- `agy --add-dir <plugin_clone> -p "/spike-hello"` expanded the `spike-hello` skill from `.agents/plugins/spike-cadence/skills/spike-hello/SKILL.md` and returned `SPIKE_SKILL_MARKER=ok`. *(Slash-command argument passing such as `/lead 123` and relative companion-file links like `phase-0-worktree.md` were not exercised in this spike and should be smoke-tested in #825.)*
- Custom agents in `.agents/plugins/spike-cadence/agents/*.md` with `subagent: true` and `mainAgent: false` appeared alongside `self`, `research`, and `image-generator` in `invoke_subagent` and executed cleanly.

## Recommendations for Unblocked Tickets

- **Ticket #825 (Generator, Bundle & CI):**
  - Generate `agents/*.md` with `model: inherit` (for `sonnet`) / `pro` (for `opus`), `subagent: true`, `mainAgent: false`, and YAML-list `tools:` mapped from each agent's existing Claude `tools:` list (`Read` -> `read_file`, `Edit` -> `edit_file`, `Write` -> `write_file`, `Bash` -> `run_command`, `WebSearch` -> `search_web`; dropping `Glob`/`Grep`/`Search`/`WebFetch` and Claude `mcp__*` strings). This keeps `edit_file`/`write_file` omitted on `code-reviewer`, `security-engineer`, `performance-engineer`, and `ticket-refiner`, and keeps `search_web` only on `claude-specialist` (`agy-specialist`).
  - In `check-agy-agent-tools.sh`, enforce YAML-list `tools:`, valid AGY tool names, valid `model:` tiers, and no `edit_file`/`write_file`/wildcards on the read-only agents (`code-reviewer`, `security-engineer`, `performance-engineer`, `ticket-refiner`); document that `ticket_create` restriction is prompt-enforced under `agy 1.5.23` (since `call_mcp_tool` exposes all plugin MCP tools).
  - In translated skills/prompts, refer to MCP tools by their `call_mcp_tool` server/tool pair (`cadence_issues-mcp` / `ticket_get`, `cadence_agent-hub-mcp` / `agent_session_find`, etc.) rather than `mcp__issues__*` or `ToolSearch`.
  - Keep root `AGENTS.md` clearly scoped to the `claude-cadence` repo itself (or omit it in favor of `.agents/plugins/cadence/rules/AGENTS.md`) because `agy --add-dir <plugin_dir>` loads root `AGENTS.md` into consumer repos. Confirm root `CLAUDE.md` is ignored under `--add-dir`, and smoke-test `/lead <N>` argument passing and relative sub-file links.
- **Ticket #826 (`install-agy.sh` & MCP Smoke CI):**
  - Keep `scripts/install-agy.sh` as the interactive cross-repo installer (staging `dist/index.js` bundles + running `agy plugin validate --strict` and `agy plugin install`), while documenting `agy --add-dir <clone>` as the live in-place option for local development and `agentd`.
  - Keep `mcp_config.json` free of URLs and empty-string `env` entries.
  - Because `agy` launches plugin MCP servers with `cwd = $PLUGIN_ROOT`, `check-agy-mcp-servers.sh` should probe `issues-mcp` URL resolution via `ISSUES_API_URL` and/or a scratch `HOME` `~/.issues-cli/config.json` (the mechanisms that work under `agy`), rather than the consumer-`cwd` `CLAUDE.md` probe used in `check-plugin-mcp-servers.sh`.
- **Ticket #827 (Config Precedence) & Ticket #829 (Docs):**
  - Document that `issues-mcp` under `agy` relies on `ISSUES_API_URL` or `~/.issues-cli/config.json` (`apiUrl`), while shell/Python scripts (`detect-provider.sh`, `pr-preflight.sh`, `remote-test.sh`, `watcher.py`) run in the consumer repo's `cwd` and use `CLAUDE.md` -> `AGENTS.md` -> `GEMINI.md` per-section precedence.
- **Ticket #830 (`agentd` `agy` Plugin Sync):**
  - `agentd` `agy` profiles can pass `{{if .PluginDir}} --add-dir {{.PluginDir}}{{end}}` directly against the `pluginsync`-managed dedicated clone — no reinstall hook or snapshot copy needed. Verify self-repo worktree deduplication when both the worktree and `{{.PluginDir}}` contain `.agents/plugins/cadence/`.
