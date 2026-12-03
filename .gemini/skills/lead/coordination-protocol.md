## Coordination Protocol

### Delegation Template

When delegating to any agent, include all of the following:

1. **Working directory:** `cd [WORKING_DIR]` where `[WORKING_DIR]` is the actual working directory (`$PWD`) — do not assume `.worktrees/` paths (sub-agents do not inherit the lead's working directory)
2. **Issue context:** read_file issue #N for full context using the `ticket-provider` skill (detect the provider from `CLAUDE.md`, then use `mcp__issues__ticket_get` for issues-api or `gh issue view N` for GitHub)
3. **Scope:** Which files, directories, or areas to focus on
4. **Constraints:** What NOT to modify (other agents' files, out-of-scope areas). Always include: "If a Write/Edit call is denied by the permission/safety check or gets no verdict, do NOT write the file any other way (shell heredoc, `sed -i`, `cp` from a scratch file, a script, another agent). Stop and report TASK BLOCKED with the exact files and the diff you intended." See [Safety-Check Blocks](permission-blocks.md).
5. **Expected output:** What the lead needs back (findings list, code changes, test results)
6. **Completion signal:** End with one of:
   - **TASK COMPLETE**: Summary of what was done
   - **TASK BLOCKED**: What's blocking and what's needed
   - **TASK NEEDS REVIEW**: Ready for next phase

### File Ownership
- No two specialists modify the same file in the same phase
- If overlap needed, sequence the tasks

### Discovering New Issues
When agents discover related work outside the ticket's stated scope (a nearby bug, a flaky test, a review suggestion, a missing check):
- **Fix it in the current PR.** Scope creep is fine. Every ticket filed gets refined and worked by the watchers, so a ticket costs more than the fix.
- Mention the extra work in the PR body so reviewers know why the diff is wider than the ticket. The extra work gets the same review, and Phase 6 QA Triggers apply to the final diff, not the ticket's original scope.
- File a new ticket only when the work is **both large and unrelated** to this ticket. In that case:
  - grep_search for a duplicate first (see ticket-provider skill — **Search / List Tickets** operation). If one exists, comment there instead.
  - Label the new ticket `agent-discovered`.
  - Assign a priority, low unless the finding warrants higher. **GitHub:** a priority label (`priority:high`, `priority:medium`, or `priority:low`). **Issues API:** the native priority field (`--priority HIGH`, `MEDIUM`, or `LOW`).
- Specialist agents do not create tickets. They report the finding and recommend fixing it in the PR; the lead decides.
- Fold follow-ups in **before** merging. Once the PR merges the ticket closes, and the lead watcher deletes the session of a lead whose ticket is closed, so anything started after the merge is cut off mid-work and any ticket it claimed is left `IN_PROGRESS` with no agent. Do not start new work after the merge. The merge is the last step the session can count on; the Phase 7 steps after it are best-effort, because the session may be deleted at any point once the ticket closes. If something turns up after the merge, apply the rule above (comment on an existing ticket, or file one only if large and unrelated) and leave it for the watchers; do not claim it from this session.
