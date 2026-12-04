---
name: create-pr
description: Create a pull request for the current branch. Use when code is ready for review and needs a PR created with pre-flight verification.
user-invokable: false
---

# Create Pull Request

Creates a PR for the current branch after verification checks pass.

## Filesystem Scope

> **IMPORTANT:** See the **Filesystem Scope** section in `CLAUDE.md`.

## Pre-flight Checks

Run the `pr-preflight.sh` script. First, check if `$CADENCE_ROOT` is already set:

```bash
# Check if $CADENCE_ROOT is already set
echo "${CADENCE_ROOT:-}"
```

If empty, resolve it:

```bash
if [ -n "${PLUGIN_ROOT:-}" ] && [ -d "${PLUGIN_ROOT}/skills" ]; then
  CADENCE_ROOT="$PLUGIN_ROOT"
elif [ -f ".claude-plugin/plugin.json" ]; then
  CADENCE_ROOT="$(pwd)"
elif [ -d ".claude/plugins/cadence" ]; then
  CADENCE_ROOT="$(pwd)/.claude/plugins/cadence"
elif [ -d "${HOME}/.gemini/config/plugins/cadence" ]; then
  CADENCE_ROOT="${HOME}/.gemini/config/plugins/cadence"
elif [ -d ".agents/plugins/cadence" ]; then
  CADENCE_ROOT="$(pwd)/.agents/plugins/cadence"
else
  echo "ERROR: cadence plugin root not found. Set CADENCE_ROOT env var to the plugin directory." >&2
  exit 1
fi
```

```bash
case "$CADENCE_ROOT" in
  *..*)
    echo "ERROR: CADENCE_ROOT must not contain path traversal (..)." >&2
    exit 1
    ;;
esac
bash "$CADENCE_ROOT/skills/create-pr/scripts/pr-preflight.sh"
```

This script:
1. Verifies you're not on the default branch
2. Runs the project's verification command (from `CLAUDE.md`, else `AGENTS.md`, else `GEMINI.md`)
3. Shows uncommitted changes
4. Checks if a PR already exists

The verification command is parsed by `scripts/extract-verify-cmd.sh` from the `## Verification` section of the first of `CLAUDE.md`, `AGENTS.md` and `GEMINI.md` holding a real (non-fenced) one (see [`docs/repo-config.md`](../../docs/repo-config.md)). The section ends at the next heading of any level. A `## Verification` heading inside a fenced example is ignored. If the section has a fenced code block, the first non-blank line inside it is used. Otherwise the first non-blank bare line is used, skipping HTML comments, `<placeholder>` lines and prose or list lines (starting with `-`, `*`, `+`, `>` or `1.`, or ending in `:` or `.`). So a bare line such as `shellcheck commands/**/*.sh` works, and a prose-only section runs nothing. If no command is found, verification is skipped with a message. To see what will run without running any checks: `bash "$CADENCE_ROOT/skills/create-pr/scripts/extract-verify-cmd.sh" [path/to/CLAUDE.md]` (with no argument it picks the file by that precedence).

## Commit and Push

**Commit message format:** Check `CLAUDE.md` for project-specific commit message conventions first. If none are configured, use conventional commits:

```
type(#issue): brief description
```

Common types: `feat`, `fix`, `docs`, `refactor`, `test`, `chore`.

```bash
# Stage all changes
git add -A

# Commit with descriptive message
git commit -m "$(cat <<'EOF'
type(#issue): brief description

Optional longer explanation if needed.

Co-Authored-By: Claude <noreply@anthropic.com>
EOF
)"

# Push with upstream tracking
git push -u origin HEAD
```

## Create PR

**If `.github/PULL_REQUEST_TEMPLATE.md` exists:** Read it first to understand the expected PR body structure, then create the PR using that template's sections filled in.

**If no project PR template exists (use the following fallback ONLY in this case):**

```bash
gh pr create --title "Descriptive PR title" --body "$(cat <<'EOF'
## Summary
- Actual change 1
- Actual change 2

<ticket-link>

## Test plan
- [x] Verification checks pass
- [x] Tests pass
- [ ] Manual testing completed

## Screenshots
(if applicable, otherwise delete this section)
EOF
)" --label "<type>"
```

**Notes:**
- Replace `<ticket-link>` with the ticket link for the project's provider (see the `ticket-provider` skill, **Link PR to Ticket**). With a project PR template, put the same link in its summary section.
  - `github` (default): `Fixes #<issue-number>` (`Ref #<issue-number>` for partial work).
  - `issues-api`: `Closes ticket <issue-number> (<project>)` (`Refs ticket <issue-number> (<project>)` for partial work). **No `#` and no `Fixes #N`:** issues-api ticket numbers overlap GitHub's issue/PR numbers, and GitHub would close whatever unrelated GitHub issue or PR has that number when this PR merges.
- Apply a type label: `bug`, `enhancement`, `documentation`, `testing`, or `performance`.
- Copy relevant labels from the linked issue. For GitHub Issues, this includes estimate labels. For issues-api, estimates are native story points on the ticket and do not need to be copied.

## After PR Creation

1. Report the PR URL to the user
2. Note any CI checks that need to pass
3. Mention if reviewers should be assigned
