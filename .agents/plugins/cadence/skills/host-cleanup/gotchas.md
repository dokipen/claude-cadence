# Host cleanup gotchas

Each of these cost time in the 2026-12-12 bootsy cleanup. `<HC>` is the absolute path to `skills/host-cleanup/scripts`, `<scratchpad>` your session's scratchpad directory.

## Permissions: non-root numbers undercount silently

The agent user (e.g. `doki_pen`) cannot read `/home/github-runner`, root's Docker (`/var/lib/docker`, `/var/lib/containerd`) or most of `/tmp`. `du` skips what it cannot read without failing, and `/proc/<pid>/status` of other users' processes hides `VmSwap`. On bootsy the runner folders looked like 2.5G each; the real total was 300G.

- Treat `triage.sh` sizes as lower bounds. For real numbers the owner runs `host-report.sh` with sudo.
- Hooks block sudo. Do not try `sudo`, `su`, `pkexec`, the docker group or any other way around it. Hand the owner the command:

  ```
  ! sudo bash <HC>/host-report.sh --out <scratchpad>/host-report.txt
  ```

- Both owner scripts tee their output to `--out` and, under sudo, chown it to `$SUDO_UID:$SUDO_GID`, so you can `read_file` it. They refuse to write through a symlink.

## `!` commands get no keyboard input

A script the owner runs through `!` in Claude Code cannot read from the keyboard. A `read -p "Continue? [y/N]"` gets EOF. So the scripts never prompt: dry run is the default and `--apply` acts. If you ever write a prompt, it must default to "no".

## Long scans exceed the 2-minute Bash timeout

Your Bash tool call stops after 2 minutes. `du` over `/` or 31 runner folders takes longer.

- Run triage as `timeout 110 bash "$HC/triage.sh"`; every slow step inside it is wrapped in `timeout` (`--du-timeout`, default 60s).
- Run anything longer in the background, or wrap each part in `timeout N`.
- The owner's `!` commands have no such limit; `host-report.sh` still caps each du with `--du-timeout` (default 600s) and says when it timed out.

## btrfs: df and du don't add up

On btrfs, `df` counts allocated chunks and `du` counts files; snapshots and metadata are in neither the way you expect.

```
btrfs filesystem usage /     # "Device unallocated", Data/Metadata Size and Used (%)
btrfs subvolume list /       # hidden subvolumes
btrfs subvolume list -s /    # snapshots (snapper/timeshift can hold tens of GB)
```

When **Device unallocated ≈ 0 and Metadata use > 85%**, btrfs cannot allocate a new metadata chunk and writes fail with ENOSPC while `df` still shows free space. `host-report.sh` parses `btrfs filesystem usage -b` and prints a `WARN:` line when unallocated < 2 GiB and metadata > 85% (it prints the rule of thumb instead when it cannot parse). Fix: free space first, then

```
btrfs balance start -dusage=10 /     # host-cleanup.sh --btrfs-balance
```

which compacts nearly empty data chunks back into unallocated space. Deleting snapshots is an owner decision.

## `lsof +L1` false positive

`lsof +L1` (open but deleted files) shows ~2 TB of `/memfd:doublemapper (deleted)` entries. They belong to the .NET `Runner.Listener` of each runner and are virtual memory mappings, not disk. `host-report.sh` filters out `memfd:` lines and counts them separately. Only real deleted files (log files held open by a daemon) matter; restarting that daemon frees them.

## Killing leaked processes

The issues-cli e2e tests leaked issues-service process trees (ticket 858): ~130 processes, 1.5–3 days old, PPID 1, ~2.4G RAM + 2.9G swap.

- Use an age filter so only old processes match and live CI jobs are spared: `pkill -O <secs>` (`--older`, procps-ng). `host-cleanup.sh` refuses `--kill-age` below 3600 and refuses to kill when `pgrep` has no `-O`.
- They ignore SIGTERM. Plan for `-KILL`: the script sends TERM, waits 5s, then KILL.
- `pkill` prints nothing whether it matched or not (exit 1 means nothing matched, not an error). Check what is left with `pgrep -c`:

  ```
  pgrep -c -u github-runner -f -O 86400 'claude-cadence/services/issues'
  ```

- Keep the pattern on **one line**. A pattern wrapped across lines silently matched nothing. The script rejects patterns containing a newline.
- One-off form (owner, sudo): `pkill -KILL -u github-runner -f -O 86400 'claude-cadence/services/issues'`.

## Swap stays full after the leak is fixed

Linux does not pull swapped pages back in just because memory is free, so swap shows 100% long after the leak is gone. `swapoff -a && swapon -a` empties it, but only safely when **MemAvailable > swap in use** (otherwise the OOM killer runs). `host-cleanup.sh --swap-reset` checks `/proc/meminfo` and skips with a message when there is not enough RAM.

## Removing a runner

Two steps, and both need the owner's explicit OK naming the runners.

1. **GitHub busy check first.** IDs and state:

   ```
   gh api repos/<owner>/<repo>/actions/runners --jq '.runners[] | "\(.id) \(.name) \(.status) busy=\(.busy)"'
   ```

   Skip any runner with `busy=true`.
2. **Host** (owner, sudo): stop, disable and delete the `actions.runner.<owner>-<repo>.<name>.service` unit, `systemctl daemon-reload`, delete the runner folder. `remove-runners.sh` does this for explicitly named absolute folders (dry run, then `--apply`); it refuses folders without `.runner`, the runner root, `/`, relative paths, unexpanded globs, and runners whose `Runner.Worker` is running.
3. **GitHub unregister** (you, with your gh auth; root under sudo has none): `remove-runners.sh` prints one literal line per runner:

   ```
   gh api -X DELETE repos/<owner>/<repo>/actions/runners/<id>
   ```

A dead runner (failed systemd unit, offline on GitHub but still registered) is removed the same way. Personal accounts cannot share runners across repos, so every repo needs its own pool; a shared pool (fewer runners overall) needs a GitHub organization.

## zsh does not word-split `$var`

In zsh, `ids="1 2 3"; for id in $ids; do ...; done` runs **once** with the whole string. The agent's shell may be zsh. Use an array (`ids=(1 2 3); for id in "${ids[@]}"`) or a literal list (`for id in 1 2 3`), or run the printed `gh api` lines one by one.

## Docker volumes can hold real data

Dangling volumes (no container attached) are often local databases from dev stacks. `host-report.sh` lists them with sizes under "DO NOT delete without owner OK". Ask per volume; then the owner runs `docker volume rm <name>`. Never run `docker volume prune` or `docker system prune --volumes` blind; `host-cleanup.sh` never does.

## /tmp is tmpfs

On bootsy `/tmp` is tmpfs, so files there use RAM (and swap). Flutter tests leave `/tmp/flutter_tools.*` directories (~5G). `host-cleanup.sh` deletes only directories matching that name, directly in `/tmp`, older than `--tmp-age-hours` (default 6), without following symlinks.

<!-- Generated by scripts/sync-agy.py from skills/host-cleanup/gotchas.md. Do not edit by hand. -->
