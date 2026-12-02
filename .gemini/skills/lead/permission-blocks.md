## Safety-Check Blocks

Sessions launched by `/lead-watch` run in Gemini CLI auto mode. Auto mode's safety check can **deny** a `write_file`/`replace` call, or return **no verdict** for it. That block belongs to the human. Granting permission is their decision, and the lead's job is to escalate it clearly. The lead never routes around it.

### Never route around a block

If `write_file` or `replace` is denied or gets no verdict, **do not create or change that file any other way**. All of these are forbidden:

- a shell heredoc or redirect (`cat > file`, `echo >> file`, `tee`)
- `sed -i`, `perl -i`, `awk` with in-place output, `patch`, `git apply`
- `cp`/`mv` from a scratch or temp file
- a script (Python, Node, …) that writes the file
- `git checkout`/`git restore`/`git stash apply`/`git cherry-pick` of a commit that contains the change, `ln -s`, `dd`, `install`, or an editor in batch mode
- a subagent asked to write it for you

**Catch-all:** any action whose effect is to put the refused content into that path is a bypass, whatever tool it uses.

This applies to every agent `/lead` delegates to. Each delegation prompt carries this rule (see [Coordination Protocol](coordination-protocol.md)). A subagent that hits a block stops and reports `TASK BLOCKED` with the files and the diff it intended. When it reports this, the lead escalates. It does not retry through another agent.

If a file was already written around a block (by you or a subagent), do not commit it or build on it. Leave it uncommitted, list it in the escalation comment as "written around the block", and let the human decide whether to keep or revert it.

### Escalate

Retrying the same edit once is fine: a "no verdict" can be transient. If it is blocked again:

1. **Finish whatever you can without the blocked files.** Edits to other files, tests, and research are all fine. Do not commit or push half a change that would break the build.
2. **Comment on the ticket** (see ticket-provider skill — **Comment** operation):

   ````
   ## Blocked by permission check

   The auto-mode safety check blocked these edits (denied / no verdict):

   - `path/to/file1`: denied
   - `path/to/file2`: no verdict

   Prepared change:

   ```diff
   <the exact diff you intended to apply>
   ```

   To unblock: open this session, switch it out of auto mode (Shift+Tab), tell the lead to continue, and approve the edit when prompted.
   ````

3. **Add the `waiting-on-human` label** (see ticket-provider skill — **Add Label** operation).
4. **End your turn** with this marker as the **last line** of your final message, exactly as shown, with one comma-separated list of repo-relative paths:

   ```
   BLOCKED-BY-PERMISSION: path/to/file1, path/to/file2
   ```

   `/lead-watch` recognises this line only when it is the session's final output (nothing but the input box after it). It logs the session as `BLOCKED (permission)`, never nudges it, never auto-approves a later permission prompt in it, and holds new launches until it clears. Do not write the marker anywhere else (other messages, comments, commits). Use plain paths without spaces; anything else in the list is dropped.

A nudge such as "Follow the /lead skill prompt through every remaining phase…" does not unblock anything. Retry the edit once; if it is still blocked, end your turn with the marker again.

### Resuming

When the human tells you to continue, apply the prepared change with `write_file`/`replace` (they approve it), remove the `waiting-on-human` label, and pick up at the phase you stopped in.

### Unblocking recipe (for the human)

1. Attach to the blocked session. `/lead-watch`'s `#N BLOCKED (permission): <files>` log line names the ticket; the session is `<prefix>-lead-N`.
2. read_file the ticket's "Blocked by permission check" comment to see the files and the diff.
3. Press **Shift+Tab** in that session until it leaves auto mode (default or accept-edits mode).
4. Type `continue` and send it. Approve the edit prompts for the listed files.
5. Switch the session back to auto mode (Shift+Tab) once the edits are in. Until you do, `/lead-watch` will not auto-approve any prompt in that session. The lead removes `waiting-on-human` and carries on.

To refuse the change instead, tell the lead what to do differently (or close the ticket). Don't grant the permission just to keep the lead moving.
