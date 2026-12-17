# Claude Cadence

An issue-driven, multi-agent development workflow plugin for Claude Code.

## What This Plugin Provides

### Commands (user-invoked slash commands)
- `/lead N` — Coordinate implementation through structured phases with specialist agents
- `/refine N` — Refine GitHub issues to quality standards
- `/create-ticket` — Create a ticket in the project's issue tracker and stop (no implementation)

### Skills (model-invoked)
- `new-work` — Create git worktrees for isolated feature development
- `create-pr` — Create pull requests with pre-flight verification
- `create-skill` — Bootstrap new Claude Code skills
- `skill-iterate` — Evaluate, benchmark, and iteratively improve an existing skill (uses Anthropic's skill-creator; see [anthropics/skills](https://github.com/anthropics/skills/tree/main/skills/skill-creator))
- `ticket-provider` — Ticket provider abstraction (dispatches to GitHub Issues or issues microservice)
- `issues-api` — MCP tools for the issues microservice backend
- `agent-service` — Interacting with the agentd service via agent-hub WebSocket API
- `project-ops` — Shared worktree management scripts
- `deploy-agentd` — Deploy agentd safely, with the macOS signing that keeps its Local Network permission
- `remote-test` — Delegate one test to an agent on another agentd host (iOS Simulator, iPhone or Android device on a Mac, under one device lock) and wait for the result
- `device-run` — Run the project's app on this host's simulator or an attached phone through `mise run dev:device`, with screenshots (phones under the shared device lock; only the host's declared pipeline phones)
- `headless-browser` — Per-session headless Chromium and Playwright MCP for Linux agentd hosts, with human takeover over an SSH tunnel
- `release-train` — Release status and the release hold (`RELEASE_HOLD`) for mobile apps on the `dokipen/mobile-pipeline` contract; never submits, promotes or resumes a release
- `host-cleanup` — Diagnose and fix disk/memory pressure on Linux agentd + self-hosted runner hosts: no-sudo triage, then read-only report and cleanup scripts the owner runs with sudo; runner/volume removal only with the owner's OK

### Agents (6 core specialists)
- `code-reviewer` — PR reviews, code quality, best practices
- `tester` — Test execution, bug reproduction, coverage analysis
- `security-engineer` — Security audits, dependency checks, vulnerability assessment
- `performance-engineer` — Performance profiling, optimization recommendations
- `claude-specialist` — Claude Code configuration, agent/skill design
- `ticket-refiner` — Issue quality assurance, refinement

## Project Integration

Consuming projects provide their own `CLAUDE.md` with:

```markdown
## Verification
mise run verify

## Build
mise run build:<platform>

## Ticket Provider
provider: github          # or "issues-api"
api_url: http://localhost:4000  # required for issues-api
project_id: <project-name-or-id> # required for issues-api (accepts name or CUID)

## Remote Test
ios_host: <agentd host name>         # optional: host for iOS Simulator tests
ios_device_host: <agentd host name>  # optional: Mac with the iPhone attached (default: ios_host)
android_host: <agentd host name>     # optional: Mac with the Android device attached

## Ticket Watcher
default_llm: claude          # optional: harness for tickets without llm:/profile: labels
default_model_refine: fast   # optional: model tier (or name), per mode or for both
profile_agy: <profile>       # optional: profile llm:agy runs (default <repo>-agy)
```

**Verification and Build: one mise task each (recommended).** Put a single [mise](https://mise.jdx.dev) task in each section, `mise run verify` and `mise run build:<platform>`, rather than a long command line. `## Build` is optional; include it only if the project has a build step. The task uses the tools pinned in the repo's `mise.toml` and `mise.lock`, so an agent session and CI run the same thing instead of drifting apart. On a fresh checkout, run `mise run setup` (or `mise install`) first if mise is not set to install missing tools automatically. A free-form command (e.g. `flutter analyze && flutter test`) is still supported; nothing parses these sections differently. For mobile projects, use the task names from the mobile-pipeline task contract (`dokipen/mobile-pipeline`, `docs/task-contract.md`):

```markdown
## Verification
mise run verify

## Build
mise run build:ios
mise run build:android
```

`verify` is static analysis plus unit tests with no simulator or device; a repo defines only the `build:<platform>` tasks (`ios`, `android`, `macos`, `web`) for platforms it ships. The `## Verification` command is read by `create-pr` pre-flight, which runs only the first command it finds: a multi-line `## Verification` silently runs just its first line, which is another reason to keep it to one task.

The `Ticket Provider` section is optional. When omitted, the default provider is `github` (GitHub Issues via `gh` CLI), maintaining full backward compatibility.

The `Ticket Watcher` section is optional. It sets the LLM (harness, model tier, effort) that `/lead-watch` and `/refine-watch` launch for tickets without `llm:`/`model:`/`effort:` labels, and maps harnesses to agentd profiles; see [`docs/ticket-session-labels.md`](docs/ticket-session-labels.md).

The `Remote Test` section is optional. It pins the host the `remote-test` skill uses for each device (`ios-simulator`, `ios-device`, `android-device`); without it, the skill picks any online macOS host with the repo's `<repo>-claude` profile.

Agents read the project's `CLAUDE.md` to discover stack-specific commands and the ticket provider. Repos driven by harnesses that read `AGENTS.md` or `GEMINI.md` (e.g. Antigravity) can put these sections there instead: for each section, the first of `CLAUDE.md`, `AGENTS.md`, `GEMINI.md` holding a real (non-fenced) one wins. See [`docs/repo-config.md`](docs/repo-config.md).

## Plugin Structure

```
commands/           # User-invoked slash commands
  <name>/SKILL.md
  <name>/scripts/   # Command-specific scripts

skills/             # Model-invoked skills
  <name>/SKILL.md
  <name>/scripts/   # Skill-specific scripts

agents/             # Specialist agent definitions
  <name>.md
```

Scripts are co-located with the command or skill that owns them. Shared scripts live in `skills/project-ops/scripts/`.

## Versioning

Bump the `version` field in `.claude-plugin/plugin.json` only when preparing a release, not on every PR merge. Use semver: patch for fixes, minor for new features/scripts/agents, major for breaking changes.

## Conventions

- **Git workflow**: All work in worktrees, never on default branch
- **Branch naming**: `<issue-number>-<description>` (e.g., `42-add-sound-effects`)
- **Issue titles**: Descriptive titles, categorized via labels
- **Estimation**: Fibonacci scale (1, 2, 3, 5, 8, 13)
- **Communication**: Issue comments pre-PR, PR comments post-PR
- **GitHub access**: Always use `gh` CLI, never WebFetch for GitHub URLs
- **Shell syntax**: Always use `$()` for command substitution, never backticks — enforced by shellcheck (SC2006)
- **Milestones**: Group related tickets with `milestone:[N]-[slug]` labels (e.g., `milestone:392-agentd-session-fixes`). `N` is the anchor ticket number; `slug` is a short lowercase-hyphenated descriptor. For plan-generated ticket trees, `/lead` applies these automatically in Phase 3a. For ad-hoc fix clusters (multiple tickets addressing the same underlying problem), create and apply the label manually as soon as the relationship is recognized — don't wait until after the sprint.
- **No PR without a ticket**: Every PR must link to its ticket in the PR body, in the form the `ticket-provider` skill's **Link PR to Ticket** gives. With the `github` provider, use a closing keyword (`Closes #N`, `Fixes #N`, or `Resolves #N`) when the PR fully resolves the issue and `Ref #N` for partial work. With `issues-api` (this repo), write `Closes ticket N (<project>)` or `Refs ticket N (<project>)` and never `#N`: the ticket numbers overlap GitHub's issue/PR numbers, so `Fixes #N` would close an unrelated GitHub PR or issue on merge. Lightweight issues are acceptable — a one-liner with a brief description or repro steps is enough. This ensures traceability and enables mid-sprint communication.

## Filesystem Scope

> **IMPORTANT:** Only access files within the project repository (the directory containing `CLAUDE.md`). This applies to all tools — `Read`, `Glob`, `Grep`, and `Bash` alike. Never run Bash commands (e.g., `find`, `cat`, `ls`) targeting paths outside the repository, and never use absolute paths to home directories or system paths. Do not use `$HOME`, `~`, or any environment variable that may expand to a path outside the project repository (e.g., `$XDG_CONFIG_HOME`, `$TMPDIR`, `$XDG_DATA_HOME`, `$XDG_RUNTIME_DIR`, `$XDG_CACHE_HOME`, `$PATH`, `$SHELL`, `$OLDPWD`), do not use path traversal (e.g., `../`) to navigate above the repo root, do not run `readlink` or `realpath` on paths that would resolve outside the project directory, do not follow symlinks that lead outside the project directory, do not use `printenv` or `env` to read environment variables as path components, do not use `which`, `command -v`, or `type` to locate system tools, and do not use command substitution with any of these commands to construct file paths (e.g., `$(which python3)`, `$(printenv GOPATH)/src`, `$(command -v git)`). Use relative paths and `Glob`/`Grep` within the project directory.

## QA Triggers

Path patterns (relative to repo root) that require manual QA when touched by a PR. Used by Phase 6 of `/lead`. Consuming projects should define their own patterns matching their stack; omit this section entirely to skip Phase 6 for all PRs.

QA for services that host or run agent sessions happens on throwaway instances that the lead starts itself: its own config, port, data dir and service label, with throwaway sessions only. It never redeploys or restarts installed or production services, because that kills live sessions, including the lead's own. Deploy scripts are QA'd with PATH stubs, never with a real deploy. For agentd/agent-hub, see `commands/lead/scripts/qa-agent-services.sh` and Phase 6 of `/lead`. Consuming projects should state the same rule for their own long-running services.

Mobile projects can add a `### Device changes` subsection. Each item is `- PATTERN [CAPABILITY]`: an ERE path prefix (backticks allowed) and the device it needs, one of `ios-simulator` (the default when omitted), `ios-device` or `android-device`. Text after a `#` that follows the capability is a comment. A line with an unknown capability, other text after the capability or an invalid pattern is skipped with a warning. Phase 6 runs the app on a simulator unless the matched pattern names a phone, and attaches a screenshot from the device to the PR (stored on the repo's `qa-screenshots` branch). This needs the project's `mise run dev:device` task (mobile-pipeline task contract). Parsed by `commands/lead/scripts/device-qa.sh`, which reads the patterns from the base branch, so a new pattern applies only after it merges. An unanchored pattern is grouped as `^(PAT)`, so `a/|b/` anchors both branches. This repo has no mobile app, so the example below is fenced and not read:

```markdown
### Device changes
- `lib/` ios-simulator
- `ios/Runner/` ios-device
- `android/app/` android-device  # needs the Pixel on the Mac
```

### Agent-service changes
- `services/agents/`
- `services/agent-hub/`

### Visual/UI changes
- `services/issues-ui/`

## Workflow Rules

These rules reduce ambiguity for contributors and agents working in this repo and in projects integrating Claude Cadence.

### Command Intent

Each command has a specific intent — do not conflate them:

- `/lead N` — **Implement** issue N end-to-end through all workflow phases
- `/refine N` — **Refine** issue N to quality standards; do not start implementation
- `/create-ticket` — **Create the ticket only**; do not start implementation unless explicitly asked

### Claim Before Implementing

Any session that starts implementation work on a ticket **outside `/lead`** (e.g. running the ticket text as a prompt, or working it by hand) must claim the ticket first: assign it and move it to `IN_PROGRESS`. `/lead` does this in its claim step. An unclaimed `REFINED` ticket is fair game for `/lead-watch`, which would otherwise launch a second session on the same ticket and branch.

### Target Project Confirmation

When a prompt is ambiguous about which project to target (no `project_id` configured in `CLAUDE.md` and no project specified in the prompt), **ask the user which project to use** before creating tickets or starting work. The default project for this repo is `claude-cadence`. For `/create-ticket`, project collection happens in the information-gathering step (step 1) — once the project is known, no additional confirmation prompt is needed.

### Recommended Conventions for Consuming Projects

Projects integrating Claude Cadence can adopt similar rules in their own `CLAUDE.md` to reduce agent friction:
- Map command names to intent (implement vs. create-only vs. analyze)
- Specify the default ticket project so agents don't need to infer it

## Verification
shellcheck commands/**/*.sh skills/**/*.sh

## Ticket Provider
provider: issues-api
api_url: https://cadence.whatisbackdoor.com
project_id: claude-cadence
