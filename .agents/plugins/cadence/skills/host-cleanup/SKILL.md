---
name: host-cleanup
description: "Diagnose and fix disk and memory pressure on a Linux agentd / self-hosted GitHub Actions runner host (systemd, docker, btrfs, many runners under /home/github-runner). Use when the machine is slow, oversubscribed, out of disk, swap is full, df shows / near 100%, writes fail with ENOSPC, or runners, docker images or leaked test processes are eating the host. Read-only triage first; anything needing sudo is handed to the owner as exact commands."
---

# Host Cleanup

Find what is eating disk and memory on a Linux agent/CI host, free what is rebuilt or downloaded again, and bring structural fixes (fewer runners, dead runners, leaks) to the owner. Reference incident (bootsy, 2026-12-12): `/` at 99%, swap 100%; ~90G disk and 5G+ RAM freed.

## Filesystem Scope

> **IMPORTANT:** See the **Filesystem Scope** section in `CLAUDE.md`.

## Rules

- **Never run sudo yourself and never route around a blocked sudo** (no `su`, `pkexec`, docker-group tricks, editing sudoers). Hooks block sudo on purpose. Hand the owner the exact command.
- The owner runs a command in this session by typing it with a `!` prefix. `!` commands get **no keyboard input**, so the scripts never prompt; they use flags and save output to a file you then `read_file`.
- Removing runners, deleting docker volumes, deleting snapshots or anything holding real data needs the owner's **explicit OK naming the items**, in this conversation. `host-cleanup.sh` touches only rebuilt/redownloaded data and never volumes.
- Read [gotchas.md](gotchas.md) before acting on any number: as a normal user, `du` and `/proc` undercount silently, and on btrfs `df` and `du` don't add up.

## Setup

Resolve `CADENCE_ROOT` as in the `release-train` skill (`PLUGIN_ROOT`, then `.claude-plugin/plugin.json`, `.claude/plugins/cadence`, `.agents/plugins/cadence`), then:

```bash
HC="$CADENCE_ROOT/skills/host-cleanup/scripts"; echo "$HC"
```

Use that absolute path and your session's scratchpad directory (absolute) in every command you hand the owner.

## 1. Triage (you, no sudo)

```bash
timeout 110 bash "$HC/triage.sh"        # --runner-root DIR, --du-timeout SECS
```

Load vs `nproc`, `free -h`, `df -h`, top CPU/memory processes, memory per user, top swap users (VmSwap), and PPID-1 processes older than a day grouped by runner folder. Its sizes are lower bounds.

## 2. Report (owner, sudo, read-only)

Ask the owner to type:

```
! sudo bash <HC>/host-report.sh --out <scratchpad>/host-report.txt
```

Then `read_file` the file. It covers btrfs usage/subvolumes (with a `WARN:` line for the ENOSPC risk), `du -x` of `/`, per-runner sizes (`_work`, `_tool`, name/id/repo, unit state), `/var/lib`, `docker system df`, dangling volumes with sizes, journal, package cache, `/tmp` and `flutter_tools.*`, leaked processes, and `lsof +L1` minus memfd noise. Each du is capped by `--du-timeout` (default 600s); the owner's shell has no 2-minute limit.

## 3. Cleanup (owner, sudo)

Dry run first, then the same flags plus `--apply`:

```
! sudo bash <HC>/host-cleanup.sh --out <scratchpad>/host-cleanup.txt
! sudo bash <HC>/host-cleanup.sh --apply --out <scratchpad>/host-cleanup.txt
```

Default steps: `docker image prune -a -f`, `docker builder prune -a -f`, `pacman -Sc --noconfirm` (`paccache -rk1` if installed; `apt-get clean` on Debian), `journalctl --vacuum-size=500M`, `/tmp/flutter_tools.*` dirs older than 6h. Opt-in: `--kill-pattern PAT` (leaked processes of `--kill-user`, default `github-runner`, older than `--kill-age`, default 86400; TERM, then KILL, then remaining count), `--swap-reset` (only when MemAvailable > swap used), `--btrfs-balance` (`-dusage=10`). Skip a step with `--skip-docker|--skip-packages|--skip-journal|--skip-tmp`. It prints df/free before and after and a per-step OK/SKIPPED/FAILED summary.

Leaked issues-cli e2e servers (ticket 858), pattern on one line:

```
! sudo bash <HC>/host-cleanup.sh --apply --kill-pattern 'claude-cadence/services/issues' --swap-reset --skip-docker --skip-packages --skip-journal --skip-tmp --out <scratchpad>/kill.txt
```

## 4. Structural fixes (owner decides)

Propose; act only on an explicit OK.

- **Shrink runner pools / retire dead runners.** Get an OK naming the runners. Check `busy` on GitHub first (`gh api repos/OWNER/REPO/actions/runners`) and skip busy ones. Owner runs `! sudo bash <HC>/remove-runners.sh --out <scratchpad>/runners.txt /home/github-runner/<dir> ...` (dry run), then with `--apply`. Then you run the printed `gh api` lines one at a time: busy check, then `-X DELETE`. Details in [gotchas.md](gotchas.md#removing-a-runner).
- **Dangling docker volumes:** list with sizes from the report, ask per volume.
- **Leaks:** file a ticket for each leaking test suite (as for 858), with the pattern and counts.
- **Recurring growth:** a bigger disk, or a weekly prune timer: [scheduled-prune.md](scheduled-prune.md).

## Common causes (bootsy, 2026-12-12)

| Cause | Size | Fix |
|---|---|---|
| 31 runners, each with its own `_work`/`_tool`/caches | ~300G of 462G | remove unneeded runners (31 → 15) |
| Root docker/containerd images (205, 13 in use) | 75G | `docker image prune -a -f` |
| Leaked issues-service trees (PPID 1, 1.5–3 days, ignore SIGTERM) | 2.4G RAM + 2.9G swap | `--kill-pattern`, then `--swap-reset` |
| pacman cache / journal | 7.6G / 4G | `pacman -Sc`, `journalctl --vacuum-size=500M` |
| `/tmp/flutter_tools.*` on tmpfs | ~5G RAM | delete ones older than a few hours |
| Dead runner (failed unit, offline on GitHub) | 7.3G | `remove-runners.sh` + `gh api -X DELETE` |

<!-- Generated by scripts/sync-agy.py from skills/host-cleanup/SKILL.md. Do not edit by hand. -->
