# Plan: Replace Gemini CLI Support with Antigravity (`agy`) Compatibility

**Plan Ticket:** #823 (milestone: `milestone:823-agy-compatibility`)
**Spike Report:** [docs/spike-agy-plugin-runtime.md](../spike-agy-plugin-runtime.md) (PR #910, #824)

## Goal

Make `claude-cadence` a first-class Antigravity (`agy`) plugin while replacing and cleaning up the legacy Gemini CLI extension (`.gemini/`, `gemini-extension.json`, `scripts/sync-gemini.py`). Keep the canonical Claude Code plugin files (`commands/`, `skills/`, `agents/`, `CLAUDE.md`, `.claude-plugin/plugin.json`) as the single source of truth.

## Why a Generated AGY Plugin Bundle (Not Root `plugin.json`)

Putting a native Antigravity `plugin.json` directly at the repo root conflicts with the existing Claude layout:

1. **`commands/` is not discovered by `agy`:** Antigravity exposes user-invoked slash commands (`/<name>`) from `skills/<name>/SKILL.md`, not a separate `commands/` directory.
2. **`agents/*.md` frontmatter differs:** `.github/scripts/check-agent-tools.sh` enforces Claude's single-line CSV `tools:` format and Claude tool names (`Read`, `Bash`, `Edit`, `Write`, ...), and `agents/*.md` uses Claude `model:` names (`sonnet`, `opus`). Antigravity subagents strictly require a YAML list (`[]string`) with AGY tool names (`read_file`, `run_command`, `edit_file`, `write_file`, ...), AGY `model:` tiers (`inherit|flash_lite|flash|pro`), and `subagent: true` — CSV `tools:` and `model: sonnet` are rejected by the loader (verified in #824).
3. **MCP config format & variable name:** Claude registers MCP servers inside `.claude-plugin/plugin.json` using `${CLAUDE_PLUGIN_ROOT}`; native AGY plugins read a standalone `mcp_config.json` using `${PLUGIN_ROOT}`.

## Architecture

Generate a checked-in native AGY plugin at `.agents/plugins/cadence/` via `scripts/sync-agy.py` (with `--check` for CI freshness, like `scripts/sync-codex.py`), keeping the canonical Claude files untouched.

```text
.agents/plugins/cadence/
├── plugin.json             # AGY manifest ($schema, name, displayName, version, description, repository, suggestedPrompts)
├── mcp_config.json         # In-repo MCP config using ${PLUGIN_ROOT}/../../../services/{issues-mcp,agent-hub-mcp}/dist/index.js
├── rules/
│   └── AGENTS.md           # Concise Cadence workflow rules + pointer to repo CLAUDE.md / AGENTS.md
├── agents/                 # Generated from agents/*.md with AGY frontmatter
│   ├── code-reviewer.md
│   ├── performance-engineer.md
│   ├── security-engineer.md
│   ├── tester.md
│   ├── ticket-refiner.md
│   └── agy-specialist.md   # Translated from agents/claude-specialist.md
└── skills/                 # Merged from commands/* (excluding watch commands in v1) and skills/* (excluding tests/)
    ├── lead/SKILL.md (+ phase-*.md, coordination-protocol.md, scripts/, ...)
    ├── refine/SKILL.md
    ├── create-ticket/SKILL.md
    └── <all skills/*>
```

## Key Design Decisions

### 1. In-Place Loading for `agentd` vs. Interactive Staging (`install-agy.sh`)
- **`agentd` (`services/agents/internal/pluginsync`)** only fast-forwards a dedicated git clone (`plugin_dir`) and intentionally runs no scripts/hooks, so it can never run `install-agy.sh`. Installing a copied snapshot into `~/.gemini/config/plugins/cadence/` would go stale after every merge (breaking `--reexec-on-update` and `CODE UPDATED`).
- **Verified in-place path (`--add-dir`, #824):** `agy 1.5.23` has no `--plugin-dir` flag, and workspace `.agents/plugins.json` / workspace symlinks cannot escape the workspace root. However, **`agy --add-dir <plugin_dir>` loads `<plugin_dir>/.agents/plugins/cadence/` 100% in place** from any consumer repo, resolving `${PLUGIN_ROOT}/../../../services/{issues-mcp,agent-hub-mcp}/dist/index.js` directly to the live committed bundles. Note: `--add-dir` also loads `<plugin_dir>/AGENTS.md` into consumer repos, so keep any root `AGENTS.md` scoped to `claude-cadence` itself (or omit it in favor of `.agents/plugins/cadence/rules/AGENTS.md`).
- **Interactive standalone installs:** `scripts/install-agy.sh` stages `.agents/plugins/cadence/` + copies `services/{issues-mcp,agent-hub-mcp}/dist/index.js` into `<stage>/mcp/` and rewrites `mcp_config.json` to `${PLUGIN_ROOT}/mcp/...`, then runs `agy plugin validate --strict` and `agy plugin install`. This avoids committing duplicate 1.8 MB bundles in git.

### 2. Trust Gate & Per-Host MCP Environment
- `AGENTS.md` and `GEMINI.md` are just as repo-controlled as `CLAUDE.md` — all three **must** hit the exact same loopback-only trust gate in `services/issues-mcp/src/config.ts` (failing closed on any non-loopback `api_url`, naming the actual source file in the error).
- **Never put a URL or empty-string env override in checked-in `mcp_config.json`** (verified in #824: setting `"VAR": ""` in AGY's `mcp_config.json` blanks out the inherited host env var).
- **MCP `cwd` under `agy` (verified in #824):** `agy` inherits host/session env (`ISSUES_API_URL`, `AGENT_HUB_URL`, `AGENTD_TOKEN_SOCKET`) verbatim, but sets `process.cwd()` inside a plugin stdio MCP server to `$PLUGIN_ROOT` (not the consumer repo) with no workspace-dir env var. Consumers using `issues-mcp` under `agy` must therefore supply `ISSUES_API_URL` in session env or `apiUrl` in `~/.issues-cli/config.json` (#813/#815).

### 3. Unified Config Precedence Spec Across All 5 Parsers *(completed in #827, PR #907)*
Previously the 5 parsers diverged (`watcher.py` used last-block-wins without skipping code fences; `issues-mcp/src/config.ts` skipped fences and required column-0 keys; shell scripts varied). #827 unified them under [docs/repo-config.md](../repo-config.md), `skills/project-ops/scripts/repo-config.sh`, and `tests/fixtures/repo-config/`:
- **Precedence rule — per section:** For any section (`## Ticket Provider`, `## Verification`, `## Remote Test`), check files in order `CLAUDE.md` -> `AGENTS.md` -> `GEMINI.md`; **the first file that contains that real (non-fenced) section wins**. This ensures a thin root `AGENTS.md` (which has no `## Ticket Provider` or `## Verification` section) never shadows `CLAUDE.md`, while an AGY-only repo with only `AGENTS.md` or `GEMINI.md` works seamlessly.
- **Normalized parsing rules:** All 5 parsers (`detect-provider.sh`, `extract-verify-cmd.sh` + `pr-preflight.sh`, `remote-test.sh`, `watcher.py`, `issues-mcp/src/config.ts`) skip fenced code blocks (` ``` ` / `~~~`) consistently, keeping `~/.claude/cadence.json` and `ISSUES_API_URL` precedence unchanged.
- **One shared fixture set:** `tests/fixtures/repo-config/` is exercised by all 5 parser test suites so drift is caught automatically.

### 4. Dedicated CI Checks (Keep Claude Checks Untouched)
- **Agents:** Keep `.github/scripts/check-agent-tools.sh` strictly scoped to `agents/` (it requires both `mcp__issues__*` and `mcp__plugin_cadence_issues-mcp__*` Claude forms). Add a sibling **`.github/scripts/check-agy-agent-tools.sh`** for `.agents/plugins/cadence/agents/` asserting:
  - Valid AGY YAML-list `tools:` frontmatter and valid AGY `model:` tiers (`inherit|flash_lite|flash|pro`).
  - Read-only enforcement on `code-reviewer`, `security-engineer`, `performance-engineer`, and `ticket-refiner` (no `edit_file`, `write_file`, or wildcards), and `search_web` only on `agy-specialist`.
  - Document that `ticket_create` restriction is prompt-enforced under `agy 1.5.23` (verified in #824: `call_mcp_tool` exposes all plugin MCP tools to subagents even with `mcpServers: []`).
- **MCP servers:** Keep `.github/scripts/check-plugin-mcp-servers.sh` scoped to `.claude-plugin/plugin.json` + `${CLAUDE_PLUGIN_ROOT}`. Add a sibling **`.github/scripts/check-agy-mcp-servers.sh`** that tests both the in-repo `.agents/plugins/cadence/mcp_config.json` and the `install-agy.sh --stage-only` bundle with `${PLUGIN_ROOT}`, verifying `initialize`, `tools/list`, and the `issues-mcp` URL probe via `ISSUES_API_URL` and/or scratch-`HOME` `~/.issues-cli/config.json`.
- **Freshness:** Run `python3 scripts/sync-agy.py --check` in `.github/workflows/ci.yml` (`shellcheck` job).

### 5. Bundle Exclusions & `test_watcher.py`
- Exclude `tests/` directories and `test_*.py` files from `.agents/plugins/cadence/skills/` so translated skill docs don't break copied test suites (e.g., `WATCH_COMMANDS` assertions on `Monitor` awk filters).
- Drop the `_repo_file` `.gemini` fallback in `skills/ticket-watcher/test_watcher.py` when `.gemini/` is removed in #828.

### 6. Watch Commands (`/lead-watch`, `/refine-watch`) Excluded from v1 Bundle
- Claude Code's `Monitor` tool pushes log events into the active conversation; `run_command` (`IsDaemon: true`) + `schedule` is not an equivalent push mechanism, and `watcher.py` driving `agy` TUI sessions is deferred to #831.
- Exclude `lead-watch` and `refine-watch` from the v1 `.agents/plugins/cadence/skills/` bundle and document that watch commands currently require a Claude Code host.

---

## Implementation Phases & Sequencing

Tracked under anchor plan ticket **#823** and milestone **`milestone:823-agy-compatibility`**:

### Phase A (#824, completed) — Spike: Verify Antigravity Plugin Runtime Facts *(blocks #825, #826, #830)*
- **Recommended model / harness:** Gemini High / Pro *(manual in `agy`)*
- Verified live against `agy 1.5.23` and documented in [docs/spike-agy-plugin-runtime.md](../spike-agy-plugin-runtime.md) (PR #910).

### Phase B (#825) — AGY Plugin Generator, Bundle & Freshness/Agent CI *(blocked by #824)*
- **Recommended model / harness:** Claude Sonnet (or Opus) / Gemini High / Pro
- Implement `scripts/sync-agy.py` (with `--check` flag) generating `.agents/plugins/cadence/` (`plugin.json`, `mcp_config.json`, `rules/AGENTS.md`, `agents/*.md`, `skills/*` merging `commands/` except `lead-watch`/`refine-watch` + `skills/` excluding `tests/` & `test_*.py`).
- Keep root `AGENTS.md` scoped to `claude-cadence` itself (or omit in favor of `.agents/plugins/cadence/rules/AGENTS.md`).
- Update `$CADENCE_ROOT` lookup in `commands/lead/SKILL.md`, `commands/refine/SKILL.md`, `commands/create-ticket/SKILL.md`, and `skills/remote-test/SKILL.md` to also check `${PLUGIN_ROOT:-}`, `.agents/plugins/cadence`, and `~/.gemini/config/plugins/cadence`.
- Add `.github/scripts/check-agy-agent-tools.sh` (+ self-test) and wire `sync-agy.py --check` + `check-agy-agent-tools.sh` into `.github/workflows/ci.yml`.

### Phase C (#826) — Interactive Staging/Install Script & MCP Smoke-Test CI *(blocked by #824, #825)*
- **Recommended model / harness:** Claude Sonnet (or Opus) / Gemini High / Pro
- Implement `scripts/install-agy.sh` (with `--stage-only <dir>` for CI) to stage `.agents/plugins/cadence/` with copied `services/{issues-mcp,agent-hub-mcp}/dist/index.js`, rewritten `mcp_config.json`, `agy plugin validate --strict`, and `agy plugin install`.
- Add `.github/scripts/check-agy-mcp-servers.sh` (+ self-test) verifying both in-repo and staged `mcp_config.json` boot and answer `initialize` + `tools/list` + `issues-mcp` URL probe with `${PLUGIN_ROOT}`.
- Wire into `.github/workflows/ci.yml` (`shellcheck` job).

### Phase D (#827, completed) — Unified Config Precedence Spec & `AGENTS.md`/`GEMINI.md` Fallbacks *(independent of #824)*
- **Recommended model / harness:** Claude Opus or Gemini High / Pro *(highest subtle-bug & security risk across Bash/`awk`, Python, TypeScript, and the loopback trust gate)*
- Landed in PR #907 (`3fae17c`): added [docs/repo-config.md](../repo-config.md), `skills/project-ops/scripts/repo-config.sh`, and shared fixtures in `tests/fixtures/repo-config/`, and unified all 5 parsers (`detect-provider.sh`, `extract-verify-cmd.sh`/`pr-preflight.sh`, `remote-test.sh`, `watcher.py`, and `services/issues-mcp/src/config.ts` + rebuilt `dist/index.js`) with the loopback trust gate preserved across `CLAUDE.md`, `AGENTS.md`, and `GEMINI.md`.

### Phase E (#828) — Remove Legacy Gemini CLI Support *(blocked by #825)*
- **Recommended model / harness:** Claude Sonnet or Gemini Flash / Pro
- Delete `.gemini/`, `gemini-extension.json`, and `scripts/sync-gemini.py`.
- Remove the `_repo_file` `.gemini` fallback in `skills/ticket-watcher/test_watcher.py`.
- Done **after #825** so there is no gap in non-Claude support.

### Phase F (#829) — Antigravity Documentation *(blocked by #825, #826, #827, #828)*
- **Recommended model / harness:** Claude Sonnet or Gemini Flash / Pro
- Add `docs/agy-compatibility.md` (mirroring `docs/codex-compatibility.md`), documenting in-repo discovery, `agy --add-dir` for dedicated clones/`agentd`, `scripts/install-agy.sh` for interactive installs, per-host env configuration, and the v1 watch-command limitation.
- Update `README.md` with Antigravity setup and sync instructions.

---

## Explicitly Deferred Follow-Ups
1. **#830 — `agentd` profile/plugin sync for `agy` profiles** *(blocked by #824)*: wire `{{if .PluginDir}} --add-dir {{.PluginDir}}{{end}}` against the `pluginsync`-managed dedicated clone and verify self-repo worktree deduplication.
2. **#831 — Watcher driving `agy` TUI sessions** *(blocked by #825)*: teach `skills/ticket-watcher/watcher.py` to detect/approve `agy` prompts and session liveness, and revisit `/lead-watch` / `/refine-watch` under `agy`.
