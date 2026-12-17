# Repo config files: precedence and parsing

Cadence reads five sections of a consuming repo's agent instructions:

| Section | Read by |
|---------|---------|
| `## Ticket Provider` | `skills/ticket-provider/scripts/detect-provider.sh`, `skills/ticket-watcher/watcher.py`, `services/issues-mcp/src/config.ts`, `skills/remote-test/scripts/remote-test.sh` (`project_id`) |
| `## Verification` | `skills/create-pr/scripts/pr-preflight.sh` (via `extract-verify-cmd.sh`) |
| `## Remote Test` | `skills/remote-test/scripts/remote-test.sh` |
| `## Ticket Watcher` | `skills/ticket-watcher/watcher.py` (`read_watcher_config`): per-ticket LLM defaults, harness → profile and tier maps; see [ticket-session-labels.md](ticket-session-labels.md) |
| `## QA Triggers` (`### Device changes`) | `commands/lead/scripts/device-qa.sh` (picks the file with `repo-config.sh file`, then parses the subsection itself) |

Claude Code reads `CLAUDE.md`. Other harnesses (Antigravity, Gemini CLI, Codex) auto-discover `AGENTS.md` or `GEMINI.md` instead. Every parser follows the rules below, so a repo can keep its config in whichever file its harness reads.

## Which file supplies a section

For **each section separately**, the files are scanned in this order:

1. `CLAUDE.md`
2. `AGENTS.md`
3. `GEMINI.md`

The **first file that holds a real `## <Section>` heading wins**. A real heading is one outside a fenced code block.

- **Per section, not per file:** `CLAUDE.md` can supply `## Verification` while `AGENTS.md` supplies `## Ticket Provider`. A thin root `AGENTS.md` that just says "see CLAUDE.md" never shadows `CLAUDE.md`, and an AGY-only repo with only `AGENTS.md` works.
- **Per section, not per key:** the winning section is used whole. If `CLAUDE.md` has a `## Ticket Provider` without `api_url`, the `api_url` in `AGENTS.md` is **not** merged in.
- **A real heading wins even if the section is empty:** a `## Ticket Provider` holding only prose still stops the scan. The provider then defaults to `github`.

Files live at the repo root (the current directory for `detect-provider.sh` and `pr-preflight.sh`, `git rev-parse --show-toplevel` for `remote-test.sh`, `CLAUDE_PROJECT_DIR` or the cwd for issues-mcp).

## Parsing a file

- **Fences.** A line of optional spaces followed by 3 or more backticks, or 3 or more tildes, opens a fence (an info string such as `markdown` may follow). Only a line with the same character, at least as many of them, and nothing else after it closes that fence. Everything inside a fence is ignored, so a `~~~` block may contain a backtick fence, and a ```` block may contain a ``` line.
- **Headings.** A section starts at a line equal to `## <Section>`, ignoring trailing whitespace. `### <Section>` and `##<Section>` do not count. Only the **first** real section in the file is read.
- **Section end.** The next heading of any level (`#`, `##`, `###` …) outside a fence ends the section, except QA Triggers (below).
- **Keys** (`Ticket Provider`, `Remote Test`, `Ticket Watcher`) start at column 0 as `key:`. The value is the first whitespace-separated token after the colon, so trailing `# comments` are dropped. Indented keys are ignored. If a key appears more than once, the first occurrence with a **non-empty** value wins (`provider:` followed by `provider: issues-api` gives `issues-api`).
- **QA Triggers** for `device-qa.sh`: it reads the files as committed on the base ref, not the working tree. The `## QA Triggers` section runs to the next `#` or `##` heading, so its `###` subsections stay inside it. `### Device changes` runs to the next heading of any level. Each item is `- PATTERN [CAPABILITY]`; see the QA Triggers section of cadence's `CLAUDE.md`.
- **Verification** keeps its own body rules (first command in a fenced block, else the first bare line that is not prose, a list item or a placeholder). See the header of `skills/create-pr/scripts/extract-verify-cmd.sh`.
- Carriage returns (`\r`) are ignored, so CRLF files parse the same as LF files. A UTF-8 byte order mark at the start of the file is ignored.
- **Whitespace is ASCII only:** space, tab, vertical tab and form feed. A non-breaking space or other Unicode space is ordinary text. So `#<NBSP>x` is not a heading and does not end a section, and `<NBSP>` does not split a value. The awk implementation runs under `LC_ALL=C` so its result does not depend on the locale.

## Unchanged precedence around the files

The repo config files sit in the same place in each consumer's wider precedence as before:

- **detect-provider.sh:** per-repo overrides in `~/.claude/cadence.json` > the winning `## Ticket Provider` section > global defaults in `~/.claude/cadence.json` (used only when **no** file has the section) > `github`. `ISSUES_API_URL` overrides `api_url`. Its JSON output also reports `config_file`.
- **issues-mcp:** `ISSUES_API_URL` > `~/.issues-cli/config.json` `apiUrl` > the winning `## Ticket Provider` `api_url` (only when `provider` is `issues-api` or unset) > `http://localhost:4000/graphql`.

## Trust gate (issues-mcp)

`AGENTS.md` and `GEMINI.md` are as repo-controlled as `CLAUDE.md`, so a cloned repo could use any of them to point issues-mcp at a server that harvests tokens. The same gate applies to all three: an `api_url` whose host is not loopback (`localhost`, `127.0.0.0/8`, `[::1]`) is marked untrusted. issues-mcp then **fails closed**: it sends no request and no credential, and its error names the file the URL came from (for example `(from AGENTS.md api_url)`). To use a remote server, set it in `ISSUES_API_URL` or `~/.issues-cli/config.json`, both of which rank above the repo files.

## Verification command trust

`pr-preflight.sh` runs the `## Verification` command with `eval`, as it always has. Because of the precedence above, that command can now come from `AGENTS.md` or `GEMINI.md` when `CLAUDE.md` has no `## Verification` section. This does not change the trust level: all three files are part of the same repository, and anyone who can edit one can edit the others. Run `create-pr` pre-flight only in repositories whose content you trust. To see which command would run without running it, use `bash skills/create-pr/scripts/extract-verify-cmd.sh`.

## Implementations and shared fixtures

| Language | Implementation |
|----------|----------------|
| Bash/awk | `skills/project-ops/scripts/repo-config.sh` (`file SECTION [DIR]`, `get SECTION KEY [DIR]`, and `keys SECTION DIR KEY...` for one pass over several keys). `detect-provider.sh`, `pr-preflight.sh`, `extract-verify-cmd.sh` and `remote-test.sh` call it. |
| Python | `config_section_lines`, `config_key` and `read_repo_config_section` in `skills/ticket-watcher/watcher.py` |
| TypeScript | `configSectionLines`, `configKey` and `readRepoConfigSection` in `services/issues-mcp/src/config.ts` |

`tests/fixtures/repo-config/<case>/` holds the shared cases. Each case is a directory with any of `CLAUDE.md`, `AGENTS.md` and `GEMINI.md`, plus an `expected.json`:

```json
{
  "description": "what the case pins down",
  "ticket_provider": {"file": "AGENTS.md", "provider": "issues-api", "project_id": "p", "api_url": "http://localhost:4000"},
  "verification": {"file": "CLAUDE.md", "command": "make test"},
  "remote_test": {"file": "GEMINI.md", "ios_host": "mac-a", "android_host": null},
  "issues_mcp": {"source": "claude-md", "file": "AGENTS.md", "url": "http://localhost:4000/graphql"}
}
```

A section that no file holds is `null`, and so is a key missing from its section. `issues_mcp.source` is `claude-md`, `claude-md-untrusted` or `default`. Despite the names, both `claude-md` values cover all three files, and `file` says which one.

These suites run every case:

- `skills/ticket-provider/scripts/tests/test-detect-provider.sh`
- `skills/create-pr/scripts/tests/test-pr-preflight-parsing.sh`
- `skills/remote-test/scripts/tests/test-remote-test.sh`
- `skills/ticket-watcher/test_watcher.py`
- `services/issues-mcp/src/config.test.ts`

When you change the rules, add or adjust a case here and update every implementation together. The fixture files are marked `-text` in `.gitattributes`, so the `crlf` case keeps its CRLF line endings.
